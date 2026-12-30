package runner

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// readies has h's container make the commit ready, and the host push it itself.
func (h *landHost) readies(t *testing.T) {
	t.Helper()
	h.cfg.landPush, h.cfg.GatewayURL = nil, "http://gateway.example.com"
	h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
		writeLand(t, out, readyResult())
		return ExecResult{}, nil
	}
	h.restart(t)
}

// answering puts h behind a server that gives the land token's route the answers in turn, the last one
// again and again; 200 mints. It returns how often the route was asked.
func (h *landHost) answering(t *testing.T, answers ...int) *atomic.Int32 {
	t.Helper()
	var asked atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/gateway-tokens") {
			_ = json.NewEncoder(w).Encode(map[string]any{})
			return
		}
		n := int(asked.Add(1))
		if code := answers[min(n, len(answers))-1]; code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "igt_landtoken", "expires_at": time.Now().Add(time.Hour)})
	}))
	t.Cleanup(hs.Close)
	h.cfg.Server = hs.URL
	h.restart(t)
	return &asked
}

// The first delivery's own answer that nothing ran is the land's last word on this host: it is in the
// receipt, so a delivery after it, to a new host client too, runs nothing and says the same.
func TestLandFirstAnswerIsSettled(t *testing.T) {
	t.Parallel()
	h := newLandHost(t, "https://github.com/acme/app")
	h.readies(t)
	asked := h.answering(t, http.StatusForbidden)
	first, err := h.m.Land(t.Context(), landReq(landCmd))
	if err != nil || first.Outcome != LandNotRun || first.Receipt == nil || !first.Receipt.Settled || first.Receipt.Replayed {
		t.Fatalf("first: %+v %+v %v", first, first.Receipt, err)
	}
	h.restart(t)
	q := landReq(landCmd)
	q.Redelivery = true
	again, err := h.m.Land(t.Context(), q)
	if err != nil || again.Outcome != LandNotRun || !again.Receipt.Settled || !again.Receipt.Replayed || asked.Load() != 1 || h.eng.execs.Load() != 1 {
		t.Fatalf("again: %+v %+v %v (asked %d)", again, again.Receipt, err, asked.Load())
	}
}

// What the host cannot vouch for is not settled: an answer that it could not keep, a second delivery of a
// run it does not have, or one that waited out the first. A lost first delivery is settled as uncertain:
// nobody knows what it did, and nothing runs after it.
func TestLandUnprovenAnswersAreNotSettled(t *testing.T) {
	t.Parallel()
	again := landReq(landCmd)
	again.Redelivery = true

	h := newLandHost(t, "https://github.com/acme/app")
	res, err := h.m.Land(t.Context(), again)
	if err != nil || res.Outcome != LandUncertain || !res.Receipt.Settled || h.tokens.Load() != 0 {
		t.Fatalf("a lost first delivery: %+v %+v %v", res, res.Receipt, err)
	}

	h = newLandHost(t, "https://github.com/acme/app")
	unknown := again
	unknown.RunID = strings.Replace(again.RunID, "0123abcd", "1123abcd", 1)
	if res, err := h.m.Land(t.Context(), unknown); err != nil || res.Outcome != LandUncertain || res.Receipt.Settled {
		t.Fatalf("a run it does not have: %+v %+v %v", res, res.Receipt, err)
	}

	h = newLandHost(t, "https://github.com/acme/app")
	unlock, err := func() (func(), error) {
		if err := os.MkdirAll(filepath.Join(h.dir, "land"), 0o700); err != nil {
			return nil, err
		}
		return lockFile(t.Context(), filepath.Join(h.dir, "land", "7.lock"))
	}()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	short, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if res, err := h.m.Land(short, again); err != nil || res.Outcome != LandUncertain || res.Receipt.Settled {
		t.Fatalf("beside a running delivery: %+v %+v %v", res, res.Receipt, err)
	}

	// The receipt cannot be kept once the land has begun: its place is taken by a directory.
	h = newLandHost(t, "https://github.com/acme/app")
	h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
		record := landRecordPath(filepath.Join(h.dir, "land"), 7)
		if err := os.Remove(record); err != nil {
			t.Error(err)
		}
		if err := os.MkdirAll(filepath.Join(record, "taken"), 0o700); err != nil {
			t.Error(err)
		}
		writeLand(t, out, LandResult{Outcome: LandNotRun, Sha: landSha, Protocol: LandProtocol, Detail: "fetching main: no route"})
		return ExecResult{ExitCode: 1, Output: "no route"}, nil
	}
	if res, err := h.m.Land(t.Context(), landReq(landCmd)); err != nil || res.Outcome != LandNotRun || res.Receipt.Settled || res.Attempts != 1 {
		t.Fatalf("an answer it could not keep: %+v %+v %v", res, res.Receipt, err)
	}
}

