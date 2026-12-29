package runcreds

import (
	"errors"
	"testing"
	"time"
)

// gateCommand queues a bot_gate_run of bot on host in status, with a container or without.
func (f fixture) gateCommand(t *testing.T, bot, host, status string, contained bool) string {
	t.Helper()
	container := "null"
	if contained {
		container = `{"image":"x"}`
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen) VALUES ($1, now()) ON CONFLICT DO NOTHING`, host); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO commands (host, kind, args, status, created_at, expires_at)
		VALUES ($1, 'bot_gate_run', jsonb_build_object('botId', $2::text, 'command', 'true', 'container', $3::jsonb), $4, now(), now() + interval '5 minutes')
		RETURNING id::text`, host, bot, container, status).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A routine gate's credential is its command's: short, bound to host and container, for PDW alone at
// the gateway, and gone with the command.
func TestMintForAContainerGate(t *testing.T) {
	t.Parallel()
	f := setup(t)
	bot, turn := botTurn(t, f.d, 1, "helper", "host-a", "running", "container")
	for _, end := range []string{"succeeded", "failed", "expired"} {
		gate := f.gateCommand(t, bot, "host-a", "running", true)
		tok, c := f.mint(t, Owner{GateID: gate}, "ir-g-g0", 0)
		if ttl := c.HardExpiresAt.Sub(c.CreatedAt); ttl != MaxGateTTL || c.IdleTimeout > ttl {
			t.Fatalf("lasts %s, idle %s", ttl, c.IdleTimeout)
		}
		b := Binding{Host: "host-a", ContainerID: "ir-g-g0", Owner: Owner{GateID: gate}}
		if got, err := f.s.Authenticate(ctx, tok.Reveal(), b); err != nil || got.Owner != b.Owner || got.AccountID != 1 {
			t.Fatalf("%+v %v", got, err)
		}
		for _, o := range []Owner{{BotTurnID: turn}, {RunID: f.run}, {GateID: turn}} {
			b := b
			b.Owner = o
			if _, err := f.s.Authenticate(ctx, tok.Reveal(), b); !errors.Is(err, ErrWrongRun) {
				t.Errorf("as %+v: %v", o, err)
			}
		}
		for _, spec := range []GatewaySpec{{}, {Providers: []string{"claude"}, Routes: []string{"pdw"}}, {Routes: []string{"git"}}, {Routes: []string{"pdw", "secrets"}}} {
			if _, _, err := f.s.MintGateway(ctx, tok.Reveal(), b, spec); !errors.Is(err, ErrBadRequest) {
				t.Errorf("a gateway token for %+v: %v", spec, err)
			}
		}
		_, g, err := f.s.MintGateway(ctx, tok.Reveal(), b, GatewaySpec{Routes: []string{"pdw"}, TTL: time.Hour})
		if err != nil || g.ExpiresAt.After(c.HardExpiresAt) {
			t.Fatalf("pdw token %+v: %v", g, err)
		}
		if _, err := f.d.Owner.Exec(ctx, `UPDATE commands SET status = $2, finished_at = now() WHERE id = $1`, gate, end); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Authenticate(ctx, tok.Reveal(), b); !errors.Is(err, ErrRevoked) {
			t.Errorf("after it %s: %v", end, err)
		}
		var live int
		if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM derived_credentials WHERE id = $1 AND revoked_at IS NULL`, g.ID).Scan(&live); err != nil || live != 0 {
			t.Errorf("after it %s its gateway token lives: %d %v", end, live, err)
		}
		if _, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: Owner{GateID: gate}, ContainerID: "ir-g-g0", Generation: 1}); !errors.Is(err, ErrEnded) {
			t.Errorf("minted after it %s: %v", end, err)
		}
	}
}

func TestMintRefusesGatesItShouldNot(t *testing.T) {
	t.Parallel()
	f := setup(t)
	bot, turn := botTurn(t, f.d, 1, "helper", "host-a", "running", "container")
	paseo, _ := botTurn(t, f.d, 1, "v1", "host-a", "running", "paseo")
	theirs, _ := botTurn(t, f.d, 2, "theirs", "host-a", "running", "container")
	archived, _ := botTurn(t, f.d, 1, "gone", "host-a", "running", "container")
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bots SET deleted_at = now(), status = 'archived' WHERE id = $1`, archived); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		id   string
		want error
	}{
		"not sent yet":     {f.gateCommand(t, bot, "host-a", "queued", true), ErrEnded},
		"elsewhere":        {f.gateCommand(t, bot, "host-b", "running", true), ErrNotPlaced},
		"on the host":      {f.gateCommand(t, bot, "host-a", "running", false), ErrNotContainer},
		"a paseo bot":      {f.gateCommand(t, paseo, "host-a", "running", true), ErrNotContainer},
		"another account":  {f.gateCommand(t, theirs, "host-a", "running", true), ErrNotFound},
		"an archived bot":  {f.gateCommand(t, archived, "host-a", "running", true), ErrNotFound},
		"a turn's id":      {turn, ErrNotFound},
		"no id":            {"nope", ErrNotFound},
		"no such command ": {"00000000-0000-4000-8000-000000000000", ErrNotFound},
	} {
		_, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: Owner{GateID: tc.id}, ContainerID: "ir-g-g0"})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}
