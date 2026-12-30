package browsertest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

func TestScheduleActionsBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skip, why, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skip {
		t.Skip(why)
	}
	s := cardServer(t)
	wf := s.Workflow(t, "Garden rounds")
	var plan []webtest.WaitingCard
	for _, surface := range []string{"chat", "page"} {
		var cards []webtest.WaitingCard
		for _, action := range []string{"pause", "resume", "run", "delete"} {
			decisions := []string{"approve", "reject"}
			if action == "run" {
				decisions = append(decisions, "overlap")
			}
			for _, decision := range decisions {
				name := fmt.Sprintf("Orchard %s %s %s", surface, action, decision)
				spec, _ := json.Marshal(map[string]any{"workflowId": wf, "name": name, "input": "Water the trees.\nCheck the last tree.", "every": "3h", "paused": action == "resume", "host": "host-1"})
				code, msg, id := webtest.CreateSchedule(t, s.Handler, webtest.SameOriginFetch, string(spec))
				if code != 201 {
					t.Fatalf("schedule %d %s", code, msg)
				}
				if decision == "overlap" {
					if r := webtest.Call(t, s.Handler, "POST", "/api/workflow-schedules/"+id+"/run", "{}", webtest.SameOriginFetch); r.Code != 201 {
						t.Fatal(r.Body)
					}
				}
				p := s.Propose(t, map[string]any{"operation": "schedule_" + action, "scheduleId": id, "summary": "Adjust watering", "reason": "New forecast", "proposedBy": "Garden helper"})
				says := []string{name, "Garden rounds", "host-1", "Next slot", "New forecast", "agent-helper (self-reported)", map[string]string{"pause": "Pause", "resume": "Resume", "run": "Check the last tree.", "delete": "firing history"}[action]}
				cards = append(cards, webtest.WaitingCard{ID: p, Kind: action, Size: surface, Decide: decision, Says: says})
			}
		}
		if surface == "chat" {
			s.Show(t, s.Bot(t, "orchard", "Garden planner"), cards)
		}
		plan = append(plan, cards...)
	}
	payload, _ := json.Marshal(plan)
	skip, out, err := runner.RunDriver(t.Context(), filepath.Join("testdata", "schedule_actions_browser.py"), s.BaseURL, "someone", webtest.Password, string(payload))
	if skip {
		t.Skip(out)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range plan {
		if c.Decide == "overlap" {
			if got := s.ScanID(t, `SELECT count(*)::text FROM workflow_runs r JOIN workflow_proposals p ON p.object_id=r.schedule_id::text WHERE p.id=$1 AND p.started_run_id IS NULL`, c.ID); got != "1" {
				t.Errorf("overlap run count %s", got)
			}
		}

		if got := s.Decided(t, c); got != map[string]string{"approve": "applied", "reject": "rejected", "overlap": "pending"}[c.Decide] {
			t.Errorf("%s %s %s: %s", c.Size, c.Kind, c.Decide, got)
		}
	}
}
