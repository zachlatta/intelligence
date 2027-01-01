package fleet

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

func commandRig(t *testing.T) *Registry {
	r := New(dbtest.New(t).Owner)
	record(t, r, full(), t1)
	return r
}

func enqueue(t *testing.T, r *Registry, kind, args string, at time.Time) Command {
	t.Helper()
	c, err := r.Enqueue(ctx, "host-1", kind, json.RawMessage(args), 10*time.Minute, at)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestEnqueueChecksTheHostKindAndArgs(t *testing.T) {
	t.Parallel()
	r := commandRig(t)
	c := enqueue(t, r, hostclient.ArchiveAgentKind, `{"agentId":"a1"}`, t1)
	if c.ID == "" || c.Status != hostclient.CommandQueued || !c.CreatedAt.Equal(t1) || !c.ExpiresAt.Equal(t1.Add(10*time.Minute)) {
		t.Errorf("command = %+v", c)
	}
	if _, err := r.Enqueue(ctx, "nohost", hostclient.ArchiveAgentKind, json.RawMessage(`{"agentId":"a1"}`), time.Minute, t1); !errors.Is(err, ErrUnknownHost) {
		t.Errorf("unknown host: %v", err)
	}
	var bad *BadCommandError
	if _, err := r.Enqueue(ctx, "host-1", "explode", nil, time.Minute, t1); !errors.As(err, &bad) {
		t.Errorf("unknown kind: %v", err)
	}
	if _, err := r.Enqueue(ctx, "host-1", hostclient.SendMessageKind, json.RawMessage(`{"agentId":"a1"}`), time.Minute, t1); !errors.As(err, &bad) {
		t.Errorf("message without text: %v", err)
	}
	// A command whose args name a run is found by it. This one names a run that is not there.
	const run = "11111111-2222-4333-8444-555555555555"
	remove := enqueue(t, r, hostclient.RunContainerRemoveKind, `{"runId":"`+run+`"}`, t1)
	var of string
	if err := r.p.QueryRow(ctx, `SELECT string_agg(id::text, ',') FROM commands WHERE run_id = $1`, run).Scan(&of); err != nil || of != remove.ID {
		t.Errorf("the run's commands are %s (%v), want %s", of, err, remove.ID)
	}
}

func TestClaimSendsEachQueuedCommandOnceInOrder(t *testing.T) {
	t.Parallel()
	r := commandRig(t)
	a := enqueue(t, r, hostclient.ArchiveAgentKind, `{"agentId":"a1"}`, t1)
	b := enqueue(t, r, hostclient.CancelAgentKind, `{"agentId":"a2"}`, t1.Add(time.Second))
	got, err := r.Claim(ctx, "host-1", ClaimOptions{}, t1.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != a.ID || got[1].ID != b.ID || string(got[0].Args) != `{"agentId": "a1"}` {
		t.Fatalf("claimed %+v", got)
	}
	if again, _ := r.Claim(ctx, "host-1", ClaimOptions{}, t1.Add(3*time.Second)); len(again) != 0 {
		t.Errorf("claimed again: %+v", again)
	}
	c, _ := r.Command(ctx, a.ID)
	if c.Status != hostclient.CommandSent || c.Attempts != 1 || !c.SentAt.Equal(t1.Add(2*time.Second)) {
		t.Errorf("after claim: %+v", c)
	}
}

func TestANewStreamResendsWhatHasNoResult(t *testing.T) {
	t.Parallel()
	r := commandRig(t)
	a := enqueue(t, r, hostclient.CreateAgentKind, `{"cwd":"/w","provider":"claude"}`, t1)
	r.Claim(ctx, "host-1", ClaimOptions{}, t1)
	if err := r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{ID: a.ID, Status: hostclient.CommandRunning}, t1.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// the stream dropped; the host dials again
	got, _ := r.Claim(ctx, "host-1", ClaimOptions{Replay: true}, t1.Add(2*time.Second))
	if len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("resent %+v", got)
	}
	c, _ := r.Command(ctx, a.ID)
	if c.Status != hostclient.CommandRunning || c.Attempts != 2 || !c.SentAt.Equal(t1) {
		t.Errorf("after resend: %+v (still running, first sent at t1)", c)
	}
}

func TestUpdateRecordsTheResult(t *testing.T) {
	t.Parallel()
	r := commandRig(t)
	a := enqueue(t, r, hostclient.CreateAgentKind, `{"cwd":"/w","provider":"claude"}`, t1)
	r.Claim(ctx, "host-1", ClaimOptions{}, t1)
	up := func(u hostclient.CommandUpdate, at time.Time) error { return r.UpdateCommand(ctx, "host-1", u, at) }
	up(hostclient.CommandUpdate{ID: a.ID, Status: hostclient.CommandRunning}, t1.Add(time.Second))
	if err := up(hostclient.CommandUpdate{ID: a.ID, Status: hostclient.CommandSucceeded, Result: json.RawMessage(`{"agentId":"a9"}`)}, t1.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	c, _ := r.Command(ctx, a.ID)
	if c.Status != hostclient.CommandSucceeded || string(c.Result) != `{"agentId": "a9"}` || !c.StartedAt.Equal(t1.Add(time.Second)) ||
		!c.FinishedAt.Equal(t1.Add(2*time.Second)) {
		t.Errorf("command = %+v", c)
	}
	// a late "running" (it was resent) does not undo the result
	up(hostclient.CommandUpdate{ID: a.ID, Status: hostclient.CommandRunning}, t1.Add(3*time.Second))
	if c, _ := r.Command(ctx, a.ID); c.Status != hostclient.CommandSucceeded {
		t.Errorf("status = %s after a late running", c.Status)
	}
	if err := up(hostclient.CommandUpdate{ID: a.ID, Status: hostclient.CommandQueued}, t1); err == nil {
		t.Errorf("a host cannot set queued")
	}
	if err := r.UpdateCommand(ctx, "other", hostclient.CommandUpdate{ID: a.ID, Status: hostclient.CommandFailed}, t1); !errors.Is(err, ErrUnknownCommand) {
		t.Errorf("another host's command: %v", err)
	}
	if err := up(hostclient.CommandUpdate{ID: "not-a-uuid", Status: hostclient.CommandFailed}, t1); !errors.Is(err, ErrUnknownCommand) {
		t.Errorf("bad id: %v", err)
	}
}

func TestCommandsExpire(t *testing.T) {
	t.Parallel()
	r := commandRig(t)
	never := enqueue(t, r, hostclient.ArchiveAgentKind, `{"agentId":"a1"}`, t1)
	lost := enqueue(t, r, hostclient.ArchiveAgentKind, `{"agentId":"a2"}`, t1)
	r.Claim(ctx, "host-1", ClaimOptions{}, t1) // both sent
	r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{ID: never.ID, Status: hostclient.CommandFailed, Error: "x"}, t1)
	queued := enqueue(t, r, hostclient.ArchiveAgentKind, `{"agentId":"a3"}`, t1)
	if got, _ := r.Claim(ctx, "host-1", ClaimOptions{Replay: true}, t1.Add(11*time.Minute)); len(got) != 0 {
		t.Fatalf("claimed expired commands: %+v", got)
	}
	for id, want := range map[string]string{never.ID: hostclient.CommandFailed, lost.ID: hostclient.CommandExpired, queued.ID: hostclient.CommandExpired} {
		c, _ := r.Command(ctx, id)
		if c.Status != want || (want == hostclient.CommandExpired && (c.Error == "" || !c.FinishedAt.Equal(c.ExpiresAt))) {
			t.Errorf("%s: %+v, want %s", id, c, want)
		}
	}
	// a result that arrives late is still the truth
	r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{ID: lost.ID, Status: hostclient.CommandSucceeded}, t1.Add(12*time.Minute))
	if c, _ := r.Command(ctx, lost.ID); c.Status != hostclient.CommandSucceeded || c.Error != "" {
		t.Errorf("late result: %+v", c)
	}
}

