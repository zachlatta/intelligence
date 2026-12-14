package clientgw

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// setUp installs a client gateway in home as `intelligence client install` does: the config, the
// token (0600) and, with ca, the gateway CA.
func setUp(t *testing.T, home string, cfg Config, ca bool) Config {
	t.Helper()
	if ca {
		certPEM, _ := testCA(t)
		if err := os.MkdirAll(filepath.Dir(CAPath(home)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(CAPath(home), certPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		cfg.GatewayCA = CAPath(home)
	}
	if err := WriteConfig(ConfigPath(home), cfg); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(TokenPath(home), []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

var allThree = Config{GatewayURL: "https://gw.example:8443", Providers: []string{"claude", "codex", "antigravity"}}

// A Paseo agent the provider wrapper does not send to the relay (Zach's own, a schedule's, a run's
// agy) gets what `intelligence client exec` gives an interactive CLI: the gateway with the host's
// client gateway token, and for agy its overlay built before it starts.
func TestAgentRouteSendsPaseoAgentsThroughTheClientGateway(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	setUp(t, home, allThree, true)
	route := AgentRoute(ok, time.Now)
	env := []string{"HOME=" + home, "PASEO_WORKSPACE_ID=wks_mine", "CLAUDE_CODE_OAUTH_TOKEN=x"}

	out, args, note, routed := route(env, []string{"claude", "--print"})
	if !routed || note != "" || !slices.Equal(args, []string{"claude", "--print"}) {
		t.Fatalf("claude: %v %q %v", routed, note, args)
	}
	if v, _ := envOf(out, "ANTHROPIC_AUTH_TOKEN"); v != testToken {
		t.Fatal("claude: no client token")
	}
	if _, found := envOf(out, "CLAUDE_CODE_OAUTH_TOKEN"); found {
		t.Fatal("claude: kept the host's credential")
	}

	_, args, _, routed = route(env, []string{"codex", "app-server"})
	if !routed || !strings.Contains(strings.Join(args, " "), `model_provider="intelligence"`) {
		t.Fatalf("codex: %v %v", routed, args)
	}

	out, _, note, routed = route(env, []string{"agy", "acp"})
	if !routed || note != "" {
		t.Fatalf("agy: %v %q", routed, note)
	}
	if v, _ := envOf(out, "CLOUD_CODE_URL"); v != "https://gw.example:8443/google" {
		t.Fatalf("agy: CLOUD_CODE_URL = %q", v)
	}
	overlayHome, _ := envOf(out, "HOME")
	tok, err := os.ReadFile(filepath.Join(overlayHome, ".gemini", agyDefaultAppData, agyTokenFile))
	if err != nil || !strings.Contains(string(tok), testToken) {
		t.Fatalf("agy's overlay placeholder not built: %v", err)
	}
}

// The wrapper keeps an agent on its old path when the client gateway cannot take it: silently on a
// host with no client gateway or for a CLI it does not route, with a note when it is set up but
// off, does not allow the provider, or the agent is bound to a leased login.
func TestAgentRouteDeclines(t *testing.T) {
	t.Parallel()
	bare := t.TempDir()
	env := []string{"HOME=" + bare, "PASEO_WORKSPACE_ID=wks_mine"}
	if out, _, note, routed := AgentRoute(ok, time.Now)(env, []string{"claude"}); routed || note != "" || !slices.Equal(out, env) {
		t.Fatalf("no client gateway: %v %q", routed, note)
	}
	if _, _, note, routed := AgentRoute(ok, time.Now)([]string{"PASEO_WORKSPACE_ID=w"}, []string{"claude"}); routed || note != "" {
		t.Fatalf("no HOME: %v %q", routed, note)
	}

	home := t.TempDir()
	setUp(t, home, Config{GatewayURL: allThree.GatewayURL, Providers: []string{"claude"}}, false)
	env = []string{"HOME=" + home, "PASEO_WORKSPACE_ID=wks_mine"}
	cases := []struct {
		name string
		env  []string
		args []string
		note string
	}{
		{"other cli", env, []string{"opencode", "acp"}, ""},
		{"not allowed", env, []string{"codex"}, "does not allow codex"},
		{"leased", append([]string{"INTELLIGENCE_CREDENTIALS_DIR=/run/x"}, env...), []string{"claude"}, "broker login"},
		{"switched off", append([]string{EnvSwitch + "=off"}, env...), []string{"claude"}, "is off"},
	}
	for _, c := range cases {
		out, args, note, routed := AgentRoute(ok, time.Now)(c.env, c.args)
		if routed || !slices.Equal(out, c.env) || !slices.Equal(args, c.args) {
			t.Errorf("%s: routed %v %v %v", c.name, routed, out, args)
		}
		if (c.note == "") != (note == "") || !strings.Contains(note, c.note) {
			t.Errorf("%s: note %q, want one about %q", c.name, note, c.note)
		}
	}
	// agy with no gateway CA: declined with the reason, nothing built
	setUp(t, home, allThree, false)
	if _, _, note, routed := AgentRoute(ok, time.Now)(env, []string{"agy"}); routed || !strings.Contains(note, "gateway CA") {
		t.Fatalf("agy without a CA: %v %q", routed, note)
	}
}

// RoutedProviders are the providers whose agents and CLIs on the host go through the client
// gateway, from its setup alone (no gateway probe): the host's own logins for them are not what its
// agents use, so the usage meters leave them alone.
func TestRoutedProviders(t *testing.T) {
	t.Parallel()
	if got := RoutedProviders(t.TempDir()); len(got) != 0 {
		t.Fatalf("no setup: %v", got)
	}
	home := t.TempDir()
	setUp(t, home, allThree, true)
	if got := RoutedProviders(home); !slices.Equal(got, []string{"antigravity", "claude", "codex"}) {
		t.Fatalf("all three: %v", got)
	}
	setUp(t, home, allThree, false)
	if got := RoutedProviders(home); !slices.Equal(got, []string{"claude", "codex"}) {
		t.Fatalf("no CA (agy is not routed): %v", got)
	}
	off := allThree
	off.Off = true
	setUp(t, home, off, true)
	if got := RoutedProviders(home); len(got) != 0 {
		t.Fatalf("switched off: %v", got)
	}
	setUp(t, home, allThree, true)
	if err := os.Chmod(TokenPath(home), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := RoutedProviders(home); len(got) != 0 {
		t.Fatalf("loose token: %v", got)
	}
}
