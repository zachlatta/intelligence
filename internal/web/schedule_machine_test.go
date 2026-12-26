package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/schedule"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// machineFixture is an account with host-1 (what asks) and host-2, and a workflow for schedules.
type machineFixture struct {
	h      http.Handler
	d      dbtest.DB
	wf     string
	asHost map[string]string
}

func newMachineFixture(t *testing.T) *machineFixture {
	t.Helper()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	sendReport(t, h, hostReport("host-2", "/w/app"))
	return &machineFixture{h, d, scheduleWorkflow(t, h), map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}}
}

// approved is an approved hourly schedule on host-1.
func (f *machineFixture) approved(t *testing.T, name string) string {
	t.Helper()
	code, status, id := createSchedule(t, f.h, sameOriginFetch, `{"workflowId":"`+f.wf+`","name":"`+name+`","input":"Look.","every":"1h","host":"host-1"}`)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, status)
	}
	return id
}

func (f *machineFixture) ask(t *testing.T, id, body string) {
	t.Helper()
	if rec := call(t, anon(f.h), http.MethodPut, "/api/workflow-schedules/"+id, body, f.asHost); rec.Code != http.StatusNoContent {
		t.Fatalf("host update %s: %d %s", body, rec.Code, rec.Body)
	}
}

func (f *machineFixture) want(t *testing.T, when, id, want string) {
	t.Helper()
	got := oneRow(t, f.h, `SELECT status || ' ' || (next_fire_at IS NOT NULL) || ' on:' || host || ' asked:' || coalesce(pending_host->>'host', 'none')
		|| ' why:' || coalesce(pending_host->>'why', '') FROM workflow_schedule_status WHERE id = '`+id+`'`)[0]
	if got != want {
		t.Fatalf("%s: %q, want %q", when, got, want)
	}
}

func (f *machineFixture) version(t *testing.T, id string) string {
	t.Helper()
	s, err := schedule.Load(t.Context(), f.d.Owner, id)
	if err != nil {
		t.Fatal(err)
	}
	return s.HostChangeVersion()
}

func (f *machineFixture) decide(t *testing.T, id, action, version string, code int) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"version": version})
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-schedules/"+id+"/"+action, string(body), sameOriginFetch); rec.Code != code {
		t.Fatalf("%s = %d %s, want %d", action, rec.Code, rec.Body, code)
	}
}

