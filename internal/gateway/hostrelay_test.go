package gateway

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A V1 host in gateway mode (the canary) reaches the gateway through its loopback relay
// (hostclient.GatewayRelay), which adds the host's token: the gateway's CONNECT port and its
// provider routes both take what the relay sends, and the agent's placeholder never counts.
func TestAHostRelayIsServedByTheGateway(t *testing.T) {
	t.Parallel()
	ch := newConnectHarness(t, nil)
	ca := newTestCA(t, "example.com")
	_, port := ca.tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "through") }))

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "auth="+r.Header.Get("Authorization"))
	})
	ph := newHarness(t, upstream)
	gwURL, _ := url.Parse(ph.gw.URL)

	relay := &hostclient.GatewayRelay{Gateway: gwURL, Proxy: ch.addr, Logf: t.Logf,
		Token: func(context.Context) (string, error) { return ch.token, nil }}
	rs := httptest.NewServer(relay)
	defer rs.Close()
	proxyURL, _ := url.Parse(rs.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: ca.pool}}}
	resp, err := client.Get("https://example.com:" + port + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "through" {
		t.Fatalf("CONNECT through the relay: %d %q", resp.StatusCode, body)
	}

	relay = &hostclient.GatewayRelay{Gateway: gwURL, Proxy: ch.addr, Logf: t.Logf,
		Token: func(context.Context) (string, error) { return ph.token, nil }}
	rs2 := httptest.NewServer(relay)
	defer rs2.Close()
	req, _ := http.NewRequest(http.MethodPost, rs2.URL+"/anthropic/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+hostclient.GatewayRelayPlaceholder)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "auth=Bearer "+ph.access {
		t.Fatalf("provider route through the relay: %d %q, want the login's token injected", resp.StatusCode, body)
	}
}
