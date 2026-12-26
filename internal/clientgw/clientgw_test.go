package clientgw

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Well-formed igt_ tokens: the prefix and 43 URL-safe base64 characters (32 bytes), built here so
// no token-shaped literal sits in the repository.
var (
	testToken  = "igt" + "_" + strings.Repeat("A", 43)
	otherToken = "igt" + "_" + strings.Repeat("B", 42) + "A"
)

func ok(string) error { return nil }

func envOf(env []string, key string) (string, bool) {
	for _, kv := range env {
		if k, v, found := strings.Cut(kv, "="); found && k == key {
			return v, true
		}
	}
	return "", false
}

var on = Config{GatewayURL: "https://gw.example:8443", Providers: []string{"claude", "codex"}}

// Claude Code is pointed at the gateway's /anthropic route with the client token as its bearer, and
// every other credential variable is dropped, so nothing can override the token.
func TestRouteClaude(t *testing.T) {
	t.Parallel()
	env := []string{"HOME=/h", "PATH=/bin", "ANTHROPIC_API_KEY=sk-x", "CLAUDE_CODE_OAUTH_TOKEN=y"}
	out, args, note := Route(env, []string{"/bin/claude", "--resume"}, on, testToken, ok)
	if note != "" {
		t.Fatalf("note = %q", note)
	}
	if !slices.Equal(args, []string{"/bin/claude", "--resume"}) {
		t.Fatalf("args = %q", args)
	}
	if v, _ := envOf(out, "ANTHROPIC_BASE_URL"); v != "https://gw.example:8443/anthropic" {
		t.Errorf("ANTHROPIC_BASE_URL = %q", v)
	}
	if v, _ := envOf(out, "ANTHROPIC_AUTH_TOKEN"); v != testToken {
		t.Errorf("ANTHROPIC_AUTH_TOKEN not the client token")
	}
	for _, k := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN"} {
		if _, found := envOf(out, k); found {
			t.Errorf("%s kept", k)
		}
	}
	if v, _ := envOf(out, "PATH"); v != "/bin" {
		t.Errorf("PATH = %q", v)
	}
}

// With a bearer token Claude Code caches as an API-key user, for 5 minutes. A person's own session
// pauses longer, so it is routed with the hour a subscription gets, its subagents with 5 minutes,
// unless the environment names a TTL. Nothing is set on the host's own login, or for Codex.
func TestRouteClaudeKeepsThePromptCacheAnHour(t *testing.T) {
	t.Parallel()
	const mainTTL, subagentTTL = "CLAUDE_CODE_PROMPT_CACHE_TTL", "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"
	for _, c := range []struct {
		name, cli, main, sub string
		env                  []string
		cfg                  Config
	}{
		{"default", "claude", "1h", "5m", []string{"HOME=/h"}, on},
		{"T3 Code's preset URL", "claude", "1h", "5m", []string{"ANTHROPIC_BASE_URL=https://gw.example:8443/anthropic"}, on},
		{"named by the environment", "claude", "5m", "1h", []string{mainTTL + "=5m", subagentTTL + "=1h"}, on},
		{"own login", "claude", "", "", []string{"HOME=/h"}, Config{}},
		{"codex", "codex", "", "", []string{"HOME=/h"}, on},
	} {
		out, _, _ := Route(c.env, []string{c.cli}, c.cfg, testToken, ok)
		m, _ := envOf(out, mainTTL)
		s, _ := envOf(out, subagentTTL)
		if m != c.main || s != c.sub {
			t.Errorf("%s: TTLs %q and %q, want %q and %q", c.name, m, s, c.main, c.sub)
		}
	}
}

// A client that sets ANTHROPIC_BASE_URL to the gateway's own /anthropic route itself (T3 Code's
// instance environment, so T3 Code knows the instance's endpoint and puts the hub's limits on it)
// is still routed: the wrapper adds the token and drops the other credentials.
func TestRouteClaudeWithTheGatewaysBaseURLPreset(t *testing.T) {
	t.Parallel()
	for _, preset := range []string{"https://gw.example:8443/anthropic", "https://gw.example:8443/anthropic/", " https://GW.example:8443/anthropic "} {
		env := []string{"HOME=/h", "ANTHROPIC_BASE_URL=" + preset, "ANTHROPIC_API_KEY=sk-x"}
		out, _, note := Route(env, []string{"claude"}, on, testToken, ok)
		if note != "" {
			t.Fatalf("%q: note = %q", preset, note)
		}
		if v, _ := envOf(out, "ANTHROPIC_AUTH_TOKEN"); v != testToken {
			t.Fatalf("%q: token not attached", preset)
		}
		if v, _ := envOf(out, "ANTHROPIC_BASE_URL"); v != "https://gw.example:8443/anthropic" {
			t.Fatalf("%q: ANTHROPIC_BASE_URL = %q", preset, v)
		}
		if _, found := envOf(out, "ANTHROPIC_API_KEY"); found {
			t.Fatalf("%q: ANTHROPIC_API_KEY kept", preset)
		}
	}
}

