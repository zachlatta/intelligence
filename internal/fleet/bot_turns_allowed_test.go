package fleet

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// A bot's turn or gate that is queued for a host is not handed to it once it may not run bots; other commands are.
func TestAHostThatMayNotRunBotsIsHandedNoneOfTheirWork(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := r.Attach(ctx, "host-alpha", streamA, now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO commands (host, kind, args, created_at, expires_at)
		SELECT 'host-alpha', kind, '{}', $1::timestamptz + n * interval '1 millisecond', $1::timestamptz + interval '1 hour' FROM unnest(ARRAY['bot_turn_start', 'bot_gate_run', 'cancel_agent']) WITH ORDINALITY k (kind, n)`, now); err != nil {
		t.Fatal(err)
	}
	claimed := func() (kinds []string) {
		t.Helper()
		for range 5 {
			cs, err := r.Claim(ctx, "host-alpha", ClaimOptions{}, now.Add(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range cs {
				kinds = append(kinds, c.Kind)
			}
		}
		return kinds
	}
	if got := claimed(); len(got) != 1 || got[0] != "cancel_agent" {
		t.Fatalf("handed %v, want only the stop", got)
	}
	if err := r.SetBotTurnsAllowed(ctx, "host-alpha", true); err != nil {
		t.Fatal(err)
	}
	if got := claimed(); len(got) != 2 {
		t.Fatalf("handed %v, want the turn and the gate", got)
	}
	if err := r.SetBotTurnsAllowed(ctx, "nobody", true); !errors.Is(err, ErrUnknownHost) {
		t.Fatalf("an unknown host = %v", err)
	}
}
