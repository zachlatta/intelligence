package runner

import (
	"io"
	"slices"
	"strings"
	"testing"
)

const migrated = "internal/db/migrations/"

// orderScript is preflight's rule for migrations, in short: the change's come after every one that
// origin/main, as this repository has it now, has.
const orderScript = `newest=$(git ls-tree --name-only origin/main internal/db/migrations/ | tail -n 1)
first=$(git diff --name-only --diff-filter=A "$INTELLIGENCE_LAND_RANGE" -- internal/db/migrations/ | head -n 1)
test "$(printf '%s\n' "$newest" "$first" | sort | tail -n 1)" = "$first" && exit 0
echo "FAIL migrations: $first orders before $newest"
exit 1
`

// overtakenLand lands head on the approval of approved, through V1 and V2: the commit that would land
// or landed, and the verdict with its reason, or the outcome.
func overtakenLand(t *testing.T, test func(t *testing.T, g *landRig, land func(approved, head string) landing)) {
	t.Helper()
	const gates = "checks:\n  - {name: order, run: 'sh order.sh'}\n"
	for name, land := range map[string]func(*landRig, string, string) landing{
		"V1": func(g *landRig, approved, _ string) landing {
			env := withEnv(g.env(), "GIT_AUTHOR_NAME=Run", "GIT_AUTHOR_EMAIL=run@example.com")
			c, err := LandWorktree(g.t.Context(), env, g.clone, "", LandApproval{Sha: approved}, io.Discard)
			if err != nil {
				return landing{why: err.Error()}
			}
			if v, why := c.Verdict(); v != LandRuleLand || !c.Tested {
				return landing{why: v + ": " + why}
			}
			if at := gitT(g.t, g.clone, "rev-parse", "HEAD"); at != c.Head {
				g.t.Fatalf("the checkout is at %s, and %s was checked", at, c.Head)
			}
			if st := gitT(g.t, g.clone, "status", "--porcelain"); st != "" {
				g.t.Fatalf("the checkout is dirty: %s", st)
			}
			gitT(g.t, g.clone, "push", "-q", "origin", "HEAD:main")
			return landing{landed: c.Head}
		},
		"V2": func(g *landRig, approved, head string) landing {
			// attested: the checks passed on the commit asked, which is not the one that would land
			res := g.land(head, head, func(o *LandOptions) { o.Approval = &LandApproval{Sha: approved} })
			if problem := LandEvidenceProblem(res); problem != "" {
				g.t.Fatalf("the result contradicts itself: %s: %+v", problem, res)
			}
			if res.Outcome == LandLanded && !res.Rechecked {
				g.t.Fatalf("a renamed migration was not checked again: %+v", res)
			}
			return landing{landed: res.Landed, why: res.Outcome + ": " + res.Detail}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, gates)
			g.moveMain("files", map[string]string{"order.sh": orderScript, migrated + "20260101T0000_first.sql": "SELECT 1;\n"})
			gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
			test(t, g, func(approved, head string) landing { return land(g, approved, head) })
		})
	}
}

// main got a newer migration: the land gives the change's a later name, everywhere the change uses it,
// and it is still the approved change. Two keep their order.
func TestLandRenamesAnOvertakenMigration(t *testing.T) {
	t.Parallel()
	overtakenLand(t, func(t *testing.T, g *landRig, land func(approved, head string) landing) {
		g.commit(g.clone, "ours", map[string]string{migrated + "20260102T0000_z.sql": "SELECT 2;\n", "doc.txt": "see 20260102T0000_z.sql\n"})
		approved := g.commit(g.clone, "more", map[string]string{migrated + "20260102T0001_a.sql": "-- after 20260102T0000_z\nSELECT 3;\n"})
		g.moveMain("main", map[string]string{migrated + "20260103T0000_theirs.sql": "SELECT 4;\n"})
		l := land(approved, approved)
		wantLanded(t, l)
		names := strings.Fields(gitT(t, g.remote, "ls-tree", "--name-only", l.landed, migrated))
		if len(names) != 4 || !slices.IsSorted(names) || !strings.HasSuffix(names[2], "_z.sql") || !strings.HasSuffix(names[3], "_a.sql") || names[1] != migrated+"20260103T0000_theirs.sql" {
			t.Fatalf("migrations %q", names)
		}
		z := strings.TrimPrefix(names[2], migrated)
		if got := gitT(t, g.remote, "show", l.landed+":doc.txt"); got != "see "+z {
			t.Errorf("doc.txt says %q", got)
		}
		if got := gitT(t, g.remote, "show", l.landed+":"+names[3]); got != "-- after "+strings.TrimSuffix(z, ".sql")+"\nSELECT 3;" {
			t.Errorf("the second migration says %q", got)
		}
	})
}

func TestLandSendsBackAnOvertakenMigrationWithOtherSQL(t *testing.T) {
	t.Parallel()
	overtakenLand(t, func(t *testing.T, g *landRig, land func(approved, head string) landing) {
		approved := g.commit(g.clone, "ours", map[string]string{migrated + "20260102T0000_ours.sql": "SELECT 2;\n"})
		head := g.commit(g.clone, "edit", map[string]string{migrated + "20260102T0000_ours.sql": "SELECT 5;\n"})
		main := g.moveMain("main", map[string]string{migrated + "20260103T0000_theirs.sql": "SELECT 4;\n"})
		wantStopped(t, land(approved, head), "not the approved one", "ours")
		if g.remoteMain() != main {
			t.Fatal("main moved")
		}
	})
}
