package netfw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
)

const testRun = "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"

// gw is a documentation address (RFC 5737) standing in for the gateway's tailnet address.
var gw = netip.MustParseAddr("192.0.2.10")

func TestNamesForDerivesShortStableNames(t *testing.T) {
	n, err := NamesFor(testRun)
	if err != nil {
		t.Fatal(err)
	}
	want := Names{
		Short:        "0f1e2d3c4b5a",
		Network:      "ir-0f1e2d3c4b5a",
		Bridge:       "br-ir0f1e2d3c4b",
		ForwardChain: "run_0f1e2d3c4b5a_fwd",
		InputChain:   "run_0f1e2d3c4b5a_in",
	}
	if n != want {
		t.Fatalf("NamesFor = %+v, want %+v", n, want)
	}
	if len(n.Bridge) > 15 {
		t.Fatalf("bridge name %q is longer than IFNAMSIZ-1", n.Bridge)
	}
	// the devbox image's DOCKER-USER chain admits only docker0, br-+ and tailscale0
	if !strings.HasPrefix(n.Bridge, "br-") {
		t.Fatalf("bridge %q must start with br-", n.Bridge)
	}
	upper, err := NamesFor(strings.ToUpper(testRun))
	if err != nil || upper != n {
		t.Fatalf("NamesFor(upper) = %+v, %v; want the same names", upper, err)
	}
}

func TestNamesForRefusesIDsThatAreNotHex(t *testing.T) {
	for _, id := range []string{"", "short", "0f1e2d3c-4b5", `0f1e2d3c4b5a"; flush ruleset`, "zzzzzzzzzzzzzzzz", "0f1e2d3c 4b5a6978"} {
		if _, err := NamesFor(id); err == nil {
			t.Errorf("NamesFor(%q) accepted", id)
		}
	}
}

func TestPolicyValidateAcceptsGatewayAnywhereButAllowOnlyPublic(t *testing.T) {
	tailnet := netip.AddrFrom4([4]byte{100, 100, 1, 2})
	lan := netip.AddrFrom4([4]byte{192, 168, 1, 2})
	ok := []Policy{
		{},
		GatewayPolicy(gw),
		GatewayPolicy(tailnet),
		GatewayPolicy(lan), // host gateway mode: the gateway on the host or the LAN
		{Gateway: []Endpoint{{Prefix: netip.PrefixFrom(gw, 32), Ports: []uint16{8443}}},
			Allow: []Endpoint{{Prefix: netip.MustParsePrefix("203.0.113.0/24"), Ports: []uint16{443}}}},
		{Allow: []Endpoint{{Prefix: netip.MustParsePrefix("2001:db8::/32"), Ports: []uint16{443}}}},
	}
	for i, p := range ok {
		if err := p.Validate(); err != nil {
			t.Errorf("ok[%d] %+v: %v", i, p, err)
		}
	}
	pfx := func(a netip.Addr, bits int) netip.Prefix { return netip.PrefixFrom(a, bits) }
	bad := map[string]Policy{
		"gateway range":       {Gateway: []Endpoint{{Prefix: netip.MustParsePrefix("192.0.2.0/24"), Ports: []uint16{8443}}}},
		"gateway no ports":    {Gateway: []Endpoint{{Prefix: pfx(gw, 32)}}},
		"gateway port 0":      {Gateway: []Endpoint{{Prefix: pfx(gw, 32), Ports: []uint16{0}}}},
		"gateway loopback":    GatewayPolicy(netip.MustParseAddr("127.0.0.1")),
		"gateway unspecified": GatewayPolicy(netip.IPv4Unspecified()),
		"gateway invalid":     {Gateway: []Endpoint{{Ports: []uint16{8443}}}},
		"allow private":       {Allow: []Endpoint{{Prefix: pfx(lan, 32), Ports: []uint16{443}}}},
		"allow tailnet":       {Allow: []Endpoint{{Prefix: pfx(tailnet, 32), Ports: []uint16{443}}}},
		"allow metadata":      {Allow: []Endpoint{{Prefix: netip.MustParsePrefix("169.254.169.254/32"), Ports: []uint16{80}}}},
		"allow loopback":      {Allow: []Endpoint{{Prefix: netip.MustParsePrefix("127.0.0.1/32"), Ports: []uint16{80}}}},
		"allow everything":    {Allow: []Endpoint{{Prefix: netip.MustParsePrefix("0.0.0.0/0"), Ports: []uint16{443}}}},
		"allow covers lan":    {Allow: []Endpoint{{Prefix: pfx(netip.AddrFrom4([4]byte{192, 0, 0, 0}), 8), Ports: []uint16{443}}}},
		"allow v6 ula":        {Allow: []Endpoint{{Prefix: netip.MustParsePrefix("fd00::1/128"), Ports: []uint16{443}}}},
		"allow v6 link-local": {Allow: []Endpoint{{Prefix: netip.MustParsePrefix("fe80::1/128"), Ports: []uint16{443}}}},
		"allow v6 everything": {Allow: []Endpoint{{Prefix: netip.MustParsePrefix("::/0"), Ports: []uint16{443}}}},
		"allow v4-mapped lan": {Allow: []Endpoint{{Prefix: netip.PrefixFrom(netip.AddrFrom16(lan.As16()), 128), Ports: []uint16{443}}}},
		"allow no ports":      {Allow: []Endpoint{{Prefix: netip.MustParsePrefix("203.0.113.5/32")}}},
	}
	for name, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("%s: Validate accepted %+v", name, p)
		}
	}
}

