package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// `intelligence shell` (docs/runtime-and-security.md, Shell sessions): a person's shell in an idle V2
// container of its own. The command itself, not the host client, makes the container, looks after its
// credential and removes it all when the shell ends. While it lives it holds a lock on the session's
// record, so a host client (or the next shell) that finds the lock free knows that the command died and
// clears away what it left.

// EnvShellID is the session's id in its container.
const EnvShellID = "INTELLIGENCE_SHELL_ID"

// Why a session ended (shell_sessions.end_reason).
const (
	ShellExit   = "exit"   // the shell ended, or its terminal went away
	ShellFailed = "failed" // it never opened
	ShellLost   = "lost"   // its command died; the host removed what it left
)

const (
	shellRecordName = "shell.json" // in the session's directory: shellRecord, locked by its command
	shellMemoryMB   = 16384        // the most it may take; idle, it takes next to none
	shellTTL        = 24 * time.Hour
	shellCleanup    = 2 * time.Minute
	shellSweepEvery = time.Minute
)

// ShellSession is an open session, as POST /api/v2/shells answers.
type ShellSession struct {
	ID        string   `json:"id"`
	Image     string   `json:"image"` // image@sha256:<digest>
	Repo      string   `json:"repo"`  // the clone URL; "" for none
	Providers []string `json:"providers"`
}

// ShellSpec is whose streams a shell gets, and where it starts.
type ShellSpec struct {
	Repo   string // as the person named it; "" for none
	TTY    bool   // Stdin and Stdout are a terminal
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// ShellEngine is an Engine that can hand a command in a container to a person.
type ShellEngine interface {
	Engine
	HasImage(ctx context.Context, image string) bool
	EnsureImage(ctx context.Context, image string) error
	// Attach runs argv in container with s's streams, on a terminal of its own with s.TTY, until it ends
	// or ctx does. An exit status is a result, not an error.
	Attach(ctx context.Context, container, user, dir string, argv []string, s ShellSpec) (int, error)
}

var _ ShellEngine = Docker{}

func attachArgs(container, user, dir string, argv []string, s ShellSpec) []string {
	args := []string{"exec", "--interactive", "--user", user, "--workdir", dir}
	if s.TTY {
		args = append(args, "--tty")
	}
	for _, kv := range s.Env {
		args = append(args, "--env", kv)
	}
	return append(append(args, container), argv...)
}

// Attach is `docker exec`, which puts the terminal in raw mode, follows its size and passes the exit
// status on. Ended by ctx, what it ran goes on until its container is removed.
func (d Docker) Attach(ctx context.Context, container, user, dir string, argv []string, s ShellSpec) (int, error) {
	name := d.Command
	if name == "" {
		name = "docker"
	}
	cmd := exec.CommandContext(ctx, name, attachArgs(container, user, dir, argv, s)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s.Stdin, s.Stdout, s.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return -1, ctx.Err()
	case errors.As(err, &ee):
		return exitStatus(ee), nil
	case err != nil:
		return -1, err
	}
	return 0, nil
}

// exitStatus is ee's exit status as a shell gives it: 128 and the signal for what one ended.
func exitStatus(ee *exec.ExitError) int {
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ee.ExitCode()
}

// shellRecord is a session's record. Reason is set once its container is gone and only the server is
// still to hear of the end.
type shellRecord struct {
	ID     string `json:"id"`
	Reason string `json:"reason,omitempty"`
	Code   *int   `json:"code,omitempty"`
}

func writeShellRecord(f *os.File, rec shellRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.WriteAt(b, 0); err != nil {
		return err
	}
	return f.Sync()
}

// lockShell makes id's directory and its record, locked for as long as the file is open.
func lockShell(dir, id string) (*os.File, error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, shellRecordName), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	// Waits only for a sweep that looks at the empty record, which leaves it at once.
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX); err == nil {
		err = writeShellRecord(f, shellRecord{ID: id})
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// Shell opens a shell and returns its exit status once it has ended and nothing of it is left: its
// container, network, directory and credential. An error is a shell that did not open or was cut off by
// ctx, or what could not be cleaned up.
func (m *Manager) Shell(ctx context.Context, spec ShellSpec) (code int, err error) {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(spec.Stderr, format+"\n", args...) }
	eng, ok := m.cfg.Engine.(ShellEngine)
	if !ok {
		return -1, errors.New("this host's container engine opens no shells")
	}
	if len(filepath.Join(m.cfg.StateDir, "0123456789ab", "io", AgentSockName)) > 107 {
		return -1, fmt.Errorf("a shell's socket path under %s is too long for a Unix socket: set a shorter HOST_RUNNER_STATE_DIR", m.cfg.StateDir)
	}
	m.sweepShells(ctx)
	var s ShellSession
	if err := m.api.post(ctx, "/api/v2/shells", "", map[string]string{"repo": spec.Repo}, &s); err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			return -1, errors.New("the Intelligence server is too old to open shells")
		}
		return -1, err
	}
	name, err := ContainerName(s.ID, 0)
	if err != nil || !runIDRE.MatchString(s.ID) || !imageRE.MatchString(s.Image) {
		return -1, errors.New("the server's answer names no shell session")
	}
	reason := ShellFailed
	var ended *int
	dir, err := m.runDir(s.ID)
	if err != nil {
		return -1, err
	}
	record, err := lockShell(dir, s.ID)
	if err != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shellCleanup)
		defer cancel()
		return -1, errors.Join(err, m.api.endShell(cctx, shellRecord{ID: s.ID, Reason: reason}))
	}
	r := &run{dir: dir, st: state{RunID: s.ID, Container: name, Image: s.Image, Repo: s.Repo, Providers: s.Providers,
		Routes: []string{"git", "pdw", "secrets"}, Shell: true}}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shellCleanup)
		defer cancel()
		if cerr := m.dropShell(cctx, r, record, shellRecord{ID: s.ID, Reason: reason, Code: ended}); cerr != nil {
			err = errors.Join(err, fmt.Errorf("cleaning up: %w (this host's client tries again)", cerr))
		}
	}()
	if !eng.HasImage(ctx, s.Image) {
		say("Downloading the runtime image. This happens once for each new image.")
	}
	// Before its credential, which would go idle during a long pull.
	if err := eng.EnsureImage(ctx, s.Image); err != nil {
		return -1, fmt.Errorf("the runtime image: %w", err)
	}
	if err := m.startShell(ctx, r); err != nil {
		return -1, err
	}
	stop := m.keepShell(r)
	code, err = eng.Attach(ctx, name, m.cfg.User, WorkDir, []string{RunnerBinary, "runner", "shell", "run"}, spec)
	if kerr := stop(); kerr != nil {
		say("The shell's access could not be renewed: %v", kerr)
	}
	if st, serr := ReadStatus(filepath.Join(dir, "io")); serr == nil && st.Phase == PhaseReady {
		reason = ShellExit
		if err == nil {
			ended = &code
		}
	}
	return code, err
}

