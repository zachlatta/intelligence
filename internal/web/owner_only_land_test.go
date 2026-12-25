package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// landSiblings is runs of one repository at their land step, and how one of them lands.
type landSiblings struct {
	h    http.Handler
	d    dbtest.DB
	runs []landRun
	move func(r landRun, m workflow.Move) (int, string)
	land func(r landRun)
}

func newLandSiblings(t *testing.T, runtime string, n int) landSiblings {
	t.Helper()
	var s landSiblings
	if runtime == "V1" {
		h, d := dbServer(t)
		sendReport(t, h, wfReport())
		key := keyOf(t, h, "host-1")
		b := openStream(t, h, "host-1")
		def := workflow.Starting
		def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
		def.Steps = []workflow.Step{
			{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
			{ID: workflow.LandStepID, Kind: workflow.KindStep, Title: "Land and deploy", Instructions: "Land it."},
		}
		wf := createWorkflow(t, h, def)
		s = landSiblings{h: h, d: d}
		for i := range n {
			r := landRun{id: startRun(t, h, wf, "Change "+string(rune('a'+i))), orch: "orch-" + string(rune('a'+i))}
			startedOrchestrator(t, b, r.orch)
			s.runs = append(s.runs, r)
		}
		s.move = func(r landRun, m workflow.Move) (int, string) { return moveAny(t, h, key, r.id, m) }
		s.land = func(r landRun) {
			t.Helper()
			if code, msg := s.move(r, workflow.Move{Move: "landed", Landed: &workflow.LandReport{Base: landBase, Landed: landLanded, Files: 1}}); code != http.StatusOK {
				t.Fatalf("landed: %d %s", code, msg)
			}
		}
	} else {
		g, runs := landRig(t, n)
		s = landSiblings{h: g.h, d: g.d, runs: runs}
		s.move = func(r landRun, m workflow.Move) (int, string) {
			t.Helper()
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			return g.sockMove(r.id, r.orch, string(raw))
		}
		s.land = func(r landRun) {
			t.Helper()
			if code, msg := s.move(r, workflow.Move{Move: "land"}); code != http.StatusOK {
				t.Fatalf("land: %d %s", code, msg)
			}
			g.deliverUntil("the sibling landed", func() bool { return g.landStatuses()["landed"] == 1 })
		}
		runs[n-1].commit(t, "add a file", map[string]string{"one.txt": "1\n"}) // the last run lands it
	}
	for _, r := range s.runs {
		if code, msg := s.move(r, workflow.Move{Move: "next", Summary: "Built."}); code != http.StatusOK {
			t.Fatalf("into land: %d %s", code, msg)
		}
	}
	return s
}

// shownAsk is what the owner sees of a run's ask.
type shownAsk struct {
	Status, Note, BlockedBy string
	NeedsYou                int // its rows in what waits on the owner
}

func (s landSiblings) ask(t *testing.T, r landRun) shownAsk {
	t.Helper()
	var a shownAsk
	if err := s.d.Owner.QueryRow(t.Context(), `SELECT status, note, ask_blocked_by,
		(SELECT count(*) FROM needs_you n WHERE n.id::text = r.id::text) FROM workflow_runs r WHERE r.id = $1`, r.id).
		Scan(&a.Status, &a.Note, &a.BlockedBy, &a.NeedsYou); err != nil {
		t.Fatal(err)
	}
	return a
}

// heard is the messages r's orchestrator was sent.
func (s landSiblings) heard(t *testing.T, r landRun) []string {
	t.Helper()
	var texts []string
	if err := s.d.Owner.QueryRow(t.Context(), `SELECT coalesce(array_agg(args->>'text' ORDER BY created_at, id), '{}') FROM commands
		WHERE kind = 'send_message' AND args->>'agentId' = $1`, r.orch).Scan(&texts); err != nil {
		t.Fatal(err)
	}
	return texts
}

// A sibling's land wakes a run that waits at its land step on an ordinary ask, and never one whose
// ask is the owner's alone: that stays on show with its text and reason, its orchestrator hears
// nothing, and the news of the land arrives with the owner's answer.
func TestALandLeavesOwnerOnlyAsks(t *testing.T) {
	t.Parallel()
	const news = "Another run landed on this repository's main"
	reasons := []string{"", "scope-change"} // ordinary asks, then every reason that is the owner's alone
	for _, by := range workflow.BlockedByReasons {
		if workflow.OwnerOnlyBlockedBy(by) {
			reasons = append(reasons, by)
		}
	}
	if len(reasons) == 2 {
		t.Fatal("no reason is the owner's alone")
	}
	for _, runtime := range []string{"V1", "V2"} {
		t.Run(runtime, func(t *testing.T) {
			t.Parallel()
			s := newLandSiblings(t, runtime, len(reasons)+1)
			before := make([]shownAsk, len(reasons))
			for i, by := range reasons {
				m := workflow.Move{Move: "ask", Note: "May the run go on?", BlockedBy: by}
				if code, msg := s.move(s.runs[i], m); code != http.StatusOK {
					t.Fatalf("ask blocked by %q: %d %s", by, code, msg)
				}
				before[i] = s.ask(t, s.runs[i])
				if b := before[i]; b.Status != workflow.Waiting || b.BlockedBy != by || b.NeedsYou != 1 || !strings.Contains(b.Note, m.Note) {
					t.Fatalf("setup, blocked by %q: %+v", by, b)
				}
			}

			s.land(s.runs[len(reasons)])

			for i, by := range reasons {
				r, name := s.runs[i], by
				if by == "" {
					name = "no reason"
				}
				t.Run(name, func(t *testing.T) {
					after, heard := s.ask(t, r), s.heard(t, r)
					if !workflow.OwnerOnlyBlockedBy(by) {
						if after.Status != workflow.Running || after.Note != "" || len(heard) != 1 ||
							!strings.Contains(heard[0], news) || !strings.Contains(heard[0], "no longer shows to Zach") {
							t.Errorf("an ordinary ask was not woken: %+v, heard %q", after, heard)
						}
						return
					}
					if after != before[i] || len(heard) != 0 {
						t.Fatalf("a land changed the owner's ask:\n got %+v, heard %q\nwant %+v", after, heard, before[i])
					}
					if rec := call(t, s.h, http.MethodPost, "/api/workflow-runs/"+r.id+"/reply", `{"text":"Go on, carefully."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
						t.Fatalf("owner's answer = %d %s", rec.Code, rec.Body)
					}
					after, heard = s.ask(t, r), s.heard(t, r)
					if after != (shownAsk{Status: workflow.Running}) || len(heard) != 1 {
						t.Fatalf("after the owner's answer: %+v, heard %q", after, heard)
					}
					if !strings.Contains(heard[0], "Go on, carefully.") || strings.Count(heard[0], news) != 1 || strings.Contains(heard[0], "no longer shows") {
						t.Errorf("the answer does not carry the land's news once:\n%s", heard[0])
					}
				})
			}
		})
	}
}

// A V2 run's container keeps its room while it waits, and no queue starts a V2 run again: a full host
// does not hold back the owner's answer, or the news of a land that came meanwhile.
func TestAnOwnersAnswerReachesAV2RunOnAFullHost(t *testing.T) {
	t.Parallel()
	s := newLandSiblings(t, "V2", 2)
	r := s.runs[0]
	if code, msg := s.move(r, workflow.Move{Move: "ask", Note: "May the run go on?", BlockedBy: "money"}); code != http.StatusOK {
		t.Fatalf("ask: %d %s", code, msg)
	}
	s.land(s.runs[1]) // which runs on, and is all the host may run
	if _, err := s.d.Owner.Exec(t.Context(), `INSERT INTO host_admission_overrides (host, max_concurrent_runs) VALUES ('host-a', 1)`); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, s.h, http.MethodPost, "/api/workflow-runs/"+r.id+"/reply", `{"text":"Go on, carefully."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("owner's answer = %d %s", rec.Code, rec.Body)
	}
	after, heard := s.ask(t, r), s.heard(t, r)
	if after.Status != workflow.Running || len(heard) != 1 || !strings.Contains(heard[0], "Go on, carefully.") ||
		!strings.Contains(heard[0], "Another run landed on this repository's main") {
		t.Errorf("after the owner's answer: %+v, heard %q", after, heard)
	}
}
