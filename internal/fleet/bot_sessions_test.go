package fleet

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The server knows of each host whether its client, as it last reported, keeps the sessions of container bots: one that goes back to an
// older client keeps none.
func TestAHostSaysWhetherItKeepsBotSessions(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	const stream = "11111111-0000-4000-8000-000000000001"
	if err := r.Attach(ctx, "host-1", stream, t1); err != nil {
		t.Fatal(err)
	}
	for _, keeps := range []bool{false, true, false} {
		if err := r.RecordStream(ctx, hostclient.Report{Name: "host-1", CollectedAt: t1, BotSessions: keeps}, t1, stream); err != nil {
			t.Fatal(err)
		}
		var got bool
		if err := d.Owner.QueryRow(ctx, `SELECT 'bot_sessions' = ANY (features) FROM hosts WHERE name = 'host-1'`).Scan(&got); err != nil || got != keeps {
			t.Fatalf("bot_sessions = %v, %v; want %v", got, err, keeps)
		}
	}
}