// When such a client falls back to the host's own login, the gateway's ANTHROPIC_BASE_URL is
// removed too: left in place, Claude Code would send the host's own login to the gateway and be
// refused, stranding the session.
func TestFallbackDropsTheGatewaysBaseURL(t *testing.T) {
	t.Parallel()
	preset := []string{"HOME=/h", "ANTHROPIC_BASE_URL=https://gw.example:8443/anthropic"}
	down := func(string) error { return errors.New("connection refused") }
	offCfg := on
	offCfg.Off = true
	for name, c := range map[string]struct {
		env   []string
		cfg   Config
		tok   string
		probe func(string) error
	}{
		"off":      {preset, offCfg, testToken, ok},
		"env off":  {append([]string{EnvSwitch + "=off"}, preset...), on, testToken, ok},
		"no token": {preset, on, "", ok},
		"down":     {preset, on, testToken, down},
		"leased":   {append([]string{"INTELLIGENCE_CREDENTIALS_DIR=/run/x"}, preset...), on, testToken, ok},
	} {
		out, _, note := Route(c.env, []string{"claude"}, c.cfg, c.tok, c.probe)
		if _, found := envOf(out, "ANTHROPIC_BASE_URL"); found {
			t.Errorf("%s: kept the gateway's ANTHROPIC_BASE_URL", name)
		}
		if _, found := envOf(out, "ANTHROPIC_AUTH_TOKEN"); found {
			t.Errorf("%s: attached a token", name)
		}
		if !strings.Contains(note, "own login") || !strings.Contains(note, "ANTHROPIC_BASE_URL") {
			t.Errorf("%s: note = %q", name, note)
		}
	}
	// an igt_ preset beside it (an instance set up without the shim) never goes to Anthropic
	withTok := append([]string{"ANTHROPIC_AUTH_TOKEN=" + otherToken}, preset...)
	out, _, _ := Route(withTok, []string{"claude"}, offCfg, testToken, ok)
	if _, found := envOf(out, "ANTHROPIC_AUTH_TOKEN"); found {
		t.Error("fallback kept a preset igt_ ANTHROPIC_AUTH_TOKEN")
	}
	// any other preset endpoint (a Paseo run agent's relay) is left exactly as it was
	relay := []string{"HOME=/h", "ANTHROPIC_BASE_URL=http://127.0.0.1:13128/anthropic", "ANTHROPIC_AUTH_TOKEN=intelligence-gateway-relay"}
	out, _, _ = Route(relay, []string{"claude"}, on, testToken, ok)
	if !slices.Equal(out, relay) {
		t.Fatalf("relay env changed: %q", out)
	}
}

// Codex takes its endpoint from the model provider the wrapper adds (T3 Code reads it back with
// config/read), not from the env: a preset OPENAI_BASE_URL or an old token in TokenEnv neither
// stops the routing nor survives it.
func TestRouteCodexWithPresetEnv(t *testing.T) {
	t.Parallel()
	env := []string{"HOME=/h", "OPENAI_BASE_URL=https://elsewhere.example/v1", TokenEnv + "=" + otherToken}
	out, args, note := Route(env, []string{"codex", "app-server"}, on, testToken, ok)
	if note != "" || len(args) != 6 {
		t.Fatalf("note %q args %q", note, args)
	}
	if v, _ := envOf(out, TokenEnv); v != testToken {
		t.Fatal("old token kept")
	}
	if _, found := envOf(out, "OPENAI_BASE_URL"); found {
		t.Fatal("OPENAI_BASE_URL kept")
	}
}

