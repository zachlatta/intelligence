package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

var scheduleActions = []string{"pause", "resume", "run", "delete"}

func actionFixture(t *testing.T, action string) *groupFixture {
	t.Helper()
	f := newGroupFixture(t, "schedule")
	if action == "resume" {
		if r := call(t, f.h, "POST", "/api/workflow-schedules/"+f.ids[0]+"/pause", "{}", sameOriginFetch); r.Code != 204 {
			t.Fatal(r.Body)
		}
	}
	return f
}

func (f *groupFixture) actionRequest(action string) map[string]any {
	return map[string]any{"operation": "schedule_" + action, "scheduleId": f.ids[0], "summary": "Check the orchard", "reason": "The harvest is ready"}
}

func (f *groupFixture) actionID(action string) string {
	f.t.Helper()
	r := f.post(f.actionRequest(action))
	if r.Code != 201 && r.Code != 200 {
		f.t.Fatalf("file %s: %d %s", action, r.Code, r.Body)
	}
	var out struct{ ID string }
	decodeBotBody(f.t, r.Body.Bytes(), &out)
	return out.ID
}

func (f *groupFixture) scheduleState() string {
	return needsValue[string](f.t, f.d, `SELECT jsonb_build_array((select to_jsonb(s) from workflow_schedules s where id=$1),(select count(*) from workflow_schedule_firings where schedule_id=$1),(select count(*) from workflow_runs where schedule_id=$1))::text`, f.ids[0])
}

