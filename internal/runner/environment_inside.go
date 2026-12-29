package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/gatewayrelay"
)

// The runner's side of a repository's environment (environment.go), between the clone and the
// Paseo daemon, so before any agent of this container exists. It and the host meet in the io
// directory:
//
//   - A new checkout: the runner reads the file at origin's base branch, in a clone the run's HOME had
//     no part in, and leaves it in EnvFoundName; the host pins it (the run's first one wins, on any host) and answers with what
//     the run uses in EnvPinnedName. A run that has one pinned finds the answer already there.
//   - For each of the services, setup and check phases the runner reports the phase and waits for
//     the host's go (envGoName): by then the services are ready and the container holds no login.
//   - Once they are over, and no process of theirs is left, the runner hands back the host's proof
//     (EnvDoneName). Only then does the container get its logins back: the setup can write all the
//     rest of the io directory, the runner's status too.

const (
	// EnvEnvironment is "on" when the runner is to look for the repository's environment: a
	// workflow run with a repository.
	EnvEnvironment = "INTELLIGENCE_RUNNER_ENVIRONMENT"
	// EnvCheckEnvironment carries the pinned file's env to `intelligence runner gate`, land and
	// verify, as checkEnvironment JSON, for the checks they run. The host passes it from its own
	// record, so what an agent does to the container's files does not change it.
	EnvCheckEnvironment = "INTELLIGENCE_CHECK_ENVIRONMENT"

	// EnvFoundName is the file the runner found, in IODir (foundEnvironment).
	EnvFoundName = "environment-found.json"
	// EnvPinnedName is the run's pinned environment, in IODir, written by the host.
	EnvPinnedName = "environment.json"
	// EnvProofName is a random value the host gives a new container, in IODir. The runner takes it
	// away before it runs anything of the repository's, and hands it back in EnvDoneName once the
	// setup and check are over: nothing else in the container can say so to the host.
	EnvProofName = "environment-proof"
	EnvDoneName  = "environment-done"
)

// Phases of a repository's environment, between restoring (or cloning) and starting.
const (
	PhaseServices = "services" // the host starts them and waits until each is ready
	PhaseSetup    = "setup"
	PhaseCheck    = "check"
)

// envGoName is the host's go for phase, in IODir.
func envGoName(phase string) string { return "environment-go-" + phase }

// PinnedEnvironment is the environment file a run uses for its whole life: Source as it was at
// Commit on origin's base branch when the run first cloned, or Found false when there was none.
type PinnedEnvironment struct {
	Found  bool   `json:"found"`
	Commit string `json:"commit,omitempty"`
	Source string `json:"source,omitempty"`
	// Without: whoever started the run chose to start it without its environment, to repair the file.
	Without bool `json:"without,omitempty"`
}

// Environment is the parsed file, nil when there is none.
func (p PinnedEnvironment) Environment() (*Environment, error) {
	if !p.Found {
		return nil, nil
	}
	e, err := ParseEnvironment([]byte(p.Source))
	if err != nil {
		return nil, environmentError(fmt.Errorf("%s at %s: %w", EnvironmentFile, short(p.Commit), err))
	}
	return &e, nil
}

// environmentMark starts the error of a start that the repository's own environment failed: a file
// that does not parse, a service, setup or check. Starting again would fail the same way.
const environmentMark = "the repository's environment: "

// containerFailed starts the host's error for a start its container's runner reported failed.
const containerFailed = "the run container failed: "

func environmentError(err error) error { return fmt.Errorf(environmentMark+"%w", err) }

// IsEnvironmentFailure reports whether msg is the error of a start the repository's own environment
// failed.
func IsEnvironmentFailure(msg string) bool {
	return strings.HasPrefix(strings.TrimPrefix(msg, containerFailed), environmentMark)
}

