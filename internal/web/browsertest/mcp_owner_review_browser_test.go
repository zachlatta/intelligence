package browsertest

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

func TestOwnerReviewBrowser(t *testing.T) {
	t.Parallel()
	srv := httptest.NewUnstartedServer(nil)
	base := "http://" + srv.Listener.Addr().String()
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider("sample")
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{"sample": fake}}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec, ProviderName: "sample"}
	h := newServer(t, d, func(c *web.Config) {
		c.Version = "test"
		c.PublicURL = base
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})
	t.Cleanup(det.Wait)
	srv.Config.Handler = webtest.Anon(h)
	srv.Start()
	t.Cleanup(srv.Close)

	_, key := webtest.MintMCP(t, h)
	access := webtest.SeedRunAccess(t, h, d)
	wf := webtest.Value[string](t, d, "SELECT workflow_id::text FROM workflow_runs WHERE id=$1", access.Live)
	asHost := map[string]string{"Authorization": "Bearer " + webtest.KeyOf(t, h, "host-1")}

	rental := func() string {
		t.Helper()
		return webtest.Value[string](t, d, `INSERT INTO devbox_proposals(account_id,provider,spec_json,hourly_usd,trigger_reason,repos,expires_at)
VALUES ($1,'sample','{"provider":"sample","location":"North","productId":"River","cpus":8,"ramGiB":32,"diskGB":600,"hourlyUsd":0.18}',0.18,'Build the index','[{"repo":"demo/library"}]',now()+interval '2 hours') RETURNING id::text`, h.Account.ID)
	}
	pendingInput := func() string {
		t.Helper()
		return webtest.Value[string](t, d, `INSERT INTO workflow_standing_inputs(account_id,text,repo,expires_at,created_by)
VALUES ($1,'Read the guide.' || E'\n' || 'Use the second example.','/w/library',now()+interval '4 hours','host:example:helper') RETURNING id::text`, h.Account.ID)
	}
	hostReview := func(name string) string {
		t.Helper()
		code, status, id := webtest.CreateSchedule(t, h, webtest.SameOriginFetch, `{"workflowId":"`+wf+`","name":"`+name+`","input":"Look.","every":"1h","host":"host-1"}`)
		if code != http.StatusCreated {
			t.Fatalf("create schedule = %d %s", code, status)
		}
		if r := webtest.Call(t, webtest.Anon(h), http.MethodPut, "/api/workflow-schedules/"+id, `{"host":"auto","why":"Choose a free machine"}`, asHost); r.Code != http.StatusNoContent {
			t.Fatalf("host update: %d %s", r.Code, r.Body)
		}
		return id
	}
	combined := func(name string) string {
		t.Helper()
		id := hostReview(name)
		if r := webtest.Call(t, webtest.Anon(h), http.MethodPut, "/api/workflow-schedules/"+id, `{"provider":"claude","model":"claude-opus-5-5"}`, asHost); r.Code != http.StatusNoContent {
			t.Fatalf("model update: %d %s", r.Code, r.Body)
		}
		return id
	}

	cases := []string{
		h.Cookie.Name, h.Cookie.Value, rental(), pendingInput(), hostReview("Lunch"), access.PDWApproval,
		"standing_input", pendingInput(), pendingInput(),
		"run_access", access.ProxyApproval, access.PDWApproval,
		"schedule", combined("News"), combined("Summary"),
		"devbox", rental(), rental(),
	}
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	skipped, out, err := runner.Run(t.Context(), filepath.Join("testdata", "owner_review.py"), append([]string{base, key}, cases...)...)
	if skipped {
		t.Skip(out)
	}
	if err != nil {
		t.Fatalf("review browser failed: %s", out)
	}
}
