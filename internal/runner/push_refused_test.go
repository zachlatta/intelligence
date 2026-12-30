package runner

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// overHTTP serves the rig's remote over smart HTTP. Each push goes to push, with what does one arrival of it.
func (g *landRig) overHTTP(push func(w http.ResponseWriter, arrive func() *httptest.ResponseRecorder)) http.Handler {
	g.t.Helper()
	gitT(g.t, g.remote, "config", "http.receivepack", "true")
	bin, err := exec.LookPath("git")
	if err != nil {
		g.t.Fatal(err)
	}
	back := &cgi.Handler{Path: bin, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + filepath.Dir(g.remote), "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=run"}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "git-receive-pack") {
			back.ServeHTTP(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		arrive := func() *httptest.ResponseRecorder {
			q := r.Clone(r.Context())
			q.Body, q.ContentLength, q.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
			rec := httptest.NewRecorder()
			back.ServeHTTP(rec, q)
			return rec
		}
		if len(body) <= 4 { // git asks whether it may push, and sends nothing yet
			passOn(w, arrive())
			return
		}
		push(w, arrive)
	})
}

func passOn(w http.ResponseWriter, rec *httptest.ResponseRecorder) {
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

// hears has every push reach the rig's remote, and the client get report in place of what it answered.
func (g *landRig) hears(report string) http.Handler {
	g.t.Helper()
	return g.overHTTP(func(w http.ResponseWriter, arrive func() *httptest.ResponseRecorder) {
		arrive()
		answerPush(w, report)
	})
}

// answerPush writes report as a remote reports on a push.
func answerPush(w http.ResponseWriter, report string) {
	inner := "\x01"
	for _, line := range strings.SplitAfter(report, "\n") {
		if line != "" {
			inner += fmt.Sprintf("%04x%s", len(line)+4, line)
		}
	}
	inner += "0000"
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	_, _ = fmt.Fprintf(w, "%04x%s0000", len(inner)+4, inner)
}

// pushedTwice is a connection that broke: each push arrives twice, and the client hears only the second
// answer, which is git's own. together has the second arrive while the first still holds the branch's lock.
func (g *landRig) pushedTwice(together bool) http.Handler {
	g.t.Helper()
	if together {
		hook := filepath.Join(g.remote, "hooks", "reference-transaction")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\n[ \"$1\" = prepared ] && { touch \"$PWD/holds\"; sleep 2; }\nexit 0\n"), 0o755); err != nil {
			g.t.Fatal(err)
		}
	}
	return g.overHTTP(func(w http.ResponseWriter, arrive func() *httptest.ResponseRecorder) {
		over := make(chan struct{})
		go func() { arrive(); close(over) }()
		if together {
			for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
				if _, err := os.Stat(filepath.Join(g.remote, "holds")); err == nil {
					break
				}
			}
		} else {
			<-over
		}
		defer func() { <-over }()
		passOn(w, arrive())
	})
}

// at serves h, and returns the rig's repository there.
func (g *landRig) at(h http.Handler) string {
	g.t.Helper()
	hs := httptest.NewServer(h)
	g.t.Cleanup(hs.Close)
	return hs.URL + "/" + filepath.Base(g.remote)
}

// landsOver lands a commit that has to be rebased, its push going through h: from the container, for a host
// from before hosts pushed, or from the host. h is called once all else is in place. moved says whether the branch has something of it.
func (g *landRig) landsOver(host bool, h func() http.Handler) (res LandResult, moved bool) {
	g.t.Helper()
	files := map[string]string{"a.txt": "a\n"}
	if !host {
		sha := g.commit(g.clone, "add a", files)
		before := g.moveMain("add b", map[string]string{"b.txt": "b\n"})
		url := g.at(h())
		res = g.land(sha, sha, func(o *LandOptions) { o.PushURL = url })
		return res, g.remoteMain() != before
	}
	p := pushRigOn(g.t, g, "")
	sha := g.commit(p.clone, "add a", files)
	before := g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	p.throughGateway(g.t, h())
	res = p.land(g.t, p.req(sha))
	return res, g.remoteMain() != before
}

// uncertainOf says that res does not take the push for refused, and names the commit that the branch now has.
func (g *landRig) uncertainOf(res LandResult) {
	g.t.Helper()
	if res.Outcome != LandUncertain || res.Pushed || res.Candidate != g.remoteMain() {
		g.t.Fatalf("land: %+v, and the branch is at %s", res, g.remoteMain())
	}
	if got := checkLandResult(res); got.Outcome != LandUncertain || got.Candidate != res.Candidate {
		g.t.Fatalf("the host takes it as %+v", got)
	}
}

