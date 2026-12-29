package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/signoff"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// A V2 workflow names its sign-off policy (none, risk or always; empty is risk). A V1 workflow
// cannot: its sign-off steps stay as they are.
func TestDefinitionSignoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		runtime, signoff, want, err string
	}{
		{RuntimeV2, "", signoff.PolicyRisk, ""},
		{RuntimeV2, signoff.PolicyNone, signoff.PolicyNone, ""},
		{RuntimeV2, signoff.PolicyRisk, signoff.PolicyRisk, ""},
		{RuntimeV2, signoff.PolicyAlways, signoff.PolicyAlways, ""},
		{RuntimeV2, "sometimes", "", `signoff "sometimes"`},
		{"", "", "", ""},
		{RuntimeV1, signoff.PolicyRisk, "", "a sign-off policy needs the V2 runtime"},
		{"", signoff.PolicyNone, "", "a sign-off policy needs the V2 runtime"},
	} {
		d := Starting
		d.Host = "host-1"
		d.Runtime = tc.runtime
		d.Signoff = tc.signoff
		err := d.Validate()
		if tc.err == "" {
			if err != nil {
				t.Errorf("%s/%q: %v", tc.runtime, tc.signoff, err)
			}
			if got := d.SignoffPolicy(); got != tc.want {
				t.Errorf("%s/%q: policy %q, want %q", tc.runtime, tc.signoff, got, tc.want)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s/%q: error %v, want %q", tc.runtime, tc.signoff, err, tc.err)
		}
	}
}

func TestSetupChangeKeepsOtherReviewReasons(t *testing.T) {
	t.Parallel()
	change := &signoff.Diff{
		Files:       []signoff.File{{Path: runner.EnvironmentFile, Status: "M"}},
		Environment: &signoff.EnvironmentChange{State: signoff.EnvironmentChanged},
	}
	d := signoff.Decide(t.Context(), signoff.PolicyRisk, false, change, signoff.ContentClassifier{})
	got := setupNeedsPerson(d, change)
	if !got.Human || len(got.Reasons) != 2 || !strings.HasPrefix(got.Reasons[0], "visibility:") ||
		!strings.HasPrefix(got.Reasons[1], "setup: the commits change "+runner.EnvironmentFile) {
		t.Errorf("want both visibility and setup reasons, got %+v", got)
	}
	got = setupNeedsPerson(signoff.Decision{Reasons: []string{"no changes to land"}}, change)
	if !got.Human || len(got.Reasons) != 1 || !strings.HasPrefix(got.Reasons[0], "setup:") {
		t.Errorf("want the setup reason alone when it requires review, got %+v", got)
	}
}

func TestSendSignoffDigestsShardsLockPerAccount(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Second)

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1'), (2, 'bo', 'x', 'role_2')`)
	var wf1, wf2 string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'W1', 1, $1, $1) RETURNING id::text`, now).Scan(&wf1); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (2, 'W2', 1, $1, $1) RETURNING id::text`, now).Scan(&wf2); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
		VALUES ($1, 1, 1, '{"runtime":"v2","steps":[{"id":"sign","kind":"signoff"}]}', $2),
		       ($3, 2, 1, '{"runtime":"v2","steps":[{"id":"sign","kind":"signoff"}]}', $2)`, wf1, now, wf2)

	addParked := func(account int64, wf, title string) string {
		t.Helper()
		var runID string
		if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, step, runtime, created_at, updated_at)
			VALUES ($1, $2, 1, 'host-1', $3, 'in', 'parked_signoff', 0, 'container', $4, $4) RETURNING id::text`, account, wf, title, now).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		return runID
	}

	addParked(2, wf2, "acct2-signoff")

	// Hold the legacy global 'signoff_digests' lock AND account 1's sharded lock.
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('signoff_digests'))`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('signoff_digests:' || $1::bigint, 0))`, int64(1)); err != nil {
		t.Fatal(err)
	}

	e := NewEngine(d.Owner, func() time.Time { return now })
	e.Push = &webpush.Store{DB: d.Owner, Now: func() time.Time { return now }}

	// Account 2 MUST succeed without blocking on global or account 1 lock.
	shortCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := e.SendSignoffDigests(shortCtx); err != nil {
		t.Fatalf("SendSignoffDigests for account 2 blocked by global or account 1 lock: %v", err)
	}
	var count int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM signoff_digests WHERE account_id = 2`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected 1 signoff digest for account 2, got %d (%v)", count, err)
	}

	// Account 1 MUST serialize behind account 1's shard lock.
	addParked(1, wf1, "acct1-signoff")
	waitCtx, waitCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer waitCancel()
	if err := e.SendSignoffDigests(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected account 1 SendSignoffDigests to wait on its shard lock, got: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.SendSignoffDigests(ctx); err != nil {
		t.Fatalf("SendSignoffDigests after unlock: %v", err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM signoff_digests WHERE account_id = 1`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected 1 signoff digest for account 1 after unlock, got %d (%v)", count, err)
	}
}
