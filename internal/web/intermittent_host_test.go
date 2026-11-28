package web

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// markIntermittent calls the API that marks host-1 as a host that comes and goes (or not).
func markIntermittent(t *testing.T, h http.Handler, host string, on bool) {
	t.Helper()
	body := `{"intermittent":false}`
	if on {
		body = `{"intermittent":true}`
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/"+host+"/intermittent", body, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /api/hosts/%s/intermittent = %d %s", host, rec.Code, rec.Body)
	}
}

func ownerExec(t *testing.T, d dbtest.DB, sql string, args ...any) {
	t.Helper()
	if _, err := d.Owner.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// hostAvailability reads host's availability through the account's SQL API, as Grimm and
// workflows read it.
func hostAvailability(t *testing.T, h http.Handler, host string) (string, bool) {
	t.Helper()
	code, r := sqlPost(t, h, q("SELECT availability, available FROM host_status WHERE name = '"+host+"'"))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("host_status %s: %d %+v", host, code, r)
	}
	return r.Rows[0][0].(string), r.Rows[0][1].(bool)
}

// asleep ends host-1's stream, as a laptop that closes its lid: the server drops it once a ping
// goes unanswered.
func asleep(t *testing.T, d dbtest.DB, b *rawHost) {
	t.Helper()
	b.conn.Close(websocket.StatusGoingAway, "")
	ownerExec(t, d, "UPDATE hosts SET stream_id = NULL WHERE name = 'host-1'")
}

// settled moves host-1's return a minute and more into the past, as if it had been up since.
func settled(t *testing.T, d dbtest.DB) {
	t.Helper()
	ownerExec(t, d, "UPDATE hosts SET online_since = now() - interval '2 minutes' WHERE name = 'host-1'")
}