// awaitFile waits for the host to write name in the io directory.
func (c *Config) awaitFile(ctx context.Context, name string) ([]byte, error) {
	for {
		b, err := os.ReadFile(filepath.Join(c.IO, name))
		if err == nil {
			return b, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// pinEnvironment settles which environment the run uses, for a new checkout: the one the host has
// pinned, or the file at commit, origin's base branch in the clone repo, which the host then pins.
// env is cleanGitEnv's, and the clone was made with it.
func (c *Config) pinEnvironment(ctx context.Context, env []string, repo, commit string, restored bool) error {
	if !c.Environment || exists(filepath.Join(c.IO, EnvPinnedName)) || restored {
		// A run with a checkpoint and none pinned began before environments did, and goes on without.
		if err := c.keptEnvironment(); err != nil || !c.setupInputs || restored || c.environment == nil {
			return err
		}
		// A cache lookup is optional. Never fail a pinned start over its inputs.
		inputs, err := setupInputs(ctx, withEnv(env, "GIT_LITERAL_PATHSPECS=1"), repo, commit, c.environment.Inputs)
		if err == nil {
			if b, err := json.Marshal(inputs); err == nil {
				_ = writeFileAtomic(filepath.Join(c.IO, setupInputsName), b, 0o600)
			}
		}
		return nil
	}
	found, err := findSetup(ctx, env, repo, commit)
	if err != nil {
		return err
	}
	b, err := json.Marshal(found)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(c.IO, EnvFoundName), b, 0o600); err != nil {
		return err
	}
	if _, err := c.awaitFile(ctx, EnvPinnedName); err != nil {
		return err
	}
	return c.keptEnvironment()
}

func exists(name string) bool { _, err := os.Lstat(name); return err == nil }

// keptEnvironment settles on the environment the host has pinned for the run, and on none without
// one. For a checkout the work volume already had it is the only one: never what the checkout or its
// refs say now.
func (c *Config) keptEnvironment() error {
	if !c.Environment {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(c.IO, EnvPinnedName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var pin PinnedEnvironment
	if err := json.Unmarshal(b, &pin); err != nil {
		return errors.New("the host's " + EnvPinnedName + " is not an environment")
	}
	c.environment, err = pin.Environment()
	return err
}

// findEnvironment reads the environment file of commit in repo.
//
// Whole-tree lookups only: git takes a path from where it stands in the working tree, which a
// checkout's core.worktree moves.
func findEnvironment(ctx context.Context, env []string, repo, commit string) (PinnedEnvironment, error) {
	found := PinnedEnvironment{Commit: commit}
	entry, err := git(ctx, env, repo, "ls-tree", "--full-tree", commit, "--", EnvironmentFile)
	if err != nil || entry == "" {
		return found, err
	}
	found.Found = true
	meta := strings.Fields(entry)
	if len(meta) < 3 || meta[1] != "blob" || !strings.HasPrefix(meta[0], "100") {
		return found, environmentError(fmt.Errorf("%s is not a regular file", EnvironmentFile))
	}
	src, err := gitBytes(ctx, env, repo, "cat-file", "blob", meta[2])
	if err != nil {
		return found, err
	}
	if len(src) > maxEnvironmentFile {
		return found, environmentError(fmt.Errorf("%s is over %d KiB", EnvironmentFile, maxEnvironmentFile>>10))
	}
	found.Source = string(src)
	return found, nil
}

// takeProof takes the host's proof out of the io directory.
func (c *Config) takeProof() error {
	if !c.Environment {
		return nil
	}
	name := filepath.Join(c.IO, EnvProofName)
	b, err := os.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	c.proof = b
	return os.Remove(name)
}

// finishEnvironment tells the host that the setup and check are over and nothing of theirs runs, so
// the container may have the run's logins back.
func (c *Config) finishEnvironment() error {
	return writeFileAtomic(filepath.Join(c.IO, EnvDoneName), c.proof, 0o600)
}

type checkEnvironment struct {
	Env      map[string]string `json:"env,omitempty"`
	Services []string          `json:"services,omitempty"`
	// Setup is what a repair run's checks run first, once, for services started for them alone
	// (checkEnvironmentFor): in every other run the start did it. nil: nothing.
	Setup *EnvSetup `json:"setup,omitempty"`
}

// apply is env with the file's values, and its services' names kept from any proxy.
func (e checkEnvironment) apply(env []string) []string {
	var set []string
	for _, k := range sortedKeys(e.Env) {
		if !isReservedEnv(k) {
			set = append(set, k+"="+e.Env[k])
		}
	}
	if len(e.Services) > 0 {
		noProxy := loopbackNoProxy(strings.Join(append([]string{envOf(env, "NO_PROXY")}, e.Services...), ","))
		set = append(set, "NO_PROXY="+noProxy, "no_proxy="+noProxy)
	}
	return withEnv(env, set...)
}

func (e *Environment) forChecks() checkEnvironment {
	if e == nil {
		return checkEnvironment{}
	}
	return checkEnvironment{Env: e.Env, Services: e.serviceNames()}
}

// withCheckEnvironment is env with what EnvCheckEnvironment in it says applied, and the variable
// itself gone; env as it is without one.
func withCheckEnvironment(env []string) ([]string, error) {
	v := envOf(env, EnvCheckEnvironment)
	if v == "" {
		return env, nil
	}
	var e checkEnvironment
	if err := json.Unmarshal([]byte(v), &e); err != nil {
		return nil, errors.New(EnvCheckEnvironment + " is not an environment")
	}
	return e.apply(withoutEnv(env, EnvCheckEnvironment)), nil
}

// withoutEnv is env without the variable key.
func withoutEnv(env []string, key string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, key+"=") })
}

// withServiceNames is env with the run's services kept from its proxy.
func (c *Config) withServiceNames(env []string) []string {
	return checkEnvironment{Services: c.environment.forChecks().Services}.apply(env)
}

// setupEnv is what the setup and check commands run with: the file's env, and none of the run's
// own settings, routes or logins. proxy is their way out ("" for none).
func (c *Config) setupEnv(proxy string) []string {
	var env []string
	for _, kv := range c.environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "PDW_") || (isReservedEnv(k) && !setupKeeps[k]) {
			continue
		}
		env = append(env, kv)
	}
	noProxy := loopbackNoProxy(envOf(env, "NO_PROXY"))
	env = withEnv(env, "HOME="+c.home(), "NO_PROXY="+noProxy, "no_proxy="+noProxy)
	if proxy != "" {
		p := "http://run:" + RelayPlaceholder + "@" + proxy
		env = withEnv(env, "HTTPS_PROXY="+p, "https_proxy="+p)
	}
	return c.environment.forChecks().apply(env)
}

