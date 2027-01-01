package hostsweb

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// claudeOnly is a host catalog without the starting workflow's orchestrator (antigravity).
var claudeOnly = []hostclient.Provider{{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-6"}}}}

// withAntigravity is a host catalog that has the starting workflow's orchestrator model.
var withAntigravity = []hostclient.Provider{
	{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-6"}}},
	{Name: "antigravity", Available: true, Models: []hostclient.Model{{ID: "gemini-4-neon-medium"}}},
}

// catalogFleet is connected hosts on a fake clock, each reporting /w/app and its own provider
// catalog. Its workflow is the starting one (orchestrator antigravity) fixed on /w/app on host-a.
type catalogFleet struct {
	h        http.Handler
	d        dbtest.DB
	clock    *fakeClock
	streams  map[string]*rawHost
	catalogs map[string][]hostclient.Provider
	wf       string
}

func newCatalogFleet(t *testing.T, catalogs map[string][]hostclient.Provider) *catalogFleet {
	t.Helper()
	d := dbtest.New(t)
	clock := newClock(time.Now().UTC().Truncate(time.Minute))
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
	f := &catalogFleet{h: h, d: d, clock: clock, streams: map[string]*rawHost{}, catalogs: catalogs}
	for host := range catalogs {
		f.streams[host] = sendReport(t, h, f.report(host))
	}
	def := workflow.Starting
	def.Host = "host-a"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	f.wf = createWorkflow(t, h, def)
	return f
}

func (f *catalogFleet) report(host string) hostclient.Report {
	rep := hostReport(host, "/w/app")
	rep.Paseo.Providers = f.catalogs[host]
	return rep
}

// load sends host's report (its catalog as it is now) and newest minute, which is also a queue pass.
func (f *catalogFleet) load(t *testing.T, host string, cpu, mem float64) {
	t.Helper()
	b := f.streams[host]
	rep := f.report(host)
	if ack := b.Call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	hostMinute(t, b, f.clock.Now().Add(-time.Minute), cpu, mem)
}

// A run for host auto is placed only on a host whose catalog has the plan's orchestrator model.
// With none, it waits, saying which provider is missing.
func TestAutoPlacementNeedsThePlansProvider(t *testing.T) {
	t.Parallel()
	f := newCatalogFleet(t, map[string][]hostclient.Provider{"host-a": claudeOnly, "host-b": withAntigravity})
	f.load(t, "host-a", 1, 0.05) // idle, the workflow's own host, but without antigravity
	f.load(t, "host-b", 10, 0.2)

	code, run := startRunOn(t, f.h, f.wf, "Fix the login page", "auto")
	if code != http.StatusCreated {
		t.Fatalf("POST host auto = %d %s", code, run)
	}
	if host, _ := runHost(t, f.h, run); host != "host-b" {
		t.Fatalf("auto run on %s, want host-b (the only host with antigravity)", host)
	}
	if s := runField(t, f.h, run, "status"); s == "queued" {
		t.Fatalf("auto run queued on host-b: %v", runField(t, f.h, run, "queue_reason"))
	}

	// No host has antigravity now: the run waits, naming it.
	f.catalogs["host-b"] = claudeOnly
	f.load(t, "host-b", 10, 0.2)
	code, second := startRunOn(t, f.h, f.wf, "Fix the signup page", "auto")
	if code != http.StatusCreated {
		t.Fatalf("POST host auto = %d %s", code, second)
	}
	if s := runField(t, f.h, second, "status"); s != "queued" {
		t.Fatalf("auto run with no host for its model = %v, want queued", s)
	}
	f.load(t, "host-a", 1, 0.05)
	if reason, _ := runField(t, f.h, second, "queue_reason").(string); !strings.Contains(reason, "antigravity") {
		t.Fatalf("queue_reason = %q, want it to name the missing provider antigravity", reason)
	}

	// host-b reports antigravity again: the queue places the run there and starts it.
	f.catalogs["host-b"] = withAntigravity
	f.load(t, "host-b", 10, 0.2)
	if host, _ := runHost(t, f.h, second); host != "host-b" {
		t.Fatalf("auto run on %s once host-b had antigravity, want host-b", host)
	}
	if s := runField(t, f.h, second, "status"); s == "queued" {
		t.Fatalf("placed run still queued: %v", runField(t, f.h, second, "queue_reason"))
	}
}

// A run on a named host whose catalog lacks the plan's provider waits there, saying so, and starts
// once the host reports it.
func TestNamedHostRunWaitsForThePlansProvider(t *testing.T) {
	t.Parallel()
	f := newCatalogFleet(t, map[string][]hostclient.Provider{"host-a": claudeOnly})
	f.load(t, "host-a", 1, 0.05)

	code, run := startRunOn(t, f.h, f.wf, "Fix the login page", "host-a")
	if code != http.StatusCreated {
		t.Fatalf("POST host-a = %d %s", code, run)
	}
	if s := runField(t, f.h, run, "status"); s != "queued" {
		t.Fatalf("run on a host without antigravity = %v, want queued", s)
	}
	f.load(t, "host-a", 1, 0.05)
	reason, _ := runField(t, f.h, run, "queue_reason").(string)
	if !strings.Contains(reason, "antigravity") || !strings.Contains(reason, "host-a") {
		t.Fatalf("queue_reason = %q, want it to name host-a and the missing provider antigravity", reason)
	}
	if s := runField(t, f.h, run, "status"); s != "queued" {
		t.Fatalf("queue started a run on a host without its provider: %v", s)
	}

	f.catalogs["host-a"] = withAntigravity
	f.load(t, "host-a", 1, 0.05)
	if s := runField(t, f.h, run, "status"); s == "queued" {
		t.Fatalf("run still queued once host-a reported antigravity: %v", runField(t, f.h, run, "queue_reason"))
	}
	if c := f.streams["host-a"].Command(); c.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("host-a got %s, want the run's workspace", c.Kind)
	}
}

const providerDisabled = "agent.create.request: Provider 'antigravity' is disabled"

// A start that fails because the host's provider is disabled is not retried there. A run on a
// named host fails at once, saying why in one line.
func TestProviderDisabledStartErrorFailsANamedHostRunAtOnce(t *testing.T) {
	t.Parallel()
	f := newCatalogFleet(t, map[string][]hostclient.Provider{"host-a": withAntigravity})
	f.load(t, "host-a", 1, 0.05)
	run := startRun(t, f.h, f.wf, "Fix the login page")
	b := f.streams["host-a"]
	failCommand(t, b, b.Command(), providerDisabled)

	if s := runField(t, f.h, run, "status"); s != "failed" {
		t.Fatalf("run = %v, want failed at once (start_retry_at %v)", s, runField(t, f.h, run, "start_retry_at"))
	}
	reason, _ := runField(t, f.h, run, "error").(string)
	if !strings.Contains(reason, "antigravity") || strings.Contains(reason, "\n") || strings.Contains(reason, "Retry") {
		t.Fatalf("error = %q, want one line naming antigravity", reason)
	}
	if n := runField(t, f.h, run, "start_retries"); n != float64(0) {
		t.Fatalf("start_retries = %v, want 0", n)
	}
	f.clock.Add(time.Hour)
	f.load(t, "host-a", 1, 0.05)
	code, r := sqlPost(t, f.h, q(`SELECT count(*) FROM workflow_run_events WHERE run_id = '`+run+`' AND kind IN ('start_retry', 'start_retry_sent')`))
	if code != http.StatusOK || r.Rows[0][0] != float64(0) {
		t.Fatalf("retry events = %+v, want none", r)
	}

	// Until the host's daemon changes what it reports for antigravity, host-a takes no new run of it.
	second := startRun(t, f.h, f.wf, "Fix the signup page")
	if s := runField(t, f.h, second, "status"); s != "queued" {
		t.Fatalf("next run on host-a = %v, want queued (host-a refused antigravity)", s)
	}
	if reason, _ := runField(t, f.h, second, "queue_reason").(string); !strings.Contains(reason, "antigravity") {
		t.Fatalf("queue_reason = %q, want it to name antigravity", reason)
	}
	code, r = sqlPost(t, f.h, q(`SELECT name, jsonb_object_keys(state->'provider_refusals') FROM hosts`))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != "host-a" || r.Rows[0][1] != "antigravity" {
		t.Fatalf("provider_refusals = %+v", r)
	}
}

// A host's report holds the host's row and then locks its open runs. A refused provider is kept on that row too, so the
// start that it fails takes them in the same order: the two wait for each other, and neither is undone.
func TestProviderRefusalWaitsForAReportWithoutTheRun(t *testing.T) {
	t.Parallel()
	f := newCatalogFleet(t, map[string][]hostclient.Provider{"host-a": withAntigravity})
	f.load(t, "host-a", 1, 0.05)
	run := startRun(t, f.h, f.wf, "Fix the login page")
	b := f.streams["host-a"]
	start := b.Command()

	report, err := f.d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = report.Rollback(context.Background()) }()
	if _, err := report.Exec(t.Context(), `SELECT 1 FROM hosts WHERE name = 'host-a' FOR NO KEY UPDATE`); err != nil {
		t.Fatal(err)
	}
	refused := make(chan hostclient.Frame, 1)
	go func() {
		refused <- b.Call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: start.ID, Status: hostclient.CommandFailed, Error: providerDisabled}})
	}()
	waits := `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FROM hosts WHERE name = $1 FOR NO KEY UPDATE%'`
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var n int
		if err := f.d.Owner.QueryRow(t.Context(), waits).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the failed start does not wait for the report")
		}
	}
	if _, err := report.Exec(t.Context(), `SET LOCAL lock_timeout = '5s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := report.Exec(t.Context(), `SELECT 1 FROM workflow_runs WHERE host = 'host-a' AND finished_at IS NULL FOR KEY SHARE`); err != nil {
		t.Fatalf("the report could not lock the run: %v", err)
	}
	if err := report.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if ack := <-refused; ack.Error != "" {
		t.Fatal(ack.Error)
	}
	if s := runField(t, f.h, run, "status"); s != "failed" {
		t.Errorf("run = %v, want failed", s)
	}
}

// A run for host auto whose start fails because the provider is disabled on its host is re-placed
// on another host with the provider, with no retry on the first.
func TestProviderDisabledStartErrorRePlacesAnAutoRun(t *testing.T) {
	t.Parallel()
	f := newCatalogFleet(t, map[string][]hostclient.Provider{"host-a": withAntigravity, "host-b": withAntigravity})
	f.load(t, "host-a", 1, 0.05)
	f.load(t, "host-b", 1, 0.05)
	code, run := startRunOn(t, f.h, f.wf, "Fix the login page", "auto")
	if code != http.StatusCreated {
		t.Fatalf("POST host auto = %d %s", code, run)
	}
	if host, _ := runHost(t, f.h, run); host != "host-a" {
		t.Fatalf("auto run on %s, want host-a (the workflow's own)", host)
	}
	a := f.streams["host-a"]
	failCommand(t, a, a.Command(), providerDisabled)
	f.load(t, "host-b", 1, 0.05) // a queue pass

	if host, _ := runHost(t, f.h, run); host != "host-b" {
		t.Fatalf("run on %s after host-a refused antigravity, want re-placed on host-b", host)
	}
	if s := runField(t, f.h, run, "status"); s == "queued" || s == "failed" {
		t.Fatalf("re-placed run = %v (%v %v)", s, runField(t, f.h, run, "queue_reason"), runField(t, f.h, run, "error"))
	}
	if n := runField(t, f.h, run, "start_retries"); n != float64(0) {
		t.Fatalf("start_retries = %v, want 0", n)
	}
	if c := f.streams["host-b"].Command(); c.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("host-b got %s, want the run's workspace", c.Kind)
	}
	code, r := sqlPost(t, f.h, q(`SELECT count(*) FROM commands WHERE host = 'host-a' AND kind = 'create_workspace'`))
	if code != http.StatusOK || r.Rows[0][0] != float64(1) {
		t.Fatalf("host-a workspaces = %+v, want the one that failed and no retry", r)
	}
}

// With no other host for its provider, an auto run whose host refuses the provider fails at once.
func TestProviderDisabledStartErrorFailsAnAutoRunWithNowhereElse(t *testing.T) {
	t.Parallel()
	f := newCatalogFleet(t, map[string][]hostclient.Provider{"host-a": withAntigravity, "host-b": claudeOnly})
	f.load(t, "host-a", 1, 0.05)
	f.load(t, "host-b", 1, 0.05)
	code, run := startRunOn(t, f.h, f.wf, "Fix the login page", "auto")
	if code != http.StatusCreated {
		t.Fatalf("POST host auto = %d %s", code, run)
	}
	a := f.streams["host-a"]
	failCommand(t, a, a.Command(), "Provider 'antigravity' is not installed")
	if s := runField(t, f.h, run, "status"); s != "failed" {
		t.Fatalf("run = %v, want failed at once", s)
	}
	if reason, _ := runField(t, f.h, run, "error").(string); !strings.Contains(reason, "antigravity") || strings.Contains(reason, "\n") {
		t.Fatalf("error = %q, want one line naming antigravity", reason)
	}
}

// An auto run started by hand whose host refuses its provider is re-placed on a host that has it,
// and starts there by hand (ahead of that host's load), with no retry on the first.
func TestProviderDisabledStartErrorRePlacesAnAutoRunStartedByHand(t *testing.T) {
	t.Parallel()
	f := newCatalogFleet(t, map[string][]hostclient.Provider{"host-a": withAntigravity, "host-b": withAntigravity})
	f.load(t, "host-a", 97, 0.5) // full
	f.load(t, "host-b", 97, 0.5) // full
	code, run := startRunOn(t, f.h, f.wf, "Fix the login page", "auto")
	if code != http.StatusCreated {
		t.Fatalf("POST host auto = %d %s", code, run)
	}
	if s := runField(t, f.h, run, "status"); s != "queued" {
		t.Fatalf("auto run with no room = %v, want queued", s)
	}
	host, _ := runHost(t, f.h, run)
	other := map[string]string{"host-a": "host-b", "host-b": "host-a"}[host]
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+run+"/start", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("start now = %d %s", rec.Code, rec.Body)
	}
	b := f.streams[host]
	failCommand(t, b, b.Command(), providerDisabled)
	f.load(t, other, 97, 0.5) // a queue pass

	if got, _ := runHost(t, f.h, run); got != other {
		t.Fatalf("run started by hand on %s after %s refused antigravity, want re-placed on %s", got, host, other)
	}
	if s := runField(t, f.h, run, "status"); s == "queued" || s == "failed" {
		t.Fatalf("re-placed run = %v (%v %v)", s, runField(t, f.h, run, "queue_reason"), runField(t, f.h, run, "error"))
	}
	if c := f.streams[other].Command(); c.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("%s got %s, want the run's workspace", other, c.Kind)
	}
	code, r := sqlPost(t, f.h, q(`SELECT count(*) FROM commands WHERE host = '`+host+`' AND kind = 'create_workspace'`))
	if code != http.StatusOK || r.Rows[0][0] != float64(1) {
		t.Fatalf("%s workspaces = %+v, want the one that failed and no retry", host, r)
	}
}

// A host that has not reported its provider catalog yet (a fresh devbox) is not chosen for host
// auto, even as the workflow's own host, while another host reports the plan's provider.
func TestAutoPlacementSkipsAHostWithNoCatalog(t *testing.T) {
	t.Parallel()
	f := newCatalogFleet(t, map[string][]hostclient.Provider{"host-a": nil, "host-b": withAntigravity})
	f.load(t, "host-a", 1, 0.05)
	f.load(t, "host-b", 10, 0.2)
	code, run := startRunOn(t, f.h, f.wf, "Fix the login page", "auto")
	if code != http.StatusCreated {
		t.Fatalf("POST host auto = %d %s", code, run)
	}
	if host, _ := runHost(t, f.h, run); host != "host-b" {
		t.Fatalf("auto run on %s, want host-b (host-a has reported no providers)", host)
	}
	if s := runField(t, f.h, run, "status"); s == "queued" {
		t.Fatalf("auto run queued on host-b: %v", runField(t, f.h, run, "queue_reason"))
	}
}

// A run on a named host that has not reported its providers waits, saying so, and starts once the
// host reports the plan's provider.
func TestNamedHostRunWaitsForTheHostsCatalog(t *testing.T) {
	t.Parallel()
	f := newCatalogFleet(t, map[string][]hostclient.Provider{"host-a": nil})
	f.load(t, "host-a", 1, 0.05)
	code, run := startRunOn(t, f.h, f.wf, "Fix the login page", "host-a")
	if code != http.StatusCreated {
		t.Fatalf("POST host-a = %d %s", code, run)
	}
	f.load(t, "host-a", 1, 0.05)
	if s := runField(t, f.h, run, "status"); s != "queued" {
		t.Fatalf("run on a host with no catalog = %v, want queued", s)
	}
	reason, _ := runField(t, f.h, run, "queue_reason").(string)
	if !strings.Contains(reason, "host-a") || !strings.Contains(reason, "not reported its providers") || !strings.Contains(reason, "antigravity") {
		t.Fatalf("queue_reason = %q, want it to say host-a has not reported its providers and name antigravity", reason)
	}
	f.catalogs["host-a"] = withAntigravity
	f.load(t, "host-a", 1, 0.05)
	if s := runField(t, f.h, run, "status"); s == "queued" {
		t.Fatalf("run still queued once host-a reported antigravity: %v", runField(t, f.h, run, "queue_reason"))
	}
	if c := f.streams["host-a"].Command(); c.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("host-a got %s, want the run's workspace", c.Kind)
	}
}

// A burst devbox without the repositories an auto run's project finder chooses from is nowhere
// else either: the queue would never move the run there, so it fails with the reason.
func TestProviderDisabledStartErrorDoesNotQueueAFinderForABoxWithoutItsChoices(t *testing.T) {
	t.Parallel()
	f := newCatalogFleet(t, map[string][]hostclient.Provider{"host-a": withAntigravity, "host-b": withAntigravity})
	def := workflow.Starting
	def.Host = "host-a"
	def.Project = workflow.Project{Mode: workflow.ProjectMatch, Provider: "antigravity", Model: "gemini-4-neon-medium", Instructions: "Pick the repository."}
	wf := createWorkflow(t, f.h, def)
	f.load(t, "host-a", 1, 0.05)
	f.load(t, "host-b", 1, 0.05)
	for _, sql := range []string{
		`UPDATE hosts SET ephemeral = true WHERE name = 'host-b'`,
		`UPDATE hosts SET projects = projects || '[{"directory":"/w/other","name":"other","kind":"git"}]'::jsonb WHERE name = 'host-a'`,
	} {
		if _, err := f.d.Owner.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	code, run := startRunOn(t, f.h, wf, "Fix the login page", "auto")
	if code != http.StatusCreated {
		t.Fatalf("POST host auto = %d %s", code, run)
	}
	a := f.streams["host-a"]
	failCommand(t, a, a.Command(), providerDisabled)
	if s := runField(t, f.h, run, "status"); s != "failed" {
		t.Fatalf("run = %v (%v), want failed: no other host has its choices", s, runField(t, f.h, run, "queue_reason"))
	}
}
