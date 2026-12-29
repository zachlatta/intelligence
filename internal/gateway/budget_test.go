package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// fakeBudgets reports a fixed use per credential and remembers what went over.
type fakeBudgets struct {
	mu       sync.Mutex
	used     map[string]int64
	err      error
	calls    int
	exceeded []gatewayauth.Grant
}

func (f *fakeBudgets) Used(_ context.Context, g gatewayauth.Grant) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.used[g.CredentialID], f.err
}

func (f *fakeBudgets) Exceeded(_ context.Context, g gatewayauth.Grant, _ string, _ int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exceeded = append(f.exceeded, g)
}

func (f *fakeBudgets) set(id string, n int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.used[id] = n
}

// A request whose scope has used its cap is refused before any login is touched, in the
// provider's error shape with type intelligence_budget_exceeded, recorded, and signalled.
func TestOverCapIsRefusedWithTheBudgetError(t *testing.T) {
	t.Parallel()
	var hits int
	var mu sync.Mutex
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	const id = "00000000-0000-4000-8000-0000000000c1"
	budgets := &fakeBudgets{used: map[string]int64{}}
	h.proxy.Budgets = budgets
	g := h.verifier.grants[h.token]
	g.CapTokens = 1000
	g.RunID = "00000000-0000-4000-8000-0000000000e1"
	h.verifier.add(h.token, g)

	send := func() (int, gatewayError) {
		t.Helper()
		resp, err := rawClient.Do(h.request(t, "POST", "/anthropic/v1/messages", h.token, strings.NewReader("{}")))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var e gatewayError
		b, _ := io.ReadAll(resp.Body)
		_ = json.Unmarshal(b, &e)
		return resp.StatusCode, e
	}
	budgets.set(id, 999)
	if s, _ := send(); s != 200 {
		t.Fatalf("under the cap: %d", s)
	}
	budgets.set(id, 1000)
	s, e := send()
	if s != http.StatusForbidden || e.Type != "error" || e.Error.Type != "intelligence_budget_exceeded" ||
		!strings.Contains(e.Error.Message, "1000") {
		t.Fatalf("at the cap: %d %+v", s, e)
	}
	mu.Lock()
	if hits != 1 {
		t.Errorf("upstream hit %d times, want 1 (the refusal never reaches it)", hits)
	}
	mu.Unlock()
	budgets.mu.Lock()
	if len(budgets.exceeded) != 1 || budgets.exceeded[0].CredentialID != id {
		t.Errorf("exceeded signalled %+v", budgets.exceeded)
	}
	budgets.mu.Unlock()
	recs := h.rec.wait(t, 2)
	if recs[1].Status != http.StatusForbidden || recs[1].ErrorType != "intelligence_budget_exceeded" || recs[1].RunID != g.RunID {
		t.Errorf("refusal record %+v", recs[1])
	}

	// No cap: never looked up. A lookup that fails refuses, rather than spend past an unknown use.
	g.CapTokens = 0
	h.verifier.add(h.token, g)
	budgets.mu.Lock()
	before := budgets.calls
	budgets.mu.Unlock()
	if s, _ := send(); s != 200 {
		t.Fatalf("no cap: %d", s)
	}
	budgets.mu.Lock()
	if budgets.calls != before {
		t.Errorf("an uncapped token's use was looked up")
	}
	budgets.err = errors.New("database down")
	budgets.mu.Unlock()
	g.CapTokens = 1000
	h.verifier.add(h.token, g)
	if s, e := send(); s != http.StatusServiceUnavailable || e.Error.Type != "intelligence_gateway_unavailable" {
		t.Fatalf("lookup failed: %d %+v", s, e)
	}
}

