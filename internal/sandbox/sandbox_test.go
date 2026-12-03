package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type recordedCall struct {
	name string
	args []string
}

type fakeRunner struct {
	calls     []recordedCall
	runFunc   func(ctx context.Context, name string, args ...string) ([]byte, error)
	execFunc  func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) (int, error)
	execCalls []recordedCall
}

func (f *fakeRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, recordedCall{name: name, args: append([]string(nil), args...)})
	if f.runFunc != nil {
		return f.runFunc(ctx, name, args...)
	}
	return nil, nil
}

func (f *fakeRunner) ExecInteractive(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) (int, error) {
	f.execCalls = append(f.execCalls, recordedCall{name: name, args: append([]string(nil), args...)})
	if f.execFunc != nil {
		return f.execFunc(ctx, stdin, stdout, stderr, name, args...)
	}
	return 0, nil
}

func TestContainerName(t *testing.T) {
	t.Parallel()
	id := "12345678-9abc-def0-1234-56789abcdef0"
	got := ContainerName(id)
	if got != "intelligence-sbx-123456789abc" {
		t.Fatalf("ContainerName(%q) = %q, want intelligence-sbx-123456789abc", id, got)
	}
	if ContainerName(id) != got {
		t.Fatal("ContainerName should be deterministic")
	}
}

func TestValidateImage(t *testing.T) {
	t.Parallel()
	valid := []string{
		"intelligence-sandbox:latest",
		"ghcr.io/example/intelligence-sandbox:v1.2.3",
		"registry.example.com:5000/img@sha256:abcdef0123456789",
		"debian:bookworm-slim",
	}
	for _, img := range valid {
		if err := ValidateImage(img); err != nil {
			t.Errorf("ValidateImage(%q) unexpected error: %v", img, err)
		}
	}
	invalid := []string{
		"",
		"-evil",
		"img with space",
		"img;rm -rf /",
		"img$(whoami)",
		strings.Repeat("a", 257),
	}
	for _, img := range invalid {
		if err := ValidateImage(img); err == nil {
			t.Errorf("ValidateImage(%q) expected error, got nil", img)
		}
	}
}

func TestFindGitCommonDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mainGit := filepath.Join(root, "repo", ".git")
	wtGit := filepath.Join(mainGit, "worktrees", "wt1")
	workDir := filepath.Join(root, "worktrees", "wt1")
	for _, d := range []string{wtGit, workDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wtGit, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".git"), []byte("gitdir: "+wtGit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := FindGitCommonDir(workDir)
	if got != mainGit {
		t.Fatalf("FindGitCommonDir(%q) = %q, want %q", workDir, got, mainGit)
	}

	plain := t.TempDir()
	if got := FindGitCommonDir(plain); got != "" {
		t.Fatalf("FindGitCommonDir(non-git) = %q, want empty", got)
	}
}

func TestProbe(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{
		runFunc: func(_ context.Context, name string, args ...string) ([]byte, error) {
			return []byte("29.10.1\n"), nil
		},
	}
	paseoCfg := filepath.Join(t.TempDir(), "config.json")
	m := &Manager{Runner: r, DefaultImage: "custom:1", PaseoConfigPath: paseoCfg}

	// Docker OK, but no Paseo providers configured -> Available=false with actionable Error.
	cap := m.Probe(context.Background())
	if cap.Available || cap.Runtime != "docker" || len(cap.Providers) != 0 || !strings.Contains(cap.Error, "setup-paseo") {
		t.Fatalf("expected unavailable capability without setup-paseo, got %+v", cap)
	}

	// Configure claude via SetupPaseoConfig -> Available=true with Providers=["claude"].
	if err := SetupPaseoConfig(paseoCfg, "intelligence", "claude"); err != nil {
		t.Fatalf("SetupPaseoConfig: %v", err)
	}
	cap = m.Probe(context.Background())
	if !cap.Available || cap.Runtime != "docker" || cap.DefaultImage != "custom:1" || cap.Error != "" || !slices.Equal(cap.Providers, []string{"claude"}) {
		t.Fatalf("unexpected capability with claude wrapped: %+v", cap)
	}

	// Docker unreachable -> Available=false with docker error.
	r.runFunc = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte("Cannot connect to the Docker daemon"), errors.New("exit status 1")
	}
	cap = m.Probe(context.Background())
	if cap.Available || cap.Error == "" {
		t.Fatalf("expected unavailable capability with error, got %+v", cap)
	}
}