func TestMarkingAHostIntermittent(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	if page := get(t, h, "/account", nil).Body.String(); !strings.Contains(page, `data-intermittent-host="host-1"`) || strings.Contains(page, `data-intermittent-host="host-1" checked`) {
		t.Fatalf("the account page should offer to mark host-1 as one that comes and goes, unmarked")
	}
	markIntermittent(t, h, "host-1", true)
	code, r := sqlPost(t, h, q("SELECT intermittent FROM hosts WHERE name = 'host-1'"))
	if code != http.StatusOK || r.Rows[0][0] != true {
		t.Fatalf("intermittent = %d %+v", code, r)
	}
	if page := get(t, h, "/account", nil).Body.String(); !strings.Contains(page, `data-intermittent-host="host-1" checked`) {
		t.Errorf("the account page should show host-1 marked")
	}
	markIntermittent(t, h, "host-1", false)
	if code, r := sqlPost(t, h, q("SELECT intermittent FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != false {
		t.Fatalf("unmarked intermittent = %d %+v", code, r)
	}

	// another account's host, or none: 404; a bad body: 400; a cross-site request: 403
	ownerExec(t, d, "INSERT INTO hosts (name, last_seen) VALUES ('elsewhere', now())")
	if rec := call(t, h, http.MethodPost, "/api/hosts/elsewhere/intermittent", `{"intermittent":true}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Errorf("another account's host = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/intermittent", `{"intermittent":"yes"}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Errorf("bad body = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/intermittent", `{"intermittent":true,"other":1}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown field = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/intermittent", `{"intermittent":true}`, map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site = %d", rec.Code)
	}
}

// TestAnAwayIntermittentHostReadsUnavailableAndComesBack: the machines page, the account page,
// the task composer, Grimm's host picker and SQL all say an intermittent host that is asleep is
// away, not online, and that it is available again once it is back and reporting.
func TestAnAwayIntermittentHostReadsUnavailableAndComesBack(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	createWorkflow(t, h, workflow.Starting) // so the task composer shows
	markIntermittent(t, h, "host-1", true)
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute).Add(-time.Minute), 10, 0.2)
	settled(t, d)
	if got, ok := hostAvailability(t, h, "host-1"); got != "available" || !ok {
		t.Fatalf("up and reporting = %s %v", got, ok)
	}
	if page := get(t, h, "/hosts", nil).Body.String(); !strings.Contains(page, ">available<") || !strings.Contains(page, "comes and goes") {
		t.Errorf("the machines page should say host-1 is available, and that it comes and goes")
	}

	asleep(t, d, b)
	if got, ok := hostAvailability(t, h, "host-1"); got != "away" || ok {
		t.Fatalf("asleep = %s %v, want away", got, ok)
	}
	code, r := sqlPost(t, h, q("SELECT available, availability, fresh FROM host_current WHERE host = 'host-1'"))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != false || r.Rows[0][1] != "away" || r.Rows[0][2] != true {
		t.Fatalf("host_current while asleep, with a fresh minute from before = %d %+v", code, r)
	}
	if page := get(t, h, "/hosts", nil).Body.String(); !strings.Contains(page, ">away<") || strings.Contains(page, ">online<") {
		t.Errorf("the machines page should say host-1 is away")
	}
	if page := get(t, h, "/account", nil).Body.String(); !strings.Contains(page, ">away<") {
		t.Errorf("the account page should say host-1 is away")
	}
	if page := get(t, h, "/workflows", nil).Body.String(); !strings.Contains(page, `<option value="host-1" disabled>host-1 · away</option>`) {
		t.Errorf("the task composer should not offer host-1 while it is away")
	}
	if page := get(t, h, "/", nil).Body.String(); !strings.Contains(page, "host-1 (away)") {
		t.Errorf("Grimm's host picker should not offer host-1 while it is away")
	}

	// it wakes: returning until it has been up a minute, then available, by itself
	b = openStream(t, h, "host-1")
	if got, ok := hostAvailability(t, h, "host-1"); got != "returning" || ok {
		t.Fatalf("just woke = %s %v, want returning", got, ok)
	}
	settled(t, d)
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute), 10, 0.2)
	if got, ok := hostAvailability(t, h, "host-1"); got != "available" || !ok {
		t.Fatalf("back = %s %v, want available", got, ok)
	}
	if page := get(t, h, "/workflows", nil).Body.String(); !strings.Contains(page, `<option value="host-1">host-1</option>`) {
		t.Errorf("the task composer should offer host-1 again")
	}
}

// TestRunsWaitForAnAwayIntermittentHost: a run for an intermittent host that is asleep queues,
// saying why, even with a fresh minute from before it slept and even at immediate priority, and
// Start now refuses; when the host is back and reporting, the queue starts it by itself. An
// ordinary host in the same state starts it at once, as before.
func TestRunsWaitForAnAwayIntermittentHost(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	markIntermittent(t, h, "host-1", true)
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute).Add(-time.Minute), 10, 0.2)
	asleep(t, d, b)

	wf := fixedWorkflow(t, h)
	run := startRun(t, h, wf, "Fix the login page")
	if s := runField(t, h, run, "status"); s != "queued" {
		t.Fatalf("a run for an away host should queue, is %v", s)
	}
	reason := runField(t, h, run, "queue_reason").(string)
	if !strings.Contains(reason, "host-1 comes and goes and is away") {
		t.Errorf("reason = %q", reason)
	}
	immediate := workflow.Starting
	immediate.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	immediate.Priority = workflow.PriorityImmediate
	urgent := startRun(t, h, createWorkflow(t, h, immediate), "Urgent fix")
	if s := runField(t, h, urgent, "status"); s != "queued" {
		t.Fatalf("an immediate run for an away host should queue too, is %v", s)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/start", `{}`, sameOriginFetch); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "away") {
		t.Errorf("start now on an away host = %d %s", rec.Code, rec.Body)
	}
	if page := get(t, h, "/workflow-runs/"+run, nil).Body.String(); !strings.Contains(page, "comes and goes and is away") {
		t.Errorf("the run page should say it waits for host-1 to come back")
	}

	// it wakes, but has not settled: still waiting
	b = openStream(t, h, "host-1")
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute), 10, 0.2)
	if s := runField(t, h, run, "status"); s != "queued" {
		t.Fatalf("a run should wait while its host has only just come back: %v", s)
	}
	if reason := runField(t, h, run, "queue_reason").(string); !strings.Contains(reason, "just come back") {
		t.Errorf("reason while returning = %q", reason)
	}
	settled(t, d)
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute).Add(time.Minute), 10, 0.2)
	for _, id := range []string{urgent, run} {
		if s := runField(t, h, id, "status"); s == "queued" {
			t.Errorf("run %s should start once host-1 is back: %v", id, s)
		}
	}
	if c := b.command(); c.Kind != hostclient.CreateWorkspaceKind {
		t.Errorf("command = %s", c.Kind)
	}
}

// TestAnOrdinaryHostWithAFreshMinuteStartsRunsAsBefore: the same state on a host that is not
// marked intermittent: no stream but a fresh minute starts the run (its command waits for the
// host), as it did before intermittent hosts.
func TestAnOrdinaryHostWithAFreshMinuteStartsRunsAsBefore(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute).Add(-time.Minute), 10, 0.2)
	asleep(t, d, b)
	run := startRun(t, h, fixedWorkflow(t, h), "Fix the login page")
	if s := runField(t, h, run, "status"); s == "queued" {
		t.Fatalf("an ordinary host's run should not wait for availability: %v", s)
	}
}

// TestGrimmSeesAnAwayIntermittentHostAsUnavailable: Grimm reads a session's host as away through
// SQL (grimm_session_status, grimm_host_resources), refuses a new session on it, and takes one
// again once the host is back.
func TestGrimmSeesAnAwayIntermittentHostAsUnavailable(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	markIntermittent(t, h, "host-1", true)
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute).Add(-time.Minute), 10, 0.2)
	settled(t, d)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":2}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("a session on an available host = %d %s", rec.Code, rec.Body)
	}
	read := func() []any {
		t.Helper()
		code, r := sqlPost(t, h, q(`SELECT s.host_available, s.host_availability, r.host_available, r.host_availability, r.host_intermittent
			FROM grimm_session_status s JOIN grimm_host_resources r ON r.session_id = s.id`))
		if code != http.StatusOK || len(r.Rows) != 1 {
			t.Fatalf("grimm views: %d %+v", code, r)
		}
		return r.Rows[0]
	}
	if got := read(); got[0] != true || got[1] != "available" || got[2] != true || got[3] != "available" || got[4] != true {
		t.Fatalf("while up: %v", got)
	}
	asleep(t, d, b)
	if got := read(); got[0] != false || got[1] != "away" || got[2] != false || got[3] != "away" {
		t.Fatalf("while asleep: %v", got)
	}
	rec = call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":2}`, sameOriginFetch)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "away") {
		t.Fatalf("a session on an away host = %d %s", rec.Code, rec.Body)
	}
	b = openStream(t, h, "host-1")
	settled(t, d)
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute), 10, 0.2)
	if got := read(); got[0] != true || got[1] != "available" {
		t.Fatalf("back: %v", got)
	}
	if rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":2}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("a session once the host is back = %d %s", rec.Code, rec.Body)
	}
}

