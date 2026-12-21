package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Synthetic Antigravity session ids (invented UUIDs, never a real session's) and content markers
// that must never leave a copy: not into a log, a command's result, a row or another run's copy.
const (
	agyShared  = "5c0ffee0-1a2b-4c3d-8e4f-5a6b7c8d9e01" // in both runs, and the host's own
	agyFirst   = "5c0ffee0-1a2b-4c3d-8e4f-5a6b7c8d9e12" // only in the first run
	agySecond  = "5c0ffee0-1a2b-4c3d-8e4f-5a6b7c8d9e23" // only in the second run
	agyTrunc   = "5c0ffee0-1a2b-4c3d-8e4f-5a6b7c8d9e34" // only a truncated transcript
	agyContent = "synthetic-agy-turn-text"
	agyCred    = "synthetic-agy-credential"
	agyHostOwn = "synthetic-host-own-session"
)

// agyHome writes a run container's Antigravity state: each session's full transcript (marked with
// mark), and the state around it that must stay in the container.
func agyHome(t *testing.T, home, mark string, sessions ...string) {
	t.Helper()
	w := func(rel, body string) {
		t.Helper()
		p := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range sessions {
		w(".gemini/antigravity-cli/brain/"+s+"/.system_generated/logs/transcript_full.jsonl", `{"type":"user","content":"`+agyContent+"-"+mark+`"}`+"\n")
		w(".gemini/antigravity-cli/brain/"+s+"/.system_generated/logs/transcript.jsonl", `{"truncated":"`+agyContent+`"}`+"\n")
		w(".gemini/antigravity-cli/brain/"+s+"/.system_generated/chunks/0001.json", `{"chunk":"`+agyContent+`"}`)
		w(".gemini/antigravity-cli/annotations/"+s+".pbtxt", `title: "`+agyContent+`"`)
	}
	w(".gemini/antigravity-cli/brain/"+agyTrunc+"/.system_generated/logs/transcript.jsonl", `{"truncated":"`+agyContent+`"}`+"\n")
	w(".gemini/antigravity-cli/antigravity-oauth-token", agyCred)
	w(".gemini/antigravity-cli/conversation_summaries.db", "SQLite format 3 "+agyContent)
	w(".gemini/settings.json", `{"token":"`+agyCred+`"}`)
	w(".claude/projects/-work-app/s1.jsonl", `{"type":"user","message":"claude control"}`+"\n")
	w(".codex/sessions/2026/12/20/rollout-2026-12-20T10-15-30-"+codexSessBare+".jsonl", `{"type":"session_meta"}`+"\n")
}

// agyRunStarted starts a run of wf on host-a and returns its id, its orchestrator and its
// container's home on the host.
func (g *v2Rig) agyRunStarted(wf string) (run, orch, home string) {
	g.t.Helper()
	run = g.start(wf, "Add a feature")
	g.pass()
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		g.t.Fatalf("host-a ran %v", kinds)
	}
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil {
		g.t.Fatal(err)
	}
	return run, orch, filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "home")
}