// startShell gives r its network, credential, gateway token and agent socket, and starts its container.
func (m *Manager) startShell(ctx context.Context, r *run) error {
	for _, d := range []string{"io", "work", filepath.Join("work", "home")} {
		if err := os.Mkdir(filepath.Join(r.dir, d), 0o700); err != nil {
			return err
		}
	}
	if _, err := m.cfg.Network.Create(ctx, r.st.RunID, m.cfg.Policy); err != nil {
		return fmt.Errorf("the shell's network: %w", err)
	}
	if err := m.admitShell(ctx, r); err != nil {
		return fmt.Errorf("the shell's credential: %w", err)
	}
	if err := m.serveAgentSock(r); err != nil {
		return err
	}
	env := m.runnerEnv(r.st)
	delete(env, EnvRunID) // it is no run, and has no branch of its own
	delete(env, EnvBranch)
	env[EnvShellID], env[EnvAgentSock], env[EnvPDW] = r.st.RunID, filepath.Join(IODir, AgentSockName), "on"
	cs, err := m.containerSpec(r, env, shellTTL, 0, shellMemoryMB, 0)
	if err != nil {
		return err
	}
	cs.Cmd = []string{"runner", "shell", "wait"}
	if err := m.cfg.Engine.Run(ctx, cs); err != nil {
		return fmt.Errorf("the shell's container: %w", err)
	}
	return nil
}

// admitShell mints r's credential, in place of any it had, and its gateway token.
func (m *Manager) admitShell(ctx context.Context, r *run) error {
	root, err := m.api.mintRoot(ctx, r.st.owner(), r.st.Container, 0, r.st.Image)
	if err != nil {
		return err
	}
	r.setRoot(root)
	return m.renewGateway(ctx, r)
}

