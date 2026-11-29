package grimm

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// wakeText lets the debounce pass with the manager idle and returns the update it was sent.
func (r *rig) wakeText(id string) string {
	r.t.Helper()
	r.setAgent("mgr", "idle")
	r.later(5 * time.Second)
	r.reconcile(id)
	up := r.take("send_message")
	text, _ := up.Args["text"].(string)
	return text
}

func TestAResultWithASummaryWakesTheManagerWithTheSummaryArtifactsAndAPointer(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	body := "Full findings.\n" + strings.Repeat("detail line that the manager should not get in its wakeup. ", 60) + "THE-TAIL"
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: "result",
		Summary: "Found 3 bugs in the parser; report has repro steps.", Artifacts: []string{"work/report.md@abc1234", "notes/parser.md"}, Text: body})
	if err != nil {
		t.Fatal(err)
	}
	var seq int64
	if _, err := fmt.Sscanf(out, "posted #%d", &seq); err != nil {
		t.Fatalf("post = %q", out)
	}
	var stored, data string
	if err := r.s.DB.QueryRow(ctx, `SELECT body, data::text FROM grimm_messages WHERE id = $1`, seq).Scan(&stored, &data); err != nil {
		t.Fatal(err)
	}
	if stored != strings.TrimSpace(body) {
		t.Errorf("the body was not stored in full (%d of %d bytes)", len(stored), len(body))
	}
	var d struct {
		Summary   string `json:"summary"`
		Artifacts []struct {
			Path, Commit string
		} `json:"artifacts"`
	}
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		t.Fatal(err)
	}
	if d.Summary != "Found 3 bugs in the parser; report has repro steps." || len(d.Artifacts) != 2 ||
		d.Artifacts[0].Path != "work/report.md" || d.Artifacts[0].Commit != "abc1234" ||
		d.Artifacts[1].Path != "notes/parser.md" || d.Artifacts[1].Commit != "" {
		t.Errorf("data = %s", data)
	}
	text := r.wakeText(id)
	for _, want := range []string{"Found 3 bugs in the parser", "work/report.md", "abc1234", "notes/parser.md", fmt.Sprintf("bus show #%d", seq)} {
		if !strings.Contains(text, want) {
			t.Errorf("wakeup lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "detail line") || strings.Contains(text, "THE-TAIL") || strings.Contains(text, " …") {
		t.Errorf("wakeup carries the body:\n%s", text)
	}
}

func TestAShortResultWithoutASummaryArrivesWhole(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.started(id, "athena", "w1")
	body := strings.Repeat("x", MaxUnsummarizedPost-9) + " THE-TAIL"
	if _, err := r.s.AgentCall(t.Context(), nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: "result", Text: body}); err != nil {
		t.Fatal(err)
	}
	if text := r.wakeText(id); !strings.Contains(text, "THE-TAIL") || strings.Contains(text, " …") {
		t.Errorf("wakeup = %s", text)
	}
}

func TestALongPostToGrimmWithoutASummaryIsRefusedWithAHint(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	long := strings.Repeat("é", MaxUnsummarizedPost+1) // counted in characters, not bytes
	for _, c := range []Call{
		{Verb: "bus-post", To: "grimm", Kind: "result", Text: long},
		{Verb: "bus-post", To: "grimm", Kind: "question", Text: long},
		{Verb: "bus-post", To: "grimm", Kind: "result", Summary: strings.Repeat("s", MaxResultSummary+1), Text: "body"},
		{Verb: "bus-post", To: "grimm", Kind: "result", Summary: "two\nlines", Text: "body"},
		{Verb: "bus-post", To: "grimm", Kind: "result", Summary: "ok", Artifacts: []string{" "}, Text: "body"},
	} {
		_, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", c)
		e, ok := err.(*Error)
		flag := "--summary"
		if len(c.Artifacts) > 0 {
			flag = "--artifact"
		}
		if !ok || e.Status != 400 || !strings.Contains(e.Msg, flag) {
			t.Errorf("%+v: %v", c.Summary, err)
		}
		if ok && len(c.Text) > MaxUnsummarizedPost && !strings.Contains(e.Msg, "--artifact") {
			t.Errorf("the refusal has no hint: %s", e.Msg)
		}
	}
	if got := r.one(`SELECT count(*) FROM grimm_messages WHERE channel = 'bus' AND sender = 'athena'`); got != int64(0) {
		t.Errorf("refused posts reached the bus: %v", got)
	}
	// a long body to a peer still goes whole: it is pasted into the peer's session, not cut
	r.started(id, "hermes", "w2")
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "hermes", Kind: "handoff", Text: long}); err != nil {
		t.Errorf("long handoff to a peer: %v", err)
	}
	// and a 4000-character result with a summary is fine
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: "result", Summary: "Done.", Text: long + long}); err != nil {
		t.Errorf("long result with a summary: %v", err)
	}
}

