package runcreds

import (
	"errors"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// botTurn makes a bot of account with one turn in status on host, dispatched to runtime, and
// returns the bot's and the turn's ids.
func botTurn(t *testing.T, d dbtest.DB, account int64, slug, host, status, runtime string) (string, string) {
	t.Helper()
	var bot, thread, turn string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
		VALUES ($1, $2, $2, 'claude', 'm', 'claude', 'm', $3) RETURNING id::text`, account, slug, runtime).Scan(&bot); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES ($1, $2, true) RETURNING id::text`,
		account, bot).Scan(&thread); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, started_at, finished_at)
		VALUES ($1, $2, $3, 'message', $4, $5, $6, now(), CASE WHEN $4 IN ('succeeded', 'failed', 'canceled') THEN now() END) RETURNING id::text`,
		account, bot, thread, status, host, runtime).Scan(&turn); err != nil {
		t.Fatal(err)
	}
	return bot, turn
}

func TestMintForAContainerBotTurn(t *testing.T) {
	t.Parallel()
	f := setup(t)
	_, turn := botTurn(t, f.d, 1, "helper", "host-a", "starting", "container")
	tok, c := f.mint(t, Owner{BotTurnID: turn}, "ib-1-g0", 0)
	if c.Owner.BotTurnID != turn || c.Owner.RunID != "" {
		t.Fatalf("owner %+v", c.Owner)
	}
	var runID, turnCol *string
	if err := f.d.Owner.QueryRow(ctx, `SELECT run_id::text, bot_turn_id::text FROM run_credentials WHERE id = $1`, c.ID).Scan(&runID, &turnCol); err != nil {
		t.Fatal(err)
	}
	if runID != nil || turnCol == nil || *turnCol != turn {
		t.Fatalf("row run_id %v bot_turn_id %v", runID, turnCol)
	}
	// It authenticates bound to its container, and to its turn, never to a run or another turn.
	b := Binding{Host: "host-a", ContainerID: "ib-1-g0"}
	if got, err := f.s.Authenticate(ctx, tok.Reveal(), b); err != nil || got.Owner.BotTurnID != turn {
		t.Fatalf("authenticate %+v %v", got, err)
	}
	b.Owner = Owner{BotTurnID: turn}
	if _, err := f.s.Authenticate(ctx, tok.Reveal(), b); err != nil {
		t.Fatalf("bound to its turn: %v", err)
	}
	_, otherTurn := botTurn(t, f.d, 1, "other", "host-a", "running", "container")
	for _, o := range []Owner{{BotTurnID: otherTurn}, {RunID: f.run}} {
		b.Owner = o
		if _, err := f.s.Authenticate(ctx, tok.Reveal(), b); !errors.Is(err, ErrWrongRun) {
			t.Fatalf("bound to %+v: %v", o, err)
		}
	}
	// A run's credential is not a bot turn's.
	runTok, _ := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	if _, err := f.s.Authenticate(ctx, runTok.Reveal(), Binding{Host: "host-a", ContainerID: "c1", Owner: Owner{BotTurnID: turn}}); !errors.Is(err, ErrWrongRun) {
		t.Fatalf("run credential as a bot turn's: %v", err)
	}
	// Its gateway token derives as any root's, with its own cap (no workflow baseline).
	_, g, err := f.s.MintGateway(ctx, tok.Reveal(), Binding{Host: "host-a", ContainerID: "ib-1-g0"}, GatewaySpec{Routes: []string{"pdw"}, Providers: []string{"anthropic"}})
	if err != nil || g.CapSource != CapDefault {
		t.Fatalf("gateway %+v %v", g, err)
	}
	// The turn's end revokes the credential and what derives from it.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, turn); err != nil {
		t.Fatal(err)
	}
	if r := f.reason(t, c.ID); r != "run_ended" {
		t.Fatalf("revoke reason %q", r)
	}
	var live bool
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoked_at IS NULL FROM derived_credentials WHERE id = $1`, g.ID).Scan(&live); err != nil || live {
		t.Fatalf("gateway token live %v (%v)", live, err)
	}
	if _, err := f.s.Authenticate(ctx, tok.Reveal(), Binding{Host: "host-a", ContainerID: "ib-1-g0"}); !errors.Is(err, ErrRevoked) {
		t.Fatalf("after the turn: %v", err)
	}
}