// Codex gets the gateway's /openai route as a custom model provider ahead of its own arguments
// (so `codex app-server` and `codex exec` both take it), with the token in the env_key variable.
func TestRouteCodex(t *testing.T) {
	t.Parallel()
	out, args, note := Route([]string{"HOME=/h", "OPENAI_API_KEY=sk"}, []string{"codex", "app-server"}, on, testToken, ok)
	if note != "" {
		t.Fatalf("note = %q", note)
	}
	want := []string{"codex",
		"-c", `model_providers.intelligence={name="Intelligence gateway",base_url="https://gw.example:8443/openai/backend-api/codex",wire_api="responses",env_key="` + TokenEnv + `"}`,
		"-c", `model_provider="intelligence"`, "app-server"}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q", args)
	}
	if v, _ := envOf(out, TokenEnv); v != testToken {
		t.Errorf("%s not the client token", TokenEnv)
	}
	if _, found := envOf(out, "OPENAI_API_KEY"); found {
		t.Error("OPENAI_API_KEY kept")
	}
}

// Every way of not routing leaves the CLI exactly as it was, on this host's own login, and says
// why (but a CLI the wrapper does not know is passed through silently).
func TestRouteFallsBackToTheLocalLogin(t *testing.T) {
	t.Parallel()
	down := func(string) error { return errors.New("connection refused") }
	base := []string{"HOME=/h"}
	cases := []struct {
		name  string
		env   []string
		args  []string
		cfg   Config
		token string
		probe func(string) error
		note  string
	}{
		{"off", base, []string{"claude"}, Config{GatewayURL: on.GatewayURL, Providers: on.Providers, Off: true}, testToken, ok, "is off"},
		{"env off", append([]string{EnvSwitch + "=off"}, base...), []string{"claude"}, on, testToken, ok, "is off"},
		{"not installed", base, []string{"claude"}, Config{}, "", ok, "not set up"},
		{"no token", base, []string{"claude"}, on, "", ok, "no client gateway token"},
		{"provider not allowed", base, []string{"codex"}, Config{GatewayURL: on.GatewayURL, Providers: []string{"claude"}}, testToken, ok, "does not allow codex"},
		{"gateway down", base, []string{"claude"}, on, testToken, down, "does not answer"},
		{"leased login", append([]string{"INTELLIGENCE_CREDENTIALS_DIR=/run/x"}, base...), []string{"claude"}, on, testToken, ok, "broker login"},
		{"already routed", append([]string{"ANTHROPIC_BASE_URL=http://127.0.0.1:13128/anthropic"}, base...), []string{"claude"}, on, testToken, ok, "already"},
		{"other cli", base, []string{"opencode", "acp"}, on, testToken, ok, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			out, args, note := Route(c.env, c.args, c.cfg, c.token, c.probe)
			if !slices.Equal(out, c.env) || !slices.Equal(args, c.args) {
				t.Fatalf("changed: env %q args %q", out, args)
			}
			if c.note == "" && note != "" || !strings.Contains(note, c.note) {
				t.Fatalf("note = %q, want %q", note, c.note)
			}
			if strings.Contains(note, testToken) {
				t.Fatal("note holds the token")
			}
		})
	}
}

