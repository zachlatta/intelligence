package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// Two goals of one bot at work on two hosts at once, each host with its relay: every request is its own turn's. When a
// goal's next round moves to the other host, under the same route there, the last call of its old agent is still the old round's.
func TestTwoTurnsOfABotOnTwoHostsKeepTheirUsage(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	now := f.clk.now()
	f.enrollClaude(t, "claude@example.com", newAccessToken(t), now.Add(8*time.Hour))

	body := fixture(t, "anthropic/messages-text.sse")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(body)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)

	pool := f.pool(t)
	store := &runcreds.Store{DB: f.d.Owner, Now: f.clk.now}
	verifier := &gatewayauth.Verifier{DB: pool, Now: f.clk.now}
	logins := &Logins{DB: pool, Box: f.box, Now: f.clk.now}
	var logs lockedBuffer
	recorder := &Recorder{Store: &DBStore{DB: pool}, SpoolDir: t.TempDir(), FlushEvery: 20 * time.Millisecond, Logf: logs.logf}
	runUntilCleanup(t, func(c context.Context) { _ = verifier.Run(c) })
	runUntilCleanup(t, func(c context.Context) { _ = logins.Run(c) })
	runUntilCleanup(t, func(c context.Context) { recorder.Run(c) })
	eventually(t, "listening", func() bool { return verifier.Listening() && logins.Listening() })

	row := func(q string, args ...any) (id string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, q, args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return id
	}
	bot := row(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
		VALUES (1, 'bot-alpha', 'Bot Alpha', 'claude', 'm', 'claude', 'm', 'paseo') RETURNING id::text`)
	lane := func() string {
		return row(`INSERT INTO bot_threads (account_id, bot_id) VALUES (1, $1) RETURNING id::text`, bot)
	}
	round := func(lane, host string) string {
		t.Helper()
		return row(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, own_folder, started_at)
			VALUES (1, $1, $2, 'goal', 'running', $3, 'paseo', true, $4) RETURNING id::text`, bot, lane, host, now)
	}

	// Each host has a relay and turn tokens of its own, as its host client runs them.
	type machine struct {
		tokens *hostclient.BotGatewayTokens
		relay  string
	}
	start := func(host string) machine {
		t.Helper()
		gw := httptest.NewServer(&Proxy{Providers: []*Provider{Anthropic(u)}, Verifier: verifier, WhoIs: &fakeWhoIs{host: host},
			Logins: logins, Recorder: recorder, Logf: logs.logf})
		t.Cleanup(gw.Close)
		gwURL, _ := url.Parse(gw.URL)
		sec, _, err := store.MintHostGateway(ctx, 1, host, runcreds.GatewaySpec{Providers: []string{"claude"}, TTL: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		own := func(context.Context) (string, error) { return sec.Reveal(), nil }
		tokens := &hostclient.BotGatewayTokens{Spec: hostclient.GatewayTokenSpec{Providers: []string{"claude"}}, Now: f.clk.now, Logf: logs.logf,
			Mint: func(ctx context.Context, turn string, spec hostclient.GatewayTokenSpec) (string, time.Time, error) {
				sec, g, err := store.MintBotTurnGateway(ctx, 1, host, turn, runcreds.GatewaySpec{Providers: spec.Providers, TTL: time.Hour})
				if err != nil {
					return "", time.Time{}, err
				}
				return sec.Reveal(), g.ExpiresAt, nil
			}}
		relay := httptest.NewServer(&gatewayrelay.Relay{Gateway: gwURL, Token: own, BotFallback: own, BotToken: tokens.Token, OnBotTokenRejected: tokens.Invalidate})
		t.Cleanup(relay.Close)
		return machine{tokens, relay.URL}
	}
	send := func(m machine, lane string) {
		t.Helper()
		req, _ := http.NewRequest("POST", m.relay+"/bot/"+lane+"/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
		req.Header.Set("Authorization", "Bearer "+hostclient.GatewayRelayPlaceholder)
		req.Header.Set("Content-Type", "application/json")
		res, err := rawClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", lane, res.StatusCode, b)
		}
	}
	wantRequests := func(what string, want map[string]int) {
		t.Helper()
		eventually(t, what, func() bool {
			for turn, n := range want {
				var got int
				_ = f.d.Owner.QueryRow(ctx, `SELECT coalesce(sum(requests), 0) FROM bot_llm_usage WHERE bot_turn_id = $1 AND bot_id = $2`, turn, bot).Scan(&got)
				if got != n {
					return false
				}
			}
			return true
		})
	}

	a, b := start("host-a"), start("host-b")
	one, two := lane(), lane()
	first, other := round(one, "host-a"), round(two, "host-b")
	a.tokens.SetTurn(one, first)
	b.tokens.SetTurn(two, other)
	for range 2 {
		send(a, one)
		send(b, two)
	}
	wantRequests("usage of both turns", map[string]int{first: 2, other: 2})

	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, first); err != nil {
		t.Fatal(err)
	}
	moved := round(one, "host-b")
	b.tokens.SetTurn(one, moved)
	send(b, one)
	send(a, one) // the old agent's last call
	send(b, two)
	wantRequests("usage after the move", map[string]int{first: 3, moved: 1, other: 3})
	var loose int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_requests WHERE bot_turn_id IS NULL`).Scan(&loose); err != nil || loose != 0 {
		t.Errorf("%d requests are no turn's (%v)", loose, err)
	}
}
