package hostclient

import (
	"context"
	"encoding/json"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http/httpproxy"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// The agent proxy is a plain HTTP CONNECT proxy on the tailnet, named by host and port only: no
// credentials (Paseo keeps an agent's env on disk), no TLS to the proxy, no path.
func TestParseAgentProxy(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"http://192.0.2.10:3128":        "http://192.0.2.10:3128",
		" http://192.0.2.10:3128/ ":     "http://192.0.2.10:3128",
		"http://proxy.example.net:3128": "http://proxy.example.net:3128",
		"http://[2001:db8::1]:3128":     "http://[2001:db8::1]:3128",
		"":                              "",
	} {
		got, err := ParseAgentProxy(in)
		if err != nil || got != want {
			t.Errorf("ParseAgentProxy(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"192.0.2.10:3128",                 // no scheme
		"https://192.0.2.10:3128",         // the proxy speaks plain HTTP CONNECT
		"socks5://192.0.2.10:1080",        // not CONNECT
		"http://192.0.2.10",               // no port
		"http://192.0.2.10:notaport",      // bad port
		"http://user:pw@192.0.2.10:3128",  // a credential in the agent's env
		"http://192.0.2.10:3128/path",     // a path
		"http://192.0.2.10:3128/?a=b",     // a query
		"http://192.0.2.10:3128,evil:1",   // a list
		"http://:3128",                    // no host
		"http://192.0.2.10:3128#fragment", // a fragment
	} {
		if got, err := ParseAgentProxy(bad); err == nil {
			t.Errorf("ParseAgentProxy(%q) = %q, want an error", bad, got)
		}
	}
}

// proxyFor is the proxy a Go client (agy, and Go's own net/http) picks for https://host under env,
// with the same NO_PROXY rules curl, Node and Rust's reqwest follow for plain names.
func proxyFor(t *testing.T, env map[string]string, host string) string {
	t.Helper()
	cfg := httpproxy.Config{HTTPSProxy: env["HTTPS_PROXY"], HTTPProxy: env["HTTP_PROXY"], NoProxy: env["NO_PROXY"]}
	u, err := cfg.ProxyFunc()(&url.URL{Scheme: "https", Host: host})
	if err != nil {
		t.Fatal(err)
	}
	if u == nil {
		return ""
	}
	return u.String()
}

// An agent on a devbox reaches its provider through the US proxy, and everything else its tools
// fetch (git, package registries, Docker, apt, Hetzner, the tailnet, this server) directly.
func TestAgentProxyEnvRoutesOnlyProviderTraffic(t *testing.T) {
	t.Parallel()
	const proxy = "http://192.0.2.10:3128"
	env, err := AgentProxyEnv(proxy, "https://intelligence.example.com", []string{"pdw.example.org", " ", "cdn.example.net"})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "grpc_proxy"} {
		if env[k] != proxy {
			t.Errorf("%s = %q, want %q", k, env[k], proxy)
		}
	}
	if env["NODE_USE_ENV_PROXY"] != "1" {
		t.Errorf("NODE_USE_ENV_PROXY = %q", env["NODE_USE_ENV_PROXY"])
	}
	if env["NO_PROXY"] == "" || env["no_proxy"] != env["NO_PROXY"] {
		t.Errorf("NO_PROXY %q, no_proxy %q", env["NO_PROXY"], env["no_proxy"])
	}
	if strings.Contains(env["NO_PROXY"], " ") || strings.Contains(env["NO_PROXY"], ",,") {
		t.Errorf("NO_PROXY is not a clean list: %q", env["NO_PROXY"])
	}
	if len(env) != 8 {
		t.Errorf("env has %d variables, want 8: %v", len(env), env)
	}
	if err := paseo.CheckEnv(env); err != nil {
		t.Errorf("Paseo refuses the proxy env: %v", err)
	}
	// a tailnet address and MagicDNS names (any name under ts.net) go direct
	tailnetAddr := netip.AddrFrom4([4]byte{100, 100, 100, 100}).String()
	if !strings.Contains(","+env["NO_PROXY"]+",", ",ts.net,") {
		t.Errorf("NO_PROXY %q lacks the tailnet's MagicDNS names", env["NO_PROXY"])
	}
	// every host the US proxy allows, and the ones the CLIs were seen to use, go through it
	for _, h := range []string{"api.anthropic.com", "platform.claude.com", "claude.ai", "console.anthropic.com",
		"statsig.anthropic.com", "chatgpt.com", "ab.chatgpt.com", "auth.openai.com", "api.openai.com",
		"oauth2.googleapis.com", "cloudcode-pa.googleapis.com", "daily-cloudcode-pa.googleapis.com",
		"www.googleapis.com", "play.googleapis.com", "server.codeium.com", "antigravity.google"} {
		if got := proxyFor(t, env, h+":443"); got != proxy {
			t.Errorf("%s goes %q, want through %s", h, got, proxy)
		}
	}
	// the box's bulk traffic, its own loopback (agy's language server), the tailnet and the
	// server go direct
	for _, h := range []string{"localhost", "127.0.0.1", "[::1]", "github.com", "api.github.com",
		"codeload.github.com", "objects.githubusercontent.com", "ghcr.io", "pypi.org", "files.pythonhosted.org",
		"registry.npmjs.org", "registry-1.docker.io", "auth.docker.io", "production.cloudflare.docker.com",
		"download.docker.com", "archive.ubuntu.com", "security.ubuntu.com", "deb.debian.org",
		"proxy.golang.org", "sum.golang.org", "go.dev", "dl.google.com", "pkgs.tailscale.com",
		"fsn1.your-objectstorage.com", "robot-ws.your-server.de", "api.hetzner.cloud", "mirror.hetzner.com",
		"169.254.169.254", tailnetAddr, "intelligence.example.com",
		"pdw.example.org", "cdn.example.net", "astral.sh", "crates.io", "static.crates.io", "index.crates.io",
		"bun.sh", "nodejs.org"} {
		if got := proxyFor(t, env, h); got != "" {
			t.Errorf("%s goes through %q, want direct", h, got)
		}
	}
	// no proxy, no env: a host that is not a devbox runs its agents as before
	if env, err := AgentProxyEnv("", "https://intelligence.example.com", nil); err != nil || env != nil {
		t.Errorf("no proxy: %v, %v", env, err)
	}
	if _, err := AgentProxyEnv("https://192.0.2.10:3128", "", nil); err == nil {
		t.Error("a bad proxy URL was accepted")
	}
	if _, err := AgentProxyEnv(proxy, "", []string{"bad host"}); err == nil {
		t.Error("a bad NO_PROXY entry was accepted")
	}
}

// ParseNoProxy reads HOST_AGENT_NO_PROXY's comma-separated extra hosts.
func TestParseNoProxy(t *testing.T) {
	t.Parallel()
	got, err := ParseNoProxy(" pdw.example.org, .example.net ,198.51.100.0/24,,")
	if err != nil || strings.Join(got, ",") != "pdw.example.org,.example.net,198.51.100.0/24" {
		t.Errorf("ParseNoProxy = %v, %v", got, err)
	}
	for _, bad := range []string{"a b", "x=y", "*", "a\"b", "http://x"} {
		if _, err := ParseNoProxy(bad); err == nil {
			t.Errorf("ParseNoProxy(%q) accepted", bad)
		}
	}
}

// On a devbox, every agent the host starts carries the proxy env (with or without a login), and
// Paseo keeps it as the agent's launchEnv, so a resumed agent keeps going through the proxy.
func TestCreateAgentRoutesThroughTheAgentProxy(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	dir := leasedDir(t)
	proxyEnv, err := AgentProxyEnv("http://192.0.2.10:3128", "https://intelligence.example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	w := &Watcher{
		Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: d.URL(), Token: tok, ClientID: "test"})
		},
		RetryEvery: 50 * time.Millisecond, TurnPoll: 20 * time.Millisecond, Credentials: &dir, AgentEnv: proxyEnv,
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go w.Run(ctx)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })

	for _, a := range []CreateAgentArgs{
		{Cwd: t.TempDir(), Provider: "codex"},
		{Cwd: t.TempDir(), Provider: "claude", Login: "first@example.com"},
	} {
		raw, _ := json.Marshal(a)
		if _, err := execute(t, w, CreateAgentKind, string(raw)); err != nil {
			t.Fatal(err)
		}
		reqs := d.Requests("agent.create.request")
		env, _ := reqs[len(reqs)-1]["env"].(map[string]any)
		for k, v := range proxyEnv {
			if env[k] != v {
				t.Errorf("%s agent: %s = %v, want %q", a.Provider, k, env[k], v)
			}
		}
		if a.Login != "" && env["INTELLIGENCE_LOGIN"] != "claude:first@example.com" {
			t.Errorf("the login's pointers are gone: %v", env)
		}
	}
	// the Watcher's own map is never changed by a spawn
	if len(proxyEnv) != 8 {
		t.Errorf("AgentEnv was changed: %v", proxyEnv)
	}
}
