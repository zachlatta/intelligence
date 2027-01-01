package v2web

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/scheduler"
)

func TestSavedSetupReasonWithoutHostFinish(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"gateway", "expired", "yielded", "superseded"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			g, run, post := setupStatusRun(t)
			ctx := t.Context()
			exec := func(sql string) {
				t.Helper()
				if _, err := g.d.Owner.Exec(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			want := "a run needed the room"
			switch outcome {
			case "gateway":
				// Fail only the host gateway insert, after the build booking committed.
				exec(`ALTER TABLE derived_credentials ADD CONSTRAINT refuse_host_gateway
					CHECK (run_credential_id IS NOT NULL) NOT VALID`)
				post("setup-builds", "", http.StatusInternalServerError)
				want = "no gateway token"
			case "expired":
				post("setup-builds", "", http.StatusOK)
				exec(`UPDATE containers SET expires_at = now() - interval '1 minute' WHERE kind = 'build'`)
				g.pass()
				want = "the host stopped making it"
			case "yielded", "superseded":
				post("setup-builds", "", http.StatusOK)
				if outcome == "superseded" {
					post("setup-status", "disk", http.StatusOK)
					want = "short of disk space"
				}
				if err := pgx.BeginFunc(ctx, g.d.Owner, func(tx pgx.Tx) error {
					return scheduler.YieldBuild(ctx, tx, "host-a", time.Now())
				}); err != nil {
					t.Fatal(err)
				}
			}
			if g.count(`SELECT count(*) FROM containers WHERE kind = 'build' AND run_id = $1 AND finished_at IS NOT NULL`, run) != 1 {
				t.Fatal("the booking did not finish")
			}
			sql := "SELECT setup_build_reason FROM run_environments WHERE setup_build_id IS NULL AND run_id = '" + run + "'"
			rows := call(t, g.h, http.MethodPost, "/api/sql", q(sql), sameOriginFetch)
			if rows.Code != http.StatusOK || !strings.Contains(rows.Body.String(), want) || !strings.Contains(g.page(run), want) {
				t.Fatalf("without host finish, want %q in SQL and on page, got %s", want, rows.Body)
			}
		})
	}
}
