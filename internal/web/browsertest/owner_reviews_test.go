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

func TestMoreOwnerReviewPagesBrowser(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d)
	f := webtest.SeedRunAccess(t, h, d)
	srv := webtest.Serve(t, h)
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	args := []string{srv.URL, h.Cookie.Name, h.Cookie.Value}
	for _, choice := range []struct{ input, access, approval, host string }{
		{"approve", "deny", f.ProxyApproval, "approve-host"},
		{"withdraw", "approve", f.PDWApproval, "keep-host"},
	} {
		var id, wf string
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_standing_inputs(account_id,text,expires_at,created_by)
 VALUES ($1,'Read the release notes',now()+interval '4 hours','helper') RETURNING id::text`, h.Account.ID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		args = append(args, "/workflows", `[data-`+choice.input+`-standing="`+id+`"]`, "/api/workflow-standing-inputs/"+id+"/"+choice.input)
		args = append(args, "/workflow-runs/"+f.Live, `#run-access [data-`+choice.access+`="`+choice.approval+`"]`, "/api/secret-approvals/"+choice.approval+"/"+choice.access)
		if err := d.Owner.QueryRow(t.Context(), "SELECT workflow_id::text FROM workflow_runs WHERE id=$1", f.Live).Scan(&wf); err != nil {
			t.Fatal(err)
		}
		code, _, sid := webtest.CreateSchedule(t, h, webtest.SameOriginFetch, `{"workflowId":"`+wf+`","name":"Read `+choice.input+`","input":"Summarize","every":"1h","host":"host-1","repo":"/w/app"}`)
		if code != 201 {
			t.Fatalf("create schedule %d", code)
		}
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_schedules SET pending_host=jsonb_build_object('host','auto','why','Use available capacity','by','helper','at',now()) WHERE id=$1`, sid); err != nil {
			t.Fatal(err)
		}
		args = append(args, "/schedules#machine-changes", `[data-ws-action="`+choice.host+`"][data-schedule="`+sid+`"]`, "/api/workflow-schedules/"+sid+"/"+choice.host)
	}
	skipped, out, err := runner.Run(t.Context(), "testdata/review_pages.py", args...)
	if skipped {
		t.Skip(out)
	}
	if err != nil {
		t.Fatalf("review pages: %s", out)
	}
	var n int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM approval_decisions WHERE surface='web' AND kind IN ('standing_input','run_access','schedule_host')`).Scan(&n); err != nil || n != 6 {
		t.Fatalf("expected six web decisions, got %d (%v)", n, err)
	}
}
