package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Landing after a duplicate delivery: everything here uses independent local Git fixtures only.

const landGatesDeploy = landGates + "deploy_version_url: https://deploy.example.com/version\n"

// A pushed land says so, and keeps everything the server needs to check it: the base it rebased
// on, the commit it pushed, the range, the files, the rechecks and the landed commit's deploy.
func TestRunLandPushedKeepsItsReceipt(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGatesDeploy)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	moved := g.moveMain("add b", map[string]string{"b.txt": "b\n"})

	res := g.land(sha, sha, nil)
	if res.Outcome != LandLanded || !res.Pushed || res.Protocol != LandProtocol || res.Branch != "main" {
		t.Fatalf("land: %+v", res)
	}
	if res.Base != moved || res.Landed != g.remoteMain() || res.Range != moved+".."+res.Landed || res.Files != 1 || !res.Rechecked {
		t.Fatalf("receipt: %+v", res)
	}
	if res.Deploy == nil || res.Deploy.VersionURL != "https://deploy.example.com/version" {
		t.Fatalf("deploy %+v", res.Deploy)
	}
}

// A land with no required check to run again still says why it did not recheck, so the server
// can tell a complete receipt from one that lost its checks.
func TestRunLandSaysWhyItDidNotRecheck(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, "checks:\n  - {name: public, run: 'true', public: true}\n")
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	res := g.land(sha, "", nil)
	if res.Outcome != LandLanded || !res.Pushed || res.Rechecked || res.RecheckSkipped == "" {
		t.Fatalf("land: %+v", res)
	}
}

// The bug: one land delivered twice. The first delivery pushed the rebased commit; the second,
// rebasing the same commit on what the first pushed, drops every change. That is not a land: it
// pushed nothing, and a patch-equivalent base proves nothing about who pushed it. It must not come
// back landed with base equal to landed, and must not read the deploy from main's tip, which has
// moved on with a new deploy configuration.
func TestRunLandAnEmptyRebaseIsNotLanded(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGatesDeploy)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	g.moveMain("add b", map[string]string{"b.txt": "b\n"})

	first := g.land(sha, sha, nil)
	if first.Outcome != LandLanded || !first.Pushed {
		t.Fatalf("first delivery: %+v", first)
	}
	// main moves on with a new deploy configuration.
	tip := g.moveMain("new deploy", map[string]string{GatesFile: landGates + "deploy_version_url: https://other.example.com/version\n"})

	second := g.land(sha, sha, nil)
	if second.Outcome == LandLanded || second.Outcome != LandEquivalent || second.Pushed {
		t.Fatalf("second delivery: %+v", second)
	}
	if second.Landed != "" || second.Deploy != nil || second.Range != "" || second.Files != 0 {
		t.Fatalf("second delivery claims a landed commit: %+v", second)
	}
	if second.Base != tip || g.remoteMain() != tip {
		t.Fatalf("base %s, remote %s, want %s", second.Base, g.remoteMain(), tip)
	}
	if n := gitT(t, g.remote, "log", "--format=%s", "main"); strings.Count(n, "add a") != 1 {
		t.Fatalf("main has the change more than once:\n%s", n)
	}
}

// Two overlapping deliveries of one land, each rebasing at its own time, make different rebased
// commits; only one is pushed, and the other never comes back landed.
func TestRunLandOverlappingDeliveriesPushOnce(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	g.moveMain("add b", map[string]string{"b.txt": "b\n"})

	var inner LandResult
	outer := g.land(sha, sha, func(o *LandOptions) {
		o.beforePush = func(attempt int, _ string) {
			if attempt != 1 {
				return
			}
			// The other delivery, with a different committer time, runs and pushes first.
			inner = g.landEnv(sha, sha, append(g.env(), "GIT_COMMITTER_DATE=2001-01-01T00:00:00Z"), nil)
		}
	})
	if inner.Outcome != LandLanded || !inner.Pushed {
		t.Fatalf("inner delivery: %+v", inner)
	}
	if outer.Outcome == LandLanded || outer.Pushed || outer.Landed != "" {
		t.Fatalf("outer delivery: %+v", outer)
	}
	if outer.Outcome != LandEquivalent || outer.Attempts != 2 {
		t.Fatalf("outer delivery: %+v", outer)
	}
	if g.remoteMain() != inner.Landed {
		t.Fatalf("remote %s, want %s", g.remoteMain(), inner.Landed)
	}
}

// A commit the base branch already has is a genuine no-op: nothing pushed, and the result says
// so, with the commit asked as the one on the branch and no deploy to verify.
func TestRunLandAlreadyOnTheBranchIsANoOp(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGatesDeploy)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	gitT(t, g.clone, "push", "-q", "origin", "HEAD:main")
	g.moveMain("add b", map[string]string{"b.txt": "b\n"})

	res := g.land(sha, sha, nil)
	if res.Outcome != LandAlreadyLanded || res.Pushed || res.Landed != sha || res.Range != "" || res.Deploy != nil || res.Files != 0 {
		t.Fatalf("land: %+v", res)
	}
}

