// Package netfw gives each V2 run container its own Docker bridge network and fences it with host
// nftables rules, so the run reaches the agent API gateway (and an optional bypass list of public
// endpoints) and nothing else: not the host's own services, the LAN, the tailnet, the cloud
// metadata address or another run's network. Containers on one run's network (the run container
// and its services) still reach each other.
//
// The rules live in one table, inet intelligence_runner, owned by this package. Its base chains
// hook forward (traffic the host routes for a run) and input (traffic to the host itself), look
// the packet's input interface up in a verdict map of run bridges, and jump to that run's chain,
// which accepts traffic between the run's own containers and TCP to its gateway endpoints and
// rejects the rest. A packet from any br-ir* bridge with no entry in the map is rejected, so a
// run network whose rules are missing (a crash between steps, a reboot that emptied nftables
// before Reconcile ran) has no egress at all rather than all of it. nftables evaluates every
// table on a hook and a drop in any is final, so these chains only ever narrow what Docker and
// the host firewall allow; they never open anything.
package netfw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
)

const (
	// Table is the nftables table (family inet) the runner owns.
	Table = "intelligence_runner"
	// LabelManaged marks Docker objects created by Intelligence.
	LabelManaged = "intelligence.managed"
	// LabelRun records the run id on a run network.
	LabelRun = "intelligence.run"
	// LabelPolicy holds a run network's Policy as JSON, so Reconcile can put its rules back.
	LabelPolicy = "intelligence.netfw.policy"

	// bridgePrefix starts every run bridge's interface name. It begins with br- because the devbox
	// image's DOCKER-USER chain lets new connections out only from docker0, br-+ and tailscale0;
	// Docker's own br-<network id> names are hex and never start br-ir.
	bridgePrefix = "br-ir"
	forwardMap   = "fwd_runs"
	inputMap     = "in_runs"
	reject       = "counter reject with icmpx admin-prohibited"
)

// DNSServer is the upstream resolver every run container is given (ContainerArgs): an address in
// TEST-NET-1 (RFC 5737) that no policy may admit, so it is a sinkhole. Docker's embedded resolver
// (127.0.0.11 in the container) still answers the names of containers on the run's network, and
// forwards every other query to its upstream. With the host's resolvers as upstream (a loopback
// stub such as systemd-resolved's), it forwards from the host's network namespace, where this
// package's rules never see the query, so a run could resolve internet and tailnet names and carry
// data out in them. With DNSServer as upstream, it forwards from the container's namespace, and the
// run's chain rejects the query.
var DNSServer = netip.AddrFrom4([4]byte{192, 0, 2, 1})

// ContainerArgs are the docker run (or create) arguments that put a container on the run's network
// under its DNS contract: the run network, DNSServer as the only upstream resolver, and no search
// domains (the host's would name the tailnet). Every container on a run network, the run container
// and its services, must be started with them.
func ContainerArgs(runID string) ([]string, error) {
	n, err := NamesFor(runID)
	if err != nil {
		return nil, err
	}
	return []string{"--network", n.Network, "--dns", DNSServer.String(), "--dns-search", "."}, nil
}

// DefaultGatewayPorts are the gateway's HTTPS (base-URL routes) and CONNECT proxy ports.
var DefaultGatewayPorts = []uint16{8443, 3128}

// Endpoint is a destination a run may open TCP connections to: an address prefix and its ports.
type Endpoint struct {
	Prefix netip.Prefix `json:"prefix"`
	Ports  []uint16     `json:"ports"`
}

// Policy is what a run's network may reach. Gateway endpoints are single addresses and may be
// anywhere (the gateway is on the tailnet, or on the host itself in host gateway mode); they are
// reachable whether the host routes to them or is them. Allow endpoints are the optional direct
// bypass list (package registries and the like): public unicast only, never the host.
type Policy struct {
	Gateway []Endpoint `json:"gateway"`
	Allow   []Endpoint `json:"allow,omitempty"`
}

// GatewayPolicy is the default policy: the gateway's addresses on DefaultGatewayPorts, nothing else.
func GatewayPolicy(addrs ...netip.Addr) Policy {
	var p Policy
	for _, a := range addrs {
		p.Gateway = append(p.Gateway, Endpoint{Prefix: netip.PrefixFrom(a, a.BitLen()), Ports: slices.Clone(DefaultGatewayPorts)})
	}
	return p
}

