package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// collected is the run's uploaded collect checkpoint: its head and file kinds ("" when none).
func (g *v2Rig) collected(run string) (string, []string) {
	g.t.Helper()
	rows, err := g.d.Owner.Query(g.t.Context(), `SELECT head, kind FROM run_artifacts
		WHERE run_id = $1 AND reason = 'collect' AND uploaded_at IS NOT NULL`, run)
	if err != nil {
		g.t.Fatal(err)
	}
	defer rows.Close()
	head, kinds := "", []string{}
	for rows.Next() {
		var h, k string
		if err := rows.Scan(&h, &k); err != nil {
			g.t.Fatal(err)
		}
		head, kinds = h, append(kinds, k)
	}
	sort.Strings(kinds)
	return head, kinds
}

// liveCredentials counts run's live run credentials and gateway tokens.
func (g *v2Rig) liveCredentials(run string) (roots, gateway int) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT
		(SELECT count(*) FROM run_credentials WHERE run_id = $1 AND revoked_at IS NULL),
		(SELECT count(*) FROM derived_credentials d JOIN run_credentials c ON c.id = d.run_credential_id WHERE c.run_id = $1 AND d.kind = 'gateway' AND d.revoked_at IS NULL)`,
		run).Scan(&roots, &gateway); err != nil {
		g.t.Fatal(err)
	}
	return roots, gateway
}

// Every end of a V2 run removes its container after a last checkpoint that keeps its final
// commit and its uncommitted work, untracked files included: done, cancel and fail, and a
// container that had already stopped. The run's credentials are revoked the moment it ends, not
// when its container goes.
func TestV2RunEndsCollectTheLastCheckpoint(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"done", "cancel", "fail", "stopped"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			g := newV2Rig(t)
			wf := g.workflow("Collect it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
			run, work := g.startedRun(wf, "Add a feature")
			g.commit(work, "feature.go", "package app\n")
			if err := os.WriteFile(filepath.Join(work, "notes.txt"), []byte("not yet committed\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			head := e2eGit(t, work, "rev-parse", "HEAD")
			want := workflow.Succeeded
			switch end {
			case "done", "stopped":
				g.workMove(run, `{"move":"next","summary":"built"}`)
				g.deliver()
				g.keepsItsWork(run)
				g.accepted(run, "", `{"move":"done","summary":"checked"}`)
			case "cancel":
				if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code/100 != 2 {
					t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
				}
				want = workflow.Canceled
			case "fail":
				if msg := g.move(run, `{"move":"fail","why":"the tests cannot pass"}`); !strings.Contains(msg, "container") {
					t.Fatalf("a V2 fail says what happens to its container: %s", msg)
				}
				want = workflow.Failed
			}
			if status, _, _ := g.run(run); status != want {
				t.Fatalf("after %s the run is %s", end, status)
			}
			if roots, gw := g.liveCredentials(run); roots != 0 || gw != 0 {
				t.Fatalf("after %s: %d live roots, %d live gateway tokens", end, roots, gw)
			}
			if end == "stopped" {
				// The container stops on its own before the host removes it: its runner leaves the
				// last checkpoint in io/collect.
				name, err := runner.ContainerName(run, 0)
				if err != nil {
					t.Fatal(err)
				}
				g.eng.stop(name, true)
			}
			if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_remove" {
				t.Fatalf("after %s host-a ran %v", end, kinds)
			}
			var result json.RawMessage
			if err := g.d.Owner.QueryRow(t.Context(), `SELECT c.result FROM workflow_runs r JOIN commands c ON c.id = r.archive_command
				WHERE r.id = $1 AND c.kind = 'run_container_remove' AND c.status = 'succeeded'`, run).Scan(&result); err != nil {
				t.Fatalf("the removal is not the run's archive command: %v", err)
			}
			if strings.Contains(string(result), "checkpoint_error") || strings.Contains(string(result), "checkpointError") {
				t.Fatalf("the removal's last checkpoint failed: %s", result)
			}
			got, kinds := g.collected(run)
			if got != head || strings.Join(kinds, ",") != "bundle,diff" {
				t.Fatalf("collected %q %v, want %s with its bundle and diff", got, kinds, head)
			}
			if roots, gw := g.liveCredentials(run); roots != 0 || gw != 0 {
				t.Fatalf("after the removal: %d live roots, %d live gateway tokens", roots, gw)
			}
		})
	}
}

// collectCheckpoint posts a collect checkpoint record for run's container with the removal
// command's id in place of a run credential.
func (g *v2Rig) collectCheckpoint(key, run, container, command, reason string) (int, string) {
	g.t.Helper()
	body := fmt.Sprintf(`{"container_id":%q,"reason":%q,"head":%q,"files":[{"kind":"diff","bytes":10,"sha256":%q}]}`,
		container, reason, strings.Repeat("a", 40), strings.Repeat("b", 64))
	rec := call(g.t, anon(g.h), http.MethodPost, "/api/v2/runs/"+run+"/checkpoints", body,
		map[string]string{"Authorization": "Bearer " + key, runner.CollectCommandHeader: command})
	return rec.Code, rec.Body.String()
}

// The one way to upload after a run's credentials are revoked is narrow: only the run's own
// removal command, only while its host is running it, only from that host, only for the
// container and generation it removes, only once, and only to write the collect checkpoint. It
// reads nothing, and a revoked run credential stays refused.
func TestV2CollectCheckpointNeedsTheRunsActiveRemoval(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	wf := g.workflow("Collect it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run, _ := g.startedRun(wf, "Add a feature")
	container, err := runner.ContainerName(run, 0)
	if err != nil {
		t.Fatal(err)
	}
	var root string
	b, err := os.ReadFile(filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Root string `json:"root"`
	}
	_ = json.Unmarshal(b, &st)
	root = st.Root

	// While the run is live there is no removal to collect for.
	if code, _ := g.collectCheckpoint(g.key, run, container, "00000000-0000-4000-8000-000000000000", "collect"); code/100 == 2 {
		t.Fatalf("a collect checkpoint of a live run: %d", code)
	}
	g.move(run, `{"move":"fail","why":"stop here"}`)
	var command string
	if err := g.d.Owner.QueryRow(ctx, `SELECT archive_command::text FROM workflow_runs WHERE id = $1`, run).Scan(&command); err != nil {
		t.Fatal(err)
	}
	// Queued, not yet taken by its host: not active.
	if code, body := g.collectCheckpoint(g.key, run, container, command, "collect"); code/100 == 2 {
		t.Fatalf("a queued removal: %d %s", code, body)
	}
	if _, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Taken, but the host has not said it is collecting yet.
	if code, body := g.collectCheckpoint(g.key, run, container, command, "collect"); code/100 == 2 {
		t.Fatalf("before collecting: %d %s", code, body)
	}
	rec := call(t, anon(g.h), http.MethodPost, "/api/v2/runs/"+run+"/container", `{"container_id":"`+container+`","generation":0,"phase":"collecting"}`,
		map[string]string{"Authorization": "Bearer " + g.key})
	var phase struct {
		CollectCommand string `json:"collect_command"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &phase); err != nil || rec.Code != http.StatusOK || phase.CollectCommand != command {
		t.Fatalf("collecting: %d %s, want the removal %s", rec.Code, rec.Body, command)
	}
	other := keyOf(t, g.h, "host-b")
	for name, c := range map[string]struct {
		key, container, command, reason string
	}{
		"another host":      {other, container, command, "collect"},
		"another container": {g.key, container + "x", command, "collect"},
		"another command":   {g.key, container, "00000000-0000-4000-8000-000000000000", "collect"},
		"a step's reason":   {g.key, container, command, "next"},
		"a malformed id":    {g.key, container, "not-a-command", "collect"},
	} {
		if code, body := g.collectCheckpoint(c.key, run, c.container, c.command, c.reason); code/100 == 2 {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	// No reads with it, and the revoked run credential stays refused.
	rec = call(t, anon(g.h), http.MethodPost, "/api/v2/runs/"+run+"/checkpoints/latest", `{"container_id":"`+container+`"}`,
		map[string]string{"Authorization": "Bearer " + g.key, runner.CollectCommandHeader: command})
	if rec.Code/100 == 2 {
		t.Fatalf("latest with the removal's id: %d %s", rec.Code, rec.Body)
	}
	body := fmt.Sprintf(`{"container_id":%q,"reason":"collect","head":%q,"files":[{"kind":"diff","bytes":10,"sha256":%q}]}`,
		container, strings.Repeat("a", 40), strings.Repeat("b", 64))
	rec = call(t, anon(g.h), http.MethodPost, "/api/v2/runs/"+run+"/checkpoints", body,
		map[string]string{"Authorization": "Bearer " + g.key, "X-Intelligence-Run-Token": root})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("the revoked run credential: %d %s", rec.Code, rec.Body)
	}
	// The removal's own: once.
	if code, body := g.collectCheckpoint(g.key, run, container, command, "collect"); code != http.StatusCreated {
		t.Fatalf("the removal's collect checkpoint: %d %s", code, body)
	}
	if code, body := g.collectCheckpoint(g.key, run, container, command, "collect"); code/100 == 2 {
		t.Fatalf("a second collect checkpoint: %d %s", code, body)
	}
}
