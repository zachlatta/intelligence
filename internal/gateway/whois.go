package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultTailscaleSocket is tailscaled's local API socket on Linux.
const DefaultTailscaleSocket = "/var/run/tailscale/tailscaled.sock"

// whoisTTL bounds how long a WhoIs answer is reused: tailnet addresses are stable per node.
const whoisTTL = time.Minute

// TailscaleWhoIs names the tailnet host an address belongs to, from tailscaled's local API
// (GET /localapi/v0/whois): the node's machine name, which is the host name Intelligence knows it
// by and the host a gateway token is bound to. Container traffic leaves through its host's
// tailscale0, so it resolves to the host.
type TailscaleWhoIs struct {
	Socket string // tailscaled's socket; empty: DefaultTailscaleSocket

	once   sync.Once
	client *http.Client
	mu     sync.Mutex
	cache  map[netip.Addr]whoisEntry
}

type whoisEntry struct {
	host  string
	until time.Time
}

func (w *TailscaleWhoIs) httpClient() *http.Client {
	w.once.Do(func() {
		sock := w.Socket
		if sock == "" {
			sock = DefaultTailscaleSocket
		}
		w.client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		}}
	})
	return w.client
}

// WhoIs returns the machine name of the node at ip, or ErrUnknownPeer.
func (w *TailscaleWhoIs) WhoIs(ctx context.Context, ip netip.Addr) (string, error) {
	now := time.Now()
	w.mu.Lock()
	e, ok := w.cache[ip]
	w.mu.Unlock()
	if ok && now.Before(e.until) {
		return e.host, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://local-tailscaled.sock/localapi/v0/whois?addr="+url.QueryEscape(ip.String()), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Sec-Tailscale", "localapi")
	resp, err := w.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("tailscale whois: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return "", ErrUnknownPeer
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("tailscale whois: status %d", resp.StatusCode)
	}
	var who struct {
		Node *struct {
			Name         string
			ComputedName string
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&who); err != nil {
		return "", fmt.Errorf("tailscale whois: %w", err)
	}
	if who.Node == nil {
		return "", ErrUnknownPeer
	}
	host := who.Node.ComputedName
	if host == "" {
		host, _, _ = strings.Cut(who.Node.Name, ".")
	}
	if host == "" {
		return "", ErrUnknownPeer
	}
	w.mu.Lock()
	if w.cache == nil || len(w.cache) > 4096 {
		w.cache = map[netip.Addr]whoisEntry{}
	}
	w.cache[ip] = whoisEntry{host: host, until: now.Add(whoisTTL)}
	w.mu.Unlock()
	return host, nil
}
