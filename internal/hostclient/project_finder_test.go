package hostclient

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupStaleIntelligenceRepo(t *testing.T) (dir, intelCheckout, deskCheckout, oldCommit, newTip string) {
	t.Helper()
	scratch := filepath.Join("..", "..", ".factory-scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(scratch, "project-finder-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}

	// Bare remote under zachlatta/intelligence.git so origin URL carries the repo slug.
	intelOrigin := filepath.Join(root, "remotes", "zachlatta", "intelligence.git")
	if err := os.MkdirAll(filepath.Dir(intelOrigin), 0o755); err != nil {
		t.Fatal(err)
	}
	intelUpstream := filepath.Join(root, "upstream-intel")
	intelCheckout = filepath.Join(root, "dev", "zachlatta", "intelligence")
	if err := os.MkdirAll(filepath.Dir(intelCheckout), 0o755); err != nil {
		t.Fatal(err)
	}

	worktreeGit(t, root, "init", "--bare", "--initial-branch=main", intelOrigin)
	worktreeGit(t, root, "init", "--initial-branch=main", intelUpstream)
	commit := func(repo, msg string) {
		worktreeGit(t, repo, "add", ".")
		worktreeGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com",
			"-c", "commit.gpgSign=false", "commit", "-m", msg)
	}

	// Old commit: before Grimm existed.
	if err := os.WriteFile(filepath.Join(intelUpstream, "README.md"), []byte("# Intelligence\n\nFleet dashboard for hosts and workflows.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(intelUpstream, "internal", "workflow"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(intelUpstream, "internal", "workflow", "engine.go"), []byte("package workflow\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commit(intelUpstream, "initial before grimm")
	worktreeGit(t, intelUpstream, "push", intelOrigin, "main")

	// Clone into local checkout (stays stale at oldCommit).
	worktreeGit(t, root, "clone", intelOrigin, intelCheckout)
	oldCommit = worktreeGit(t, intelCheckout, "rev-parse", "HEAD")

	// Advance origin/main with Grimm and Plans without updating intelCheckout.
	if err := os.WriteFile(filepath.Join(intelUpstream, "README.md"), []byte("# Intelligence\n\nFleet dashboard for Hosts, Plans, Workflows, and Grimm.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, pkg := range []string{"grimm", "plans"} {
		pdir := filepath.Join(intelUpstream, "internal", pkg)
		if err := os.MkdirAll(pdir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, pkg+".go"), []byte("package "+pkg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit(intelUpstream, "add grimm and plans")
	newTip = worktreeGit(t, intelUpstream, "rev-parse", "HEAD")
	worktreeGit(t, intelUpstream, "push", intelOrigin, "main")

	// Second candidate repo: desk.
	deskOrigin := filepath.Join(root, "remotes", "zachlatta", "desk.git")
	deskUpstream := filepath.Join(root, "upstream-desk")
	deskCheckout = filepath.Join(root, "dev", "desk")
	worktreeGit(t, root, "init", "--bare", "--initial-branch=main", deskOrigin)
	worktreeGit(t, root, "init", "--initial-branch=main", deskUpstream)
	if err := os.WriteFile(filepath.Join(deskUpstream, "README.md"), []byte("# Desk\n\nGeneral workspace for reports, analyses, and notes.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commit(deskUpstream, "initial desk")
	worktreeGit(t, deskUpstream, "push", deskOrigin, "main")
	worktreeGit(t, root, "clone", deskOrigin, deskCheckout)

	// Confirm the local intelligence checkout really is behind and lacks internal/grimm.
	if _, err := os.Stat(filepath.Join(intelCheckout, "internal", "grimm")); !os.IsNotExist(err) {
		t.Fatalf("expected stale checkout without internal/grimm, got err=%v", err)
	}
	return root, intelCheckout, deskCheckout, oldCommit, newTip
}

func TestProjectFinderPicksIntelligenceForGrimWhenLocalCheckoutIsBehind(t *testing.T) {
	t.Parallel()
	_, intelCheckout, deskCheckout, oldCommit, newTip := setupStaleIntelligenceRepo(t)

	task := "In Grim, on the start page, I can't scroll on mobile"
	got, reason, snaps := FindProject(t.Context(), task, []string{deskCheckout, intelCheckout})
	if got != intelCheckout {
		t.Fatalf("FindProject(%q) = %q (reason %q), want %q", task, got, reason, intelCheckout)
	}

	// Local checkout HEAD and working tree must remain untouched; only refs/remotes/origin/main refreshes.
	if head := worktreeGit(t, intelCheckout, "rev-parse", "HEAD"); head != oldCommit {
		t.Fatalf("local checkout HEAD changed to %s, want %s", head, oldCommit)
	}
	if _, err := os.Stat(filepath.Join(intelCheckout, "internal", "grimm")); !os.IsNotExist(err) {
		t.Fatalf("local checkout working tree was modified: %v", err)
	}
	if remoteTip := worktreeGit(t, intelCheckout, "rev-parse", "refs/remotes/origin/main"); remoteTip != newTip {
		t.Fatalf("refs/remotes/origin/main = %s, want %s", remoteTip, newTip)
	}
	var sawGrimmPath bool
	for _, s := range snaps {
		if s.Directory == intelCheckout {
			for _, p := range s.Paths {
				if p == "internal/grimm" {
					sawGrimmPath = true
				}
			}
		}
	}
	if !sawGrimmPath {
		t.Fatalf("fresh origin snapshot for intelligence did not include internal/grimm: %+v", snaps)
	}
}

func TestProjectFinderMatchesKnownIntelligenceComponentsAndRespectsDeliverables(t *testing.T) {
	t.Parallel()
	_, intelCheckout, deskCheckout, _, _ := setupStaleIntelligenceRepo(t)
	repos := []string{deskCheckout, intelCheckout}

	for _, task := range []string{
		"In Grim, on the start page, I can't scroll on mobile",
		"In Grimm, fix the mobile drawer layout",
		"In Plans, show quota reset times in local time",
		"In Hosts, filter intermittent machines",
		"In Workflows, fix the retry button on failed runs",
	} {
		got, reason, _ := FindProject(t.Context(), task, repos)
		if got != intelCheckout {
			t.Errorf("FindProject(%q) = %q (%s), want %q", task, got, reason, intelCheckout)
		}
	}

	// One-off deliverables for Zach must not be forced into the public intelligence repo.
	for _, task := range []string{
		"Write a report on Grimm usage in the last 30 days",
		"Build a deck analyzing Workflows metrics for Zach",
	} {
		got, reason, _ := FindProject(t.Context(), task, repos)
		if got == intelCheckout {
			t.Errorf("FindProject(%q) picked public code repo %q (%s) for a deliverable", task, got, reason)
		}
	}
}

func TestProjectFinderCreateAgentRefreshesOriginAndEnrichesPrompt(t *testing.T) {
	t.Parallel()
	_, intelCheckout, deskCheckout, oldCommit, newTip := setupStaleIntelligenceRepo(t)

	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })

	prompt := "Pick the repository this task belongs in.\n\nThe task:\n\nIn Grim, on the start page, I can't scroll on mobile\n\nThe repositories on this host (their main checkouts):\n\n- " + deskCheckout + "\n- " + intelCheckout + "\n\nChange nothing."
	raw, err := json.Marshal(CreateAgentArgs{
		Cwd:      "~",
		Provider: "claude",
		Prompt:   prompt,
		Labels:   map[string]string{"intelligence.run": "run-1", "intelligence.role": "project"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, w, CreateAgentKind, string(raw)); err != nil {
		t.Fatalf("execute create_agent: %v", err)
	}

	// Origin tracking ref was refreshed without touching the local checkout.
	if head := worktreeGit(t, intelCheckout, "rev-parse", "HEAD"); head != oldCommit {
		t.Fatalf("local checkout HEAD = %s, want %s", head, oldCommit)
	}
	if remoteTip := worktreeGit(t, intelCheckout, "rev-parse", "refs/remotes/origin/main"); remoteTip != newTip {
		t.Fatalf("refs/remotes/origin/main = %s, want %s", remoteTip, newTip)
	}

	// The prompt sent to Paseo includes the fresh origin/main snapshot and match hint.
	reqs := d.Requests("agent.create.request")
	if len(reqs) != 1 {
		t.Fatalf("got %d agent.create.request, want 1", len(reqs))
	}
	sentPrompt, _ := reqs[0]["initialPrompt"].(string)
	for _, want := range []string{
		"Fresh origin snapshots",
		"origin/main",
		"zachlatta/intelligence",
		"internal/grimm",
		"Suggested match from fresh origin default branch: " + intelCheckout,
	} {
		if !strings.Contains(sentPrompt, want) {
			t.Errorf("finder prompt sent to Paseo misses %q:\n%s", want, sentPrompt)
		}
	}
	// The snapshots sit with the repository list, so the answer instructions stay last.
	if snap, end := strings.Index(sentPrompt, "Fresh origin snapshots"), strings.Index(sentPrompt, "Change nothing."); snap < 0 || end < snap {
		t.Errorf("snapshots (at %d) should come before the closing instructions (at %d):\n%s", snap, end, sentPrompt)
	}
	if !strings.Contains(sentPrompt, "recent: add grimm and plans") {
		t.Errorf("finder prompt lacks origin's recent commits:\n%s", sentPrompt)
	}
}

func TestProjectFinderPromptMarksSnapshotsThatCouldNotBeRefreshed(t *testing.T) {
	t.Parallel()
	root, err := os.MkdirTemp(filepath.Join("..", "..", ".factory-scratch"), "project-finder-noorigin-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	if root, err = filepath.Abs(root); err != nil {
		t.Fatal(err)
	}
	worktreeGit(t, root, "init", "--initial-branch=main", root)
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# Local only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	worktreeGit(t, root, "add", ".")
	worktreeGit(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgSign=false", "commit", "-m", "local")

	got := prepareProjectFinderPrompt(t.Context(), "The task:\n\nFix it\n\nThe repositories on this host (their main checkouts):\n\n- "+root+"\n\nChange nothing.")
	if !strings.Contains(got, "@ HEAD (not refreshed from origin)") {
		t.Errorf("prompt does not mark the unrefreshed snapshot:\n%s", got)
	}
}

func TestProjectFinderRespectsExplicitRepoPrefixOverBriefText(t *testing.T) {
	t.Parallel()
	_, intelCheckout, deskCheckout, _, _ := setupStaleIntelligenceRepo(t)
	repos := []string{deskCheckout, intelCheckout}

	// Brief mentions desk and deliverable words ("report"), but starts with explicit Repo: pointing to intelCheckout.
	task := "Repo: " + intelCheckout + "\n\nWrite a report about the desk notes and fix desk notes in " + deskCheckout
	got, reason, _ := FindProject(t.Context(), task, repos)
	if got != intelCheckout {
		t.Fatalf("FindProject(%q) = %q (reason %q), want %q", task, got, reason, intelCheckout)
	}
}