func TestScheduleActions(t *testing.T) {
	t.Parallel()
	for _, a := range scheduleActions {
		t.Run(a, func(t *testing.T) {
			t.Parallel()
			f := actionFixture(t, a)
			s := f.ids[0]
			before := f.scheduleState()
			path := "/api/workflow-schedules/" + s + "/" + a
			method := "POST"
			if a == "delete" {
				method, path = "DELETE", "/api/workflow-schedules/"+s
			}
			hdr := hostJSON(f.key)
			hdr[workflow.AgentHeader] = f.filer
			if r := call(t, anon(f.h), method, path, "{}", hdr); r.Code != 403 || !strings.Contains(r.Body.String(), "schedule_"+a) || f.scheduleState() != before {
				t.Fatalf("host: %d %s", r.Code, r.Body)
			}
			bad := f.actionRequest(a)
			bad["baseRevision"] = 999
			if r := f.post(bad); r.Code != 409 {
				t.Errorf("wrong revision: %d %s", r.Code, r.Body)
			}
			id := f.actionID(a)
			if f.actionID(a) != id {
				t.Fatal("duplicate pending")
			}
			if r := f.decide(id, "reject"); r.Code != 200 || f.scheduleState() != before {
				t.Fatalf("reject %d %s", r.Code, r.Body)
			}
			f.wantStatus(id, "rejected")
			id = f.actionID(a)
			// A real firing alone leaves the request current. A paused schedule
			// can still be run manually by its owner.
			if a == "resume" {
				if r := call(t, f.h, "POST", "/api/workflow-schedules/"+s+"/run", "{}", sameOriginFetch); r.Code != 201 {
					t.Fatal(r.Body)
				}
			} else {
				needsExec(t, f.d, "UPDATE workflow_schedules SET next_fire_at=now() WHERE id=$1", s)
				if err := f.h.srv.schedules.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			fired := needsValue[string](t, f.d, "SELECT run_id::text FROM workflow_schedule_firings WHERE schedule_id=$1", s)
			needsExec(t, f.d, "UPDATE workflow_runs SET status='succeeded',finished_at=now() WHERE id=$1", fired)
			f.wantStatus(id, "pending")
			if f.actionID(a) != id {
				t.Fatal("a firing split a pending proposal")
			}
			if r := f.decide(id, "approve"); r.Code != 200 {
				t.Fatalf("approve %d %s", r.Code, r.Body)
			}
			f.wantStatus(id, "applied")
			if a == "delete" && !needsValue[bool](t, f.d, "SELECT schedule_id IS NULL FROM workflow_runs WHERE id=$1", fired) {
				t.Error("deletion should retain the run")
			}
			applied := f.scheduleState()
			if r := f.decide(id, "approve"); r.Code != 409 || f.scheduleState() != applied {
				t.Errorf("twice %d %s", r.Code, r.Body)
			}
			got := needsValue[string](t, f.d, `SELECT coalesce((select status from workflow_schedules where id=$1),'gone')`, s)
			if got != map[string]string{"pause": "paused", "resume": "active", "run": "active", "delete": "gone"}[a] {
				t.Errorf("status %s", got)
			}
			if !needsValue[bool](t, f.d, `SELECT object_id=$2 AND proposer='host:host-1' AND filed_by_agent_id='' AND proposed_state->>'askedBy'=$3||' (self-reported)' AND approved_by<>'' AND operation=$4 AND (started_run_id IS NOT NULL)=(operation='schedule_run') FROM workflow_proposals WHERE id=$1`, id, s, f.filer, "schedule_"+a) {
				t.Error("missing proposal attribution")
			}
			for _, action := range []string{"workflow_proposal.created", "workflow_schedule." + a} {
				if !needsValue[bool](t, f.d, `SELECT EXISTS(SELECT 1 FROM audit_log WHERE action=$1 AND (object_id=$2 OR summary->>'proposal_id'=$2) AND (object_id=$3 OR summary->>'schedule_id'=$3) AND summary->>'operation'=$4 AND summary::text LIKE '%'||$5||'%' AND summary::text LIKE '%host-1%' AND summary::text LIKE '%self-reported%')`, action, id, s, "schedule_"+a, f.filer) {
					t.Errorf("no attribution on %s", action)
				}
			}
			r := f.decide(id, "undo")
			if a == "pause" || a == "resume" {
				if r.Code != 200 || scheduleStatus(t, f.h, s) != map[string]string{"pause": "active", "resume": "paused"}[a] {
					t.Errorf("undo %d %s", r.Code, r.Body)
				}
			} else if r.Code != 409 || f.scheduleState() != applied {
				t.Errorf("undo %d %s", r.Code, r.Body)
			}
		})
	}
}

func TestScheduleActionDrift(t *testing.T) {
	t.Parallel()
	for _, a := range scheduleActions {
		t.Run(a, func(t *testing.T) {
			t.Parallel()
			for name, change := range map[string]string{
				"settings": "name='Evening'",
				"revision": "approved_at=approved_at+interval '1 second'",
				"status":   "status='paused',paused_at=now(),next_fire_at=NULL",
				"end":      "status='ended',ended_at=now(),next_fire_at=NULL,end_reason='finished'",
				"delete":   "",
				"host":     `pending_host='{"host":"auto"}'`,
				"model":    `pending_model='{}'`,
				"approval": "approved_at=NULL,approved_by='',status='pending_approval',next_fire_at=NULL,paused_at=NULL",
			} {
				t.Run(name, func(t *testing.T) {
					f := actionFixture(t, a)
					id := f.ids[0]
					if name == "status" && a == "resume" {
						change = "status='active',paused_at=NULL,next_fire_at=now()"
					}
					p := f.actionID(a)
					query := "DELETE FROM workflow_schedules WHERE id=$1"
					if change != "" {
						query = "UPDATE workflow_schedules SET " + change + " WHERE id=$1"
					}
					needsExec(t, f.d, query, id)
					before := f.scheduleState()
					f.wantStatus(p, "stale")
					if r := f.decide(p, "approve"); r.Code != 409 || !strings.Contains(r.Body.String(), "stale") || f.scheduleState() != before {
						t.Fatalf("drift %d %s", r.Code, r.Body)
					}
					if (a == "resume" || a == "run") && (name == "approval" || name == "model" || name == "host") {
						if r := f.post(f.actionRequest(a)); r.Code != 409 {
							t.Errorf("pending change %d %s", r.Code, r.Body)
						}
					}
				})
			}
		})
	}
}

func TestScheduleRunConcurrent(t *testing.T) {
	t.Parallel()
	f := actionFixture(t, "run")
	// Allow overlap so only serialization of the decision can prevent a double start.
	needsExec(t, f.d, "UPDATE workflow_schedules SET overlap='allow' WHERE id=$1", f.ids[0])
	id := f.actionID("run")
	start := make(chan struct{})
	results := make(chan int, 2)
	for range 2 {
		go func() {
			<-start
			results <- f.decide(id, "approve").Code
		}()
	}
	close(start)
	codes := map[int]int{}
	for range 2 {
		codes[<-results]++
	}
	if codes[http.StatusOK] != 1 || codes[http.StatusConflict] != 1 {
		t.Errorf("decisions: %v", codes)
	}
	if n := needsValue[int](t, f.d, `SELECT count(*) FROM workflow_schedule_firings f JOIN workflow_proposals p ON p.started_run_id=f.run_id WHERE p.id=$1`, id); n != 1 {
		t.Fatalf("started %d", n)
	}
	needsExec(t, f.d, "UPDATE workflow_schedules SET overlap='skip' WHERE id=$1", f.ids[0])
	if r := f.decide(f.actionID("run"), "approve"); r.Code != 409 || !strings.Contains(r.Body.String(), "overlap skip") {
		t.Errorf("overlap %d %s", r.Code, r.Body)
	}
	if n := needsValue[int](t, f.d, `SELECT count(*) FROM workflow_runs WHERE schedule_id=$1`, f.ids[0]); n != 1 {
		t.Fatalf("started %d", n)
	}
}

type scheduleRouteRecorder []string

func (m *scheduleRouteRecorder) HandleFunc(pattern string, _ func(http.ResponseWriter, *http.Request)) {
	*m = append(*m, pattern)
}

func TestScheduleActionCoverage(t *testing.T) {
	t.Parallel()
	var schema struct {
		Properties struct{ Operation struct{ Enum []string } }
	}
	if err := json.Unmarshal(proposalSchema, &schema); err != nil {
		t.Fatal(err)
	}
	registered := func(op string) bool {
		return (workflow.IsScheduleAction(op) || op == workflow.OpScheduleUpdate && workflow.IsGroupOperation(op)) && slices.Contains(schema.Properties.Operation.Enum, op)
	}
	var routes scheduleRouteRecorder
	(&app{}).routeWorkflowSchedules(&routes)
	missing := func(routes scheduleRouteRecorder) []string {
		var uncovered []string
		for _, route := range routes {
			var op string
			switch route {
			case "POST /api/workflow-schedules", // creation is itself a request for schedule approval
				"POST /api/workflow-schedules/{id}/approve", "POST /api/workflow-schedules/{id}/keep-model",
				"POST /api/workflow-schedules/{id}/approve-host", "POST /api/workflow-schedules/{id}/keep-host",
				"POST /api/workflow-runs/{id}/schedule/end": // permission on the originating run
				continue
			case "PUT /api/workflow-schedules/{id}":
				op = "schedule_update"
			case "DELETE /api/workflow-schedules/{id}":
				op = "schedule_delete"
			default:
				if name, ok := strings.CutPrefix(route, "POST /api/workflow-schedules/{id}/"); ok {
					op = "schedule_" + name
				}
			}
			if !registered(op) {
				uncovered = append(uncovered, route)
			}
		}
		return uncovered
	}
	if got := missing(routes); len(got) > 0 || len(routes) == 0 {
		t.Errorf("uncovered schedule routes %v (of %d)", got, len(routes))
	}
	t.Run("new route without a proposal", func(t *testing.T) {
		const extra = "POST /api/workflow-schedules/{id}/archive"
		routes.HandleFunc(extra, nil)
		if got := missing(routes); !slices.Equal(got, []string{extra}) {
			t.Fatalf("missing routes %v", got)
		}
	})

	// Approval controls already decide a request. Every other schedule button must be proposable.
	buttons := regexp.MustCompile(`data-ws-action="([^"]+)"`).FindAllStringSubmatch(workflowSchedulesHTML, -1)
	if len(buttons) == 0 {
		t.Fatal("no schedule actions found in the web template")
	}
	for _, m := range buttons {
		switch m[1] {
		case "approve", "keep-model", "approve-host", "keep-host":
			continue
		}
		op := "schedule_" + m[1]
		if !registered(op) {
			t.Errorf("missing proposal operation for %s", m[1])
		}
	}
}

func TestScheduleActionOnlyOwner(t *testing.T) {
	t.Parallel()
	for _, action := range scheduleActions {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			f := actionFixture(t, action)
			before := f.scheduleState()
			knownApprover(t, f.d)
			_, token := issueAgentToken(t, f.h, f.key, `{"scope":"all","actions":["proposal-approve","proposal-approve-privileged","proposal-reject"],"ttl":"1h","reason":"Review changes"}`)
			_, auto := issueAgentToken(t, f.h, f.key, `{"scope":"repo","scopeValue":"/w/app",`+bothAutoApprove+`}`)
			_, turn := startedBotTurn(t, f.h, "helper")
			knownTurn(t, f.d, turn, "agent-1")
			grantBotSession(t, f.h, f.key, turn, `{"op":"request","scope":"all","actions":["proposal-approve","proposal-approve-privileged"],"ttl":"1d","reason":"Review changes"}`)
			body := f.actionRequest(action)
			body["autoApprove"] = true
			claim := proposalJSON(t, body)
			for _, hdr := range []map[string]string{hostJSON(f.key), f.withFiler(auto)} {
				proposeWith(t, f.h, claim, hdr, 403)
			}
			proposeAt(t, f.h, "/api/bot-turns/"+turn+"/proposals", claim, hostJSON(f.key), 403)
			implicit, _ := proposeWith(t, f.h, proposalJSON(t, f.actionRequest(action)), f.withFiler(auto), 201)
			id := f.actionID(action)
			if implicit.Status != "pending" || implicit.AutoApproved || implicit.ID != id {
				t.Fatalf("implicit grant: %+v", implicit)
			}
			if r := call(t, anon(f.h), "POST", "/api/workflow-proposals/"+id+"/approve", "{}", hostJSON(f.key)); r.Code/100 != 4 {
				t.Errorf("host approve %d", r.Code)
			}
			for _, verb := range []string{"approve", "reject"} {
				if r := call(t, anon(f.h), "POST", "/api/agent-token/proposals/"+id+"/"+verb, map[string]string{"approve": "{}", "reject": `{"reason":"Review"}`}[verb], tokenJSON(token)); r.Code != 403 {
					t.Errorf("agent %s %d %s", verb, r.Code, r.Body)
				}
			}
			if code, out := approveWithSession(t, f.h, f.key, turn, id); code != 403 {
				t.Errorf("session approve %d %s", code, out)
			}
			f.wantStatus(id, "pending")
			if f.scheduleState() != before {
				t.Fatal("non-owner changed schedule")
			}
		})
	}
}

