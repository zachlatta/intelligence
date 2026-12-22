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

// TestBotTurnAttributionBothRuntimes verifies that gateway traffic for bot turns records bot_id,
// bot_turn_id and routine_id (when present) on gateway_requests and appears in bot_llm_usage on
// both the container runtime (via run_credentials -> derived_credentials) and the Paseo runtime
// (via derived_credentials.bot_turn_id and the host loopback relay, including warm agent reuse
// across turns and automatic revocation on turn end).
func TestBotTurnAttributionBothRuntimes(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	now := f.clk.now()
	access := newAccessToken(t)
	f.enrollClaude(t, "bot@example.com", access, now.Add(8*time.Hour))
	sse := fixture(t, "anthropic/messages-text.sse")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+access {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = w.Write(sse)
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

	gw := httptest.NewServer(&Proxy{Providers: []*Provider{Anthropic(u)}, Verifier: verifier, WhoIs: &fakeWhoIs{host: "host-a"},
		Logins: logins, Recorder: recorder, Logf: logs.logf})
	defer gw.Close()
	gwURL, _ := url.Parse(gw.URL)

	// Seed a bot, thread, routine, one container routine turn, and two Paseo turns (message + routine).
	var botID, threadID, routineID, containerTurn, paseoMsgTurn, paseoRoutineTurn string
	mustRow := func(dst *string, q string, args ...any) {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustRow(&botID, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
		VALUES (1, 'helper', 'Helper', 'claude', 'claude-test', 'claude', 'claude-test', 'paseo') RETURNING id::text`)
	mustRow(&threadID, `INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, botID)
	mustRow(&routineID, `INSERT INTO bot_routines (account_id, bot_id, name, instructions, cron)
		VALUES (1, $1, 'Daily digest', 'Summarize', '0 9 * * *') RETURNING id::text`, botID)
	mustRow(&containerTurn, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id, status, host, runtime, started_at)
		VALUES (1, $1, $2, 'routine', $3, 'running', 'host-a', 'container', $4) RETURNING id::text`, botID, threadID, routineID, now)

	// 1. Container runtime: root credential (bot_turn_id) -> derived gateway token -> gateway request.
	rootSec, _, err := store.Mint(ctx, runcreds.MintRequest{
		AccountID: 1, Host: "host-a", Owner: runcreds.Owner{BotTurnID: containerTurn}, ContainerID: "ib-1-g0",
	})
	if err != nil {
		t.Fatalf("mint container root: %v", err)
	}
	containerGW, _, err := store.MintGateway(ctx, rootSec.Reveal(),
		runcreds.Binding{Host: "host-a", ContainerID: "ib-1-g0"},
		runcreds.GatewaySpec{Providers: []string{"claude"}, TTL: time.Hour})
	if err != nil {
		t.Fatalf("mint container gateway: %v", err)
	}
	req, _ := http.NewRequest("POST", gw.URL+"/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	req.Header.Set("Authorization", "Bearer "+containerGW.Reveal())
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("container request: %d", resp.StatusCode)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, containerTurn); err != nil {
		t.Fatal(err)
	}
	mustRow(&paseoMsgTurn, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, started_at)
		VALUES (1, $1, $2, 'message', 'running', 'host-a', 'paseo', $3) RETURNING id::text`, botID, threadID, now.Add(10*time.Second))

	// 2. Paseo runtime: host loopback relay with BotGatewayTokens; same /bot/<botID>/anthropic URL
	// serves Turn 1 (message) and then Turn 2 (routine) when the warm Paseo agent is reused.
	hostSec, hostGW, err := store.MintHostGateway(ctx, 1, "host-a", runcreds.GatewaySpec{Providers: []string{"claude"}, TTL: time.Hour})
	if err != nil {
		t.Fatalf("mint host gateway: %v", err)
	}
	var lastBotTok string
	botTokens := &hostclient.BotGatewayTokens{
		Spec: hostclient.GatewayTokenSpec{Providers: []string{"claude"}},
		Now:  f.clk.now,
		Mint: func(ctx context.Context, turnID string, spec hostclient.GatewayTokenSpec) (string, time.Time, error) {
			sec, g, err := store.MintBotTurnGateway(ctx, 1, "host-a", turnID, runcreds.GatewaySpec{Providers: spec.Providers, TTL: time.Hour})
			if err != nil {
				return "", time.Time{}, err
			}
			lastBotTok = sec.Reveal()
			return lastBotTok, g.ExpiresAt, nil
		},
	}
	relay := httptest.NewServer(&gatewayrelay.Relay{
		Gateway:            gwURL,
		Token:              func(context.Context) (string, error) { return hostSec.Reveal(), nil },
		BotToken:           botTokens.Token,
		OnBotTokenRejected: botTokens.Invalidate,
	})
	defer relay.Close()

	sendAs := func(id string) int {
		t.Helper()
		r, _ := http.NewRequest("POST", relay.URL+"/bot/"+id+"/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
		r.Header.Set("Authorization", "Bearer "+hostclient.GatewayRelayPlaceholder)
		res, err := rawClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(res.Body)
		_ = res.Body.Close()
		return res.StatusCode
	}
	sendViaRelay := func() int { t.Helper(); return sendAs(botID) }

	botTokens.SetTurn(botID, paseoMsgTurn)
	if code := sendViaRelay(); code != http.StatusOK {
		t.Fatalf("paseo message turn via relay: %d", code)
	}

	// Simulate `intelligence bot done` followed immediately by engine settling (`settled_at` set):
	// the agent's final post-done LLM call through the relay must still succeed (200) and stay
	// attributed to paseoMsgTurn until a newer turn mints a token or TTL expires.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', finished_at = now(), settled_at = now() WHERE id = $1`, paseoMsgTurn); err != nil {
		t.Fatal(err)
	}
	if code := sendViaRelay(); code != http.StatusOK {
		t.Fatalf("post-done/post-settle paseo message turn call via relay: %d, want 200", code)
	}

	// Starting Turn 2 (routine) on the same bot mints a new Paseo token, which revokes Turn 1's token.
	turn1Tok := lastBotTok
	mustRow(&paseoRoutineTurn, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id, status, host, runtime, started_at)
		VALUES (1, $1, $2, 'routine', $3, 'running', 'host-a', 'paseo', $4) RETURNING id::text`, botID, threadID, routineID, now.Add(time.Minute))
	botTokens.SetTurn(botID, paseoRoutineTurn)
	if code := sendViaRelay(); code != http.StatusOK {
		t.Fatalf("paseo routine turn via relay: %d", code)
	}
	eventually(t, "turn 1 token revoked in verifier", func() bool {
		_, err := verifier.Verify(ctx, turn1Tok, "host-a")
		return err == gatewayauth.ErrRevoked
	})

	// Canceling Turn 2 revokes its gateway token immediately, and a subsequent request through the
	// relay while it still holds that revoked bot token falls back cleanly to the host token (200).
	turn2Tok := lastBotTok
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE id = $1`, paseoRoutineTurn); err != nil {
		t.Fatal(err)
	}
	eventually(t, "turn 2 token revoked in verifier", func() bool {
		_, err := verifier.Verify(ctx, turn2Tok, "host-a")
		return err == gatewayauth.ErrRevoked
	})
	if code := sendViaRelay(); code != http.StatusOK {
		t.Fatalf("relay fallback after canceled bot token = %d, want 200", code)
	}
	eventually(t, "fallback request recorded under host token", func() bool {
		var n int
		_ = f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_requests WHERE credential_id = $1 AND bot_turn_id IS NULL`, hostGW.ID).Scan(&n)
		return n == 1
	})

	// Wait for all 4 attributed bot requests to flush to gateway_requests and verify bot_llm_usage.
	eventually(t, "4 attributed bot requests", func() bool {
		var n int
		_ = f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_requests WHERE bot_id = $1 AND bot_turn_id IS NOT NULL`, botID).Scan(&n)
		return n == 4
	})

	type wantRow struct {
		turnID    string
		runtime   string
		turnKind  string
		routineID string
		wantReqs  int64
	}
	for _, want := range []wantRow{
		{containerTurn, "container", "routine", routineID, 1},
		{paseoMsgTurn, "paseo", "message", "", 2},
		{paseoRoutineTurn, "paseo", "routine", routineID, 1},
	} {
		var gotBot, gotRuntime, gotKind, gotRoutine string
		var reqs, inTok, outTok int64
		if err := f.d.Owner.QueryRow(ctx, `SELECT bot_id::text, runtime, turn_kind, coalesce(routine_id::text, ''), requests, input_tokens, output_tokens
			FROM bot_llm_usage WHERE bot_turn_id = $1`, want.turnID).
			Scan(&gotBot, &gotRuntime, &gotKind, &gotRoutine, &reqs, &inTok, &outTok); err != nil {
			t.Fatalf("bot_llm_usage for %s (%s): %v", want.turnID, want.runtime, err)
		}
		if gotBot != botID || gotRuntime != want.runtime || gotKind != want.turnKind || gotRoutine != want.routineID || reqs != want.wantReqs || outTok == 0 {
			t.Errorf("turn %s: got bot=%s runtime=%s kind=%s routine=%q reqs=%d (want %d) in=%d out=%d",
				want.turnID, gotBot, gotRuntime, gotKind, gotRoutine, reqs, want.wantReqs, inTok, outTok)
		}
	}

	// 3. Two Paseo turns at once: the main chat's on the bot's route and a thread's on its lane's.
	// Interleaved, each request is its own turn's, and neither turn's token ends the other's.
	var laneThread, chatTurn, laneTurn string
	mustRow(&laneThread, `INSERT INTO bot_threads (account_id, bot_id) VALUES (1, $1) RETURNING id::text`, botID)
	mustRow(&chatTurn, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, started_at)
		VALUES (1, $1, $2, 'message', 'running', 'host-a', 'paseo', $3) RETURNING id::text`, botID, threadID, now.Add(2*time.Minute))
	mustRow(&laneTurn, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, own_folder, started_at)
		VALUES (1, $1, $2, 'goal', 'running', 'host-a', 'paseo', true, $3) RETURNING id::text`, botID, laneThread, now.Add(2*time.Minute))
	botTokens.SetTurn(botID, chatTurn)
	botTokens.SetTurn(laneThread, laneTurn)
	for range 3 {
		for _, id := range []string{botID, laneThread} {
			if code := sendAs(id); code != http.StatusOK {
				t.Fatalf("turns at once, route %s: %d", id, code)
			}
		}
	}
	eventually(t, "3 requests of each turn", func() bool {
		var a, b int
		_ = f.d.Owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE bot_turn_id = $1), count(*) FILTER (WHERE bot_turn_id = $2) FROM gateway_requests`, chatTurn, laneTurn).Scan(&a, &b)
		return a == 3 && b == 3
	})
}