// serveEgress serves the setup and check commands' way out on the container's loopback until stop:
// tunnels through the gateway's CONNECT port and nothing else, none of the gateway's provider, PDW
// or secret routes. "" when the container has no gateway.
func (c *Config) serveEgress() (addr string, stop func(), err error) {
	proxy := envOf(c.environ(), "INTELLIGENCE_GATEWAY_PROXY")
	if proxy == "" {
		return "", func() {}, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("the setup's way out: %w", err)
	}
	relay := &gatewayrelay.Relay{Gateway: &url.URL{Scheme: "https", Host: "gateway.invalid"}, Proxy: proxy, Token: c.gatewayToken,
		Logf: func(format string, args ...any) { c.logf(format, args...) }}
	srv := &http.Server{ReadHeaderTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "only tunnels (CONNECT) while the environment is set up: no provider, PDW or secret", http.StatusForbidden)
			return
		}
		relay.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), func() { _ = srv.Close() }, nil
}

// readyEnvironment makes the run's environment ready in st's checkout: its services (the host's
// part), then its setup, then its check. Every start does it, a restart onto a kept checkout too.
func (c *Config) readyEnvironment(ctx context.Context, st *Status) error {
	if c.environment == nil {
		return nil
	}
	if err := c.runEnvironment(ctx, st, c.environment); err != nil {
		return err
	}
	return c.finishEnvironment()
}

// envPhase reports phase p and waits for the host's go.
func (c *Config) envPhase(ctx context.Context, st *Status, p string) error {
	st.Phase = p
	c.report(*st)
	_, err := c.awaitFile(ctx, envGoName(p))
	return err
}

// readyOnce is one go at the services, the setup and the check.
func (c *Config) readyOnce(ctx context.Context, st *Status, e *Environment) error {
	if len(e.Services) > 0 && st.SetupAgain == "" { // the second time they are there already
		if err := c.envPhase(ctx, st, PhaseServices); err != nil {
			return err
		}
	}
	setup, limit := []string{}, DefaultSetupTimeout
	if e.Setup != nil {
		setup, limit = e.Setup.Run, time.Duration(e.Setup.TimeoutSeconds)*time.Second
	} else if isScript(filepath.Join(st.Repo, AgentsSetup)) {
		setup = []string{"./" + AgentsSetup}
	}
	if len(setup) == 0 && e.Check == nil {
		return nil
	}
	proxy, stop, err := c.serveEgress()
	if err != nil {
		return err
	}
	defer stop()
	env := c.setupEnv(proxy)
	if len(setup) > 0 {
		if err := c.envPhase(ctx, st, PhaseSetup); err != nil {
			return err
		}
		if err := c.useSetupCopy(st); err != nil {
			return err
		}
		sctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		for _, cmd := range setup {
			if err := runEnvironmentCommand(sctx, env, st.Repo, "setup", cmd, limit); err != nil {
				return cmp.Or(ctx.Err(), err)
			}
		}
	}
	if e.Check != nil {
		if err := c.envPhase(ctx, st, PhaseCheck); err != nil {
			return err
		}
		limit := time.Duration(e.Check.TimeoutSeconds) * time.Second
		cctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		if err := runEnvironmentCommand(cctx, env, st.Repo, "check", e.Check.Run, limit); err != nil {
			return cmp.Or(ctx.Err(), err)
		}
	}
	return nil
}

// stoppedAtLimit starts what a command that took too long is said to have done.
const stoppedAtLimit = "was stopped at its limit, "

// confined is the shell command under a process that ends only once everything it started has (confine).
func confined(ctx context.Context, env []string, dir, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, confineExe)
	cmd.Args = []string{confineArg0, command}
	cmd.Dir, cmd.Env = dir, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 15 * time.Second // over confine's own limit
	return cmd
}

