package hostclient

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

func TestTranscriptSyncRepairsTruncatedTextEntry(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	var afterSeqs []int
	stored := map[int]string{}

	ts := &TranscriptSync{
		Host: "host-1",
		Cursors: func(context.Context) (map[string]TranscriptCursor, error) {
			return map[string]TranscriptCursor{
				"mgr-1": {Epoch: "e1", LastSeqStart: 6, LastSeqEnd: 6},
			}, nil
		},
		Timeline: func(_ context.Context, _ string, after *paseo.Cursor) (paseo.Timeline, error) {
			seq := 0
			if after != nil {
				seq = after.Seq
			}
			afterSeqs = append(afterSeqs, seq)
			all := []paseo.TimelineEntry{
				{SeqStart: 6, SeqEnd: 6, Timestamp: now, Item: json.RawMessage(`{"type":"user_message","text":"hi"}`)},
				{SeqStart: 7, SeqEnd: 11, Timestamp: now, Item: json.RawMessage(`{"type":"assistant_message","text":"Hello world!"}`)},
				{SeqStart: 12, SeqEnd: 12, Timestamp: now, Item: json.RawMessage(`{"type":"tool_call","callId":"c1","name":"Read","status":"completed"}`)},
			}
			var out []paseo.TimelineEntry
			for _, e := range all {
				if e.SeqEnd > seq {
					out = append(out, e)
				}
			}
			return paseo.Timeline{Epoch: "e1", Entries: out}, nil
		},
		Send: func(_ context.Context, b TranscriptBatch) error {
			for _, e := range b.Entries {
				var m map[string]any
				_ = json.Unmarshal(e.Item, &m)
				if txt, ok := m["text"].(string); ok {
					stored[e.SeqStart] = txt
				}
			}
			return nil
		},
	}

	// Initialize cursors.
	ts.cursors = map[string]TranscriptCursor{"mgr-1": {Epoch: "e1", LastSeqStart: 6, LastSeqEnd: 6}}
	ts.synced = map[string]time.Time{}

	// Stream chunk 1 of assistant_message ("H") at seq 7.
	ok, err := ts.PushStreamEvent(t.Context(), paseo.TimelineStreamEvent{
		AgentID: "mgr-1", Epoch: "e1", Seq: 7, Timestamp: now,
		Item: json.RawMessage(`{"type":"assistant_message","text":"H"}`),
	})
	if err != nil || !ok {
		t.Fatalf("PushStreamEvent chunk 1: ok=%v err=%v", ok, err)
	}
	if stored[7] != "H" {
		t.Fatalf("stored[7] = %q, want H", stored[7])
	}

	// Simulate cursor advancing to a later entry (e.g. tool_call at seq 12) while seq 7 stayed truncated.
	ts.cursors["mgr-1"] = TranscriptCursor{Epoch: "e1", LastSeqStart: 12, LastSeqEnd: 12}

	// Next Sync must re-fetch from SeqStart-1 (6) of the last text entry of the current turn and repair seq 7.
	if err := ts.Sync(t.Context(), []Agent{{ID: "mgr-1", Status: "running", UpdatedAt: now.Add(time.Second)}}); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if stored[7] != "Hello world!" {
		t.Fatalf("stored[7] after Sync = %q, want 'Hello world!' (afterSeqs=%v)", stored[7], afterSeqs)
	}
}

func TestTranscriptSyncDoesNotSkipTextEntryOnSameSeq(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	stored := map[int]string{}

	ts := &TranscriptSync{
		Host: "host-1",
		Cursors: func(context.Context) (map[string]TranscriptCursor, error) {
			return map[string]TranscriptCursor{
				"mgr-1": {Epoch: "e1", LastSeqStart: 6, LastSeqEnd: 6},
			}, nil
		},
		Timeline: func(_ context.Context, _ string, after *paseo.Cursor) (paseo.Timeline, error) {
			// Paseo's timeline has the full text at the exact same SeqStart=7, SeqEnd=7.
			return paseo.Timeline{
				Epoch: "e1",
				Entries: []paseo.TimelineEntry{
					{SeqStart: 7, SeqEnd: 7, Timestamp: now, Item: json.RawMessage(`{"type":"assistant_message","text":"I checked the logs and everything looks good."}`)},
				},
			}, nil
		},
		Send: func(_ context.Context, b TranscriptBatch) error {
			for _, e := range b.Entries {
				var m map[string]any
				_ = json.Unmarshal(e.Item, &m)
				if txt, ok := m["text"].(string); ok {
					stored[e.SeqStart] = txt
				}
			}
			return nil
		},
	}
	ts.cursors = map[string]TranscriptCursor{"mgr-1": {Epoch: "e1", LastSeqStart: 6, LastSeqEnd: 6}}
	ts.synced = map[string]time.Time{}

	// Stream chunk 1 ("I") at seq 7..7.
	ok, err := ts.PushStreamEvent(t.Context(), paseo.TimelineStreamEvent{
		AgentID: "mgr-1", Epoch: "e1", Seq: 7, Timestamp: now,
		Item: json.RawMessage(`{"type":"assistant_message","text":"I"}`),
	})
	if err != nil || !ok {
		t.Fatalf("PushStreamEvent: ok=%v err=%v", ok, err)
	}

	// Sync must NOT skip uploading seq 7..7 just because SeqStart and SeqEnd match the cursor.
	if err := ts.Sync(t.Context(), []Agent{{ID: "mgr-1", Status: "running", UpdatedAt: now.Add(time.Second)}}); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if stored[7] != "I checked the logs and everything looks good." {
		t.Fatalf("stored[7] after Sync = %q, want full text", stored[7])
	}
}