// Cut ends the streams in flight of one gateway token, at once; another token's stream goes on.
func TestCutEndsOneTokensStreamsInFlight(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: ping\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "event: message_stop\ndata: {}\n\n")
	}))
	// Released by closing, never by a send: the cut stream's upstream handler may not have seen
	// its request end yet, and a send could release it instead of the other one.
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	other := newGatewayToken(t)
	const otherID = "00000000-0000-4000-8000-0000000000c2"
	h.verifier.add(other, gatewayauth.Grant{CredentialID: otherID, AccountID: 1, Host: "host-a", Providers: []string{"claude"}})

	open := func(tok string) (<-chan string, func()) {
		t.Helper()
		resp, err := rawClient.Do(h.request(t, "POST", "/anthropic/v1/messages", tok, strings.NewReader("{}")))
		if err != nil {
			t.Fatal(err)
		}
		<-entered
		done := make(chan string, 1)
		go func() { b, _ := io.ReadAll(resp.Body); done <- string(b) }()
		return done, func() { _ = resp.Body.Close() }
	}
	cutDone, close1 := open(h.token)
	defer close1()
	otherDone, close2 := open(other)
	defer close2()

	if n := h.proxy.Cut("00000000-0000-4000-8000-0000000000c1"); n != 1 {
		t.Fatalf("Cut cut %d streams, want 1", n)
	}
	select {
	case b := <-cutDone:
		if strings.Contains(b, "message_stop") {
			t.Fatalf("the cut stream finished: %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Cut did not end the stream")
	}
	select {
	case b := <-otherDone:
		t.Fatalf("the other token's stream ended: %q", b)
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	select {
	case b := <-otherDone:
		if !strings.HasSuffix(b, "event: message_stop\ndata: {}\n\n") {
			t.Fatalf("the other stream: %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the other stream did not finish")
	}
	var cut *Record
	for _, r := range h.rec.wait(t, 2) {
		if r.CredentialID == "00000000-0000-4000-8000-0000000000c1" {
			cut = &r
		}
	}
	if cut == nil || cut.ErrorType != "revoked" {
		t.Fatalf("cut record %+v", cut)
	}
	if n := h.proxy.Cut("00000000-0000-4000-8000-0000000000c1"); n != 0 {
		t.Errorf("a second Cut found %d streams", n)
	}
}

// The CONNECT interception of Antigravity's Google hosts is capped like the provider routes: a
// run over its token budget is refused there too, before the login's bearer goes anywhere.
func TestInterceptRefusesARunOverItsBudget(t *testing.T) {
	t.Parallel()
	budgets := &fakeBudgets{used: map[string]int64{}}
	ih := newInterceptHarness(t, nil, func(i *Intercept) { i.Proxy.Budgets = budgets })
	g := ih.verifier.grants[ih.token]
	g.CapTokens = 1000
	ih.refusal.regrant(g)
	act := &RunActivity{}
	ih.proxy.Activity, ih.intercep.Proxy.Activity = act, act
	c := ih.agyClient(t, ih.ca.pool)

	budgets.set(g.CredentialID, 999)
	if resp, b := do(t, c, "POST", "https://aicode.googleapis.com/v1alpha:fetchConfig", ih.token, strings.NewReader(`{}`)); resp.StatusCode != 200 {
		t.Fatalf("under the cap: %d %s", resp.StatusCode, b)
	}
	eventually(t, "the served call's activity", func() bool { rows := act.peek(); return len(rows) == 1 && rows[0].InFlight == 0 })
	act.take()
	budgets.set(g.CredentialID, 1000)
	resp, b := do(t, c, "POST", "https://aicode.googleapis.com/v1alpha:fetchConfig", ih.token, strings.NewReader(`{}`))
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), "intelligence_budget_exceeded") {
		t.Fatalf("at the cap: %d %s", resp.StatusCode, b)
	}
	if n := len(ih.up.requests()); n != 1 {
		t.Errorf("upstream saw %d requests, want 1 (the refusal never reaches it)", n)
	}
	budgets.mu.Lock()
	if len(budgets.exceeded) != 1 || budgets.exceeded[0].CredentialID != g.CredentialID {
		t.Errorf("exceeded signalled %+v", budgets.exceeded)
	}
	budgets.mu.Unlock()
	// Nor is the refused call activity of the run, though its bytes went through a tunnel.
	if rows := act.peek(); len(rows) != 0 {
		t.Errorf("a call refused over the cap is the run's activity: %+v", rows)
	}
}

// A hard revoke cuts a secret route's stream in flight (a git fetch, a PDW call) too, and its
// record says "revoked"; another token's stream goes on.
func TestSecretRoutesCutEndsOneTokensStreams(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	h, toks := newSecretHarness(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "part1\n")
		w.(http.Flusher).Flush()
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "done\n")
	}, [][]string{{"pdw"}, {"pdw"}})
	// Released by closing, never by a send: the cut stream's upstream handler may not have seen
	// its request end yet, and a send could release it instead of the other one.
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()

	open := func(tok string) (<-chan string, func()) {
		t.Helper()
		req, err := http.NewRequest("GET", h.gw.URL+"/pdw/api/tools", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		<-entered
		done := make(chan string, 1)
		go func() { b, _ := io.ReadAll(resp.Body); done <- string(b) }()
		return done, func() { _ = resp.Body.Close() }
	}
	cutDone, close1 := open(toks[0])
	defer close1()
	otherDone, close2 := open(toks[1])
	defer close2()

	const cutID = "00000000-0000-4000-8000-000000000001"
	if n := h.routes.Cut(cutID); n != 1 {
		t.Fatalf("Cut cut %d streams, want 1", n)
	}
	select {
	case b := <-cutDone:
		if strings.Contains(b, "done") {
			t.Fatalf("the cut stream finished: %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Cut did not end the stream")
	}
	unblock()
	select {
	case b := <-otherDone:
		if b != "part1\ndone\n" {
			t.Fatalf("the other stream: %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the other stream did not finish")
	}
	var cut *Record
	for _, r := range h.rec.wait(t, 2) {
		if r.CredentialID == cutID {
			cut = &r
		}
	}
	if cut == nil || cut.ErrorType != "revoked" {
		t.Fatalf("cut record %+v", cut)
	}
}