// keepShell keeps r's credential and gateway token live until the function it returns is called, which
// says why the last try failed. One that ended because this host slept is minted again.
func (m *Manager) keepShell(r *run) func() error {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		t := time.NewTicker(m.cfg.Heartbeat)
		defer t.Stop()
		var last error
		for {
			select {
			case <-ctx.Done():
				done <- last
				return
			case <-t.C:
			}
			err := m.renew(ctx, r)
			var ae *APIError
			if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
				r.mu.Lock()
				err = m.admitShell(ctx, r)
				r.mu.Unlock()
			}
			if ctx.Err() == nil {
				last = err
			}
		}
	}()
	return func() error { cancel(); return <-done }
}

// dropShell removes all there is of a session, whose record the caller holds the lock of. The container
// goes first; while it cannot, the rest stays for a sweep to try again, but the server hears of the end
// in any case, which revokes the credential.
func (m *Manager) dropShell(ctx context.Context, r *run, record *os.File, rec shellRecord) error {
	defer func() { _ = record.Close() }()
	if r.sock != nil {
		_ = r.sock.Close()
	}
	var err error
	for try := range 3 {
		if try > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		if err = m.cfg.Engine.RemoveRun(ctx, r.st.RunID); err == nil {
			break
		}
	}
	told := m.api.endShell(ctx, rec)
	if err != nil {
		return errors.Join(fmt.Errorf("removing the shell's container: %w", err), told)
	}
	if err := m.cfg.Network.Remove(ctx, r.st.RunID); err != nil {
		return errors.Join(fmt.Errorf("removing the shell's network: %w", err), told)
	}
	m.copyTranscripts(r.st.RunID, r.dir, true)
	if told == nil {
		return removeRunDir(r.dir)
	}
	// Only the record stays, for a sweep to tell the server.
	return errors.Join(fmt.Errorf("telling the server: %w", told), writeShellRecord(record, rec),
		removeTree(filepath.Join(r.dir, "work")), removeTree(filepath.Join(r.dir, "io")), removeTree(filepath.Join(r.dir, AgentSockName)))
}

// endShell tells the server that rec's session is over. One that the server does not know is over.
func (a api) endShell(ctx context.Context, rec shellRecord) error {
	err := a.post(ctx, "/api/v2/shells/"+rec.ID+"/end", "", map[string]any{"reason": rec.Reason, "exit_code": rec.Code}, nil)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// sweepShells clears away the sessions whose command died: those whose record nobody has locked.
func (m *Manager) sweepShells(ctx context.Context) {
	records, _ := filepath.Glob(filepath.Join(m.cfg.StateDir, "*", shellRecordName))
	for _, name := range records {
		if err := m.sweepShell(ctx, name); err != nil && ctx.Err() == nil {
			m.cfg.Logf("runner: clearing away the shell in %s: %v", filepath.Dir(name), err)
		}
	}
}

func (m *Manager) sweepShell(ctx context.Context, name string) error {
	f, err := os.OpenFile(name, os.O_RDWR|unix.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil // its command lives
		}
		return err
	}
	leave := func(err error) error { return errors.Join(err, f.Close()) }
	// Whoever had the lock may have removed it all since the file was opened.
	now, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return leave(nil)
	}
	if err != nil {
		return leave(err)
	}
	st, err := f.Stat()
	if err != nil {
		return leave(err)
	}
	if !os.SameFile(now, st) {
		return leave(nil)
	}
	var rec shellRecord
	b, err := io.ReadAll(io.LimitReader(f, 4<<10))
	if err != nil {
		return leave(err)
	}
	dir := filepath.Dir(name)
	want := ""
	if json.Unmarshal(b, &rec) == nil && runIDRE.MatchString(rec.ID) {
		if want, err = m.runDir(rec.ID); err != nil {
			return leave(err)
		}
	}
	if want != dir {
		// Nothing is made before the record is written: an unreadable one is all there is, or a command
		// is about to write it.
		if time.Since(st.ModTime()) < time.Minute {
			return leave(nil)
		}
		return leave(removeRunDir(dir))
	}
	if rec.Reason == "" {
		rec.Reason = ShellLost
	}
	container, err := ContainerName(rec.ID, 0)
	if err != nil {
		return leave(err)
	}
	ctx, cancel := context.WithTimeout(ctx, shellCleanup)
	defer cancel()
	return m.dropShell(ctx, &run{dir: dir, st: state{RunID: rec.ID, Container: container, Shell: true}}, f, rec)
}

// watchShells sweeps the sessions until Close, apart from the background work that ends by itself (bgDone).
func (m *Manager) watchShells() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bg.Err() != nil {
		return
	}
	m.sweeping.Go(func() {
		t := time.NewTicker(shellSweepEvery)
		defer t.Stop()
		for {
			m.sweepShells(m.bg)
			select {
			case <-m.bg.Done():
				return
			case <-t.C:
			}
		}
	})
}