func TestRenderRunAllowsOnlyTheGatewayAndRunTraffic(t *testing.T) {
	n, _ := NamesFor(testRun)
	p := Policy{
		Gateway: []Endpoint{{Prefix: netip.PrefixFrom(gw, 32), Ports: []uint16{3128, 8443, 3128}}},
		Allow:   []Endpoint{{Prefix: netip.MustParsePrefix("203.0.113.0/24"), Ports: []uint16{443}}},
	}
	got := RenderApply(n, p)
	for _, want := range []string{
		"table inet intelligence_runner {",
		"map fwd_runs { type ifname : verdict; }",
		"chain forward { type filter hook forward priority filter - 10; policy accept; }",
		"chain input { type filter hook input priority filter - 10; policy accept; }",
		"flush chain inet intelligence_runner forward\n",
		"add rule inet intelligence_runner forward iifname vmap @fwd_runs\n",
		`add rule inet intelligence_runner forward iifname "br-ir*" counter reject with icmpx admin-prohibited` + "\n",
		`add rule inet intelligence_runner input iifname "br-ir*" counter reject with icmpx admin-prohibited` + "\n",
		"add chain inet intelligence_runner run_0f1e2d3c4b5a_fwd\nflush chain inet intelligence_runner run_0f1e2d3c4b5a_fwd\n",
		`add rule inet intelligence_runner run_0f1e2d3c4b5a_fwd oifname "br-ir0f1e2d3c4b" accept` + "\n",
		"add rule inet intelligence_runner run_0f1e2d3c4b5a_fwd meta l4proto tcp ct original ip daddr 192.0.2.10/32 ct original proto-dst { 3128, 8443 } accept\n",
		"add rule inet intelligence_runner run_0f1e2d3c4b5a_fwd meta l4proto tcp ct original ip daddr 203.0.113.0/24 ct original proto-dst { 443 } accept\n",
		"add rule inet intelligence_runner run_0f1e2d3c4b5a_fwd counter reject with icmpx admin-prohibited\n",
		"add rule inet intelligence_runner run_0f1e2d3c4b5a_in meta l4proto tcp ct original ip daddr 192.0.2.10/32 ct original proto-dst { 3128, 8443 } accept\n",
		"add rule inet intelligence_runner run_0f1e2d3c4b5a_in counter reject with icmpx admin-prohibited\n",
		`add element inet intelligence_runner fwd_runs { "br-ir0f1e2d3c4b" : jump run_0f1e2d3c4b5a_fwd }` + "\n",
		`add element inet intelligence_runner in_runs { "br-ir0f1e2d3c4b" : jump run_0f1e2d3c4b5a_in }` + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("script lacks %q:\n%s", want, got)
		}
	}
	// the bypass list never opens the host: the input chain names only the gateway
	inChain := got[strings.Index(got, "add chain inet intelligence_runner run_0f1e2d3c4b5a_in"):]
	if strings.Contains(inChain[:strings.Index(inChain, "add element")], "203.0.113.0/24") {
		t.Fatalf("the input chain admits an allow-list endpoint:\n%s", got)
	}
	// each verdict map entry is added only after the chain it jumps to is complete, and the
	// last rule of each run chain rejects
	if strings.Index(got, "add element") < strings.LastIndex(got, "counter reject") {
		t.Fatalf("a run is wired in before its chains are complete:\n%s", got)
	}
	if v6 := RenderApply(n, GatewayPolicy(netip.MustParseAddr("2001:db8::7"))); !strings.Contains(v6, "ct original ip6 daddr 2001:db8::7/128 ct original proto-dst { 3128, 8443 } accept") {
		t.Fatalf("IPv6 gateway rule missing:\n%s", v6)
	}
}