func TestParseGatewayURL(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://gw.example:8443":   "https://gw.example:8443",
		"https://gw.example:8443/":  "https://gw.example:8443",
		" https://gw.example ":      "https://gw.example",
		`"https://gw.example:8443"`: "https://gw.example:8443",
		`'https://gw.example:8443'`: "https://gw.example:8443",
	} {
		if got, err := ParseGatewayURL(in); err != nil || got != want {
			t.Errorf("ParseGatewayURL(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "http://gw.example:8443", "https://" + "user" + ":" + "x" + "@" + "gw.example", "https://gw.example/anthropic", "https://gw.example?x=1", "gw.example:8443"} {
		if _, err := ParseGatewayURL(bad); err == nil {
			t.Errorf("ParseGatewayURL(%q) accepted", bad)
		}
	}
}

// install keeps the token 0600 where exec reads it, keeps the one it replaces for a rotation's
// rollback, writes the config, and never prints the token.
func TestInstallRotateAndSwitch(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	src := filepath.Join(home, "new.token")
	if err := os.WriteFile(src, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	var out, errb bytes.Buffer
	run := func(args ...string) int {
		out.Reset()
		errb.Reset()
		return CLI(context.Background(), args, getenv, &out, &errb, ok)
	}
	if code := run("install", "--token-file", src, "--gateway", "https://gw.example:8443"); code != 0 {
		t.Fatalf("install = %d %s", code, errb.String())
	}
	tokPath := TokenPath(home)
	st, err := os.Stat(tokPath)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("token file %v %v", st, err)
	}
	if got, err := ReadToken(tokPath); err != nil || got != testToken {
		t.Fatalf("ReadToken = %v", err)
	}
	cfg, err := ReadConfig(ConfigPath(home))
	if err != nil || cfg.GatewayURL != "https://gw.example:8443" || !slices.Equal(cfg.Providers, []string{"claude", "codex", "antigravity"}) || cfg.Off {
		t.Fatalf("config = %+v %v", cfg, err)
	}

	// rotation: a new token replaces it, the old one is kept beside it
	if err := os.WriteFile(src, []byte(otherToken), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := run("install", "--token-file", src, "--gateway", "https://gw.example:8443", "--providers", "claude"); code != 0 {
		t.Fatalf("rotate = %d %s", code, errb.String())
	}
	if got, _ := ReadToken(tokPath); got != otherToken {
		t.Fatal("rotation did not replace the token")
	}
	if got, _ := ReadToken(tokPath + ".prev"); got != testToken {
		t.Fatal("rotation did not keep the old token")
	}

	// off and on flip only the switch
	if code := run("off"); code != 0 {
		t.Fatalf("off = %d %s", code, errb.String())
	}
	if cfg, _ := ReadConfig(ConfigPath(home)); !cfg.Off || cfg.GatewayURL == "" {
		t.Fatalf("after off: %+v", cfg)
	}
	if code := run("status"); code != 0 || !strings.Contains(out.String(), "off") {
		t.Fatalf("status = %d %q", code, out.String())
	}
	if code := run("on"); code != 0 {
		t.Fatalf("on = %d", code)
	}
	if cfg, _ := ReadConfig(ConfigPath(home)); cfg.Off {
		t.Fatal("still off")
	}
	if code := run("status"); code != 0 || !strings.Contains(out.String(), "fingerprint") {
		t.Fatalf("status = %d %q", code, out.String())
	}
	for _, b := range []*bytes.Buffer{&out, &errb} {
		if strings.Contains(b.String(), "igt_") {
			t.Fatal("printed a token")
		}
	}
}

func TestInstallRefusesABadToken(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	for _, body := range []string{"", "irt" + "_" + strings.Repeat("A", 43), "igt_short", testToken + " " + otherToken} {
		src := filepath.Join(home, "t")
		if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		if code := CLI(context.Background(), []string{"install", "--token-file", src, "--gateway", "https://gw.example"}, getenv, &out, &errb, ok); code == 0 {
			t.Errorf("installed %q", body)
		}
		if strings.Contains(errb.String(), "igt_A") {
			t.Error("error echoes the token")
		}
	}
	if _, err := os.Stat(TokenPath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a bad token was written: %v", err)
	}
}

// A token file anyone else can read is refused, so a copy left world-readable is noticed.
func TestReadTokenRefusesALooseFile(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(p, []byte(testToken), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToken(p); err == nil {
		t.Fatal("read a 0644 token file")
	}
}

// shim writes one executable per CLI that runs it through `intelligence client exec` by absolute
// paths, for a client that takes a binary path but no arguments (T3 Code's provider instances).
func TestShim(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(bin, "claude")
	if err := os.WriteFile(claude, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "shims")
	paths, err := WriteShims(out, "/opt/it's/intelligence", map[string]string{"claude": claude})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(out, "claude-via-intelligence")
	if !slices.Equal(paths, []string{want}) {
		t.Fatalf("paths = %q", paths)
	}
	b, err := os.ReadFile(want)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(want)
	if st.Mode().Perm()&0o100 == 0 {
		t.Fatal("not executable")
	}
	s := string(b)
	if !strings.HasPrefix(s, "#!/bin/sh\n") || !strings.Contains(s, `exec '/opt/it'\''s/intelligence' client exec -- '`+claude+`' "$@"`) {
		t.Fatalf("shim = %q", s)
	}
}

// Probe asks the gateway's /healthz and wants a 200 quickly.
func TestProbe(t *testing.T) {
	t.Parallel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer up.Close()
	if err := probeWith(up.Client())(up.URL); err != nil {
		t.Fatalf("up: %v", err)
	}
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	if err := probeWith(down.Client())(down.URL); err == nil {
		t.Fatal("503 passed")
	}
}