// mainShell is `intelligence runner shell`, in a session's container: wait is its idle main process, and
// run the shell itself, on the caller's streams.
func mainShell(ctx context.Context, args []string, getenv func(string) string, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	switch {
	case slices.Equal(args, []string{"wait"}):
		<-ctx.Done()
		return 0
	case slices.Equal(args, []string{"run"}):
	default:
		_, _ = fmt.Fprintln(stderr, "usage: intelligence runner shell wait | run")
		return 2
	}
	if environ == nil {
		environ = os.Environ()
	}
	for _, k := range []string{"HOME", "GOTMPDIR", EnvIO, EnvWork, EnvAgentSock, EnvShellID, "INTELLIGENCE_GATEWAY_URL", "INTELLIGENCE_GATEWAY_PROXY"} {
		if v := getenv(k); v != "" {
			environ = withEnv(environ, k+"="+v)
		}
	}
	c := Config{Repo: getenv(EnvRepo), IO: getenv(EnvIO), Work: getenv(EnvWork), PDW: getenv(EnvPDW) == "on", GitName: getenv(EnvGitName),
		GitEmail: getenv(EnvGitEmail), RuntimeEnv: getenv(EnvRuntimeEnv), SecretDir: getenv(EnvSecretDir), Environ: environ}
	if c.GitName == "" {
		c.GitName = DefaultGitName
	}
	if c.GitEmail == "" {
		c.GitEmail = DefaultGitEmail
	}
	if c.RuntimeEnv == "" {
		c.RuntimeEnv = "intelligence-runtime-env"
	}
	code, err := c.runShell(ctx, getenv, stdin, stdout, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "intelligence shell: "+Redact(err.Error()))
	}
	return code
}

// runShell checks the repository out, then runs a shell in it with what a V2 run's agents have: the
// gateway's logins at a relay of its own, git, PDW and the proxy secrets.
func (c *Config) runShell(ctx context.Context, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if c.Repo != "" {
		_, _ = fmt.Fprintf(stderr, "Cloning %s...\n", c.Repo)
	}
	st, err := Prepare(ctx, c)
	if err != nil {
		if ctx.Err() != nil {
			return 130, errors.New("interrupted")
		}
		return 1, err
	}
	dir := c.home()
	if st.Repo != "" {
		dir = st.Repo
		// The checkout is of the default branch itself: a pull should know where from.
		if _, err := git(ctx, c.gitEnv(), dir, "branch", "--set-upstream-to=origin/"+st.Base); err != nil {
			return 1, err
		}
	}
	if err := c.writeStartup(); err != nil {
		return 1, err
	}
	if err := skipOnboarding(c.home()); err != nil {
		return 1, err
	}
	c.quiet = true // from here the terminal is the shell's: a program in it hears of a refusal itself
	addr, stop, err := c.serveRelay()
	if err != nil {
		return 1, err
	}
	defer stop()
	c.relay = addr
	if err := c.originThroughGateway(ctx); err != nil {
		return 1, fmt.Errorf("making origin the gateway: %w", err)
	}
	argv := []string{"bash"}
	if addr != "" {
		argv = append([]string{c.RuntimeEnv}, argv...)
	}
	st.Phase = PhaseReady
	c.report(st)
	// Not CommandContext: from here an interrupt is the shell's own to handle.
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, stdin, stdout, stderr
	cmd.Env = withEnv(slices.DeleteFunc(c.paseoEnv(), func(kv string) bool { return strings.HasPrefix(kv, EnvRunID+"=") }),
		"TERM="+knownTerm(getenv("TERM"), "/usr/share/terminfo", "/lib/terminfo", "/etc/terminfo"))
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return exitStatus(ee), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// knownTerm is term when one of the terminfo directories describes it, else one that every terminal a
// person uses today understands: a newer terminal's own name breaks less, vim and top in the container.
func knownTerm(term string, dirs ...string) string {
	if term != "" && term == filepath.Base(term) && term[0] != '.' {
		for _, d := range dirs {
			if _, err := os.Stat(filepath.Join(d, term[:1], term)); err == nil {
				return term
			}
		}
	}
	return "xterm-256color"
}

// skipOnboarding has Claude Code open at its prompt: a new home otherwise asks for a theme and a login,
// which the gateway already holds.
func skipOnboarding(home string) error {
	name := filepath.Join(home, ".claude.json")
	if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeFileAtomic(name, []byte(`{"hasCompletedOnboarding":true}`+"\n"), 0o600)
}
