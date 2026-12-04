package gateway

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"time"
)

// forwarderTTL bounds how long a forwarder name's addresses are reused: a sidecar recreated with a
// new address is trusted (and its old address no longer) within it.
const forwarderTTL = 30 * time.Second

// forwarderName is a DNS name (a Docker service or container name, a host name).
var forwarderName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

// Forwarders are the peers, besides loopback, whose connections name their caller: in
// X-Forwarded-For on the HTTP port, in a PROXY protocol header on the proxy port. That is
// `tailscale serve` when it runs beside the gateway rather than in front of it on loopback, as a
// sidecar container on a Docker network (INTELLIGENCE_GATEWAY_TRUSTED_FORWARDERS). Each entry is an
// address, a CIDR range or a name, looked up (and cached for forwarderTTL) when a connection
// comes from an address no range covers. A connection from any other peer is taken as its own
// caller, whatever it claims. Nil trusts nothing.
type Forwarders struct {
	prefixes []netip.Prefix
	names    []string

	// Lookup resolves a name; nil is the system resolver.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	Now    func() time.Time

	mu    sync.Mutex
	cache map[string]forwarderAddrs
}

type forwarderAddrs struct {
	addrs []netip.Addr
	until time.Time
}

// ParseForwarders reads a comma-separated list of addresses, CIDR ranges and names. Empty: nil.
func ParseForwarders(raw string) (*Forwarders, error) {
	f := &Forwarders{}
	for _, e := range strings.Split(raw, ",") {
		if e = strings.TrimSpace(e); e == "" {
			continue
		}
		if p, err := netip.ParsePrefix(e); err == nil {
			f.prefixes = append(f.prefixes, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(e); err == nil {
			a = a.Unmap()
			f.prefixes = append(f.prefixes, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		if !forwarderName.MatchString(e) {
			return nil, fmt.Errorf("trusted forwarder %q: want an address, a CIDR range or a host name", e)
		}
		f.names = append(f.names, strings.ToLower(e))
	}
	if len(f.prefixes) == 0 && len(f.names) == 0 {
		return nil, nil
	}
	return f, nil
}

// String lists the entries, ranges in canonical form.
func (f *Forwarders) String() string {
	if f == nil {
		return ""
	}
	out := append([]string(nil), f.names...)
	for _, p := range f.prefixes {
		out = append(out, p.String())
	}
	return strings.Join(out, ",")
}

// Trusts is whether ip is one of the forwarders. A name that cannot be looked up trusts nothing.
func (f *Forwarders) Trusts(ctx context.Context, ip netip.Addr) bool {
	if f == nil {
		return false
	}
	ip = ip.Unmap()
	for _, p := range f.prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	for _, name := range f.names {
		for _, a := range f.addrs(ctx, name) {
			if a.Unmap() == ip {
				return true
			}
		}
	}
	return false
}

func (f *Forwarders) addrs(ctx context.Context, name string) []netip.Addr {
	now := time.Now()
	if f.Now != nil {
		now = f.Now()
	}
	f.mu.Lock()
	c, ok := f.cache[name]
	f.mu.Unlock()
	if ok && now.Before(c.until) {
		return c.addrs
	}
	lookup := f.Lookup
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := lookup(ctx, name)
	if err != nil {
		addrs = nil // a failed lookup is cached too, so a missing sidecar costs one lookup per TTL
	}
	f.mu.Lock()
	if f.cache == nil {
		f.cache = map[string]forwarderAddrs{}
	}
	f.cache[name] = forwarderAddrs{addrs: addrs, until: now.Add(forwarderTTL)}
	f.mu.Unlock()
	return addrs
}

// forwardedBy is whether the connection from ip names its caller: trust is on and ip is loopback
// (tailscale serve on the same host) or one of fw.
func forwardedBy(ctx context.Context, ip netip.Addr, trust bool, fw *Forwarders) bool {
	return trust && (ip.IsLoopback() || fw.Trusts(ctx, ip))
}
