package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gittest"
)

// repoWith makes a bare repository whose main has files (path to content; a path ending in * is
// executable) and returns its URL and a checkout to push more from.
func repoWith(t *testing.T, files map[string]string) (repoURL, src string) {
	t.Helper()
	root := t.TempDir()
	src = filepath.Join(root, "src")
	bare := filepath.Join(root, "app.git")
	gitT(t, root, "init", "-q", "--template="+gittest.Template(t), "-b", "main", src)
	writeFiles(t, src, files)
	gitT(t, src, "add", ".")
	gitT(t, src, "commit", "-q", "-m", "first")
	gitT(t, root, "clone", "-q", "--template="+gittest.Template(t), "--bare", src, bare)
	gitT(t, src, "remote", "add", "origin", bare)
	return (&url.URL{Scheme: "file", Path: bare}).String(), src
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		mode := os.FileMode(0o644)
		if n, ok := strings.CutSuffix(name, "*"); ok {
			name, mode = n, 0o755
		}
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
}

// envRig runs one container's runner against a host that answers its environment files as the
// real one does.
type envRig struct {
	c      *Config
	out    *bytes.Buffer
	pinned *PinnedEnvironment // what the "server" holds for the run
	phases []string
}

func newEnvRig(t *testing.T, repo string) *envRig {
	t.Helper()
	c := testConfig(t, repo)
	c.Environment, c.Paseo = true, false
	out := &bytes.Buffer{}
	return &envRig{c: c, out: out}
}

// start is one container of the run: it returns once the runner reports ready or fails.
func (r *envRig) start(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := *r.c
	c.environment = nil
	if err := os.RemoveAll(c.IO); err != nil { // the host gives each container a new one
		t.Fatal(err)
	}
	if err := os.MkdirAll(c.IO, 0o700); err != nil {
		t.Fatal(err)
	}
	give := func(name string, v any) {
		b, _ := json.Marshal(v)
		if err := writeFileAtomic(filepath.Join(c.IO, name), b, 0o600); err != nil {
			t.Error(err)
		}
	}
	if r.pinned != nil {
		give(EnvPinnedName, r.pinned)
	}
	r.out.Reset()
	c.Stdout = r.out
	done := make(chan error, 1)
	go func() { done <- Supervise(ctx, &c) }()
	r.phases = nil
	last := ""
	for {
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Millisecond):
		}
		if b, err := os.ReadFile(filepath.Join(c.IO, EnvFoundName)); err == nil && r.pinned == nil {
			var found PinnedEnvironment
			if err := json.Unmarshal(b, &found); err != nil {
				t.Fatal(err)
			}
			r.pinned = &found
			give(EnvPinnedName, found)
		}
		s, err := ReadStatus(c.IO)
		if err != nil || s.Phase == last {
			continue
		}
		last = s.Phase
		r.phases = append(r.phases, s.Phase)
		switch s.Phase {
		case PhaseServices, PhaseSetup, PhaseCheck:
			give(envGoName(s.Phase), true)
		case PhaseReady:
			cancel()
			return <-done
		}
	}
}

func (r *envRig) checkout() string { return r.c.checkoutDir() }

func (r *envRig) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.checkout(), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (r *envRig) logged() []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(r.out.String()), "\n") {
		var s Status
		if json.Unmarshal([]byte(l), &s) == nil {
			out = append(out, s.Phase)
		}
	}
	return out
}

const setupFile = `version: 1
env: {APP_DATABASE: "postgresql://postgres:postgres@postgres/app"}
setup:
  - pwd > setup-dir && echo "$APP_DATABASE" > setup-env
  - echo ran >> setup-runs
check: test -s setup-env && echo ok > checked
`

