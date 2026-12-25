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

// Every provider a Paseo bot runs on (Claude, Codex, Antigravity) is attributed to its turn through
// the host's relay, with two lanes of one bot at work at once: interleaved requests keep to their
// own turn, and one lane starting its next turn leaves the last call of the other lane's finished
// turn where it belongs. With no live turn, agy's calls still go through, on the relay's bot
// fallback token, since the host's own does not allow antigravity.
func TestPaseoBotTurnsAreAttributedForEveryProviderAndLane(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	now := f.clk.now()
	exp := now.Add(8 * time.Hour)
	f.enrollClaude(t, "claude@example.com", newAccessToken(t), exp)
	f.enrollCodex(t, "codex@example.com", "acct-1", exp)
	f.enrollAntigravity(t, "agy@example.com", newAccessToken(t), exp)

	bodies := map[string][]byte{"/v1/messages": fixture(t, "anthropic/messages-text.sse"),
		"/backend-api/codex/responses":      fixture(t, "openai/responses-text.sse"),
		"/v1internal:streamGenerateContent": fixture(t, "google/stream-generate-content-text.sse")}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(bodies[r.URL.Path])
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
	gw := httptest.NewServer(&Proxy{Providers: []*Provider{Anthropic(u), OpenAI(u), Google(u)}, Verifier: verifier,
		WhoIs: &fakeWhoIs{host: "host-a"}, Logins: logins, Recorder: recorder, Logf: logs.logf})
	defer gw.Close()
	gwURL, _ := url.Parse(gw.URL)

	row := func(q string, args ...any) (id string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, q, args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return id
	}
	bot := row(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
		VALUES (1, 'bot-alpha', 'Bot Alpha', 'claude', 'm', 'claude', 'm', 'paseo') RETURNING id::text`)
	thread := row(`INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, bot)
	routine := row(`INSERT INTO bot_routines (account_id, bot_id, name, instructions, cron)
		VALUES (1, $1, 'Digest', 'Summarize', '0 9 * * *') RETURNING id::text`, bot)
	chatTurn := func() string {
		t.Helper()
		return row(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, started_at)
			VALUES (1, $1, $2, 'message', 'running', 'host-a', 'paseo', $3) RETURNING id::text`, bot, thread, now)
	}
	chat := chatTurn()
	digest := row(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id, status, host, runtime, own_folder, started_at)
		VALUES (1, $1, $2, 'routine', $3, 'running', 'host-a', 'paseo', true, $4) RETURNING id::text`, bot, thread, routine, now)

	all := []string{"claude", "codex", "antigravity"}
	hostToken := func(providers ...string) (func(context.Context) (string, error), string) {
		t.Helper()
		sec, g, err := store.MintHostGateway(ctx, 1, "host-a", runcreds.GatewaySpec{Providers: providers, TTL: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		return func(context.Context) (string, error) { return sec.Reveal(), nil }, g.ID
	}
	token, _ := hostToken("claude", "codex")
	fallback, fallbackID := hostToken(all...)
	tokens := &hostclient.BotGatewayTokens{Spec: hostclient.GatewayTokenSpec{Providers: all}, Now: f.clk.now, Logf: logs.logf,
		Mint: func(ctx context.Context, turn string, spec hostclient.GatewayTokenSpec) (string, time.Time, error) {
			sec, g, err := store.MintBotTurnGateway(ctx, 1, "host-a", turn, runcreds.GatewaySpec{Providers: spec.Providers, TTL: time.Hour})
			if err != nil {
				return "", time.Time{}, err
			}
			return sec.Reveal(), g.ExpiresAt, nil
		}}
	relay := httptest.NewServer(&gatewayrelay.Relay{Gateway: gwURL, Token: token, BotFallback: fallback,
		BotToken: tokens.Token, OnBotTokenRejected: tokens.Invalidate})
	defer relay.Close()

	paths := map[string]string{"claude": "/anthropic/v1/messages", "codex": "/openai/backend-api/codex/responses",
		"antigravity": "/google/v1internal:streamGenerateContent?alt=sse"}
	send := func(lane, provider string) {
		t.Helper()
		req, _ := http.NewRequest("POST", relay.URL+"/bot/"+lane+paths[provider], strings.NewReader(`{"stream":true}`))
		req.Header.Set("Authorization", "Bearer "+hostclient.GatewayRelayPlaceholder)
		req.Header.Set("Content-Type", "application/json")
		res, err := rawClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s on %s: %d %s", provider, lane, res.StatusCode, b)
		}
	}
	usage := func(turn, provider string) (kind, routineID string, requests, out int64) {
		_ = f.d.Owner.QueryRow(ctx, `SELECT turn_kind, coalesce(routine_id::text, ''), requests, output_tokens FROM bot_llm_usage
			WHERE bot_turn_id = $1 AND bot_id = $2 AND provider = $3`, turn, bot, provider).Scan(&kind, &routineID, &requests, &out)
		return kind, routineID, requests, out
	}

	// Two lanes at once, each on its own route: the bot's main folder and the routine's.
	tokens.SetTurn(bot, chat)
	tokens.SetTurn(routine, digest)
	for range 2 {
		for _, p := range all {
			send(bot, p)
			send(routine, p)
		}
	}
	for _, p := range all {
		eventually(t, p+" usage of both turns", func() bool {
			ck, cr, cn, co := usage(chat, p)
			dk, dr, dn, do := usage(digest, p)
			return ck == "message" && cr == "" && cn == 2 && co > 0 && dk == "routine" && dr == routine && dn == 2 && do > 0
		})
	}

	// The routine's turn is done but its agent still has a call to make when the chat's next turn
	// starts and mints: that call is still the routine turn's.
	for _, turn := range []string{chat, digest} {
		if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, turn); err != nil {
			t.Fatal(err)
		}
	}
	next := chatTurn()
	tokens.SetTurn(bot, next)
	send(bot, "antigravity")
	for _, p := range all {
		send(routine, p)
	}
	for _, p := range all {
		eventually(t, p+" last call of the finished turn", func() bool { _, _, n, _ := usage(digest, p); return n == 3 })
	}

	// A canceled turn's token is refused at once: agy's next call goes through on the fallback.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE id = $1`, next); err != nil {
		t.Fatal(err)
	}
	fellBack := func() (n int) {
		_ = f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_requests WHERE credential_id = $1 AND bot_turn_id IS NULL AND status = 200`, fallbackID).Scan(&n)
		return n
	}
	eventually(t, "agy on the fallback token", func() bool { send(bot, "antigravity"); return fellBack() > 0 })
}