func TestCreateLookupAndRemove(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	workDir := filepath.Join(t.TempDir(), "wt")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(homeDir, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}

	var runArgs []string
	r := &fakeRunner{
		runFunc: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "inspect" {
				return nil, errors.New("No such object")
			}
			if len(args) > 0 && args[0] == "run" {
				runArgs = append([]string(nil), args...)
				return []byte("abcdef1234567890abcdef1234567890\n"), nil
			}
			return nil, nil
		},
	}
	fixedNow := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	m := &Manager{
		StateDir:     stateDir,
		HomeDir:      homeDir,
		DefaultImage: "intelligence-sandbox:latest",
		Runner:       r,
		Now:          func() time.Time { return fixedNow },
	}

	sid := "11111111-2222-3333-4444-555555555555"
	meta, err := m.Create(context.Background(), CreateOpts{
		SessionID: sid,
		WorkDir:   workDir,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if meta.ContainerName != "intelligence-sbx-111111112222" {
		t.Fatalf("ContainerName = %q", meta.ContainerName)
	}
	if meta.ContainerID != "abcdef1234567890abcdef1234567890" {
		t.Fatalf("ContainerID = %q", meta.ContainerID)
	}
	if meta.Image != "intelligence-sandbox:latest" {
		t.Fatalf("Image = %q", meta.Image)
	}

	// Verify hardened flags and same-path bind mount.
	joined := strings.Join(runArgs, " ")
	for _, want := range []string{
		"--init",
		"--cap-drop ALL",
		"--security-opt no-new-privileges",
		"--pids-limit 512",
		"--label intelligence.managed=true",
		"--label intelligence.sandbox=" + sid,
		"-v " + workDir + ":" + workDir + ":rw",
		"-w " + workDir,
		"-e DISABLE_AUTOUPDATER=1",
		"-v " + filepath.Join(homeDir, ".claude") + ":" + filepath.Join(homeDir, ".claude") + ":rw",
		"intelligence-sandbox:latest sleep infinity",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("docker run args missing %q:\n%s", want, joined)
		}
	}

	// LookupByCwd: exact match, subdir match, sibling non-match.
	found, ok, err := m.LookupByCwd(workDir)
	if err != nil || !ok || found.SessionID != sid {
		t.Fatalf("LookupByCwd(exact) = (%+v, %v, %v)", found, ok, err)
	}
	found, ok, err = m.LookupByCwd(filepath.Join(workDir, "sub", "dir"))
	if err != nil || !ok || found.SessionID != sid {
		t.Fatalf("LookupByCwd(subdir) = (%+v, %v, %v)", found, ok, err)
	}
	if _, ok, err := m.LookupByCwd(workDir + "2"); err != nil || ok {
		t.Fatalf("LookupByCwd(sibling prefix) should not match, got ok=%v err=%v", ok, err)
	}

	// Remove cleans up container and metadata.
	if err := m.Remove(context.Background(), RemoveOpts{SessionID: sid}); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, ok, err := m.LookupByCwd(workDir); err != nil || ok {
		t.Fatalf("after Remove, LookupByCwd should be false, got ok=%v err=%v", ok, err)
	}
	last := r.calls[len(r.calls)-1]
	if last.name != "docker" || !slices.Equal(last.args, []string{"rm", "-f", "intelligence-sbx-111111112222"}) {
		t.Fatalf("unexpected docker rm call: %+v", last)
	}
}