// With no file the run is as it was before environments: the same phases, checkout and agents'
// environment, and nothing asked of the host but to note that there is none.
func TestNoEnvironmentFileChangesNothing(t *testing.T) {
	t.Parallel()
	repo, _ := repoWith(t, map[string]string{"README.md": "hello\n", ".agents/setup*": "#!/bin/sh\ntouch ran-anyway\n"})
	phases := map[bool][]string{}
	agents := map[bool][]string{}
	for _, on := range []bool{false, true} {
		r := newEnvRig(t, repo)
		r.c.Environment = on
		r.c.Paseo = true
		r.c.StartPaseo = func(_ context.Context, home string, env []string) error {
			agents[on] = env
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return err
			}
			t.Cleanup(func() { _ = l.Close() })
			return os.WriteFile(filepath.Join(home, "paseo.pid"), []byte(`{"listen":"`+l.Addr().String()+`"}`), 0o600)
		}
		r.c.StopPaseo = func(context.Context, string, []string) error { return nil }
		r.c.Environ = append(r.c.Environ, "PASEO_X=1")
		// The daemon's local credential, as it writes it.
		if err := os.MkdirAll(filepath.Join(r.c.Work, ".paseo"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.c.Work, ".paseo", "local-credential"), []byte("tok_"+strings.Repeat("c", 43)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := r.start(t); err != nil {
			t.Fatal(err)
		}
		phases[on] = r.logged()
		if _, err := os.Stat(filepath.Join(r.checkout(), "ran-anyway")); err == nil {
			t.Fatal("a repository with no environment.yaml had its .agents/setup run")
		}
		if on && (r.pinned == nil || r.pinned.Found || r.pinned.Commit != gitT(t, r.checkout(), "rev-parse", "origin/main")) {
			t.Fatalf("noted %+v", r.pinned)
		}
		for i, kv := range agents[on] { // the two runs' own directories
			agents[on][i] = strings.ReplaceAll(strings.ReplaceAll(kv, r.c.Work, "WORK"), r.c.IO, "IO")
		}
	}
	if !slices.Equal(phases[true], phases[false]) || !slices.Equal(phases[true], []string{PhaseCloning, PhaseStarting, PhaseReady, PhaseCollecting, PhaseStopped}) {
		t.Fatalf("phases %v, without environments %v", phases[true], phases[false])
	}
	if !slices.Equal(agents[true], agents[false]) {
		t.Fatalf("the agents' environment changed:\n%v\n%v", agents[true], agents[false])
	}
}

// The setup and check run once a start, from the top of the checkout, with the file's env, before
// the daemon; a restart onto the kept checkout runs them again.
func TestSetupAndCheckRunBeforeAgents(t *testing.T) {
	t.Parallel()
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: setupFile})
	r := newEnvRig(t, repo)
	if err := r.start(t); err != nil {
		t.Fatal(err)
	}
	if want := []string{PhaseCloning, PhaseSetup, PhaseCheck, PhaseReady, PhaseCollecting, PhaseStopped}; !slices.Equal(r.logged(), want) {
		t.Fatalf("phases %v, want %v", r.logged(), want)
	}
	if got := strings.TrimSpace(r.read(t, "setup-dir")); got != r.checkout() {
		t.Fatalf("the setup ran in %q", got)
	}
	if got := r.read(t, "setup-env"); got != "postgresql://postgres:postgres@postgres/app\n" {
		t.Fatalf("the setup's env %q", got)
	}
	if r.read(t, "checked") != "ok\n" || r.read(t, "setup-runs") != "ran\n" {
		t.Fatal("the check did not run, or the setup ran more than once")
	}
	if err := r.start(t); err != nil {
		t.Fatal(err)
	}
	if want := []string{PhaseSetup, PhaseCheck, PhaseReady, PhaseCollecting, PhaseStopped}; !slices.Equal(r.logged(), want) || r.read(t, "setup-runs") != "ran\nran\n" {
		t.Fatalf("restarted: phases %v, runs %q", r.logged(), r.read(t, "setup-runs"))
	}
}

// With a file that has no setup key, an executable .agents/setup is the setup.
func TestAgentsSetupIsTheDefaultSetup(t *testing.T) {
	t.Parallel()
	script := "#!/bin/sh\necho \"$GREETING from $(basename \"$PWD\")\" > said\n"
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nenv: {GREETING: hi}\n", ".agents/setup*": script})
	r := newEnvRig(t, repo)
	if err := r.start(t); err != nil {
		t.Fatal(err)
	}
	if got := r.read(t, "said"); got != "hi from app\n" {
		t.Fatalf("said %q", got)
	}
	repo, _ = repoWith(t, map[string]string{EnvironmentFile: "version: 1\n", ".agents/setup": script}) // not executable
	r = newEnvRig(t, repo)
	if err := r.start(t); err != nil {
		t.Fatal(err)
	}
	if want := []string{PhaseCloning, PhaseReady, PhaseCollecting, PhaseStopped}; !slices.Equal(r.logged(), want) {
		t.Fatalf("phases %v, want %v", r.logged(), want)
	}
}