// fire makes id's next slot due and ticks, and returns the host its run was started for and whether
// someone named it.
func (f *machineFixture) fire(t *testing.T, id string) (host string, named bool) {
	t.Helper()
	ownerExec(t, f.d, `UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE schedule_id = $1`, id)
	ownerExec(t, f.d, `UPDATE workflow_schedules SET next_fire_at = now() WHERE id = $1`, id)
	s := schedule.Service{DB: f.d.Owner, Engine: workflow.NewEngine(f.d.Owner, nil)}
	if err := s.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT r.host, r.host_named FROM workflow_schedule_firings f JOIN workflow_runs r ON r.id = f.run_id
		WHERE f.schedule_id = $1 AND f.outcome = 'started' ORDER BY f.id DESC LIMIT 1`, id).Scan(&host, &named); err != nil {
		t.Fatalf("the slot started no run: %v", err)
	}
	return host, named
}

// A host key's change of only a schedule's machine waits beside it, with why, while the schedule fires
// where it was approved to. Any other change stops it, as before.
func TestAMachineChangeWaitsWhileTheScheduleFires(t *testing.T) {
	t.Parallel()
	f := newMachineFixture(t)
	id := f.approved(t, "Hourly watch")
	for host, asked := range map[string]string{"": "", "auto": "auto", "host-2": "host-2"} {
		f.ask(t, id, `{"host":"`+host+`","why":"It needs no login"}`)
		f.want(t, "asked for "+host, id, "active true on:host-1 asked:"+asked+" why:It needs no login")
	}
	version := func() string { f.ask(t, id, `{"host":"","why":"It needs no login"}`); return f.version(t, id) }()
	if host, named := f.fire(t, id); host != "host-1" || !named {
		t.Fatalf("fired on %s (named %v) while its change waits, want host-1 as approved", host, named)
	}
	f.want(t, "fired", id, "active true on:host-1 asked: why:It needs no login")

	// Firing is no change: what was read before it is still what is approved, and no slot moves.
	next := oneRow(t, f.h, `SELECT next_fire_at FROM workflow_schedules WHERE id = '`+id+`'`)[0]
	f.decide(t, id, "approve-host", version, http.StatusNoContent)
	f.want(t, "approved", id, "active true on: asked:none why:")
	if now := oneRow(t, f.h, `SELECT next_fire_at FROM workflow_schedules WHERE id = '`+id+`'`)[0]; now != next {
		t.Errorf("approval moved the next slot from %v to %v", next, now)
	}
	if _, named := f.fire(t, id); named {
		t.Error("the run of a schedule set free is on a named machine")
	}

	// Asking for the machine it has ends the wait; a paused one waits paused.
	f.ask(t, id, `{"host":"host-2"}`)
	f.ask(t, id, `{"host":""}`)
	f.want(t, "asked for its own", id, "active true on: asked:none why:")
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-schedules/"+id+"/pause", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code, rec.Body)
	}
	f.ask(t, id, `{"host":"host-2"}`)
	f.decide(t, id, "approve-host", f.version(t, id), http.StatusNoContent)
	f.want(t, "approved while paused", id, "paused false on:host-2 asked:none why:")

	// The owner's own choice since ends the wait, but saving the rest of the form does not.
	other := f.approved(t, "Other watch")
	f.ask(t, other, `{"host":"auto"}`)
	put := func(body string) {
		t.Helper()
		if rec := call(t, f.h, http.MethodPut, "/api/workflow-schedules/"+other, body, sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	old := f.version(t, other)
	put(`{"host":"host-1","input":"Look twice."}`)
	f.want(t, "the owner changed its input", other, "active true on:host-1 asked:auto why:")
	f.decide(t, other, "approve-host", old, http.StatusPreconditionFailed)
	put(`{"host":"host-2"}`)
	f.want(t, "the owner chose", other, "active true on:host-2 asked:none why:")

	// A model change and a machine change wait on their own.
	f.ask(t, other, `{"provider":"claude","model":"claude-opus-5-5"}`)
	f.ask(t, other, `{"host":""}`)
	f.decide(t, other, "keep-host", f.version(t, other), http.StatusNoContent)
	if got := oneRow(t, f.h, `SELECT pending_model->>'model' FROM workflow_schedules WHERE id = '`+other+`'`)[0]; got != "claude-opus-5-5" {
		t.Errorf("model change after the machine's was turned down: %v", got)
	}

	// Another change with it, or after it, stops the schedule with all of it waiting.
	f.ask(t, other, `{"host":"auto"}`)
	f.ask(t, other, `{"input":"Look harder."}`)
	f.want(t, "another change after it", other, "pending_approval false on:auto asked:none why:")
	f.ask(t, other, `{"host":""}`)
	f.want(t, "a schedule not approved", other, "pending_approval false on: asked:none why:")

	for body, say := range map[string]string{
		`{"host":"nowhere"}`:                "not one of this account's hosts",
		`{"host":"","input":"x","why":"y"}`: "why goes with a change of only the host",
		`{"why":"y"}`:                       "why goes with a change of only the host",
		`{"host":"","why":"` + strings.Repeat("a", 301) + `"}`: "why: at most 300 characters",
	} {
		if rec := call(t, anon(f.h), http.MethodPut, "/api/workflow-schedules/"+id, body, f.asHost); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), say) {
			t.Errorf("%.60s = %d %s, want 400 %q", body, rec.Code, rec.Body, say)
		}
	}
}

// /schedules lists every waiting change in one list. Each is decided by the version shown: one changed
// since is refused with 412, and the others are as they were decided.
func TestMachineChangesAreDecidedFromOneList(t *testing.T) {
	t.Parallel()
	f := newMachineFixture(t)
	names := []string{"Morning check", "Noon check", "Night check", "Late check"}
	ids, versions := map[string]string{}, map[string]string{}
	for i, name := range names {
		ids[name] = f.approved(t, name)
		f.ask(t, ids[name], `{"host":"`+[]string{"", "auto", "host-2", ""}[i]+`","why":"Reason <`+name+`>"}`)
		versions[name] = f.version(t, ids[name])
	}
	f.approved(t, "Quiet check")
	page := get(t, f.h, "/schedules", nil).Body.String()
	_, list, ok := strings.Cut(page, `id="machine-changes"`)
	if !ok {
		t.Fatal("/schedules has no list of machine changes")
	}
	list, _, _ = strings.Cut(list, "</section>")
	for _, want := range []string{"Approve all 4", "Turn down all 4", "any host with room", "the machine with the most room", "host-2", "Reason &lt;Noon check&gt;"} {
		if !strings.Contains(list, want) {
			t.Errorf("the list lacks %q", want)
		}
	}
	for _, name := range names {
		if !strings.Contains(list, name) || strings.Count(list, `data-schedule="`+ids[name]+`" data-version="`+versions[name]+`"`) != 2 {
			t.Errorf("the list lacks %s with its version on both buttons", name)
		}
	}
	if strings.Contains(list, "Quiet check") {
		t.Error("the list has a schedule with nothing waiting")
	}
	if body := get(t, f.h, "/schedules/"+ids["Noon check"], nil).Body.String(); !strings.Contains(body, `data-ws-action="approve-host"`) || !strings.Contains(body, "Reason &lt;Noon check&gt;") {
		t.Error("the schedule's own page does not show its machine change")
	}

	// Approve all as listed, one asked again since: only that one is refused.
	f.ask(t, ids["Noon check"], `{"host":"host-2","why":"Another reason"}`)
	for _, name := range names[:3] {
		code := http.StatusNoContent
		if name == "Noon check" {
			code = http.StatusPreconditionFailed
		}
		f.decide(t, ids[name], "approve-host", versions[name], code)
	}
	f.want(t, "approved", ids["Morning check"], "active true on: asked:none why:")
	f.want(t, "stale", ids["Noon check"], "active true on:host-1 asked:host-2 why:Another reason")
	f.want(t, "approved", ids["Night check"], "active true on:host-2 asked:none why:")
	f.want(t, "not decided", ids["Late check"], "active true on:host-1 asked: why:Reason <Late check>")

	// Turn the rest down, the stale view refused again, and a decision given twice.
	f.decide(t, ids["Noon check"], "keep-host", versions["Noon check"], http.StatusPreconditionFailed)
	f.decide(t, ids["Noon check"], "keep-host", f.version(t, ids["Noon check"]), http.StatusNoContent)
	f.decide(t, ids["Late check"], "keep-host", versions["Late check"], http.StatusNoContent)
	f.decide(t, ids["Late check"], "approve-host", versions["Late check"], http.StatusPreconditionFailed)
	f.decide(t, ids["Late check"], "approve-host", "", http.StatusBadRequest)
	for _, name := range []string{"Noon check", "Late check"} {
		f.want(t, "turned down", ids[name], "active true on:host-1 asked:none why:")
	}
	if strings.Contains(get(t, f.h, "/schedules", nil).Body.String(), `id="machine-changes"`) {
		t.Error("the list stays with nothing waiting")
	}
	got := oneRow(t, f.h, `SELECT string_agg(action || ' ' || n, ', ' ORDER BY action) FROM (SELECT action, count(*) n FROM audit_events WHERE action LIKE 'workflow_schedule.%_host' AND result = 'done' GROUP BY action) x`)[0]
	if got != "workflow_schedule.approve_host 2, workflow_schedule.ask_host 5, workflow_schedule.keep_host 2" {
		t.Errorf("audit: %v", got)
	}
}

// Only the signed-in owner decides: not a host's key, an agent's token, someone signed out, another
// site's page or another account, which sees nothing of it either.
func TestOnlyTheOwnerDecidesAMachineChange(t *testing.T) {
	t.Parallel()
	f := newMachineFixture(t)
	id := f.approved(t, "Hourly watch")
	f.ask(t, id, `{"host":"","why":"It needs no login"}`)
	body := `{"version":"` + f.version(t, id) + `"}`
	_, token := issueAgentTokenGranting(t, f.h, keyOf(t, f.h, "host-1"), `{"scope":"workflow","scopeValue":"`+f.wf+`","actions":["launch"]}`, `{"actions":["launch"]}`)
	bob := sessionFor(t, f.h.(*testServer).store, extraAccountFor(t, f.h, "bob"))
	for _, action := range []string{"approve-host", "keep-host"} {
		path := "/api/workflow-schedules/" + id + "/" + action
		both := map[string]string{"Sec-Fetch-Site": "same-origin", "Authorization": f.asHost["Authorization"]}
		for who, tc := range map[string]struct {
			h      http.Handler
			header map[string]string
			cookie []*http.Cookie
			code   int
		}{
			"a host key":                    {anon(f.h), f.asHost, nil, http.StatusForbidden},
			"a host key beside the session": {f.h, both, nil, http.StatusForbidden},
			"an agent token":                {anon(f.h), tokenJSON(token), nil, http.StatusForbidden},
			"signed out":                    {anon(f.h), sameOriginFetch, nil, http.StatusUnauthorized},
			"another site":                  {f.h, map[string]string{"Sec-Fetch-Site": "cross-site"}, nil, http.StatusForbidden},
			"another account":               {anon(f.h), sameOriginFetch, []*http.Cookie{bob}, http.StatusNotFound},
		} {
			if rec := call(t, tc.h, http.MethodPost, path, body, tc.header, tc.cookie...); rec.Code != tc.code {
				t.Errorf("%s by %s = %d %s, want %d", action, who, rec.Code, rec.Body, tc.code)
			}
		}
	}
	// Nor does an approval of the schedule itself, with a key or as the chat's panel gives it.
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-schedules/"+id+"/approve", `{"version":"`+func() string {
		s, err := schedule.Load(t.Context(), f.d.Owner, id)
		if err != nil {
			t.Fatal(err)
		}
		return s.Version()
	}()+`"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code, rec.Body)
	}
	f.want(t, "not decided", id, "active true on:host-1 asked: why:It needs no login")
	if page := call(t, anon(f.h), http.MethodGet, "/schedules", "", nil, bob).Body.String(); strings.Contains(page, "Hourly watch") || strings.Contains(page, "machine-changes") {
		t.Error("another account sees the change")
	}
	rec := call(t, anon(f.h), http.MethodPost, "/api/sql", `{"query":"SELECT count(*) FROM workflow_schedules WHERE pending_host IS NOT NULL"}`, sameOriginFetch, bob)
	if rec.Code != http.StatusOK || !strings.Contains(strings.ReplaceAll(rec.Body.String(), " ", ""), `"rows":[[0]]`) {
		t.Errorf("another account's SQL: %d %s", rec.Code, rec.Body)
	}
}
