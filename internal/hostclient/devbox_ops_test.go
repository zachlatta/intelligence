package hostclient

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

func genSSHPubKey(t *testing.T) (keyLine, fingerprint string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(spub))), ssh.FingerprintSHA256(spub)
}

func makeBareRepo(t *testing.T) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "org", "app.git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		if dir != "" {
			cmd.Dir = dir
		}
		cmd.Env = append(cleanHomeEnv(os.Environ(), t.TempDir()), "GIT_TEMPLATE_DIR="+gittest.Template(t),
			"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("", "init", "--bare", "-b", "main", bare)
	work := filepath.Join(t.TempDir(), "seed")
	run("", "clone", bare, work)
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "README.md")
	run(work, "commit", "-m", "initial")
	run(work, "push", "origin", "main")
	return bare
}

func TestWriteDevboxKnownHostsPreservesManualEntriesAndPrunes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	managed := filepath.Join(dir, "config", DevboxKnownHostsFileName)
	sshKH := filepath.Join(dir, ".ssh", "known_hosts")
	if err := os.MkdirAll(filepath.Dir(sshKH), 0o700); err != nil {
		t.Fatal(err)
	}
	manualKey, _ := genSSHPubKey(t)
	boxKey, _ := genSSHPubKey(t)
	if err := os.WriteFile(sshKH, []byte("manual-host "+manualKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := WriteDevboxKnownHosts(managed, sshKH, []KnownHost{
		{Host: "devbox-1", PublicKey: boxKey, IP: "192.0.2.10", Domain: "tailnet.example.com"},
	}); err != nil {
		t.Fatalf("WriteDevboxKnownHosts: %v", err)
	}
	gotManaged, err := os.ReadFile(managed)
	if err != nil {
		t.Fatal(err)
	}
	wantLine := "devbox-1,devbox-1.tailnet.example.com,192.0.2.10 " + boxKey
	if !strings.Contains(string(gotManaged), wantLine) {
		t.Fatalf("managed file missing %q:\n%s", wantLine, gotManaged)
	}
	gotKH, err := os.ReadFile(sshKH)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotKH), "manual-host "+manualKey) || !strings.Contains(string(gotKH), wantLine) {
		t.Fatalf("known_hosts missing manual or devbox entry:\n%s", gotKH)
	}

	// Pruning active devboxes removes the managed block while keeping manual entries intact.
	if err := WriteDevboxKnownHosts(managed, sshKH, nil); err != nil {
		t.Fatalf("WriteDevboxKnownHosts(nil): %v", err)
	}
	gotKH, err = os.ReadFile(sshKH)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotKH), "manual-host "+manualKey) || strings.Contains(string(gotKH), "devbox-1") {
		t.Fatalf("known_hosts after prune:\n%s", gotKH)
	}
}

func TestDevboxSyncSSHRefusedOnRegularHostAndWorksOnDevbox(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })

	fleetKey, _ := genSSHPubKey(t)
	hostKey, hostFP := genSSHPubKey(t)
	args, _ := json.Marshal(DevboxSyncSSHArgs{AuthorizedKeys: []string{fleetKey}})

	// Non-devbox host refuses devbox_sync_ssh.
	if _, err := w.Execute(t.Context(), Command{ID: "ssh-1", Kind: DevboxSyncSSHKind, Args: args}); err == nil {
		t.Fatal("non-devbox accepted devbox_sync_ssh")
	}

	home := t.TempDir()
	hostKeyFile := filepath.Join(t.TempDir(), "ssh_host_ed25519_key.pub")
	if err := os.WriteFile(hostKeyFile, []byte(hostKey+" root@box\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.DevboxOps = &DevboxOps{Home: home, HostKeyPath: hostKeyFile}
	res, err := w.Execute(t.Context(), Command{ID: "ssh-2", Kind: DevboxSyncSSHKind, Args: args})
	if err != nil {
		t.Fatalf("devbox_sync_ssh: %v", err)
	}
	if res.SSHHostKey != hostKey || res.SSHFingerprint != hostFP {
		t.Fatalf("returned host key = %q %q, want %q %q", res.SSHHostKey, res.SSHFingerprint, hostKey, hostFP)
	}
	raw, err := os.ReadFile(filepath.Join(home, ".ssh", "authorized_keys"))
	if err != nil || !strings.Contains(string(raw), fleetKey) {
		t.Fatalf("authorized_keys = %q, %v", raw, err)
	}
}

func TestDevboxEnsureRepoClonesAndRegistersWithPaseo(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })

	bare := makeBareRepo(t)
	home := t.TempDir()
	w.DevboxOps = &DevboxOps{Home: home, AllowLocalRemotes: true}

	targetDir := filepath.Join(home, "dev", "alias", "app")
	args, _ := json.Marshal(DevboxEnsureRepoArgs{Repo: bare, Directory: targetDir})
	res, err := w.Execute(t.Context(), Command{ID: "repo-1", Kind: DevboxEnsureRepoKind, Args: args})
	if err != nil {
		t.Fatalf("devbox_ensure_repo: %v", err)
	}
	if res.Directory != targetDir || res.ProjectID == "" {
		t.Fatalf("result = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(targetDir, ".git")); err != nil {
		t.Fatalf("cloned repo missing .git: %v", err)
	}
	// Watcher should report the newly registered project immediately.
	eventually(t, w, "registered project", func(s PaseoStatus) bool {
		for _, p := range s.Projects {
			if p.Directory == targetDir {
				return true
			}
		}
		return false
	})

	// Running again fetches idempotently without error.
	if _, err := w.Execute(t.Context(), Command{ID: "repo-2", Kind: DevboxEnsureRepoKind, Args: args}); err != nil {
		t.Fatalf("second devbox_ensure_repo: %v", err)
	}
}