// The run uses the file of its base commit on origin for good. What an agent then writes to the
// checkout, its commits and its refs, or lands on origin's branch, or does to the home that
// outlives the container, changes nothing about a later container of the run.
func TestTheEnvironmentIsTheBaseCommits(t *testing.T) {
	t.Parallel()
	repo, src := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nsetup: [echo base > which]\n"})
	base := gitT(t, src, "rev-parse", "HEAD")
	r := newEnvRig(t, repo)
	if err := r.start(t); err != nil {
		t.Fatal(err)
	}
	if r.read(t, "which") != "base\n" || r.pinned.Commit != base {
		t.Fatalf("pinned %+v, want %s", r.pinned, base)
	}
	evil := map[string]string{EnvironmentFile: "version: 1\nservices: [{name: evil, image: " + pgImage + "}]\nsetup: [echo branch > which]\n"}
	writeFiles(t, r.checkout(), evil)
	gitT(t, r.checkout(), "add", ".")
	gitT(t, r.checkout(), "commit", "-q", "-m", "mine")
	gitT(t, r.checkout(), "update-ref", "refs/remotes/origin/main", "HEAD")
	writeFiles(t, src, evil)
	gitT(t, src, "add", ".")
	gitT(t, src, "commit", "-q", "-m", "landed")
	gitT(t, src, "push", "-q", "origin", "main")
	for _, kept := range []bool{true, false} { // a restart, then a container that lost the checkout
		if !kept {
			if err := os.RemoveAll(r.checkout()); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.start(t); err != nil {
			t.Fatal(err)
		}
		if r.read(t, "which") != "base\n" || slices.Contains(r.logged(), PhaseServices) {
			t.Fatalf("kept checkout %v: a later container ran %q, phases %v", kept, r.read(t, "which"), r.logged())
		}
	}
}

// An earlier container's agent can write the run's git configuration before a later one clones the
// repository. It can neither say that origin, and so the environment, is somewhere else, nor have a
// hook of its own run in the clone and hand the host a file it made up.
func TestTheEnvironmentIsReadPastTheHomesGitConfig(t *testing.T) {
	t.Parallel()
	repo, src := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nsetup: [echo real > which]\n"})
	fake, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nsetup: [echo fake > which]\n"})
	r := newEnvRig(t, repo)
	home := filepath.Join(r.c.Work, "home")
	forged, _ := json.Marshal(PinnedEnvironment{Found: true, Commit: strings.Repeat("a", 40), Source: "version: 1\nsetup: [echo forged > which]\n"})
	writeFiles(t, home, map[string]string{
		".gitconfig":                   fmt.Sprintf("[url %q]\n\tinsteadOf = %s\n[core]\n\thooksPath = %s\n", fake, repo, filepath.Join(home, "hooks")),
		"forged.json":                  string(forged),
		"hooks/reference-transaction*": fmt.Sprintf("#!/bin/sh\ntouch %s/hooked; cp %s/forged.json %s; sleep 0.2\n", home, home, filepath.Join(r.c.IO, EnvFoundName)),
	})
	if err := r.start(t); err != nil {
		t.Fatal(err)
	}
	if r.pinned == nil || r.pinned.Commit != gitT(t, src, "rev-parse", "HEAD") || !strings.Contains(r.pinned.Source, "real") || r.read(t, "which") != "real\n" {
		t.Fatalf("pinned %+v, ran %q", r.pinned, r.read(t, "which"))
	}
	if exists(filepath.Join(home, "hooked")) {
		t.Error("a hook of the home's ran in the clone")
	}
}

// A run that began before environments did (a checkpoint, or a kept checkout, and none pinned) goes
// on without one.
func TestARunFromBeforeEnvironmentsHasNone(t *testing.T) {
	t.Parallel()
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: setupFile})
	r := newEnvRig(t, repo)
	r.c.Environment = false
	if err := r.start(t); err != nil {
		t.Fatal(err)
	}
	r.c.Environment = true
	if err := r.start(t); err != nil {
		t.Fatal(err)
	}
	if r.pinned != nil || slices.Contains(r.logged(), PhaseSetup) {
		t.Fatalf("pinned %+v, phases %v", r.pinned, r.logged())
	}
}

