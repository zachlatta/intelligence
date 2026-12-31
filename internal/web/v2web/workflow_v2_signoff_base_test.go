package v2web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// landElsewhere commits files (path → body) on origin's main from another clone, as other work
// landing while a run works.
func (g *v2Rig) landElsewhere(files map[string]string) {
	g.t.Helper()
	dir := filepath.Join(g.t.TempDir(), "other")
	e2eGit(g.t, filepath.Dir(dir), "clone", "-q", g.repo, dir)
	for name, body := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			g.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
	e2eGit(g.t, dir, "add", "-A")
	e2eGit(g.t, dir, "commit", "-q", "-m", "other work")
	e2eGit(g.t, dir, "push", "-q", "origin", "HEAD:main")
}

// reviewedPaths is the paths of the files run's latest sign-off review classified.
func (g *v2Rig) reviewedPaths(run string) []string {
	g.t.Helper()
	var raw []byte
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT coalesce(files, '[]'::jsonb) FROM signoff_reviews WHERE run_id = $1 ORDER BY id DESC LIMIT 1`,
		run).Scan(&raw); err != nil {
		g.t.Fatal(err)
	}
	var files []struct{ Path string }
	if err := json.Unmarshal(raw, &files); err != nil {
		g.t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		out = append(out, f.Path)
	}
	return out
}

// A migration and auth code landed on main by other work while the run wrote docs, and the run
// fetched it: the sign-off reviews only the run's change since its merge base with origin/main, so
// it is approved automatically, and none of main's files are counted as the run's.
func TestV2SignoffReviewsOnlyTheRunsChangeAfterMainMoves(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Write docs", signoffDefinition(g.repo, "risk", false))
	run, work := g.startedRun(wf, "Document it")
	start := e2eGit(t, work, "rev-parse", "origin/main")
	g.commit(work, "docs/guide.md", "# Guide\n\nRun the tests before you push.\n")
	g.landElsewhere(map[string]string{
		"internal/db/migrations/20261205T0600_add_table.sql": "CREATE TABLE t (id int);\n",
		"internal/auth/session.go":                           "package auth\n",
	})
	e2eGit(t, work, "fetch", "-q", "origin")
	g.workMove(run, `{"move":"next","summary":"wrote the guide"}`)
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint,send_message" {
		t.Fatalf("after next host-a ran %v", kinds)
	}
	decision, reasons, _ := g.review(run)
	if paths := g.reviewedPaths(run); decision != "auto" || strings.Join(paths, ",") != "docs/guide.md" {
		t.Fatalf("review %s %v of %v", decision, reasons, paths)
	}
	if status, _, step := g.run(run); status != workflow.Running || step != 2 {
		t.Fatalf("after the auto approval the run is %s at step %d", status, step)
	}
	// The checkpoint the server keeps carries the commit the run started from, for a restore.
	var kept string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT start_base FROM run_artifacts WHERE run_id = $1 AND kind = 'bundle'`, run).Scan(&kept); err != nil || kept != start {
		t.Fatalf("the checkpoint's start base %q (%v), want %s", kept, err, start)
	}
}

// Main is reset under the run (it was cut from a commit main then dropped, and fetched since): a
// fresh clone's reflog does not remember the dropped commit, but the start base the runner recorded
// does, so the sign-off needs Zach rather than counting the dropped migration as the run's.
func TestV2SignoffHoldsWhenMainIsResetUnderAFreshClone(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	g.landElsewhere(map[string]string{"internal/db/migrations/20261205T0600_add_table.sql": "CREATE TABLE t (id int);\n"})
	wf := g.workflow("Write docs", signoffDefinition(g.repo, "risk", false))
	run, work := g.startedRun(wf, "Document it")
	dropped := e2eGit(t, work, "rev-parse", "origin/main")
	bare := strings.TrimPrefix(g.repo, "file://")
	e2eGit(t, bare, "update-ref", "refs/heads/main", dropped+"^")
	e2eGit(t, work, "fetch", "-q", "origin")
	g.commit(work, "docs/guide.md", "# Guide\n")
	g.workMove(run, `{"move":"next","summary":"wrote the guide"}`)
	g.deliver()
	decision, reasons, _ := g.review(run)
	if why := strings.Join(reasons, "; "); decision != "human" || !strings.Contains(why, "ancestry: origin/main no longer contains "+dropped[:12]) {
		t.Fatalf("review %s %v", decision, reasons)
	}
	if status, _, step := g.run(run); status != workflow.Running || step != 1 {
		t.Fatalf("after the review the run is %s at step %d", status, step)
	}
}

// Main changed README.md, which the run also changes differently: the sign-off needs Zach, and the
// inline card shows why (the overlap) with the run's own files only, not main's migration.
func TestV2SignoffOverlapWithMainNeedsZachOnTheCard(t *testing.T) {
	t.Parallel()
	g := newV2RigWith(t, nil, func(c *Config) { c.PublicURL = "https://intel.example.test" })
	wf := g.workflow("Write docs", signoffDefinition(g.repo, "risk", false))
	run, work := g.startedRun(wf, "Document it")
	g.commit(work, "README.md", "hello, from the run\n")
	g.commit(work, "docs/guide.md", "# Guide\n")
	g.landElsewhere(map[string]string{
		"README.md": "hello, from main\n",
		"internal/db/migrations/20261205T0600_add_table.sql": "CREATE TABLE t (id int);\n",
	})
	e2eGit(t, work, "fetch", "-q", "origin")
	g.workMove(run, `{"move":"next","summary":"wrote the guide"}`)
	g.deliver()
	decision, reasons, _ := g.review(run)
	why := strings.Join(reasons, "; ")
	if paths := g.reviewedPaths(run); decision != "human" || !strings.Contains(why, "overlap: origin/main also changed README.md") ||
		strings.Contains(why, "migration") || strings.Join(paths, ",") != "README.md,docs/guide.md" {
		t.Fatalf("review %s %v of %v", decision, reasons, paths)
	}
	g.move(run, `{"move":"ask","note":"Main changed the README too."}`)
	if status, _, _ := g.run(run); status != workflow.ParkedSignoff {
		t.Fatalf("after its ask the run is %s", status)
	}
	_, token := mintMCP(t, g.h)
	s := showSignoff(t, g.h, token, run[:8])
	body, _ := signoffPanel(t, g.h, s.EmbedURL)
	for _, want := range []string{"overlap: origin/main also changed README.md", "docs/guide.md"} {
		if !strings.Contains(body, want) {
			t.Errorf("the sign-off card lacks %q", want)
		}
	}
	if strings.Contains(body, "20261205T0600_add_table.sql") {
		t.Error("the sign-off card shows main's migration as the run's")
	}
}