// notAllowed are ranges a bypass entry may not touch: everything that is not public unicast.
var notAllowed = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, 0, 0}), 8),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10), // CGNAT, the tailnet's range
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"), // link-local, the cloud metadata address
	netip.MustParsePrefix("192.0.2.0/24"),   // TEST-NET-1, which holds DNSServer
	netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 16, 0, 0}), 12),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 168, 0, 0}), 16),
	netip.MustParsePrefix("224.0.0.0/3"), // multicast, reserved and broadcast
	netip.MustParsePrefix("::/8"),        // unspecified, loopback, IPv4-mapped and -compatible
	netip.MustParsePrefix("fc00::/7"),    // unique local, the tailnet's IPv6 range
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

// Validate reports the first thing wrong with p.
func (p Policy) Validate() error {
	for _, e := range p.Gateway {
		if err := e.validPorts(); err != nil {
			return fmt.Errorf("gateway %s: %w", e.Prefix, err)
		}
		a := e.Prefix.Addr()
		switch {
		case !e.Prefix.IsValid():
			return errors.New("gateway endpoint has no address")
		case !e.Prefix.IsSingleIP():
			return fmt.Errorf("gateway %s: must be a single address", e.Prefix)
		case a.Is4In6():
			return fmt.Errorf("gateway %s: write an IPv4 address as IPv4", e.Prefix)
		case a == DNSServer:
			return fmt.Errorf("gateway %s: the DNS sinkhole", e.Prefix)
		case a.IsUnspecified() || a.IsLoopback() || a.IsMulticast():
			return fmt.Errorf("gateway %s: not an address a container can reach", e.Prefix)
		}
	}
	for _, e := range p.Allow {
		if !e.Prefix.IsValid() {
			return errors.New("allow endpoint has no address")
		}
		if err := e.validPorts(); err != nil {
			return fmt.Errorf("allow %s: %w", e.Prefix, err)
		}
		pfx := e.Prefix.Masked()
		for _, bad := range notAllowed {
			if pfx.Overlaps(bad) {
				return fmt.Errorf("allow %s: overlaps %s, which is not public", e.Prefix, bad)
			}
		}
	}
	return nil
}

func (e Endpoint) validPorts() error {
	if len(e.Ports) == 0 {
		return errors.New("no ports")
	}
	if slices.Contains(e.Ports, 0) {
		return errors.New("port 0")
	}
	return nil
}

// Names are the deterministic names of one run's network objects.
type Names struct {
	Short        string // the run id's first 12 hex digits
	Network      string // Docker network: ir-<short>
	Bridge       string // bridge interface: br-ir<first 10 of short> (IFNAMSIZ allows 15)
	ForwardChain string
	InputChain   string
}