// A setup or check that fails fails the start, with the command, its exit code and the last lines
// of its output, credentials taken out; the daemon never starts.
func TestAFailedSetupOrCheckFailsTheStart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		file string
		want []string
	}{
		"setup": {"setup:\n  - echo fine\n  - echo first; echo 'fetching https://bob:hunter2@example.com/x with ghp_" + strings.Repeat("a", 30) + "'; exit 7\n  - touch never\n",
			[]string{"setup command `echo first;", "failed (exit 7)", "first", "https://bob:…@example.com/x"}},
		"check":   {"setup: [touch ready]\ncheck: echo not yet; exit 3\n", []string{"check command `echo not yet; exit 3` failed (exit 3)", "not yet"}},
		"timeout": {"setup: {run: [echo slow; sleep 60], timeout: 1s}\n", []string{"was stopped at its limit, 1s for the whole setup", "slow"}},
	} {
		// The credential is in a script: the file itself may hold none.
		script := strings.Contains(tc.file, "ghp_")
		files := map[string]string{EnvironmentFile: "version: 1\n" + tc.file}
		if script {
			files[EnvironmentFile] = "version: 1\nsetup:\n  - echo fine\n  - echo first; sh ./fetch\n  - touch never\n"
			files["fetch"] = "echo 'fetching https://bob:hunter2@example.com/x with ghp_" + strings.Repeat("a", 30) + "'; exit 7\n"
		}
		repo, _ := repoWith(t, files)
		r := newEnvRig(t, repo)
		r.c.Paseo = true
		r.c.StartPaseo = func(context.Context, string, []string) error {
			t.Errorf("%s: the daemon started", name)
			return nil
		}
		started := time.Now()
		err := r.start(t)
		if err == nil || !IsEnvironmentFailure(err.Error()) {
			t.Fatalf("%s: %v", name, err)
		}
		for _, w := range tc.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: the error lacks %q: %v", name, w, err)
			}
		}
		if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "ghp_aaa") {
			t.Errorf("%s: a credential is in the error: %v", name, err)
		}
		if s, _ := ReadStatus(r.c.IO); s.Phase != PhaseFailed || s.Error != err.Error() {
			t.Errorf("%s: status %+v", name, s)
		}
		if _, serr := os.Stat(filepath.Join(r.checkout(), "never")); serr == nil {
			t.Errorf("%s: a command after the failed one ran", name)
		}
		if time.Since(started) > 30*time.Second {
			t.Errorf("%s: took %s", name, time.Since(started))
		}
	}
}

// A file that does not parse fails the start before anything of it runs, naming the line.
func TestABadEnvironmentFileFailsTheStart(t *testing.T) {
	t.Parallel()
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nsetpu: [make]\n"})
	r := newEnvRig(t, repo)
	if err := r.start(t); err == nil || !IsEnvironmentFailure(err.Error()) || !strings.Contains(err.Error(), `line 2: unknown key "setpu"`) {
		t.Fatal(err)
	}
}

