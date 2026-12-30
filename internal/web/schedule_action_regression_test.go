package web

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestScheduleActionAsker(t *testing.T) {
	t.Parallel()
	f := actionFixture(t, "pause")
	b, turn := startedBotTurn(t, f.h, "helper")
	knownTurn(t, f.d, turn, "agent-1")
	hdr := hostJSON(f.key)
	hdr[workflow.AgentHeader] = "agent-1"
	body := f.actionRequest("pause")
	body["proposedBy"] = b.Name
	hdr[workflow.BotTurnHeader] = turn // Knowing a turn ID does not prove that it sent this request.
	p, _ := proposeWith(t, f.h, proposalJSON(t, body), hdr, 201)
	if !needsValue[bool](t, f.d, `SELECT filed_by_agent_id='' AND filed_by_bot_id IS NULL AND a.asker_kind='claimed' AND NOT a.asker_verified AND a.asker_host='host-1' AND a.asker_name='agent-1 (self-reported)' FROM workflow_proposals p CROSS JOIN LATERAL proposal_asker(account_id,proposer,filed_by_agent_id,proposed_by,run_id,created_at,id) a WHERE id=$1`, p.ID) {
		t.Error("caller header verified in shared SQL")
	}
	if !needsValue[bool](t, f.d, `SELECT asker_kind='claimed' AND NOT asker_verified AND asker_host='host-1' AND asker_claimed='agent-1 (self-reported)' AND bot_id IS NULL FROM needs_you WHERE id=$1`, p.ID) {
		t.Error("claim lost in Needs You")
	}
	for _, path := range []string{"/workflow-proposals", "/workflow-proposals/" + p.ID} {
		html := get(t, f.h, path, nil).Body.String()
		if !strings.Contains(html, "agent-1 (self-reported) · host-1") || strings.Contains(html, `data-asker-verified="true"`) {
			t.Errorf("missing claim or host on %s", path)
		}
	}
	if r := f.decide(p.ID, "approve"); r.Code != 200 {
		t.Fatal(r.Body)
	}
	if n := needsValue[int](t, f.d, `SELECT count(*) FROM audit_log WHERE action IN ('workflow_proposal.created','workflow_schedule.pause') AND summary->>'proposal_id'=$1 AND summary->>'requested_by'='agent-1 (self-reported)' AND summary->>'proposer'='host:host-1'`, p.ID); n != 2 {
		t.Errorf("claimed audit rows = %d", n)
	}
	hdr[workflow.AgentHeader] = "another-claim"
	v, _ := proposeWith(t, f.h, proposalJSON(t, f.actionRequest("resume")), withTurnKey(f.h, hdr, turn), 201)
	if !needsValue[bool](t, f.d, `SELECT asker_verified AND asker_kind='bot' AND bot_id=$2 AND asker_host='host-1' FROM needs_you WHERE id=$1`, v.ID, b.ID) {
		t.Error("proven bot lost in Needs You")
	}
	if !needsValue[bool](t, f.d, `SELECT filed_by_agent_id='agent-1' AND filed_by_bot_id=$2 AND proposed_state->>'askedBy'=$3 FROM workflow_proposals WHERE id=$1`, v.ID, b.ID, b.Name) {
		t.Error("missing verified turn")
	}
	if r := f.decide(v.ID, "approve"); r.Code != 200 {
		t.Fatal(r.Body)
	}
	if n := needsValue[int](t, f.d, `SELECT count(*) FROM audit_log WHERE action IN ('workflow_proposal.created','workflow_schedule.resume')
 AND summary->>'proposal_id'=$1 AND summary->>'requested_by'=$2 AND summary->>'proposer'='host:host-1'`, v.ID, b.Name); n != 2 {
		t.Errorf("verified audit rows = %d", n)
	}
	needsExec(t, f.d, `UPDATE workflow_schedules SET pending_host='{"host":"auto"}' WHERE id=$1`, f.ids[0])
	before := f.scheduleState()
	if r := f.decide(v.ID, "undo"); r.Code != 409 || f.scheduleState() != before {
		t.Error("undo of resume ignored a new host change", r.Body)
	}
}