func TestCtlResultIsTheNewestBusResult(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	r.started(id, "hermes", "w2")
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: "result", Text: "first draft"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: "chat", Text: "a chat, not a result"}); err != nil {
		t.Fatal(err)
	}
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: "result",
		Summary: "Final: parser fixed.", Artifacts: []string{"work/fix.md@deadbeef"}, Text: "The full final body."})
	if err != nil {
		t.Fatal(err)
	}
	var seq int64
	fmt.Sscanf(out, "posted #%d", &seq)
	// its final transcript reply is one line; the bus result is what counts
	if err := r.reg.StoreTranscript(ctx, hostclient.TranscriptBatch{Host: "host-1", AgentID: "w1", Epoch: "e", Replace: true,
		Entries: []hostclient.TranscriptEntry{{SeqStart: 1, SeqEnd: 1, Item: json.RawMessage(`{"type":"assistant_message","text":"Posted my result."}`)}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	r.setAgent("w1", "idle")
	r.reconcile(id)
	got, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "result", Args: []string{"athena"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{fmt.Sprintf("#%d", seq), "Final: parser fixed.", "work/fix.md", "deadbeef", "The full final body."} {
		if !strings.Contains(got, want) {
			t.Errorf("result lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "first draft") || strings.Contains(got, "a chat") {
		t.Errorf("result is not only the newest:\n%s", got)
	}
	// with no bus result, it falls back to the final reply
	if err := r.reg.StoreTranscript(ctx, hostclient.TranscriptBatch{Host: "host-1", AgentID: "w2", Epoch: "e", Replace: true,
		Entries: []hostclient.TranscriptEntry{{SeqStart: 1, SeqEnd: 1, Item: json.RawMessage(`{"type":"assistant_message","text":"Tests written."}`)}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	r.setAgent("w2", "idle")
	r.reconcile(id)
	if got, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "result", Args: []string{"hermes"}}); err != nil || !strings.Contains(got, "Tests written.") {
		t.Errorf("fallback = %q, %v", got, err)
	}
	// a result from before the worker's current task is not its answer to it
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "say", Args: []string{"athena"}, Text: "now do the CLI"}); err != nil {
		t.Fatal(err)
	}
	got, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "result", Args: []string{"athena"}})
	if err != nil || !strings.Contains(got, "before its current task") {
		t.Errorf("stale result = %q, %v", got, err)
	}
}

func TestBusShowPrintsOneMessageInFull(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	long := strings.Repeat("word ", 1000) + "THE-TAIL"
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: "result",
		Summary: "Short version.", Artifacts: []string{"a.md@1234567"}, Text: long})
	if err != nil {
		t.Fatal(err)
	}
	var seq int64
	fmt.Sscanf(out, "posted #%d", &seq)
	for _, arg := range []string{fmt.Sprint(seq), fmt.Sprintf("#%d", seq)} {
		got, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "bus-show", Args: []string{arg}})
		if err != nil || !strings.Contains(got, "THE-TAIL") || !strings.Contains(got, "Short version.") || !strings.Contains(got, "a.md") || !strings.Contains(got, "athena -> grimm [result]") {
			t.Errorf("show %s = %q, %v", arg, cut(got, 300), err)
		}
	}
	// a worker can read it too
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-show", Args: []string{fmt.Sprint(seq)}}); err != nil {
		t.Errorf("worker show: %v", err)
	}
	// a thread row or an unknown id is not on the bus
	var thread int64
	if err := r.s.DB.QueryRow(ctx, `SELECT id FROM grimm_messages WHERE channel = 'thread' LIMIT 1`).Scan(&thread); err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{fmt.Sprint(thread), "999999999", "x"} {
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "bus-show", Args: []string{arg}}); err == nil {
			t.Errorf("show %s was allowed", arg)
		}
	}
	// bus read shows the summary and artifacts too
	if got, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "bus-read"}); err != nil || !strings.Contains(got, "summary: Short version.") || !strings.Contains(got, "a.md@1234567") {
		t.Errorf("bus read = %q, %v", cut(got, 400), err)
	}
}

func TestTheWorkerPromptAsksForOneResultWithASummary(t *testing.T) {
	t.Parallel()
	p := workerPrompt(Session{Repo: "/r", Branch: "b"}, "athena", "researcher", "task", nil, nil)
	for _, want := range []string{"--kind result --summary", "--artifact", "final reply can be one line"} {
		if !strings.Contains(p, want) {
			t.Errorf("worker prompt lacks %q", want)
		}
	}
	if strings.Contains(p, "end with a concise summary") {
		t.Error("worker prompt still asks for a second summary")
	}
	m := managerPrompt(Session{Repo: "/r", Branch: "b"}, nil, nil)
	if !strings.Contains(m, busCmd+" show") {
		t.Error("manager prompt does not mention bus show")
	}
}