// TestAStartRetryWaitsForAnIntermittentHostToComeBack: a run whose start failed just before its
// intermittent host went to sleep keeps its retry, unspent, however long the host sleeps (an
// ordinary host that stays offline fails the run after RetryWaitLimit, as before), and sends it
// once the host is back and reporting.
func TestAStartRetryWaitsForAnIntermittentHostToComeBack(t *testing.T) {
	t.Parallel()
	for _, intermittent := range []bool{true, false} {
		t.Run(map[bool]string{true: "intermittent", false: "ordinary"}[intermittent], func(t *testing.T) {
			t.Parallel()
			// one clock for the server's own retry reconciliation and queue, and this test's engine
			d := dbtest.New(t)
			clock := &fakeClock{t: time.Now().UTC()}
			h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
			b := sendReport(t, h, wfReport())
			if intermittent {
				markIntermittent(t, h, "host-1", true)
				settled(t, d)
			}
			hostMinute(t, b, time.Now().UTC().Truncate(time.Minute).Add(-time.Minute), 10, 0.2)
			run := startRun(t, h, fixedWorkflow(t, h), "a run its host slept on")
			c := b.command()
			if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandFailed, Error: "daemon unavailable"}}); ack.Error != "" {
				t.Fatal(ack.Error)
			}
			asleep(t, d, b)
			var due time.Time
			if err := d.Owner.QueryRow(t.Context(), "SELECT start_retry_at FROM workflow_runs WHERE id=$1", run).Scan(&due); err != nil {
				t.Fatal(err)
			}
			// hours after the retry was due, the host still asleep
			at := due.Add(3 * time.Hour)
			clock.Add(at.Sub(clock.Now()))
			e := workflow.NewEngine(d.Owner, clock.Now)
			if err := e.RetryStarts(t.Context()); err != nil {
				t.Fatal(err)
			}
			r := readRun(t, h, run)
			if !intermittent {
				if r["status"] != "failed" || !strings.Contains(r["error"].(string), "was still offline") {
					t.Fatalf("an ordinary host offline past the wait limit should fail the run: %v %v", r["status"], r["error"])
				}
				return
			}
			if retries := runField(t, h, run, "start_retries"); r["status"] == "failed" || retries != float64(0) {
				t.Fatalf("a run on a sleeping intermittent host should keep waiting, unspent: %v %v (%v)", r["status"], retries, r["error"])
			}
			// it wakes, settles and reports, at the engine's clock: the retry goes
			ownerExec(t, d, "UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $1, online_since = $2 WHERE name = 'host-1'", at, at.Add(-2*time.Minute))
			ownerExec(t, d, `INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
				VALUES ('host-1', $1, 12, 8, 10, 1, 100 * 1024 * 1024 * 1024::bigint, 80 * 1024 * 1024 * 1024::bigint)`, at.Truncate(time.Minute).Add(-time.Minute))
			if err := e.RetryStarts(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			r = readRun(t, h, run)
			if retries := runField(t, h, run, "start_retries"); r["status"] == "failed" || retries != float64(1) {
				t.Fatalf("once back, the retry should be sent: %v retries %v (%v)", r["status"], retries, r["error"])
			}
		})
	}
}

