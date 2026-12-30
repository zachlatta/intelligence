package fleet

import (
	"errors"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

func TestContainerTranscriptIsNotAHostTranscript(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	record(t, r, full(), t1)
	said(t, r, "a1")
	makeTurn := func(agent string) (string, int64) {
		bot := botTurnOf(t, d, agent)
		var turn string
		var account int64
		if err := d.Owner.QueryRow(ctx, `UPDATE bot_turns SET runtime='container',container_id='box',status='running',started_at=now(),finished_at=NULL WHERE bot_id=$1 RETURNING id::text,account_id`, bot).Scan(&turn, &account); err != nil {
			t.Fatal(err)
		}
		return turn, account
	}
	turn, acct := makeTurn("guest")
	other, _ := makeTurn("other")
	collision, _ := makeTurn("a1")
	orphan, _ := makeTurn("missing")
	if _, err := d.Owner.Exec(ctx, `INSERT INTO transcripts(host, agent_id, epoch, synced_at) VALUES ('host-1', 'missing', 'earlier', now())`); err != nil {
		t.Fatal(err)
	}
	post := func(turn, host, id string, at time.Time) error {
		return r.StoreBotTranscript(ctx, acct, host, turn, "box", "", runner.BotTranscript{AgentID: id, Epoch: "e", Entries: []paseo.TimelineEntry{{SeqStart: 1, SeqEnd: 1, Item: []byte(userMsg)}}}, at)
	}
	for _, bad := range [][3]string{{turn, "host-1", "other"}, {other, "host-1", "guest"}, {turn, "host-2", "guest"}, {collision, "host-1", "a1"}, {orphan, "host-1", "missing"}} {
		if err := post(bad[0], bad[1], bad[2], t1); !errors.Is(err, ErrUnknownAgent) {
			t.Fatalf("accepted %v: %v", bad, err)
		}
	}
	if err := post(turn, "host-1", "guest", t1); err != nil {
		t.Fatal(err)
	}
	if err := post(turn, "host-1", "guest", t1.Add(-time.Minute)); !errors.Is(err, ErrUnknownAgent) {
		t.Fatalf("stale update: %v", err)
	}
	if err := r.StoreTranscript(ctx, hostclient.TranscriptBatch{Host: "host-1", AgentID: "guest", Epoch: "other", Replace: true}, t1); !errors.Is(err, ErrUnknownAgent) {
		t.Fatalf("host upload: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, "UPDATE bot_turns SET status='canceled',finished_at=now() WHERE id=$1", turn); err != nil {
		t.Fatal(err)
	}
	if err := post(turn, "host-1", "guest", t1.Add(time.Minute)); !errors.Is(err, ErrUnknownAgent) {
		t.Errorf("live upload after cancellation: %v", err)
	}
	record(t, r, outage(), t1.Add(time.Minute))
	record(t, r, full(), t1.Add(2*time.Minute))
	if entriesOf(t, d, "guest") != 1 || entriesOf(t, d, "a1") != 2 {
		t.Fatal("report lost a transcript")
	}
	c, err := r.TranscriptCursors(ctx, "host-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c["guest"]; ok {
		t.Error("included a container transcript in host sync")
	}
	if _, ok := c["a1"]; !ok {
		t.Error("lost a live host cursor")
	}
}
