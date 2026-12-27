package webtest

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

// TestJoinHostFastMatchesEnrollment checks that Fixture.HostKey's single-transaction fast path
// writes the same host_keys state, empty host_enrollments, and audit_log actions/summaries as
// JoinHost's full Enroll + Claim + Collect flow.
func TestJoinHostFastMatchesEnrollment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	d1 := dbtest.New(t)
	f1 := FixtureFor(t, d1)
	k1 := JoinHost(t, f1.Store, f1.Account, "host-a")
	if ok, err := f1.Store.HostKey(ctx, "host-a", k1); err != nil || !ok {
		t.Fatalf("JoinHost key rejected: ok=%v err=%v", ok, err)
	}

	d2 := dbtest.New(t)
	f2 := FixtureFor(t, d2)
	k2 := f2.HostKey(t, "host-a")
	if ok, err := f2.Store.HostKey(ctx, "host-a", k2); err != nil || !ok {
		t.Fatalf("HostKey fast key rejected: ok=%v err=%v", ok, err)
	}

	snapshot := func(d dbtest.DB) []string {
		t.Helper()
		rows, err := d.Owner.Query(ctx, `
			SELECT 'enroll:' || count(*)::text FROM host_enrollments
			UNION ALL
			SELECT 'key:' || host || ':' || account_id::text FROM host_keys ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		arows, err := d.Owner.Query(ctx, `
			SELECT action || '|' || actor_kind || '|' || actor_id || '|' || object_type || '|' || object_id || '|' || summary::text
			FROM audit_events WHERE action IN ('host.claim', 'host_key.create', 'host_key.replace') ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		aud, err := pgx.CollectRows(arows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return append(out, aud...)
	}

	got1, got2 := snapshot(d1), snapshot(d2)
	if len(got1) != len(got2) {
		t.Fatalf("mismatch:\nJoinHost: %v\nHostKey:  %v", got1, got2)
	}
	for i := range got1 {
		if got1[i] != got2[i] {
			t.Errorf("row %d: JoinHost=%q HostKey=%q", i, got1[i], got2[i])
		}
	}
}