func TestRenderRemoveDeletesTheRunsRulesEvenIfAbsent(t *testing.T) {
	n, _ := NamesFor(testRun)
	got := RenderRemove(n)
	// declaring before deleting makes the transaction succeed whether or not the run was wired
	order := []string{
		"table inet intelligence_runner {",
		"add chain inet intelligence_runner run_0f1e2d3c4b5a_fwd\n",
		"add chain inet intelligence_runner run_0f1e2d3c4b5a_in\n",
		`add element inet intelligence_runner fwd_runs { "br-ir0f1e2d3c4b" : jump run_0f1e2d3c4b5a_fwd }`,
		`add element inet intelligence_runner in_runs { "br-ir0f1e2d3c4b" : jump run_0f1e2d3c4b5a_in }`,
		`delete element inet intelligence_runner fwd_runs { "br-ir0f1e2d3c4b" }`,
		`delete element inet intelligence_runner in_runs { "br-ir0f1e2d3c4b" }`,
		"flush chain inet intelligence_runner run_0f1e2d3c4b5a_fwd\ndelete chain inet intelligence_runner run_0f1e2d3c4b5a_fwd\n",
		"flush chain inet intelligence_runner run_0f1e2d3c4b5a_in\ndelete chain inet intelligence_runner run_0f1e2d3c4b5a_in\n",
	}
	at := 0
	for _, want := range order {
		i := strings.Index(got[at:], want)
		if i < 0 {
			t.Fatalf("script lacks %q after offset %d:\n%s", want, at, got)
		}
		at += i + len(want)
	}
	// the fail-closed default stays: removing a run never removes the base drop
	if !strings.Contains(got, `forward iifname "br-ir*" counter reject`) {
		t.Fatalf("remove script dropped the base rules:\n%s", got)
	}
}

type call struct {
	name  string
	args  []string
	stdin string
}

func (c call) String() string { return c.name + " " + strings.Join(c.args, " ") }

type fakeRunner struct {
	mu      sync.Mutex
	calls   []call
	respond func(c call) ([]byte, error)
}

func (f *fakeRunner) Run(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	c := call{name, append([]string(nil), args...), string(stdin)}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	if f.respond == nil {
		return nil, nil
	}
	return f.respond(c)
}

func (f *fakeRunner) called() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