func TestMintRefusesBotTurnsItShouldNot(t *testing.T) {
	t.Parallel()
	f := setup(t)
	_, paseoTurn := botTurn(t, f.d, 1, "v1", "host-a", "running", "paseo")
	_, elsewhere := botTurn(t, f.d, 1, "far", "host-b", "starting", "container")
	_, ended := botTurn(t, f.d, 1, "done", "host-a", "succeeded", "container")
	_, otherAccount := botTurn(t, f.d, 2, "theirs", "host-a", "running", "container")
	_, live := botTurn(t, f.d, 1, "live", "host-a", "running", "container")
	for _, tc := range []struct {
		owner Owner
		want  error
	}{
		{Owner{BotTurnID: paseoTurn}, ErrNotContainer},
		{Owner{BotTurnID: elsewhere}, ErrNotPlaced},
		{Owner{BotTurnID: ended}, ErrEnded},
		{Owner{BotTurnID: otherAccount}, ErrNotFound},
		{Owner{BotTurnID: "not-a-uuid"}, ErrNotFound},
		{Owner{BotTurnID: "00000000-0000-4000-8000-000000000000"}, ErrNotFound},
		{Owner{BotTurnID: live, RunID: f.run}, ErrBadRequest},
	} {
		_, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: tc.owner, ContainerID: "ib-x-g0"})
		if !errors.Is(err, tc.want) {
			t.Errorf("%+v: %v, want %v", tc.owner, err, tc.want)
		}
	}
	// A turn has one live credential: a newer generation replaces it, an older one is refused.
	_, c0 := f.mint(t, Owner{BotTurnID: live}, "ib-l-g0", 0)
	_, c1 := f.mint(t, Owner{BotTurnID: live}, "ib-l-g1", 1)
	if r := f.reason(t, c0.ID); r != "generation" || c1.Generation != 1 {
		t.Fatalf("replaced: %q", r)
	}
	if _, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: Owner{BotTurnID: live}, ContainerID: "ib-l-g0"}); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("older generation: %v", err)
	}
}

