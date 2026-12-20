package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/gatewayrelay"
)

// A V2 run's agent reaches a declared proxy secret's API as $INTELLIGENCE_SECRETS_URL/<name>/<path>
// through the run's relay, holding no token and no value: the relay adds the run's gateway token
// (whose routes a workflow declaring the secret gets: ssh and secrets/<name>), the gateway injects
// the value by the catalog's rule, and the value never comes back.
func TestProxySecretThroughTheRunsRelay(t *testing.T) {
	t.Parallel()
	h, toks := newSecretHarness(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "echo:"+r.Header.Get("X-Api-Key"))
	}, [][]string{{"ssh", "secrets/billing/API_KEY"}})
	gwURL, _ := url.Parse(h.gw.URL)
	relay := httptest.NewServer(&gatewayrelay.Relay{Gateway: gwURL, Token: func(context.Context) (string, error) { return toks[0], nil }})
	defer relay.Close()
	secretsURL := relay.URL + "/secrets" // INTELLIGENCE_SECRETS_URL
	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(secretsURL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	code, body := get("/billing%2FAPI_KEY/v1/charges?limit=1")
	if code != http.StatusOK || strings.Contains(body, h.stripe) {
		t.Fatalf("%d %q: want 200 with the value masked", code, body)
	}
	h.mu.Lock()
	if len(h.seen) != 1 || h.seen[0].Path != "/v1/charges" || h.seen[0].Header.Get("X-Api-Key") != "key="+h.stripe {
		t.Fatalf("upstream saw %+v", h.seen)
	}
	h.mu.Unlock()
	// A secret the workflow did not declare is not on the token.
	if code, _ := get("/billing%2FANY/v1/charges"); code != http.StatusForbidden {
		t.Fatalf("undeclared secret: %d", code)
	}
}
