package runner

import (
	"fmt"
	"io"
	"os"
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
		"host": func(g *landRig, approved, head string) landing {
			return g.hostLanding(head, &LandApproval{Sha: approved})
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

// migrationRig is a run on the host's push whose two migrations main has overtaken, with the commit asked for.
func migrationRig(t *testing.T) (p *pushRig, sha string) {
	t.Helper()
	p = newPushRig(t, landGates+"rebase_recheck: disjoint\n")
	p.g.moveMain("first", map[string]string{migrated + "20260101T0000_first.sql": "SELECT 1;\n"})
	gitT(t, p.clone, "pull", "-q", "origin", "main")
	p.g.commit(p.clone, "doc", map[string]string{"doc.txt": "see 20260102T0000_z.sql\n"})
	sha = p.g.commit(p.clone, "# ours\n\n\nTwo  \nlines", map[string]string{migrated + "20260102T0000_z.sql": "SELECT 2;\n", migrated + "20260102T0001_a.sql": "-- after 20260102T0000_z\nSELECT 3;\n"})
	return p, sha
}

// The host finds the names itself, on a base that moved and on one that the change already has, and has the
// checks run on them whatever passed before.
func TestHostTakesTheNamesOfOvertakenMigrations(t *testing.T) {
	t.Parallel()
	for name, rebased := range map[string]bool{"main moved": false, "on main already": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, sha := migrationRig(t)
			mark := hookMarks(t, p.clone)
			p.g.moveMain("theirs", map[string]string{migrated + "20260103T0000_theirs.sql": "SELECT 4;\n"})
			if rebased {
				gitT(t, p.clone, "pull", "-q", "--rebase", "origin", "main")
				sha = gitT(t, p.clone, "rev-parse", "HEAD")
				if err := os.WriteFile(mark, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			q := p.req(sha)
			q.Attested = sha
			res := p.land(t, q)
			if res.Outcome != LandLanded || !res.Rechecked || res.Landed == sha || res.Files != 3 {
				t.Fatalf("land %+v", res)
			}
			if ran, err := os.ReadFile(mark); err == nil && len(ran) > 0 {
				t.Errorf("hooks of the checkout ran: %s", ran)
			}
			names := strings.Fields(gitT(t, p.g.remote, "ls-tree", "--name-only", "main", migrated))
			if len(names) != 4 || !slices.IsSorted(names) || !strings.HasSuffix(names[2], "_z.sql") || !strings.HasSuffix(names[3], "_a.sql") {
				t.Fatalf("migrations %q", names)
			}
			if got := gitT(t, p.g.remote, "show", "main:doc.txt"); got != "see "+strings.TrimPrefix(names[2], migrated) {
				t.Errorf("doc.txt says %q", got)
			}
		})
	}
}

// A merge of main made a file that names the migration, which no other commit has: the host gets it even
// when the sign-off is of the commit before the merge.
func TestHostRenamesInAFileThatAMergeMade(t *testing.T) {
	t.Parallel()
	const list = "top\n1\n2\n3\n4\n5\nend\n"
	p := newPushRig(t, landGates)
	p.g.moveMain("first", map[string]string{migrated + "20260101T0000_first.sql": "SELECT 1;\n", "list.txt": list})
	gitT(t, p.clone, "pull", "-q", "origin", "main")
	approved := p.g.commit(p.clone, "ours", map[string]string{migrated + "20260102T0000_z.sql": "SELECT 2;\n", "list.txt": "20260102T0000_z\n" + list})
	base := p.g.moveMain("theirs", map[string]string{migrated + "20260103T0000_theirs.sql": "SELECT 4;\n", "list.txt": list + "theirs\n"})
	gitT(t, p.clone, "pull", "-q", "--no-rebase", "--no-edit", "origin", "main")
	q := p.req(gitT(t, p.clone, "rev-parse", "HEAD"))
	q.Approval = &LandApproval{Sha: approved, Reviewed: base}
	if res := p.land(t, q); res.Outcome != LandLanded {
		t.Fatalf("land %+v", res)
	}
	names := strings.Fields(gitT(t, p.g.remote, "ls-tree", "--name-only", "main", migrated))
	if len(names) != 3 || !slices.IsSorted(names) || !strings.HasSuffix(names[2], "_z.sql") {
		t.Fatalf("migrations %q", names)
	}
	z := strings.TrimSuffix(strings.TrimPrefix(names[2], migrated), ".sql")
	if got := gitT(t, p.g.remote, "show", "main:list.txt"); got != z+"\n"+list+"theirs" {
		t.Errorf("list.txt says %q", got)
	}
}

// Only the names a land gives, and nothing else with them.
func TestHostTakesNoOtherChangeWithARename(t *testing.T) {
	t.Parallel()
	edit := func(files map[string]string) func(*testing.T, *pushRig) {
		return func(t *testing.T, p *pushRig) {
			p.g.write(p.clone, files)
			gitT(t, p.clone, "add", "-A")
		}
	}
	// to renames the migration with the stem.
	to := func(stem, name string) func(*testing.T, *pushRig) {
		return func(t *testing.T, p *pushRig) {
			gitT(t, p.clone, "mv", strings.TrimSpace(gitT(t, p.clone, "ls-files", migrated+"*_"+stem+".sql")), migrated+name)
		}
	}
	for name, tc := range map[string]struct {
		overtaken bool
		change    func(*testing.T, *pushRig)
	}{
		"other SQL": {true, func(t *testing.T, p *pushRig) {
			edit(map[string]string{gitT(t, p.clone, "ls-files", migrated+"*_z.sql"): "SELECT 5;\n"})(t, p)
		}},
		"another file":       {true, edit(map[string]string{"more.txt": "more\n"})},
		"an edit of a file":  {true, edit(map[string]string{"doc.txt": "something else\n"})},
		"one more migration": {true, edit(map[string]string{migrated + "20990101T0000_more.sql": "SELECT 6;\n"})},
		"another name":       {true, to("a", "20260104T0001_b.sql")},
		"another order":      {true, to("z", "20260601T0000_z.sql")},
		"a time to come": {true, func(t *testing.T, p *pushRig) {
			to("z", "20980101T0000_z.sql")(t, p)
			to("a", "20980101T0001_a.sql")(t, p)
		}},
		"a rename nobody needs": {false, to("a", "20260105T0000_a.sql")},
		"the names as they were": {true, func(t *testing.T, p *pushRig) {
			to("z", "20260102T0000_z.sql")(t, p)
			to("a", "20260102T0001_a.sql")(t, p)
			edit(map[string]string{"doc.txt": "see 20260102T0000_z.sql\n", migrated + "20260102T0001_a.sql": "-- after 20260102T0000_z\nSELECT 3;\n"})(t, p)
		}},
	} {
		for _, approved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, signed off %v", name, approved), func(t *testing.T) {
				t.Parallel()
				p, sha := migrationRig(t)
				theirs := map[string]string{"theirs.txt": "x\n"}
				if tc.overtaken {
					theirs = map[string]string{migrated + "20260103T0000_theirs.sql": "SELECT 4;\n"}
				}
				main := p.g.moveMain("theirs", theirs)
				p.edit = func(out string, r *LandResult) {
					gitT(t, p.clone, "checkout", "-q", "--detach", r.Landed)
					tc.change(t, p)
					gitT(t, p.clone, "commit", "-q", "--allow-empty", "--amend", "--no-edit", "--cleanup=verbatim")
					if r.Landed = gitT(t, p.clone, "rev-parse", "HEAD"); r.Outcome != LandReady {
						t.Errorf("the runner's own answer: %+v", r)
					}
					p.repack(t, out, r, sha)
				}
				q, want := p.req(sha), LandNotRun
				if approved {
					q.Approval, want = &LandApproval{Sha: sha}, LandPatchChanged
				}
				if res := p.land(t, q); res.Outcome != want || p.g.remoteMain() != main {
					t.Fatalf("land %+v, want %s", res, want)
				}
			})
		}
	}
}
