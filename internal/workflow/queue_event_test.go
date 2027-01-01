package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestRunQueueWakesOnFleetChanges(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Second)

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1')`)
	exec(`INSERT INTO hosts (name, last_seen, stream_id, online_since, connected, features)
		VALUES ('host-1', $1, gen_random_uuid(), $1, true, '{start_retry_keys}')`, now)
	exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-1', 1, 'k-h1', $1)`, now)
	var wf string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'W', 1, $1, $1) RETURNING id::text`, now).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
		VALUES ($1, 1, 1, '{"host":"host-1","steps":[{"id":"work","title":"Work","instructions":"go","provider":"claude","model":"sonnet"}]}', $2)`, wf, now)

	ch := fleet.NewChanges(d.Owner)
	go ch.Run(ctx)
	ch.Ready(ctx)

	e := NewEngine(d.Owner, func() time.Time { return now })
	e.Changes = ch

	done := make(chan struct{})
	go func() {
		defer close(done)
		e.RunQueue(ctx, time.Hour)
	}()
	defer func() { cancel(); <-done }()

	time.Sleep(50 * time.Millisecond)

	// Insert a queued run whose host is connected with room, then notify via fleet.Changes.
	var runID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, created_at, updated_at)
		VALUES (1, $1, 1, 'host-1', 'queued-run', 'in', 'queued', 'paseo', $2, $2) RETURNING id::text`, wf, now).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	exec(fleet.NotifySQL, fleet.QueueTopic())

	deadline := time.Now().Add(30 * time.Second) // its own look is an hour away
	for {
		var status, reason string
		if err := d.Owner.QueryRow(ctx, `SELECT status, queue_reason FROM workflow_runs WHERE id = $1`, runID).Scan(&status, &reason); err == nil {
			// Either started/dequeued or got an updated queue_reason from StartQueued running immediately.
			if status != Queued || reason != "" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("RunQueue did not wake promptly on fleet.Changes notification")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestRunInterruptionRecoveryWakesOnFleetChanges(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Second)

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1')`)
	exec(`INSERT INTO hosts (name, last_seen, stream_id, online_since, connected) VALUES ('host-1', $1, gen_random_uuid(), $1, true)`, now)
	exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-1', 1, 'k-h1', $1)`, now)

	ch := fleet.NewChanges(d.Owner)
	go ch.Run(ctx)
	ch.Ready(ctx)

	e := NewEngine(d.Owner, func() time.Time { return now })
	e.Changes = ch

	done := make(chan struct{})
	go func() {
		defer close(done)
		e.RunInterruptionRecovery(ctx)
	}()
	defer func() { cancel(); <-done }()

	// Wait past initial pass so only fleet.Changes can wake recovery before the fallback tick.
	time.Sleep(100 * time.Millisecond)

	// Insert an interruption whose agent does not exist -> RecoverInterruptions settles it to 'gone'.
	exec(`INSERT INTO agent_interruptions (host, agent_id, seq, at, detected_at, provider, model, title, message, reason, status)
		VALUES ('host-1', 'gone-agent', 1, $1, $1, 'claude', 'sonnet', 't', 'auth failed', 'login_expired', 'waiting')`, now)
	exec(fleet.NotifySQL, fleet.InterruptionsTopic())

	deadline := time.Now().Add(30 * time.Second)
	for {
		var status string
		if err := d.Owner.QueryRow(ctx, `SELECT status FROM agent_interruptions WHERE host = 'host-1' AND agent_id = 'gone-agent' AND seq = 1`).Scan(&status); err == nil && status == "gone" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("RunInterruptionRecovery did not wake promptly on fleet.Changes notification")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestRunStartRetriesWakesOnFleetChanges(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Second)

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1')`)
	exec(`INSERT INTO hosts (name, last_seen, stream_id, online_since, connected, features)
		VALUES ('host-1', $1, gen_random_uuid(), $1, true, '{start_retry_keys}')`, now)
	exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-1', 1, 'k-h1', $1)`, now)
	var wf string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'W', 1, $1, $1) RETURNING id::text`, now).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
		VALUES ($1, 1, 1, '{"host":"host-1","steps":[{"id":"work","title":"Work","instructions":"go","provider":"claude","model":"sonnet"}]}', $2)`, wf, now)

	ch := fleet.NewChanges(d.Owner)
	go ch.Run(ctx)
	ch.Ready(ctx)

	e := NewEngine(d.Owner, func() time.Time { return now })
	e.Changes = ch

	done := make(chan struct{})
	go func() {
		defer close(done)
		e.RunStartRetries(ctx)
	}()
	defer func() { cancel(); <-done }()

	// Wait past initial pass so only fleet.Changes can wake retries before the fallback tick.
	time.Sleep(100 * time.Millisecond)

	var cmdID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO commands (host, kind, args, status, error, created_at, expires_at)
		VALUES ('host-1', $1, '{}', 'failed', 'boom', $2, $3) RETURNING id::text`,
		hostclient.CreateWorkspaceKind, now, now.Add(time.Minute)).Scan(&cmdID); err != nil {
		t.Fatal(err)
	}
	var runID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, pending_command, created_at, updated_at)
		VALUES (1, $1, 1, 'host-1', 'retry-run', 'in', 'starting', 'paseo', $2, $3, $3) RETURNING id::text`, wf, cmdID, now).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	exec(fleet.NotifySQL, fleet.CommandTopic(cmdID))

	deadline := time.Now().Add(30 * time.Second)
	for {
		var retryAt *time.Time
		if err := d.Owner.QueryRow(ctx, `SELECT start_retry_at FROM workflow_runs WHERE id = $1`, runID).Scan(&retryAt); err == nil && retryAt != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("RunStartRetries did not wake promptly on fleet.Changes notification")
		}
		time.Sleep(25 * time.Millisecond)
	}
}
