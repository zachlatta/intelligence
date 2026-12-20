package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/paseo"
)

// Gateway mode (V2's canary on a V1 host). The host's agents reach their providers through the
// agent API gateway (internal/gateway) instead of with leased logins: Claude Code calls the
// gateway's /anthropic route, which injects a broker login's token, and every agent's other
// provider traffic goes through the gateway's CONNECT port, so providers see the gateway's
// network. Both need a gateway token (igt_). The host's is host-scoped (no run), minted with the
// host key and good for a day at most, while an agent's env is fixed when Paseo starts it and
// replayed on every resume. So agents never hold the token: the host serves a relay on loopback
// that adds the current token to what it forwards, and agents are pointed at the relay with a
// placeholder credential (GatewayAgentEnv). The token is renewed in memory (GatewayToken) and
// is never written to disk or to an agent's env.

// GatewayRelayPlaceholder is the credential agents send the relay (ANTHROPIC_AUTH_TOKEN): not a
// secret, it only makes Claude Code send a bearer, which the relay replaces with the host token.
// It is paseo's, so paseo.CheckEnv lets it into an agent's env.
const GatewayRelayPlaceholder = paseo.GatewayRelayPlaceholder

// GatewayTokenSpec is what the host's gateway token may do (POST /api/v2/hosts/gateway-tokens).
type GatewayTokenSpec struct {
	Providers []string `json:"providers"`
	BudgetUSD *float64 `json:"budget_usd,omitempty"`
	CapTokens int64    `json:"cap_tokens,omitempty"`
}

// GatewayToken keeps the host's gateway token: it mints one when it has none, and a new one once
// the current one is past half its life. If minting fails, the current token serves while it has
// more than gatewayTokenMargin left.
type GatewayToken struct {
	Spec GatewayTokenSpec
	Mint func(ctx context.Context, spec GatewayTokenSpec) (token string, expires time.Time, err error)
	Now  func() time.Time
	Logf func(format string, args ...any)

	mu      sync.Mutex
	token   string
	minted  time.Time
	expires time.Time
	failed  time.Time // the last failed renewal, so the next waits gatewayTokenRetry
}

// gatewayTokenMargin is how long before its expiry a token is no longer handed out.
const gatewayTokenMargin = 5 * time.Minute

// gatewayTokenRetry is how long after a failed renewal the held token is handed out without
// another try, so requests do not each wait on a mint (under the lock) while the server is away.
const gatewayTokenRetry = time.Minute

func (g *GatewayToken) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *GatewayToken) logf(format string, args ...any) {
	if g.Logf != nil {
		g.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Token answers with the token to send now, minting one first if there is none or the one held is
// past half its life; a failed mint falls back to the held token while it has time left.
func (g *GatewayToken) Token(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if g.token != "" && now.Before(g.minted.Add(g.expires.Sub(g.minted)/2)) {
		return g.token, nil
	}
	good := g.token != "" && now.Before(g.expires.Add(-gatewayTokenMargin))
	if good && !g.failed.IsZero() && now.Before(g.failed.Add(gatewayTokenRetry)) {
		return g.token, nil
	}
	tok, exp, err := g.Mint(ctx, g.Spec)
	if err == nil && (!strings.HasPrefix(tok, "igt_") || !exp.After(now)) {
		err = errors.New("the server's answer holds no usable gateway token")
	}
	if err != nil {
		g.failed = now
		if good {
			g.logf("gateway token: renewing: %v; the current one serves until %s", err, g.expires.Format(time.RFC3339))
			return g.token, nil
		}
		return "", fmt.Errorf("gateway token: %w", err)
	}
	if g.token == "" {
		g.logf("gateway token: minted, good until %s", exp.Format(time.RFC3339))
	} else {
		g.logf("gateway token: renewed, good until %s", exp.Format(time.RFC3339))
	}
	g.token, g.minted, g.expires, g.failed = tok, now, exp, time.Time{}
	return tok, nil
}

// MintHostGatewayToken mints a host-scoped gateway token for this host (POST
// /api/v2/hosts/gateway-tokens with its key).
func MintHostGatewayToken(client *http.Client, server string, keys *Keys) func(context.Context, GatewayTokenSpec) (string, time.Time, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return func(ctx context.Context, spec GatewayTokenSpec) (string, time.Time, error) {
		key, err := keys.Key(ctx)
		if err != nil {
			return "", time.Time{}, err
		}
		body, err := json.Marshal(spec)
		if err != nil {
			return "", time.Time{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+"/api/v2/hosts/gateway-tokens", bytes.NewReader(body))
		if err != nil {
			return "", time.Time{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := client.Do(req)
		if err != nil {
			return "", time.Time{}, err
		}
		defer func() { _ = res.Body.Close() }()
		data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if res.StatusCode != http.StatusCreated {
			return "", time.Time{}, fmt.Errorf("mint: %s", res.Status) // the body is the server's; never echo a token
		}
		var out struct {
			Token     string    `json:"token"`
			ExpiresAt time.Time `json:"expires_at"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			return "", time.Time{}, errors.New("mint: unreadable answer")
		}
		return out.Token, out.ExpiresAt, nil
	}
}

// GatewayRelay is the host's loopback relay to the gateway (gatewayrelay.Relay; a V2 run
// container serves the same relay on its own loopback).
type GatewayRelay = gatewayrelay.Relay

// ParseGatewayRelayAddr checks the relay's listen address: a loopback address and port, so only
// this host's processes reach it.
func ParseGatewayRelayAddr(addr string) (string, error) {
	ap, err := netip.ParseAddrPort(strings.TrimSpace(addr))
	if err != nil || !ap.Addr().IsLoopback() || ap.Port() == 0 {
		return "", fmt.Errorf("gateway relay %q: want a loopback address and port, such as 127.0.0.1:13128", addr)
	}
	return ap.String(), nil
}

// GatewayAgentEnv is the env every agent the host starts gets in gateway mode: the relay (at addr)
// as its proxy, with AgentProxyEnv's NO_PROXY (serverURL and extra included), and Claude Code
// pointed at the relay's /anthropic route with the placeholder as its credential. The relay adds
// the token, so the env holds none.
func GatewayAgentEnv(addr, serverURL string, extra []string) (map[string]string, error) {
	addr, err := ParseGatewayRelayAddr(addr)
	if err != nil {
		return nil, err
	}
	env, err := AgentProxyEnv("http://"+addr, serverURL, extra)
	if err != nil {
		return nil, err
	}
	env["ANTHROPIC_BASE_URL"] = "http://" + addr + "/anthropic"
	env["ANTHROPIC_AUTH_TOKEN"] = GatewayRelayPlaceholder
	return env, nil
}
