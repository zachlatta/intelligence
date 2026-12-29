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
	asked := h.answering(t, http.StatusForbidden)
	h.eng.exec = func(context.Context, []string, string) (ExecResult, error) {
		t.Error("ran a land without its token")
		return ExecResult{}, nil
	}
	first, err := h.m.Land(t.Context(), landReq(landCmd))
	if err != nil || first.Outcome != LandNotRun || first.Receipt == nil || !first.Receipt.Settled || first.Receipt.Replayed {
		t.Fatalf("first: %+v %+v %v", first, first.Receipt, err)
	}
	h.restart(t)
	q := landReq(landCmd)
	q.Redelivery = true
	again, err := h.m.Land(t.Context(), q)
	if err != nil || again.Outcome != LandNotRun || !again.Receipt.Settled || !again.Receipt.Replayed || asked.Load() != 1 {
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
	if res, err := h.m.Land(t.Context(), landReq(landCmd)); err != nil || res.Outcome != LandNotRun || res.Receipt.Settled {
		t.Fatalf("an answer it could not keep: %+v %+v %v", res, res.Receipt, err)
	}
}

// An ordinary server restart does not fail a land: the token is asked for again after a 502, a 503 and a
// refused connection. Any other answer is the server's word and is not asked for twice.
func TestLandTokenOutlastsAServerRestart(t *testing.T) {
	t.Parallel()
	h := newLandHost(t, "https://github.com/acme/app")
	h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
		writeLand(t, out, pushedResult())
		return ExecResult{}, nil
	}
	asked := h.answering(t, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusOK)
	if res, err := h.m.Land(t.Context(), landReq(landCmd)); err != nil || res.Outcome != LandLanded || asked.Load() != 3 {
		t.Fatalf("after a restart: %+v %v (asked %d)", res, err, asked.Load())
	}
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError} {
		h := newLandHost(t, "https://github.com/acme/app")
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
	g, err := NewAPI("http://"+addr, key, nil).deriveLandToken(t.Context(), "irt_x", "c", time.Minute)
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
	_, err = NewAPI(down.URL, key, nil).deriveLandToken(ctx, "irt_x", "c", time.Minute)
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