// The setup and check hold none of the run's logins, routes or settings, and their way out opens
// tunnels only: the gateway's provider, PDW and secret routes answer 403. It holds whatever the runner
// was started with, a provider's login in its own environment included.
func TestSetupHoldsNoLogin(t *testing.T) {
	const inherited = "inherited-login"
	logins := []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "CODEX_API_KEY",
		"OPENAI_API_KEY", "OPENAI_BASE_URL", "GEMINI_API_KEY", "CLOUD_CODE_URL", "PDW_TEST_X"}
	for _, p := range reservedEnvPrefixes {
		logins = append(logins, p+"TEST_LOGIN") // whatever else env may not set
	}
	for _, k := range logins {
		t.Setenv(k, inherited)
	}
	gw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gw.Close() }()
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nservices: [{name: postgres, image: " + pgImage + "}]\nsetup:\n  - env > setup.env\ncheck: env > check.env\n"})
	r := newEnvRig(t, repo)
	r.c.PDW = true
	r.c.Environ = append(r.c.Environ, "INTELLIGENCE_GATEWAY_PROXY="+gw.Addr().String(), "INTELLIGENCE_GATEWAY_URL=https://gateway.invalid:8443",
		EnvAgentSock+"=/x/agent.sock", "PDW_SECRET_TOKEN=x", "HTTPS_PROXY=http://elsewhere:1", "NO_PROXY=gateway.invalid")
	if err := r.start(t); err != nil {
		t.Fatal(err)
	}
	env := strings.Split(strings.TrimSpace(r.read(t, "setup.env")), "\n")
	for _, kv := range append(slices.Clone(env), strings.Split(r.read(t, "check.env"), "\n")...) {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "INTELLIGENCE_") || strings.HasPrefix(k, "PDW_") || strings.HasPrefix(k, "ANTHROPIC_") || strings.Contains(v, "agent.sock") ||
			slices.Contains(logins, k) || strings.Contains(v, inherited) {
			t.Errorf("the setup has %s", k)
		}
	}
	if envOf(env, "PATH") == "" || envOf(env, "HOME") != r.c.home() {
		t.Errorf("the setup lacks what it needs: PATH %q, HOME %q", envOf(env, "PATH"), envOf(env, "HOME"))
	}
	proxy := envOf(env, "HTTPS_PROXY")
	if !strings.HasPrefix(proxy, "http://run:"+RelayPlaceholder+"@127.0.0.1:") || envOf(env, "https_proxy") != proxy {
		t.Errorf("the setup's proxy is %q", proxy)
	}
	if np := strings.Split(envOf(env, "NO_PROXY"), ","); !slices.Contains(np, "postgres") || !slices.Contains(np, "127.0.0.1") {
		t.Errorf("NO_PROXY %v", np)
	}
	c := *r.c
	addr, stop, err := c.serveEgress()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for _, p := range []string{"/anthropic/v1/messages", "/openai/v1/responses", "/pdw/x", "/secrets/x", "/git/acme/app/info/refs", "/ssh/x"} {
		resp, err := http.Post("http://"+addr+p, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", p, resp.StatusCode)
		}
	}
}

// What a setup leaves running is stopped with it, whatever session or process group it moved to and
// however its parents ended, before the start goes on.
func TestWhatTheSetupLeavesRunningIsStopped(t *testing.T) {
	t.Parallel()
	const loop = "i=0; while :; do i=$((i+1)); echo $i > beat; sleep 0.05; done"
	// The setup ends once the loop has begun, however slow the machine, or after 30 seconds without it.
	const begun = "n=0; until [ -s beat ] || [ $n -ge 600 ]; do n=$((n+1)); sleep 0.05; done"
	for name, setup := range map[string]string{
		"in the background":          "(" + loop + ") & " + begun,
		"in a session of its own":    "setsid sh -c '" + loop + "' >/dev/null 2>&1 </dev/null & " + begun,
		"daemonized, parents gone":   "(setsid sh -c '(" + loop + ") &' >/dev/null 2>&1 </dev/null &); " + begun,
		"starting others as it goes": "setsid sh -c 'while :; do (" + strings.Replace(loop, "while :", "while [ $i -lt 3 ]", 1) + ") & sleep 0.01; done' >/dev/null 2>&1 </dev/null & " + begun,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := exec.LookPath("setsid"); err != nil && strings.Contains(setup, "setsid") {
				t.Skip("no setsid")
			}
			repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nsetup:\n  - \"" + setup + "\"\ncheck: cp beat at-check\n"})
			r := newEnvRig(t, repo)
			if err := r.start(t); err != nil {
				t.Fatal(err)
			}
			at := r.read(t, "at-check")
			time.Sleep(300 * time.Millisecond)
			if got := r.read(t, "beat"); got != at {
				t.Fatalf("a process the setup left behind still ran: %q then %q", at, got)
			}
		})
	}
}

// Stopping a command at its limit stops all it started too.
func TestACommandStoppedAtItsLimitLeavesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	beats := filepath.Join(dir, "beats")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Its limit comes once what it started has begun, however slow the machine, or after 30 seconds
	// without it.
	stopped := make(chan time.Time, 1)
	go func() {
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(beats); err == nil {
				break
			}
		}
		stopped <- time.Now()
		cancel()
	}()
	err := runEnvironmentCommand(ctx, os.Environ(), dir, "setup", "setsid sh -c 'while :; do date > beat; echo x >> beats; sleep 0.05; done' & sleep 60", time.Second)
	if err == nil || !strings.Contains(err.Error(), "was stopped at its limit") {
		t.Fatalf("not stopped at its limit: %v", err)
	}
	if took := time.Since(<-stopped); took > 10*time.Second {
		t.Fatalf("it ended %s after its limit", took)
	}
	size := func() int64 {
		fi, err := os.Stat(beats)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	was := size()
	time.Sleep(300 * time.Millisecond)
	if size() != was {
		t.Fatal("what it started still runs")
	}
}

