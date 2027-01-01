package runner

import (
	"context"
	"crypto/rand"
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
	// Access is what read-only PDW (when the account has it) and each secret asked for come to, and
	// ApproveAt the page where the owner decides on those that wait ("": the server's own address).
	Access    []ShellAccess `json:"access"`
	ApproveAt string        `json:"approve_at"`
}

// ShellAccess is what one secret, or PDW, comes to for a session: the secret broker's word (granted,
// awaiting_approval, per_use, denied or unknown), or ShellUnavailable when it gave none or PDW is not
// configured.
type ShellAccess struct {
	Name   string `json:"name"`
	PDW    bool   `json:"pdw,omitempty"`
	Status string `json:"status"`
}

const (
	ShellUnavailable = "unavailable"
	shellWaits       = "awaiting_approval"
	shellGranted     = "granted"
)

// shellPDWName is in a session's IODir once its PDW is granted or approved: the runner then looks whether
// it works, and tells the agents to use it when it does.
const shellPDWName = "pdw-allowed"

// ShellSpec is whose streams a shell gets, and where it starts.
type ShellSpec struct {
	Repo    string   // as the person named it; "" for none
	Secrets []string // proxy secrets to ask for, by their catalog names
	TTY     bool     // Stdin and Stdout are a terminal
	Env     []string
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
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
	newID := m.cfg.shellID
	if newID == nil {
		newID = newShellID
	}
	id := newID()
	name, err := ContainerName(id, 0)
	if err != nil {
		return -1, err
	}
	dir, err := m.runDir(id)
	if err != nil {
		return -1, err
	}
	// The record first: a session whose opening gets no answer may be open at the server all the same, or
	// become so, and is then ended by its id, here or by a sweep.
	record, err := lockShell(dir, id)
	if err != nil {
		return -1, err
	}
	r := &run{dir: dir, st: state{RunID: id, Container: name, Shell: true}}
	reason, refused := ShellFailed, false
	var ended *int
	defer func() {
		if refused {
			err = errors.Join(err, removeRunDir(dir), record.Close())
			return
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shellCleanup)
		defer cancel()
		if cerr := m.dropShell(cctx, r, record, shellRecord{ID: id, Reason: reason, Code: ended}); cerr != nil {
			err = errors.Join(err, fmt.Errorf("cleaning up: %w (this host's client tries again)", cerr))
		}
	}()
	var s ShellSession
	in := map[string]any{"id": id, "repo": spec.Repo}
	if len(spec.Secrets) > 0 {
		in["secrets"] = spec.Secrets
	}
	if err := m.api.post(ctx, "/api/v2/shells", "", in, &s); err != nil {
		var ae *APIError
		if errors.As(err, &ae) {
			refused = slices.Contains([]int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict}, ae.Status)
			if ae.Status == http.StatusNotFound {
				return -1, errors.New("the Intelligence server is too old to open shells")
			}
		}
		return -1, err
	}
	if s.ID != id || !imageRE.MatchString(s.Image) {
		return -1, errors.New("the server's answer is not for this shell session")
	}
	r.st.Image, r.st.Repo, r.st.Providers, r.st.Routes = s.Image, s.Repo, s.Providers, []string{"git", "pdw", "secrets"}
	if !eng.HasImage(ctx, s.Image) {
		say("Downloading the runtime image. This happens once for each new image.")
	}
	// Before its credential, which would go idle during a long pull.
	if err := eng.EnsureImage(ctx, s.Image); err != nil {
		return -1, fmt.Errorf("the runtime image: %w", err)
	}
	pdw := s.pdw()
	if err := m.startShell(ctx, r, pdw == shellGranted || pdw == shellWaits); err != nil {
		return -1, err
	}
	if pdw == shellGranted {
		if err := m.allowShellPDW(r); err != nil {
			return -1, err
		}
	}
	for _, l := range s.accessLines(m.cfg.Server) {
		say("%s", l)
	}
	stop := m.keepShell(r)
	if pdw == shellWaits {
		defer m.awaitShellPDW(r)()
	}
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

func newShellID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// pdw is the status of the session's PDW, "" for an account with none.
func (s ShellSession) pdw() string {
	for _, a := range s.Access {
		if a.PDW {
			return a.Status
		}
	}
	return ""
}