// NamesFor derives a run's names from its id, a UUID or other hex string of at least 12 digits.
func NamesFor(runID string) (Names, error) {
	var b strings.Builder
	for _, r := range strings.ToLower(runID) {
		switch {
		case r == '-':
		case (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f'):
			b.WriteRune(r)
		default:
			return Names{}, fmt.Errorf("run id %q: want hex digits and dashes", runID)
		}
	}
	if b.Len() < 12 {
		return Names{}, fmt.Errorf("run id %q: want at least 12 hex digits", runID)
	}
	short := b.String()[:12]
	return Names{
		Short:        short,
		Network:      "ir-" + short,
		Bridge:       bridgePrefix + short[:10],
		ForwardChain: "run_" + short + "_fwd",
		InputChain:   "run_" + short + "_in",
	}, nil
}

// RenderBase is the nftables script that declares the table, its verdict maps and its base chains,
// and (re)writes the base chains' rules. Every script this package runs starts with it, so each
// nft transaction leaves the fail-closed default in place, and none duplicates a base rule.
func RenderBase() string {
	var b strings.Builder
	fmt.Fprintf(&b, "table inet %s {\n", Table)
	fmt.Fprintf(&b, "\tmap %s { type ifname : verdict; }\n", forwardMap)
	fmt.Fprintf(&b, "\tmap %s { type ifname : verdict; }\n", inputMap)
	b.WriteString("\tchain forward { type filter hook forward priority filter - 10; policy accept; }\n")
	b.WriteString("\tchain input { type filter hook input priority filter - 10; policy accept; }\n")
	b.WriteString("}\n")
	for _, c := range []struct{ chain, vmap string }{{"forward", forwardMap}, {"input", inputMap}} {
		fmt.Fprintf(&b, "flush chain inet %s %s\n", Table, c.chain)
		fmt.Fprintf(&b, "add rule inet %s %s iifname vmap @%s\n", Table, c.chain, c.vmap)
		fmt.Fprintf(&b, "add rule inet %s %s iifname %q %s\n", Table, c.chain, bridgePrefix+"*", reject)
	}
	return b.String()
}

// RenderApply is the script that (re)writes one run's chains from p and wires its bridge to them.
// The verdict map entries come last, so until the transaction commits, the base rule rejects the
// bridge's traffic, and after it, the run's chain decides; nft applies the script atomically.
func RenderApply(n Names, p Policy) string {
	var b strings.Builder
	b.WriteString(RenderBase())
	rule := func(chain, body string) { fmt.Fprintf(&b, "add rule inet %s %s %s\n", Table, chain, body) }
	chain := func(name string) {
		fmt.Fprintf(&b, "add chain inet %s %s\n", Table, name)
		fmt.Fprintf(&b, "flush chain inet %s %s\n", Table, name)
	}

	chain(n.ForwardChain)
	// bridged traffic between the run's own containers (br_netfilter shows it to the forward hook)
	rule(n.ForwardChain, fmt.Sprintf("oifname %q accept", n.Bridge))
	for _, e := range p.Gateway {
		rule(n.ForwardChain, tcpTo(e))
	}
	for _, e := range p.Allow {
		rule(n.ForwardChain, tcpTo(e))
	}
	rule(n.ForwardChain, reject)

	chain(n.InputChain)
	for _, e := range p.Gateway {
		rule(n.InputChain, tcpTo(e))
	}
	rule(n.InputChain, reject)

	fmt.Fprintf(&b, "add element inet %s %s { %q : jump %s }\n", Table, forwardMap, n.Bridge, n.ForwardChain)
	fmt.Fprintf(&b, "add element inet %s %s { %q : jump %s }\n", Table, inputMap, n.Bridge, n.InputChain)
	return b.String()
}

// tcpTo matches the connection's original destination (before any DNAT, such as a port published
// on the host), which is the address the container asked for.
func tcpTo(e Endpoint) string {
	family := "ip"
	if e.Prefix.Addr().Is6() {
		family = "ip6"
	}
	ports := slices.Clone(e.Ports)
	slices.Sort(ports)
	ports = slices.Compact(ports)
	ps := make([]string, len(ports))
	for i, p := range ports {
		ps[i] = fmt.Sprint(p)
	}
	return fmt.Sprintf("meta l4proto tcp ct original %s daddr %s ct original proto-dst { %s } accept",
		family, e.Prefix.Masked(), strings.Join(ps, ", "))
}

// RenderRemove is the script that unwires a run's bridge and deletes its chains. It declares each
// object before deleting it, so it succeeds whether or not the run was ever wired, on any nft that
// lacks the destroy command. The base rules stay, so the bridge (if it still exists) is rejected.
func RenderRemove(n Names) string {
	var b strings.Builder
	b.WriteString(RenderBase())
	fmt.Fprintf(&b, "add chain inet %s %s\n", Table, n.ForwardChain)
	fmt.Fprintf(&b, "add chain inet %s %s\n", Table, n.InputChain)
	fmt.Fprintf(&b, "add element inet %s %s { %q : jump %s }\n", Table, forwardMap, n.Bridge, n.ForwardChain)
	fmt.Fprintf(&b, "add element inet %s %s { %q : jump %s }\n", Table, inputMap, n.Bridge, n.InputChain)
	fmt.Fprintf(&b, "delete element inet %s %s { %q }\n", Table, forwardMap, n.Bridge)
	fmt.Fprintf(&b, "delete element inet %s %s { %q }\n", Table, inputMap, n.Bridge)
	for _, c := range []string{n.ForwardChain, n.InputChain} {
		fmt.Fprintf(&b, "flush chain inet %s %s\n", Table, c)
		fmt.Fprintf(&b, "delete chain inet %s %s\n", Table, c)
	}
	return b.String()
}

// Runner runs an external command with stdin and returns its combined output. Tests supply a fake.
type Runner interface {
	Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
}

type osRunner struct{}

func (osRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	return cmd.CombinedOutput()
}

// Manager creates and removes run networks and their rules on the local host.
type Manager struct {
	// Docker is the docker CLI (default "docker").
	Docker string
	// NFT is the nft command and any prefix that gives it CAP_NET_ADMIN, such as
	// ["sudo", "-n", "nft"] (default ["nft"], for a runner that already has the capability).
	NFT    []string
	Runner Runner // default runs the commands
}

func (m *Manager) runner() Runner {
	if m.Runner != nil {
		return m.Runner
	}
	return osRunner{}
}

func (m *Manager) docker(ctx context.Context, args ...string) ([]byte, error) {
	name := m.Docker
	if name == "" {
		name = "docker"
	}
	out, err := m.runner().Run(ctx, nil, name, args...)
	if err != nil {
		return out, fmt.Errorf("docker %s: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func (m *Manager) nft(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := m.NFT
	if len(cmd) == 0 {
		cmd = []string{"nft"}
	}
	out, err := m.runner().Run(ctx, stdin, cmd[0], append(slices.Clone(cmd[1:]), args...)...)
	if err != nil {
		return out, fmt.Errorf("nft %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func (m *Manager) script(ctx context.Context, s string) error {
	_, err := m.nft(ctx, []byte(s), "-f", "-")
	return err
}

// Network is a run's Docker network as created.
type Network struct {
	RunID   string
	Name    string
	ID      string
	Bridge  string
	Subnets []netip.Prefix
}

type inspected struct {
	Name    string            `json:"Name"`
	ID      string            `json:"Id"`
	Labels  map[string]string `json:"Labels"`
	Options map[string]string `json:"Options"`
	IPAM    struct {
		Config []struct {
			Subnet string `json:"Subnet"`
		} `json:"Config"`
	} `json:"IPAM"`
}

func isNotFound(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "not found") || strings.Contains(s, "no such network")
}

// inspect returns the named networks (by name or id); a missing one is left out.
func (m *Manager) inspect(ctx context.Context, refs ...string) ([]inspected, error) {
	out, err := m.docker(ctx, append([]string{"network", "inspect"}, refs...)...)
	if err != nil && !isNotFound(err) {
		return nil, err
	}
	var nets []inspected
	if i := bytes.IndexByte(out, '['); i >= 0 && len(out) > i {
		if jerr := json.Unmarshal(out[i:], &nets); jerr != nil && err == nil {
			return nil, fmt.Errorf("docker network inspect: %w", jerr)
		}
	}
	return nets, nil
}

const bridgeNameOption = "com.docker.network.bridge.name"

// Create makes the run's bridge network and fences it with p, and returns once the rules are in:
// attach containers only after it returns. The base rules go in first, so the bridge never exists
// unfenced. A network left by an earlier attempt for the same run and policy is reused; if its
// rules cannot be written, a network this call made is removed again.
func (m *Manager) Create(ctx context.Context, runID string, p Policy) (Network, error) {
	n, err := NamesFor(runID)
	if err != nil {
		return Network{}, err
	}
	if err := p.Validate(); err != nil {
		return Network{}, err
	}
	pol, err := json.Marshal(p)
	if err != nil {
		return Network{}, err
	}
	if err := m.script(ctx, RenderBase()); err != nil {
		return Network{}, err
	}
	existing, err := m.inspect(ctx, n.Network)
	if err != nil {
		return Network{}, err
	}
	made := false
	var cur inspected
	if len(existing) > 0 {
		e := existing[0]
		cur = e
		switch {
		case e.Labels[LabelRun] != runID:
			return Network{}, fmt.Errorf("network %s exists and is not run %s's", n.Network, runID)
		case e.Options[bridgeNameOption] != n.Bridge:
			return Network{}, fmt.Errorf("network %s exists with bridge %q, want %q", n.Network, e.Options[bridgeNameOption], n.Bridge)
		case !samePolicy(e.Labels[LabelPolicy], p):
			return Network{}, fmt.Errorf("network %s exists with another policy; remove it first", n.Network)
		}
	} else {
		if _, err := m.docker(ctx, "network", "create",
			"--driver", "bridge",
			"--label", LabelManaged+"=true",
			"--label", LabelRun+"="+runID,
			"--label", LabelPolicy+"="+string(pol),
			"-o", bridgeNameOption+"="+n.Bridge,
			"-o", "com.docker.network.bridge.enable_icc=true",
			n.Network); err != nil {
			return Network{}, err
		}
		made = true
		if existing, err = m.inspect(ctx, n.Network); err == nil {
			if len(existing) == 0 {
				err = fmt.Errorf("network %s vanished after it was created", n.Network)
			} else {
				cur = existing[0]
			}
		}
	}
	if err == nil {
		err = m.script(ctx, RenderApply(n, p))
	}
	if err != nil {
		if made {
			if _, rmErr := m.docker(ctx, "network", "rm", n.Network); rmErr != nil && !isNotFound(rmErr) {
				err = errors.Join(err, rmErr)
			}
		}
		return Network{}, err
	}
	net := Network{RunID: runID, Name: n.Network, ID: cur.ID, Bridge: n.Bridge}
	for _, c := range cur.IPAM.Config {
		if pfx, perr := netip.ParsePrefix(c.Subnet); perr == nil {
			net.Subnets = append(net.Subnets, pfx)
		}
	}
	return net, nil
}

func samePolicy(label string, p Policy) bool {
	var q Policy
	if json.Unmarshal([]byte(label), &q) != nil {
		return false
	}
	a, _ := json.Marshal(q)
	b, _ := json.Marshal(p)
	return bytes.Equal(a, b)
}

// Remove deletes the run's network, then its rules. While a container is still attached, Docker
// refuses and Remove returns that error with the rules in place, so a live container never loses
// its fence. A network already gone still has its rules removed.
func (m *Manager) Remove(ctx context.Context, runID string) error {
	n, err := NamesFor(runID)
	if err != nil {
		return err
	}
	if _, err := m.docker(ctx, "network", "rm", n.Network); err != nil && !isNotFound(err) {
		return err
	}
	return m.script(ctx, RenderRemove(n))
}

// ReconcileReport says what Reconcile did.
type ReconcileReport struct {
	Applied []string // run networks whose rules were (re)written
	Removed []string // short ids of runs whose rules were removed: their network was gone
}

// Reconcile installs the base rules, rewrites each run network's rules from its policy label
// (nftables rules do not survive a reboot; Docker networks do), and removes the rules of runs
// whose network is gone. A network whose label cannot be read keeps only the base rule, which
// rejects its traffic.
func (m *Manager) Reconcile(ctx context.Context) (ReconcileReport, error) {
	var rep ReconcileReport
	if err := m.script(ctx, RenderBase()); err != nil {
		return rep, err
	}
	// Before the networks: another process (`intelligence shell`) may make a run's meanwhile, always the
	// network before its rules, so rules seen here with no network after are nobody's.
	shorts, wiredErr := m.wiredRuns(ctx)
	out, err := m.docker(ctx, "network", "ls", "-q", "--no-trunc", "--filter", "label="+LabelPolicy)
	if err != nil {
		return rep, err
	}
	var nets []inspected
	if ids := strings.Fields(string(out)); len(ids) > 0 {
		if nets, err = m.inspect(ctx, ids...); err != nil {
			return rep, err
		}
	}
	live := map[string]bool{}
	var errs []error
	for _, e := range nets {
		n, err := NamesFor(e.Labels[LabelRun])
		if err == nil && (e.Name != n.Network || e.Options[bridgeNameOption] != n.Bridge) {
			err = fmt.Errorf("names do not match run %s", e.Labels[LabelRun])
		}
		var p Policy
		if err == nil {
			err = json.Unmarshal([]byte(e.Labels[LabelPolicy]), &p)
		}
		if err == nil {
			err = p.Validate()
		}
		if err == nil {
			live[n.Short] = true
			err = m.script(ctx, RenderApply(n, p))
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("network %s: %w", e.Name, err))
			continue
		}
		rep.Applied = append(rep.Applied, e.Name)
	}
	if wiredErr != nil {
		errs = append(errs, wiredErr)
	}
	for _, s := range shorts {
		if live[s] {
			continue
		}
		n, err := NamesFor(s)
		if err == nil {
			err = m.script(ctx, RenderRemove(n))
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("rules of run %s: %w", s, err))
			continue
		}
		rep.Removed = append(rep.Removed, s)
	}
	return rep, errors.Join(errs...)
}

// wiredRuns lists the short ids of runs with a forward chain in the table.
func (m *Manager) wiredRuns(ctx context.Context) ([]string, error) {
	out, err := m.nft(ctx, nil, "-j", "list", "table", "inet", Table)
	if err != nil {
		if strings.Contains(err.Error(), "No such file or directory") {
			return nil, nil
		}
		return nil, err
	}
	var doc struct {
		Nftables []struct {
			Chain *struct {
				Name string `json:"name"`
			} `json:"chain"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("nft -j list table: %w", err)
	}
	var shorts []string
	for _, o := range doc.Nftables {
		if o.Chain == nil {
			continue
		}
		if s, ok := strings.CutPrefix(o.Chain.Name, "run_"); ok {
			if s, ok = strings.CutSuffix(s, "_fwd"); ok {
				shorts = append(shorts, s)
			}
		}
	}
	return shorts, nil
}

// Capability says whether this host can fence run networks.
type Capability struct {
	Available bool   `json:"available"`
	Error     string `json:"error,omitempty"`
}

// Probe checks that Docker answers and that nft accepts the base rules, in check mode (-c), which
// needs the same privilege as applying them but changes nothing.
func (m *Manager) Probe(ctx context.Context) Capability {
	if _, err := m.docker(ctx, "version", "--format", "{{.Server.Version}}"); err != nil {
		return Capability{Error: err.Error()}
	}
	if _, err := m.nft(ctx, []byte(RenderBase()), "-c", "-f", "-"); err != nil {
		return Capability{Error: err.Error()}
	}
	return Capability{Available: true}
}
