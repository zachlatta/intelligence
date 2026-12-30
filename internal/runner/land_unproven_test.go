package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A named refusal proves nothing by itself: a push that arrived twice can hear a hook refuse its second arrival,
// once the first moved the branch. Only a reading of the branch that does not have the commit makes it proof.
func TestNamedRefusalNeedsTheBranchRead(t *testing.T) {
	t.Parallel()
	for _, host := range []bool{true, false} {
		for _, arrived := range []bool{true, false} {
			for _, read := range []bool{true, false} {
				t.Run(fmt.Sprintf("host=%v/arrived=%v/read=%v", host, arrived, read), func(t *testing.T) {
					t.Parallel()
					g := newLandRig(t, landGates)
					away := false
					inner := g.overHTTP(func(w http.ResponseWriter, arrive func() *httptest.ResponseRecorder) {
						if arrived {
							arrive()
						}
						if err := os.WriteFile(filepath.Join(g.remote, "hooks", "pre-receive"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
							t.Error(err)
						}
						passOn(w, arrive()) // git's own words for the hook's refusal
						away = !read
					})
					h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if away {
							http.Error(w, "away", http.StatusBadGateway)
							return
						}
						inner.ServeHTTP(w, r)
					})
					var res LandResult
					var before string
					if host {
						var moved bool
						if res, moved = g.landsOver(true, func() http.Handler { return h }); moved != arrived {
							t.Fatalf("the branch moved: %v", moved)
						}
					} else {
						sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
						before = g.moveMain("add b", map[string]string{"b.txt": "b\n"})
						url := g.at(h)
						res = g.land(sha, sha, func(o *LandOptions) {
							o.PushURL = url
							o.afterPush = func() { // the container reads the branch from the repository on record
								if !read {
									if err := os.Rename(g.remote, g.remote+".away"); err != nil {
										t.Error(err)
									}
								}
							}
						})
						if !read {
							if err := os.Rename(g.remote+".away", g.remote); err != nil {
								t.Fatal(err)
							}
						}
						if moved := g.remoteMain() != before; moved != arrived {
							t.Fatalf("the branch moved: %v", moved)
						}
					}
					switch {
					case arrived:
						g.uncertainOf(res)
					case !read:
						if res.Outcome != LandUncertain || !shaRE.MatchString(res.Candidate) {
							t.Fatalf("land: %+v", res)
						}
					case res.Outcome != LandPushFailed || res.Candidate != "" || checkLandResult(res).Outcome != LandPushFailed:
						t.Fatalf("land: %+v", res)
					}
				})
			}
		}
	}
}

// The same for a tag: refused by name, and origin cannot be read after it, or shows that it is not there.
func TestTagRefusalNeedsOriginRead(t *testing.T) {
	t.Parallel()
	for _, read := range []bool{true, false} {
		t.Run(fmt.Sprintf("read=%v", read), func(t *testing.T) {
			t.Parallel()
			g := newTagRig(t)
			object := g.made("gateway-v7")
			hook, want := "exit 1", TagRejected
			if !read {
				// The repository is no repository any more once the push has been answered.
				hook, want = "mv \"$PWD/HEAD\" \"$PWD/HEAD.away\"\nexit 1", TagUnknown
			}
			g.hook("pre-receive", hook)
			o := g.c.Publish(t.Context(), "gateway-v7", object, g.target)
			if o.Outcome != want {
				t.Fatalf("%+v, want %s", o, want)
			}
			if !read && !strings.Contains(o.Detail, "could not be read") {
				t.Fatalf("the fixture's origin was read: %+v", o)
			}
		})
	}
}

