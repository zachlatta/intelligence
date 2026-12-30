package runner

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// raceGates runs $RACE before the migrations check.
const raceGates = "checks:\n  - {name: preflight, run: 'sh \"$RACE\" && sh order.sh', public: true}\n"

// raceRig is a run whose migration is newer than main's, and what moves main while its check runs,
// the first times of them: a landing from elsewhere, which another worktree of the same clone fetches.
func raceRig(t *testing.T, times string) (g *landRig, approved string, env []string, runs func() int) {
	t.Helper()
	g = newLandRig(t, raceGates)
	g.moveMain("files", map[string]string{"order.sh": orderScript, migrated + "20260101T0000_first.sql": "SELECT 1;\n"})
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	gitT(t, g.clone, "worktree", "add", "-q", "--detach", filepath.Join(filepath.Dir(g.clone), "neighbour"))
	approved = g.commit(g.clone, "ours", map[string]string{migrated + "20260102T0000_ours.sql": "SELECT 2;\n"})
	g.moveMain("unrelated", map[string]string{"other.txt": "o\n"})
	dir := t.TempDir()
	race := filepath.Join(dir, "race.sh")
	if err := os.WriteFile(race, []byte(`echo ran >> "$RACE_DIR/runs"
n=$(grep -c ran "$RACE_DIR/runs")
test "$n" -le "$RACE_TIMES" || exit 0
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
cd "$RACE_DIR/other"
git pull -q --rebase origin main
echo "SELECT 3;" > "internal/db/migrations/$((2090 + n))0101T0000_theirs$n.sql"
git add .
git commit -q -m "another release"
git push -q origin HEAD:main
git -C "$RACE_DIR/neighbour" fetch -q origin
`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, at := range map[string]string{"other": g.other, "neighbour": filepath.Join(filepath.Dir(g.clone), "neighbour")} {
		if err := os.Symlink(at, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	env = withEnv(g.env(), "GIT_AUTHOR_NAME=Run", "GIT_AUTHOR_EMAIL=run@example.com", "RACE="+race, "RACE_DIR="+dir, "RACE_TIMES="+times)
	return g, approved, env, func() int {
		b, err := os.ReadFile(filepath.Join(dir, "runs"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "ran\n")
	}
}

// Another worktree of the clone fetches a newer main between a land's rebase and its preflight, which
// reads the ref they share: what preflight says is about another base than the one the land is on.
func TestLandStartsAgainWhenTheBaseMovesUnderACheck(t *testing.T) {
	t.Parallel()
	t.Run("V1", func(t *testing.T) {
		t.Parallel()
		g, approved, env, runs := raceRig(t, "1")
		c, err := LandWorktree(t.Context(), env, g.clone, "", LandApproval{Sha: approved}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		wantVerdict(t, c, LandRuleLand)
		if !c.Tested || c.Base != g.remoteMain() || runs() != 2 {
			t.Fatalf("after %d runs of the check, with main at %s: %+v", runs(), g.remoteMain(), c)
		}
	})
	t.Run("V2", func(t *testing.T) {
		t.Parallel()
		g, approved, env, runs := raceRig(t, "1")
		res := g.landEnv(approved, "", env, func(o *LandOptions) { o.Approval = &LandApproval{Sha: approved} })
		if res.Outcome != LandLanded || res.Attempts != 2 || runs() != 2 || LandEvidenceProblem(res) != "" ||
			len(res.Earlier) != 2 || res.Earlier[0].Verdict != GateFail || res.Earlier[0].Try != 1 || res.Checks[0].Result != GatePass {
			t.Fatalf("after %d runs of the check: %+v", runs(), res)
		}
	})
}

// A main that moves under every try decides nothing about the change, and the land gives up.
func TestLandGivesUpOnABaseThatKeepsMoving(t *testing.T) {
	t.Parallel()
	t.Run("V1", func(t *testing.T) {
		t.Parallel()
		g, approved, env, runs := raceRig(t, "50")
		c, err := LandWorktree(t.Context(), env, g.clone, "", LandApproval{Sha: approved}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "main moved") || !strings.Contains(err.Error(), "FAIL migrations") || runs() != landWorktreeTries {
			t.Fatalf("after %d runs of the check: %+v %v", runs(), c, err)
		}
	})
	t.Run("V2", func(t *testing.T) {
		t.Parallel()
		g, approved, env, runs := raceRig(t, "50")
		res := g.landEnv(approved, "", env, func(o *LandOptions) { o.Approval = &LandApproval{Sha: approved} })
		if res.Outcome != LandPushFailed || res.Attempts != DefaultLandTries || runs() != DefaultLandTries || LandEvidenceProblem(res) != "" ||
			!strings.Contains(res.Detail, "a public-repository check failed") {
			t.Fatalf("after %d runs of the check: %+v", runs(), res)
		}
	})
}

// The same check failing on a base that stays is about the change: it goes back, after one run.
func TestLandGoesBackOnAFailureOnAnUnmovedBase(t *testing.T) {
	t.Parallel()
	broken := func(t *testing.T) (*landRig, string, []string, func() int) {
		g, _, env, runs := raceRig(t, "0")
		return g, g.commit(g.clone, "break it", map[string]string{"order.sh": "echo FAIL migrations; exit 1\n"}), env, runs
	}
	t.Run("V1", func(t *testing.T) {
		t.Parallel()
		g, approved, env, runs := broken(t)
		c, err := LandWorktree(t.Context(), env, g.clone, "", LandApproval{Sha: approved}, io.Discard)
		if err != nil || runs() != 1 {
			t.Fatalf("after %d runs of the check: %+v %v", runs(), c, err)
		}
		wantVerdict(t, c, LandRuleSignoff, "the checks failed", "FAIL migrations")
	})
	t.Run("V2", func(t *testing.T) {
		t.Parallel()
		g, approved, env, runs := broken(t)
		res := g.landEnv(approved, "", env, func(o *LandOptions) { o.Approval = &LandApproval{Sha: approved} })
		if res.Outcome != LandPublicFailed || res.Attempts != 1 || runs() != 1 {
			t.Fatalf("after %d runs of the check: %+v", runs(), res)
		}
	})
}

func hostRace(t *testing.T, g *landRig, approved string, env []string) LandResult {
	t.Helper()
	p := pushRigOn(t, g, g.clone)
	p.c.Environ = env
	q := p.req(approved)
	q.Approval = &LandApproval{Sha: approved}
	return p.land(t, q)
}

// The host asks the repository on record whether main moved under a check that failed, and lands again on what
// that says, whatever repository the checkout is set to read.
func TestHostStartsAgainWhenTheBaseMovesUnderACheck(t *testing.T) {
	t.Parallel()
	t.Run("moved", func(t *testing.T) {
		t.Parallel()
		g, approved, env, runs := raceRig(t, "1")
		otherRepository(t, g, g.clone)
		res := hostRace(t, g, approved, env)
		if res.Outcome != LandLanded || res.Attempts != 2 || runs() != 2 || res.Landed != g.remoteMain() {
			t.Fatalf("after %d runs of the check: %+v", runs(), res)
		}
		// The neighbouring checkout fetched the other repository. This
		// check passed, but the host still saw the real branch move.
		if len(res.Earlier) != 2 || res.Earlier[0].Try != 1 || res.Earlier[0].Verdict != GatePass ||
			res.Earlier[1].State != "skipped" || res.Checks[0].Result != GatePass {
			t.Fatalf("lost check before retry: %+v", res.Earlier)
		}
	})
	t.Run("keeps moving", func(t *testing.T) {
		t.Parallel()
		g, approved, env, runs := raceRig(t, "50")
		res := hostRace(t, g, approved, env)
		if res.Outcome != LandPushFailed || res.Attempts != DefaultLandTries || runs() != DefaultLandTries || !strings.Contains(res.Detail, "a public-repository check failed") {
			t.Fatalf("after %d runs of the check: %+v", runs(), res)
		}
		for n := 1; n <= DefaultLandTries; n++ {
			i := 2 * (n - 1)
			if len(res.Earlier) <= i || res.Earlier[i].Try != n || res.Earlier[i].Verdict != GateFail {
				t.Fatalf("missing failure on try %d: %+v", n, res.Earlier)
			}
		}
	})
	t.Run("not moved", func(t *testing.T) {
		t.Parallel()
		g, _, env, runs := raceRig(t, "0")
		approved := g.commit(g.clone, "break it", map[string]string{"order.sh": "echo FAIL migrations; exit 1\n"})
		otherRepository(t, g, g.clone)
		res := hostRace(t, g, approved, env)
		if res.Outcome != LandPublicFailed || res.Attempts != 1 || runs() != 1 {
			t.Fatalf("after %d runs of the check: %+v", runs(), res)
		}
	})
}
