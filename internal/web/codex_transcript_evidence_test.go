package web

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// Synthetic Codex session ids (invented UUIDs, never a real session's).
const (
	codexSessRollout   = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d0e1f" // a rollout file, copied twice (two dates)
	codexSessBare      = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d0e2a" // a file named by the bare UUID
	codexSessSuffixed  = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d0e3b" // only in a rollout name with a suffix after it
	codexSessPrefixed  = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d0e4c" // only at the end of a name that is not a rollout's
	codexSessNoTime    = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d0e5d" // only in a rollout name with no time
	codexSessUpper     = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d0e6e" // only in a rollout name in upper case
	codexSessClaude    = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d0e7f" // only in a Claude project, in a rollout name
	codexSessOtherRun  = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d0e80" // only in another run's transcripts
	codexSessNeverSeen = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d0e91" // in no transcript at all
)

// run_agent_transcripts.client_session is the session a stored name stands for: a bare lower-case
// UUID (any provider), or the UUID ending a Codex rollout name whose date and time are a real
// Gregorian date and clock time. Any other name is still recorded, with its path and session_id as
// the host reported them, and stands for no session.
func TestTranscriptClientSessionNeedsARealRolloutTime(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	ctx := t.Context()
	const u = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d0eaa"
	cases := []struct {
		provider, name string
		want           bool
	}{
		{"codex", "rollout-2026-12-20T10-15-30-" + u, true},
		{"codex", "rollout-2028-02-29T00-00-00-" + u, true}, // a leap year
		{"codex", "rollout-2000-02-29T23-59-59-" + u, true}, // divisible by 400: a leap year
		{"codex", "rollout-2026-04-30T12-00-00-" + u, true}, // a 30-day month's last day
		{"codex", "rollout-2026-01-31T12-00-00-" + u, true}, // a 31-day month's last day
		{"codex", u, true},  // a bare UUID
		{"claude", u, true}, // Claude Code's own names
		{"codex", "rollout-2026-02-29T10-15-30-" + u, false}, // not a leap year
		{"codex", "rollout-1900-02-29T10-15-30-" + u, false}, // divisible by 100, not 400
		{"codex", "rollout-2028-02-30T10-15-30-" + u, false},
		{"codex", "rollout-2026-04-31T10-15-30-" + u, false},
		{"codex", "rollout-2026-13-01T10-15-30-" + u, false},
		{"codex", "rollout-2026-00-10T10-15-30-" + u, false},
		{"codex", "rollout-2026-12-00T10-15-30-" + u, false},
		{"codex", "rollout-2026-12-32T10-15-30-" + u, false},
		{"codex", "rollout-0000-01-01T10-15-30-" + u, false},
		{"codex", "rollout-2026-12-20T24-00-00-" + u, false},
		{"codex", "rollout-2026-12-20T10-60-00-" + u, false},
		{"codex", "rollout-2026-12-20T10-15-60-" + u, false},
		{"codex", "rollout-2026-02-30T24-60-99-" + u, false},
		{"codex", "rollout-2026-12-20T10-15-30-" + u + "-copy", false},
		{"codex", "rollout-2026-12-20-" + u, false},
		{"codex", "rollout-2026-12-20T10-15-30-" + strings.ToUpper(u), false},
		{"codex", "x" + u, false},
		{"claude", "rollout-2026-12-20T10-15-30-" + u, false},
	}
	for i, c := range cases {
		p := fmt.Sprintf(".codex/sessions/intelligence-run-%s/case-%d/%s.jsonl", l.id, i, c.name)
		var got string
		if err := f.d.Owner.QueryRow(ctx, `INSERT INTO run_agent_transcripts (run_id, account_id, host, path, provider, session_id, bytes, sha256, first_copied_at, copied_at)
			SELECT id, account_id, 'host-1', $2, $3, $4, 1, $5, now(), now() FROM workflow_runs WHERE id = $1
			RETURNING client_session`, l.id, p, c.provider, c.name, strings.Repeat("c", 64)).Scan(&got); err != nil {
			t.Fatalf("%s %s: the row was not kept: %v", c.provider, c.name, err)
		}
		if want := map[bool]string{true: u, false: ""}[c.want]; got != want {
			t.Errorf("%s %s: client_session %q, want %q", c.provider, c.name, got, want)
		}
	}
}

