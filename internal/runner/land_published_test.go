package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A land is decided on the commits as they are published: with the parents and the content that their ids name.

// localView gives repo a graft that says commit has the parent, and a replacement of commit old by new.
func localView(t *testing.T, repo, commit, parent, old, new string) {
	t.Helper()
	dir := gitT(t, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err := os.MkdirAll(filepath.Join(dir, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "info", "grafts"), []byte(commit+" "+parent+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if old != "" {
		gitT(t, repo, "update-ref", "refs/replace/"+old, new)
	}
}

func TestLandGitReadsCommitsAsPublished(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	first := gitT(t, g.clone, "rev-parse", "HEAD")
	second := g.commit(g.clone, "second", map[string]string{"a.txt": "a\n"})
	third := g.commit(g.clone, "third", map[string]string{"a.txt": "b\n"})
	localView(t, g.clone, third, first, second, first)
	dir := t.TempDir()
	own, err := isolatedGitEnv(g.env(), dir)
	if err != nil {
		t.Fatal(err)
	}
	plain := withEnv(g.env(), "GIT_CONFIG_GLOBAL="+os.DevNull)
	if got, err := git(t.Context(), plain, g.clone, "rev-parse", third+"^"); err != nil || got != first {
		t.Fatalf("the rig's graft has no effect: %s %v", got, err)
	}
	for name, env := range map[string][]string{
		"the runner's own":  own,
		"the host's":        hostGit{dir: g.clone, home: dir}.env(),
		"a train's":         trainCleanEnv(g.env()),
		"a host's releases": TrainHost{}.env(),
	} {
		if got, err := git(t.Context(), env, g.clone, "rev-parse", third+"^"); err != nil || got != second {
			t.Errorf("%s git reads the parent as %s (%v), want %s", name, short(got), err, short(second))
		}
		if got, err := git(t.Context(), env, g.clone, "show", "-s", "--format=%s", second); err != nil || got != "second" {
			t.Errorf("%s git reads another commit: %q %v", name, got, err)
		}
	}
}

// The host's decisions are the same in a repository with a graft and a replacement as without.
func TestHostDecidesOnCommitsAsPublished(t *testing.T) {
	t.Parallel()
	for _, approved := range []bool{false, true} {
		g := newLandRig(t, landGates)
		sha := g.commit(g.clone, "a", map[string]string{"a.txt": "a\n"})
		base := g.moveMain("m", map[string]string{"m.txt": "m\n"})
		gitT(t, g.clone, "fetch", "-q")
		gitT(t, g.clone, "checkout", "-q", "--detach", base)
		more := g.commit(g.clone, "one more", map[string]string{"more.txt": "x\n"})
		gitT(t, g.clone, "rm", "-q", "more.txt")
		gitT(t, g.clone, "commit", "-q", "-m", "without it")
		gitT(t, g.clone, "cherry-pick", sha)
		landed := gitT(t, g.clone, "rev-parse", "HEAD")
		localView(t, g.clone, landed, base, more, base)
		q, want := LandRequest{Sha: sha}, LandNotRun
		if approved {
			q.Approval, want = &LandApproval{Sha: sha}, LandPatchChanged
		}
		env := attributesOf(hostGit{dir: g.clone, home: t.TempDir()}.env(), base)
		res, err := checkOffer(t.Context(), env, g.clone, q, ownLandSetup{}, LandResult{Outcome: LandReady, Sha: sha, Base: base, Landed: landed, Branch: "main",
			Checks: []GateOutcome{{Name: "readme", Result: GatePass, Required: true}}})
		if err != nil || res.Outcome != want || !strings.Contains(res.Detail, "3 commits where 1") {
			t.Errorf("signed off %v: %+v %v", approved, res, err)
		}
	}
}

// What a checkout's own view of its commits says changes nothing of what the host pushes.
func TestHostPushesCommitsAsPublished(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates)
	first := gitT(t, p.clone, "rev-parse", "HEAD")
	middle := p.g.commit(p.clone, "a", map[string]string{"a.txt": "a\n"})
	sha := p.g.commit(p.clone, "b", map[string]string{"b.txt": "b\n"})
	p.g.moveMain("m", map[string]string{"m.txt": "m\n"})
	other := gitT(t, p.clone, "commit-tree", first+"^{tree}", "-m", "other")
	localView(t, p.clone, sha, first, middle, other)
	q := p.req(sha)
	q.Approval = &LandApproval{Sha: sha}
	res := p.land(t, q)
	if res.Outcome != LandLanded || res.Files != 2 {
		t.Fatalf("land %+v", res)
	}
	if got := gitT(t, p.g.remote, "log", "--format=%s", "main"); got != "b\na\nm\nfirst" {
		t.Fatalf("main has %q", got)
	}
}

// autoRig is a change that a risk review approved without a person, on a main that moved since.
func autoRig(t *testing.T) (p *pushRig, sha string, a *LandApproval) {
	t.Helper()
	p = newPushRig(t, landGates)
	p.g.moveMain("files", map[string]string{".gitattributes": "*.dat binary\n", "x.dat": "one\n", "old.txt": "old\n", "sub/keep.txt": "keep\n"})
	gitT(t, p.clone, "pull", "-q", "origin", "main")
	base := p.g.remoteMain()
	p.g.commit(p.clone, "first", map[string]string{"x.dat": "two\n", "sub/.gitattributes": "*.txt -diff\n"})
	gitT(t, p.clone, "rm", "-q", "old.txt")
	sha = p.g.commit(p.clone, "second", map[string]string{"sub/new.txt": "new\n"})
	p.g.moveMain("theirs", map[string]string{"theirs.txt": "t\n"})
	paths := []string{"old.txt", "sub/.gitattributes", "sub/new.txt", "x.dat"} // sorted, as the review's digest has them
	return p, sha, &LandApproval{Sha: sha, Base: base, ReviewDigest: TrainDigest(paths)}
}

func TestHostLandsAnAutomaticallyApprovedChange(t *testing.T) {
	t.Parallel()
	for _, partial := range []bool{false, true} {
		p, sha, a := autoRig(t)
		if partial { // a clone that lacks the files it did not check out
			gitT(t, p.g.remote, "config", "uploadpack.allowFilter", "true")
			gitT(t, p.g.remote, "config", "uploadpack.allowAnySHA1InWant", "true")
			gitT(t, p.clone, "push", "-q", "origin", sha+":refs/heads/work")
			if err := os.RemoveAll(p.clone); err != nil {
				t.Fatal(err)
			}
			gitT(t, p.c.Work, "clone", "-q", "--no-checkout", "--filter=blob:none", "file://"+p.g.remote, p.clone)
		}
		q := p.req(sha)
		q.Approval = a
		res := p.land(t, q)
		if res.Outcome != LandLanded || res.Landed != p.g.remoteMain() || res.Files != 4 || res.Check == nil || res.Check.Changed != "" {
			t.Fatalf("partial %v: land %+v", partial, res)
		}
	}
}

// An automatic approval stands for one commit, on one base, with one set of paths, all of which the host reads.
func TestHostHoldsAnAutomaticApprovalToWhatWasReviewed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		edit    func(t *testing.T, p *pushRig, a *LandApproval)
		drop    string // a path of the approved commit whose content is not in the offer
		without bool   // the offer lacks the approved commit
		outcome string
		says    string
	}{
		"another digest": {edit: func(_ *testing.T, _ *pushRig, a *LandApproval) {
			a.ReviewDigest = TrainDigest([]string{"old.txt"})
		}, outcome: LandPatchChanged, says: "must cover all committed paths"},
		"another base": {edit: func(t *testing.T, p *pushRig, a *LandApproval) {
			a.Base = gitT(t, p.clone, "rev-parse", a.Base+"^")
		}, outcome: LandPatchChanged, says: "verified merge base"},
		"no base": {edit: func(_ *testing.T, _ *pushRig, a *LandApproval) { a.Base = "" }, outcome: LandPatchChanged, says: "verified merge base"},
		"another commit": {edit: func(t *testing.T, p *pushRig, a *LandApproval) {
			a.Sha = p.g.commit(p.clone, "third", map[string]string{"third.txt": "3\n"})
		}, outcome: LandPatchChanged, says: "must cover all committed paths"},
		"a commit that is not there": {without: true, edit: func(t *testing.T, p *pushRig, a *LandApproval) {
			a.Sha = gitT(t, p.clone, "commit-tree", a.Sha+"^{tree}", "-p", a.Sha+"^", "-m", "reviewed")
		}, outcome: LandPatchChanged, says: "verified merge base"},
		"a file that is not there":  {drop: "sub/new.txt", outcome: LandNotRun, says: "left out"},
		"attributes not there":      {drop: "sub/.gitattributes", outcome: LandNotRun, says: "left out"},
		"main's attributes missing": {drop: ".gitattributes", outcome: LandNotRun, says: "left out"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, sha, a := autoRig(t)
			if tc.edit != nil {
				tc.edit(t, p, a)
			}
			main := p.g.remoteMain()
			p.edit = func(out string, r *LandResult) {
				// The runner's own comparison is not what holds it.
				gitT(t, p.clone, "checkout", "-q", "--detach", r.Base)
				gitT(t, p.clone, "cherry-pick", sha+"~2.."+sha)
				r.Landed, r.Outcome, r.Detail, r.Check = gitT(t, p.clone, "rev-parse", "HEAD"), LandReady, "", nil
				r.Checks = []GateOutcome{{Name: "readme", Run: "test -f README.md", Required: true, Result: GatePass}}
				offered := LandOptions{Sha: sha, Approval: a}
				if tc.without {
					offered.Approval = nil
				}
				for _, f := range landOfferFiles {
					_ = os.Remove(filepath.Join(out, f))
				}
				if err := writeOffer(context.Background(), p.g.env(), p.clone, out, r.Base, r.Landed, offered); err != nil {
					t.Error(err)
				}
				if tc.drop != "" {
					p.repack(t, out, r, sha, gitT(t, p.clone, "rev-parse", a.Sha+":"+tc.drop))
				}
			}
			q := p.req(sha)
			q.Approval = a
			res := p.land(t, q)
			if res.Outcome != tc.outcome || !strings.Contains(res.Detail, tc.says) || res.Pushed || p.g.remoteMain() != main {
				t.Fatalf("land %+v, want %s: %s", res, tc.outcome, tc.says)
			}
		})
	}
}