func TestDevboxCheckReadinessGateCoversAllChecks(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	// Start with antigravity unavailable; it recovers when Paseo receives refresh_providers_snapshot_request.
	var refreshed atomic.Int32
	readyCatalog := []map[string]any{
		{
			"provider": "claude", "status": "ready", "label": "Claude",
			"models": []map[string]any{{"id": "claude-opus-5-5", "label": "Opus 5.5"}},
		},
		antigravityEntry(),
	}
	d.SetCatalog(
		map[string]any{"provider": "claude", "status": "ready", "models": []map[string]any{{"id": "claude-opus-5-5"}}},
		map[string]any{"provider": "antigravity", "status": "unavailable", "error": "no token"},
	)

	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })

	bare := makeBareRepo(t)
	home := t.TempDir()
	now := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	credDir := devboxsecrets.Dir{Path: t.TempDir()}
	w.Credentials = &credDir
	w.DevboxOps = &DevboxOps{
		Home:              home,
		AllowLocalRemotes: true,
		RefreshWait:       time.Millisecond,
		Now:               func() time.Time { return now },
	}

	targetDir := filepath.Join(home, "dev", "org", "app")
	checkArgs, _ := json.Marshal(DevboxCheckReadinessArgs{
		Repos: []DevboxReadinessRepo{{Repo: bare, Directory: targetDir}},
	})

	// 1. Before cloning repo, configuring git, or refreshing antigravity -> fails with clear reasons.
	res, err := w.Execute(t.Context(), Command{ID: "chk-1", Kind: DevboxCheckReadinessKind, Args: checkArgs})
	if err != nil {
		t.Fatalf("devbox_check_readiness: %v", err)
	}
	if res.Readiness == nil || res.Readiness.OK {
		t.Fatalf("readiness = %+v, want failure", res.Readiness)
	}
	for _, want := range []string{"providers:", "antigravity not ready", "repositories:", "not cloned", "git:"} {
		if !strings.Contains(res.Readiness.Summary, want) {
			t.Errorf("summary %q missing %q", res.Readiness.Summary, want)
		}
	}

	// 2. Clone repo, configure git identity, and let refresh recover antigravity, but expire antigravity lease -> still fails.
	ensureArgs, _ := json.Marshal(DevboxEnsureRepoArgs{Repo: bare, Directory: targetDir})
	if _, err := w.Execute(t.Context(), Command{ID: "ens-1", Kind: DevboxEnsureRepoKind, Args: ensureArgs}); err != nil {
		t.Fatalf("ensure repo: %v", err)
	}
	if err := ConfigureDevboxGit(t.Context(), home, filepath.Join(credDir.Path, devboxsecrets.GitCredentialsFile), "Tester", "test@example.com"); err != nil {
		t.Fatalf("ConfigureDevboxGit: %v", err)
	}
	d.OnRefreshCatalog(func(_ []string) {
		refreshed.Add(1)
		d.SetCatalog(readyCatalog...)
	})
	if _, err := credDir.Apply([]devboxsecrets.Lease{
		{Provider: "claude", Login: "c@example.com", Slot: 1, Active: true, AccessExpiresAt: now.Add(time.Hour), File: []byte(`{"t":"1"}`)},
		{Provider: "antigravity", Login: "a@example.com", AccessExpiresAt: now.Add(-time.Minute), File: []byte(`{"t":"2"}`)},
	}, now); err != nil {
		t.Fatal(err)
	}
	res, err = w.Execute(t.Context(), Command{ID: "chk-2", Kind: DevboxCheckReadinessKind, Args: checkArgs})
	if err != nil {
		t.Fatalf("chk-2: %v", err)
	}
	if res.Readiness == nil || res.Readiness.OK || !strings.Contains(res.Readiness.Summary, "broker token expired") {
		t.Fatalf("expired lease readiness = %+v, want expired token failure", res.Readiness)
	}
	if refreshed.Load() == 0 {
		t.Fatal("expected RefreshProviderCatalog to be called when antigravity was unavailable")
	}

	// 3. Renew antigravity lease -> all 4 checks pass!
	if _, err := credDir.Apply([]devboxsecrets.Lease{
		{Provider: "claude", Login: "c@example.com", Slot: 1, Active: true, AccessExpiresAt: now.Add(time.Hour), File: []byte(`{"t":"1"}`)},
		{Provider: "antigravity", Login: "a@example.com", AccessExpiresAt: now.Add(time.Hour), File: []byte(`{"t":"2"}`)},
	}, now); err != nil {
		t.Fatal(err)
	}
	res, err = w.Execute(t.Context(), Command{ID: "chk-3", Kind: DevboxCheckReadinessKind, Args: checkArgs})
	if err != nil {
		t.Fatalf("chk-3: %v", err)
	}
	if res.Readiness == nil || !res.Readiness.OK {
		t.Fatalf("ready check failed: %+v", res.Readiness)
	}
	if len(res.Readiness.Checks) != 4 {
		t.Fatalf("checks = %d, want 4", len(res.Readiness.Checks))
	}
}

