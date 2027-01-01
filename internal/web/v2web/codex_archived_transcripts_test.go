package v2web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// Synthetic Codex session ids (invented UUIDs, never a real session's).
const (
	arcSessLive     = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d1a01" // live at the checkpoint, archived before removal
	arcSessArchived = "0193f1a2-7b3c-7d4e-8f50-6a7b8c9d1b02" // archived before the checkpoint
)

// A V2 run's Codex worker whose session Codex archived (its rollout moved to
// ~/.codex/archived_sessions) still has its transcript copied, through the actual runner, at a
// checkpoint and at the container's removal: to the run's own Codex sessions folder, in its name's
// day, where a live rollout's copy is. A rollout archived between the two keeps its one copy and
// row, brought up to date. The copies are evidence the session ran, never which agent sent a
// request: those stay unknown without the guest's agent report.
func TestV2ArchivedCodexRolloutsAreCopied(t *testing.T) {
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
	home := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "home")
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	usage := `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":10}}}}` + "\n"
	liveName := "rollout-2026-12-20T10-15-30-" + arcSessLive + ".jsonl"
	arcName := "rollout-2026-12-19T08-00-00-" + arcSessArchived + ".jsonl"
	write(".codex/sessions/2026/12/20/"+liveName, `{"type":"session_meta"}`+"\n")
	write(".codex/archived_sessions/"+arcName, `{"type":"session_meta"}`+"\n"+usage)
	for i, s := range []string{arcSessLive, arcSessArchived} {
		if _, err := g.d.Owner.Exec(ctx, `INSERT INTO gateway_requests (account_id, run_id, host, provider, status, input_tokens, output_tokens,
			started_at, client_session, client_session_state)
			VALUES ($1, $2, 'host-a', 'codex', 200, 100, 10, now() + make_interval(secs => $3), $4, 'uuid')`, acct, run, i, s); err != nil {
			t.Fatal(err)
		}
	}
	runDir := ".codex/sessions/intelligence-run-" + run
	transcripts := func(when, want string) {
		t.Helper()
		var got string
		if err := g.d.Owner.QueryRow(ctx, `SELECT coalesce(string_agg(path || ' ' || session_id || ' ' || bytes, ',' ORDER BY path), '')
			FROM run_agent_transcripts WHERE run_id = $1 AND provider = 'codex'`, run).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s: run_agent_transcripts\n got: %s\nwant: %s", when, got, want)
		}
		code, res := sqlPost(t, g.h, q(`SELECT a.agent_evidence, a.unknown_reason, a.session_in_transcripts
			FROM gateway_request_agents a WHERE a.run_id = '`+run+`' ORDER BY a.request_id`))
		if code != http.StatusOK {
			t.Fatalf("%s: gateway_request_agents: %d %s", when, code, res.Error)
		}
		var rows []string
		for _, r := range res.Rows {
			rows = append(rows, rowText(r))
		}
		if strings.Join(rows, ",") != "unknown session_not_reported true,unknown session_not_reported true" {
			t.Fatalf("%s: gateway_request_agents %v", when, rows)
		}
	}
	arcRow := runDir + "/2026/12/19/" + arcName + " " + strings.TrimSuffix(arcName, ".jsonl") + " " + itoa(len(`{"type":"session_meta"}`+"\n"+usage))

	// The checkpoint copies the live rollout and the archived one.
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint" {
		t.Fatalf("after next host-a ran %v", kinds)
	}
	transcripts("after the checkpoint", arcRow+","+runDir+"/2026/12/20/"+liveName+" "+strings.TrimSuffix(liveName, ".jsonl")+" 24")

	// The live worker's turn completes and Codex archives its rollout.
	grown := `{"type":"session_meta"}` + "\n" + usage + usage
	write(".codex/sessions/2026/12/20/"+liveName, grown)
	if err := os.Rename(filepath.Join(home, ".codex/sessions/2026/12/20", liveName), filepath.Join(home, ".codex/archived_sessions", liveName)); err != nil {
		t.Fatal(err)
	}
	// The run kept a Go module cache in its checkout, as the go command leaves one: directories
	// 0555. Its removal (the host is not root) still takes the whole run directory, and so keeps its
	// transcripts' receipts, which the server takes only from a removal that succeeded.
	runHome := filepath.Dir(filepath.Dir(home))
	cache := filepath.Join(runHome, "work", "app", ".factory-scratch", "go-mod")
	t.Cleanup(func() { // whatever a failed removal left, writable again for the rig's cleanup
		_ = filepath.WalkDir(cache, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	mod := filepath.Join(cache, "example.com", "mod@v1.0.0")
	if err := os.MkdirAll(mod, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mod, "go.mod"), []byte("module example.com/mod\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{mod, filepath.Dir(mod), cache} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	if code, msg := g.sockMove(run, orch, `{"move":"done","summary":"checked"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_remove" {
		t.Fatalf("after done host-a ran %v", kinds)
	}
	transcripts("after the removal", arcRow+","+runDir+"/2026/12/20/"+liveName+" "+strings.TrimSuffix(liveName, ".jsonl")+" "+itoa(len(grown)))
	// The host's copy is the archived rollout, whole, readable by the host's user alone.
	st, err := os.Stat(filepath.Join(g.copies, runDir, "2026/12/20", liveName))
	if err != nil || st.Size() != int64(len(grown)) || st.Mode().Perm() != 0o600 {
		t.Fatalf("the host's copy: %v %v", st, err)
	}
	if _, err := os.Lstat(runHome); !os.IsNotExist(err) {
		t.Fatalf("the run's directory is still there: %v", err)
	}
	var phase string
	if err := g.d.Owner.QueryRow(ctx, `SELECT status FROM containers WHERE run_id = $1 AND current`, run).Scan(&phase); err != nil || phase != "removed" {
		t.Fatalf("its container is %q (%v)", phase, err)
	}
}