func TestScheduleActionPendingChanges(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"pause", "delete"} {
		for _, field := range []string{"pending_host", "pending_model"} {
			t.Run(action+"/"+field, func(t *testing.T) {
				t.Parallel()
				f := actionFixture(t, action)
				s := f.ids[0]
				change := `{"host":"auto"}`
				if field == "pending_model" {
					needsExec(t, f.d, `INSERT INTO model_groups(account_id,name,token) SELECT id,'Orchard','orchard_model' FROM accounts`)
					change = `{"modelGroup":"orchard_model"}`
				}
				if r := call(t, anon(f.h), "PUT", "/api/workflow-schedules/"+s, change, hostJSON(f.key)); r.Code != 204 {
					t.Fatal(r.Body)
				}
				if !needsValue[bool](t, f.d, "SELECT "+field+" IS NOT NULL FROM workflow_schedules WHERE id=$1", s) {
					t.Fatal("missing pending change")
				}
				p := f.actionID(action)
				f.wantStatus(p, "pending")
				needsExec(t, f.d, "UPDATE workflow_schedules SET "+field+"="+field+` || '{"by":"replacement"}' WHERE id=$1`, s)
				before := f.scheduleState()
				f.wantStatus(p, "stale")
				if r := f.decide(p, "approve"); r.Code != 409 || f.scheduleState() != before {
					t.Fatal("pending change drift missed", r.Body)
				}
				approval := func() string {
					return needsValue[string](t, f.d, "SELECT jsonb_build_array(approved_at,approved_by,host,orchestrator_model_group,pending_host,pending_model)::text FROM workflow_schedules WHERE id=$1", s)
				}
				original := approval()
				p = f.actionID(action)
				if r := f.decide(p, "approve"); r.Code != 200 {
					t.Fatal(r.Body)
				}
				f.wantStatus(p, "applied")
				if action == "delete" {
					if n := needsValue[int](t, f.d, `SELECT count(*) FROM audit_log WHERE object_id=$1 AND action LIKE 'workflow_schedule.approve%'`, s); n != 0 {
						t.Error("delete recorded an approval")
					}
					if needsValue[bool](t, f.d, "SELECT EXISTS(SELECT FROM workflow_schedules WHERE id=$1)", s) {
						t.Error("not deleted")
					}
					return
				}
				if approval() != original || scheduleStatus(t, f.h, s) != "paused" {
					t.Fatal("pause changed approval")
				}
				if r := f.post(f.actionRequest("resume")); r.Code != 409 {
					t.Fatal("resumed pending change")
				}
				if r := f.decide(p, "undo"); r.Code != 200 || approval() != original || scheduleStatus(t, f.h, s) != "active" {
					t.Fatal("undo changed approval", r.Body)
				}
				p = f.actionID(action)
				if r := f.decide(p, "approve"); r.Code != 200 {
					t.Fatal(r.Body)
				}
				needsExec(t, f.d, "UPDATE workflow_schedules SET "+field+"=NULL WHERE id=$1", s)
				before = f.scheduleState()
				if r := f.decide(p, "undo"); r.Code != 409 || f.scheduleState() != before {
					t.Fatal("undo ignored change", r.Body)
				}
			})
		}
	}
	f := actionFixture(t, "delete")
	needsExec(t, f.d, "UPDATE workflow_schedules SET approved_at=NULL,approved_by='',status='pending_approval',next_fire_at=NULL WHERE id=$1", f.ids[0])
	p := f.actionID("delete")
	if r := f.decide(p, "approve"); r.Code != 200 {
		t.Fatal(r.Body)
	}
	f.wantStatus(p, "applied")
}