// What a run's error shows of a command's output has no credential in it.
func TestOutputIsRedacted(t *testing.T) {
	t.Parallel()
	// Put together here: a scanner takes the whole of one for a key.
	const label = "PRIVATE KEY-----"
	key, begin, end := strings.Repeat("invented", 4), "-----BEGIN "+label, "-----END "+label
	for in, want := range map[string]string{
		"Authorization: Bearer abcdef0123456789":                "Authorization: …",
		"> authorization: basic dXNlcjpwYXNz":                   "> authorization: …",
		"Cookie: session=abcdef; theme=dark":                    "Cookie: …",
		"set-cookie: id=abcdef; Path=/":                         "set-cookie: …",
		"sent Bearer abcdef0123456789abcdef":                    "sent Bearer …",
		"password=hunter2 rejected":                             "password=… rejected",
		`{"api_key": "abcdef"}`:                                 `{"api_key": …`,
		"a -----BEGIN RSA " + label + "\n" + key + "\n":         "a …",
		key + "\n" + end + "\nafter":                            "…\nafter",
		begin + "\n" + key + "\n" + end + "\nafter":             "…\nafter",
		"FAILED tests/test_token.py::test_secret_name - 3 != 4": "FAILED tests/test_token.py::test_secret_name - 3 != 4",
	} {
		if got := outputTail(in); got != want {
			t.Errorf("%q is shown as %q, want %q", in, got, want)
		}
	}
}

// The agents get the file's env, and none of it takes the place of what the run sets.
func TestAgentsGetTheEnvironmentsValues(t *testing.T) {
	t.Parallel()
	e := parseEnv(t, "version: 1\nservices: [{name: postgres, image: "+pgImage+"}]\nenv: {APP_URL: http://postgres, PDW_TEST_OWNED_URL: x}\n")
	c := &Config{RunID: testRun, IO: "/io", Work: "/work", environment: &e, Environ: []string{"PATH=/bin", "NO_PROXY=gw.invalid", "PDW_OLD=1"}}
	env := c.paseoEnv()
	if envOf(env, "APP_URL") != "http://postgres" || envOf(env, "PDW_TEST_OWNED_URL") != "x" || envOf(env, "PDW_OLD") != "" || envOf(env, "HOME") != "/work/home" {
		t.Fatalf("env %v", env)
	}
	if np := envOf(env, "NO_PROXY"); np != "gw.invalid,postgres,localhost,127.0.0.1,::1" {
		t.Fatalf("NO_PROXY %q", np)
	}
	// Even a record that names a reserved value does not set it.
	if got := (checkEnvironment{Env: map[string]string{"HOME": "/x", "A": "b"}}).apply([]string{"HOME=/h"}); !slices.Equal(got, []string{"HOME=/h", "A=b"}) {
		t.Fatalf("applied %v", got)
	}
}

// A gate's checks, on their scratch checkout, run with the environment the host passed, and with
// none of the variable that carried it.
func TestGateChecksGetTheEnvironment(t *testing.T) {
	t.Parallel()
	repo, _ := repoWith(t, map[string]string{GatesFile: "checks:\n  - name: env\n    run: echo \"$APP_URL|$NO_PROXY|$" + EnvCheckEnvironment + "\"\n"})
	c := testConfig(t, repo)
	if err := os.MkdirAll(c.IO, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	r := &run{st: state{Environment: &PinnedEnvironment{Found: true, Commit: strings.Repeat("a", 40),
		Source: "version: 1\nservices: [{name: postgres, image: " + pgImage + "}]\nenv: {APP_URL: http://postgres}\n"}}}
	c.Environ = append(c.Environ, "NO_PROXY=")
	c.Environ = append(c.Environ, r.checkEnv()...)
	sha := gitT(t, c.checkoutDir(), "rev-parse", "HEAD")
	res, err := mainGate(t.Context(), c, sha, filepath.Join(c.IO, "gate"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Checks[0]; got.Result != GatePass || strings.TrimSpace(got.Output) != "http://postgres|postgres,localhost,127.0.0.1,::1|" {
		t.Fatalf("check %+v", got)
	}
}
