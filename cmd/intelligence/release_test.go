package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

const testReleaseRules = `{"Branch":"main","Lane":"shared","Watch":"2m","Schema":["models/"],"Ancestors":[],"MigrationOrder":"timestamp","Migrations":["schema/"],"Preflight":"true","Suite":"true","Docker":"true","Compatibility":"true","CI":["checks"],"Conditional":{},"Health":"app","BotStart":"any","Post":["smoke"]}`

func testReleaseEnv() map[string]string {
	return map[string]string{"RELEASE_REPO": "github.com/acme/app", "RELEASE_REPO_ID": "7", "RELEASE_BRANCH": "main", "RELEASE_ACCOUNT": "1", "RELEASE_APP_ID": "42",
		"RELEASE_HOSTS": "builder, second", "RELEASE_SIGNING_KEY": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)), "RELEASE_RULES": testReleaseRules}
}

func lookup(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestServerReleaseConfig(t *testing.T) {
	t.Parallel()
	if c := serverReleaseConfig(lookup(nil), "v1"); c.settings != nil || c.missing != nil || c.proxies != nil {
		t.Fatalf("no settings: %+v", c)
	}
	env := testReleaseEnv()
	c := serverReleaseConfig(lookup(env), "v1")
	if len(c.missing) != 0 || c.settings == nil || c.proxies != nil {
		t.Fatalf("all settings: %v", c.missing)
	}
	s := c.settings
	if len(s.Hosts) != 2 || s.Hosts[0].Name != "builder" || s.Hosts[1].Name != "second" || s.Walled || s.Account != 1 || s.AppID != "42" {
		t.Fatalf("%+v", s)
	}
	for _, h := range s.Hosts {
		target := h.Signer.Target
		if !target.Valid() || target.Host != h.Name || target.Version != "v1" || target.GitHubRepoID != 7 || target.PolicyDigest != s.Policy() || h.Signer.Member {
			t.Errorf("%s: %+v", h.Name, target)
		}
	}
	if bytes.Equal(s.Hosts[0].Signer.Key, s.Hosts[1].Signer.Key) {
		t.Fatal("two hosts have one key")
	}
	if again := serverReleaseConfig(lookup(env), "v2"); again.settings.Binding() != s.Binding() {
		t.Fatal("a new version ends the owner's confirmation")
	}

	for name := range env {
		some := maps.Clone(env)
		delete(some, name)
		if c := serverReleaseConfig(lookup(some), "v1"); c.settings != nil || !slices.Equal(c.missing, []string{name}) {
			t.Errorf("without %s: %v", name, c.missing)
		}
	}
	for _, bad := range [][2]string{{"RELEASE_REPO", "github.com/Acme/App"}, {"RELEASE_REPO_ID", "seven"}, {"RELEASE_ACCOUNT", "0"}, {"RELEASE_APP_ID", "app"}, {"RELEASE_HOSTS", "Not A Host"},
		{"RELEASE_SIGNING_KEY", "c2hvcnQ="}, {"RELEASE_RULES", `{"Branch":"main","Other":1}`}, {"RELEASE_BRANCH", "next"}, {"RELEASE_TRUSTED_PROXIES", "not/a/proxy"}} {
		some := maps.Clone(env)
		some[bad[0]] = bad[1]
		c := serverReleaseConfig(lookup(some), "v1")
		if c.settings != nil || len(c.missing) != 1 || !strings.HasPrefix(c.missing[0], bad[0]+" (") || strings.Contains(c.missing[0], bad[1]) {
			t.Errorf("%s=%s: %v", bad[0], bad[1], c.missing)
		}
	}
	env["RELEASE_TRUSTED_PROXIES"] = "192.0.2.1"
	if c := serverReleaseConfig(lookup(env), "v1"); c.settings == nil || c.proxies.String() != "192.0.2.1/32" {
		t.Errorf("a proxy: %v %s", c.missing, c.proxies)
	}
	if c := serverReleaseConfig(lookup(map[string]string{"RELEASE_TRUSTED_PROXIES": "192.0.2.1"}), "v1"); c.settings != nil || len(c.missing) != 8 {
		t.Errorf("only a proxy: %v", c.missing)
	}
}

// TestReleaseKeys: what release-keys prints is what the broker and the hosts need to take the server's
// signatures, and nothing of the secret half.
func TestReleaseKeys(t *testing.T) {
	t.Parallel()
	env := testReleaseEnv()
	var out bytes.Buffer
	if err := runReleaseKeys([]string{"laptop"}, lookup(env), &out); err != nil {
		t.Fatal(err)
	}
	s := serverReleaseConfig(lookup(env), "v1").settings
	line := ""
	for _, l := range strings.Split(out.String(), "\n") {
		if v, ok := strings.CutPrefix(l, "BROKER_RELEASE_HOST_KEYS="); ok {
			line = v
		}
	}
	keys, err := secretbroker.ParseReleaseHostKeys(line)
	if err != nil || secretbroker.ReleaseBinding("42", 1, "github.com/acme/app", "main", keys) != s.Binding() {
		t.Fatalf("the broker's setup is not the server's: %v\n%s", err, out.String())
	}
	secret, err := releaseSigningKey(env["RELEASE_SIGNING_KEY"])
	if err != nil {
		t.Fatal(err)
	}
	private := []string{env["RELEASE_SIGNING_KEY"]}
	seen := map[string]bool{}
	for _, c := range [][2]string{{"host", "builder"}, {"host", "second"}, {"member", "builder"}, {"member", "second"}, {"member", "laptop"}} {
		key, err := releaseKey(secret, c[0], c[1])
		if err != nil {
			t.Fatal(err)
		}
		pub := base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
		if !strings.Contains(out.String(), pub) || seen[pub] {
			t.Errorf("the %s key of %s is not there, or not its own", c[0], c[1])
		}
		seen[pub] = true
		private = append(private, base64.StdEncoding.EncodeToString(key), base64.StdEncoding.EncodeToString(key.Seed()))
	}
	for _, p := range private {
		if strings.Contains(out.String(), p) {
			t.Fatal("a private key was printed")
		}
	}
	for name, change := range map[string][2]string{"no key": {"RELEASE_SIGNING_KEY", ""}, "no hosts": {"RELEASE_HOSTS", ""}} {
		some := maps.Clone(env)
		some[change[0]] = change[1]
		out.Reset()
		if err := runReleaseKeys(nil, lookup(some), &out); err == nil || out.Len() != 0 {
			t.Errorf("%s: %v %s", name, err, out.String())
		}
	}
}

func TestHostReleaseConfig(t *testing.T) {
	t.Parallel()
	const server = "https://intelligence.example.com"
	if c, err := hostReleaseConfig(lookup(nil), server); c != nil || err != nil {
		t.Fatalf("no settings: %+v %v", c, err)
	}
	s := serverReleaseConfig(lookup(testReleaseEnv()), "v1").settings
	secret, err := releaseSigningKey(testReleaseEnv()["RELEASE_SIGNING_KEY"])
	if err != nil {
		t.Fatal(err)
	}
	public := func(role string) string {
		p, err := releasePublic(secret, role, "builder")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	runsUID := os.Getuid() + 1 // another user: what the settings say, and never this process's own
	env := map[string]string{"HOST_RELEASE_SERVER_KEY": public("host"), "HOST_RELEASE_MEMBER_KEY": public("member"), "HOST_RELEASE_DIR": filepath.Join(t.TempDir(), "releases"),
		"HOST_RELEASE_RULES": testReleaseRules, "HOST_RELEASE_REPO": "github.com/acme/app", "HOST_RELEASE_REPO_ID": "7", "HOST_RELEASE_ACCOUNT": "1",
		"HOST_RELEASE_UID": strconv.Itoa(runsUID), "HOST_RELEASE_HEALTH": `{"app":"https://app.example.com/healthz"}`, "HOST_RELEASE_POST": `{"smoke":"true"}`}
	c, err := hostReleaseConfig(lookup(env), server)
	if err != nil {
		t.Fatal(err)
	}
	if c.Health["intelligence:healthz"] != server+"/healthz" || c.Health["app"] != "https://app.example.com/healthz" || c.Post["intelligence:version"] == "" || c.Post["smoke"] != "true" {
		t.Fatalf("the checks after a release: %v %v", c.Health, c.Post)
	}
	key := func(context.Context) (string, error) { return "", nil }
	end, err := c.endpoint(t.Context(), "builder", "v1", server, key, hostclient.ReleaseMemberOptions{}, lookup(map[string]string{"PATH": "/usr/bin:relative:/bin", "HOME": "/home/someone", "INTELLIGENCE_NETFW_NFT": "sudo -n nft", "SOME_TOKEN": "x"}))
	if err != nil {
		t.Fatal(err)
	}
	// Both ends make the very same target from settings of their own.
	if end.Target != s.Hosts[0].Signer.Target || end.Member || end.MemberKey == nil || !end.ServerKey.Equal(s.Hosts[0].Signer.Key.Public()) {
		t.Fatalf("%+v", end)
	}
	service := end.Executor.(*hostclient.TrainService)
	checks := service.Git.Isolation.(runner.PlainTrainChecks)
	if service.Check == nil || service.Member == nil || checks.Lock == nil || checks.ExpectedUID == nil || *checks.ExpectedUID != runsUID ||
		!slices.Equal(checks.Env, []string{"PATH=/usr/bin:/bin", "HOME=/home/someone", "INTELLIGENCE_NETFW_NFT=sudo -n nft"}) {
		t.Fatalf("%+v", checks)
	}
	if info, err := os.Stat(c.Dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the release folder: %v", err)
	}
	if _, err := c.endpoint(t.Context(), "builder", "v1", "http://intelligence.example.com", key, hostclient.ReleaseMemberOptions{}, lookup(nil)); err == nil {
		t.Fatal("releases over plain http")
	}

	with := func(changes ...string) map[string]string {
		m := maps.Clone(env)
		for i := 0; i < len(changes); i += 2 {
			m[changes[i]] = changes[i+1]
		}
		return m
	}
	member, err := hostReleaseConfig(lookup(with("HOST_RELEASE_SERVER_KEY", "", "HOST_RELEASE_DIR", "", "HOST_RELEASE_UID", "")), server)
	if err != nil {
		t.Fatal(err)
	}
	end, err = member.endpoint(t.Context(), "laptop", "v1", server, key, hostclient.ReleaseMemberOptions{}, lookup(nil))
	if err != nil || !end.Member || end.ServerKey == nil || end.Executor.(*hostclient.TrainService).Git != nil {
		t.Fatalf("a host with runs alone: %+v %v", end, err)
	}
	for name, m := range map[string]map[string]string{
		"no key at all": with("HOST_RELEASE_SERVER_KEY", "", "HOST_RELEASE_MEMBER_KEY", ""), "one key for both": with("HOST_RELEASE_MEMBER_KEY", public("host")),
		"HOST_RELEASE_UID": with("HOST_RELEASE_UID", ""), "HOST_RELEASE_UID must": with("HOST_RELEASE_UID", "builder"), "HOST_RELEASE_DIR": with("HOST_RELEASE_DIR", ""),
		"HOST_RELEASE_DIR must": with("HOST_RELEASE_DIR", "releases"), "HOST_RELEASE_REPO_ID": with("HOST_RELEASE_REPO_ID", ""), "HOST_RELEASE_RULES": with("HOST_RELEASE_RULES", "{"),
		"HOST_RELEASE_SERVER_KEY": with("HOST_RELEASE_SERVER_KEY", "short"), "HOST_RELEASE_HEALTH": with("HOST_RELEASE_HEALTH", "[]"),
	} {
		if c, err := hostReleaseConfig(lookup(m), server); err == nil || c != nil || strings.HasPrefix(name, "HOST_") && !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestReleaseTestLine: a release's suite takes this host's own test line, and holds it by files it can hand on.
func TestReleaseTestLine(t *testing.T) {
	t.Parallel()
	lock := releaseTestLine(lookup(map[string]string{"INTELLIGENCE_TEST_CAPACITY_DIR": t.TempDir(), "INTELLIGENCE_TEST_LEGACY_LOCK": "off"}))
	release, files, err := lock(t.Context(), t.TempDir(), "make test")
	if err != nil || len(files) == 0 {
		t.Fatalf("%d files, %v", len(files), err)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := lock(ended, t.TempDir(), "make test"); err == nil {
		t.Fatal("two suites at once")
	}
	release()
	release, _, err = lock(t.Context(), t.TempDir(), "make test")
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestReleaseRulesAreReadAsTheFileIs(t *testing.T) {
	t.Parallel()
	r, err := runner.ParseReleaseRules([]byte(testReleaseRules))
	if err != nil {
		t.Fatal(err)
	}
	again, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if same, err := runner.ParseReleaseRules(again); err != nil || runner.TrainDigest(same) != runner.TrainDigest(r) {
		t.Fatalf("the rules changed: %v", err)
	}
	for _, bad := range []string{"", "{} {}", `{"Hosts":["a"]}`} {
		if _, err := runner.ParseReleaseRules([]byte(bad)); err == nil {
			t.Errorf("read %q", bad)
		}
	}
}

func TestServerReleaseReposConfig(t *testing.T) {
	t.Parallel()
	signingKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{5}, 32))
	rulesA := strings.Replace(testReleaseRules, `"Lane":"shared"`, `"Lane":"lane-a"`, 1)
	rulesB := strings.Replace(testReleaseRules, `"Lane":"shared"`, `"Lane":"lane-b"`, 1)
	reposJSON := `[
		{"repo":"github.com/acme/alpha","repo_id":11,"branch":"main","account":1,"app_id":"42","hosts":"builder-a, second","rules":` + rulesA + `},
		{"repo":"github.com/acme/beta","repo_id":22,"branch":"main","account":1,"app_id":"43","hosts":["builder-b"],"rules":` + rulesB + `}
	]`
	env := map[string]string{
		"RELEASE_SIGNING_KEY": signingKey,
		"RELEASE_REPOS":       reposJSON,
	}
	c := serverReleaseConfig(lookup(env), "v1")
	if len(c.missing) != 0 || len(c.repos) != 2 || c.settings == nil {
		t.Fatalf("multi-repo server config failed: missing=%v repos=%d settings=%v", c.missing, len(c.repos), c.settings)
	}
	if c.repos[0].Repo != "github.com/acme/alpha" || c.repos[0].Rules.Lane != "lane-a" || len(c.repos[0].Hosts) != 2 {
		t.Fatalf("repo 0: %+v", c.repos[0])
	}
	if c.repos[1].Repo != "github.com/acme/beta" || c.repos[1].Rules.Lane != "lane-b" || len(c.repos[1].Hosts) != 1 || c.repos[1].Hosts[0].Name != "builder-b" {
		t.Fatalf("repo 1: %+v", c.repos[1])
	}
	cfg := c.config("")
	if len(cfg.Repos) != 2 {
		t.Fatalf("web.ReleaseConfig.Repos = %d, want 2", len(cfg.Repos))
	}

	// Duplicate repo must fail.
	dup := `[
		{"repo":"github.com/acme/alpha","repo_id":11,"branch":"main","account":1,"app_id":"42","hosts":"builder-a","rules":` + rulesA + `},
		{"repo":"github.com/acme/alpha","repo_id":11,"branch":"main","account":1,"app_id":"42","hosts":"builder-a","rules":` + rulesB + `}
	]`
	if bad := serverReleaseConfig(lookup(map[string]string{"RELEASE_SIGNING_KEY": signingKey, "RELEASE_REPOS": dup}), "v1"); len(bad.missing) == 0 || len(bad.repos) != 0 {
		t.Fatalf("accepted duplicate repo: %+v", bad)
	}
}

func TestHostReleaseReposConfig(t *testing.T) {
	t.Parallel()
	const server = "https://intelligence.example.com"
	secret, err := releaseSigningKey(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{6}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	pubHost, err := releasePublic(secret, "host", "builder")
	if err != nil {
		t.Fatal(err)
	}
	pubMember, err := releasePublic(secret, "member", "builder")
	if err != nil {
		t.Fatal(err)
	}
	rulesA := strings.Replace(testReleaseRules, `"Lane":"shared"`, `"Lane":"lane-a"`, 1)
	rulesB := strings.Replace(testReleaseRules, `"Lane":"shared"`, `"Lane":"lane-b"`, 1)
	dirA := filepath.Join(t.TempDir(), "alpha")
	dirB := filepath.Join(t.TempDir(), "beta")
	uid := os.Getuid()
	reposJSON := `[
		{"repo":"github.com/acme/alpha","repo_id":11,"account":1,"dir":` + strconv.Quote(dirA) + `,"uid":` + strconv.Itoa(uid) + `,"rules":` + rulesA + `},
		{"repo":"github.com/acme/beta","repo_id":22,"account":1,"dir":` + strconv.Quote(dirB) + `,"uid":` + strconv.Itoa(uid) + `,"rules":` + rulesB + `}
	]`
	env := map[string]string{
		"HOST_RELEASE_SERVER_KEY": pubHost,
		"HOST_RELEASE_MEMBER_KEY": pubMember,
		"HOST_RELEASE_REPOS":      reposJSON,
	}
	c, err := hostReleaseConfig(lookup(env), server)
	if err != nil {
		t.Fatalf("hostReleaseConfig: %v", err)
	}
	keyFn := func(context.Context) (string, error) { return "", nil }
	end, err := c.endpoint(t.Context(), "builder", "v1", server, keyFn, hostclient.ReleaseMemberOptions{}, lookup(map[string]string{"PATH": "/usr/bin"}))
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if len(end.Targets) != 2 {
		t.Fatalf("endpoint targets = %d, want 2", len(end.Targets))
	}
	svc := end.Executor.(*hostclient.TrainService)
	if len(svc.Gits) != 2 {
		t.Fatalf("service Gits = %d, want 2", len(svc.Gits))
	}
	if svc.Gits[hostclient.TrainLaneKey{Repo: "github.com/acme/alpha", Lane: "lane-a"}] == nil ||
		svc.Gits[hostclient.TrainLaneKey{Repo: "github.com/acme/beta", Lane: "lane-b"}] == nil {
		t.Fatalf("missing lane GitHubTrain in service.Gits: %+v", svc.Gits)
	}
}
