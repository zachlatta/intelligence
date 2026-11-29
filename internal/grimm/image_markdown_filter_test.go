package grimm

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestGrimmThreadSkipsProviderImageMarkdownReplies(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take("create_workspace"), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take("create_agent"), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	r.setAgent("mgr-1", "idle")
	if _, err := r.s.Post(ctx, r.acct, id, "take a screenshot"); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take("send_message"), `{}`)

	now := time.Now().UTC()
	if err := r.reg.StoreTranscript(ctx, hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1", Replace: true,
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 1, SeqEnd: 1, At: now, Item: json.RawMessage(`{"type":"user_message","text":"warm-up"}`)},
			{SeqStart: 2, SeqEnd: 2, At: now.Add(time.Second), Item: json.RawMessage(`{"type":"user_message","text":"take a screenshot"}`)},
			// Tool-result image emitted as standalone assistant_message with file:// URL -> must be skipped.
			{SeqStart: 3, SeqEnd: 3, At: now.Add(2 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"![Image](file:///tmp/paseo-attachments-abc/img.png)"}`)},
			// Data URI image with whitespace padding -> must be skipped.
			{SeqStart: 4, SeqEnd: 4, At: now.Add(3 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"  ![Screenshot](data:image/png;base64,iVBORw0KGgo=) \n"}`)},
			// Real assistant reply -> must be kept.
			{SeqStart: 5, SeqEnd: 5, At: now.Add(4 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"Screenshot looks good."}`)},
			// Assistant reply with text + image -> must be kept.
			{SeqStart: 6, SeqEnd: 6, At: now.Add(5 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"See below:\n![Image](file:///tmp/a.png)"}`)},
			// Assistant reply with https image -> must be kept.
			{SeqStart: 7, SeqEnd: 7, At: now.Add(6 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"![Chart](https://example.com/chart.png)"}`)},
		},
	}, now); err != nil {
		t.Fatal(err)
	}

	if got := r.one(`SELECT count(*) FROM grimm_thread WHERE session_id = $1 AND kind = 'assistant_message'`, id); got != int64(3) {
		t.Fatalf("assistant_message count in grimm_thread = %v, want 3 (2 standalone provider images skipped)", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_thread WHERE session_id = $1 AND kind = 'assistant_message' AND seq IN (3, 4)`, id); got != int64(0) {
		t.Fatalf("standalone provider image entries leaked into grimm_thread: %v", got)
	}
}
