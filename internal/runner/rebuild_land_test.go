package runner

import (
	"context"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// buildScript makes dist/ from src/: app.js has every source, a line each, so two changes of
// different sources conflict in it, and each source has a file of its own.
const buildScript = "set -e\nmkdir -p dist\nrm -f dist/*\ncat src/*.txt > dist/app.js\n" +
	"for f in src/*.txt; do cp \"$f\" \"dist/$(basename \"$f\" .txt).js\"; done\n"

const buildList = testLandList + "#!build sh build.sh\n"

// newBuildRig is a landRig whose main has sources, their built files and the command that builds
// them, with edit's files (an empty one is left out) over those.
func newBuildRig(t *testing.T, edit map[string]string) *landRig {
	t.Helper()
	g := newLandRig(t, "checks:\n  - {name: ok, run: 'true'}\n")
	files := map[string]string{LandListFile: buildList, "build.sh": buildScript, "app.txt": "app\n",
		"src/a.txt": "a\n", "src/b.txt": "b\n", "src/c.txt": "c\n",
		"dist/app.js": "a\nb\nc\n", "dist/a.js": "a\n", "dist/b.js": "b\n", "dist/c.js": "c\n"}
	maps.Copy(files, edit)
	g.moveMain("sources", files)
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	return g
}

// built writes a source in dir and builds it, committing nothing.
func (g *landRig) built(dir, name, body string) {
	g.t.Helper()
	g.write(dir, map[string]string{"src/" + name + ".txt": body})
	if out, err := g.build(dir); err != nil {
		g.t.Fatalf("building: %v\n%s", err, out)
	}
}

func (g *landRig) write(dir string, files map[string]string) {
	g.t.Helper()
	for name, body := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			g.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
}

func (g *landRig) build(dir string) (string, error) {
	cmd := exec.Command("sh", "-c", buildScript)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// mainBuilds lands a built change of a source on main.
func (g *landRig) mainBuilds(name, body string) string {
	g.t.Helper()
	gitT(g.t, g.other, "pull", "-q", "--rebase", "origin", "main")
	g.built(g.other, name, body)
	sha := g.commit(g.other, "main: "+name, nil)
	gitT(g.t, g.other, "push", "-q", "origin", "HEAD:main")
	return sha
}

// wantFresh says commit's built files are, byte for byte, a fresh build of its sources.
func (g *landRig) wantFresh(repo, commit string) {
	g.t.Helper()
	dir := filepath.Join(g.t.TempDir(), "fresh")
	gitT(g.t, g.t.TempDir(), "clone", "-q", "--no-checkout", repo, dir)
	gitT(g.t, dir, "fetch", "-q", "origin", commit)
	gitT(g.t, dir, "checkout", "-q", "--detach", commit)
	if out, err := g.build(dir); err != nil {
		g.t.Fatalf("a fresh build: %v\n%s", err, out)
	}
	if st := gitT(g.t, dir, "status", "--porcelain", "--untracked-files=all"); st != "" {
		g.t.Fatalf("%s is not a fresh build:\n%s\n%s", short(commit), st, gitT(g.t, dir, "diff"))
	}
}

// landing is how a land through V1 (LandWorktree) or V2 (RunLand) ended: the commit that lands
// ("" none), or why none does.
type landing struct{ landed, why string }

// hostLanding lands head with the host's push.
func (g *landRig) hostLanding(head string, a *LandApproval) landing {
	g.t.Helper()
	p := pushRigOn(g.t, g, g.clone)
	q := p.req(head)
	q.Attested, q.Approval = head, a
	res := p.land(g.t, q)
	why := res.Outcome + ": " + res.Detail + "\n" + res.Conflict
	for _, c := range res.Checks {
		why += "\n" + c.Name + " " + c.Result + ": " + c.Output
	}
	return landing{landed: res.Landed, why: why}
}

// eachLand runs a test through every land. land lands the run's clone, and checks that one that
// lands nothing left the remote's main and the run's checkout as they were.
func eachLand(t *testing.T, edit map[string]string, test func(t *testing.T, g *landRig, land func() landing)) {
	t.Helper()
	for name, land := range map[string]func(*landRig, string) landing{
		"V1": func(g *landRig, head string) landing {
			env := append(g.env(), "GIT_AUTHOR_NAME=Run", "GIT_AUTHOR_EMAIL=run@example.com")
			c, err := LandWorktree(context.Background(), env, g.clone, "", LandApproval{Sha: head}, io.Discard)
			if err != nil {
				return landing{why: err.Error()}
			}
			if v, why := c.Verdict(); v == LandRuleSignoff || !c.Tested {
				return landing{why: v + ": " + why}
			}
			if at := gitT(g.t, g.clone, "rev-parse", "HEAD"); at != c.Head {
				g.t.Fatalf("the checkout is at %s, and %s was checked", at, c.Head)
			}
			if on := gitT(g.t, g.clone, "symbolic-ref", "HEAD"); on != "refs/heads/main" {
				g.t.Fatalf("the checkout is on %s", on)
			}
			gitT(g.t, g.clone, "push", "-q", "origin", c.Head+":main")
			return landing{landed: c.Head}
		},
		"V2": func(g *landRig, head string) landing {
			res := g.land(head, head, func(o *LandOptions) { o.Approval = &LandApproval{Sha: head} })
			if problem := LandEvidenceProblem(res); problem != "" {
				g.t.Fatalf("the result contradicts itself: %s: %+v", problem, res)
			}
			if at := gitT(g.t, g.clone, "rev-parse", "HEAD"); at != head {
				g.t.Fatalf("the run's checkout moved to %s", at)
			}
			why := res.Outcome + ": " + res.Detail + "\n" + res.Conflict
			for _, c := range res.Checks {
				why += "\n" + c.Name + " " + c.Result + ": " + c.Output
			}
			return landing{landed: res.Landed, why: why}
		},
		"host":                    func(g *landRig, head string) landing { return g.hostLanding(head, &LandApproval{Sha: head}) },
		"host without a sign-off": func(g *landRig, head string) landing { return g.hostLanding(head, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newBuildRig(t, edit)
			test(t, g, func() landing {
				t.Helper()
				head, main := gitT(t, g.clone, "rev-parse", "HEAD"), g.remoteMain()
				l := land(g, head)
				if st := gitT(t, g.clone, "status", "--porcelain", "--untracked-files=all"); st != "" {
					t.Fatalf("the checkout is dirty: %s", st)
				}
				if l.landed != "" {
					if g.remoteMain() != l.landed {
						t.Fatalf("main is at %s, not at %s", g.remoteMain(), l.landed)
					}
					return l
				}
				if g.remoteMain() != main {
					t.Fatalf("nothing landed (%s), yet main moved", l.why)
				}
				if at := gitT(t, g.clone, "rev-parse", "HEAD"); at != head {
					t.Fatalf("nothing landed (%s), yet the checkout moved to %s", l.why, at)
				}
				return l
			})
		})
	}
}

func wantLanded(t *testing.T, l landing) {
	t.Helper()
	if l.landed == "" {
		t.Fatalf("nothing landed: %s", l.why)
	}
}

func wantStopped(t *testing.T, l landing, says ...string) {
	t.Helper()
	if l.landed != "" {
		t.Fatal("it landed")
	}
	for _, s := range says {
		if !strings.Contains(l.why, s) {
			t.Fatalf("why does not say %q: %s", s, l.why)
		}
	}
}

// Two runs that change different sources conflict in the built files alone: the second lands, its
// built files a fresh build of both, in its own last commit.
func TestLandRebuildsConflictingBuiltFiles(t *testing.T) {
	t.Parallel()
	eachLand(t, nil, func(t *testing.T, g *landRig, land func() landing) {
		g.built(g.clone, "a", "a ours\n")
		g.commit(g.clone, "ours one", nil)
		g.built(g.clone, "d", "d is new\n")
		g.commit(g.clone, "ours two", map[string]string{"app.txt": "ours\n"})
		main := g.mainBuilds("b", "b main's\n")
		l := land()
		wantLanded(t, l)
		g.wantFresh(g.remote, l.landed)
		if got := gitT(t, g.remote, "show", l.landed+":dist/app.js"); got != "a ours\nb main's\nc\nd is new" {
			t.Fatalf("built %q", got)
		}
		if got := gitT(t, g.remote, "log", "--reverse", "--format=%s by %an", main+".."+l.landed); got != "ours one by t\nours two by t" {
			t.Fatalf("the run's commits: %q", got)
		}
		if got := gitT(t, g.remote, "show", "--format=", "--name-only", l.landed); !strings.Contains(got, "dist/app.js") || !strings.Contains(got, "app.txt") {
			t.Fatalf("the run's last commit changes %q", got)
		}
	})
}

// A source both changed stops the land as ever, naming every conflicting file, the built ones too.
func TestLandStopsOnASourceConflict(t *testing.T) {
	t.Parallel()
	t.Run("source alone", func(t *testing.T) {
		t.Parallel()
		eachLand(t, nil, func(t *testing.T, g *landRig, land func() landing) {
			g.commit(g.clone, "ours", map[string]string{"app.txt": "ours\n"})
			g.moveMain("main", map[string]string{"app.txt": "main's\n"})
			wantStopped(t, land(), "conflicts", "app.txt")
		})
	})
	t.Run("with a built file", func(t *testing.T) {
		t.Parallel()
		eachLand(t, nil, func(t *testing.T, g *landRig, land func() landing) {
			g.built(g.clone, "a", "a ours\n")
			g.commit(g.clone, "ours", nil)
			g.mainBuilds("a", "a main's\n")
			wantStopped(t, land(), "conflicts", "src/a.txt", "dist/app.js")
		})
	})
	t.Run("after a built file's conflict", func(t *testing.T) {
		t.Parallel()
		eachLand(t, nil, func(t *testing.T, g *landRig, land func() landing) {
			g.built(g.clone, "a", "a ours\n")
			g.commit(g.clone, "built alone conflicts", nil)
			g.commit(g.clone, "source conflicts", map[string]string{"app.txt": "ours\n"})
			g.mainBuilds("b", "b main's\n")
			g.moveMain("main", map[string]string{"app.txt": "main's\n"})
			wantStopped(t, land(), "conflicts", "app.txt")
		})
	})
}

// The base branch's list says what is built and what builds it: a run's own list does neither.
func TestLandTakesTheBuildFromTheBaseBranch(t *testing.T) {
	t.Parallel()
	t.Run("command", func(t *testing.T) {
		t.Parallel()
		eachLand(t, nil, func(t *testing.T, g *landRig, land func() landing) {
			ran := filepath.Join(t.TempDir(), "ran")
			g.built(g.clone, "a", "a ours\n")
			g.commit(g.clone, "ours", map[string]string{LandListFile: testLandList + "#!build touch " + ran + "\n"})
			g.mainBuilds("b", "b main's\n")
			l := land()
			wantLanded(t, l)
			g.wantFresh(g.remote, l.landed)
			if _, err := os.Stat(ran); !os.IsNotExist(err) {
				t.Fatalf("the run's own build command ran (%v)", err)
			}
		})
	})
	t.Run("built paths", func(t *testing.T) {
		t.Parallel()
		eachLand(t, nil, func(t *testing.T, g *landRig, land func() landing) {
			g.commit(g.clone, "ours", map[string]string{"app.txt": "ours\n", LandListFile: "built app.txt\n" + buildList})
			g.moveMain("main", map[string]string{"app.txt": "main's\n"})
			wantStopped(t, land(), "conflicts", "app.txt")
		})
	})
	t.Run("no command", func(t *testing.T) {
		t.Parallel()
		eachLand(t, map[string]string{LandListFile: testLandList}, func(t *testing.T, g *landRig, land func() landing) {
			g.built(g.clone, "a", "a ours\n")
			g.commit(g.clone, "ours", map[string]string{LandListFile: buildList})
			g.mainBuilds("b", "b main's\n")
			wantStopped(t, land(), "conflicts", "dist/app.js")
		})
	})
}

// With no build there is nothing to land, whether or not the rebase conflicted.
func TestLandNothingWhenTheBuildFails(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ list, script, says string }{
		"no such tool":    {testLandList + "#!build no-such-bundler --all\n", "true\n", "no-such-bundler"},
		"the wrong tool":  {buildList, "echo 'wrong bundler: this is 1.0, want 2.0'\nexit 3\n", "wrong bundler: this is 1.0, want 2.0"},
		"half a build":    {buildList, "echo half > dist/app.js\necho half > dist/half.js\necho broke >&2\nexit 1\n", "broke"},
		"another file":    {buildList, buildScript + "echo x > app.txt\necho x > stray.txt\n", "app.txt, stray.txt"},
		"its own commits": {buildList, buildScript + "git -c user.name=b -c user.email=b@example.com commit -qam sneaky\n", "commit"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, conflict := range []bool{true, false} {
				eachLand(t, map[string]string{LandListFile: tt.list, "build.sh": tt.script}, func(t *testing.T, g *landRig, land func() landing) {
					g.built(g.clone, "a", "a ours\n")
					g.commit(g.clone, "ours", nil)
					if conflict {
						g.mainBuilds("b", "b main's\n")
					}
					wantStopped(t, land(), tt.says)
				})
			}
		})
	}
}

