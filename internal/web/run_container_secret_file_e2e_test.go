package web

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Disposable fixture values: never real secrets.
const (
	secretFileValueA = "fixture-value-run-a-0123456789"
	secretFileValueB = "fixture-value-run-b-9876543210"
)

// storeFixtureSecret stores value as run's launch secret name, sealed as the server seals one.
func storeFixtureSecret(t *testing.T, d dbtest.DB, runID string, account int64, name, value string) {
	t.Helper()
	box := testSecretBox(t)
	var id string
	if err := d.Owner.QueryRow(t.Context(), `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	// the additional data binds the ciphertext to its row (workflow.secretAAD)
	aad := "intelligence/workflow_run_secrets/v1\x00" + id + "\x00" + runID + "\x00" + strconv.FormatInt(account, 10)
	sealed, err := box.Seal([]byte(value), aad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_secrets (id, run_id, account_id, source, name, status, ciphertext, stored_by, stored_at, expires_at)
		VALUES ($1, $2, $3, 'launch', $4, 'stored', $5, 'zach', now(), now() + interval '1 hour')`, id, runID, account, name, sealed); err != nil {
		t.Fatal(err)
	}
}

// The supported way for a V2 run's agents to put a secret in a file, end to end: a real server and
// the host's agent socket, a run container whose agents fetch with `intelligence secret get
// --to-file <file name>`. The file lands only in the run's private in-memory directory: the
// checkout, io and HOME are refused before any fetch; a checkpoint of the run's unrelated work
// (which carries the checkout's untracked files) holds no secret, so a restart from it brings none
// back; another run's container neither sees the file nor fetches this run's secrets; and the
// directory goes with the container.
func TestRunContainerSecretFilesStayPrivate(t *testing.T) {
	t.Parallel()
	s3 := newFakeS3(t)
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.RunCheckpoints = s3.store(); c.SecretBox = testSecretBox(t) })
	publishTestImage(t, d, testImageDigest)
	acct := h.fixture.acct
	key := keyOf(t, h, "host-a")
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	var wf string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, acct.ID); err != nil {
		t.Fatal(err)
	}
	newRun := func() string {
		var id string
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
			VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, acct.ID, wf).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	runA, runB := newRun(), newRun()
	storeFixtureSecret(t, d, runA, acct.ID, "Stripe API key", secretFileValueA)
	storeFixtureSecret(t, d, runB, acct.ID, "Stripe API key", secretFileValueB)
	fetches := func(run string) int {
		var n int
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_secret_fetches WHERE run_id = $1`, run).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	root := t.TempDir()
	src, bare := filepath.Join(root, "src"), filepath.Join(root, "app.git")
	e2eGit(t, root, "init", "-q", "-b", "main", src)
	_ = os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644)
	e2eGit(t, src, "add", ".")
	e2eGit(t, src, "commit", "-q", "-m", "first")
	e2eGit(t, root, "clone", "-q", "--bare", src, bare)
	repo := (&url.URL{Scheme: "file", Path: bare}).String()

	eng := &fakeEngine{t: t, daemon: paseotest.New(t, e2eDaemonToken), specs: map[string]runner.ContainerSpec{},
		stops: map[string]context.CancelFunc{}, dones: map[string]chan struct{}{}, runs: map[string]string{}}
	nw := &fakeNetwork{created: map[string]int{}, removed: map[string]int{}}
	state, err := os.MkdirTemp("", "ir")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	m, err := runner.NewManager(runner.HostConfig{StateDir: state, Server: srv.URL, Key: func() (string, error) { return key, nil },
		Client: s3.srv.Client(), Engine: eng, Network: nw, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		GitName: "Run", GitEmail: "run@example.com", ReadyTimeout: 30 * time.Second, Heartbeat: time.Hour, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	ctx := t.Context()
	spec := func(run string, gen int) runner.CreateSpec {
		return runner.CreateSpec{RunID: run, Generation: gen, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
			Repo: repo, Branch: "wf-task-1", Providers: []string{"claude"}, CPUs: 2, MemoryMB: 4096}
	}
	resA, err := m.Create(ctx, spec(runA, 0))
	if err != nil {
		t.Fatal(err)
	}

	// The container's spec: the secret directory is in its /tmp tmpfs (no exec), nowhere else.
	s := eng.specs[resA.Container]
	if s.Env[runner.EnvSecretDir] != runner.SecretDir {
		t.Fatalf("the container's %s is %q, want %s", runner.EnvSecretDir, s.Env[runner.EnvSecretDir], runner.SecretDir)
	}
	inTmpfs := false
	for _, tmp := range s.Tmpfs {
		target, opts, _ := strings.Cut(tmp, ":")
		if strings.HasPrefix(runner.SecretDir, target+"/") && !slices.Contains(strings.Split(opts, ","), "exec") {
			inTmpfs = true
		}
	}
	for _, mt := range s.Mounts {
		if strings.HasPrefix(runner.SecretDir, mt.Target+"/") {
			t.Fatalf("the secret directory is on the mount %s", mt.Target)
		}
	}
	if !inTmpfs {
		t.Fatalf("the secret directory %s is on no tmpfs: %v", runner.SecretDir, s.Tmpfs)
	}

	// An agent in a container: its environment as the runner started its Paseo daemon with, and
	// `intelligence secret`. The stand-in tmpfs counts as in memory, as the real one is.
	agent := func(container string) func(args ...string) (int, string) {
		eng.mu.Lock()
		env := map[string]string{}
		for _, kv := range eng.agentEnv[container] {
			k, v, _ := strings.Cut(kv, "=")
			env[k] = v
		}
		eng.mu.Unlock()
		eng.tmpfsMu.Lock()
		tmpRoot := eng.tmpfs[container]
		eng.tmpfsMu.Unlock()
		opts := workflow.SecretCLIOptions{RAMBacked: func(dir string) (bool, error) {
			return strings.HasPrefix(dir, tmpRoot+"/"), nil
		}}
		return func(args ...string) (int, string) {
			t.Helper()
			var out, errb bytes.Buffer
			code := workflow.SecretCLIWith(ctx, opts, args, func(k string) string { return env[k] }, strings.NewReader(""), &out, &errb, nil,
				func(io.Writer) bool { return true })
			all := out.String() + errb.String()
			if strings.Contains(all, secretFileValueA) || strings.Contains(all, secretFileValueB) {
				t.Fatalf("secret %v printed a value", args)
			}
			return code, all
		}
	}
	runDir := func(run string) string { return filepath.Join(state, strings.ReplaceAll(run, "-", "")[:12]) }
	secretDir := func(container string) string {
		eng.tmpfsMu.Lock()
		defer eng.tmpfsMu.Unlock()
		return filepath.Join(eng.tmpfs[container], strings.TrimPrefix(runner.SecretDir, "/"))
	}
	work := filepath.Join(runDir(runA), "work", "app")
	ioDir := filepath.Join(runDir(runA), "io")
	home := filepath.Join(runDir(runA), "work", "home")
	a := agent(resA.Container)

	// Accidental places are refused before the secret is fetched.
	for _, target := range []string{filepath.Join(work, ".env"), filepath.Join(work, "stripe.key"), filepath.Join(ioDir, "stripe.key"),
		filepath.Join(home, "stripe.key"), "app/stripe.key"} {
		if code, out := a("get", "--run", runA, "--to-file", target, "Stripe API key"); code == 0 || !strings.Contains(out, "private directory") {
			t.Fatalf("--to-file %s = %d %q", target, code, out)
		}
		if _, err := os.Lstat(target); err == nil {
			t.Fatalf("%s was written", target)
		}
	}
	if n := fetches(runA); n != 0 {
		t.Fatalf("%d fetches for refused places", n)
	}

	// The run's unrelated work: a commit and uncommitted, untracked files.
	_ = os.WriteFile(filepath.Join(work, "feature.go"), []byte("package app\n"), 0o644)
	e2eGit(t, work, "add", "feature.go")
	e2eGit(t, work, "commit", "-q", "-m", "feature")
	_ = os.WriteFile(filepath.Join(work, "wip.txt"), []byte("half done\n"), 0o644)

	// The supported path: a file name, through the real agent socket.
	code, out := a("get", "--run", runA, "--to-file", "stripe.key", "Stripe API key")
	file := filepath.Join(secretDir(resA.Container), "stripe.key")
	if code != 0 || !strings.Contains(out, "stripe.key") {
		t.Fatalf("get --to-file stripe.key = %d %q", code, out)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != secretFileValueA {
		t.Fatalf("%s: %v", file, err)
	}
	if fi, _ := os.Lstat(file); fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v", fi.Mode())
	}
	if fi, _ := os.Lstat(secretDir(resA.Container)); fi.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode %v", fi.Mode())
	}
	// Fetching again replaces it whole; the directory holds just the one file.
	if code, out := a("get", "--run", runA, "--to-file", "stripe.key", "Stripe API key"); code != 0 {
		t.Fatalf("replacing: %d %q", code, out)
	}
	if ents, _ := os.ReadDir(secretDir(resA.Container)); len(ents) != 1 {
		t.Fatalf("the directory holds %d entries", len(ents))
	}
	if n := fetches(runA); n != 2 {
		t.Fatalf("%d fetches recorded, want 2", n)
	}
	if code, out := a("dir"); code != 0 || strings.TrimSpace(out) != secretDir(resA.Container) {
		t.Fatalf("secret dir = %d %q", code, out)
	}

	// Brokered credentials stay proxy-only: the agent socket forwards no secret broker route.
	sockClient := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dl net.Dialer
		return dl.DialContext(ctx, "unix", filepath.Join(ioDir, runner.AgentSockName))
	}}}
	for _, p := range []string{"/v1/fetch", "/v1/proxy", "/secrets/acme%2FAPIFY_TOKEN/"} {
		resp, err := sockClient.Post("http://agent"+p, "application/json", strings.NewReader(`{"name":"acme/APIFY_TOKEN"}`))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			t.Fatalf("the agent socket forwarded %s: %d", p, resp.StatusCode)
		}
	}

	// A checkpoint takes the unrelated work and no secret.
	step := 1
	if _, err := m.Checkpoint(ctx, runA, "next", &step); err != nil {
		t.Fatal(err)
	}
	checkpointed := func() (secret, work bool) {
		s3.mu.Lock()
		defer s3.mu.Unlock()
		for _, b := range s3.objects {
			secret = secret || bytes.Contains(b, []byte(secretFileValueA)) || bytes.Contains(b, []byte(secretFileValueB))
			work = work || bytes.Contains(b, []byte("half done"))
		}
		return secret, work
	}
	if secret, work := checkpointed(); secret || !work {
		t.Fatalf("checkpoint: secret %v, unrelated work %v; want only the work", secret, work)
	}

	// Another run's container on the same host: its own directory, without run A's file, and no
	// way from it (or from A) to the other run's secrets.
	resB, err := m.Create(ctx, spec(runB, 0))
	if err != nil {
		t.Fatal(err)
	}
	b := agent(resB.Container)
	if secretDir(resB.Container) == secretDir(resA.Container) {
		t.Fatal("two runs share a secret directory")
	}
	if _, err := os.Lstat(filepath.Join(secretDir(resB.Container), "stripe.key")); err == nil {
		t.Fatal("run B sees run A's secret file")
	}
	if code, out := b("get", "--run", runA, "--to-file", "stripe.key", "Stripe API key"); code == 0 || !strings.Contains(out, runB) {
		t.Fatalf("run B fetching run A's secret = %d %q", code, out)
	}
	if code, out := a("get", "--run", runB, "--to-file", "b.key", "Stripe API key"); code == 0 {
		t.Fatalf("run A fetching run B's secret = %d %q", code, out)
	}
	if code, out := b("get", "--run", runB, "--to-file", "stripe.key", "Stripe API key"); code != 0 {
		t.Fatalf("run B's own = %d %q", code, out)
	}
	if got, _ := os.ReadFile(file); string(got) != secretFileValueA {
		t.Fatal("run B's fetch touched run A's file")
	}
	if fetches(runA) != 2 || fetches(runB) != 1 {
		t.Fatalf("fetches: A %d, B %d", fetches(runA), fetches(runB))
	}

	// Run A's container is lost with its volume and restarts from the checkpoint: the work comes
	// back, the secret file does not (fetch it again).
	eng.stop(resA.Container, true)
	if _, err := os.Stat(file); err == nil {
		t.Fatal("the secret file outlived its container")
	}
	if err := os.RemoveAll(filepath.Join(runDir(runA), "work")); err != nil {
		t.Fatal(err)
	}
	resA1, err := m.Create(ctx, spec(runA, 1))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(work, "wip.txt")); err != nil || string(got) != "half done\n" {
		t.Fatal("the unrelated work was not restored")
	}
	if ents, err := os.ReadDir(secretDir(resA1.Container)); err != nil || len(ents) != 0 {
		t.Fatalf("the restarted container's secret directory: %d entries, %v; want empty", len(ents), err)
	}
	a1 := agent(resA1.Container)
	if code, out := a1("get", "--run", runA, "--to-file", "stripe.key", "Stripe API key"); code != 0 {
		t.Fatalf("fetching again after the restart = %d %q", code, out)
	}

	// Teardown: the last checkpoint holds no secret, and the directory goes with the container.
	if _, err := m.Remove(ctx, runA, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(secretDir(resA1.Container)); err == nil {
		t.Fatal("the secret directory outlived the container's removal")
	}
	if secret, _ := checkpointed(); secret {
		t.Fatal("a checkpoint holds a secret value")
	}
	if _, err := m.Remove(ctx, runB, true); err != nil {
		t.Fatal(err)
	}
	if secret, _ := checkpointed(); secret {
		t.Fatal("run B's last checkpoint holds a secret value")
	}
}