// A push whose outcome git cannot report (the remote end hung up after the branch moved) is
// uncertain: not landed, not failed, never retried blindly.
func TestRunLandPushInterruptedAfterTheUpdateIsUncertain(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	// The receiving end dies right after it commits the ref update, before it reports.
	hook := filepath.Join(g.remote, "hooks", "reference-transaction")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\n[ \"$1\" = committed ] && kill -9 $PPID\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	before := g.remoteMain()
	res := g.land(sha, sha, nil)
	if res.Outcome != LandUncertain || res.Pushed || res.Attempts != 1 {
		t.Fatalf("land: %+v", res)
	}
	if !strings.Contains(res.Detail, "may") {
		t.Fatalf("detail %q does not say the push may have happened", res.Detail)
	}
	if g.remoteMain() == before {
		t.Fatal("the fixture's push did not update the branch")
	}
	if res.Candidate != g.remoteMain() || res.Candidate == sha {
		t.Fatalf("it may have pushed %q, and the branch is at %s", res.Candidate, g.remoteMain())
	}
}

// A push interrupted before the update is uncertain too: the client cannot tell the two apart.
func TestRunLandPushInterruptedBeforeTheUpdateIsUncertain(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	if err := os.WriteFile(filepath.Join(g.remote, "hooks", "pre-receive"), []byte("#!/bin/sh\nkill -9 $PPID\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	before := g.remoteMain()
	res := g.land(sha, sha, nil)
	if res.Outcome != LandUncertain || res.Pushed || res.Attempts != 1 || g.remoteMain() != before {
		t.Fatalf("land: %+v (remote %s, was %s)", res, g.remoteMain(), before)
	}
}

// A push git reports up to date (someone else pushed this very commit) is not this land's push.
func TestRunLandUpToDatePushIsNotConfirmed(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	res := g.land(sha, sha, func(o *LandOptions) {
		o.beforePush = func(_ int, landed string) {
			gitT(t, g.clone, "push", "-q", "origin", landed+":refs/heads/main")
		}
	})
	if res.Outcome != LandUncertain || res.Pushed {
		t.Fatalf("land: %+v", res)
	}
}

// A push the remote refuses (a hook says no) is a certain refusal: nothing was pushed.
func TestRunLandRemoteRejectedIsPushFailed(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	if err := os.WriteFile(filepath.Join(g.remote, "hooks", "pre-receive"), []byte("#!/bin/sh\necho no >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := g.land(sha, sha, nil)
	if res.Outcome != LandPushFailed || res.Pushed {
		t.Fatalf("land: %+v", res)
	}
}

// Every path leaves no scratch worktree behind.
func TestRunLandCleansItsScratch(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	scratch := filepath.Join(t.TempDir(), "land")
	res := g.land(sha, sha, func(o *LandOptions) { o.Scratch = scratch })
	if res.Outcome != LandLanded {
		t.Fatalf("land: %+v", res)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatalf("scratch left behind: %v", err)
	}
	if wt := gitT(t, g.clone, "worktree", "list", "--porcelain"); strings.Count(wt, "worktree ") != 1 {
		t.Fatalf("worktrees left:\n%s", wt)
	}
}

// hideRepo makes every git read in dir fail until the returned func puts it back.
func hideRepo(t *testing.T, dir string) func() {
	t.Helper()
	if err := os.Rename(filepath.Join(dir, ".git"), filepath.Join(dir, ".git-hidden")); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Rename(filepath.Join(dir, ".git-hidden"), filepath.Join(dir, ".git")); err != nil {
			t.Fatal(err)
		}
	}
}

// Once the push returned, the land needs no other git read: what the candidate changes and its own
// deploy configuration were read before it, so reads failing after a confirmed push lose neither.
func TestRunLandKeepsWhatItReadBeforeThePush(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGatesDeploy)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	var restore func()
	res := g.land(sha, sha, func(o *LandOptions) {
		o.afterPush = func() { restore = hideRepo(t, g.clone) }
	})
	restore()
	if res.Outcome != LandLanded || !res.Pushed || res.Landed != g.remoteMain() {
		t.Fatalf("land: %+v", res)
	}
	if res.Files != 1 || res.Deploy == nil || res.Deploy.VersionURL != "https://deploy.example.com/version" {
		t.Fatalf("lost what it read before the push: files %d, deploy %+v", res.Files, res.Deploy)
	}
}

// The control: a summary that cannot be read before the push stops the land there: an error (not
// run), nothing pushed, never a land of zero files.
func TestRunLandUnreadableSummaryBeforeThePushIsNotRun(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGatesDeploy)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	before := g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	var restore func()
	o := LandOptions{Origin: "file://" + g.remote, Sha: sha, Attested: sha, Branch: "main", Scratch: filepath.Join(t.TempDir(), "land"), Sleep: func(time.Duration) {},
		beforePush: func(int, string) { restore = hideRepo(t, g.clone) }}
	res, err := RunLand(context.Background(), g.env(), g.clone, o)
	restore()
	if err == nil || res.Pushed || res.Files != 0 || res.Deploy != nil || g.remoteMain() != before {
		t.Fatalf("land: %+v %v (remote %s, was %s)", res, err, g.remoteMain(), before)
	}
}

// A repository whose only check is optional and not public: a recheck after the base moved runs
// that check alone, and whether it passes or fails the land is a land, which the host keeps.
func TestRunLandOptionalOnlyRecheckIsALand(t *testing.T) {
	t.Parallel()
	for _, run := range []string{"'true'", "'false'"} {
		g := newLandRig(t, "checks:\n  - {name: lint, run: "+run+", required: false}\n")
		sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
		g.moveMain("add b", map[string]string{"b.txt": "b\n"})
		res := g.land(sha, sha, nil)
		if res.Outcome != LandLanded || !res.Pushed || !res.Rechecked || len(res.Checks) != 1 || res.Checks[0].Required {
			t.Fatalf("%s: land %+v", run, res)
		}
		if why := LandEvidenceProblem(res); why != "" {
			t.Fatalf("%s: %s", run, why)
		}
		if kept := checkLandResult(res); kept.Outcome != LandLanded || !kept.Pushed {
			t.Fatalf("%s: the host reports %+v", run, kept)
		}
	}
}