// What is in a built file is what the build makes, whatever the run put there.
func TestLandReplacesAHandMadeEditOfABuiltFile(t *testing.T) {
	t.Parallel()
	for name, move := range map[string]func(g *landRig){
		"main did not move":    func(*landRig) {},
		"main moved elsewhere": func(g *landRig) { g.moveMain("main", map[string]string{"other.txt": "o\n"}) },
		"main built too":       func(g *landRig) { g.mainBuilds("b", "b main's\n") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachLand(t, nil, func(t *testing.T, g *landRig, land func() landing) {
				g.built(g.clone, "a", "a ours\n")
				g.commit(g.clone, "ours", map[string]string{"dist/app.js": "a by hand\nb\nc\n", "dist/extra.js": "by hand\n"})
				move(g)
				l := land()
				wantLanded(t, l)
				g.wantFresh(g.remote, l.landed)
			})
		})
	}
}

// A run whose every change is a hand-made edit of built files has nothing left to land.
func TestLandNothingOfOnlyHandMadeEdits(t *testing.T) {
	t.Parallel()
	for name, move := range map[string]func(g *landRig){
		"main did not move": func(*landRig) {},
		"main built too":    func(g *landRig) { g.mainBuilds("b", "b main's\n") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachLand(t, nil, func(t *testing.T, g *landRig, land func() landing) {
				g.commit(g.clone, "by hand", map[string]string{"dist/app.js": "a by hand\nb by hand\nc\n"})
				g.commit(g.clone, "again", map[string]string{"dist/a.js": "by hand\n"})
				move(g)
				wantStopped(t, land(), "already has")
			})
		})
	}
}