func TestLandPushThatArrivedTwiceIsUncertain(t *testing.T) {
	t.Parallel()
	for _, host := range []bool{false, true} {
		for _, together := range []bool{false, true} {
			t.Run(fmt.Sprintf("host=%v/together=%v", host, together), func(t *testing.T) {
				t.Parallel()
				g := newLandRig(t, landGates)
				res, moved := g.landsOver(host, func() http.Handler { return g.pushedTwice(together) })
				if !moved {
					t.Fatal("the push did not arrive")
				}
				g.uncertainOf(res)
			})
		}
	}
}

// The remote moved the branch, and what came back does not say so. No such word is a refusal: the land is
// uncertain, and names its commit. Not even a named refusal is, once the branch has the commit.
func TestLandUnprovenAnswerIsUncertain(t *testing.T) {
	t.Parallel()
	const ng = "unpack ok\nng refs/heads/main "
	for name, report := range map[string]string{
		"no word on the ref": "unpack ok\n",
		"lock":               ng + "cannot lock ref 'refs/heads/main'\n",
		"already exists":     ng + "reference already exists\n",
		"failure":            ng + "failure\n",
		"timeout":            ng + "timeout\n",
		"no reason":          "unpack ok\nng refs/heads/main\n",
		"unknown reason":     ng + "something nobody knows\n",
		"another language":   ng + "Fehler beim Aktualisieren\n",
		"not a fast-forward": ng + "non-fast-forward\n",
		// git's HTTP helper gives these words of the remote as its own [rejected]
		"fetch first":     ng + "fetch first\n",
		"stale info":      ng + "stale info\n",
		"a named refusal": ng + "pre-receive hook declined\n",
	} {
		for _, host := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/host=%v", name, host), func(t *testing.T) {
				t.Parallel()
				g := newLandRig(t, landGates)
				res, moved := g.landsOver(host, func() http.Handler { return g.hears(report) })
				if !moved {
					t.Fatal("the fixture's push did not move the branch")
				}
				g.uncertainOf(res)
			})
		}
	}
}

// What the remote refused by name, or git itself while the branch does not have the commit, was not pushed:
// the first ends the land, the second is tried again. The branch may have moved on in between.
func TestHostPushThatWasRefused(t *testing.T) {
	t.Parallel()
	const ng = "unpack ok\nng refs/heads/main "
	for name, tc := range map[string]struct {
		word    string // the remote's of the first push, which it does not take
		moves   bool   // and something else lands
		outcome string
		tries   int
	}{
		"by a hook":                        {"pre-receive hook declined", false, LandPushFailed, 1},
		"by a rule, as the branch moves":   {"push declined due to repository rule violations", true, LandPushFailed, 1},
		"for the branch moved":             {"fetch first", true, LandLanded, 2},
		"for the branch moved, it says":    {"fetch first", false, LandLanded, 2},
		"for a reason that proves nothing": {"failure", false, LandUncertain, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, landGates)
			pushes := 0
			h := g.overHTTP(func(w http.ResponseWriter, arrive func() *httptest.ResponseRecorder) {
				if pushes++; pushes > 1 {
					passOn(w, arrive())
					return
				}
				if tc.moves {
					g.moveMain("add c", map[string]string{"c.txt": "c\n"})
				}
				answerPush(w, ng+tc.word+"\n")
			})
			res, _ := g.landsOver(true, func() http.Handler { return h })
			if res.Outcome != tc.outcome || res.Attempts != tc.tries || pushes != tc.tries || (res.Candidate != "") != (tc.outcome == LandUncertain) {
				t.Fatalf("land %+v after %d pushes", res, pushes)
			}
			if tc.outcome == LandLanded && res.Landed != g.remoteMain() {
				t.Fatalf("landed %s, and the branch is at %s", res.Landed, g.remoteMain())
			}
		})
	}
}

// Nothing is proven by a branch that cannot be read: git's own rejection is no reason to push again then.
func TestHostPushRejectedWithTheBranchUnread(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	pushed := false
	inner := g.overHTTP(func(w http.ResponseWriter, arrive func() *httptest.ResponseRecorder) {
		arrive()
		pushed = true
		answerPush(w, "unpack ok\nng refs/heads/main fetch first\n")
	})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pushed {
			http.Error(w, "away", http.StatusBadGateway)
			return
		}
		inner.ServeHTTP(w, r)
	})
	res, moved := g.landsOver(true, func() http.Handler { return h })
	if !moved || res.Attempts != 1 {
		t.Fatalf("moved %v: %+v", moved, res)
	}
	g.uncertainOf(res)
}