// olderReceipt is a receipt as a host client from before tries were proven wrote it.
func olderReceipt(t *testing.T, path string, rec landRecord) {
	t.Helper()
	rec.Version = landRecordVersion
	if rec.Result != nil {
		rec.Branch = rec.Result.Branch
	}
	rec.Digest = landRecordDigest(rec)
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func landBinding() LandReceipt {
	return LandReceipt{RequestID: 7, CommandID: landCmd, RunID: landHostRun, Container: "ir-x-g3", Generation: 3, Repo: "https://github.com/acme/app",
		Sha: landSha, Attested: landSha}
}

// An older host went to another try without reading the branch, so a try after its first says nothing of those
// before. Its interrupted land never runs again and never claims that nothing was pushed. A first try, and any
// try of a host that proves each, does.
func TestInterruptedLandAnswersOnlyForProvenTries(t *testing.T) {
	t.Parallel()
	const anew = "anew"
	for _, tc := range []struct {
		state string
		try   int
		older bool
		want  string
	}{
		{landStarted, 2, true, LandUncertain},
		{landStarted, 5, true, LandUncertain},
		{landStarted, 2, false, LandNotRun},
		{landStarted, 1, true, LandNotRun},
		{landStarted, 1, false, LandNotRun},
		{landChecking, 2, true, LandUncertain},
		{landChecking, 2, false, anew},
		{landChecking, 1, true, anew},
	} {
		for _, left := range []string{"nothing", "a dead attempt", "a commit made ready"} {
			if tc.state == landChecking && left != "nothing" {
				continue
			}
			t.Run(fmt.Sprintf("%s/try %d/older=%v/%s", tc.state, tc.try, tc.older, left), func(t *testing.T) {
				t.Parallel()
				h := newLandHost(t, "https://github.com/acme/app")
				ran := false
				h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
					ran = true
					writeLand(t, out, readyResult())
					return ExecResult{}, nil
				}
				path := landRecordPath(filepath.Join(h.dir, "land"), 7)
				rec := landRecord{Binding: landBinding(), State: tc.state, StartedAt: time.Now(), Offer: true, Try: tc.try}
				olderReceipt(t, path, rec)
				if !tc.older {
					if err := writeLandRecord(path, rec); err != nil {
						t.Fatal(err)
					}
				}
				h.restart(t)
				r, want := h.m.get(landHostRun), tc.want
				if left != "nothing" {
					if err := writeAttemptMeta(attemptMetaPath(r, attemptKindLand, landCmd), attemptMeta{Kind: attemptKindLand, CommandID: landCmd,
						Container: "ir-x-g3", Sha: landSha, StartedAt: time.Now()}); err != nil {
						t.Fatal(err)
					}
				}
				if left == "a commit made ready" {
					out := filepath.Join(h.dir, "io", attemptDirName(attemptKindLand, landCmd))
					writeLand(t, out, readyResult())
					if err := os.WriteFile(filepath.Join(out, attemptExitFile), []byte("0"), 0o600); err != nil {
						t.Fatal(err)
					}
					if want == LandNotRun {
						want = LandLanded // pushed now, by the rig's push
					}
				}
				q := landReq(landCmd)
				q.Redelivery = true
				for i := range 2 {
					res, err := h.m.Land(t.Context(), q)
					if err != nil || !res.Receipt.Settled || res.Receipt.Replayed != (i == 1) {
						t.Fatalf("%+v %+v %v", res, res.Receipt, err)
					}
					if want == anew {
						if res.Outcome != LandLanded || !ran {
							t.Fatalf("it did not start anew: %+v", res)
						}
						continue
					}
					if res.Outcome != want || ran || LandEvidenceProblem(res) != "" {
						t.Fatalf("ran %v: %+v, want %s", ran, res, want)
					}
					// Its last base may have the first try's commit, so it is not named: the server would take a branch
					// that is still there for one that never got it.
					if want == LandUncertain && (res.Base != "" || res.Candidate != "" || res.InFlight) {
						t.Fatalf("it claims more than it knows: %+v", res)
					}
				}
			})
		}
	}
}

// A push that was cut off names its commit as the only one that may be there, which is so only when every try
// before it is proven.
func TestCutOffPushNamesOneCommitOnlyAfterProvenTries(t *testing.T) {
	t.Parallel()
	for _, try := range []int{1, 2} {
		for _, older := range []bool{true, false} {
			t.Run(fmt.Sprintf("try %d/older=%v", try, older), func(t *testing.T) {
				t.Parallel()
				h := newLandHost(t, "https://github.com/acme/app")
				path := landRecordPath(filepath.Join(h.dir, "land"), 7)
				rec := landRecord{Binding: landBinding(), State: landPushing, StartedAt: time.Now(), Offer: true, Try: try, Base: landBase, Landed: landPushd, Branch: "main"}
				olderReceipt(t, path, rec)
				if !older {
					if err := writeLandRecord(path, rec); err != nil {
						t.Fatal(err)
					}
				}
				h.restart(t)
				q := landReq(landCmd)
				q.Redelivery = true
				named := try == 1 || !older
				for range 2 {
					res, err := h.m.Land(t.Context(), q)
					if err != nil || res.Outcome != LandUncertain || !res.Receipt.Settled || (res.Candidate == landPushd) != named || (res.Base == landBase) != named {
						t.Fatalf("%+v %v", res, err)
					}
				}
			})
		}
	}
}