// A run that touches no built file never runs the build, so it lands where the tool is missing.
func TestLandBuildsOnlyForBuiltFiles(t *testing.T) {
	t.Parallel()
	eachLand(t, map[string]string{"build.sh": "exit 3\n"}, func(t *testing.T, g *landRig, land func() landing) {
		g.commit(g.clone, "ours", map[string]string{"app.txt": "ours\n"})
		g.mainBuilds("b", "b main's\n")
		wantLanded(t, land())
	})
}

// A branch with a merge of its own is merged with main (V1), and its built files are rebuilt too.
func TestLandWorktreeRebuildsAMerge(t *testing.T) {
	t.Parallel()
	g := newBuildRig(t, nil)
	g.built(g.clone, "a", "a ours\n")
	g.commit(g.clone, "ours", nil)
	g.moveMain("first", map[string]string{"one.txt": "1\n"})
	gitT(t, g.clone, "fetch", "-q", "origin")
	gitT(t, g.clone, "merge", "-q", "--no-edit", "origin/main")
	approved := gitT(t, g.clone, "rev-parse", "HEAD")
	g.mainBuilds("b", "b main's\n")
	c, err := g.worktree(approved)
	if err != nil {
		t.Fatal(err)
	}
	wantVerdict(t, c, LandRuleLand)
	gitT(t, g.clone, "merge-base", "--is-ancestor", approved, "HEAD")
	g.wantFresh(g.clone, c.Head)
	if msg := gitT(t, g.clone, "log", "-1", "--format=%B"); strings.Contains(msg, "#") {
		t.Errorf("the merge's message has git's comments: %q", msg)
	}
}

