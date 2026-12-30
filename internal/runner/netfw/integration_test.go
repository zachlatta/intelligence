package netfw

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestIsolationOnThisHost is T2.2's acceptance on a real host: it makes run networks with Docker,
// fences them with nftables and probes from containers what they can reach. It changes the host's
// firewall (only for br-ir* bridges), so it runs only with INTELLIGENCE_NETFW_TEST=1, Docker, and
// nft privilege: INTELLIGENCE_NETFW_NFT="sudo -n nft" if the test user lacks CAP_NET_ADMIN. The
// gateway is played by a public endpoint (INTELLIGENCE_NETFW_TEST_GATEWAY, default
// one.one.one.one:80), so it needs internet egress from Docker's default bridge; another public
// address on the same port (INTELLIGENCE_NETFW_TEST_OTHER, default example.com) stands for the
// rest of the internet. The client image (INTELLIGENCE_NETFW_TEST_IMAGE, default alpine:3) needs
// BusyBox nc. Nothing here needs the runner image (T2.1).
//
//	INTELLIGENCE_NETFW_TEST=1 INTELLIGENCE_NETFW_NFT="sudo -n nft" go test -run Isolation -v ./internal/runner/netfw
func TestIsolationOnThisHost(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Docker/nftables test in -short mode")
	}
	if os.Getenv("INTELLIGENCE_NETFW_TEST") != "1" {
		t.Skip("set INTELLIGENCE_NETFW_TEST=1 (with Docker and nft privilege) to fence real networks")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	m := &Manager{NFT: strings.Fields(envOr("INTELLIGENCE_NETFW_NFT", "nft"))}
	if c := m.Probe(ctx); !c.Available {
		t.Fatalf("this host cannot fence run networks: %s", c.Error)
	}
	image := envOr("INTELLIGENCE_NETFW_TEST_IMAGE", "alpine:3")
	if exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() != nil {
		if out, err := exec.CommandContext(ctx, "docker", "pull", "-q", image).CombinedOutput(); err != nil {
			t.Fatalf("docker pull %s: %v: %s", image, err, out)
		}
	}
	tableWasThere := exec.CommandContext(ctx, m.NFT[0], append(m.NFT[1:], "list", "table", "inet", Table)...).Run() == nil

	gwHost, gwPort, err := net.SplitHostPort(envOr("INTELLIGENCE_NETFW_TEST_GATEWAY", "one.one.one.one:80"))
	if err != nil {
		t.Fatal(err)
	}
	gwAddr := lookup4(ctx, t, gwHost)
	other := lookup4(ctx, t, envOr("INTELLIGENCE_NETFW_TEST_OTHER", "example.com"))
	if other == gwAddr {
		t.Fatalf("the other endpoint resolves to the gateway's address %s", gwAddr)
	}
	port := mustPort(t, gwPort)
	policy := Policy{Gateway: []Endpoint{{Prefix: netip.PrefixFrom(gwAddr, 32), Ports: []uint16{port}}}}

	// on is a network to start a container on; a run network's comes from ContainerArgs
	on := func(network string) []string { return []string{"--network", network} }
	probe := func(netArgs []string, host string, port uint16) bool {
		t.Helper()
		args := append(append([]string{"run", "--rm"}, netArgs...), image, "nc", "-z", "-w", "3", host, strconv.Itoa(int(port)))
		return exec.CommandContext(ctx, "docker", args...).Run() == nil
	}
	resolves := func(netArgs []string, name string) bool {
		t.Helper()
		args := append(append([]string{"run", "--rm"}, netArgs...), image, "nslookup", name)
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		return err == nil && strings.Contains(string(out), "Name:")
	}
	if !probe(on("bridge"), gwAddr.String(), port) {
		t.Skipf("Docker's default bridge cannot reach %s:%d, so the gateway check would prove nothing", gwAddr, port)
	}

	runA, runB := randomRun(t), randomRun(t)
	nA, _ := NamesFor(runA)
	nB, _ := NamesFor(runB)
	var containers []string
	cleanup := func() {
		for _, c := range containers {
			_ = exec.Command("docker", "rm", "-f", c).Run()
		}
		containers = nil
		for _, r := range []string{runA, runB} {
			if err := m.Remove(context.Background(), r); err != nil {
				t.Errorf("Remove(%s): %v", r, err)
			}
		}
		if !tableWasThere {
			if runs, err := m.wiredRuns(context.Background()); err == nil && len(runs) == 0 {
				_ = exec.Command(m.NFT[0], append(m.NFT[1:], "delete", "table", "inet", Table)...).Run()
			}
		}
	}
	t.Cleanup(cleanup)

	netA, err := m.Create(ctx, runA, policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(ctx, runA, policy); err != nil {
		t.Fatalf("Create again for the same run: %v", err)
	}
	if _, err := m.Create(ctx, runB, policy); err != nil {
		t.Fatal(err)
	}
	argsA, err := ContainerArgs(runA)
	if err != nil {
		t.Fatal(err)
	}
	argsB, err := ContainerArgs(runB)
	if err != nil {
		t.Fatal(err)
	}
	service := func(netArgs []string, name string) string {
		t.Helper()
		args := append(append([]string{"run", "-d", "--name", name}, netArgs...), image, "nc", "-lk", "-p", "5432", "-e", "true")
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("start %s: %v: %s", name, err, out)
		}
		containers = append(containers, name)
		ip, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name).Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(ip))
	}
	svcA := "netfw-test-svc-" + nA.Short
	service(argsA, svcA)
	sibling := service(argsB, "netfw-test-svc-"+nB.Short)

	host, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	go func() {
		for {
			c, err := host.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	hostPort := uint16(host.Addr().(*net.TCPAddr).Port)
	bridgeIP := strings.TrimSpace(mustOutput(ctx, t, "docker", "network", "inspect", "-f", "{{range .IPAM.Config}}{{.Gateway}}{{end}}", netA.Name))

	cases := []struct {
		name  string
		host  string
		port  uint16
		reach bool
	}{
		{"the gateway", gwAddr.String(), port, true},
		{"the run's own service, by name", svcA, 5432, true},
		{"the gateway on another port", gwAddr.String(), 443, false},
		{"another internet address", other.String(), port, false},
		{"the cloud metadata address", "169.254.169.254", 80, false},
		{"a host service on the bridge address", bridgeIP, hostPort, false},
		{"a sibling run's service", sibling, 5432, false},
	}
	if src := hostSource(t); src.IsValid() {
		cases = append(cases, struct {
			name  string
			host  string
			port  uint16
			reach bool
		}{"a host service on its LAN address", src.String(), hostPort, false})
	}
	for _, c := range cases {
		if got := probe(argsA, c.host, c.port); got != c.reach {
			t.Errorf("from run A, %s (%s:%d): reached = %v, want %v", c.name, c.host, c.port, got, c.reach)
		}
	}
	// the controls: off the run networks, the same endpoints answer, so the fence is what refused
	if !probe(on("bridge"), gwAddr.String(), 443) || !probe(on("bridge"), other.String(), port) {
		t.Logf("a control endpoint did not answer from the default bridge; those refusals prove less")
	}
	// containers on the host network and the default bridge are untouched
	if !probe(on("host"), gwAddr.String(), 443) {
		t.Errorf("a --network host container lost egress")
	}

	// DNS: under ContainerArgs, the run's own containers resolve by name and nothing else does
	if !resolves(argsA, svcA) {
		t.Errorf("from run A, the run's own service does not resolve by name")
	}
	if resolves(argsA, "netfw-test-svc-"+nB.Short) {
		t.Errorf("from run A, a sibling run's service resolves")
	}
	external := envOr("INTELLIGENCE_NETFW_TEST_OTHER", "example.com")
	if !resolves(on("bridge"), external) {
		t.Logf("the default bridge cannot resolve %s; the DNS refusal below proves less", external)
	}
	if resolves(argsA, external) {
		t.Errorf("from run A, %s resolves: DNS leaves the run", external)
	}
	if resolves(on(netA.Name), external) {
		t.Logf("without ContainerArgs' resolver, a run container resolves %s: the leak ContainerArgs closes", external)
	}
	// the host's own name under each of its search domains (on a tailnet host, its tailnet name),
	// found at run time and never printed
	names := hostNames(t)
	for i, name := range names {
		if resolves(argsA, name) {
			t.Errorf("from run A, the host's name under search domain #%d resolves", i)
		}
	}
	if len(names) == 0 {
		t.Logf("this host's name resolves under none of its search domains; no tailnet lookup to refuse")
	}

	// a run bridge without rules (its rules lost, or not yet written) has no egress at all
	bare := "br-ir" + randomRun(t)[:10]
	bareNet := "netfw-test-bare-" + bare[5:]
	if out, err := exec.CommandContext(ctx, "docker", "network", "create", "-o", bridgeNameOption+"="+bare, bareNet).CombinedOutput(); err != nil {
		t.Fatalf("create unfenced network: %v: %s", err, out)
	}
	if probe(on(bareNet), gwAddr.String(), port) {
		t.Errorf("a br-ir bridge with no run rules reached the internet")
	}
	_ = exec.Command("docker", "network", "rm", bareNet).Run()

	// Remove refuses while a container is attached, and keeps the fence
	if err := m.Remove(ctx, runB); err == nil {
		t.Fatalf("Remove(B) succeeded with a container attached")
	}
	if !ruleset(ctx, t, m, nB.Bridge) {
		t.Fatalf("run B's rules went while its service was attached")
	}

	cleanup()
	for _, n := range []Names{nA, nB} {
		if exec.CommandContext(ctx, "docker", "network", "inspect", n.Network).Run() == nil {
			t.Errorf("network %s outlived Remove", n.Network)
		}
		if ruleset(ctx, t, m, n.Bridge) || ruleset(ctx, t, m, n.ForwardChain) {
			t.Errorf("rules for %s outlived Remove", n.Network)
		}
	}
}

func ruleset(ctx context.Context, t *testing.T, m *Manager, needle string) bool {
	t.Helper()
	out, err := m.nft(ctx, nil, "list", "table", "inet", Table)
	if err != nil {
		return false
	}
	return strings.Contains(string(out), needle)
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func lookup4(ctx context.Context, t *testing.T, host string) netip.Addr {
	t.Helper()
	if a, err := netip.ParseAddr(host); err == nil {
		return a
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil || len(addrs) == 0 {
		t.Skipf("cannot resolve %s: %v", host, err)
	}
	return addrs[0].Unmap()
}

func mustPort(t *testing.T, s string) uint16 {
	t.Helper()
	p, err := net.LookupPort("tcp", s)
	if err != nil || p <= 0 || p > 65535 {
		t.Fatalf("port %q: %v", s, err)
	}
	return uint16(p)
}

func randomRun(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func mustOutput(ctx context.Context, t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	return string(out)
}

// hostNames are the host's short name joined to each search domain in /etc/resolv.conf, keeping
// those the host itself resolves.
func hostNames(t *testing.T) []string {
	t.Helper()
	h, err := os.Hostname()
	if err != nil {
		return nil
	}
	short, _, _ := strings.Cut(h, ".")
	conf, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	var names []string
	for _, line := range strings.Split(string(conf), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || (f[0] != "search" && f[0] != "domain") {
			continue
		}
		for _, d := range f[1:] {
			name := short + "." + strings.TrimSuffix(d, ".")
			if _, err := net.LookupHost(name); err == nil {
				names = append(names, name)
			}
		}
	}
	return names
}

// hostSource is the address this host sends from on its default route (a LAN or cloud address).
func hostSource(t *testing.T) netip.Addr {
	t.Helper()
	c, err := net.Dial("udp", "192.0.2.1:9")
	if err != nil {
		return netip.Addr{}
	}
	defer c.Close()
	ap, err := netip.ParseAddrPort(c.LocalAddr().String())
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr()
}
