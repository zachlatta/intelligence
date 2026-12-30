package botsweb

import (
	"context"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
)

// A slow minute must not add its wait to either leg of a turn start.
// Leave the minute locked until the server acknowledges both updates.
func TestBotStartPassesSlowHostFrame(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ctx := t.Context()
	b := sendReport(t, h, wfReport())
	if _, err := d.Owner.Exec(ctx, `UPDATE hosts SET bot_turns_allowed=true WHERE name='host-1'`); err != nil {
		t.Fatal(err)
	}
	b.Conn.CloseNow()
	if _, err := d.Owner.Exec(ctx, `INSERT INTO commands(host,kind,args,created_at,expires_at) VALUES ('host-1','bot_turn_start','{}',now(),now()+interval '1 minute')`); err != nil {
		t.Fatal(err)
	}
	b = openStream(t, h, "host-1")
	cmd := b.Command()
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "LOCK TABLE host_minutes IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	rep := resources.Report{Minutes: []resources.Minute{{Minute: time.Now().UTC().Truncate(time.Minute), Samples: 12, MemTotal: 100, MemAvailableMin: 40}}}
	send := func(f hostclient.Frame) {
		t.Helper()
		if err := hostclient.WriteFrame(ctx, b.Conn, f); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id int64) {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ack, err := b.ReadFrame(wait)
		if err != nil || int64(ack.ID) != id || ack.Error != "" {
			t.Fatalf("wanted ack %d, got %d: %s (%v)", id, ack.ID, ack.Error, err)
		}
	}
	send(hostclient.Frame{ID: 1, Type: hostclient.HostFrame, Host: &rep})
	at := time.Now()
	send(hostclient.Frame{ID: 2, Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandRunning}})
	read(2)
	send(hostclient.Frame{ID: 3, Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandFailed, Error: "synthetic failure"}})
	read(3)
	t.Logf("both updates acknowledged in %v", time.Since(at))
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	read(1)
}