func inspectJSON(t *testing.T, n Names, runID string, p Policy, containers int) []byte {
	t.Helper()
	pol, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	cs := map[string]any{}
	for i := range containers {
		cs[fmt.Sprintf("c%d", i)] = map[string]any{"Name": fmt.Sprintf("ctr%d", i)}
	}
	out, err := json.Marshal([]map[string]any{{
		"Name":   n.Network,
		"Id":     "abc123",
		"Driver": "bridge",
		"Labels": map[string]string{LabelManaged: "true", LabelRun: runID, LabelPolicy: string(pol)},
		"Options": map[string]string{
			"com.docker.network.bridge.name": n.Bridge,
		},
		"IPAM":       map[string]any{"Config": []map[string]string{{"Subnet": "198.51.100.0/24", "Gateway": "198.51.100.1"}}},
		"Containers": cs,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func notFound(name string) error {
	return fmt.Errorf("exit status 1: Error response from daemon: network %s not found", name)
}

func TestCreateMakesTheBridgeThenWiresItsRules(t *testing.T) {
	n, _ := NamesFor(testRun)
	p := GatewayPolicy(gw)
	created := false
	f := &fakeRunner{respond: func(c call) ([]byte, error) {
		switch {
		case c.name == "docker" && c.args[0] == "network" && c.args[1] == "inspect":
			if !created {
				return []byte("[]\n"), notFound(n.Network)
			}
			return inspectJSON(t, n, testRun, p, 0), nil
		case c.name == "docker" && c.args[0] == "network" && c.args[1] == "create":
			created = true
			return []byte("abc123\n"), nil
		}
		return nil, nil
	}}
	m := &Manager{Runner: f}
	got, err := m.Create(context.Background(), testRun, p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != n.Network || got.Bridge != n.Bridge || got.ID != "abc123" || got.RunID != testRun {
		t.Fatalf("Create = %+v", got)
	}
	if len(got.Subnets) != 1 || got.Subnets[0] != netip.MustParsePrefix("198.51.100.0/24") {
		t.Fatalf("subnets = %v", got.Subnets)
	}
	calls := f.called()
	var kinds []string
	for _, c := range calls {
		switch {
		case c.name == "nft" && strings.Contains(c.stdin, "add element"):
			kinds = append(kinds, "nft-run")
		case c.name == "nft":
			kinds = append(kinds, "nft-base")
		default:
			kinds = append(kinds, c.args[0]+"-"+c.args[1])
		}
	}
	// the fail-closed base goes in before the bridge exists, the run's rules before it returns
	want := []string{"nft-base", "network-inspect", "network-create", "network-inspect", "nft-run"}
	if !slices.Equal(kinds, want) {
		t.Fatalf("calls = %v, want %v\n%v", kinds, want, calls)
	}
	for _, c := range calls {
		if c.name == "nft" && !slices.Equal(c.args, []string{"-f", "-"}) {
			t.Fatalf("nft args = %v", c.args)
		}
	}
	create := calls[2].args
	for _, want := range []string{
		"--driver", "bridge",
		"--label", LabelManaged + "=true",
		"--label", LabelRun + "=" + testRun,
		"-o", "com.docker.network.bridge.name=" + n.Bridge,
		"-o", "com.docker.network.bridge.enable_icc=true",
		n.Network,
	} {
		if !slices.Contains(create, want) {
			t.Errorf("network create lacks %q: %v", want, create)
		}
	}
	if create[len(create)-1] != n.Network {
		t.Errorf("network create's last arg = %q, want the network name", create[len(create)-1])
	}
	var label string
	for i, a := range create {
		if a == "--label" && strings.HasPrefix(create[i+1], LabelPolicy+"=") {
			label = strings.TrimPrefix(create[i+1], LabelPolicy+"=")
		}
	}
	var back Policy
	if err := json.Unmarshal([]byte(label), &back); err != nil || back.Gateway[0].Prefix != netip.PrefixFrom(gw, 32) {
		t.Fatalf("policy label %q does not round-trip: %v %+v", label, err, back)
	}
	if calls[4].stdin != RenderApply(n, p) {
		t.Fatalf("run rules = %q", calls[4].stdin)
	}
}

func TestCreateRemovesTheBridgeWhenItsRulesFail(t *testing.T) {
	n, _ := NamesFor(testRun)
	p := GatewayPolicy(gw)
	created := false
	f := &fakeRunner{respond: func(c call) ([]byte, error) {
		switch {
		case c.name == "nft" && strings.Contains(c.stdin, "add element"):
			return []byte("Error: Could not process rule: Operation not permitted"), errors.New("exit status 1")
		case c.name == "docker" && c.args[1] == "inspect":
			if !created {
				return nil, notFound(n.Network)
			}
			return inspectJSON(t, n, testRun, p, 0), nil
		case c.name == "docker" && c.args[1] == "create":
			created = true
		}
		return nil, nil
	}}
	m := &Manager{Runner: f}
	_, err := m.Create(context.Background(), testRun, p)
	if err == nil || !strings.Contains(err.Error(), "Operation not permitted") {
		t.Fatalf("Create err = %v, want the nft output", err)
	}
	calls := f.called()
	last := calls[len(calls)-1]
	if last.name != "docker" || !slices.Equal(last.args, []string{"network", "rm", n.Network}) {
		t.Fatalf("last call = %v, want the network removed", last)
	}
}

func TestCreateRefusesBeforeTouchingAnythingOnABadPolicy(t *testing.T) {
	f := &fakeRunner{}
	m := &Manager{Runner: f}
	bad := Policy{Allow: []Endpoint{{Prefix: netip.MustParsePrefix("169.254.169.254/32"), Ports: []uint16{80}}}}
	if _, err := m.Create(context.Background(), testRun, bad); err == nil {
		t.Fatal("Create accepted the metadata address")
	}
	if _, err := m.Create(context.Background(), "nope", GatewayPolicy(gw)); err == nil {
		t.Fatal("Create accepted a bad run id")
	}
	if c := f.called(); len(c) != 0 {
		t.Fatalf("calls = %v, want none", c)
	}
}

func TestCreateIsIdempotentForTheSameRunAndPolicy(t *testing.T) {
	n, _ := NamesFor(testRun)
	p := GatewayPolicy(gw)
	f := &fakeRunner{respond: func(c call) ([]byte, error) {
		if c.name == "docker" && c.args[1] == "inspect" {
			return inspectJSON(t, n, testRun, p, 1), nil
		}
		return nil, nil
	}}
	m := &Manager{Runner: f}
	if _, err := m.Create(context.Background(), testRun, p); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.called() {
		if c.name == "docker" && c.args[1] == "create" {
			t.Fatalf("created the network again: %v", f.called())
		}
	}
	// a different policy on the same network is refused: its label would disagree with its rules
	other := GatewayPolicy(netip.MustParseAddr("198.51.100.77"))
	if _, err := m.Create(context.Background(), testRun, other); err == nil {
		t.Fatal("Create re-wired an existing network with another policy")
	}
	// so is a network of that name made by someone else
	f.respond = func(c call) ([]byte, error) {
		if c.name == "docker" && c.args[1] == "inspect" {
			return inspectJSON(t, n, "another-run", p, 0), nil
		}
		return nil, nil
	}
	if _, err := m.Create(context.Background(), testRun, p); err == nil {
		t.Fatal("Create adopted a network labelled for another run")
	}
}

func TestRemoveDeletesTheNetworkBeforeItsRules(t *testing.T) {
	n, _ := NamesFor(testRun)
	f := &fakeRunner{}
	m := &Manager{Runner: f, NFT: []string{"sudo", "-n", "nft"}}
	if err := m.Remove(context.Background(), testRun); err != nil {
		t.Fatal(err)
	}
	calls := f.called()
	if len(calls) != 2 {
		t.Fatalf("calls = %v", calls)
	}
	if calls[0].name != "docker" || !slices.Equal(calls[0].args, []string{"network", "rm", n.Network}) {
		t.Fatalf("first call = %v, want docker network rm", calls[0])
	}
	if calls[1].name != "sudo" || !slices.Equal(calls[1].args, []string{"-n", "nft", "-f", "-"}) || calls[1].stdin != RenderRemove(n) {
		t.Fatalf("second call = %v / %q", calls[1], calls[1].stdin)
	}
}

func TestRemoveOfAMissingNetworkStillRemovesItsRules(t *testing.T) {
	n, _ := NamesFor(testRun)
	f := &fakeRunner{respond: func(c call) ([]byte, error) {
		if c.name == "docker" {
			return []byte("Error response from daemon: network " + n.Network + " not found\n"), errors.New("exit status 1")
		}
		return nil, nil
	}}
	m := &Manager{Runner: f}
	if err := m.Remove(context.Background(), testRun); err != nil {
		t.Fatal(err)
	}
	if c := f.called(); len(c) != 2 || c[1].name != "nft" {
		t.Fatalf("calls = %v", c)
	}
}

func TestRemoveKeepsTheRulesWhileContainersAreAttached(t *testing.T) {
	f := &fakeRunner{respond: func(c call) ([]byte, error) {
		if c.name == "docker" {
			return []byte("Error response from daemon: error while removing network: network ir-0f1e2d3c4b5a has active endpoints\n"), errors.New("exit status 1")
		}
		return nil, nil
	}}
	m := &Manager{Runner: f}
	err := m.Remove(context.Background(), testRun)
	if err == nil || !strings.Contains(err.Error(), "active endpoints") {
		t.Fatalf("Remove err = %v", err)
	}
	for _, c := range f.called() {
		if c.name == "nft" {
			t.Fatalf("removed the rules of a network still in use: %v", f.called())
		}
	}
}

func TestReconcileRewiresLiveNetworksAndDropsOrphanRules(t *testing.T) {
	live, _ := NamesFor(testRun)
	orphanRun := "aaaabbbbccccdddd"
	orphan, _ := NamesFor(orphanRun)
	p := GatewayPolicy(gw)
	nftList, err := json.Marshal(map[string]any{"nftables": []map[string]any{
		{"metainfo": map[string]any{"version": "1.1.6"}},
		{"table": map[string]any{"family": "inet", "name": Table}},
		{"chain": map[string]any{"family": "inet", "table": Table, "name": "forward"}},
		{"chain": map[string]any{"family": "inet", "table": Table, "name": "input"}},
		{"chain": map[string]any{"family": "inet", "table": Table, "name": live.ForwardChain}},
		{"chain": map[string]any{"family": "inet", "table": Table, "name": live.InputChain}},
		{"chain": map[string]any{"family": "inet", "table": Table, "name": orphan.ForwardChain}},
		{"chain": map[string]any{"family": "inet", "table": Table, "name": orphan.InputChain}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRunner{respond: func(c call) ([]byte, error) {
		switch {
		case c.name == "docker" && c.args[1] == "ls":
			return []byte("abc123\n"), nil
		case c.name == "docker" && c.args[1] == "inspect":
			return inspectJSON(t, live, testRun, p, 1), nil
		case c.name == "nft" && slices.Contains(c.args, "list"):
			return nftList, nil
		}
		return nil, nil
	}}
	m := &Manager{Runner: f}
	rep, err := m.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.Applied, []string{live.Network}) || !slices.Equal(rep.Removed, []string{orphan.Short}) {
		t.Fatalf("report = %+v", rep)
	}
	var scripts []string
	for _, c := range f.called() {
		if c.name == "nft" && c.stdin != "" {
			scripts = append(scripts, c.stdin)
		}
	}
	want := []string{RenderBase(), RenderApply(live, p), RenderRemove(orphan)}
	if !slices.Equal(scripts, want) {
		t.Fatalf("nft scripts:\n%q\nwant\n%q", scripts, want)
	}
	for _, c := range f.called() {
		if c.name == "docker" && c.args[1] == "ls" && !slices.Contains(c.args, "label="+LabelPolicy) {
			t.Fatalf("docker network ls = %v, want a filter on the policy label", c.args)
		}
	}
}

// Another process may make a run's network, then its rules, while this one reconciles: they stay.
func TestReconcileKeepsRulesMadeMeanwhile(t *testing.T) {
	n, _ := NamesFor(testRun)
	listed := false
	f := &fakeRunner{respond: func(c call) ([]byte, error) {
		switch {
		case c.name == "docker" && c.args[1] == "ls":
			listed = true // it is made just after
		case c.name == "nft" && slices.Contains(c.args, "list") && listed:
			return json.Marshal(map[string]any{"nftables": []map[string]any{{"chain": map[string]any{"family": "inet", "table": Table, "name": n.ForwardChain}}}})
		case c.name == "nft" && slices.Contains(c.args, "list"):
			return []byte(`{"nftables":[]}`), nil
		}
		return nil, nil
	}}
	rep, err := (&Manager{Runner: f}).Reconcile(context.Background())
	if err != nil || len(rep.Removed) != 0 {
		t.Fatalf("report = %+v (%v)", rep, err)
	}
}

func TestReconcileWithNoTableYetInstallsTheBase(t *testing.T) {
	f := &fakeRunner{respond: func(c call) ([]byte, error) {
		if c.name == "nft" && slices.Contains(c.args, "list") {
			return []byte("Error: No such file or directory\nlist table inet intelligence_runner\n"), errors.New("exit status 1")
		}
		return nil, nil
	}}
	m := &Manager{Runner: f}
	rep, err := m.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Applied)+len(rep.Removed) != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if c := f.called(); c[0].stdin != RenderBase() {
		t.Fatalf("first call = %v, want the base installed", c[0])
	}
}

func TestProbeReportsWhatIsMissing(t *testing.T) {
	f := &fakeRunner{respond: func(c call) ([]byte, error) {
		if c.name == "nft" {
			return []byte("Error: Operation not permitted (you must be root)"), errors.New("exit status 1")
		}
		return []byte("29.1.0\n"), nil
	}}
	got := (&Manager{Runner: f}).Probe(context.Background())
	if got.Available || !strings.Contains(got.Error, "you must be root") {
		t.Fatalf("Probe = %+v", got)
	}
	for _, c := range f.called() {
		if c.name == "nft" && !slices.Contains(c.args, "-c") {
			t.Fatalf("Probe changed the ruleset: %v", c)
		}
	}
	ok := (&Manager{Runner: &fakeRunner{}}).Probe(context.Background())
	if !ok.Available || ok.Error != "" {
		t.Fatalf("Probe = %+v", ok)
	}
}

func TestContainerArgsJoinTheRunNetworkWithDNSSinkholed(t *testing.T) {
	got, err := ContainerArgs(testRun)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--network", "ir-0f1e2d3c4b5a", "--dns", "192.0.2.1", "--dns-search", "."}
	if !slices.Equal(got, want) {
		t.Fatalf("ContainerArgs = %v, want %v", got, want)
	}
	if _, err := ContainerArgs("nope"); err == nil {
		t.Fatal("ContainerArgs accepted a bad run id")
	}
}

func TestPolicyNeverAdmitsTheDNSSinkhole(t *testing.T) {
	for name, p := range map[string]Policy{
		"allow the sinkhole":        {Allow: []Endpoint{{Prefix: netip.PrefixFrom(DNSServer, 32), Ports: []uint16{53}}}},
		"allow its /24":             {Allow: []Endpoint{{Prefix: netip.MustParsePrefix("192.0.2.0/24"), Ports: []uint16{443}}}},
		"allow a range covering it": {Allow: []Endpoint{{Prefix: netip.MustParsePrefix("192.0.0.0/22"), Ports: []uint16{443}}}},
		"gateway on the sinkhole":   GatewayPolicy(DNSServer),
	} {
		if err := p.Validate(); err == nil {
			t.Errorf("%s: Validate accepted %+v", name, p)
		}
	}
}