// A rebuild that changed the commit is not the tree whose checks passed: they run again even where
// the base branch changed none of the run's files.
func TestRunLandRechecksARebuild(t *testing.T) {
	t.Parallel()
	g := newBuildRig(t, map[string]string{GatesFile: "rebase_recheck: disjoint\nchecks:\n  - {name: ok, run: 'true'}\n"})
	g.built(g.clone, "a", "a ours\n")
	sha := g.commit(g.clone, "ours", nil)
	g.moveMain("a source, its built files forgotten", map[string]string{"src/d.txt": "d\n"})
	res := g.land(sha, sha, nil)
	if res.Outcome != LandLanded || !res.Rechecked {
		t.Fatalf("land: %+v", res)
	}
	g.wantFresh(g.remote, res.Landed)
}

// A land with a conflict in built files goes the whole way of a V2 land on the commit the build made:
// the check for an untried environment file, the setup of the checks, the checks and the push. The
// scratch checkouts are gone after it, however it ended.
func TestRunLandTakesTheRebuiltCommitThroughEveryCheck(t *testing.T) {
	t.Parallel()
	const fresh = "cat src/*.txt | cmp - dist/app.js"
	const file = "version: 1\ncheck: 'true'\n"
	for name, tt := range map[string]struct {
		environment bool // the run changes the environment file
		byHand      bool // main stays, and the run edited a built file by hand
		tried       string
		setup       string
		outcome     string
		says        string
	}{
		"lands":                             {setup: "true", outcome: LandLanded},
		"lands an edit made by hand":        {byHand: true, setup: "true", outcome: LandLanded},
		"its setup fails":                   {setup: "exit 4", outcome: LandChecksFailed, says: "environment of the required checks"},
		"tried before the rebuild":          {environment: true, tried: EnvironmentFingerprint(file), setup: "true", outcome: LandNotRun, says: "a commit no try has passed"},
		"tried with an edit made by hand":   {environment: true, byHand: true, tried: EnvironmentFingerprint(file), setup: "true", outcome: LandNotRun, says: "a commit no try has passed"},
		"changes the environment, a revert": {environment: true, tried: landAnyEnvironment, setup: "true", outcome: LandLanded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newBuildRig(t, map[string]string{GatesFile: "checks:\n  - {name: fresh, run: 'test \"$(cat \"$SEEN\")\" = \"$(git rev-parse HEAD)\" && " +
				"test \"$INTELLIGENCE_GATE_SHA\" = \"$(git rev-parse HEAD)\" && " + fresh + "'}\n"})
			g.built(g.clone, "a", "a ours\n")
			files := map[string]string{}
			if tt.environment {
				files[EnvironmentFile] = file
			}
			if tt.byHand {
				files["dist/app.js"] = "a by hand\nb\nc\n"
			}
			sha := g.commit(g.clone, "ours", files)
			main := g.remoteMain()
			if !tt.byHand {
				main = g.mainBuilds("b", "b main's\n")
			}
			seen, scratch := filepath.Join(t.TempDir(), "seen"), t.TempDir()
			setup := "git rev-parse HEAD > $SEEN && " + fresh + " && " + tt.setup
			env := append(g.env(), EnvCheckEnvironment+`={"env":{"SEEN":"`+seen+`"},"setup":{"run":["`+setup+`"],"timeoutSeconds":30}}`)
			// attested: the checks passed on the commit asked, which is not the one that would land
			res := g.landEnv(sha, sha, env, func(o *LandOptions) {
				o.Scratch, o.Environment, o.Approval = filepath.Join(scratch, "land"), tt.tried, &LandApproval{Sha: sha}
			})
			if res.Outcome != tt.outcome || !strings.Contains(res.Detail, tt.says) || LandEvidenceProblem(res) != "" {
				t.Fatalf("land %+v", res)
			}
			if left, err := os.ReadDir(scratch); err != nil || len(left) != 0 {
				t.Errorf("left %v in the scratch folder (%v)", left, err)
			}
			if left := gitT(t, g.clone, "worktree", "list", "--porcelain"); strings.Count(left, "worktree ") != 1 {
				t.Errorf("left worktrees: %s", left)
			}
			ran, err := os.ReadFile(seen)
			if tt.outcome == LandNotRun {
				if !os.IsNotExist(err) || len(res.Checks) != 0 {
					t.Errorf("the setup or a check ran for an untried environment: %q %v %+v", ran, err, res.Checks)
				}
			}
			if tt.outcome != LandLanded {
				if at := g.remoteMain(); at != main {
					t.Fatalf("main moved to %s", at)
				}
				return
			}
			if got := checkResults(res); got != "fresh:pass" || !res.Rechecked {
				t.Fatalf("checks %q: %+v", got, res)
			}
			if at := g.remoteMain(); at != res.Landed || at == sha || strings.TrimSpace(string(ran)) != at {
				t.Fatalf("main is at %s, landed %s, and the setup saw %s", at, res.Landed, ran)
			}
			if parent := gitT(t, g.remote, "rev-parse", res.Landed+"^"); parent != main {
				t.Fatalf("landed on %s, want %s", parent, main)
			}
			g.wantFresh(g.remote, res.Landed)
		})
	}
}
