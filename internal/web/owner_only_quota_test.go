package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// parkedAsk is a run whose model group is out of quota and that asks through the moves route.
type parkedAsk struct {
	h    http.Handler
	d    dbtest.DB
	e    *workflow.Engine
	run  string
	next string // the id of its second step, which uses the group too
	move func(m workflow.Move)
	// suggest asks the group for a model, as the orchestrator does while it polls.
	suggest func() (int, string)
}

func newParkedAsk(t *testing.T, runtime string) parkedAsk {
	t.Helper()
	if runtime == "V1" {
		h, d, _, e, b, wf, token := setupModelQuotaFixture(t)
		key := keyOf(t, h, "host-1")
		run := startRun(t, h, wf, "Fix the widget")
		succeed(t, b, b.command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
		return parkedAsk{h, d, e, run, workflow.Starting.Steps[1].ID, func(m workflow.Move) {
			t.Helper()
			if code, msg := moveAny(t, h, key, run, m); code != http.StatusOK || strings.Contains(msg, "Not asked") {
				t.Fatalf("%s = %d %s", m.Move, code, msg)
			}
		}, func() (int, string) { return askGroup(t, h, key, run, token) }}
	}
	g := newV2Rig(t)
	token := g.quotaGroup(map[string]int{"one": 100}, "one")
	def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	def.Steps[0].Instructions = "Build with {{" + token + "}}. Task: {{input}}"
	def.Steps[1].Instructions = "Check with {{" + token + "}}."
	run, _ := g.startedRun(g.workflow("Quota", def), "Add a feature")
	return parkedAsk{g.h, g.d, g.h.srv.wf, run, def.Steps[1].ID, func(m workflow.Move) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if msg := g.workMove(run, string(raw)); strings.Contains(msg, "Not asked") {
			t.Fatalf("%s: %s", m.Move, msg)
		}
	}, func() (int, string) { return askGroup(t, g.h, g.key, run, token) }}
}

func askGroup(t *testing.T, h http.Handler, key, run, token string) (int, string) {
	t.Helper()
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/suggestions", `{"token":"`+token+`"}`, hostJSON(key))
	return rec.Code, rec.Body.String()
}

// askState is what a returned model must leave alone while an ask waits on the owner.
type askState struct {
	Status, Note, BlockedBy string
	Waits, Secrets          int // open model waits, secrets still asked for
	Messages                int // sent to the orchestrator
}

func (p parkedAsk) state(t *testing.T) askState {
	t.Helper()
	var s askState
	if err := p.d.Owner.QueryRow(t.Context(), `SELECT status, note, ask_blocked_by,
		(SELECT count(*) FROM workflow_model_waits w WHERE w.run_id = r.id AND w.resolved_at IS NULL),
		(SELECT count(*) FROM workflow_run_secrets s WHERE s.run_id = r.id AND s.status = 'pending' AND NOT s.inferred),
		(SELECT count(*) FROM commands WHERE kind = 'send_message') FROM workflow_runs r WHERE r.id = $1`, p.run).
		Scan(&s.Status, &s.Note, &s.BlockedBy, &s.Waits, &s.Secrets, &s.Messages); err != nil {
		t.Fatal(err)
	}
	return s
}

func (p parkedAsk) quotaReturns(t *testing.T) {
	t.Helper()
	if _, err := p.d.Owner.Exec(t.Context(), `UPDATE usage_readings SET used_pct = 10, last_observed = now()`); err != nil {
		t.Fatal(err)
	}
	p.reconcile(t)
}

