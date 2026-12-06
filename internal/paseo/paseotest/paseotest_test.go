package paseotest

import (
	"net/http"
	"strings"
	"testing"
)

// The fake refuses what a real daemon's DNS-rebinding guard refuses: a WebSocket upgrade whose Host
// is not loopback gets 403 before any handshake (a V2 run's host dialled ws://paseo/ws and
// failed that way).
func TestDaemonRefusesANonLocalHost(t *testing.T) {
	d := New(t, "tok")
	url := "http" + strings.TrimPrefix(strings.TrimSuffix(d.URL(), "/ws"), "ws") + "/ws"
	for host, want := range map[string]int{"paseo": http.StatusForbidden, "paseo.invalid:80": http.StatusForbidden,
		"localhost": http.StatusUpgradeRequired, "127.0.0.1:6767": http.StatusUpgradeRequired, "[::1]:6767": http.StatusUpgradeRequired} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		// A local Host reaches the WebSocket accept, which answers a plain GET with 426.
		if resp.StatusCode != want {
			t.Errorf("Host %q: status %d, want %d", host, resp.StatusCode, want)
		}
	}
}
