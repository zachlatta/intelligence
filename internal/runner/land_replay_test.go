package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// repack leaves the offer of r's commits anew, without the objects drop names.
func (p *pushRig) repack(t *testing.T, out string, r *LandResult, sha string, drop ...string) {
	t.Helper()
	for _, f := range landOfferFiles {
		_ = os.Remove(filepath.Join(out, f))
	}
	if err := writeOffer(t.Context(), p.g.env(), p.clone, out, r.Base, r.Landed, LandOptions{Sha: sha}); err != nil {
		t.Fatal(err)
	}
	if len(drop) == 0 {
		return
	}
	pack := filepath.Join(out, landFilesName)
	gitT(t, out, "index-pack", "-o", filepath.Join(t.TempDir(), "files.idx"), pack)
	all, err := offerObjects(t.Context(), p.g.env(), p.clone, r.Base, r.Landed, sha, sha, "")
	if err != nil {
		t.Fatal(err)
	}
	ids := slices.DeleteFunc(strings.Fields(all), func(id string) bool { return slices.Contains(drop, id) })
	if err := os.Remove(pack); err != nil {
		t.Fatal(err)
	}
	if err := packObjects(t.Context(), p.g.env(), p.clone, strings.Join(ids, "\n")+"\n", pack); err != nil {
		t.Fatal(err)
	}
}

// A rule is read only from a repository that has it: a file a tree names, and whose content is not there, is
// an error and never a commit without the file.
func TestRulesAreNeverReadAsAbsent(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	g.moveMain("rules", map[string]string{LandListFile: "risk cfg/\n", gatesAgents: "Run make test.\n"})
	head := g.remoteMain()
	env := g.env()
	if l, err := landListAt(t.Context(), env, g.remote, head); err != nil || len(l.Risk) != 1 {
		t.Fatalf("the list: %+v %v", l, err)
	}
	if l, err := landListAt(t.Context(), env, g.remote, head+"^"); err != nil || len(l.Risk) != 0 {
		t.Fatalf("a commit with no list: %+v %v", l, err)
	}
	without := func(p string) string {
		repo := filepath.Join(t.TempDir(), "bare.git")
		gitT(t, t.TempDir(), "clone", "-q", "--bare", "--no-local", g.remote, repo)
		pack, _ := filepath.Glob(filepath.Join(repo, "objects", "pack", "*.pack"))
		if len(pack) != 1 {
			t.Fatalf("packs %v", pack)
		}
		id := gitT(t, repo, "rev-parse", head+":"+p)
		ids := strings.Fields(gitT(t, repo, "cat-file", "--batch-check=%(objectname)", "--batch-all-objects"))
		ids = slices.DeleteFunc(ids, func(o string) bool { return o == id })
		moved := filepath.Join(t.TempDir(), "p.pack")
		if err := packObjects(t.Context(), env, repo, strings.Join(ids, "\n")+"\n", moved); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{pack[0], strings.TrimSuffix(pack[0], ".pack") + ".idx"} {
			if err := os.Remove(f); err != nil {
				t.Fatal(err)
			}
		}
		to := filepath.Join(repo, "objects", "pack", "pack-test.pack")
		if err := os.Rename(moved, to); err != nil {
			t.Fatal(err)
		}
		gitT(t, repo, "index-pack", to)
		return repo
	}
	if l, err := landListAt(t.Context(), env, without(LandListFile), head); err == nil {
		t.Errorf("a list that is not there: %+v", l)
	}
	if c, from, err := gatesConfigAt(t.Context(), env, without(GatesFile), head); err == nil {
		t.Errorf("checks that are not there: %+v from %s", c, from)
	}
}

