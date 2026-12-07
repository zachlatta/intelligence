package web

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// runPageDemo is a throwaway run seeded for the run page: steps, an orchestrator with sub-agents
// whose transcripts hold messages and tool calls, and the moves between the steps.
type runPageDemo struct {
	Live, Ask string // a run on its build step, and one waiting on a sign-off
	Host      string
	reg       *fleet.Registry
	seq       map[string]int
}

// tool is a tool_call item of type kind with detail.
func demoTool(name, status string, detail map[string]any) string {
	b, _ := json.Marshal(map[string]any{"type": "tool_call", "name": name, "status": status, "detail": detail})
	return string(b)
}

func demoText(kind, text string) string {
	b, _ := json.Marshal(map[string]any{"type": kind, "text": text})
	return string(b)
}

// add appends items to agent's transcript, each a second after the last.
func (d *runPageDemo) add(ctx context.Context, agent string, at time.Time, items ...string) error {
	entries := make([]hostclient.TranscriptEntry, 0, len(items))
	for i, it := range items {
		d.seq[agent]++
		n := d.seq[agent]
		entries = append(entries, hostclient.TranscriptEntry{SeqStart: n, SeqEnd: n, Provider: "claude",
			At: at.Add(time.Duration(i) * time.Second), Item: json.RawMessage(it)})
	}
	return d.reg.StoreTranscript(ctx, hostclient.TranscriptBatch{Host: d.Host, AgentID: agent, Epoch: "ep-" + agent,
		Replace: d.seq[agent] == len(items), Entries: entries}, time.Now())
}

// replace rewrites agent's last entry (a tool call that finished, or a message that grew).
func (d *runPageDemo) replace(ctx context.Context, agent string, at time.Time, item string) error {
	n := d.seq[agent]
	return d.reg.StoreTranscript(ctx, hostclient.TranscriptBatch{Host: d.Host, AgentID: agent, Epoch: "ep-" + agent,
		Entries: []hostclient.TranscriptEntry{{SeqStart: n, SeqEnd: n, Provider: "claude", At: at, Item: json.RawMessage(item)}}}, time.Now())
}