func TestCreateIdempotentReuseStoppedContainer(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	started := false
	r := &fakeRunner{
		runFunc: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch args[0] {
			case "inspect":
				return []byte("deadbeef1234 false\n"), nil
			case "start":
				started = true
				return nil, nil
			case "run":
				t.Fatal("should not call docker run when container already exists")
			}
			return nil, nil
		},
	}
	m := &Manager{StateDir: stateDir, HomeDir: t.TempDir(), Runner: r}
	meta, err := m.Create(context.Background(), CreateOpts{
		SessionID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		WorkDir:   workDir,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !started {
		t.Fatal("expected docker start for stopped container")
	}
	if meta.ContainerID != "deadbeef1234" {
		t.Fatalf("ContainerID = %q, want deadbeef1234", meta.ContainerID)
	}
}

func TestCreateAuthProxyMode(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	var runArgs []string
	r := &fakeRunner{
		runFunc: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if args[0] == "inspect" {
				return nil, errors.New("not found")
			}
			if args[0] == "run" {
				runArgs = append([]string(nil), args...)
				return []byte("cid123\n"), nil
			}
			return nil, nil
		},
	}
	m := &Manager{
		StateDir:     stateDir,
		HomeDir:      homeDir,
		AuthProxyURL: "http://127.0.0.1:8080/anthropic",
		Runner:       r,
	}
	if _, err := m.Create(context.Background(), CreateOpts{
		SessionID: "22222222-3333-4444-5555-666666666666",
		WorkDir:   t.TempDir(),
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	joined := strings.Join(runArgs, " ")
	if !strings.Contains(joined, "-e ANTHROPIC_BASE_URL=http://127.0.0.1:8080/anthropic") {
		t.Fatalf("missing ANTHROPIC_BASE_URL in %s", joined)
	}
	if strings.Contains(joined, filepath.Join(homeDir, ".claude")) {
		t.Fatalf("auth proxy mode should not mount host ~/.claude: %s", joined)
	}
}

func TestExecSandboxedVsHost(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	r := &fakeRunner{
		runFunc: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if args[0] == "inspect" {
				return nil, errors.New("not found")
			}
			return []byte("cid999\n"), nil
		},
	}
	m := &Manager{StateDir: stateDir, HomeDir: t.TempDir(), Runner: r}
	sid := "33333333-4444-5555-6666-777777777777"
	if _, err := m.Create(context.Background(), CreateOpts{SessionID: sid, WorkDir: workDir}); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	env := []string{
		"PASEO_AGENT_ID=ag_123",
		"TERM=xterm-256color",
		"SECRET_HOST_TOKEN=do-not-forward",
	}
	code, err := m.Exec(context.Background(), workDir, "claude", []string{"--version"}, env, nil, &out, &errBuf)
	if err != nil || code != 0 {
		t.Fatalf("Exec sandboxed: code=%d err=%v", code, err)
	}
	if len(r.execCalls) != 1 {
		t.Fatalf("expected 1 exec call, got %d", len(r.execCalls))
	}
	call := r.execCalls[0]
	if call.name != "docker" {
		t.Fatalf("expected docker exec, got %q", call.name)
	}
	joined := strings.Join(call.args, " ")
	if !strings.Contains(joined, "exec -i -w "+workDir) ||
		!strings.Contains(joined, "-e PASEO_AGENT_ID=ag_123") ||
		!strings.Contains(joined, "intelligence-sbx-333333334444 claude --version") {
		t.Fatalf("unexpected docker exec args: %s", joined)
	}
	if strings.Contains(joined, "SECRET_HOST_TOKEN") {
		t.Fatalf("non-allowlisted env var leaked into docker exec: %s", joined)
	}

	// Non-sandboxed cwd runs binary directly.
	otherDir := t.TempDir()
	code, err = m.Exec(context.Background(), otherDir, "claude", []string{"--version"}, env, nil, &out, &errBuf)
	if err != nil || code != 0 {
		t.Fatalf("Exec host: code=%d err=%v", code, err)
	}
	if len(r.execCalls) != 2 || r.execCalls[1].name != "claude" {
		t.Fatalf("expected direct host exec of claude, got %+v", r.execCalls[1])
	}
}

func TestSetupPaseoConfig(t *testing.T) {
	t.Parallel()
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	initial := `{"version":1,"agents":{"resumeOnStartup":true,"providers":{"muse":{"enabled":false}}}}`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetupPaseoConfig(cfgPath, "intelligence", "claude"); err != nil {
		t.Fatalf("SetupPaseoConfig: %v", err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	agents := doc["agents"].(map[string]any)
	if agents["resumeOnStartup"] != true {
		t.Fatalf("existing key lost: %+v", agents)
	}
	providers := agents["providers"].(map[string]any)
	if providers["muse"] == nil {
		t.Fatal("existing provider entry lost")
	}
	claude := providers["claude"].(map[string]any)
	cmd := claude["command"].([]any)
	got := make([]string, len(cmd))
	for i, v := range cmd {
		got[i] = v.(string)
	}
	want := []string{"intelligence", "sandbox", "exec", "--", "claude"}
	if !slices.Equal(got, want) {
		t.Fatalf("claude.command = %v, want %v", got, want)
	}
}

func TestCreateMountsIntelligenceWritableHomeAndRestartPolicy(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	workDir := t.TempDir()
	fakeBin := filepath.Join(t.TempDir(), "intelligence")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(homeDir, ".config", "intelligence"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(homeDir, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}

	var runArgs []string
	r := &fakeRunner{
		runFunc: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "inspect" {
				return nil, errors.New("not found")
			}
			if len(args) > 0 && args[0] == "run" {
				runArgs = append([]string(nil), args...)
				return []byte("cid-m123\n"), nil
			}
			return nil, nil
		},
	}
	m := &Manager{
		StateDir:        stateDir,
		HomeDir:         homeDir,
		IntelligenceBin: fakeBin,
		Runner:          r,
	}
	if _, err := m.Create(context.Background(), CreateOpts{
		SessionID: "44444444-5555-6666-7777-888888888888",
		WorkDir:   workDir,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	joined := strings.Join(runArgs, " ")
	wantTmpfs := "--tmpfs " + homeDir + ":rw,nosuid,uid="
	for _, want := range []string{
		"--restart unless-stopped",
		"--network host",
		wantTmpfs,
		"-v " + fakeBin + ":/usr/local/bin/intelligence:ro",
		"-v " + filepath.Join(homeDir, ".config", "intelligence") + ":" + filepath.Join(homeDir, ".config", "intelligence") + ":ro",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("docker run args missing %q:\n%s", want, joined)
		}
	}
	// tmpfs at $HOME must precede bind mounts under $HOME so Docker overlays them cleanly.
	tmpfsIdx := strings.Index(joined, wantTmpfs)
	claudeIdx := strings.Index(joined, filepath.Join(homeDir, ".claude"))
	if tmpfsIdx < 0 || claudeIdx < 0 || tmpfsIdx > claudeIdx {
		t.Errorf("expected --tmpfs $HOME before ~/.claude bind mount:\n%s", joined)
	}
}

func TestExecRecoversStoppedContainerAndForwardsIntelligenceEnv(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	running := false
	started := false
	r := &fakeRunner{
		runFunc: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch args[0] {
			case "inspect":
				if len(args) >= 3 && strings.Contains(args[2], ".Id") {
					return nil, errors.New("not found")
				}
				if running {
					return []byte("true\n"), nil
				}
				return []byte("false\n"), nil
			case "run":
				return []byte("cid-recov\n"), nil
			case "start":
				started = true
				running = true
				return nil, nil
			}
			return nil, nil
		},
	}
	m := &Manager{StateDir: stateDir, HomeDir: t.TempDir(), Runner: r}
	sid := "55555555-6666-7777-8888-999999999999"
	if _, err := m.Create(context.Background(), CreateOpts{SessionID: sid, WorkDir: workDir}); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	env := []string{
		"PASEO_AGENT_ID=ag_recov",
		"INTELLIGENCE_URL=https://intelligence.example.com",
		"UNRELATED_SECRET=nope",
	}
	code, err := m.Exec(context.Background(), workDir, "claude", []string{"--version"}, env, nil, &out, &errBuf)
	if err != nil || code != 0 {
		t.Fatalf("Exec: code=%d err=%v", code, err)
	}
	if !started {
		t.Fatal("expected Exec to docker start stopped container before docker exec")
	}
	if len(r.execCalls) != 1 {
		t.Fatalf("expected 1 docker exec call, got %d", len(r.execCalls))
	}
	joined := strings.Join(r.execCalls[0].args, " ")
	if !strings.Contains(joined, "-e INTELLIGENCE_URL=https://intelligence.example.com") {
		t.Fatalf("expected INTELLIGENCE_URL forwarded in %s", joined)
	}
	if strings.Contains(joined, "UNRELATED_SECRET") {
		t.Fatalf("unexpected secret leaked in %s", joined)
	}
}

// An agent on a devbox carries the US agent proxy's env (hostclient.AgentProxyEnv); in a sandbox
// (host network) its CLI gets the same, so its provider traffic never leaves the box directly.
func TestShouldForwardEnvForwardsTheAgentProxy(t *testing.T) {
	t.Parallel()
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "grpc_proxy",
		"NO_PROXY", "no_proxy", "NODE_USE_ENV_PROXY"} {
		if !shouldForwardEnv(k) {
			t.Errorf("%s is not forwarded into the sandbox", k)
		}
	}
	for _, k := range []string{"ALL_PROXY", "SSH_AUTH_SOCK", "UNRELATED_SECRET"} {
		if shouldForwardEnv(k) {
			t.Errorf("%s is forwarded", k)
		}
	}
}