// Whatever file the host's decisions read has to be in the offer.
func TestHostPushesNothingWithAFileLeftOut(t *testing.T) {
	t.Parallel()
	for name, of := range map[string]func(r *LandResult) string{
		"the land rules": func(r *LandResult) string { return r.Base + ":" + LandListFile },
		"the checks":     func(r *LandResult) string { return r.Landed + ":" + GatesFile },
		"a changed file": func(r *LandResult) string { return r.Landed + ":cfg/x.txt" },
		"its old copy":   func(r *LandResult) string { return r.Base + ":cfg/x.txt" },
		"main's change":  func(r *LandResult) string { return r.Base + ":cfg/y.txt" },
	} {
		for _, approved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, signed off %v", name, approved), func(t *testing.T) {
				t.Parallel()
				p := newPushRig(t, landGates)
				p.g.moveMain("rules", map[string]string{LandListFile: "risk cfg/\n", "cfg/x.txt": "x\n", "cfg/y.txt": "y\n"})
				gitT(t, p.clone, "pull", "-q", "origin", "main")
				sha := p.g.commit(p.clone, "x", map[string]string{"cfg/x.txt": "x2\n"})
				main := p.g.moveMain("y", map[string]string{"cfg/y.txt": "y2\n"})
				q := p.req(sha)
				if approved {
					q.Approval = &LandApproval{Sha: sha}
				}
				p.edit = func(out string, r *LandResult) {
					if approved != (r.Outcome == LandReviewNeeded) {
						t.Errorf("the runner's own answer: %+v", r)
					}
					gitT(t, p.clone, "checkout", "-q", "--detach", r.Base)
					gitT(t, p.clone, "cherry-pick", sha)
					r.Landed, r.Outcome, r.Detail = gitT(t, p.clone, "rev-parse", "HEAD"), LandReady, ""
					p.repack(t, out, r, sha, gitT(t, p.clone, "rev-parse", of(r)))
				}
				res := p.land(t, q)
				if res.Outcome != LandNotRun || !strings.Contains(res.Detail, "left out") || p.g.remoteMain() != main {
					t.Fatalf("land %+v", res)
				}
			})
		}
	}
}

// What the container adds beside the outcomes of the declared checks is nothing the land keeps.
func TestHostKeepsOneOutcomeOfEachDeclaredCheck(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates)
	sha := p.g.commit(p.clone, "a", map[string]string{"a.txt": "a\n"})
	p.edit = func(_ string, r *LandResult) {
		r.Checks = append(r.Checks, GateOutcome{Name: "other", Result: "unknown"})
		r.Rechecked, r.RecheckSkipped = false, "it says so"
	}
	res := p.land(t, p.req(sha))
	if res.Outcome != LandLanded || checkResults(res) != "readme:pass,public:pass" || !res.Rechecked || res.RecheckSkipped != "" || p.g.remoteMain() != sha {
		t.Fatalf("land %+v", res)
	}
}

// Every commit that becomes history is one of those asked for, as a rebase leaves it.
func TestHostPushesOnlyTheCommitsAskedFor(t *testing.T) {
	t.Parallel()
	moved := func(p *pushRig) { p.g.moveMain("m", map[string]string{"m.txt": "m\n"}) }
	for name, tc := range map[string]struct {
		before func(p *pushRig)
		offer  func(t *testing.T, p *pushRig, r *LandResult, sha string)
		says   string
	}{
		"two more that undo each other": {moved, func(t *testing.T, p *pushRig, r *LandResult, _ string) {
			p.g.commit(p.clone, "extra", map[string]string{"extra.txt": "x\n"})
			gitT(t, p.clone, "rm", "-q", "extra.txt")
			p.g.commit(p.clone, "a", map[string]string{"a.txt": "a\n"})
		}, "2 commits where 1"},
		"an empty one more": {moved, func(t *testing.T, p *pushRig, _ *LandResult, sha string) {
			gitT(t, p.clone, "cherry-pick", sha)
			gitT(t, p.clone, "commit", "-q", "--allow-empty", "-m", "extra")
		}, "2 commits where 1"},
		"another message": {moved, func(_ *testing.T, p *pushRig, _ *LandResult, _ string) {
			p.g.commit(p.clone, "other words", map[string]string{"a.txt": "a\n"})
		}, "message or author"},
		"another author": {moved, func(t *testing.T, p *pushRig, _ *LandResult, sha string) {
			gitT(t, p.clone, "cherry-pick", sha)
			gitT(t, p.clone, "commit", "-q", "--amend", "--no-edit", "--author=Other <other@example.com>")
		}, "message or author"},
		"a merge": {moved, func(t *testing.T, p *pushRig, r *LandResult, sha string) {
			gitT(t, p.clone, "merge", "-q", "--no-edit", sha)
		}, "does not follow"},
		"a copy of one on the base already": {func(*pushRig) {}, func(t *testing.T, p *pushRig, _ *LandResult, sha string) {
			gitT(t, p.clone, "cherry-pick", sha)
			gitT(t, p.clone, "commit", "-q", "--amend", "--no-edit", "--date=2001-01-01T00:00:00Z")
		}, "not the ones asked for"},
	} {
		for _, approved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, signed off %v", name, approved), func(t *testing.T) {
				t.Parallel()
				p := newPushRig(t, landGates)
				sha := p.g.commit(p.clone, "a", map[string]string{"a.txt": "a\n"})
				tc.before(p)
				main := p.g.remoteMain()
				p.edit = func(out string, r *LandResult) {
					gitT(t, p.clone, "checkout", "-q", "--detach", r.Base)
					tc.offer(t, p, r, sha)
					r.Landed = gitT(t, p.clone, "rev-parse", "HEAD")
					p.repack(t, out, r, sha)
				}
				q, want := p.req(sha), LandNotRun
				if approved {
					q.Approval, want = &LandApproval{Sha: sha}, LandPatchChanged
				}
				res := p.land(t, q)
				if res.Outcome != want || !strings.Contains(res.Detail, tc.says) || p.g.remoteMain() != main {
					t.Fatalf("land %+v, want %s: %s", res, want, tc.says)
				}
			})
		}
	}
}