// seedRunPageDemo seeds the demo runs on host-1 of h's account.
func seedRunPageDemo(t *testing.T, d dbtest.DB, h *testServer) *runPageDemo {
	t.Helper()
	ctx := t.Context()
	stream := openStream(t, h, "host-1")
	now := time.Now()
	ago := func(m float64) time.Time { return now.Add(-time.Duration(m * float64(time.Minute))) }
	rep := wfReport()
	rep.Paseo.Workspaces = append(rep.Paseo.Workspaces,
		hostclient.Workspace{ID: "ws-live", Name: "checkout-retries", Kind: "worktree", Status: "running", Directory: "/w/shop-checkout-retries", Project: "example/shop", Branch: "checkout-retries", ProjectRoot: "/w/shop"},
		hostclient.Workspace{ID: "ws-ask", Name: "rate-limits", Kind: "worktree", Status: "running", Directory: "/w/shop-rate-limits", Project: "example/shop", Branch: "rate-limits", ProjectRoot: "/w/shop"})
	rep.Paseo.Agents = append(rep.Paseo.Agents,
		hostclient.Agent{ID: "orch-live", WorkspaceID: "ws-live", Title: "Orchestrator · Retry failed checkout payments", Provider: "claude", Model: "claude-opus-5-5", Status: "running", CreatedAt: ago(42)},
		hostclient.Agent{ID: "plan-live", ParentID: "orch-live", WorkspaceID: "ws-live", Title: "Planner · step 1", Provider: "claude", Model: "claude-opus-5-5", Status: "idle", CreatedAt: ago(41)},
		hostclient.Agent{ID: "build-live", ParentID: "orch-live", WorkspaceID: "ws-live", Title: "Builder · step 2", Provider: "claude", Model: "claude-opus-5-5", Status: "running", CreatedAt: ago(30)},
		hostclient.Agent{ID: "orch-ask", WorkspaceID: "ws-ask", Title: "Orchestrator · Per-account API rate limits", Provider: "claude", Model: "claude-opus-5-5", Status: "idle", CreatedAt: ago(95)},
		hostclient.Agent{ID: "review-ask", ParentID: "orch-ask", WorkspaceID: "ws-ask", Title: "Reviewer · step 3", Provider: "codex", Model: "gpt-6.2-sol", Status: "idle", CreatedAt: ago(50)})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	def := workflow.Starting
	def.Host = "host-1"
	def.Trigger = workflow.TriggerTask
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/shop"}
	def.Steps = []workflow.Step{
		{ID: "plan", Kind: workflow.KindStep, Title: "Plan the change", Instructions: "Read the code and write a plan."},
		{ID: "build", Kind: workflow.KindStep, Title: "Build and test", Instructions: "Make the change test-first."},
		{ID: "review", Kind: workflow.KindGate, Title: "Independent review", Instructions: "Review the diff."},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask for sign-off.", RequireHumanSignoff: true},
		{ID: "land", Kind: workflow.KindStep, Title: "Land on main", Instructions: "Merge and deploy."},
	}
	wfID := createWorkflow(t, h, def)
	if _, err := d.Owner.Exec(ctx, `UPDATE workflows SET name = 'Factory Task' WHERE id = $1`, wfID); err != nil {
		t.Fatal(err)
	}
	var acct int64
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM workflows WHERE id = $1`, wfID).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	newRun := func(title, input, status, ws, branch, orch string, step int, started time.Time, note string) string {
		t.Helper()
		var id string
		if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, task_summary, input, status, step,
				repo, branch, workspace_id, workspace_title, orchestrator_id, note, project_selected, created_at, updated_at)
			SELECT $1, w.id, w.version, 'host-1', $3, $3, $4, $5, $6, 'example/shop', $7, $8, $7, $9, $10, true, $11, $11
			FROM workflows w WHERE w.id = $2 RETURNING id::text`,
			acct, wfID, title, input, status, step, branch, ws, orch, note, started).Scan(&id); err != nil {
			t.Fatalf("seed run %q: %v", title, err)
		}
		return id
	}
	event := func(run, kind string, step, to *int, text string, at time.Time) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step, text) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			run, acct, at, kind, step, to, text); err != nil {
			t.Fatal(err)
		}
	}
	n := func(i int) *int { return &i }

	live := newRun("Retry failed checkout payments with backoff", "When a card payment fails with a retryable error, retry it with exponential backoff (at most 3 tries) and show the customer a clear message. Add tests.",
		workflow.Running, "ws-live", "checkout-retries", "orch-live", 1, ago(43), "")
	event(live, "started", nil, nil, "", ago(43))
	event(live, "project", nil, nil, "/w/shop", ago(42.8))
	event(live, "workspace", nil, nil, "checkout-retries", ago(42.5))
	event(live, "next", n(0), n(1), "Plan written: retry in the payment worker, idempotency key per attempt, 3 tries with jittered backoff.", ago(31))
	event(live, "status", n(1), nil, "Writing the failing retry test · builder", ago(29))
	event(live, "status", n(1), nil, "Running the payment worker tests · builder", ago(1))
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET current_activity = 'Running the payment worker tests', activity_updated_at = $2 WHERE id = $1`, live, ago(1)); err != nil {
		t.Fatal(err)
	}

	ask := newRun("Per-account API rate limits", "Add per-account rate limits to the public API, with a 429 and a Retry-After header.",
		workflow.Waiting, "ws-ask", "rate-limits", "orch-ask", 3, ago(96),
		"The change is ready for sign-off.\n\n- Token bucket per account in Redis, 600 requests a minute by default\n- `429 Too Many Requests` with `Retry-After`\n- Review passed with no blocking findings\n\nApprove to land it on main, or reply with changes.")
	event(ask, "started", nil, nil, "", ago(96))
	event(ask, "project", nil, nil, "/w/shop", ago(95.8))
	event(ask, "workspace", nil, nil, "rate-limits", ago(95.5))
	event(ask, "next", n(0), n(1), "Plan: token bucket per account, limits in config.", ago(80))
	event(ask, "next", n(1), n(2), "Built and tested: 14 new tests pass.", ago(52))
	event(ask, "back", n(2), n(1), "Review: Retry-After is missing on the burst path.", ago(45))
	event(ask, "next", n(1), n(2), "Fixed: Retry-After on every 429.", ago(30))
	event(ask, "next", n(2), n(3), "Review passed: no blocking findings.", ago(12))
	event(ask, "ask", n(3), nil, "The change is ready for sign-off.", ago(11))

	demo := &runPageDemo{Live: live, Ask: ask, Host: "host-1", reg: fleet.New(d.Owner), seq: map[string]int{}}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(demo.add(ctx, "orch-live", ago(42.4),
		demoText("user_message", "You are the orchestrator of this run. Work through the steps in order: plan, build, review, sign-off, land."),
		demoText("assistant_message", "Starting with the plan. I'll launch a planner to read the payment worker and its tests."),
		demoTool("Agent", "completed", map[string]any{"type": "sub_agent", "subAgentType": "Planner", "description": "Read `internal/payments` and plan retries with backoff."}),
	))
	must(demo.add(ctx, "orch-live", ago(31),
		demoText("assistant_message", "The plan is solid: retries live in the payment worker, each attempt gets its own idempotency key. Moving to **Build and test**."),
		demoTool("Bash", "completed", map[string]any{"type": "shell", "command": "intelligence workflow next --summary \"Plan written\"", "output": "Moved to step 2: Build and test", "exitCode": 0}),
		demoTool("Agent", "running", map[string]any{"type": "sub_agent", "subAgentType": "Builder", "description": "Make the change test-first; run `go test ./internal/payments/...`."}),
	))
	must(demo.add(ctx, "plan-live", ago(41),
		demoText("user_message", "Read internal/payments and plan retries with exponential backoff."),
		demoTool("Grep", "completed", map[string]any{"type": "search", "toolName": "grep", "query": "func Charge", "numFiles": 3, "numMatches": 5, "content": "internal/payments/worker.go:42\ninternal/payments/stripe.go:18\ninternal/payments/fake.go:9"}),
		demoTool("Read", "completed", map[string]any{"type": "read", "filePath": "internal/payments/worker.go", "content": "func (w *Worker) Charge(ctx context.Context, o Order) error {\n\treturn w.gateway.Charge(ctx, o.ID, o.Total)\n}"}),
		demoText("assistant_message", "Plan:\n\n1. Add `retryable(err)` for card network timeouts and 5xx.\n2. Retry up to 3 times with jittered exponential backoff.\n3. Use a fresh idempotency key per attempt.\n4. Show the customer \"We couldn't charge your card, we'll try again\"."),
	))
	must(demo.add(ctx, "build-live", ago(30),
		demoText("user_message", "Make the change test-first; run go test ./internal/payments/... when done."),
		demoText("reasoning", "Start with a failing test: a gateway fake that fails twice with a timeout, then succeeds."),
		demoTool("Write", "completed", map[string]any{"type": "write", "filePath": "internal/payments/retry_test.go", "content": "func TestChargeRetriesTimeouts(t *testing.T) {\n\tg := &fakeGateway{fail: 2}\n\tw := Worker{gateway: g}\n\tif err := w.Charge(ctx, order); err != nil {\n\t\tt.Fatal(err)\n\t}\n\tif g.calls != 3 {\n\t\tt.Fatalf(\"calls = %d, want 3\", g.calls)\n\t}\n}"}),
		demoTool("Bash", "completed", map[string]any{"type": "shell", "command": "go test ./internal/payments/ -run TestChargeRetries", "output": "--- FAIL: TestChargeRetriesTimeouts\n    retry_test.go:8: calls = 1, want 3\nFAIL", "exitCode": 1}),
		demoText("assistant_message", "The test fails as expected (1 call, want 3). Adding the retry loop."),
		demoTool("Edit", "completed", map[string]any{"type": "edit", "filePath": "internal/payments/worker.go", "unifiedDiff": "@@ -40,3 +40,14 @@\n func (w *Worker) Charge(ctx context.Context, o Order) error {\n-\treturn w.gateway.Charge(ctx, o.ID, o.Total)\n+\tvar err error\n+\tfor attempt := range 3 {\n+\t\tif err = w.gateway.Charge(ctx, o.Key(attempt), o.Total); !retryable(err) {\n+\t\t\treturn err\n+\t\t}\n+\t\tw.sleep(backoff(attempt))\n+\t}\n+\treturn err\n }"}),
		demoTool("Bash", "running", map[string]any{"type": "shell", "command": "go test ./internal/payments/...", "output": ""}),
	))
	must(demo.add(ctx, "orch-ask", ago(95),
		demoText("user_message", "You are the orchestrator of this run."),
		demoText("assistant_message", "Planning, then building per-account limits."),
	))
	must(demo.add(ctx, "orch-ask", ago(12),
		demoText("assistant_message", "Review passed. Asking Zach for sign-off before landing."),
		demoTool("Bash", "completed", map[string]any{"type": "shell", "command": "intelligence workflow ask --note-file signoff.md", "output": "Asked; the run waits for a reply.", "exitCode": 0}),
	))
	must(demo.add(ctx, "review-ask", ago(20),
		demoText("user_message", "Review the diff on rate-limits against main."),
		demoTool("Bash", "completed", map[string]any{"type": "shell", "command": "git diff main...HEAD --stat", "output": " api/ratelimit.go      | 88 +++++++\n api/ratelimit_test.go | 141 ++++++++++\n 2 files changed, 229 insertions(+)", "exitCode": 0}),
		demoText("assistant_message", "No blocking findings. `Retry-After` is set on every 429, including the burst path."),
	))
	return demo
}

// TestRunPageBrowser seeds throwaway runs (one working on its build step, one waiting on a
// sign-off), serves the app and runs RUN_PAGE_SCRIPT (a Python browser driver) against their
// pages, for the What's New demo and reviews: RUN_PAGE_SCRIPT=driver.py RUN_PAGE_OUT=dir go test
// -run TestRunPageBrowser ./internal/web. The script gets the URL, the session cookie's name and
// value, the output directory, and the two runs' ids. While it runs, the live run's builder keeps
// writing to its transcript.
func TestRunPageBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("RUN_PAGE_SCRIPT")
	if script == "" {
		t.Skip("RUN_PAGE_SCRIPT not set")
	}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	demo := seedRunPageDemo(t, d, h)
	srv := serve(t, h)
	out := os.Getenv("RUN_PAGE_OUT")
	if out == "" {
		out = t.TempDir()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		steps := []func(at time.Time) error{
			func(at time.Time) error {
				return demo.replace(ctx, "build-live", at, demoTool("Bash", "completed", map[string]any{"type": "shell", "command": "go test ./internal/payments/...", "output": "ok  \texample/shop/internal/payments\t0.412s", "exitCode": 0}))
			},
			func(at time.Time) error {
				return demo.add(ctx, "build-live", at, demoText("assistant_message", "All payment tests pass. Next: the customer-facing message when every retry fails."))
			},
			func(at time.Time) error {
				return demo.add(ctx, "build-live", at, demoTool("Read", "completed", map[string]any{"type": "read", "filePath": "web/checkout/errors.ts", "offset": 1, "limit": 40, "content": "export const messages = {\n  card_declined: \"Your card was declined.\",\n};"}))
			},
			func(at time.Time) error {
				return demo.add(ctx, "build-live", at, demoTool("Edit", "running", map[string]any{"type": "edit", "filePath": "web/checkout/errors.ts", "unifiedDiff": "@@ -1,3 +1,4 @@\n export const messages = {\n   card_declined: \"Your card was declined.\",\n+  charge_retrying: \"We couldn't charge your card yet; we'll try again in a moment.\",\n };"}))
			},
			func(at time.Time) error {
				return demo.replace(ctx, "build-live", at, demoTool("Edit", "completed", map[string]any{"type": "edit", "filePath": "web/checkout/errors.ts", "unifiedDiff": "@@ -1,3 +1,4 @@\n export const messages = {\n   card_declined: \"Your card was declined.\",\n+  charge_retrying: \"We couldn't charge your card yet; we'll try again in a moment.\",\n };"}))
			},
			func(at time.Time) error {
				return demo.add(ctx, "build-live", at, demoTool("Bash", "running", map[string]any{"type": "shell", "command": "bun test web/checkout", "output": ""}))
			},
			func(at time.Time) error {
				return demo.replace(ctx, "build-live", at, demoTool("Bash", "completed", map[string]any{"type": "shell", "command": "bun test web/checkout", "output": " 12 pass\n 0 fail", "exitCode": 0}))
			},
			func(at time.Time) error {
				return demo.add(ctx, "orch-live", at, demoText("assistant_message", "The builder is done: retries with backoff, a clear message, and every test passes. Moving to **Independent review**."))
			},
			func(at time.Time) error { // the move, as the engine makes it: an event, the run's step, and the wake
				if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step, text)
					SELECT id, account_id, $2, 'next', 1, 2, 'Built and tested: retries with backoff, 15 tests pass.' FROM workflow_runs WHERE id = $1`, demo.Live, at); err != nil {
					return err
				}
				if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET step = 2, current_activity = 'Reviewing the diff', activity_updated_at = $2 WHERE id = $1`, demo.Live, at); err != nil {
					return err
				}
				_, err := d.Owner.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(demo.Live))
				return err
			},
		}
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2500 * time.Millisecond):
			}
			if i >= len(steps) {
				continue
			}
			if err := steps[i](time.Now()); err != nil && ctx.Err() == nil {
				t.Errorf("demo step %d: %v", i, err)
				return
			}
		}
	}()
	cmd := exec.CommandContext(ctx, "python3", script, srv.URL, h.cookie.Name, h.cookie.Value, out, demo.Live, demo.Ask)
	b, err := cmd.CombinedOutput()
	fmt.Println(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("browser capture failed: %v", err)
	}
}