// agyRows is a run's run_agent_transcripts rows, in path order: provider, session_id,
// client_session, path, bytes, sha256 and command_id.
func (g *v2Rig) agyRows(run string) []string {
	g.t.Helper()
	rows, err := g.d.Owner.Query(g.t.Context(), `SELECT concat_ws(' ', provider, session_id, client_session, path, bytes, sha256, command_id)
		FROM run_agent_transcripts WHERE run_id = $1 ORDER BY path`, run)
	if err != nil {
		g.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			g.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// captureLogs sends the host runner's log lines to the returned function as well as the test's.
func captureLogs(t *testing.T) (func(*runner.HostConfig, string), func() string) {
	var mu sync.Mutex
	var lines []string
	return func(c *runner.HostConfig, _ string) {
			c.Logf = func(f string, a ...any) {
				mu.Lock()
				lines = append(lines, fmt.Sprintf(f, a...))
				mu.Unlock()
				t.Logf(f, a...)
			}
		}, func() string {
			mu.Lock()
			defer mu.Unlock()
			return strings.Join(lines, "\n")
		}
}

// A V2 run's Antigravity sessions are kept through the actual checkpoint and the container's
// removal, beside the Claude Code and Codex controls: only each session's full transcript, copied to
// the host's own root for them (never its ~/.gemini), one directory per run and session, recorded
// once per copy in run_agent_transcripts with the session's UUID. A second run with a session of
// the same id, and a symlink to the host's own session, take nothing from the first run or the
// host. No transcript text or credential reaches a log, a command, a row or an event, and a
// transcript never makes a gateway request's agent known.
func TestV2AntigravityTranscriptsSurviveCheckpointAndRemoval(t *testing.T) {
	t.Parallel()
	setup, logs := captureLogs(t)
	g := newV2RigWith(t, setup)
	ctx := t.Context()
	// The host's own agy session with the shared id: never touched, never copied.
	hostOwn := filepath.Join(g.copies, ".gemini/antigravity-cli/brain", agyShared, ".system_generated/logs/transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(hostOwn), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostOwn, []byte(agyHostOwn+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))

	run1, orch1, home1 := g.agyRunStarted(wf)
	agyHome(t, home1, "one", agyShared, agyFirst)
	if code, msg := g.sockMove(run1, orch1, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint" {
		t.Fatalf("after next host-a ran %v", kinds)
	}
	var checkpointCmd, removeCmd string
	if err := g.d.Owner.QueryRow(ctx, `SELECT id FROM commands WHERE kind = 'run_container_checkpoint' AND args->>'runId' = $1`, run1).Scan(&checkpointCmd); err != nil {
		t.Fatal(err)
	}
	copyOf := func(run, session string) string {
		b, err := os.ReadFile(filepath.Join(g.copies, filepath.FromSlash(runner.AntigravityTranscriptPath(run, session))))
		if err != nil {
			t.Fatalf("the host's copy of %s's %s: %v", run, session, err)
		}
		return string(b)
	}
	agyRow := func(run, session, body, cmd string) string {
		return fmt.Sprintf("antigravity %s %s %s %d %s %s", session, session, runner.AntigravityTranscriptPath(run, session), len(body), sha(body), cmd)
	}
	want1 := func(cmd string) []string {
		return []string{
			".claude/projects/intelligence-run-" + run1 + "-work-app/s1.jsonl",
			".codex/sessions/intelligence-run-" + run1 + "/2026/12/20/rollout-2026-12-20T10-15-30-" + codexSessBare + ".jsonl",
			agyRow(run1, agyShared, copyOf(run1, agyShared), cmd),
			agyRow(run1, agyFirst, copyOf(run1, agyFirst), cmd),
		}
	}
	check := func(when, run string, want []string) {
		t.Helper()
		got := g.agyRows(run)
		if len(got) != len(want) {
			t.Fatalf("%s: rows\n%s\nwant\n%s", when, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		for i := range want {
			// The controls: their own provider and path, as before.
			if !strings.Contains(got[i], want[i]) {
				t.Fatalf("%s: row %d\n%s\nwant\n%s", when, i, got[i], want[i])
			}
		}
	}
	check("after the checkpoint", run1, want1(checkpointCmd))
	if !strings.Contains(copyOf(run1, agyShared), agyContent+"-one") {
		t.Fatalf("the first run's copy: %q", copyOf(run1, agyShared))
	}

	// The session grows; the end of the run copies it again before the container goes.
	grown := filepath.Join(home1, ".gemini/antigravity-cli/brain", agyFirst, ".system_generated/logs/transcript_full.jsonl")
	f, err := os.OpenFile(grown, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"model","content":"` + agyContent + `-later"}` + "\n")
	_ = f.Close()
	if code, msg := g.sockMove(run1, orch1, `{"move":"done","summary":"checked"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_remove" {
		t.Fatalf("after done host-a ran %v", kinds)
	}
	if _, err := os.Stat(home1); !os.IsNotExist(err) {
		t.Fatalf("the container's home is still there: %v", err)
	}
	if err := g.d.Owner.QueryRow(ctx, `SELECT id FROM commands WHERE kind = 'run_container_remove' AND args->>'runId' = $1`, run1).Scan(&removeCmd); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(copyOf(run1, agyFirst), agyContent+"-later") {
		t.Fatal("the removal did not copy the grown session")
	}
	check("after the removal", run1, want1(removeCmd))
	before1 := g.agyRows(run1)

	// A second run: the same session id, one of its own, and a symlink to the host's own session.
	run2, orch2, home2 := g.agyRunStarted(wf)
	agyHome(t, home2, "two", agyShared, agySecond)
	if err := os.Symlink(filepath.Dir(filepath.Dir(filepath.Dir(hostOwn))), filepath.Join(home2, ".gemini/antigravity-cli/brain", agyFirst)); err != nil {
		t.Fatal(err)
	}
	if code, msg := g.sockMove(run2, orch2, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint" {
		t.Fatalf("after next host-a ran %v", kinds)
	}
	if code, msg := g.sockMove(run2, orch2, `{"move":"done","summary":"checked"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_remove" {
		t.Fatalf("after done host-a ran %v", kinds)
	}
	var agy2 []string
	for _, r := range g.agyRows(run2) {
		if strings.HasPrefix(r, "antigravity ") {
			agy2 = append(agy2, strings.Fields(r)[1])
		}
	}
	if !slices.Equal(agy2, []string{agyShared, agySecond}) {
		t.Fatalf("the second run's Antigravity sessions: %v", agy2)
	}
	if !slices.Equal(g.agyRows(run1), before1) {
		t.Fatal("the second run changed the first run's records")
	}
	if !strings.Contains(copyOf(run2, agyShared), agyContent+"-two") || !strings.Contains(copyOf(run1, agyShared), agyContent+"-one") {
		t.Fatal("the runs' copies of the shared session bled into each other")
	}
	if b, err := os.ReadFile(hostOwn); err != nil || string(b) != agyHostOwn+"\n" {
		t.Fatalf("the host's own session: %q %v", b, err)
	}

	// The host's transcript directory holds the copies and nothing else of agy's.
	var copied []string
	_ = filepath.WalkDir(g.copies, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(g.copies, p)
		rel = filepath.ToSlash(rel)
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), agyCred) || strings.Contains(string(b), "truncated") || strings.Contains(string(b), "chunk") ||
			strings.Contains(string(b), "SQLite") || strings.Contains(string(b), "title:") {
			t.Errorf("%s holds what must stay in the container", rel)
		}
		if strings.HasPrefix(rel, runner.AntigravityTranscriptRoot+"/") {
			if st, _ := d.Info(); st.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode %v", rel, st.Mode())
			}
			copied = append(copied, rel)
		}
		return nil
	})
	wantCopied := []string{runner.AntigravityTranscriptPath(run1, agyShared), runner.AntigravityTranscriptPath(run1, agyFirst),
		runner.AntigravityTranscriptPath(run2, agyShared), runner.AntigravityTranscriptPath(run2, agySecond)}
	slices.Sort(copied)
	slices.Sort(wantCopied)
	if !slices.Equal(copied, wantCopied) {
		t.Fatalf("copies %v\nwant %v", copied, wantCopied)
	}

	// No transcript text or credential anywhere but the copies.
	for _, mark := range []string{agyContent, agyCred, agyHostOwn} {
		if strings.Contains(logs(), mark) {
			t.Errorf("the host's log holds %q", mark)
		}
		if n := countRows(t, g.d, `SELECT count(*) FROM commands WHERE strpos(coalesce(result::text, '') || args::text || coalesce(error, ''), $1) > 0`, mark); n != 0 {
			t.Errorf("%d commands hold %q", n, mark)
		}
		if n := countRows(t, g.d, `SELECT count(*) FROM run_agent_transcripts t WHERE strpos(t::text, $1) > 0`, mark); n != 0 {
			t.Errorf("%d transcript rows hold %q", n, mark)
		}
		if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events e WHERE strpos(e::text, $1) > 0`, mark); n != 0 {
			t.Errorf("%d run events hold %q", n, mark)
		}
	}

	// The run's authenticated metering stays the gateway's: an agy call sends no session, so the
	// copied transcripts make no agent known and match no request.
	if _, err := g.d.Owner.Exec(ctx, `INSERT INTO gateway_requests (account_id, run_id, host, provider, status, input_tokens, output_tokens, started_at, client_session_state)
		SELECT account_id, id, 'host-a', 'antigravity', 200, 100, 10, now(), 'absent' FROM workflow_runs WHERE id = $1`, run1); err != nil {
		t.Fatal(err)
	}
	code, res := sqlPost(t, g.h, q(`SELECT provider, agent_evidence, unknown_reason, session_in_transcripts, total_tokens
		FROM gateway_request_agents WHERE run_id = '`+run1+`'`))
	if code != http.StatusOK || len(res.Rows) != 1 || rowText(res.Rows[0]) != "antigravity unknown no_session false 110" {
		t.Fatalf("gateway_request_agents: %d %v %s", code, res.Rows, res.Error)
	}
	// And a read-only reader finds each run's sessions by SQL.
	code, res = sqlPost(t, g.h, q(`SELECT session_id, path FROM run_agent_transcripts WHERE run_id = '`+run2+`' AND provider = 'antigravity' ORDER BY path`))
	if code != http.StatusOK || len(res.Rows) != 2 {
		t.Fatalf("read-only SQL: %d %v %s", code, res.Rows, res.Error)
	}
}

// A copy that fails (the host's root for Antigravity copies is not a directory) is logged without
// the transcript, and the checkpoint, the Claude Code and Codex copies and the run go on.
func TestV2AntigravityCopyFailureLeavesTheRunAndControls(t *testing.T) {
	t.Parallel()
	setup, logs := captureLogs(t)
	g := newV2RigWith(t, setup)
	if err := os.MkdirAll(filepath.Join(g.copies, ".intelligence"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.copies, filepath.FromSlash(runner.AntigravityTranscriptRoot)), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run, orch, home := g.agyRunStarted(wf)
	agyHome(t, home, "one", agyFirst)
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint" {
		t.Fatalf("after next host-a ran %v", kinds)
	}
	if _, _, step := g.run(run); step != 1 {
		t.Fatalf("step %d after next", step)
	}
	rows := g.agyRows(run)
	if len(rows) != 2 || !strings.HasPrefix(rows[0], "claude ") || !strings.HasPrefix(rows[1], "codex ") {
		t.Fatalf("rows %v", rows)
	}
	if l := logs(); !strings.Contains(l, "antigravity session "+agyFirst) || strings.Contains(l, agyContent) || strings.Contains(l, agyCred) {
		t.Fatalf("the host's log:\n%s", l)
	}
}

// The server keeps an Antigravity copy only as the host makes it: a lower-case UUID session whose
// path is exactly its run's session directory's full transcript. A report naming another run, a
// path that does not match its session, another file, or a second report of the same path in one
// result is left out, and the rest of the report is kept; a Claude Code or Codex report under the
// Antigravity root is left out too.
func TestAntigravityTranscriptReportsMustNameTheirRunAndSession(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run, _, _ := g.agyRunStarted(wf)
	const other = "0b4f0b1e-1111-4222-8333-9444555588aa"
	ok := runner.AntigravityTranscriptPath(run, agyFirst)
	sha1, sha2 := strings.Repeat("a", 64), strings.Repeat("b", 64)
	files := []runner.TranscriptFile{
		{Provider: "antigravity", SessionID: agyFirst, Path: ok, Bytes: 3, SHA256: sha1},
		{Provider: "antigravity", SessionID: agyFirst, Path: ok, Bytes: 4, SHA256: sha2}, // the same copy again
		{Provider: "antigravity", SessionID: agySecond, Path: runner.AntigravityTranscriptPath(other, agySecond), Bytes: 1, SHA256: sha1},
		{Provider: "antigravity", SessionID: agySecond, Path: ok, Bytes: 1, SHA256: sha1},
		{Provider: "antigravity", SessionID: strings.ToUpper(agySecond), Path: runner.AntigravityTranscriptPath(run, strings.ToUpper(agySecond)), Bytes: 1, SHA256: sha1},
		{Provider: "antigravity", SessionID: agySecond + "-x", Path: runner.AntigravityTranscriptPath(run, agySecond+"-x"), Bytes: 1, SHA256: sha1},
		{Provider: "antigravity", SessionID: agySecond, Path: strings.TrimSuffix(runner.AntigravityTranscriptPath(run, agySecond), "_full.jsonl") + ".jsonl", Bytes: 1, SHA256: sha1},
		{Provider: "antigravity", SessionID: agySecond, Path: ".claude/projects/intelligence-run-" + run + "-work-app/" + agySecond + ".jsonl", Bytes: 1, SHA256: sha1},
		{Provider: "claude", SessionID: agySecond, Path: runner.AntigravityTranscriptPath(run, agySecond), Bytes: 1, SHA256: sha1},
		{Provider: "gemini", SessionID: agySecond, Path: ".gemini/" + agySecond + ".jsonl", Bytes: 1, SHA256: sha1},
		{Provider: "claude", SessionID: "s1", Path: ".claude/projects/intelligence-run-" + run + "-work-app/s1.jsonl", Bytes: 2, SHA256: sha2},
	}
	args, _ := json.Marshal(map[string]string{"runId": run, "reason": "manual"})
	reg := fleet.New(g.d.Owner)
	c, err := reg.Enqueue(ctx, "host-a", hostclient.RunContainerCheckpointKind, args, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	result, _ := json.Marshal(hostclient.CommandResult{RunContainer: &hostclient.RunContainerResult{Checkpoint: &runner.CheckpointResult{Transcripts: files}}})
	if err := reg.UpdateCommand(ctx, "host-a", hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded, Result: result}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := g.h.srv.wf.CommandUpdated(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	got := g.agyRows(run)
	want := []string{
		fmt.Sprintf("claude s1  .claude/projects/intelligence-run-%s-work-app/s1.jsonl 2 %s %s", run, sha2, c.ID),
		fmt.Sprintf("antigravity %s %s %s 3 %s %s", agyFirst, agyFirst, ok, sha1, c.ID),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("recorded\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// run_agent_transcripts keeps an Antigravity row only as its run's own session directory's full
// transcript, named by the session's lower-case UUID (its client_session), and only Antigravity
// rows under that root. Rows from before the migration (Claude Code, Codex) are kept as they were
// when it is applied again, and it still holds.
func TestRunAgentTranscriptsAntigravityRows(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	ctx := t.Context()
	const other = "0b4f0b1e-1111-4222-8333-9444555588aa"
	insert := func(provider, session, path string) (string, error) {
		var cs string
		err := f.d.Owner.QueryRow(ctx, `INSERT INTO run_agent_transcripts (run_id, account_id, host, path, provider, session_id, bytes, sha256, first_copied_at, copied_at)
			SELECT id, account_id, 'host-1', $2, $3, $4, 1, $5, now(), now() FROM workflow_runs WHERE id = $1
			RETURNING client_session`, l.id, path, provider, session, strings.Repeat("c", 64)).Scan(&cs)
		return cs, err
	}
	if _, err := insert("claude", "s1", ".claude/projects/intelligence-run-"+l.id+"-work-app/s1.jsonl"); err != nil {
		t.Fatal(err)
	}
	if _, err := insert("codex", "rollout-2026-12-20T10-15-30-"+codexSessBare, ".codex/sessions/intelligence-run-"+l.id+"/x.jsonl"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := f.d.Owner.Exec(ctx, `DELETE FROM schema_migrations WHERE version LIKE '%_antigravity_run_transcripts'`); err != nil {
			t.Fatal(err)
		}
		if err := db.Migrate(ctx, f.d.Owner); err != nil {
			t.Fatal(err)
		}
	}
	if n := countRows(t, f.d, `SELECT count(*) FROM run_agent_transcripts WHERE run_id = $1 AND provider IN ('claude', 'codex')`, l.id); n != 2 {
		t.Fatalf("%d earlier rows after the migration", n)
	}
	if cs, err := insert("antigravity", agyFirst, runner.AntigravityTranscriptPath(l.id, agyFirst)); err != nil || cs != agyFirst {
		t.Fatalf("a valid Antigravity row: %q %v", cs, err)
	}
	for name, c := range map[string][3]string{
		"another run's path": {"antigravity", agySecond, runner.AntigravityTranscriptPath(other, agySecond)},
		"another session's":  {"antigravity", agySecond, runner.AntigravityTranscriptPath(l.id, agyFirst)},
		"upper case":         {"antigravity", strings.ToUpper(agySecond), runner.AntigravityTranscriptPath(l.id, strings.ToUpper(agySecond))},
		"not a UUID":         {"antigravity", "notes", runner.AntigravityTranscriptPath(l.id, "notes")},
		"the truncated file": {"antigravity", agySecond, strings.TrimSuffix(runner.AntigravityTranscriptPath(l.id, agySecond), "_full.jsonl") + ".jsonl"},
		"elsewhere":          {"antigravity", agySecond, ".gemini/antigravity-cli/brain/" + agySecond + "/.system_generated/logs/transcript_full.jsonl"},
		"claude in its root": {"claude", agySecond, runner.AntigravityTranscriptPath(l.id, agySecond)},
		"codex in its root":  {"codex", agySecond, runner.AntigravityTranscriptPath(l.id, agySecond) + ".x"},
		"another provider":   {"gemini", agySecond, ".gemini/" + agySecond + ".jsonl"},
	} {
		if _, err := insert(c[0], c[1], c[2]); err == nil || !strings.Contains(err.Error(), "check constraint") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// sha is s's SHA-256, in hex.
func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
