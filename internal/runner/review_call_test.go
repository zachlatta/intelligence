package runner

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

const (
	reviewRun   = "11111111-2222-4333-8444-555555555555"
	reviewTrain = "22222222-2222-4333-8444-555555555555"
	reviewAsk   = "33333333-2222-4333-8444-555555555555"
)

var reviewPass = ReviewVerdict{Run: reviewRun, Train: reviewTrain, Request: reviewAsk, Verdict: "pass", Summary: "it is fine"}

func TestReviewCall(t *testing.T) {
	t.Parallel()
	const (
		ids  = " --run " + reviewRun + " --train " + reviewTrain + " --request " + reviewAsk
		call = "intelligence workflow review" + ids + " --summary 'it is fine' pass"
	)
	shell := func(command any) json.RawMessage {
		b, err := json.Marshal(map[string]any{"type": "tool_call", "detail": map[string]any{"type": "shell", "command": command}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, command := range []any{
		call,
		"cd /work/app && /usr/local/bin/intelligence workflow review pass --train=" + reviewTrain + " --summary \"it is fine\" --request " + reviewAsk + " --run " + reviewRun + " 2>&1 | tail -3",
		"PATH=/x intelligence workflow review" + ids + " --summary it\\ is\\ fine \\\n  'pass'",
		"cat <<'EOF' > notes; " + call + "\nit's fine\nEOF",
		[]string{"bash", "-lc", call},
		`bash -c "` + call + `"`,
	} {
		if !reviewPass.CalledBy(shell(command)) {
			t.Errorf("not taken for the call: %v", command)
		}
	}
	quoted := reviewPass
	quoted.Summary = `says "yes"; really & truly`
	if !quoted.CalledBy(shell(`intelligence workflow review` + ids + ` pass --summary "says \"yes\"; really & truly"`)) {
		t.Error("a summary with quotes in it is another")
	}
	for _, command := range []any{
		"echo " + call, "echo '" + strings.ReplaceAll(call, "'", "") + "'", "# " + call, "cat <<EOF\n" + call + "\nEOF",
		strings.Replace(call, " pass", " fail", 1), call + " fail", strings.Replace(call, "it is fine", "it is bad", 1),
		"intelligence workflow review" + ids + " pass", "intelligence workflow review" + ids + " pass --summary -",
		"intelligence workflow review" + ids + " pass --summary \"$FOUND\"", strings.Replace(call, reviewAsk, reviewRun, 1),
		strings.Replace(call, " --request "+reviewAsk, "", 1), strings.Replace(call, reviewTrain, "$TRAIN", 1), call + " 'open", call + " --other x", "", []string{}, 7,
	} {
		if reviewPass.CalledBy(shell(command)) {
			t.Errorf("taken for the call: %v", command)
		}
	}
	input := json.RawMessage(`{"type":"tool_call","detail":{"type":"unknown","input":{"command":"` + call + `"}}}`)
	if !reviewPass.CalledBy(input) {
		t.Error("not taken for the call as a tool's input")
	}
	for _, item := range []string{`{"type":"user_message","text":"` + call + `"}`, `{"type":"assistant_message","detail":{"command":"` + call + `"}}`, `{`} {
		if reviewPass.CalledBy(json.RawMessage(item)) {
			t.Errorf("taken for the call: %s", item)
		}
	}
	proof := ProveReview("a", reviewPass, "a", "b").Encode()
	if p := DecodeReviewProof([]string{proof}); !p.Shows("a", reviewPass) || p.Shows("b", reviewPass) || p.Shows("a", quoted) || len(p.Fresh) != 2 {
		t.Errorf("the proof came out as %+v", p)
	}
	for _, vals := range [][]string{nil, {proof, proof}, {"x"}, {""}} {
		if p := DecodeReviewProof(vals); p != nil || p.Shows("a", reviewPass) {
			t.Errorf("%q is a proof", vals)
		}
	}
}

func TestReviewStartedFor(t *testing.T) {
	t.Parallel()
	said := func(kind, text string) json.RawMessage {
		b, err := json.Marshal(map[string]string{"type": kind, "text": text})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	asked := said("user_message", "Review it. --request "+reviewAsk)
	for name, tc := range map[string]struct {
		entries []json.RawMessage
		want    bool
	}{
		"first":           {[]json.RawMessage{asked, said("assistant_message", "yes")}, true},
		"after a notice":  {[]json.RawMessage{said("status", "ready"), asked}, true},
		"told later":      {[]json.RawMessage{said("user_message", "Build it."), asked}, false},
		"after some work": {[]json.RawMessage{said("tool_call", ""), asked}, false},
		"said it itself":  {[]json.RawMessage{said("assistant_message", reviewAsk)}, false},
		"nothing":         {nil, false},
		"cannot be read":  {[]json.RawMessage{json.RawMessage("{"), asked}, false},
	} {
		if got := StartedFor(tc.entries, reviewAsk); got != tc.want {
			t.Errorf("%s: %t", name, got)
		}
	}
	if StartedFor([]json.RawMessage{asked}, "") {
		t.Error("started for no request")
	}
}

// TestAgentSocketAttestsTheReviewer: the socket names a second review's reviewer only when the run's own
// Paseo daemon shows that agent making the call, whatever the request says.
func TestAgentSocketAttestsTheReviewer(t *testing.T) {
	t.Parallel()
	daemon := paseotest.New(t, "test-tok")
	agent := func(id, parent, status string) map[string]any {
		a := paseotest.Agent(id, "ws", status)
		a["labels"] = map[string]any{"paseo.parent-agent-id": parent}
		return a
	}
	daemon.SetAgents(agent("orch-1", "", "running"), agent("checker", "orch-1", "running"), agent("nested", "checker", "running"),
		agent("old", "orch-1", "running"), agent("below", "old", "running"), agent("away", "orch-1", "closed"))
	started := paseotest.Entry(1, 1, paseotest.Message("user_message", "Review it for request "+reviewAsk))
	called := paseotest.Entry(2, 2, map[string]any{"type": "tool_call", "callId": "c", "name": "Bash", "status": "running", "detail": map[string]any{"type": "shell",
		"command": "intelligence workflow review --run " + reviewRun + " --train " + reviewTrain + " --request " + reviewAsk + " pass --summary 'it is fine'"}})
	for _, id := range []string{"checker", "nested", "below", "away"} {
		daemon.SetTimeline(id, "e", started, called)
	}
	built := paseotest.Entry(1, 1, paseotest.Message("user_message", "Build it"))
	daemon.SetTimeline("old", "e", built, called) // from before the request, and told of it later
	daemon.SetTimeline("orch-1", "e", built)
	stamped := make(chan []string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/moves") {
			stamped <- r.Header.Values(ReviewHeader)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"message":"ok"}`)
	}))
	t.Cleanup(upstream.Close)
	key := func() (string, error) { return "host-key", nil }
	m := &Manager{cfg: HostConfig{Server: upstream.URL, Key: key, Client: upstream.Client(), Logf: func(string, ...any) {}},
		api: api{server: upstream.URL, key: key, client: upstream.Client()}, runs: map[string]*run{}}
	pc, err := paseo.Dial(t.Context(), paseo.Target{URL: daemon.URL(), Token: "test-tok"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	r := &run{st: state{RunID: reviewRun, Container: "ir-111111112222-g0", Paseo: true}, paseo: pc}
	m.runs[reviewRun] = r
	sock := httptest.NewServer(agentProxy{m: m, r: r})
	t.Cleanup(sock.Close)
	body := func(change func(*ReviewVerdict)) string {
		v := reviewPass
		change(&v)
		b, err := json.Marshal(map[string]string{"move": "review", "trainId": v.Train, "request": v.Request, "verdict": v.Verdict, "summary": v.Summary})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	same := body(func(*ReviewVerdict) {})
	for _, tc := range []struct{ name, agent, body, fresh string }{ // fresh "-": nothing is attested
		{"its own call", "checker", same, "checker"},
		{"two levels down", "nested", same, "nested,checker"},
		{"from before the request", "old", same, ""},
		{"started by one from before", "below", same, "below"},
		{"another verdict", "checker", body(func(v *ReviewVerdict) { v.Verdict = "fail" }), "-"},
		{"another summary", "checker", body(func(v *ReviewVerdict) { v.Summary = "it is bad" }), "-"},
		{"another request", "checker", body(func(v *ReviewVerdict) { v.Request = reviewTrain }), "-"},
		{"another agent", "orch-1", same, "-"},
		{"a closed agent", "away", same, "-"},
		{"no such agent", "ghost", same, "-"},
		{"nobody", "", same, "-"},
		{"a gate's review", "checker", `{"move":"review","verdict":"pass"}`, "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, sock.URL+"/api/workflow-runs/"+reviewRun+"/moves", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Paseo-Agent-Id", tc.agent)
			req.Header.Set(ReviewHeader, ProveReview(tc.agent, reviewPass, tc.agent).Encode()) // a claim, which the socket drops
			resp, err := sock.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			proof, got := DecodeReviewProof(<-stamped), "-"
			if proof != nil {
				got = strings.Join(proof.Fresh, ",")
			}
			if got != tc.fresh || proof != nil && !proof.Shows(tc.agent, reviewPass) {
				t.Fatalf("attested %+v, want %q", proof, tc.fresh)
			}
		})
	}
}
