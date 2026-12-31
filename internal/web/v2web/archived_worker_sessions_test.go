package v2web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// Synthetic Claude session ids (invented UUIDs, never a real session's).
const (
	archSessOrch    = "3c1d0000-0000-4000-8000-0000000000a1"
	archSessEarly   = "3c1d0000-0000-4000-8000-0000000000b2" // a worker archived between two reads
	archSessLate    = "3c1d0000-0000-4000-8000-0000000000c3" // a worker that came and went on the listing's last page
	archSessUnknown = "3c1d0000-0000-4000-8000-0000000000d4" // no agent of the run ever held it
)

// A V2 run's short-lived workers are archived by their daemon as soon as they finish, often between
// two of the host's reads (each Heartbeat, checkpoint and removal). Through the actual runner and
// server, with the daemon listing archived agents only on a page that asks for them (as Paseo
// does), the host reads every page with archived agents included: a worker archived between two
// reads, and one that came and went on the listing's third page, are still recorded with their
// sessions, so the requests they made become guest-reported evidence. A session no agent of the run
// reported stays unknown, however close in time its request is to a worker's.
func TestV2ArchivedWorkerSessionsAreReported(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run := g.start(wf, "Add a feature")
	g.pass()
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		t.Fatalf("host-a ran %v", kinds)
	}
	var orch string
	var acct int64
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id, account_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch, &acct); err != nil {
		t.Fatal(err)
	}
	withSession := func(a map[string]any, session string) map[string]any {
		a["persistence"] = map[string]any{"sessionId": session, "metadata": map[string]any{"never": "copied"}}
		return a
	}
	// Enough agents with no session yet that the daemon's listing takes three pages.
	agents := func(extra ...map[string]any) []map[string]any {
		out := []map[string]any{withSession(runAgent(orch, ""), archSessOrch)}
		for i := range 420 {
			out = append(out, runAgent(fmt.Sprintf("idle-%03d", i), orch))
		}
		return append(out, extra...)
	}
	sessions := func() string {
		t.Helper()
		var s string
		if err := g.d.Owner.QueryRow(ctx, `SELECT coalesce(string_agg(agent_id || ' ' || parent_id || ' ' || session_id, ',' ORDER BY session_id), '')
			FROM run_agent_sessions WHERE run_id = $1`, run).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	// The first read: the orchestrator alone has a session.
	g.daemon.SetAgents(agents()...)
	if err := g.m.ReportAgentSessions(ctx, run); err != nil {
		t.Fatal(err)
	}
	if got, want := sessions(), orch+"  "+archSessOrch; got != want {
		t.Fatalf("after the first read run_agent_sessions = %q, want %q", got, want)
	}

	// Between the reads: a worker starts, takes a session and is archived by the daemon, and a
	// second one does too, listed after every other agent.
	g.daemon.SetAgents(agents(withSession(runAgent("worker-early", orch), archSessEarly))...)
	pc, err := g.m.Paseo(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.ArchiveAgent(ctx, "worker-early"); err != nil {
		t.Fatal(err)
	}
	late := withSession(runAgent("worker-late", orch), archSessLate)
	late["status"], late["archivedAt"] = "closed", "2026-11-08T12:00:00.000Z"
	g.daemon.SetAgents(agents(late)...)
	if err := g.m.ReportAgentSessions(ctx, run); err != nil {
		t.Fatal(err)
	}
	want := orch + "  " + archSessOrch + ",worker-early " + orch + " " + archSessEarly + ",worker-late " + orch + " " + archSessLate
	if got := sessions(); got != want {
		t.Fatalf("after the second read run_agent_sessions = %q, want %q", got, want)
	}
	// Each page asked for archived agents.
	pages := 0
	for _, r := range g.daemon.Requests("fetch_agents_request") {
		if f, _ := r["filter"].(map[string]any); f["includeArchived"] == true {
			pages++
		}
	}
	if pages != 6 {
		t.Errorf("%d pages asked for archived agents, want all three of each read", pages)
	}

	// The requests: one in each worker's session, and one in a session no agent reported, sent
	// between the two workers' requests.
	for i, s := range []string{archSessOrch, archSessEarly, archSessUnknown, archSessLate} {
		if _, err := g.d.Owner.Exec(ctx, `INSERT INTO gateway_requests (account_id, run_id, host, provider, status, input_tokens, output_tokens,
			started_at, client_session, client_session_state)
			VALUES ($1, $2, 'host-a', 'claude', 200, 100, 10, now() + make_interval(secs => $3), $4, 'uuid')`, acct, run, i, s); err != nil {
			t.Fatal(err)
		}
	}
	code, res := sqlPost(t, g.h, q(`SELECT a.agent_evidence, coalesce(a.agent_id, '-'), a.unknown_reason, a.trusted_scope
		FROM gateway_request_agents a WHERE a.run_id = '`+run+`' ORDER BY a.request_id`))
	if code != http.StatusOK {
		t.Fatalf("gateway_request_agents: %d %s", code, res.Error)
	}
	var got []string
	for _, r := range res.Rows {
		got = append(got, rowText(r))
	}
	wantRows := []string{
		"guest_reported " + orch + "  run",
		"guest_reported worker-early  run",
		"unknown - session_not_reported run",
		"guest_reported worker-late  run",
	}
	if strings.Join(got, "\n") != strings.Join(wantRows, "\n") {
		t.Fatalf("gateway_request_agents\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantRows, "\n"))
	}
}