// confinedMark is what confine writes once nothing that its command started is left.
const confinedMark = "nothing is left"

// errNotConfined is a command of which something may still run. The container is not to be used any more: what
// runs there would be beside the run's logins.
var errNotConfined = errors.New("what it started could not be confirmed stopped")

// runConfined runs cmd, one of confined's. Its error is errNotConfined, whatever cmd's own end, unless
// confine left its mark.
func runConfined(cmd *exec.Cmd) error {
	r, w, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("%w: %w", errNotConfined, err)
	}
	defer func() { _ = r.Close() }()
	cmd.ExtraFiles = []*os.File{w}
	err = cmd.Start()
	_ = w.Close() // confine has the only other one
	if err == nil {
		err = cmd.Wait()
	}
	mark := make([]byte, len(confinedMark))
	merr := r.SetReadDeadline(time.Now().Add(5 * time.Second))
	if merr == nil {
		_, merr = io.ReadFull(r, mark)
	}
	if merr == nil && string(mark) == confinedMark {
		return err
	}
	if err == nil {
		err = errors.New("it left no mark")
	}
	return fmt.Errorf("%w: %w", errNotConfined, err)
}

// runEnvironmentCommand runs one setup or check command in dir, under a process that ends only once
// everything the command started has (confine): nothing of the setup's outlives the time the container
// holds no login. A command that succeeded but could not be confined is a failure, and any that could not is
// errNotConfined.
func runEnvironmentCommand(ctx context.Context, env []string, dir, what, command string, limit time.Duration) error {
	cmd := confined(ctx, env, dir, command)
	out := &tailBuffer{max: maxGateOutput}
	cmd.Stdout, cmd.Stderr = out, out
	err := runConfined(cmd)
	if err == nil {
		return nil
	}
	how := err.Error()
	var ee *exec.ExitError
	switch {
	case errors.Is(err, errNotConfined):
		how = "failed: " + how
	case ctx.Err() != nil:
		how = stoppedAtLimit + seconds(int(limit/time.Second))
		if what == "setup" {
			how += " for the whole setup"
		}
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		how = fmt.Sprintf("failed (exit %d)", ee.ExitCode())
	}
	msg := fmt.Sprintf("%s command `%s` %s", what, redactOutput(command), how)
	if t := outputTail(out.String()); t != "" {
		msg += ":\n" + t
	}
	if errors.Is(err, errNotConfined) {
		return environmentError(notConfined(msg))
	}
	return environmentError(errors.New(msg))
}

// notConfined is an errNotConfined that says what it is of.
type notConfined string

func (e notConfined) Error() string { return string(e) }
func (notConfined) Unwrap() error   { return errNotConfined }

const (
	maxFailureLines = 20
	maxFailureBytes = 2000
)

var (
	urlPasswordRE = regexp.MustCompile(`(://[^/\s:@]*:)[^/\s@]+@`)
	assignedRE    = regexp.MustCompile(`(?i)((?:password|passwd|secret|token|api[_-]?key)["']?\s*[=:]\s*)\S+`)
	headerRE      = regexp.MustCompile(`(?i)((?:authorization|cookie)["']?\s*[=:][ \t]*).+`) // a scheme or several pairs: the rest of the line
	bearerRE      = regexp.MustCompile(`(?i)(\bbearer\s+)[A-Za-z0-9._~+/=-]{16,}`)
	// A key's lines, without its start or its end when the output's tail cut one off.
	privateKeyRE = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|\z)`)
	keyEndRE     = regexp.MustCompile(`(?s)\A.*-----END [A-Z ]*PRIVATE KEY-----`)
)

// redactOutput is a command's output with anything that looks like a credential taken out: the
// run's error is readable with SQL.
func redactOutput(s string) string {
	s = agenttext.Redact(Redact(strings.ReplaceAll(strings.ToValidUTF8(s, "?"), "\x00", "")))
	s = privateKeyRE.ReplaceAllString(s, "…")
	s = keyEndRE.ReplaceAllString(s, "…")
	s = credentialRE.ReplaceAllString(s, "…")
	s = headerRE.ReplaceAllString(s, "${1}…")
	s = bearerRE.ReplaceAllString(s, "${1}…")
	s = urlPasswordRE.ReplaceAllString(s, "${1}…@")
	return assignedRE.ReplaceAllString(s, "${1}…")
}

// outputTail is the last lines of a command's output, redacted.
func outputTail(s string) string {
	s = lastLines(strings.TrimSpace(redactOutput(s)), maxFailureLines)
	if len(s) > maxFailureBytes {
		s = "…" + strings.ToValidUTF8(s[len(s)-maxFailureBytes:], "")
	}
	return s
}
