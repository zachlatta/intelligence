package hostsweb

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// setArchived calls the API that archives host (or brings it back), wanting 204.
func setArchived(t *testing.T, h http.Handler, host string, on bool) {
	t.Helper()
	body := `{"archived":false}`
	if on {
		body = `{"archived":true}`
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/"+host+"/archived", body, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /api/hosts/%s/archived %s = %d %s", host, body, rec.Code, rec.Body)
	}
}

// TestArchivingAnOldHost: an old host is archived from Host monitoring (or the account page) and
// leaves Host monitoring, the machines page and the pickers, keeping its history and its key; it
// is listed under Archived hosts, where Unarchive brings it back. SQL reads it as archived.
func TestArchivingAnOldHost(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	sendReport(t, h, hostReport("host-2", "/w/app"))
	createWorkflow(t, h, workflow.Starting) // so the task composer shows
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute).Add(-time.Minute), 10, 0.2)

	if page := get(t, h, "/resources", nil).Body.String(); !strings.Contains(page, `id="host-1"`) || !strings.Contains(page, `data-archive-host="host-1"`) {
		t.Fatalf("Host monitoring should show host-1 with an Archive button")
	}
	if page := get(t, h, "/account", nil).Body.String(); !strings.Contains(page, `data-archive-host="host-1"`) {
		t.Fatalf("the account page should offer to archive host-1")
	}

	setArchived(t, h, "host-1", true)
	code, r := sqlPost(t, h, q("SELECT archived, archived_at IS NOT NULL, availability, available FROM host_status WHERE name = 'host-1'"))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != true || r.Rows[0][1] != true || r.Rows[0][2] != "archived" || r.Rows[0][3] != false {
		t.Fatalf("host_status after archiving = %d %+v", code, r)
	}
	if code, r := sqlPost(t, h, q("SELECT archived_at IS NOT NULL FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != true {
		t.Fatalf("hosts.archived_at = %d %+v", code, r)
	}
	if code, r := sqlPost(t, h, q("SELECT availability, available FROM host_current WHERE host = 'host-1'")); code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != "archived" || r.Rows[0][1] != false {
		t.Fatalf("host_current after archiving = %d %+v", code, r)
	}
	// its history stays
	if code, r := sqlPost(t, h, q("SELECT count(*) FROM host_minutes WHERE host = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != float64(1) {
		t.Fatalf("an archived host's minutes should stay: %d %+v", code, r)
	}

	page := get(t, h, "/resources", nil).Body.String()
	if strings.Contains(page, `id="host-1"`) {
		t.Errorf("Host monitoring should not chart an archived host")
	}
	if !strings.Contains(page, `id="archived"`) || !strings.Contains(page, `data-unarchive-host="host-1"`) {
		t.Errorf("Host monitoring should list host-1 under Archived hosts with Unarchive")
	}
	if !strings.Contains(page, `<script src="/hostresources.js" defer></script>`) {
		t.Errorf("Host monitoring should load its script for the Archive buttons")
	}
	page = get(t, h, "/hosts", nil).Body.String()
	if strings.Contains(page, `id="host-host-1"`) || !strings.Contains(page, `id="host-host-2"`) {
		t.Errorf("the machines page should leave out the archived host only")
	}
	if !strings.Contains(page, `href="/resources#archived"`) {
		t.Errorf("the machines page should say a host is archived, and link to where")
	}
	page = get(t, h, "/account", nil).Body.String()
	if !strings.Contains(page, `data-unarchive-host="host-1"`) || !strings.Contains(page, ">archived<") {
		t.Errorf("the account page should show host-1 archived, with Unarchive")
	}
	if page := get(t, h, "/workflows", nil).Body.String(); strings.Contains(page, `<option value="host-1"`) || !strings.Contains(page, `<option value="host-2"`) {
		t.Errorf("the task composer should not offer an archived host")
	}

	setArchived(t, h, "host-1", false)
	if code, r := sqlPost(t, h, q("SELECT archived, archived_at FROM host_status WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != false || r.Rows[0][1] != nil {
		t.Fatalf("host_status after unarchiving = %d %+v", code, r)
	}
	if page := get(t, h, "/resources", nil).Body.String(); !strings.Contains(page, `id="host-1"`) || strings.Contains(page, `data-unarchive-host`) {
		t.Errorf("Host monitoring should show host-1 again once unarchived")
	}

	// another account's host, or none: 404; a bad body: 400; a cross-site request: 403
	ownerExec(t, d, "INSERT INTO hosts (name, last_seen) VALUES ('elsewhere', now())")
	if rec := call(t, h, http.MethodPost, "/api/hosts/elsewhere/archived", `{"archived":true}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Errorf("another account's host = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/archived", `{}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Errorf("missing archived = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/archived", `{"archived":true,"other":1}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown field = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/archived", `{"archived":true}`, map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site = %d", rec.Code)
	}
}

// TestArchivingIsIdempotentAndKeepsTheFirstTime: archiving an archived host again keeps when it
// was first archived; it answers 204 both times.
func TestArchivingIsIdempotentAndKeepsTheFirstTime(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	setArchived(t, h, "host-1", true)
	ownerExec(t, d, "UPDATE hosts SET archived_at = '2026-01-02T03:04:05Z' WHERE name = 'host-1'")
	setArchived(t, h, "host-1", true)
	if code, r := sqlPost(t, h, q("SELECT archived_at = '2026-01-02T03:04:05Z' FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != true {
		t.Fatalf("archiving again should keep the first time: %d %+v", code, r)
	}
}

// TestAHostWithActiveRunsCannotBeArchived: archiving would hide the host its runs wait on, so it
// is refused (409, saying how many) until they finish or are cancelled.
func TestAHostWithActiveRunsCannotBeArchived(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute).Add(-time.Minute), 10, 0.2)
	run := startRun(t, h, fixedWorkflow(t, h), "Fix the login page")
	if s := runField(t, h, run, "status"); s == "failed" || s == "done" {
		t.Fatalf("run should be active, is %v", s)
	}
	rec := call(t, h, http.MethodPost, "/api/hosts/host-1/archived", `{"archived":true}`, sameOriginFetch)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "1 active run") {
		t.Fatalf("archiving a host with an active run = %d %s", rec.Code, rec.Body)
	}
	if code, r := sqlPost(t, h, q("SELECT archived_at IS NULL FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != true {
		t.Fatalf("a refused archive should change nothing: %d %+v", code, r)
	}
	// unarchiving is never refused
	if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/archived", `{"archived":false}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("unarchiving = %d %s", rec.Code, rec.Body)
	}
}

// TestAnArchivedHostTakesNoNewWork: a run for an archived host waits in the queue saying why (at
// immediate priority too), Start now refuses, and unarchiving lets
// the queue start it.
func TestAnArchivedHostTakesNoNewWork(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute).Add(-time.Minute), 10, 0.2)
	setArchived(t, h, "host-1", true)

	run := startRun(t, h, fixedWorkflow(t, h), "Fix the login page")
	if s := runField(t, h, run, "status"); s != "queued" {
		t.Fatalf("a run for an archived host should queue, is %v", s)
	}
	if reason := runField(t, h, run, "queue_reason").(string); !strings.Contains(reason, "host-1 is archived") {
		t.Errorf("reason = %q", reason)
	}
	immediate := workflow.Starting
	immediate.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	immediate.Priority = workflow.PriorityImmediate
	urgent := startRun(t, h, createWorkflow(t, h, immediate), "Urgent fix")
	if s := runField(t, h, urgent, "status"); s != "queued" {
		t.Fatalf("an immediate run for an archived host should queue too, is %v", s)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/start", `{}`, sameOriginFetch); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "archived") {
		t.Errorf("start now on an archived host = %d %s", rec.Code, rec.Body)
	}

	setArchived(t, h, "host-1", false)
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute), 10, 0.2)
	if s := runField(t, h, run, "status"); s == "queued" {
		t.Errorf("once unarchived, the queue should start the run: %v", s)
	}
}