// A signed-off land is compared with the approved commit itself, by the runner and by the host.
func TestHostComparesWithTheApprovedCommitItself(t *testing.T) {
	t.Parallel()
	rig := func(t *testing.T) (p *pushRig, sha string, a *LandApproval) {
		p = newPushRig(t, landGates)
		p.g.moveMain("f", map[string]string{"f.txt": "1\n2\n3\n"})
		gitT(t, p.clone, "pull", "-q", "origin", "main")
		base := p.g.remoteMain()
		approved := p.g.commit(p.clone, "add x", map[string]string{"f.txt": "x\n1\n2\n3\n"})
		patch, err := PatchIDs(t.Context(), p.g.env(), p.clone, base, approved)
		if err != nil {
			t.Fatal(err)
		}
		gitT(t, p.clone, "checkout", "-q", "--detach", base)
		sha = p.g.commit(p.clone, "add x", map[string]string{"f.txt": "1\n2\n3\nx\n"})
		return p, sha, &LandApproval{Sha: approved, Base: base, Patch: patch}
	}
	refused := func(t *testing.T, p *pushRig, sha string, a *LandApproval, says string) {
		t.Helper()
		main := p.g.remoteMain()
		q := p.req(sha)
		q.Approval = a
		res := p.land(t, q)
		if res.Outcome != LandPatchChanged || !strings.Contains(res.Detail, says) || p.g.remoteMain() != main {
			t.Fatalf("land %+v, want %s: %s", res, LandPatchChanged, says)
		}
	}
	ready := func(t *testing.T, p *pushRig, sha string, a *LandApproval) {
		p.edit = func(out string, r *LandResult) {
			r.Landed, r.Outcome, r.Detail, r.Check = sha, LandReady, "", nil
			for _, f := range landOfferFiles {
				_ = os.Remove(filepath.Join(out, f))
			}
			if err := writeOffer(t.Context(), p.g.env(), p.clone, out, r.Base, sha, LandOptions{Sha: sha, Approval: a}); err != nil {
				t.Error(err)
			}
		}
	}
	t.Run("offered with it", func(t *testing.T) {
		t.Parallel()
		p, sha, a := rig(t)
		ready(t, p, sha, a)
		refused(t, p, sha, a, "it was edited in f.txt")
	})
	t.Run("offered without it", func(t *testing.T) {
		t.Parallel()
		p, sha, a := rig(t)
		ready(t, p, sha, nil)
		refused(t, p, sha, a, "is not there to compare")
	})
	t.Run("a checkout without it", func(t *testing.T) {
		t.Parallel()
		p, sha, a := rig(t)
		a.Sha = strings.Repeat("d", 40)
		refused(t, p, sha, a, "is not there to compare")
	})
}