func (p parkedAsk) reconcile(t *testing.T) {
	t.Helper()
	if err := p.e.ReconcileModelWaits(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// sweeps is every pass that resumes, continues or starts runs by itself.
func (p parkedAsk) sweeps(t *testing.T) {
	t.Helper()
	for name, pass := range map[string]func(context.Context) error{
		"model waits": p.e.ReconcileModelWaits, "stalls": p.e.ReconcileStalls, "container stalls": p.e.ReconcileContainerStalls,
		"container waits": p.e.ReconcileContainerWaits, "holds": p.e.ReconcileHolds, "queue": p.e.StartQueued,
	} {
		if err := pass(t.Context()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// A returned model answers an ordinary ask about models, and never one that is the owner's alone:
// that keeps waiting with its text, reason and model wait, and its orchestrator hears nothing until
// the owner answers. An ask that talks of models itself is a wait, not an ask, so these carry an ask
// made ahead that does, or are that ask, its step reached.
func TestReturnedModelLeavesOwnerOnlyAsks(t *testing.T) {
	t.Parallel()
	const models = "Which model group should check it?"
	carrying := func(m workflow.Move) func(p parkedAsk) {
		m.Move, m.Note = "ask", "May the run go on?"
		return func(p parkedAsk) {
			p.move(workflow.Move{Move: "ask", ForStep: p.next, Note: models})
			p.move(m)
		}
	}
	secret := []workflow.SecretRequest{{Name: "Example key"}}
	for _, c := range []struct {
		name, blockedBy string
		secrets         int
		ask             func(p parkedAsk)
	}{
		{"money", "money", 0, carrying(workflow.Move{BlockedBy: "money"})},
		{"destructive", "destructive", 0, carrying(workflow.Move{BlockedBy: "destructive"})},
		{"security", "security", 0, carrying(workflow.Move{BlockedBy: "security"})},
		{"credential", "credential", 1, carrying(workflow.Move{BlockedBy: "credential"})},
		{"pending secret", "other", 1, carrying(workflow.Move{BlockedBy: "other", Why: "a key", Secrets: secret})},
		{"made ahead, its step reached", "money", 0, func(p parkedAsk) {
			p.move(workflow.Move{Move: "ask", ForStep: p.next, Note: models, BlockedBy: "money"})
			p.move(workflow.Move{Move: "next", Summary: "Built."})
		}},
		{"made ahead, carried by an ordinary ask", "money", 0, func(p parkedAsk) {
			p.move(workflow.Move{Move: "ask", ForStep: p.next, Note: models, BlockedBy: "money"})
			p.move(workflow.Move{Move: "ask", Note: "Which name?"})
		}},
	} {
		for _, runtime := range []string{"V1", "V2"} {
			t.Run(runtime+" "+c.name, func(t *testing.T) {
				t.Parallel()
				p := newParkedAsk(t, runtime)
				c.ask(p)
				before := p.state(t)
				if before.Status != workflow.Waiting || before.BlockedBy != c.blockedBy || before.Secrets != c.secrets || before.Waits != 1 || !strings.Contains(before.Note, models) {
					t.Fatalf("setup: %+v", before)
				}
				wait := openWait(t, p.d, p.run)
				p.quotaReturns(t)
				p.sweeps(t)
				if code, msg := p.suggest(); code != http.StatusConflict {
					t.Errorf("a suggestion for the waiting run = %d %s", code, msg)
				}
				if after := p.state(t); after != before {
					t.Fatalf("a returned model changed the owner's ask:\n got %+v\nwant %+v", after, before)
				}

				if rec := call(t, p.h, http.MethodPost, "/api/workflow-runs/"+p.run+"/reply", `{"text":"Go on."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
					t.Fatalf("owner's answer = %d %s", rec.Code, rec.Body)
				}
				p.reconcile(t)
				if after := p.state(t); after.Status != workflow.Running || after.BlockedBy != "" || after.Waits != 0 || after.Messages == before.Messages {
					t.Errorf("after the owner's answer: %+v", after)
				}
				if w := waitOf(t, p.d, wait); w.Open || w.Reason != "resumed" {
					t.Errorf("model wait after the owner's answer: %+v", w)
				}
			})
		}
	}
	for _, runtime := range []string{"V1", "V2"} {
		t.Run(runtime+" ordinary", func(t *testing.T) {
			t.Parallel()
			p := newParkedAsk(t, runtime)
			carrying(workflow.Move{})(p)
			before := p.state(t)
			wait := openWait(t, p.d, p.run)
			p.quotaReturns(t)
			if after := p.state(t); before.Status != workflow.Waiting || after.Status != workflow.Running || after.Messages != before.Messages+1 {
				t.Errorf("an ordinary ask about models: before %+v, after %+v", before, after)
			}
			if w := waitOf(t, p.d, wait); w.Open || w.Reason != "ask_resolved" {
				t.Errorf("its model wait: %+v", w)
			}
		})
	}
}

// A run that works on with an owner-only ask made ahead is resumed when a model returns, by the
// sweep or by its own next suggestion, from each status its model wait can be in. The ask stays
// open, with its text and reason, and the step it is for waits on the owner.
func TestReturnedModelKeepsAnOwnerOnlyAskAhead(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ runtime, name, status string }{
		{"V1", "sweep", workflow.Running}, {"V2", "sweep", workflow.Running},
		{"V1", "suggestion", workflow.Running}, {"V2", "suggestion", workflow.Running},
		{"V1", "stalled", workflow.Stalled}, {"V2", "stalled", workflow.Stalled},
		{"V2", "refused by the gateway", workflow.WaitingQuota},
	} {
		t.Run(c.runtime+" "+c.name, func(t *testing.T) {
			t.Parallel()
			p := newParkedAsk(t, c.runtime)
			p.move(workflow.Move{Move: "ask", ForStep: p.next, Note: "Which model group should check it?", BlockedBy: "money"})
			if c.status != workflow.Running {
				setRun(t, p.d, p.run, "status = $2", c.status) // the watchdogs that set these need a silent host or gateway
			}
			before := p.state(t)
			if before.Status != c.status || before.BlockedBy != "money" || before.Waits != 1 {
				t.Fatalf("setup: %+v", before)
			}
			want := before
			want.Status, want.Waits = workflow.Running, 0
			if c.name == "suggestion" {
				if _, err := p.d.Owner.Exec(t.Context(), `UPDATE usage_readings SET used_pct = 10, last_observed = now()`); err != nil {
					t.Fatal(err)
				}
				if code, msg := p.suggest(); code != http.StatusOK || strings.Contains(msg, "No eligible model") {
					t.Fatalf("suggestion = %d %s", code, msg)
				}
			} else {
				p.quotaReturns(t)
				want.Messages++
			}
			p.sweeps(t)
			if after := p.state(t); after != want {
				t.Fatalf("a returned model changed the owner's ask ahead:\n got %+v\nwant %+v", after, want)
			}
			p.move(workflow.Move{Move: "next", Summary: "Built."})
			if after := p.state(t); after.Status != workflow.Waiting || after.BlockedBy != "money" || after.Note != before.Note {
				t.Errorf("its step reached: %+v", after)
			}
		})
	}
}
