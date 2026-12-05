package runner

import (
	"slices"
	"strings"
	"testing"
)

// A run container's DNS is a sinkhole (netfw.ContainerArgs), so the gateway's name reaches it only
// as an /etc/hosts entry: each of ContainerSpec.Hosts is one --add-host, before the image.
func TestDockerRunArgsAddsHosts(t *testing.T) {
	args := DockerRunArgs(ContainerSpec{Name: "ir-x", Image: "img@sha256:abc", Hosts: []string{"gw.example:203.0.113.9"},
		Network: []string{"--network", "ir-x"}, Cmd: []string{"intelligence", "runner"}})
	i := slices.Index(args, "--add-host")
	if i < 0 || args[i+1] != "gw.example:203.0.113.9" {
		t.Fatalf("no --add-host: %s", strings.Join(args, " "))
	}
	if img := slices.Index(args, "img@sha256:abc"); i > img {
		t.Fatalf("--add-host after the image: %s", strings.Join(args, " "))
	}
	if args := DockerRunArgs(ContainerSpec{Name: "ir-x", Image: "img"}); slices.Contains(args, "--add-host") {
		t.Fatalf("--add-host with no hosts: %s", strings.Join(args, " "))
	}
}

// The CLIs reach the gateway's provider routes directly, not through its CONNECT port (which
// refuses the gateway's own tailnet address): with a proxy, NO_PROXY adds the gateway's host to the
// image's loopback list.
func TestGatewayNoProxy(t *testing.T) {
	for url, want := range map[string]string{
		"https://gw.example:8443":   "localhost,127.0.0.1,::1,gw.example",
		"https://203.0.113.9:8443":  "localhost,127.0.0.1,::1,203.0.113.9",
		"https://[2001:db8::9]:443": "localhost,127.0.0.1,::1,2001:db8::9",
		"":                          "",
		"::bad":                     "",
	} {
		if got := gatewayNoProxy(url); got != want {
			t.Errorf("gatewayNoProxy(%q) = %q, want %q", url, got, want)
		}
	}
}