// An ordinary server restart does not fail a land: the token is asked for again after a 502, a 503 and a
// refused connection. Any other answer is the server's word and is not asked for twice.
func TestLandTokenOutlastsAServerRestart(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates)
	p.throughGateway(t, p.g.overHTTP(func(w http.ResponseWriter, arrive func() *httptest.ResponseRecorder) { passOn(w, arrive()) }))
	sha := p.g.commit(p.clone, "add a", map[string]string{"a.txt": "a\n"})
	asked := p.answering(t, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusOK)
	if res := p.land(t, p.req(sha)); res.Outcome != LandLanded || res.Landed != p.g.remoteMain() || asked.Load() != 3 {
		t.Fatalf("after a restart: %+v (asked %d)", res, asked.Load())
	}
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError} {
		h := newLandHost(t, "https://github.com/acme/app")
		h.readies(t)
		asked := h.answering(t, code, http.StatusOK)
		if res, err := h.m.Land(t.Context(), landReq(landCmd)); err != nil || res.Outcome != LandNotRun || asked.Load() != 1 {
			t.Errorf("%d: %+v %v (asked %d)", code, res, err, asked.Load())
		}
	}
}

func TestLandTokenWait(t *testing.T) {
	t.Parallel()
	key := func() (string, error) { return "hk_test", nil }
	// Nothing listens at first: the port is taken a moment later.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	up := make(chan error, 1)
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "igt_landtoken", "expires_at": time.Now().Add(time.Hour)})
	})}
	t.Cleanup(func() { _ = srv.Close() })
	go func() {
		time.Sleep(300 * time.Millisecond)
		again, err := net.Listen("tcp", addr)
		up <- err
		if err == nil {
			_ = srv.Serve(again)
		}
	}()
	g, err := NewAPI("http://"+addr, key, nil).deriveLandToken(t.Context(), "irt_x", "c", true)
	if lerr := <-up; lerr != nil {
		t.Skipf("the port was taken: %v", lerr)
	}
	if err != nil || g.Token != "igt_landtoken" {
		t.Fatalf("after a refused connection: %v", err)
	}

	// The wait ends with the command's own deadline, and says what the server said.
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	t.Cleanup(down.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	began := time.Now()
	_, err = NewAPI(down.URL, key, nil).deriveLandToken(ctx, "irt_x", "c", true)
	if err == nil || !strings.Contains(err.Error(), "502") || time.Since(began) > 5*time.Second {
		t.Fatalf("a server that stays away: %v after %s", err, time.Since(began))
	}
}