// TestARunningRunSaysItIsPausedWhileItsIntermittentHostIsAway: a run going on a laptop that
// sleeps is not failed or alarmed: its page says it is paused there and carries on when the host
// is back; once back, the note is gone.
func TestARunningRunSaysItIsPausedWhileItsIntermittentHostIsAway(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	markIntermittent(t, h, "host-1", true)
	settled(t, d)
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute).Add(-time.Minute), 10, 0.2)
	run := startRun(t, h, fixedWorkflow(t, h), "a long task")
	ownerExec(t, d, "UPDATE workflow_runs SET status = 'running' WHERE id = $1", run)
	if page := get(t, h, "/workflow-runs/"+run, nil).Body.String(); strings.Contains(page, `id="host-away"`) {
		t.Fatalf("a run on an available host should not say it is paused")
	}
	asleep(t, d, b)
	page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	if !strings.Contains(page, `id="host-away"`) || !strings.Contains(page, "carries on by itself when host-1 is back") {
		t.Errorf("the run page should say the run is paused while host-1 is away")
	}
	if s := runField(t, h, run, "status"); s != "running" {
		t.Errorf("a sleeping host should not end its runs: %v", s)
	}
}

// TestMarkingAHostIntermittentWithAHostKey: an unattended agent marks a host with any of the
// account's host keys (as `intelligence hosts intermittent` does), no browser session needed.
// A key reaches only its own account's hosts; no key, a bad key or another kind of bearer is 401.
func TestMarkingAHostIntermittentWithAHostKey(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	sendReport(t, h, hostReport("host-2", "/w/app"))
	key := keyOf(t, h, "host-2")
	post := func(host, body string, hdr map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/hosts/"+host+"/intermittent", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		anon(h).ServeHTTP(rec, req)
		return rec
	}
	bearer := map[string]string{"Authorization": "Bearer " + key}
	// host-2's key marks host-1, another host of its account
	if rec := post("host-1", `{"intermittent":true}`, bearer); rec.Code != http.StatusNoContent {
		t.Fatalf("host key = %d %s", rec.Code, rec.Body)
	}
	if code, r := sqlPost(t, h, q("SELECT intermittent FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != true {
		t.Fatalf("intermittent = %d %+v", code, r)
	}
	if rec := post("host-1", `{"intermittent":false}`, bearer); rec.Code != http.StatusNoContent {
		t.Fatalf("host key unmark = %d %s", rec.Code, rec.Body)
	}
	if code, r := sqlPost(t, h, q("SELECT intermittent FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != false {
		t.Fatalf("unmarked = %d %+v", code, r)
	}
	ownerExec(t, d, "INSERT INTO hosts (name, last_seen) VALUES ('elsewhere', now())")
	if rec := post("elsewhere", `{"intermittent":true}`, bearer); rec.Code != http.StatusNotFound {
		t.Errorf("a host outside the key's account = %d", rec.Code)
	}
	if rec := post("host-1", `{"intermittent":true}`, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("no credentials = %d", rec.Code)
	}
	for _, bad := range []string{"not-a-key", "wfk_0123456789abcdef"} {
		if rec := post("host-1", `{"intermittent":true}`, map[string]string{"Authorization": "Bearer " + bad}); rec.Code != http.StatusUnauthorized {
			t.Errorf("bearer %q = %d", bad, rec.Code)
		}
	}
	if rec := post("host-1", `{"intermittent":"yes"}`, bearer); rec.Code != http.StatusBadRequest {
		t.Errorf("bad body with a host key = %d", rec.Code)
	}
	if code, r := sqlPost(t, h, q("SELECT count(*) FROM hosts WHERE intermittent")); code != http.StatusOK || r.Rows[0][0] != float64(0) {
		t.Errorf("a refused call marked a host: %+v", r)
	}
}

// TestTheHostsCLIMarksAHostIntermittent: `intelligence hosts intermittent <host> on|off` on any
// enrolled host reaches the server with that host's key and marks the named host.
func TestTheHostsCLIMarksAHostIntermittent(t *testing.T) {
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
		code := workflow.HostsCLI(t.Context(), args, func(k string) string { return env[k] }, &out, &errOut, srv.Client())
		return code, out.String() + errOut.String()
	}
	if code, out := run("intermittent", "host-1", "on"); code != 0 || !strings.Contains(out, "host-1 comes and goes") {
		t.Fatalf("on = %d %q", code, out)
	}
	if code, r := sqlPost(t, h, q("SELECT intermittent FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != true {
		t.Fatalf("intermittent = %d %+v", code, r)
	}
	if code, out := run("intermittent", "host-1", "off"); code != 0 || !strings.Contains(out, "host-1 is an ordinary host") {
		t.Fatalf("off = %d %q", code, out)
	}
	if code, out := run("intermittent", "nobody", "on"); code == 0 || !strings.Contains(out, "no such host") {
		t.Errorf("unknown host = %d %q", code, out)
	}
	if code, _ := run("intermittent", "host-1", "maybe"); code != 2 {
		t.Errorf("bad state = %d, want usage", code)
	}
	if code, _ := run("bogus"); code != 2 {
		t.Errorf("bad subcommand = %d, want usage", code)
	}
}