// TestAnArchivedHostThatReportsAgainStaysArchived: archiving is a choice, not a state the host
// reports: an archived host that comes back keeps reporting (so its history is whole if it is
// unarchived) but stays archived and out of sight.
func TestAnArchivedHostThatReportsAgainStaysArchived(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	setArchived(t, h, "host-1", true)
	b := sendReport(t, h, wfReport())
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute), 10, 0.2)
	if got, ok := hostAvailability(t, h, "host-1"); got != "archived" || ok {
		t.Fatalf("an archived host that reports again = %s %v, want archived", got, ok)
	}
	if code, r := sqlPost(t, h, q("SELECT count(*) FROM host_minutes WHERE host = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != float64(1) {
		t.Fatalf("an archived host's new minutes should be kept: %d %+v", code, r)
	}
	if page := get(t, h, "/resources", nil).Body.String(); strings.Contains(page, `id="host-1"`) {
		t.Errorf("Host monitoring should still leave it out")
	}
}

// TestRemovingAnArchivedHost: Remove (DELETE /api/hosts/{host}) still deletes an archived host
// with all it reported, archive and all.
func TestRemovingAnArchivedHost(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	setArchived(t, h, "host-1", true)
	if rec := call(t, h, http.MethodDelete, "/api/hosts/host-1", ``, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("remove = %d %s", rec.Code, rec.Body)
	}
	if code, r := sqlPost(t, h, q("SELECT count(*) FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != float64(0) {
		t.Fatalf("removed host's row = %d %+v", code, r)
	}
}

// TestTheHostsCLIArchivesAHost: `intelligence hosts archive|unarchive <host>` on any enrolled host
// reaches the server with that host's key and archives (or brings back) the named host.
func TestTheHostsCLIArchivesAHost(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	sendReport(t, h, hostReport("host-2", "/w/app"))
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte(keyOf(t, h, "host-2")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile, "HOME": t.TempDir()}
	run := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		code := cli.HostsCLI(t.Context(), args, func(k string) string { return env[k] }, &out, &errOut, srv.Client())
		return code, out.String() + errOut.String()
	}
	if code, out := run("archive", "host-1"); code != 0 || !strings.Contains(out, "host-1 is archived") {
		t.Fatalf("archive = %d %q", code, out)
	}
	if code, r := sqlPost(t, h, q("SELECT archived FROM host_status WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != true {
		t.Fatalf("archived = %d %+v", code, r)
	}
	if code, out := run("unarchive", "host-1"); code != 0 || !strings.Contains(out, "host-1 is no longer archived") {
		t.Fatalf("unarchive = %d %q", code, out)
	}
	if code, r := sqlPost(t, h, q("SELECT archived FROM host_status WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != false {
		t.Fatalf("unarchived = %d %+v", code, r)
	}
	if code, out := run("archive", "nobody"); code == 0 || !strings.Contains(out, "no such host") {
		t.Errorf("unknown host = %d %q", code, out)
	}
	if code, _ := run("archive"); code != 2 {
		t.Errorf("no host = %d, want usage", code)
	}
	if code, _ := run("archive", "host-1", "extra"); code != 2 {
		t.Errorf("extra argument = %d, want usage", code)
	}
	// intermittent still works as before
	if code, out := run("intermittent", "host-1", "on"); code != 0 || !strings.Contains(out, "host-1 comes and goes") {
		t.Fatalf("intermittent on = %d %q", code, out)
	}
}

func TestSetHostRuntimeRoute(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())

	if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/runtime", `{"runtime":"both"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /api/hosts/host-1/runtime both = %d %s", rec.Code, rec.Body)
	}
	code, r := sqlPost(t, h, q("SELECT runtime FROM hosts WHERE name = 'host-1'"))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != "both" {
		t.Fatalf("hosts.runtime after set = %d %+v", code, r)
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/runtime", `{"runtime":"vm"}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid runtime = %d, want 400", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/elsewhere/runtime", `{"runtime":"both"}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown host = %d, want 404", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/runtime", `{"runtime":"paseo"}`, map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site = %d, want 403", rec.Code)
	}
}