// A push that git reported nothing of says which commit it was, so that the branch can be asked for it.
func TestLandUncertainPushNamesItsCommit(t *testing.T) {
	t.Parallel()
	l := LandResult{Outcome: LandUncertain, Sha: landSha, Base: landBase, Candidate: landPushd, Protocol: LandProtocol, Attempts: 1, Branch: "main"}
	if got := checkLandResult(l); got.Candidate != landPushd || LandEvidenceProblem(got) != "" {
		t.Fatalf("%+v: %s", got, LandEvidenceProblem(got))
	}
	for name, change := range map[string]func(*LandResult){
		"not a commit":        func(l *LandResult) { l.Candidate = "main" },
		"no base":             func(l *LandResult) { l.Base = "" },
		"its own base":        func(l *LandResult) { l.Candidate = l.Base },
		"of a land that ran":  func(l *LandResult) { l.Outcome = LandNotRun },
		"of a finished land ": func(l *LandResult) { l.Outcome, l.Conflict = LandConflict, "x" },
	} {
		bad := l
		change(&bad)
		if LandEvidenceProblem(bad) == "" {
			t.Errorf("%s: taken", name)
		}
	}
}

// Nor does a restart as the land asks for its commit's try, or as it looks whether the branch moved under a
// check that failed: that failure would send the run back to its build.
func TestLandOutlastsARestartBeforeItsPush(t *testing.T) {
	t.Parallel()
	for _, away := range []string{"/environment/tries/passed", "/gateway-tokens"} {
		t.Run(away[1:], func(t *testing.T) {
			t.Parallel()
			p := newPushRig(t, landGates)
			p.throughGateway(t, p.g.overHTTP(func(w http.ResponseWriter, arrive func() *httptest.ResponseRecorder) { passOn(w, arrive()) }))
			var asked atomic.Int32
			hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, away) && asked.Add(1) == 1 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"token": "igt_landtoken", "expires_at": time.Now().Add(time.Hour)})
			}))
			t.Cleanup(hs.Close)
			p.cfg.Server = hs.URL
			p.restart(t)
			p.edit = func(_ string, l *LandResult) {
				if p.tries == 0 { // on a base that another land leaves behind
					l.Outcome, l.Landed, l.Detail = LandChecksFailed, "", "a required check failed"
					p.g.moveMain("add b", map[string]string{"b.txt": "b\n"})
				}
			}
			sha := p.g.commit(p.clone, "add a", map[string]string{"a.txt": "a\n"})
			if res := p.land(t, p.req(sha)); res.Outcome != LandLanded || res.Attempts != 2 || asked.Load() < 2 {
				t.Fatalf("land %+v (asked %d)", res, asked.Load())
			}
		})
	}
}

// pushing leaves the receipt of a host client that stopped while it pushed landPushd to branch.
func (h *landHost) pushing(t *testing.T, branch string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(h.dir, "land"), 0o700); err != nil {
		t.Fatal(err)
	}
	b := LandReceipt{RequestID: 7, CommandID: landCmd, RunID: landHostRun, Container: "ir-x-g3", Generation: 3, Repo: "https://github.com/acme/app",
		Sha: landSha, Attested: landSha}
	if err := writeLandRecord(landRecordPath(filepath.Join(h.dir, "land"), 7), landRecord{Binding: b, State: landPushing, StartedAt: time.Now(),
		Offer: true, Try: 2, Base: landBase, Landed: landPushd, Branch: branch}); err != nil {
		t.Fatal(err)
	}
	h.eng.exec = func(context.Context, []string, string) (ExecResult, error) {
		t.Error("it ran again")
		return ExecResult{}, nil
	}
	h.restart(t)
}