func TestScheduleActionReplay(t *testing.T) {
	t.Parallel()
	for _, decision := range []string{"approve", "reject"} {
		t.Run(decision, func(t *testing.T) {
			f := actionFixture(t, "run")
			first := f.actionRequest("run")
			hdr := withPreapproval(f.key, "", "first-key")
			hdr[workflow.AgentHeader] = "helper"
			p, _ := proposeWith(t, f.h, proposalJSON(t, first), hdr, 201)
			other := f.actionRequest("run")
			other["reason"] = "Different reason"
			other["baseRevision"] = 900
			if r := f.post(other); r.Code != 200 || !strings.Contains(r.Body.String(), p.ID) {
				t.Error("split pending request", r.Code, r.Body)
			}
			// Save the second key even when the caller supplied a different revision.
			alias := withPreapproval(f.key, "", "second-key")
			alias[workflow.AgentHeader] = "second-helper"
			if got, _ := proposeWith(t, f.h, proposalJSON(t, other), alias, 200); got.ID != p.ID || !got.Replayed {
				t.Fatal(got)
			}
			if r := f.decide(p.ID, decision); r.Code != 200 {
				t.Fatal(r.Body)
			}
			for _, retry := range []struct {
				body    map[string]any
				headers map[string]string
			}{{first, hdr}, {other, alias}} {
				got, _ := proposeWith(t, f.h, proposalJSON(t, retry.body), retry.headers, 200)
				if !got.Replayed || got.ID != p.ID || got.Status != map[string]string{"approve": "applied", "reject": "rejected"}[decision] || (got.StartedRunID != "") != (decision == "approve") {
					t.Fatalf("replay %+v", got)
				}
			}
			proposeWith(t, f.h, proposalJSON(t, first), alias, 409)
			if r := f.post(other); r.Code != 409 {
				t.Errorf("new filing ignored revision: %d", r.Code)
			}
			if n := needsValue[int](t, f.d, "SELECT count(*) FROM workflow_proposals WHERE object_id=$1", f.ids[0]); n != 1 {
				t.Error(n)
			}
		})
	}
}

func TestScheduleActionCheckedCLI(t *testing.T) {
	t.Parallel()
	for _, action := range scheduleActions {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			f := newFilingFixture(t)
			id := f.group("schedule")[0]
			if action == "resume" {
				if r := call(t, f.h, "POST", "/api/workflow-schedules/"+id+"/pause", "{}", sameOriginFetch); r.Code != 204 {
					t.Fatal(r.Body)
				}
			}
			srv := httptest.NewServer(anon(f.h))
			defer srv.Close()
			key := filepath.Join(t.TempDir(), "host.key")
			if err := os.WriteFile(key, []byte(f.key), 0600); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": key, "PASEO_AGENT_ID": "agent-1"}
			run := func(extra ...string) (int, string) {
				var out bytes.Buffer
				args := append([]string{action, id, "--why", "Watering plan"}, extra...)
				code := cli.ScheduleCLI(t.Context(), args, func(k string) string { return env[k] }, strings.NewReader(""), &out, &out, srv.Client())
				return code, out.String()
			}
			code, msg := run()
			m := askCheckIDRe.FindStringSubmatch(msg)
			if code == 0 || m == nil {
				t.Fatalf("missing challenge %d %s", code, msg)
			}
			if code, msg = run("--check", m[1]); code != 0 || !strings.Contains(msg, "Nothing changed yet") || !strings.Contains(msg, "/workflow-proposals/") {
				t.Fatalf("checked retry %d %s", code, msg)
			}
			if n := needsValue[int](t, f.h.(*testServer).d, "SELECT count(*) FROM workflow_proposals WHERE operation=$1 AND object_id=$2 AND status='pending'", "schedule_"+action, id); n != 1 {
				t.Error(n)
			}
		})
	}
}

func TestScheduleActionHelp(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"owner’s password", "Resume and Run now", "Pause and Delete", "the owner resumes it", "the link alone cannot decide"} {
		if !strings.Contains(proposalHelp, want) {
			t.Errorf("missing %q in proposal help", want)
		}
	}
	if !strings.Contains(cli.ScheduleCLIUsage, "[--check") {
		t.Error("missing checked filing flag")
	}
}