// TestArchivedHostsDemo serves Host monitoring with throwaway hosts, one of them archived, for the
// What's New demo: ARCHIVED_HOSTS_DEMO=<dir> go test -run TestArchivedHostsDemo ./internal/web.
// It writes the URL and the session cookie to <dir>/demo.json and serves until <dir>/done exists
// (at most 10 minutes), so a browser can load the page and click Archive.
func TestArchivedHostsDemo(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("ARCHIVED_HOSTS_DEMO")
	if dir == "" {
		t.Skip("ARCHIVED_HOSTS_DEMO not set")
	}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	now := time.Now().UTC().Truncate(time.Minute)
	for i, name := range []string{"build-box", "spare-laptop", "old-server"} {
		b := sendReport(t, h, hostReport(name, "/w/app"))
		for m := 30; m >= 1; m-- {
			hostMinute(t, b, now.Add(-time.Duration(m)*time.Minute), float64(10+i*15+m%7), 0.2+0.15*float64(i))
		}
	}
	setArchived(t, h, "old-server", true)
	srv := serve(t, h)
	info := fmt.Sprintf(`{"url":%q,"cookie":%q,"value":%q}`, srv.URL, h.Cookie.Name, h.Cookie.Value)
	if err := os.WriteFile(filepath.Join(dir, "demo.json"), []byte(info), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "done")); err == nil {
			return
		}
		time.Sleep(time.Second)
	}
}
