package secretbroker

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
)

// brokerMayAudit is what the release that drops secret_events gives the broker's role, and that is all.
const brokerMayAudit = `GRANT INSERT (account_id, at, action, result, actor_kind, actor_id, grant_id, object_kind, object_id, run_id, turn_id, host, data)
	ON audit TO intelligence_secret_broker; DROP TABLE secret_events`

// A running broker records what it does before its role may write audit, and goes on through the release that lets it and
// drops secret_events. Both ways leave the same rows.
func TestBrokerAuditsOnThroughTheRelease(t *testing.T) {
	t.Parallel()
	f := setup(t)
	record := func() string {
		t.Helper()
		var last int64
		if err := f.d.Owner.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM audit`).Scan(&last); err != nil {
			t.Fatal(err)
		}
		rt := root{AccountID: 1, ID: "90000000-0000-4000-8000-000000000001", Host: "host-a", ContainerID: "c1"}
		rt.Owner.RunID = f.run
		for _, e := range []event{
			{account: 1, kind: "mint", root: rt, derived: "90000000-0000-4000-8000-000000000002", name: "pdw", delivery: "proxy", detail: "PDW child"},
			{account: 1, kind: "deny", root: root{Host: "host-a"}, name: "acme/KEY", delivery: "proxy", detail: "not granted"},
			{account: 1, kind: "revoke", root: rt, derived: "90000000-0000-4000-8000-000000000002", delivery: "proxy", detail: "lease expired"},
			{account: 1, kind: "expose", root: root{}, name: "acme/KEY"},
		} {
			if err := f.b.audit(ctx, f.b.DB, e); err != nil {
				t.Fatal(err)
			}
		}
		var rows string
		if err := f.d.Owner.QueryRow(ctx, `SELECT string_agg((to_jsonb(a) - 'id' || jsonb_build_object('data', data - 'old_id'))::text, E'\n' ORDER BY id) FROM audit a WHERE id > $1`, last).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	bridged := record()
	if _, err := f.d.Owner.Exec(ctx, brokerMayAudit); err != nil {
		t.Fatal(err)
	}
	if direct := record(); direct != bridged {
		t.Errorf("the broker writes\n%s\nand what came over from secret_events is\n%s", direct, bridged)
	}

	// With that right its role is still the broker's and no more: it adds its own kind of row, and reads, changes and
	// removes none.
	if err := db.CheckSecretBrokerRole(ctx, f.b.DB); err != nil {
		t.Error(err)
	}
	for _, q := range []string{
		`INSERT INTO audit (account_id, action, actor_kind) VALUES (1, 'host.remove', 'server')`,
		`INSERT INTO audit (account_id, action, actor_kind) VALUES (1, 'secret.mint', 'browser')`,
		`INSERT INTO audit (account_id, action, actor_kind, dedupe_key) VALUES (1, 'secret.mint', 'server', 'x')`,
		`INSERT INTO audit (account_id, action, actor_kind, client) VALUES (1, 'secret.mint', 'server', '{}')`,
		`SELECT count(*) FROM audit`, `UPDATE audit SET host = 'x'`, `DELETE FROM audit`, `TRUNCATE audit`,
	} {
		if _, err := f.b.DB.Exec(ctx, q); err == nil {
			t.Errorf("the broker could %s", q)
		}
	}
}
