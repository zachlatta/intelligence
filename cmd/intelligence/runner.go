package main

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/web"
)

// hostRunner is a host's V2 run containers setup (HOST_RUNNER=on), README Run containers.
type hostRunner struct {
	StateDir     string       // HOST_RUNNER_STATE_DIR; default ~/.local/state/intelligence-runs
	GatewayURL   string       // HOST_RUNNER_GATEWAY_URL: the gateway's provider routes, https://<gateway>:<port>
	GatewayProxy string       // HOST_RUNNER_GATEWAY_PROXY: its CONNECT port, host:port; default the URL's host, 3128
	Hosts        []string     // /etc/hosts entries (name:addr) for the URL's and proxy's names, at a HOST_RUNNER_GATEWAY_ADDRS address
	Policy       netfw.Policy // HOST_RUNNER_GATEWAY_ADDRS: the gateway's addresses, the only ones run networks reach
	NFT          []string     // HOST_RUNNER_NFT: the nft command, e.g. "sudo -n nft"; default nft
	Binary       string       // HOST_RUNNER_BINARY: the intelligence binary containers mount; default this one
	GitName      string       // HOST_RUNNER_GIT_NAME
	GitEmail     string       // HOST_RUNNER_GIT_EMAIL
	// TranscriptDir is HOST_RUNNER_TRANSCRIPTS_DIR: where the agents' session files are copied out of
	// run containers, for the host's agent session ingest; default HOME, off for none.
	TranscriptDir string
	// ToolsDir is HOST_RUNNER_TOOLS_DIR: a directory of tools the runtime image does not bake (pdw,
	// in its bin/), mounted read-only in every run container; unset mounts none.
	ToolsDir string
	// SavedCopies is HOST_RUNNER_SAVED_COPIES: runs start from copies of their repositories the host
	// keeps; on unless it is off.
	SavedCopies bool
	// SavedSetups is HOST_RUNNER_SAVED_SETUPS: runs also start from what their repositories' setups made
	// before; on unless it, or SavedCopies, is off.
	SavedSetups bool
}

// hostRunnerConfig reads HOST_RUNNER and its variables: nil when it is off (the default).
func hostRunnerConfig(getenv func(string) string, executable func() (string, error)) (*hostRunner, error) {
	switch v := getenv("HOST_RUNNER"); v {
	case "", "off":
		for _, k := range []string{"HOST_RUNNER_STATE_DIR", "HOST_RUNNER_GATEWAY_URL", "HOST_RUNNER_GATEWAY_PROXY", "HOST_RUNNER_GATEWAY_ADDRS",
			"HOST_RUNNER_NFT", "HOST_RUNNER_BINARY", "HOST_RUNNER_TRANSCRIPTS_DIR", "HOST_RUNNER_TOOLS_DIR", "HOST_RUNNER_SAVED_COPIES", "HOST_RUNNER_SAVED_SETUPS"} {
			if getenv(k) != "" {
				return nil, fmt.Errorf("%s is set but HOST_RUNNER is not on", k)
			}
		}
		return nil, nil
	case "on":
	default:
		return nil, fmt.Errorf("HOST_RUNNER %q: want on or off", v)
	}
	r := &hostRunner{StateDir: strings.TrimSpace(getenv("HOST_RUNNER_STATE_DIR")), GitName: getenv("HOST_RUNNER_GIT_NAME"),
		GitEmail: getenv("HOST_RUNNER_GIT_EMAIL"), Binary: strings.TrimSpace(getenv("HOST_RUNNER_BINARY"))}
	if r.StateDir == "" {
		home := getenv("HOME")
		if home == "" {
			return nil, errors.New("HOST_RUNNER_STATE_DIR is not set and there is no HOME")
		}
		r.StateDir = filepath.Join(home, ".local", "state", "intelligence-runs")
	}
	if !filepath.IsAbs(r.StateDir) {
		return nil, fmt.Errorf("HOST_RUNNER_STATE_DIR %q: want an absolute path", r.StateDir)
	}
	switch v := strings.TrimSpace(getenv("HOST_RUNNER_TRANSCRIPTS_DIR")); v {
	case "off":
	case "":
		r.TranscriptDir = getenv("HOME")
	default:
		if !filepath.IsAbs(v) {
			return nil, fmt.Errorf("HOST_RUNNER_TRANSCRIPTS_DIR %q: want an absolute path, or off", v)
		}
		r.TranscriptDir = v
	}
	if r.ToolsDir = strings.TrimSpace(getenv("HOST_RUNNER_TOOLS_DIR")); r.ToolsDir != "" && !filepath.IsAbs(r.ToolsDir) {
		return nil, fmt.Errorf("HOST_RUNNER_TOOLS_DIR %q: want an absolute path", r.ToolsDir)
	}
	for name, on := range map[string]*bool{"HOST_RUNNER_SAVED_COPIES": &r.SavedCopies, "HOST_RUNNER_SAVED_SETUPS": &r.SavedSetups} {
		switch v := strings.TrimSpace(getenv(name)); v {
		case "", "on":
			*on = true
		case "off":
		default:
			return nil, fmt.Errorf("%s %q: want on or off", name, v)
		}
	}
	r.SavedSetups = r.SavedSetups && r.SavedCopies
	raw := strings.TrimSpace(getenv("HOST_RUNNER_GATEWAY_URL"))
	u, err := url.Parse(raw)
	if raw == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("HOST_RUNNER_GATEWAY_URL %q: want https://<gateway>:<port>, the gateway run containers reach", raw)
	}
	u.Path = ""
	r.GatewayURL = u.String()
	r.GatewayProxy = net.JoinHostPort(u.Hostname(), "3128")
	if v := strings.TrimSpace(getenv("HOST_RUNNER_GATEWAY_PROXY")); v != "" {
		if h, p, err := net.SplitHostPort(v); err != nil || h == "" || p == "" {
			return nil, fmt.Errorf("HOST_RUNNER_GATEWAY_PROXY %q: want host:port", v)
		}
		r.GatewayProxy = v
	}
	var addrs []netip.Addr
	for _, s := range strings.Split(getenv("HOST_RUNNER_GATEWAY_ADDRS"), ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("HOST_RUNNER_GATEWAY_ADDRS: %q is not an address", s)
		}
		addrs = append(addrs, a)
	}
	if len(addrs) == 0 {
		return nil, errors.New("HOST_RUNNER_GATEWAY_ADDRS is not set: the gateway's addresses, the only ones run networks may reach")
	}
	r.Policy = netfw.GatewayPolicy(addrs...)
	if err := r.Policy.Validate(); err != nil {
		return nil, fmt.Errorf("HOST_RUNNER_GATEWAY_ADDRS: %w", err)
	}
	r.Hosts = gatewayHosts(addrs, u.Hostname(), r.GatewayProxy)
	r.NFT = strings.Fields(getenv("HOST_RUNNER_NFT"))
	if r.Binary == "" {
		if r.Binary, err = executable(); err != nil {
			return nil, fmt.Errorf("HOST_RUNNER_BINARY is not set and this binary's path is unknown: %w", err)
		}
	}
	if !filepath.IsAbs(r.Binary) {
		return nil, fmt.Errorf("HOST_RUNNER_BINARY %q: want an absolute path", r.Binary)
	}
	return r, nil
}