// A V2 run's Codex agents write their sessions as rollout-<date>T<time>-<UUID>.jsonl, and the
// gateway keeps the UUID Codex sends as its session-id. Through the actual runner copy at a
// checkpoint and at the container's removal, gateway_request_agents.session_in_transcripts finds
// the request's session in a valid rollout name or a bare-UUID name, and nowhere else: not after a
// suffix, a foreign prefix, a malformed or upper-case name, another provider's file or another
// run's. A session copied twice is still one row per request, transcript evidence never makes a
// request's agent known, and the run's and logins' totals, reasoning tokens included, stay whole.
func TestV2CodexRolloutTranscriptsMatchGatewaySessions(t *testing.T) {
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

	// The container's home: synthetic session files, with nothing in them a real session holds.
	home := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "home")
	write := func(rel string) {
		t.Helper()
		p := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"type":"session_meta"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".codex/sessions/2026/12/20/rollout-2026-12-20T10-15-30-" + codexSessRollout + ".jsonl")
	write(".codex/sessions/2026/12/21/rollout-2026-12-21T08-00-00-" + codexSessRollout + ".jsonl")
	write(".codex/sessions/2026/12/20/" + codexSessBare + ".jsonl")
	write(".codex/sessions/2026/12/20/rollout-2026-12-20T10-15-30-" + codexSessSuffixed + "-copy.jsonl")
	write(".codex/sessions/2026/12/20/notes-2026-12-20T10-15-30-" + codexSessPrefixed + ".jsonl")
	write(".codex/sessions/2026/12/20/rollout-2026-12-20-" + codexSessNoTime + ".jsonl")
	write(".codex/sessions/2026/12/20/rollout-2026-12-20T10-15-30-" + strings.ToUpper(codexSessUpper) + ".jsonl")
	write(".claude/projects/-work-app/rollout-2026-12-20T10-15-30-" + codexSessClaude + ".jsonl")

	// Another run of the account copied a transcript of a session this run's guest sends.
	var otherRun string
	if err := g.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, created_at, updated_at)
		SELECT account_id, workflow_id, version, host, 'other', 'in', 'running', 'container', now(), now() FROM workflow_runs WHERE id = $1
		RETURNING id::text`, run).Scan(&otherRun); err != nil {
		t.Fatal(err)
	}
	if _, err := g.d.Owner.Exec(ctx, `INSERT INTO run_agent_transcripts (run_id, account_id, host, path, provider, session_id, bytes, sha256, first_copied_at, copied_at)
		VALUES ($1, $2, 'host-a', $3, 'codex', $4, 1, $5, now(), now())`, otherRun, acct,
		".codex/sessions/intelligence-run-"+otherRun+"/2026/12/20/rollout-2026-12-20T10-15-30-"+codexSessOtherRun+".jsonl",
		"rollout-2026-12-20T10-15-30-"+codexSessOtherRun, strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}

	var login string
	if err := g.d.Owner.QueryRow(ctx, `INSERT INTO broker_provider_logins (account_id, provider, login, sealed, access_expires_at, enrolled_at, updated_at)
		VALUES ($1, 'codex', 'codex@example.com', '\x00', now(), now(), now()) RETURNING id::text`, acct).Scan(&login); err != nil {
		t.Fatal(err)
	}
	// The run's requests: each session once, the rollout's twice (a retried call), and a Claude
	// request with the session of the file in the Claude project.
	requests := []struct{ provider, session string }{
		{"codex", codexSessRollout}, {"codex", codexSessRollout}, {"codex", codexSessBare},
		{"codex", codexSessSuffixed}, {"codex", codexSessPrefixed}, {"codex", codexSessNoTime},
		{"codex", codexSessUpper}, {"codex", codexSessClaude}, {"codex", codexSessOtherRun},
		{"codex", codexSessNeverSeen}, {"claude", codexSessClaude},
	}
	for i, r := range requests {
		if _, err := g.d.Owner.Exec(ctx, `INSERT INTO gateway_requests (account_id, run_id, host, provider, login_id, status, input_tokens, output_tokens,
			reasoning_tokens, started_at, client_session, client_session_state)
			VALUES ($1, $2, 'host-a', $3, $4, 200, 100, 10, 7, now() + make_interval(secs => $5), $6, 'uuid')`,
			acct, run, r.provider, login, i, r.session); err != nil {
			t.Fatal(err)
		}
	}
	evidence := func(when string, want string) {
		t.Helper()
		code, res := sqlPost(t, g.h, q(`SELECT a.provider, g.client_session, a.agent_evidence, a.unknown_reason, a.session_in_transcripts
			FROM gateway_request_agents a JOIN gateway_requests g ON g.id = a.request_id
			WHERE a.run_id = '`+run+`' AND g.client_session <> '' ORDER BY a.request_id`))
		if code != http.StatusOK {
			t.Fatalf("%s: gateway_request_agents: %d %s", when, code, res.Error)
		}
		var got []string
		for _, r := range res.Rows {
			got = append(got, rowText(r))
		}
		if strings.Join(got, "\n") != want {
			t.Fatalf("%s: gateway_request_agents\n got:\n%s\nwant:\n%s", when, strings.Join(got, "\n"), want)
		}
	}
	row := func(provider, session string, in bool) string {
		v := "false"
		if in {
			v = "true"
		}
		return provider + " " + session + " unknown session_not_reported " + v
	}
	none := []string{}
	for _, r := range requests {
		none = append(none, row(r.provider, r.session, false))
	}
	evidence("before any copy", strings.Join(none, "\n"))

	want := strings.Join([]string{
		row("codex", codexSessRollout, true),
		row("codex", codexSessRollout, true),
		row("codex", codexSessBare, true),
		row("codex", codexSessSuffixed, false),
		row("codex", codexSessPrefixed, false),
		row("codex", codexSessNoTime, false),
		row("codex", codexSessUpper, false),
		row("codex", codexSessClaude, false),
		row("codex", codexSessOtherRun, false),
		row("codex", codexSessNeverSeen, false),
		row("claude", codexSessClaude, false),
	}, "\n")

	// A checkpoint copies them out of the container.
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint" {
		t.Fatalf("after next host-a ran %v", kinds)
	}
	// The copies keep their rollout names and paths; the record keeps the name as the session id.
	var paths, sessionIDs string
	if err := g.d.Owner.QueryRow(ctx, `SELECT string_agg(path, '|' ORDER BY path), string_agg(session_id, '|' ORDER BY path)
		FROM run_agent_transcripts WHERE run_id = $1 AND provider = 'codex'`, run).Scan(&paths, &sessionIDs); err != nil {
		t.Fatal(err)
	}
	wantPath := ".codex/sessions/intelligence-run-" + run + "/2026/12/20/rollout-2026-12-20T10-15-30-" + codexSessRollout + ".jsonl"
	if !strings.Contains(paths, wantPath) || !strings.Contains(sessionIDs, "rollout-2026-12-20T10-15-30-"+codexSessRollout) {
		t.Fatalf("recorded codex transcripts %q as %q", paths, sessionIDs)
	}
	if _, err := os.Stat(filepath.Join(g.copies, filepath.FromSlash(wantPath))); err != nil {
		t.Fatalf("the host's copy: %v", err)
	}
	evidence("after the checkpoint", want)

	// The run ends: the container's removal copies them again, and its home goes.
	if code, msg := g.sockMove(run, orch, `{"move":"done","summary":"checked"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_remove" {
		t.Fatalf("after done host-a ran %v", kinds)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("the container's home is still there: %v", err)
	}
	evidence("after the container's removal", want)

	// One row per request, and the totals (reasoning tokens once each) are gateway_requests' own.
	code, res := sqlPost(t, g.h, q(`SELECT
			(SELECT count(*) FROM gateway_request_agents WHERE run_id = '`+run+`'),
			(SELECT count(*) FROM gateway_requests WHERE run_id = '`+run+`'),
			(SELECT sum(reasoning_tokens) FROM run_gateway_agent_usage WHERE run_id = '`+run+`'),
			(SELECT sum(reasoning_tokens) FROM gateway_requests WHERE run_id = '`+run+`'),
			(SELECT sum(total_tokens) FROM gateway_attribution_totals WHERE run_id = '`+run+`' AND login_id = '`+login+`'),
			(SELECT sum(input_tokens + output_tokens) FROM gateway_requests WHERE run_id = '`+run+`' AND login_id = '`+login+`')`))
	if code != http.StatusOK || len(res.Rows) != 1 {
		t.Fatalf("totals: %d %s", code, res.Error)
	}
	r := res.Rows[0]
	if r[0] != r[1] || r[0] != float64(len(requests)) || r[2] != r[3] || r[2] != float64(7*len(requests)) || r[4] != r[5] || r[4] != float64(110*len(requests)) {
		t.Fatalf("totals do not reconcile: %v", r)
	}
}