func TestGitHubPushPermissionCheck(t *testing.T) {
	t.Parallel()
	var canPush atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok_push_test" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"permissions": map[string]bool{"push": canPush.Load()}})
	}))
	defer srv.Close()

	home := t.TempDir()
	credDir := devboxsecrets.Dir{Path: t.TempDir()}
	if _, err := credDir.ApplyBundle(nil, &devboxsecrets.GitCredentials{Token: "tok_push_test"}, nil, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := ConfigureDevboxGit(t.Context(), home, credDir.GitCredentialsPath(), "Tester", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	w := &Watcher{DevboxOps: &DevboxOps{Home: home, GitHubAPIBase: srv.URL, HTTP: srv.Client()}}
	if err := w.checkGitHubPushPermission(context.Background(), home, "org/repo"); err == nil || !strings.Contains(err.Error(), "lack push permission") {
		t.Fatalf("read-only token err = %v, want lack push permission", err)
	}
	canPush.Store(true)
	if err := w.checkGitHubPushPermission(context.Background(), home, "org/repo"); err != nil {
		t.Fatalf("push-capable token err = %v, want nil", err)
	}
}

func TestOriginURLParsingSanitizationAndProjectReporting(t *testing.T) {
	t.Parallel()

	// SanitizeRemoteURL strips embedded HTTP(S) credentials and SSH passwords.
	if got := SanitizeRemoteURL("https://user:secret@example.com/org/repo.git"); got != "https://example.com/org/repo.git" {
		t.Fatalf("SanitizeRemoteURL(https creds) = %q", got)
	}
	scpRemote := "git@" + "github.com:org-b/my-repo.git"
	if got := SanitizeRemoteURL(scpRemote); got != scpRemote {
		t.Fatalf("SanitizeRemoteURL(scp) = %q, want %q", got, scpRemote)
	}

	// ParseGitHubOriginSlug handles HTTPS, HTTP, SCP SSH, and ssh:// remotes.
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"https://github.com/org-b/my-repo.git", "org-b/my-repo", true},
		{"https://github.com/org-b/my-repo", "org-b/my-repo", true},
		{"http://github.com/org-b/my-repo.git", "org-b/my-repo", true},
		{scpRemote, "org-b/my-repo", true},
		{"ssh://git@" + "github.com/org-b/my-repo.git", "org-b/my-repo", true},
		{"ssh://git@" + "github.com:22/org-b/my-repo", "org-b/my-repo", true},
		{"https://gitlab.example.com/org-b/my-repo.git", "", false},
		{"not-a-url", "", false},
	}
	for _, tc := range cases {
		got, ok := ParseGitHubOriginSlug(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ParseGitHubOriginSlug(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	// Watcher reports sanitized originUrl from local git repos even when folder owner != remote owner.
	repoDir := filepath.Join(t.TempDir(), "dev", "org-a", "my-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init")
	run("remote", "add", "origin", scpRemote)

	d := paseotest.New(t, "tok")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	target := paseo.Target{URL: d.URL(), Token: "tok"}
	c, err := paseo.Dial(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AddProject(ctx, repoDir); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()

	w := &Watcher{Dial: func(ctx context.Context) (*paseo.Client, error) { return paseo.Dial(ctx, target) }}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := w.Snapshot()
		if st.Connected && len(st.Projects) == 1 && st.Projects[0].OriginURL == scpRemote {
			cancel()
			<-done
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	st := w.Snapshot()
	cancel()
	<-done
	t.Fatalf("Watcher did not report originUrl %q; got projects=%+v", scpRemote, st.Projects)
}

// TestDevboxCheckReadinessRefusesFlatOnlyAntigravityCatalog: a daemon that lists Antigravity only
// as flat per-level models ("gemini-4-neon-medium", as Paseo before 0.17 does) cannot start a hire
// that names gemini-4-neon with a thinking level, so the providers check fails and says why rather
// than matching the flat models by prefix.
func TestDevboxCheckReadinessRefusesFlatOnlyAntigravityCatalog(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetCatalog(
		map[string]any{"provider": "claude", "status": "ready", "models": []map[string]any{{"id": "claude-opus-5-5"}}},
		map[string]any{"provider": "antigravity", "status": "ready", "models": []map[string]any{
			{"id": "gemini-4-neon-low"}, {"id": "gemini-4-neon-medium"}, {"id": "gemini-4-neon-high"},
		}},
	)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	w.DevboxOps = &DevboxOps{Home: t.TempDir(), AllowLocalRemotes: true, RefreshWait: time.Millisecond}

	res, err := w.Execute(t.Context(), Command{ID: "chk-flat", Kind: DevboxCheckReadinessKind, Args: []byte(`{}`)})
	if err != nil {
		t.Fatalf("devbox_check_readiness: %v", err)
	}
	if res.Readiness == nil {
		t.Fatal("no readiness report")
	}
	var prov *ReadinessCheck
	for i := range res.Readiness.Checks {
		if res.Readiness.Checks[i].Name == "providers" {
			prov = &res.Readiness.Checks[i]
		}
	}
	if prov == nil || prov.OK {
		t.Fatalf("providers check = %+v, want failure on a flat-only catalog", prov)
	}
	for _, want := range []string{"gemini-4-neon", "thinking levels", "gemini-4-neon-medium"} {
		if !strings.Contains(prov.Error, want) {
			t.Errorf("providers error %q missing %q", prov.Error, want)
		}
	}
}

func TestHasRequiredModel(t *testing.T) {
	t.Parallel()
	levels := []paseo.Option{{ID: "low"}, {ID: "high"}}
	cases := []struct {
		name     string
		provider string
		models   []paseo.Model
		want     string
		ok       bool
	}{
		{"structured", "antigravity", []paseo.Model{{ID: "gemini-4-neon", ThinkingOptions: levels}}, "gemini-4-neon", true},
		{"flat only", "antigravity", []paseo.Model{{ID: "gemini-4-neon-high"}}, "gemini-4-neon", false},
		{"no thinking", "antigravity", []paseo.Model{{ID: "gemini-4-neon"}}, "gemini-4-neon", false},
		{"other provider exact", "claude", []paseo.Model{{ID: "claude-opus-5-5"}}, "claude-opus-5-5", true},
		{"other provider prefix is not enough", "claude", []paseo.Model{{ID: "claude-opus-5-5-preview"}}, "claude-opus-5-5", false},
	}
	for _, c := range cases {
		if got := requiredModelProblem(c.provider, c.models, c.want) == ""; got != c.ok {
			t.Errorf("%s: ok = %v, want %v (problem %q)", c.name, got, c.ok, requiredModelProblem(c.provider, c.models, c.want))
		}
	}
}