// gatewayHosts is the /etc/hosts entries for the gateway's names among hostports (a host or
// host:port; addresses need none), each at the first IPv4 address of addrs, else the first: a run
// network resolves no names (README, Run network isolation, DNS).
func gatewayHosts(addrs []netip.Addr, hostports ...string) []string {
	at := addrs[0]
	for _, a := range addrs {
		if a.Unmap().Is4() {
			at = a.Unmap()
			break
		}
	}
	addr := at.String()
	if at.Is6() {
		addr = "[" + addr + "]"
	}
	var hosts []string
	seen := map[string]bool{}
	for _, hp := range hostports {
		h := hp
		if host, _, err := net.SplitHostPort(hp); err == nil {
			h = host
		}
		if _, err := netip.ParseAddr(h); err == nil || h == "" || seen[h] {
			continue
		}
		seen[h] = true
		hosts = append(hosts, h+":"+addr)
	}
	return hosts
}

// runCheckpointsConfig reads RUN_CHECKPOINTS_S3_* (V2): the object storage run checkpoints go to.
// Nil when RUN_CHECKPOINTS_S3_BUCKET is unset.
func runCheckpointsConfig(getenv func(string) string) (*devbox.ObjectStore, error) {
	s := &devbox.ObjectStore{Endpoint: strings.TrimSpace(getenv("RUN_CHECKPOINTS_S3_ENDPOINT")), Bucket: strings.TrimSpace(getenv("RUN_CHECKPOINTS_S3_BUCKET")),
		Region: strings.TrimSpace(getenv("RUN_CHECKPOINTS_S3_REGION")), AccessKeyID: strings.TrimSpace(getenv("RUN_CHECKPOINTS_S3_ACCESS_KEY_ID")),
		SecretAccessKey: strings.TrimSpace(getenv("RUN_CHECKPOINTS_S3_SECRET_ACCESS_KEY"))}
	if s.Bucket == "" {
		if s.Endpoint != "" || s.AccessKeyID != "" || s.SecretAccessKey != "" {
			return nil, errors.New("RUN_CHECKPOINTS_S3_BUCKET is not set but other RUN_CHECKPOINTS_S3_ variables are")
		}
		return nil, nil
	}
	if s.Endpoint == "" || s.AccessKeyID == "" || s.SecretAccessKey == "" {
		return nil, errors.New("RUN_CHECKPOINTS_S3_BUCKET needs RUN_CHECKPOINTS_S3_ENDPOINT, _ACCESS_KEY_ID and _SECRET_ACCESS_KEY")
	}
	if _, err := s.PresignGet("check", time.Minute); err != nil { // only checks that the settings sign
		return nil, fmt.Errorf("RUN_CHECKPOINTS_S3_*: %w", err)
	}
	return s, nil
}

// runnerManagerConfig is the host's runner.HostConfig, less what needs the running client.
func (r *hostRunner) managerConfig() runner.HostConfig {
	return runner.HostConfig{StateDir: r.StateDir, Policy: r.Policy, Binary: r.Binary, GatewayURL: r.GatewayURL,
		GatewayProxy: r.GatewayProxy, Hosts: r.Hosts, GitName: r.GitName, GitEmail: r.GitEmail, TranscriptDir: r.TranscriptDir, ToolsDir: r.ToolsDir, SavedCopies: r.SavedCopies, SavedSetups: r.SavedSetups, Engine: runner.Docker{},
		Network: &netfw.Manager{NFT: r.NFT}}
}

// gitCredentials is the secret broker's client on socket, or nil when it is unset.
func gitCredentials(socket string) web.GitCredentials {
	if socket == "" {
		return nil
	}
	return secretbroker.NewClient(socket)
}

// secretRequests is the secret broker's client on socket, for V2 admission requests, or nil when
// it is unset.
func secretRequests(socket string) web.SecretRequests {
	if socket == "" {
		return nil
	}
	return secretbroker.NewClient(socket)
}

// githubAccess is the secret broker's client on socket, for whether the GitHub App reaches a
// repository, or nil when it is unset.
func githubAccess(socket string) web.GitHubAccess {
	if socket == "" {
		return nil
	}
	return secretbroker.NewClient(socket)
}