// The shapes a run's commits take, each landed by the host as the runner made it ready.
func TestHostLandsEveryShapeOfWork(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("line\n", 30)
	for name, tc := range map[string]struct {
		work    func(t *testing.T, p *pushRig)
		outcome string
	}{
		"messages of every kind": {func(t *testing.T, p *pushRig) {
			for i, m := range []string{"no body\n", "# a heading\n\n\nBody  \n\n# not a comment\n", "Überschrift\n\nSigned-off-by: A <a@example.com>\n\n\n"} {
				p.g.write(p.clone, map[string]string{"f.txt": strings.Repeat("x", i+1)})
				gitT(t, p.clone, "add", "-A")
				gitT(t, p.clone, "commit", "-q", "--cleanup=verbatim", "-m", m)
			}
			gitT(t, p.clone, "commit", "-q", "--allow-empty", "-m", "empty from the start")
		}, LandLanded},
		"a merge of main": {func(t *testing.T, p *pushRig) {
			p.g.commit(p.clone, "a", map[string]string{"a.txt": "1\n2\n3\n4\n5\n6\n7\n8\n9\n"})
			p.g.moveMain("b", map[string]string{"b.txt": "b\n"})
			gitT(t, p.clone, "fetch", "-q")
			gitT(t, p.clone, "merge", "-q", "--no-edit", "origin/main")
			p.g.commit(p.clone, "a2", map[string]string{"a.txt": "1\n2\n3\n4\n5\n6\n7\n8\nnine\n", "b.txt": "b\nmine\n"})
		}, LandLanded},
		"a merge that settled a conflict": {func(t *testing.T, p *pushRig) {
			p.g.commit(p.clone, "a", map[string]string{"README.md": "ours\n"})
			p.g.moveMain("b", map[string]string{"README.md": "theirs\n"})
			gitT(t, p.clone, "fetch", "-q")
			gitT(t, p.clone, "merge", "-q", "-s", "ours", "--no-edit", "origin/main")
			p.g.commit(p.clone, "a2", map[string]string{"a.txt": "a\n"})
		}, LandConflict},
		"a revert": {func(t *testing.T, p *pushRig) {
			p.g.moveMain("bad", map[string]string{"README.md": "bad\n"})
			gitT(t, p.clone, "pull", "-q", "origin", "main")
			gitT(t, p.clone, "revert", "--no-edit", "HEAD")
		}, LandLanded},
		"an edit of a file main moved, and a deletion": {func(t *testing.T, p *pushRig) {
			p.g.moveMain("f", map[string]string{"f.txt": long + "end\n", "gone.txt": "gone\n"})
			gitT(t, p.clone, "pull", "-q", "origin", "main")
			gitT(t, p.clone, "rm", "-q", "gone.txt")
			p.g.commit(p.clone, "edit", map[string]string{"f.txt": "start\n" + long + "end\n"})
			gitT(t, p.g.other, "pull", "-q", "--rebase", "origin", "main")
			gitT(t, p.g.other, "mv", "f.txt", "g.txt")
			gitT(t, p.g.other, "commit", "-q", "-m", "mv")
		}, LandLanded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPushRig(t, landGates)
			tc.work(t, p)
			sha := gitT(t, p.clone, "rev-parse", "HEAD")
			p.g.moveMain("last", map[string]string{"last.txt": "last\n"})
			if res := p.land(t, p.req(sha)); res.Outcome != tc.outcome {
				t.Fatalf("land %+v", res)
			}
		})
	}
}

// A host client that stops between two tries leaves the land to the next one, which goes on counting.
func TestHostLandStoppedBetweenTries(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates)
	ctx, stop := context.WithCancel(t.Context())
	p.cfg.landWait = func(int) time.Duration { stop(); return time.Hour }
	p.restart(t)
	sha := p.g.commit(p.clone, "a", map[string]string{"a.txt": "a\n"})
	p.ready = func(try int) {
		if try == 1 {
			p.g.moveMain("m", map[string]string{"m.txt": "m\n"})
		}
	}
	q := p.req(sha)
	if res, err := p.m.Land(ctx, q); !errors.Is(err, context.Canceled) {
		t.Fatalf("the stopped client: %+v %v", res, err)
	}
	rec, err := readLandRecord(filepath.Join(p.dir, "land", "7.json"))
	if err != nil || rec.State != landChecking || rec.Try != 2 {
		t.Fatalf("receipt %+v %v", rec, err)
	}
	p.cfg.landWait = func(int) time.Duration { return 0 }
	p.restart(t)
	q.Redelivery = true
	if res := p.land(t, q); res.Outcome != LandLanded || res.Attempts != 2 || res.Landed != p.g.remoteMain() {
		t.Fatalf("land %+v", res)
	}
}
