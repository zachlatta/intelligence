package browsertest

import (
	"os"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

func TestOwnerReviewPagesBrowser(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider("sample")
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{"sample": fake}}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec, ProviderName: "sample"}
	h := newServer(t, d, func(c *web.Config) { c.DevboxReconciler = rec; c.DevboxDetector = det })
	t.Cleanup(det.Wait)
	srv := webtest.Serve(t, h)
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	for _, action := range []string{"deny", "approve"} {
		var id string
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO devbox_proposals(account_id,provider,spec_json,hourly_usd,trigger_reason,expires_at)
 VALUES ($1,'sample','{"provider":"sample","location":"North","productId":"River","hourlyUsd":0.18}',0.18,'Build the index',now()+interval '2 hours') RETURNING id::text`, h.Account.ID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		skipped, out, err := runner.Run(t.Context(), "testdata/review_pages.py", srv.URL, h.Cookie.Name, h.Cookie.Value, "/hosts", ".dbx-"+action, "/api/devbox/proposals/"+id+"/"+action)
		if skipped {
			t.Skip(out)
		}
		if err != nil {
			t.Fatalf("rental page %s: %s", action, out)
		}
	}
	var n int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE action IN ('devbox_proposal.approve','devbox_proposal.deny') AND result='done' AND actor_kind='browser' AND NOT summary ? 'via'`).Scan(&n); err != nil || n != 2 {
		t.Fatal("expected two web decisions")
	}
}
