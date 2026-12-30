package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func overlapRig(t *testing.T, gates string) (*landRig, string) {
	t.Helper()
	g := newLandRig(t, gates)
	base := g.moveMain("start", map[string]string{"shared.go": manyLines(nil)})
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	return g, base
}

func TestLandReviewPrecedesChecks(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "ran")
	g, base := overlapRig(t, "checks:\n  - {name: lint-go, run: 'echo lint >> \"$MARK\"; exit 1', heavy: true}\n  - {name: public, run: 'echo scan >> \"$MARK\"', public: true}\n")
	sha := g.commit(g.clone, "change", map[string]string{"shared.go": manyLines(map[int]string{3: "mine"})})
	moved := g.moveMain("another", map[string]string{"shared.go": manyLines(map[int]string{30: "theirs"})})
	approval := &LandApproval{Sha: sha, Base: base}
	land := func() LandResult {
		return g.landEnv(sha, sha, withEnv(g.env(), "MARK="+marker), func(o *LandOptions) { o.Approval = approval })
	}
	res := land()
	if res.Outcome != LandReviewNeeded || res.Pushed || res.Rechecked || res.RecheckSkipped != "" || len(res.Checks) != 0 || res.Check == nil || res.Check.Tested || LandEvidenceProblem(res) != "" || g.remoteMain() != moved {
		t.Fatalf("review before checks: %+v", res)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("checks started: %v", err)
	}
	approval.Reviewed = res.Check.Head
	if res = land(); res.Outcome != LandChecksFailed || checkResults(res) != "lint-go:fail" || g.remoteMain() != moved {
		t.Fatalf("after review: %+v", res)
	}
}

func TestLandReviewAfterBaseMovesAgain(t *testing.T) {
	t.Parallel()
	g, base := overlapRig(t, landGates)
	sha := g.commit(g.clone, "change", map[string]string{"shared.go": manyLines(map[int]string{2: "ours"})})
	g.moveMain("unrelated", map[string]string{"other.go": "package app\n"})
	var moved string
	res := g.land(sha, sha, func(o *LandOptions) {
		o.Approval = &LandApproval{Sha: sha, Base: base}
		o.beforePush = func(attempt int, _ string) {
			if attempt == 1 {
				moved = g.moveMain("overlap", map[string]string{"shared.go": manyLines(map[int]string{28: "theirs"})})
			}
		}
	})
	if res.Outcome != LandReviewNeeded || res.Pushed || res.Attempts != 2 || res.Base != moved || g.remoteMain() != moved || len(res.Checks) != 0 || res.Rechecked {
		t.Fatalf("second comparison: %+v", res)
	}
}
