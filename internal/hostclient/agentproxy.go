package hostclient

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// An ephemeral devbox runs in a European datacenter, but its agents use personal plans that are
// used from a US home network everywhere else. Its agent CLIs (claude, codex, agy) therefore reach
// their providers through an HTTP CONNECT proxy on that network, over the tailnet: a plain TCP
// tunnel, so each CLI keeps its own TLS and headers. Only the agents get the proxy (Paseo's env
// for each agent the host starts, which it keeps as the agent's launchEnv and replays on resume);
// the box's own services (git, Docker, apt, uv) stay direct. An agent's tools inherit its env, so
// NO_PROXY sends their bulk traffic (git hosts, package registries, Docker, apt, Hetzner, the
// tailnet, this server) direct too: the proxy refuses any host that is not a provider's.
//
// The three CLIs were checked against a recording proxy with no network (docker --network none):
// claude (CONNECT api.anthropic.com), codex (CONNECT api.openai.com) and agy, whose language
// server runs inside the agy process and listens on loopback (CONNECT www.googleapis.com,
// daily-cloudcode-pa.googleapis.com, play.googleapis.com), each sent every request through
// HTTPS_PROXY and resolved no provider name itself. agy is Go (net/http's ProxyFromEnvironment):
// it reads HTTPS_PROXY and NO_PROXY, not grpc_proxy, which is set for gRPC C-core clients.

// agentNoProxy is what an agent on a devbox reaches directly. Each plain name matches itself and
// its subdomains (Go, curl, Node and Rust's reqwest all read it so); none is a provider's.
var agentNoProxy = []string{
	// loopback (agy's language server, local dev servers), link-local (the cloud metadata
	// service), the tailnet (its address ranges, tailnetRanges, and MagicDNS names) and mDNS
	"localhost", "127.0.0.1", "::1", "127.0.0.0/8", "169.254.0.0/16", tailnetRanges[0].String(), tailnetRanges[1].String(),
	".local", "ts.net",
	// git hosts
	"github.com", "githubusercontent.com", "ghcr.io",
	// package registries and toolchains
	"pypi.org", "pythonhosted.org", "astral.sh", "npmjs.org", "npmjs.com", "yarnpkg.com", "nodejs.org", "bun.sh",
	"golang.org", "go.dev", "dl.google.com", "crates.io", "rust-lang.org",
	// containers and OS packages
	"docker.io", "docker.com", "ubuntu.com", "debian.org", "launchpadcontent.net", "tailscale.com",
	// Hetzner: Robot, Cloud, mirrors and object storage
	"hetzner.com", "hetzner.cloud", "your-server.de", "your-objectstorage.com",
}

// tailnetRanges are Tailscale's address ranges: its CGNAT IPv4 range and its IPv6 ULA range.
var tailnetRanges = [2]netip.Prefix{
	netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10),
	netip.PrefixFrom(netip.AddrFrom16([16]byte{0xfd, 0x7a, 0x11, 0x5c, 0xa1, 0xe0}), 48),
}

// ParseAgentProxy checks a devbox agent proxy's URL (HOST_AGENT_PROXY, DEVBOXES_AGENT_PROXY_URL):
// http://<host>:<port>, a plain HTTP CONNECT proxy, with no credentials, path or query, since it is
// kept in each agent's env on disk. It returns the URL in canonical form, or "" for "".
func ParseAgentProxy(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	bad := errors.New("want http://<host>:<port>, an HTTP CONNECT proxy, with no credentials or path")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Opaque != "" || u.User != nil || (u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", bad
	}
	host, port := u.Hostname(), u.Port()
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return "", bad
	}
	if net.ParseIP(host) == nil && !dnsName.MatchString(host) {
		return "", bad
	}
	return "http://" + net.JoinHostPort(host, port), nil
}

var (
	dnsName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)
	// a NO_PROXY entry: a name (a leading "." for subdomains only), an address or a CIDR range
	noProxyEntry = regexp.MustCompile(`^\.?[A-Za-z0-9][A-Za-z0-9.:-]*(/[0-9]{1,3})?$`)
)

// ParseNoProxy reads a comma-separated list of extra hosts an agent reaches directly
// (HOST_AGENT_NO_PROXY, DEVBOXES_AGENT_NO_PROXY): names, addresses or CIDR ranges.
func ParseNoProxy(raw string) ([]string, error) {
	var out []string
	for _, e := range strings.Split(raw, ",") {
		if e = strings.TrimSpace(e); e == "" {
			continue
		}
		if !noProxyEntry.MatchString(e) {
			return nil, fmt.Errorf("NO_PROXY entry %q: want a host name, an address or a CIDR range", e)
		}
		out = append(out, e)
	}
	return out, nil
}

// AgentProxyEnv is the env every agent on the host starts with to send its provider traffic
// through proxy (an http://host:port CONNECT proxy): the proxy variables each CLI reads, in both
// cases, and NO_PROXY for everything else it fetches, with the server's own host (serverURL) and
// extra. No proxy: nil.
func AgentProxyEnv(proxy, serverURL string, extra []string) (map[string]string, error) {
	proxy, err := ParseAgentProxy(proxy)
	if err != nil || proxy == "" {
		return nil, err
	}
	no := append([]string(nil), agentNoProxy...)
	if u, err := url.Parse(strings.TrimSpace(serverURL)); err == nil && u.Hostname() != "" {
		no = append(no, u.Hostname())
	}
	for _, e := range extra {
		if e = strings.TrimSpace(e); e == "" {
			continue
		}
		if !noProxyEntry.MatchString(e) {
			return nil, fmt.Errorf("NO_PROXY entry %q: want a host name, an address or a CIDR range", e)
		}
		no = append(no, e)
	}
	list := strings.Join(no, ",")
	return map[string]string{
		"HTTPS_PROXY": proxy, "https_proxy": proxy, "HTTP_PROXY": proxy, "http_proxy": proxy,
		// gRPC C-core clients read grpc_proxy; Node 24+ reads the proxy variables only with this on
		"grpc_proxy": proxy, "NODE_USE_ENV_PROXY": "1",
		"NO_PROXY": list, "no_proxy": list,
	}, nil
}

// withAgentEnv is base (the host's env for every agent, such as AgentProxyEnv) with login's own
// pointers (LoginEnv) over it, in a new map.
func withAgentEnv(base, login map[string]string) map[string]string {
	if len(base) == 0 {
		return login
	}
	env := maps.Clone(base)
	maps.Copy(env, login)
	return env
}