// Only a named decision of the remote is a refusal, as a whole: words around it, or another case, are not.
func TestRemoteRefused(t *testing.T) {
	t.Parallel()
	for summary, want := range map[string]bool{
		"[remote rejected] (pre-receive hook declined)":                       true,
		"[remote rejected] (hook declined)":                                   true,
		"[remote rejected] (protected branch hook declined)":                  true,
		"[remote rejected] (push declined due to repository rule violations)": true,
		"[remote rejected] (push declined due to email privacy restrictions)": true,
		"[remote rejected] (deletion prohibited)":                             true,
		"[remote rejected] (shallow update not allowed)":                      true,
		"[remote rejected] (refusing to allow a GitHub App to create or update workflow `.github/workflows/x.yml` without `workflows` permission)": true,

		"[rejected] (fetch first)":                                    false, // git's own: refused only once the branch was read
		"[remote failure] (remote failed to report status)":           false,
		"[remote rejected] (expecting report)":                        false, // what an older git makes of the same
		"[remote rejected] (non-fast-forward)":                        false, // true of a second arrival, once more commits came on top
		"[remote rejected] (reference already exists)":                false,
		"[remote rejected] (failure)":                                 false,
		"[remote rejected] (timeout)":                                 false,
		"[remote rejected] ()":                                        false,
		"[remote rejected]":                                           false,
		"[remote rejected] (timeout after pre-receive hook declined)": false,
		"[remote rejected] (pre-receive hook declined) (timeout)":     false,
		"[remote rejected] (Pre-receive hook declined)":               false,
		"said [remote rejected] (hook declined)":                      false,
		"":                                                            false,
	} {
		if got := remoteRefused(summary); got != want {
			t.Errorf("%q: refused %v", summary, got)
		}
	}
}

// Nor is a tag refused by git's own word alone when origin could not be read after the push.
func TestTagRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		summary, saw string
		want         bool
	}{
		{"[rejected] (already exists)", TagMismatch, true},
		{"[rejected] (already exists)", TagUnknown, false},
		{"[remote rejected] (pre-receive hook declined)", TagUnknown, true},
		{"[remote rejected] (reference already exists)", TagUnknown, false},
		{"[remote rejected] (reference already exists)", TagMismatch, false},
	} {
		if got := tagRefused(tc.summary, tc.saw); got != tc.want {
			t.Errorf("%s, origin %s: refused %v", tc.summary, tc.saw, got)
		}
	}
}

// An older runner in a container called an unreported push refused. Neither the host nor the server takes
// that from it, nor from a receipt that was written of it.
func TestOlderRunnersUnreportedPushProvesNothing(t *testing.T) {
	t.Parallel()
	l := LandResult{Outcome: LandPushFailed, Sha: landSha, Base: landBase, Protocol: LandProtocol, Attempts: 1, Branch: "main",
		Detail: "the remote refused the push, so nothing was pushed: To http://example.com/app\n!\t" + landPushd + ":refs/heads/main\t[remote failure] (remote failed to report status)\nDone"}
	if LandEvidenceProblem(l) == "" {
		t.Error("it is taken as proof")
	}
	if got := checkLandResult(l); got.Outcome != LandUncertain {
		t.Errorf("the host takes it as %s", got.Outcome)
	}
	if replayProblem(landRecord{Binding: LandReceipt{Sha: landSha}, Branch: "main", Result: &l}) == "" {
		t.Error("a receipt of it is replayed")
	}
	refused := l.Detail
	for _, why := range []string{"[remote rejected] (reference already exists)", "[remote rejected] (failure)", "[remote rejected] (a\t[remote rejected] (hook declined)", "[remote rejected]"} {
		l.Detail = strings.Replace(refused, "[remote failure] (remote failed to report status)", why, 1)
		if LandEvidenceProblem(l) == "" {
			t.Errorf("%s is taken as proof", why)
		}
	}
	// What proves it is git's words beside a reading of the branch, or that the branch moved each time.
	for refused, taken := range map[string]bool{"[remote rejected] (pre-receive hook declined)": true, landMoved: true,
		"[remote rejected] (reference already exists)": false, "[rejected] (fetch first)": false, "said so": false} {
		l.Refused = refused
		if why := LandEvidenceProblem(l); (why == "") != taken {
			t.Errorf("%s: %q", refused, why)
		}
		if got := checkLandResult(l); (got.Outcome == LandPushFailed) != taken {
			t.Errorf("%s: the host takes it as %s", refused, got.Outcome)
		}
		if why := replayProblem(landRecord{Binding: LandReceipt{Sha: landSha}, Branch: "main", Result: &l}); (why == "") != taken {
			t.Errorf("%s: a receipt of it: %q", refused, why)
		}
	}
	l.Outcome, l.Refused = LandNotRun, landMoved
	if LandEvidenceProblem(l) == "" {
		t.Error("another outcome has a refusal")
	}
}
