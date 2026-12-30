package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

const testRun = "0123abcd-0000-4000-8000-000000000001"

// gitT runs git for a test, as a committer with a name, outside any user config. It leaves git's own
// maintenance on, which TestTheFetchesOfARestoreStartNoGitMaintenance needs: make a repository that a
// test then clones by its path with --template=gittest.Template(t).
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping git integration test in -short mode")
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// origin makes a bare repository with one commit on main and returns its file URL.
func origin(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	bare := filepath.Join(root, "app.git")
	gitT(t, root, "init", "-q", "--template="+gittest.Template(t), "-b", "main", src)
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, src, "add", ".")
	gitT(t, src, "commit", "-q", "-m", "first")
	gitT(t, root, "clone", "-q", "--template="+gittest.Template(t), "--bare", src, bare)
	return (&url.URL{Scheme: "file", Path: bare}).String()
}

func testConfig(t *testing.T, repo string) *Config {
	t.Helper()
	root := t.TempDir()
	return &Config{RunID: testRun, Repo: repo, Branch: "wf-task-1", IO: filepath.Join(root, "io"), Work: filepath.Join(root, "work"),
		GitName: "Run", GitEmail: "run@example.com", Environ: append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")}
}

// A run's container is lost mid-step with commits and uncommitted work: its checkpoint, restored
// into a fresh container, puts HEAD, the branch, the edits and the new files back.
func TestCheckpointRestoresHeadInAFreshContainer(t *testing.T) {
	ctx := t.Context()
	repo := origin(t)
	c := testConfig(t, repo)
	if err := os.MkdirAll(c.IO, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := Prepare(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if st.Base != "main" || filepath.Base(st.Repo) != "app" || gitT(t, st.Repo, "branch", "--show-current") != "wf-task-1" {
		t.Fatalf("prepared %+v", st)
	}
	// The helper is git's only github.com helper, and no credential is stored anywhere.
	cfg := gitT(t, st.Repo, "-c", "include.path="+filepath.Join(c.Work, "home", ".gitconfig"), "config", "--get-all", "credential.https://github.com.helper")
	if !strings.HasSuffix(cfg, "!intelligence git-credential") {
		t.Fatalf("credential helpers: %q", cfg)
	}

	// A checkpoint of a clean checkout at the base holds nothing but its head.
	empty, err := WriteCheckpoint(ctx, c.gitEnv(), st.Repo, st.Base, filepath.Join(c.IO, "cp0"))
	if err != nil || empty.Bundle != nil || empty.Diff != nil || empty.Head != st.Head {
		t.Fatalf("clean checkpoint %+v, %v", empty, err)
	}
	// Its change (what sign-off classifies) is read and empty.
	if empty.Change == nil || len(empty.Change.Files) != 0 || empty.Change.Added != "" {
		t.Fatalf("clean checkpoint's change %+v", empty.Change)
	}

	env := append(c.gitEnv(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(st.Repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("feature.go", "package app\n")
	if _, err := git(ctx, env, st.Repo, "add", "feature.go"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, env, st.Repo, "commit", "-q", "-m", "feature"); err != nil {
		t.Fatal(err)
	}
	write("README.md", "hello, edited\n")
	write("notes.txt", "untracked\n")
	staged, _ := git(ctx, env, st.Repo, "diff", "--cached", "--name-only")
	head, _ := git(ctx, env, st.Repo, "rev-parse", "HEAD")

	out := filepath.Join(c.IO, CheckpointDir)
	m, err := WriteCheckpoint(ctx, c.gitEnv(), st.Repo, st.Base, out)
	if err != nil {
		t.Fatal(err)
	}
	if m.Head != head || m.Branch != "wf-task-1" || m.Base != "main" || m.Bundle == nil || m.Diff == nil || m.BaseCommit != st.Head {
		t.Fatalf("checkpoint %+v", m)
	}
	if after, _ := git(ctx, env, st.Repo, "diff", "--cached", "--name-only"); after != staged {
		t.Fatalf("checkpoint changed the agent's index: %q, was %q", after, staged)
	}
	if got, err := ReadMeta(out); err != nil || got.Head != head {
		t.Fatalf("ReadMeta %+v, %v", got, err)
	}
	// The change against the base: the commit and the uncommitted work, untracked files included.
	if m.Change == nil || m.Change.Truncated {
		t.Fatalf("checkpoint change %+v", m.Change)
	}
	byPath := map[string]string{}
	for _, f := range m.Change.Files {
		byPath[f.Path] = f.Status
	}
	if len(byPath) != 3 || byPath["feature.go"] != "A" || byPath["README.md"] != "M" || byPath["notes.txt"] != "A" {
		t.Fatalf("changed files %+v", m.Change.Files)
	}
	if !strings.Contains(m.Change.Added, "+++ b/feature.go\n+package app\n") || !strings.Contains(m.Change.Added, "+hello, edited") ||
		strings.Contains(m.Change.Added, "\n-") {
		t.Fatalf("added lines %q", m.Change.Added)
	}

	// The container dies with its volume. A new one gets the checkpoint in io/restore.
	fresh := testConfig(t, repo)
	if err := os.MkdirAll(filepath.Join(fresh.IO, RestoreName), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{MetaName, BundleName, DiffName} {
		b, err := os.ReadFile(filepath.Join(out, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fresh.IO, RestoreName, f), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st2, err := Prepare(ctx, fresh)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Head != head || st2.Restored != head {
		t.Fatalf("restored HEAD %s (restored %s), want %s", st2.Head, st2.Restored, head)
	}
	if b := gitT(t, st2.Repo, "branch", "--show-current"); b != "wf-task-1" {
		t.Fatalf("restored onto branch %q", b)
	}
	for name, want := range map[string]string{"README.md": "hello, edited\n", "notes.txt": "untracked\n", "feature.go": "package app\n"} {
		if b, err := os.ReadFile(filepath.Join(st2.Repo, name)); err != nil || string(b) != want {
			t.Fatalf("%s after restore: %q, %v", name, b, err)
		}
	}

	// A tampered bundle is refused rather than restored.
	bad := testConfig(t, repo)
	if err := os.MkdirAll(filepath.Join(bad.IO, RestoreName), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{MetaName, BundleName} {
		b, _ := os.ReadFile(filepath.Join(out, f))
		if f == BundleName {
			b = append(b, 'x')
		}
		_ = os.WriteFile(filepath.Join(bad.IO, RestoreName, f), b, 0o600)
	}
	if _, err := Prepare(ctx, bad); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("a tampered bundle: %v", err)
	}

	// A restarted container whose volume survived keeps its checkout, newer than any checkpoint.
	write2 := filepath.Join(st.Repo, "later.txt")
	_ = os.WriteFile(write2, []byte("later\n"), 0o644)
	st3, err := Prepare(ctx, c)
	if err != nil || st3.Head != head {
		t.Fatalf("kept checkout %+v, %v", st3, err)
	}
	if _, err := os.Stat(write2); err != nil {
		t.Fatal("the surviving checkout was replaced")
	}
}

// A run's daemon on Paseo 0.22 or later writes no local credential and admits its owner only on
// the owner socket paseo.pid names: Supervise bridges io/paseo.sock to that socket and hands the
// host an empty credential, so the host's hello carries none.
func TestSuperviseBridgesTheOwnerSocketOfPaseo022(t *testing.T) {
	daemon := paseotest.New(t, "tok_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	daemon.RefuseLocalCredential()
	sockDir, err := os.MkdirTemp("", "pso")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	owner := filepath.Join(sockDir, "owner.sock")
	daemon.ServeOwnerSocket(owner)
	u, _ := url.Parse(daemon.URL())
	c := testConfig(t, origin(t))
	c.Paseo = true
	c.StartPaseo = func(_ context.Context, home string, _ []string) error {
		lock := `{"pid":1,"listen":"` + u.Host + `","ownerEndpoint":"` + owner + `","serverId":"srv_test"}`
		return os.WriteFile(filepath.Join(home, "paseo.pid"), []byte(lock), 0o600)
	}
	c.StopPaseo = func(context.Context, string, []string) error { return nil }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Supervise(ctx, c) }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if s, err := ReadStatus(c.IO); err == nil && s.Phase == PhaseReady {
			break
		} else if err == nil && s.Phase == PhaseFailed {
			t.Fatalf("failed: %s", s.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("never ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cred, err := os.ReadFile(filepath.Join(c.IO, PaseoCredName))
	if err != nil || len(bytes.TrimSpace(cred)) != 0 {
		t.Fatalf("io credential = %q, %v; want an empty one", cred, err)
	}
	pc, err := paseo.Dial(t.Context(), paseo.Target{URL: PaseoSockURL, Socket: filepath.Join(c.IO, PaseoSockName), Token: string(cred), ClientID: "host"})
	if err != nil {
		t.Fatalf("dialing the run's daemon through its socket: %v", err)
	}
	if _, err := pc.DaemonStatus(t.Context()); err != nil {
		t.Fatal(err)
	}
	pc.Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Supervise starts the run's Paseo daemon, serves it on io/paseo.sock for the host and reports
// ready; SIGTERM (ctx ending) stops it and writes the last checkpoint to io/collect.
func TestSuperviseBridgesPaseoAndCollects(t *testing.T) {
	daemon := paseotest.New(t, "tok_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	u, _ := url.Parse(daemon.URL())
	c := testConfig(t, origin(t))
	c.Paseo = true
	var startEnv []string
	stopped := false
	c.StartPaseo = func(_ context.Context, home string, env []string) error {
		startEnv = env
		if err := os.WriteFile(filepath.Join(home, "paseo.pid"), []byte(`{"listen":"`+u.Host+`"}`), 0o600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(home, "local-credential"), []byte("tok_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n"), 0o600)
	}
	c.StopPaseo = func(context.Context, string, []string) error { stopped = true; return nil }
	if err := os.MkdirAll(c.IO, 0o700); err != nil {
		t.Fatal(err)
	}
	tok := "igt_" + strings.Repeat("a", 43)
	gw, _ := json.Marshal(GatewayToken{Token: tok, ExpiresAt: time.Unix(2000000000, 0)})
	if err := os.WriteFile(filepath.Join(c.IO, GatewayName), gw, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	c.Stdout = &out
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Supervise(ctx, c) }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if s, err := ReadStatus(c.IO); err == nil && s.Phase == PhaseReady {
			break
		} else if err == nil && s.Phase == PhaseFailed {
			t.Fatalf("failed: %s", s.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("never ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// No gateway here: the daemon gets the agent socket and no token (TestRunContainerAgentsFollowGatewayTokenRotation
	// has one, behind the relay).
	if !envHas(startEnv, EnvAgentSock+"="+filepath.Join(c.IO, AgentSockName)) {
		t.Fatal("the daemon did not get the agent socket")
	}
	for _, kv := range startEnv {
		if strings.Contains(kv, tok) || strings.HasPrefix(kv, "INTELLIGENCE_RUN_TOKEN=") {
			t.Fatalf("the daemon got a token: %s", strings.ReplaceAll(kv, tok, "igt_…"))
		}
	}
	cred, err := os.ReadFile(filepath.Join(c.IO, PaseoCredName))
	if err != nil {
		t.Fatal(err)
	}
	pc, err := paseo.Dial(t.Context(), paseo.Target{URL: PaseoSockURL, Socket: filepath.Join(c.IO, PaseoSockName), Token: string(cred), ClientID: "host"})
	if err != nil {
		t.Fatalf("dialing the run's daemon through its socket: %v", err)
	}
	if _, err := pc.DaemonStatus(t.Context()); err != nil {
		t.Fatal(err)
	}
	pc.Close()
	if strings.Contains(out.String(), tok) {
		t.Fatal("the runner printed the gateway token")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !stopped {
		t.Fatal("the daemon was not stopped")
	}
	if s, _ := ReadStatus(c.IO); s.Phase != PhaseStopped || s.Head == "" {
		t.Fatalf("final status %+v", s)
	}
	if _, err := ReadMeta(filepath.Join(c.IO, CollectDir)); err != nil {
		t.Fatalf("no last checkpoint: %v", err)
	}
	for _, phase := range []string{PhaseCloning, PhaseStarting, PhaseReady, PhaseCollecting, PhaseStopped} {
		if !strings.Contains(out.String(), `"phase":"`+phase+`"`) {
			t.Fatalf("no %s line on stdout:\n%s", phase, out.String())
		}
	}
}

func envHas(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}

func TestRunnerInputs(t *testing.T) {
	for _, ok := range []string{"https://github.com/acme/app", "https://github.com/acme/app.git", "file:///srv/app.git"} {
		if _, _, err := CloneURL(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "http://github.com/acme/app", "https://user:pw@example.com/acme/app", "https://github.com/acme",
		"https://github.com/acme/app?x=1", "ssh://github.com/acme/app", "file://host/app", "https://github.com/acme/-app", "ext::sh -c x"} {
		if _, _, err := CloneURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, ok := range []string{"main", "wf-task-1", "feature/x"} {
		if !ValidBranch(ok) {
			t.Errorf("%s refused", ok)
		}
	}
	for _, bad := range []string{"", "-x", "a..b", "a/", "x.lock", "a@{1}", "a b", "--upload-pack=x"} {
		if ValidBranch(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	env := map[string]string{EnvRunID: testRun, EnvRepo: "https://github.com/acme/app", EnvBranch: "wf-1"}
	c, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil || c.IO != IODir || c.Work != WorkDir || !c.Paseo {
		t.Fatalf("%+v %v", c, err)
	}
	env[EnvBranch] = "-x"
	if _, err := ConfigFromEnv(func(k string) string { return env[k] }); err == nil {
		t.Fatal("a bad branch was accepted")
	}
}

// git's HTTPS goes through the gateway's CONNECT port with the run's gateway token, and no token
// survives into what the runner reports.
func TestGitEnvUsesTheGatewayProxyAndRedacts(t *testing.T) {
	c := testConfig(t, "https://github.com/acme/app")
	c.Environ = []string{"PATH=/usr/bin", "INTELLIGENCE_GATEWAY_PROXY=gateway.invalid:3128"}
	if err := os.MkdirAll(c.IO, 0o700); err != nil {
		t.Fatal(err)
	}
	if envOf(c.gitEnv(), "HTTPS_PROXY") != "" {
		t.Fatal("a proxy without a token")
	}
	tok := "igt_" + strings.Repeat("b", 43)
	gw, _ := json.Marshal(GatewayToken{Token: tok, ExpiresAt: time.Now().Add(time.Hour)})
	_ = os.WriteFile(filepath.Join(c.IO, GatewayName), gw, 0o600)
	if got := envOf(c.gitEnv(), "HTTPS_PROXY"); got != "http://run:"+tok+"@gateway.invalid:3128" {
		t.Fatalf("HTTPS_PROXY %q", got)
	}
	if r := Redact("proxy http://run:" + tok + "@gw refused; root irt_" + strings.Repeat("c", 43)); strings.Contains(r, tok) || strings.Contains(r, "ccccc") {
		t.Fatalf("redacted %q", r)
	}
}

// A run container's /tmp is a noexec tmpfs, so go build, go tool and go test put the binaries they
// run under GOTMPDIR, on the work volume (the host sets it): Prepare makes the directory, since go
// refuses a GOTMPDIR that does not exist.
func TestPrepareMakesGoTmpDir(t *testing.T) {
	c := testConfig(t, "")
	dir := filepath.Join(c.Work, GoTmpDir)
	c.Environ = append(c.Environ, "GOTMPDIR="+dir)
	if _, err := Prepare(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatalf("GOTMPDIR %s was not made: %v", dir, err)
	}
	if _, err := Prepare(t.Context(), c); err != nil {
		t.Fatalf("a restarted container's Prepare: %v", err)
	}
}

// The run's private secret directory (`intelligence secret get --to-file <file name>`) is in the
// container's /tmp tmpfs by default; Prepare makes it 0700 (tightening a looser one) and the agents
// get its path, with the work and io directories the CLI keeps secret files out of.
func TestPrepareMakesThePrivateSecretDir(t *testing.T) {
	t.Parallel()
	env := map[string]string{EnvRunID: testRun, EnvBranch: "wf-task-1"}
	c, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if c.SecretDir != SecretDir || !strings.HasPrefix(SecretDir, "/tmp/") {
		t.Fatalf("default secret directory %q, want %s in the container's /tmp tmpfs", c.SecretDir, SecretDir)
	}
	tc := testConfig(t, "")
	tc.SecretDir = filepath.Join(t.TempDir(), "tmp", "intelligence-secrets")
	if err := os.MkdirAll(filepath.Dir(tc.SecretDir), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tc.SecretDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(t.Context(), tc); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(tc.SecretDir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("secret directory %v %v, want a 0700 directory", fi, err)
	}
	agents := tc.paseoEnv()
	for _, kv := range []string{EnvSecretDir + "=" + tc.SecretDir, EnvWork + "=" + tc.Work, EnvIO + "=" + tc.IO} {
		if !envHas(agents, kv) {
			t.Errorf("the agents lack %s", kv)
		}
	}
	// A symlink in its place is refused, not followed.
	link := testConfig(t, "")
	link.SecretDir = filepath.Join(t.TempDir(), "secrets")
	if err := os.Symlink(link.Work, link.SecretDir); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(t.Context(), link); err == nil || !strings.Contains(err.Error(), "secret directory") {
		t.Fatalf("Prepare with a symlinked secret directory: %v", err)
	}
}

// A V2 run's project finder works before the run has a repository: its container starts with none,
// git configured in its home, nothing cloned, and stops with no checkpoint to collect.
func TestSuperviseWithoutARepository(t *testing.T) {
	env := map[string]string{EnvRunID: testRun, EnvBranch: "wf-1"}
	if c, err := ConfigFromEnv(func(k string) string { return env[k] }); err != nil || c.Repo != "" {
		t.Fatalf("no repository: %+v %v", c, err)
	}
	if err := (CreateSpec{RunID: testRun, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64), Branch: "wf-1"}).Validate(); err != nil {
		t.Fatalf("a spec with no repository: %v", err)
	}
	c := testConfig(t, "")
	var out bytes.Buffer
	c.Stdout = &out
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Supervise(ctx, c) }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if s, err := ReadStatus(c.IO); err == nil && s.Phase == PhaseReady {
			if s.Repo != "" {
				t.Fatalf("ready with a checkout: %+v", s)
			}
			break
		} else if err == nil && s.Phase == PhaseFailed {
			t.Fatalf("failed: %s", s.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("never ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if b, err := os.ReadFile(filepath.Join(c.Work, "home", ".gitconfig")); err != nil || !strings.Contains(string(b), "intelligence git-credential") {
		t.Fatalf("git is not configured in the run's home: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s, _ := ReadStatus(c.IO); s.Phase != PhaseStopped {
		t.Fatalf("final status %+v", s)
	}
	if _, err := os.Stat(filepath.Join(c.IO, CollectDir)); !os.IsNotExist(err) {
		t.Fatal("a checkpoint was collected with no repository")
	}
	if strings.Contains(out.String(), `"phase":"cloning"`) {
		t.Fatal("cloned with no repository")
	}
}

func TestPaseoCompileCacheOnlyForBotTurns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ key, want string }{
		{EnvBotTurnID, "/opt/paseo-cache"}, {EnvBotGateID, ""}, {EnvRunID, ""},
	} {
		c := Config{Work: t.TempDir(), Environ: []string{tc.key + "=example"}}
		if got := envOf(c.paseoEnv(), "NODE_COMPILE_CACHE"); got != tc.want {
			t.Errorf("%s: cache = %q", tc.key, got)
		}
	}
}

func TestPaseoEnvClaudePromptCache(t *testing.T) {
	t.Parallel()
	const main = "CLAUDE_CODE_PROMPT_CACHE_TTL"
	const sub = "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"
	c := Config{Environ: []string{}, relay: "relay.example:8080"}
	base := c.paseoEnv()
	if envOf(base, main) != "1h" || envOf(base, sub) != "5m" {
		t.Errorf("worker inherited %q and %q, want 1h and 5m", envOf(base, main), envOf(base, sub))
	}
	// Model Paseo's Claude provider overlaying the launch's --env on the daemon
	// environment. A checker can shorten its main TTL independently of its subagents.
	checker := withEnv(base, main+"=5m")
	if envOf(checker, main) != "5m" || envOf(checker, sub) != "5m" || envHas(checker, main+"=1h") {
		t.Errorf("checker inherited %q and %q, want only 5m", envOf(checker, main), envOf(checker, sub))
	}
}

// A run whose gateway token carries the pdw route (INTELLIGENCE_RUNNER_PDW=on) starts its agents
// with the pdw CLI pointed at the gateway's /pdw/ route through the runner's relay, signed in with
// the relay's placeholder: the relay puts the run's gateway token in its place, and the gateway
// swaps that for the run's own PDW child token, so no PDW credential, nor the gateway token, is in
// an agent's environment. Without the route the agents get no PDW settings at all, whatever the
// image had.
func TestPaseoEnvPointsPDWAtTheGateway(t *testing.T) {
	t.Parallel()
	cfg := func(pdw string) *Config {
		env := map[string]string{EnvRunID: testRun, EnvRepo: "https://github.com/example-org/example-repo", EnvBranch: "wf-task-1", EnvPDW: pdw}
		c, err := ConfigFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		c.IO, c.Work = filepath.Join(root, "io"), filepath.Join(root, "work")
		c.Environ = []string{"PATH=/usr/bin", "INTELLIGENCE_GATEWAY_URL=https://gateway.example.com:8443/", "PDW_API_URL=https://stale.example.com",
			"NO_PROXY=localhost,gateway.example.com"}
		c.relay = "127.0.0.1:41234"
		return &c
	}
	env := cfg("on").paseoEnv()
	for _, kv := range []string{"PDW_API_URL=http://127.0.0.1:41234/pdw", "PDW_SECRET_TOKEN=" + RelayPlaceholder,
		"PDW_CLIENT_NAME=intelligence-run", "PDW_NO_AUTO_UPDATE=1", "INTELLIGENCE_GATEWAY_URL=http://127.0.0.1:41234",
		"INTELLIGENCE_GATEWAY_PROXY=127.0.0.1:41234", "INTELLIGENCE_RUN_TOKEN=" + RelayPlaceholder,
		"NO_PROXY=localhost,gateway.example.com,127.0.0.1,::1"} {
		if !envHas(env, kv) {
			t.Errorf("with the pdw route the agents lack %s", kv)
		}
	}
	if envHas(env, "PDW_API_URL=https://stale.example.com") {
		t.Error("the image's PDW_API_URL survived")
	}
	for _, e := range cfg("").paseoEnv() {
		if strings.HasPrefix(e, "PDW_") {
			t.Errorf("without the pdw route the agents got %s", e)
		}
	}
	// SSH sessions and proxy secrets go through the relay too, with or without PDW.
	for _, pdw := range []string{"on", ""} {
		for _, kv := range []string{"INTELLIGENCE_SSH_URL=http://127.0.0.1:41234/ssh", "INTELLIGENCE_SECRETS_URL=http://127.0.0.1:41234/secrets"} {
			if !envHas(cfg(pdw).paseoEnv(), kv) {
				t.Errorf("pdw %q: the agents lack %s", pdw, kv)
			}
		}
	}
}

// superviseUntilReady runs Supervise on c until it reports ready, then stops it.
func superviseUntilReady(t *testing.T, c *Config) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Supervise(ctx, c) }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if s, err := ReadStatus(c.IO); err == nil && s.Phase == PhaseReady {
			break
		} else if err == nil && s.Phase == PhaseFailed {
			t.Fatalf("failed: %s", s.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("never ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A run whose gateway token carries the pdw route starts its agents as a host's do: told, in the
// user-level instructions Claude Code (~/.claude/CLAUDE.md), Codex (~/.codex/AGENTS.md) and
// Antigravity (~/.gemini/GEMINI.md) read at every start, to read the start-here skill through
// their pdw at their first substantive turn. The repository's own AGENTS.md need not say it. The
// reminder replaces any older copy (a restarted container keeps its home), names no credential,
// and says what PDW's refusals mean, so an agent neither stalls on them nor reaches for another
// login. A run without the route gets none.
func TestSuperviseWritesThePDWStartupReminder(t *testing.T) {
	t.Parallel()
	c := testConfig(t, "")
	c.PDW = true
	stale := filepath.Join(c.Work, "home", ".claude", "CLAUDE.md")
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("an older reminder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	superviseUntilReady(t, c)
	for _, f := range StartupFiles {
		b, err := os.ReadFile(filepath.Join(c.Work, "home", f))
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		s := string(b)
		if s != PDWStartup {
			t.Errorf("%s holds %q, want the PDW startup reminder", f, s)
		}
	}
	for _, want := range []string{`pdw call skills__skill_read --output text --data '{"name":"start-here","format":"markdown"}'`, "End of start-here.",
		"intelligence_approval_pending", "never ask for a PDW token", "not curl", "no separate check of its last line",
		"do not retry it in a loop", "intelligence_forbidden"} {
		if !strings.Contains(PDWStartup, want) {
			t.Errorf("the startup reminder lacks %q", want)
		}
	}
	if Redact(PDWStartup) != PDWStartup || strings.Contains(PDWStartup, "igt_") || strings.Contains(PDWStartup, "irt_") {
		t.Error("the startup reminder carries a token")
	}

	off := testConfig(t, "")
	superviseUntilReady(t, off)
	for _, f := range StartupFiles {
		if _, err := os.Stat(filepath.Join(off.Work, "home", f)); !os.IsNotExist(err) {
			t.Errorf("a run without the pdw route has %s (%v)", f, err)
		}
	}
}
