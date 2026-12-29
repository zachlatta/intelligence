package web

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
)

// A land hands over the signed commits when the server has none to use, though it has rebased the worktree by
// then. It names exactly the signed commit, and leaves the checkout as it was.
func TestALandHandsOverTheSignedCommitsThatAreMissing(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	r := g.start(map[string]string{"one.txt": "1\n"}).tested().approved()
	signed := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "HEAD"))
	g.exec(`UPDATE repo_change_bundles SET deleted_at = now(), deleted_why = 'expired' WHERE run_id = $1`, r.id)
	g.main(map[string]string{"other.txt": "2\n"})

	if out := r.must("worker", "land"); strings.Contains(out, "could not be uploaded") {
		t.Fatal(out)
	}
	if now := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "HEAD")); now == signed {
		t.Fatal("the land did not rebase, so this shows nothing")
	}
	live := `SELECT count(*) FROM repo_change_bundles WHERE run_id = $1 AND head = $2 AND uploaded_at IS NOT NULL AND deleted_at IS NULL`
	if n := g.count(live, r.id, signed); n != 1 {
		t.Fatalf("%d live bundles of the signed commit, want 1", n)
	}
	if refs := e2eGit(t, r.work, "for-each-ref", "refs/intelligence"); refs != "" {
		t.Fatalf("left %s", refs)
	}
	g.plan()
	g.wantTrain(1, r)

	// It is there now, so the next land sends nothing. Another commit than the signed one is never taken.
	r.must("worker", "land")
	if n := g.count(live, r.id, signed); n != 1 {
		t.Fatalf("%d live bundles after another land", n)
	}
	if _, err := runner.SignedBundle(t.Context(), nil, r.work, signed, strings.Repeat("a", 40), runner.MaxChangeBundle); err == nil {
		t.Fatal("a bundle of a commit that the checkout does not have")
	}
}