// A command with a deliver_by goes to no host from then on: one still queued expires at that time, and one a
// host never answered for is not sent again. One that a host runs keeps its whole expiry.
func TestCommandsAreDeliveredByTheirTime(t *testing.T) {
	t.Parallel()
	r := commandRig(t)
	by := t1.Add(time.Minute)
	queue := func(agent string) Command {
		t.Helper()
		var c Command
		if err := pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
			var err error
			c, err = EnqueueByTx(ctx, tx, "host-1", hostclient.ArchiveAgentKind, json.RawMessage(`{"agentId":"`+agent+`"}`), 10*time.Minute, &by, t1)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	sent, running := queue("a1"), queue("a2")
	if got, _ := r.Claim(ctx, "host-1", ClaimOptions{}, by.Add(-time.Second)); len(got) != 2 {
		t.Fatalf("just before its time: %+v", got)
	}
	r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{ID: running.ID, Status: hostclient.CommandRunning}, by.Add(-time.Second))
	queued, untaken := queue("a3"), queue("a4")
	if err := r.ExpireUndelivered(ctx, untaken.ID, by.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if c, _ := r.Command(ctx, untaken.ID); c.Status != hostclient.CommandQueued {
		t.Fatalf("expired before its time: %+v", c)
	}
	for _, id := range []string{sent.ID, running.ID, untaken.ID} {
		if err := r.ExpireUndelivered(ctx, id, by); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := r.Claim(ctx, "host-1", ClaimOptions{Replay: true}, by); len(got) != 1 || got[0].ID != running.ID {
		t.Fatalf("at its time the host was given %+v, want only what it runs", got)
	}
	for id, want := range map[string]string{sent.ID: hostclient.CommandSent, running.ID: hostclient.CommandRunning, queued.ID: hostclient.CommandExpired, untaken.ID: hostclient.CommandExpired} {
		c, _ := r.Command(ctx, id)
		if c.Status != want || want == hostclient.CommandExpired && (!c.FinishedAt.Equal(by) || !c.SentAt.IsZero() || c.Error == "") {
			t.Errorf("%s: %+v, want %s", id, c, want)
		}
	}
	r.Claim(ctx, "host-1", ClaimOptions{}, t1.Add(10*time.Minute))
	for _, id := range []string{sent.ID, running.ID} {
		if c, _ := r.Command(ctx, id); c.Status != hostclient.CommandExpired || !c.FinishedAt.Equal(c.ExpiresAt) {
			t.Errorf("%s at its expiry: %+v", id, c)
		}
	}
}

// A command for a lane's folder goes only to a stream whose host has said it keeps them: an older
// host's strict decoder would refuse it and fail the turn. It is sent again after a lost stream, as
// any command, once the new one has said so too.
func TestLaneCommandsWaitForAHostThatKeepsLanes(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	const s1, s2 = "11111111-0000-4000-8000-000000000001", "11111111-0000-4000-8000-000000000002"
	attach := func(stream string, lanes bool) ClaimOptions {
		t.Helper()
		if err := r.Attach(ctx, "host-1", stream, t1); err != nil {
			t.Fatal(err)
		}
		if err := r.RecordStream(ctx, hostclient.Report{Name: "host-1", CollectedAt: t1, StartRetryKeys: true, BotLanes: lanes}, t1, stream); err != nil {
			t.Fatal(err)
		}
		return ClaimOptions{StreamID: stream, Replay: true, RetryReady: true, ReplayRetries: true}
	}
	claim := func(o ClaimOptions) int {
		t.Helper()
		got, err := r.Claim(ctx, "host-1", o, t1.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	old := attach(s1, false)
	const bot, turn, lane = "11111111-2222-4333-8444-555555555555", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", "22222222-2222-4333-8444-555555555555"
	c, err := r.Enqueue(ctx, "host-1", hostclient.BotWorkspaceCollectKind, json.RawMessage(`{"botId":"`+bot+`","turnId":"`+turn+`","laneId":"`+lane+`"}`), time.Hour, t1)
	if err != nil {
		t.Fatal(err)
	}
	if n := claim(old); n != 0 {
		t.Fatal("an older host was sent a lane's command")
	}
	now := attach(s2, true)
	if n := claim(old); n != 0 {
		t.Error("a replaced stream was sent it")
	}
	if n := claim(ClaimOptions{StreamID: s2, Replay: true}); n != 0 {
		t.Error("sent before the stream reported")
	}
	if n := claim(now); n != 1 {
		t.Fatalf("claimed %d, want the command", n)
	}
	now.Replay, now.ReplayRetries = false, false
	if n := claim(now); n != 0 {
		t.Error("sent twice on one stream")
	}
	if n := claim(attach(s1, true)); n != 1 {
		t.Error("not sent again after a lost stream")
	}
	var lanes bool
	if err := d.Owner.QueryRow(ctx, `SELECT 'bot_lanes' = ANY (features) FROM hosts WHERE name = 'host-1'`).Scan(&lanes); err != nil || !lanes {
		t.Errorf("bot_lanes = %v (%v)", lanes, err)
	}
	if got, err := r.Command(ctx, c.ID); err != nil || got.Attempts != 2 {
		t.Errorf("command = %+v (%v)", got, err)
	}
}

// A run's branch handed over goes only to a host that reports it can: an older one is sent neither
// side of it, and no host is ever sent the push that an older server queued.
func TestHandoverCommandsWaitForAHostThatKnowsThem(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	const s1, s2 = "11111111-0000-4000-8000-000000000001", "11111111-0000-4000-8000-000000000002"
	attach := func(stream string, knows bool) ClaimOptions {
		t.Helper()
		if err := r.Attach(ctx, "host-1", stream, t1); err != nil {
			t.Fatal(err)
		}
		if err := r.RecordStream(ctx, hostclient.Report{Name: "host-1", CollectedAt: t1, StartRetryKeys: true, RunHandovers: knows}, t1, stream); err != nil {
			t.Fatal(err)
		}
		return ClaimOptions{StreamID: stream, Replay: true, RetryReady: true, ReplayRetries: true}
	}
	claim := func(o ClaimOptions) (kinds string) {
		t.Helper()
		got, err := r.Claim(ctx, "host-1", o, t1.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range got {
			kinds += c.Kind + " "
		}
		return kinds
	}
	old := attach(s1, false)
	queue := func(kind, args string, at time.Time) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, `INSERT INTO commands (host, kind, args, created_at, expires_at) VALUES ('host-1', $1, $2, $3, $4)`, kind, args, at, at.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	queue("devbox_push_branch", `{"runId":"r","workspaceId":"w","branch":"b"}`, t1)
	queue(hostclient.DevboxSaveBranchKind, `{"runId":"r","workspaceId":"w","branch":"b"}`, t1.Add(time.Millisecond))
	queue(hostclient.CreateWorkspaceKind, `{"cwd":"/w","worktree":true,"branch":"b","handover":{}}`, t1.Add(2*time.Millisecond))
	if got := claim(old); got != "" {
		t.Errorf("an older host was sent %s", got)
	}
	now := attach(s2, true)
	if got := claim(ClaimOptions{StreamID: s2, Replay: true}); got != "" {
		t.Errorf("sent before the stream reported: %s", got)
	}
	const both = "devbox_save_branch create_workspace "
	if got := claim(now); got != both {
		t.Errorf("claimed %q, want %q", got, both)
	}
	if got := claim(attach(s1, true)); got != both {
		t.Errorf("after a lost stream %q, want %q again", got, both)
	}
	if _, err := r.Enqueue(ctx, "host-1", hostclient.DevboxSaveBranchKind, json.RawMessage(`{"runId":"r","workspaceId":"w","branch":"b"}`), time.Hour, t1); err == nil {
		t.Error("the API queued a save: only devbox management may")
	}
}
