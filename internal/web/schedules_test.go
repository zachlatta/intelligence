package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A host client from before hosts.engine_schedules reports each schedule whole, with its runs. Only what
// the column keeps is stored, and the host's account reads it.
func TestStreamStoresAnOlderHostsSchedules(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	b := openStream(t, h, "host-1") // before the host's first report: schedules do not wait for it
	if err := b.conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"schedules","id":9,"schedules":{"collectedAt":"2026-11-08T12:00:00Z","schedules":[
		{"id":"sch-nightly","name":"Nightly","prompt":"Water the trees","status":"active","cron":"0 2 * * *","timezone":"America/New_York","target":"new-agent",
			"provider":"claude","cwd":"/w/orchard","model":"claude-opus-5-5","isolation":"worktree","archiveOnFinish":true,"maxRuns":3,"createdAt":"2026-11-06T12:00:00Z",
			"nextRunAt":"2026-11-09T02:00:00Z","lastRunAt":"2026-11-08T11:00:00Z","runsIncluded":true,"runs":[{"id":"run-1","status":"failed","startedAt":"2026-11-08T11:00:00Z","error":"The tap is dry"}]},
		{"id":"sch-ping","name":"","prompt":"Look","status":"paused","everyMs":1800000,"target":"agent","agentId":"a1","archiveOnFinish":false,"pausedAt":"2026-11-08T12:00:00Z","runsIncluded":false}]}}`)); err != nil {
		t.Fatal(err)
	}
	if ack, err := b.ReadFrame(t.Context()); err != nil || ack.Type != hostclient.AckFrame || ack.ID != 9 || ack.Error != "" {
		t.Fatalf("ack = %+v, %v", ack, err)
	}
	if ack := b.call(hostclient.Frame{Type: hostclient.SchedulesFrame}); ack.Error == "" {
		t.Error("an empty schedules frame was accepted")
	}
	active := q(`SELECT name, s->>'name', s->>'next_run_at' FROM hosts, jsonb_array_elements(engine_schedules) s WHERE s->>'status' = 'active'`)
	if code, r := sqlPost(t, h, active); code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != "host-1" || r.Rows[0][1] != "Nightly" || r.Rows[0][2] != "2026-11-09T02:00:00Z" {
		t.Errorf("active schedules: %d %+v", code, r)
	}
	if code, r := sqlPost(t, h, q(`SELECT count(*) FROM hosts, jsonb_array_elements(engine_schedules) s, jsonb_object_keys(s)`)); code != http.StatusOK || r.Rows[0][0] != float64(10) {
		t.Errorf("kept more than five fields of each: %d %+v", code, r)
	}
	ts := h.(*testServer)
	asBob := sessionFor(t, ts.store, extraAccountFor(t, ts, "bob"))
	if rec := call(t, h, http.MethodPost, "/api/sql", active, sameOriginFetch, asBob); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"rows":[]`) {
		t.Errorf("bob reads someone's schedules: %d %s", rec.Code, rec.Body)
	}
}

func TestSchedulesPageHasOnlyWorkflowSchedules(t *testing.T) {
	t.Parallel()
	h := reported(t)
	sendSchedules(t, h, hostclient.ScheduleReport{Schedules: []hostclient.Schedule{{ID: "sch-nightly", Name: "Nightly", Status: "active", Provider: "claude"}}})
	body := get(t, h, "/schedules", nil).Body.String()
	for _, want := range []string{`<main class="container page">`, `id="workflow-schedules"`, "No workflow schedules yet.", `src="/workflow_schedules.js"`} {
		if !strings.Contains(body, want) {
			t.Errorf("schedules page misses %q", want)
		}
	}
	for _, bad := range []string{"Nightly", "host-1", "data-kind"} {
		if strings.Contains(body, bad) {
			t.Errorf("schedules page has %q", bad)
		}
	}
	if !strings.Contains(get(t, h, "/hosts", nil).Body.String(), `href="/schedules"`) {
		t.Error("the top bar does not link the schedules page")
	}
	for _, path := range []string{"/hosts/host-1/schedules/sch-nightly", "/hosts/host-1/schedules/new", "/schedules.js"} {
		if rec := get(t, h, path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, rec.Code)
		}
	}
}

// A host's own schedule can only be stopped: recurring work is a workflow schedule.
func TestHostSchedulesCanOnlyBeStopped(t *testing.T) {
	t.Parallel()
	h := reported(t)
	for body, want := range map[string]int{
		`{"kind":"pause_schedule","args":{"scheduleId":"sch-nightly"}}`:                                                     http.StatusAccepted,
		`{"kind":"delete_schedule","args":{"scheduleId":"sch-nightly"}}`:                                                    http.StatusAccepted,
		`{"kind":"resume_schedule","args":{"scheduleId":"sch-nightly"}}`:                                                    http.StatusBadRequest,
		`{"kind":"run_schedule","args":{"scheduleId":"sch-nightly"}}`:                                                       http.StatusBadRequest,
		`{"kind":"update_schedule","args":{"scheduleId":"sch-nightly","prompt":"go"}}`:                                      http.StatusBadRequest,
		`{"kind":"create_schedule","args":{"prompt":"go","cron":"0 7 * * *","agent":{"provider":"claude","cwd":"/w/app"}}}`: http.StatusBadRequest,
	} {
		if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/commands", body, sameOriginFetch); rec.Code != want {
			t.Errorf("%s: %d %s, want %d", body, rec.Code, rec.Body, want)
		}
	}
}

func sendSchedules(t *testing.T, h http.Handler, rep hostclient.ScheduleReport) {
	t.Helper()
	b := openStream(t, h, "host-1")
	if ack := b.call(hostclient.Frame{Type: hostclient.SchedulesFrame, Schedules: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}