// A push that a stopped host client left names its commit, what that is on and its branch, so that the branch
// can be asked for it. The host vouches that no delivery pushes only once the push itself is over.
func TestLandStoppedMidPushNamesItsCommit(t *testing.T) {
	t.Parallel()
	again := landReq(landCmd)
	again.Redelivery = true
	named := func(res LandResult, branch string) {
		t.Helper()
		if res.Outcome != LandUncertain || res.Candidate != landPushd || res.Base != landBase || res.Branch != branch || LandEvidenceProblem(res) != "" {
			t.Fatalf("%+v: %s", res, LandEvidenceProblem(res))
		}
	}
	for _, branch := range []string{"trunk", ""} { // "": of a host client from before it was kept
		h := newLandHost(t, "https://github.com/acme/app")
		h.pushing(t, branch)
		for i := range 2 {
			res, err := h.m.Land(t.Context(), again)
			if err != nil || res.InFlight || !res.Receipt.Settled || res.Receipt.Replayed != (i == 1) {
				t.Fatalf("%+v %+v %v", res, res.Receipt, err)
			}
			named(res, branch)
		}
	}

	h := newLandHost(t, "https://github.com/acme/app")
	h.pushing(t, "main")
	unlock, err := lockFile(t.Context(), landPushLock(h.m.get(landHostRun), 7)) // its git still runs
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	res, err := h.m.Land(short, again)
	if err != nil || !res.InFlight || res.Receipt.Settled {
		t.Fatalf("beside its push: %+v %+v %v", res, res.Receipt, err)
	}
	named(res, "main")
	unlock()
	if res, err = h.m.Land(t.Context(), again); err != nil || res.InFlight || !res.Receipt.Settled {
		t.Fatalf("once it is over: %+v %+v %v", res, res.Receipt, err)
	}
	named(res, "main")
}

// Only the host pushes, and says in the receipt when it starts. A land that ended in the container before
// that pushed nothing on any delivery, however it ended. One that an older host started may have pushed.
func TestLandThatDiedBeforeItsPushPushedNothing(t *testing.T) {
	t.Parallel()
	for _, offer := range []bool{true, false} {
		for _, tracked := range []bool{true, false} { // whether the container ever had it
			h := newLandHost(t, "https://github.com/acme/app")
			h.pushing(t, "")
			path := landRecordPath(filepath.Join(h.dir, "land"), 7)
			rec, err := readLandRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			rec.State, rec.Offer, rec.Base, rec.Landed = landStarted, offer, "", ""
			if err := writeLandRecord(path, rec); err != nil {
				t.Fatal(err)
			}
			if r := h.m.get(landHostRun); tracked {
				if err := writeAttemptMeta(attemptMetaPath(r, attemptKindLand, landCmd), attemptMeta{Kind: attemptKindLand, CommandID: landCmd,
					Container: "ir-x-g3", Sha: landSha, StartedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			again := landReq(landCmd)
			again.Redelivery = true
			want := LandUncertain
			if offer {
				want = LandNotRun
			}
			for range 2 {
				if res, err := h.m.Land(t.Context(), again); err != nil || res.Outcome != want || !res.Receipt.Settled {
					t.Fatalf("offer %v, tracked %v: %+v %+v %v", offer, tracked, res, res.Receipt, err)
				}
			}
		}
	}
}

// A land that nobody knows the end of names the run's own base branch when its receipt has none: the server
// would ask the repository's default branch, which never had the commit, and take that for proof.
func TestUnknownLandNamesTheRunsBranch(t *testing.T) {
	t.Parallel()
	for _, state := range []string{landPushing, landStarted} { // the second of an older host, whose container pushed
		h := newLandHost(t, "https://github.com/acme/app")
		h.pushing(t, "")
		path := landRecordPath(filepath.Join(h.dir, "land"), 7)
		rec, err := readLandRecord(path)
		if err != nil {
			t.Fatal(err)
		}
		rec.State, rec.Offer = state, state == landPushing
		if err := writeLandRecord(path, rec); err != nil {
			t.Fatal(err)
		}
		st := state0("https://github.com/acme/app")
		st.Base = "release"
		b, _ := json.Marshal(st)
		if err := os.WriteFile(filepath.Join(h.dir, "run.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		h.restart(t)
		again := landReq(landCmd)
		again.Redelivery = true
		for range 2 {
			res, err := h.m.Land(t.Context(), again)
			if err != nil || res.Outcome != LandUncertain || res.Branch != "release" || !res.Receipt.Settled || LandEvidenceProblem(res) != "" {
				t.Fatalf("%s: %+v %+v %v", state, res, res.Receipt, err)
			}
		}
	}
}