func TestScheduleActionRunCredential(t *testing.T) {
	t.Parallel()
	g := newEndRig(t)
	s := g.schedule("")
	run := g.fired(s)
	for _, a := range scheduleActions {
		id := g.schedule("")
		if a == "resume" {
			if r := call(t, g.h, "POST", "/api/workflow-schedules/"+id+"/pause", "{}", sameOriginFetch); r.Code != 204 {
				t.Fatal(r.Body)
			}
		}
		req := map[string]any{"operation": "schedule_" + a, "scheduleId": id, "summary": "Review watering"}
		p, _ := proposeWith(t, g.h, proposalJSON(t, req), hostJSON(keyOf(t, g.h, "host-a")), 201)
		req["autoApprove"] = true
		for _, path := range []string{"/api/workflow-proposals", "/api/workflow-proposals/" + p.ID + "/approve"} {
			if code, _ := g.raw(run, "POST", path, proposalJSON(t, req), nil); code/100 != 4 {
				t.Errorf("%s %s returned %d", a, path, code)
			}
		}
		if g.str("SELECT status FROM workflow_proposals WHERE id=$1", p.ID) != "pending" {
			t.Fatal("run decided request")
		}
	}
}

func TestScheduleActionExternalLinkNeedsOwner(t *testing.T) {
	t.Parallel()
	for _, action := range scheduleActions {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			f := actionFixture(t, action)
			_, token := mintMCP(t, f.h)
			var p proposedAnswer
			decodeBotBody(t, []byte(mcpOK(t, f.h, token, "propose_mutation", f.actionRequest(action))), &p)
			link := extractEmbedToken(t, p.EmbedURL)
			for _, decision := range []string{"approve", "reject"} {
				path := "/workflow-proposals/" + p.ID + "/" + decision
				hdr := map[string]string{"Sec-Fetch-Site": "same-origin", "Content-Type": "application/json", "X-Embed-Token": link}
				if r := call(t, anon(f.h), "POST", "/embed/api"+path, `{"revision":1}`, hdr); r.Code != 403 {
					t.Errorf("link alone via JSON: %d %s", r.Code, r.Body)
				}
				body := url.Values{"token": {link}, "revision": {"1"}}.Encode()
				hdr = map[string]string{"Sec-Fetch-Site": "same-origin", "Content-Type": "application/x-www-form-urlencoded"}
				if r := call(t, anon(f.h), "POST", "/embed/form"+path, body, hdr); r.Code != 403 {
					t.Errorf("link alone via form: %d %s", r.Code, r.Body)
				}
				f.wantStatus(p.ID, "pending")
			}
		})
	}
}