// Two turns of one bot running at once each keep a gateway token of their own, naming that turn. A
// finished turn's token goes when the next turn in its folder mints, never for another lane's: its
// agent may still have a last call to make.
func TestBotTurnGatewayTokensOfTurnsRunningAtOnce(t *testing.T) {
	t.Parallel()
	f := setup(t)
	bot, chat := botTurn(t, f.d, 1, "helper", "host-a", "running", "paseo")
	addTurn := func() string {
		t.Helper()
		var thread, turn string
		if err := f.d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id) VALUES (1, $1) RETURNING id::text`, bot).Scan(&thread); err != nil {
			t.Fatal(err)
		}
		if err := f.d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, own_folder, started_at)
			VALUES (1, $1, $2, 'goal', 'running', 'host-a', 'paseo', true, now()) RETURNING id::text`, bot, thread).Scan(&turn); err != nil {
			t.Fatal(err)
		}
		return turn
	}
	goal := addTurn()
	mint := func(turn string) string {
		t.Helper()
		_, g, err := f.s.MintBotTurnGateway(ctx, 1, "host-a", turn, GatewaySpec{Providers: []string{"claude"}})
		if err != nil {
			t.Fatal(err)
		}
		return g.ID
	}
	live := func(id string) (turn string, ok bool) {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, `SELECT bot_turn_id::text, revoked_at IS NULL FROM derived_credentials WHERE id = $1`, id).Scan(&turn, &ok); err != nil {
			t.Fatal(err)
		}
		return turn, ok
	}
	chatTok, goalTok := mint(chat), mint(goal)
	for id, want := range map[string]string{chatTok: chat, goalTok: goal} {
		if turn, ok := live(id); !ok || turn != want {
			t.Errorf("with both running, token of turn %s: names %s, live %v", want, turn, ok)
		}
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, chat); err != nil {
		t.Fatal(err)
	}
	if _, ok := live(chatTok); !ok {
		t.Error("the finished turn's last calls lost their token")
	}
	other := mint(addTurn())
	if _, ok := live(chatTok); !ok {
		t.Error("another lane's mint revoked the finished turn's token")
	}
	var chat2 string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, started_at)
		SELECT 1, bot_id, thread_id, 'message', 'running', 'host-a', 'paseo', now() FROM bot_turns WHERE id = $1 RETURNING id::text`, chat).Scan(&chat2); err != nil {
		t.Fatal(err)
	}
	next := mint(chat2)
	if _, ok := live(chatTok); ok {
		t.Error("a finished turn's token outlived its folder's next mint")
	}
	for _, id := range []string{goalTok, other, next} {
		if _, ok := live(id); !ok {
			t.Error("a running turn's token was revoked by another turn's")
		}
	}
	// The main folder is one place whatever the lane: a turn of another thread that ran there ends
	// what the last one there left.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, chat2); err != nil {
		t.Fatal(err)
	}
	var side string
	if err := f.d.Owner.QueryRow(ctx, `WITH h AS (INSERT INTO bot_threads (account_id, bot_id) VALUES (1, $1) RETURNING id)
		INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, started_at)
		SELECT 1, $1, h.id, 'message', 'running', 'host-a', 'paseo', now() FROM h RETURNING id::text`, bot).Scan(&side); err != nil {
		t.Fatal(err)
	}
	mint(side)
	if _, ok := live(next); ok {
		t.Error("a finished main-folder turn's token outlived the main folder's next mint")
	}
}

// A bot's turns may run on different hosts, where each has a folder of its own. So a finished turn's token stays for
// its agent's last call when the bot's next turn runs on another host, and goes with the next one in its own folder.
func TestBotTurnGatewayTokensOfTurnsOnTwoHosts(t *testing.T) {
	t.Parallel()
	for name, own := range map[string]bool{"in the main folder": false, "in the lane's own folder": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			bot, first := botTurn(t, f.d, 1, "helper", "host-a", "running", "paseo")
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := f.d.Owner.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			end := func(turn string) {
				t.Helper()
				exec(`UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, turn)
			}
			next := func(host string) (turn string) {
				t.Helper()
				if err := f.d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, own_folder, started_at)
					SELECT 1, bot_id, thread_id, 'message', 'running', $2, 'paseo', $3, now() FROM bot_turns WHERE bot_id = $1 LIMIT 1 RETURNING id::text`, bot, host, own).Scan(&turn); err != nil {
					t.Fatal(err)
				}
				return turn
			}
			mint := func(host, turn string) string {
				t.Helper()
				_, g, err := f.s.MintBotTurnGateway(ctx, 1, host, turn, GatewaySpec{Providers: []string{"claude"}})
				if err != nil {
					t.Fatal(err)
				}
				return g.ID
			}
			live := func(id string) (ok bool) {
				t.Helper()
				if err := f.d.Owner.QueryRow(ctx, `SELECT revoked_at IS NULL FROM derived_credentials WHERE id = $1`, id).Scan(&ok); err != nil {
					t.Fatal(err)
				}
				return ok
			}
			exec(`UPDATE bot_turns SET own_folder = $2 WHERE id = $1`, first, own)
			there := mint("host-a", first)
			end(first)
			moved := next("host-b")
			if _, _, err := f.s.MintBotTurnGateway(ctx, 1, "host-a", moved, GatewaySpec{Providers: []string{"claude"}}); !errors.Is(err, ErrNotPlaced) {
				t.Errorf("host-a minted for a turn on host-b: %v", err)
			}
			here := mint("host-b", moved)
			if !live(there) {
				t.Error("a turn on host-b revoked the token of the last one on host-a")
			}
			end(moved)
			back := mint("host-a", next("host-a"))
			if live(there) {
				t.Error("a finished turn's token outlived the next mint in its folder")
			}
			if !live(here) || !live(back) {
				t.Error("a turn on host-a revoked a token of host-b, or its own")
			}
		})
	}
}

// A Paseo turn's PDW token goes only to the turn's own agent, is PDW's alone, and waits until the
// host has said which agent that is.
func TestBotTurnPDWGatewayTokenIsTheTurnsAgents(t *testing.T) {
	t.Parallel()
	f := setup(t)
	_, turn := botTurn(t, f.d, 1, "alpha-bot", "host-a", "running", "paseo")
	mint := func(spec GatewaySpec) error {
		_, _, err := f.s.MintBotTurnGateway(ctx, 1, "host-a", turn, spec)
		return err
	}
	pdw := []string{"pdw"}
	if err := mint(GatewaySpec{Routes: pdw, AgentID: "agent-a"}); !errors.Is(err, ErrAgentUnknown) {
		t.Errorf("before the turn's agent is known: %v", err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET agent_id = 'agent-a' WHERE id = $1`, turn); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		spec GatewaySpec
		want error
	}{
		"the turn's agent":    {GatewaySpec{Routes: pdw, AgentID: "agent-a"}, nil},
		"another agent":       {GatewaySpec{Routes: pdw, AgentID: "agent-b"}, ErrWrongAgent},
		"no agent":            {GatewaySpec{Routes: pdw}, ErrBadRequest},
		"with a provider":     {GatewaySpec{Routes: pdw, Providers: []string{"claude"}, AgentID: "agent-a"}, ErrBadRequest},
		"with another route":  {GatewaySpec{Routes: []string{"pdw", "secrets"}, AgentID: "agent-a"}, ErrBadRequest},
		"a model token as is": {GatewaySpec{Providers: []string{"claude"}}, nil},
	} {
		if err := mint(c.spec); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}
