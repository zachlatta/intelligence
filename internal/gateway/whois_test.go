package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTailscaled answers the local API's whois on a unix socket, as tailscaled does.
func fakeTailscaled(t *testing.T, peers map[string]string) (string, *atomic.Int64) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "ts.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/localapi/v0/whois" || r.Host != "local-tailscaled.sock" {
			http.NotFound(w, r)
			return
		}
		addr := r.URL.Query().Get("addr")
		ip, _, err := net.SplitHostPort(addr)
		if err != nil {
			ip = addr
		}
		body, ok := peers[ip]
		if !ok {
			http.Error(w, "no match for IP:port", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock, &calls
}

func TestTailscaleWhoIs(t *testing.T) {
	t.Parallel()
	sock, calls := fakeTailscaled(t, map[string]string{
		"192.0.2.5": `{"Node":{"ID":1,"Name":"devbox-1.example.invalid.","ComputedName":"devbox-1"},"UserProfile":{"LoginName":"tagged-devices"}}`,
		"192.0.2.6": `{"Node":{"ID":2,"Name":"gpubox.example.invalid."}}`,
	})
	w := &TailscaleWhoIs{Socket: sock}
	ctx := context.Background()
	for ip, want := range map[string]string{"192.0.2.5": "devbox-1", "192.0.2.6": "gpubox"} {
		got, err := w.WhoIs(ctx, netip.MustParseAddr(ip))
		if err != nil || got != want {
			t.Errorf("WhoIs(%s) = %q, %v; want %q", ip, got, err, want)
		}
	}
	if _, err := w.WhoIs(ctx, netip.MustParseAddr("192.0.2.99")); !errors.Is(err, ErrUnknownPeer) {
		t.Errorf("unknown peer: %v", err)
	}
	// Answers are cached briefly, so a busy run costs one lookup.
	before := calls.Load()
	for range 5 {
		if _, err := w.WhoIs(ctx, netip.MustParseAddr("192.0.2.5")); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != before {
		t.Errorf("%d more local API calls for a cached peer", calls.Load()-before)
	}
	// No tailscaled: an error, never a host.
	down := &TailscaleWhoIs{Socket: filepath.Join(t.TempDir(), "missing.sock")}
	if h, err := down.WhoIs(ctx, netip.MustParseAddr("192.0.2.5")); err == nil || errors.Is(err, ErrUnknownPeer) || h != "" {
		t.Errorf("tailscaled down: %q %v", h, err)
	}
}