// The answer in a finished receipt of an older host is no better than its tries were.
func TestOlderFinishedReceiptAnswersOnlyForItsFirstTry(t *testing.T) {
	t.Parallel()
	result := func(outcome string, attempts int, change func(*LandResult)) LandResult {
		l := LandResult{Outcome: outcome, Sha: landSha, Base: landBase, Protocol: LandProtocol, Attempts: attempts, Branch: "main", Detail: "said so"}
		if change != nil {
			change(&l)
		}
		return l
	}
	landed := pushedResult()
	landed.Attempts = 3
	for name, tc := range map[string]struct {
		l     LandResult
		older string // what the host makes of it when an older one wrote it
		base  bool   // and still names its base
	}{
		"landed on its third try":     {landed, LandLanded, true},
		"checks failed at once":       {result(LandChecksFailed, 1, nil), LandChecksFailed, true},
		"checks failed on its second": {result(LandChecksFailed, 2, nil), LandUncertain, false},
		"a conflict on its second":    {result(LandConflict, 2, func(l *LandResult) { l.Conflict = "x" }), LandUncertain, false},
		"nothing left on its second":  {result(LandEquivalent, 2, nil), LandUncertain, false},
		"not run, of no known try":    {result(LandNotRun, 0, nil), LandUncertain, false},
		"refused by the remote":       {result(LandPushFailed, 1, func(l *LandResult) { l.Refused = "[remote rejected] (hook declined)" }), LandUncertain, true},
		"moved before every push":     {result(LandPushFailed, 5, func(l *LandResult) { l.Refused = landMoved }), LandUncertain, false},
		"unknown on its first":        {result(LandUncertain, 1, nil), LandUncertain, true},
		"unknown on its second":       {result(LandUncertain, 2, nil), LandUncertain, false},
	} {
		for _, older := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/older=%v", name, older), func(t *testing.T) {
				t.Parallel()
				h := newLandHost(t, "https://github.com/acme/app")
				path := landRecordPath(filepath.Join(h.dir, "land"), 7)
				now := time.Now()
				rec := landRecord{Binding: landBinding(), State: landFinished, StartedAt: now, FinishedAt: &now, Result: &tc.l}
				if older && tc.l.Refused != "" { // it kept no such proof
					was := tc.l
					was.Refused = ""
					rec.Result = &was
				}
				olderReceipt(t, path, rec)
				want, base := tc.older, tc.base
				if !older {
					want, base = tc.l.Outcome, true
					if err := writeLandRecord(path, rec); err != nil {
						t.Fatal(err)
					}
				}
				q := landReq(landCmd)
				q.Redelivery = true
				res, err := h.m.Land(t.Context(), q)
				if err != nil || res.Outcome != want || (res.Base != "") != base || !res.Receipt.Replayed || !res.Receipt.Settled || res.Branch != "main" || LandEvidenceProblem(res) != "" {
					t.Fatalf("%+v %+v %v, want %s", res, res.Receipt, err, want)
				}
			})
		}
	}
}

// A result that says its push failed says what proves it, whatever its words are: none of these does.
func TestPushFailedNeedsItsProof(t *testing.T) {
	t.Parallel()
	for _, detail := range []string{"", "the push failed", "the push was refused: timeout", "main moved before each of 5 pushes: landing gave up for now",
		"the remote refused the push [remote rejected] (reference already exists), so nothing was pushed: ",
		"the remote refused the push, so nothing was pushed: !\tx:refs/heads/main\t[remote rejected] (failure)",
		"the remote refused the push, so nothing was pushed: !\tx:refs/heads/main\t[remote rejected] (hook declined)", // by a host that read no branch
	} {
		for _, protocol := range []int{0, LandProtocol} {
			l := LandResult{Outcome: LandPushFailed, Sha: landSha, Base: landBase, Protocol: protocol, Attempts: 1, Branch: "main", Detail: detail}
			if got := checkLandResult(l); got.Outcome != LandUncertain {
				t.Errorf("%q (protocol %d): the host takes it as %s", detail, protocol, got.Outcome)
			}
			if LandEvidenceProblem(l) == "" {
				t.Errorf("%q: it is taken as proof", detail)
			}
		}
	}
}

// A land that an older host started, whose container pushed by itself, answers for a first try only, too.
func TestOlderContainerAnswersOnlyForItsFirstTry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		outcome string
		tries   int
		want    string
	}{
		{LandConflict, 1, LandConflict}, {LandConflict, 2, LandUncertain},
		{LandNotRun, 1, LandNotRun}, {LandNotRun, 2, LandUncertain}, {LandNotRun, 0, LandUncertain}, // it does not say which
	} {
		h := newLandHost(t, "https://github.com/acme/app")
		olderReceipt(t, landRecordPath(filepath.Join(h.dir, "land"), 7), landRecord{Binding: landBinding(), State: landStarted, StartedAt: time.Now()})
		r := h.m.get(landHostRun)
		if err := writeAttemptMeta(attemptMetaPath(r, attemptKindLand, landCmd), attemptMeta{Kind: attemptKindLand, CommandID: landCmd,
			Container: "ir-x-g3", Sha: landSha, StartedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(h.dir, "io", attemptDirName(attemptKindLand, landCmd))
		l, exit := LandResult{Outcome: tc.outcome, Sha: landSha, Base: landBase, Protocol: LandProtocol, Attempts: tc.tries, Branch: "main"}, "1"
		if tc.outcome == LandConflict {
			l.Conflict, exit = "x", "0"
		}
		writeLand(t, out, l)
		if err := os.WriteFile(filepath.Join(out, attemptExitFile), []byte(exit), 0o600); err != nil {
			t.Fatal(err)
		}
		q := landReq(landCmd)
		q.Redelivery = true
		res, err := h.m.Land(t.Context(), q)
		if err != nil || res.Outcome != tc.want || res.Base != "" && tc.tries != 1 || LandEvidenceProblem(res) != "" {
			t.Errorf("%s after %d tries: %+v %v", tc.outcome, tc.tries, res, err)
		}
	}
}