// accessLines are what the person is told of the session's access as it opens: what waits for the owner
// and where they decide, and what there is none of.
func (s ShellSession) accessLines(server string) []string {
	at := s.ApproveAt
	if at == "" {
		at = strings.TrimRight(server, "/") + "/shells"
	}
	var waits, lines []string
	for _, a := range s.Access {
		name := a.Name
		if a.PDW {
			name = "read-only PDW"
		}
		switch a.Status {
		case shellGranted:
		case shellWaits:
			waits = append(waits, name)
		case "per_use":
			lines = append(lines, name+": each use waits for the owner's approval at "+at)
		case "denied":
			lines = append(lines, name+": not for a shell")
		case "unknown":
			lines = append(lines, name+": not in the account's secret catalog")
		default:
			lines = append(lines, name+": not available, not configured on the server or its secret broker gave no answer")
		}
	}
	if len(waits) > 0 {
		lines = slices.Insert(lines, 0, "Waiting for approval, for shell "+s.ID[:min(8, len(s.ID))]+" alone: "+strings.Join(waits, ", "), "  Approve or deny at "+at)
	}
	return lines
}

// allowShellPDW tells r's runner that its PDW is granted or approved.
func (m *Manager) allowShellPDW(r *run) error {
	return writeFileAtomic(filepath.Join(r.dir, "io", shellPDWName), nil, 0o600)
}

// awaitShellPDW looks for the owner's decision on r's PDW until the function it returns is called, and
// tells r's runner when it is a yes.
func (m *Manager) awaitShellPDW(r *run) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(m.cfg.ShellPoll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			var out struct {
				Rows [][]any `json:"rows"`
			}
			if m.api.post(ctx, "/api/sql", "", map[string]string{"query": "SELECT effective_status FROM shell_approval_status WHERE catalog_engine = 'pdw' AND shell_id = '" +
				r.st.RunID + "'"}, &out) != nil || len(out.Rows) == 0 || len(out.Rows[0]) == 0 || out.Rows[0][0] == "pending" {
				continue // asked again: the server may only be restarting
			}
			if out.Rows[0][0] == "approved" && m.allowShellPDW(r) != nil {
				continue
			}
			return
		}
	}()
	return func() { cancel(); <-done }
}

// startShell gives r its network, credential, gateway token and agent socket, and starts its container,
// whose pdw CLI is set up with pdw.
func (m *Manager) startShell(ctx context.Context, r *run, pdw bool) error {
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
	env[EnvShellID], env[EnvAgentSock] = r.st.RunID, filepath.Join(IODir, AgentSockName)
	if pdw {
		env[EnvPDW] = "on"
	}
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
	var errs []error
	if told != nil {
		errs = append(errs, fmt.Errorf("telling the server: %w", told))
	}
	entries, err := os.ReadDir(r.dir)
	errs = append(errs, err)
	for _, e := range entries {
		if e.Name() != shellRecordName {
			errs = append(errs, removeTree(filepath.Join(r.dir, e.Name())))
		}
	}
	// The record goes last: without it no sweep would find what is left, or tell the server.
	if err := errors.Join(errs...); err != nil {
		return errors.Join(err, writeShellRecord(record, rec))
	}
	return removeRunDir(r.dir)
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
	defer c.startupOncePDWWorks(ctx)()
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

// startupOncePDWWorks tells the agents to use PDW (PDWStartup) once it works: the host says that it is
// granted or approved (shellPDWName), and PDW itself answers through the relay. Until then they would only
// be refused, as with no issuer configured behind a grant. PDW that is granted from the start is looked at before
// it returns, so that the shell's first agent is told. stop ends the wait.
func (c *Config) startupOncePDWWorks(ctx context.Context) (stop func()) {
	if !c.PDW || c.relay == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	tell := func() bool {
		works := c.pdwWorks(ctx)
		if works {
			_ = addStartup(c.home()) // without them the shell goes on, and its pdw works all the same
		}
		return works
	}
	allowed := func() bool { _, err := os.Lstat(filepath.Join(c.IO, shellPDWName)); return err == nil }
	if allowed() && tell() {
		cancel()
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !allowed() {
			if sleepFor(ctx, 500*time.Millisecond) != nil {
				return
			}
		}
		for wait := time.Second; !tell(); wait = min(2*wait, time.Minute) {
			if sleepFor(ctx, wait) != nil {
				return
			}
		}
	}()
	return func() { cancel(); <-done }
}

// pdwWorks is whether PDW answers this shell: its list of tools, which needs the approval, the engine and
// the issuer that any call does.
func (c *Config) pdwWorks(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+c.relay+"/pdw/api/tools", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+PDWClientName+":"+RelayPlaceholder)
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// addStartup adds PDWStartup to each of StartupFiles, after what the person has written there.
func addStartup(home string) error {
	for _, f := range StartupFiles {
		name := filepath.Join(home, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			return err
		}
		text := PDWStartup
		if st, err := os.Stat(name); err == nil && st.Size() > 0 {
			text = "\n\n" + text
		}
		file, err := os.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, err = file.WriteString(text)
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
	return nil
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
