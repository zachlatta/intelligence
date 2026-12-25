package hostclient

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// The host's word that the server has all of a transcript goes with the last batch of a read of an agent that was
// not running, and with no other.
func TestSyncSaysWhenATranscriptIsWhole(t *testing.T) {
	t.Parallel()
	r := newSyncRig(t, "a1")
	r.ts.MaxBatch = 2000
	var entries []map[string]any
	for i := 1; i <= 40; i++ {
		entries = append(entries, paseotest.Entry(i, i, paseotest.Message("user_message", strings.Repeat("x", 200))))
	}
	r.d.SetTimeline("a1", "ep1", entries[:20]...)
	r.sync(t, ag("a1", "running", t0))
	for i, b := range r.srv.batches {
		if b.WholeAt != nil {
			t.Fatalf("batch %d of a running agent says it is whole", i)
		}
	}
	before := r.srv.batchCount()
	r.d.SetTimeline("a1", "ep1", entries...)
	idle := t0.Add(time.Second)
	r.sync(t, ag("a1", "idle", idle))
	if r.srv.batchCount() < before+2 {
		t.Fatalf("%d batches, want the rest split", r.srv.batchCount()-before)
	}
	last := r.srv.batchCount() - 1
	for i, b := range r.srv.batches[before:] {
		if i += before; i < last && b.WholeAt != nil || i == last && (b.WholeAt == nil || !b.WholeAt.Equal(idle)) {
			t.Errorf("batch %d of %d: whole at %v", i, last, b.WholeAt)
		}
	}
	// a later idle with nothing new is said too, once
	again := idle.Add(time.Minute)
	r.sync(t, ag("a1", "idle", again))
	r.sync(t, ag("a1", "idle", again))
	if n := r.srv.batchCount(); n != last+2 {
		t.Fatalf("%d more batches, want one", n-last-1)
	}
	if b := r.srv.batches[last+1]; len(b.Entries) != 0 || b.Replace || b.WholeAt == nil || !b.WholeAt.Equal(again) {
		t.Errorf("the last batch = %+v", b)
	}
}

// With nothing new to send, a server that lost its place gets it all again, with the word.
func TestAWordTheServerCannotPlaceSendsTheWholeTranscript(t *testing.T) {
	t.Parallel()
	r := newSyncRig(t, "a1")
	r.d.SetTimeline("a1", "ep1", paseotest.Entry(1, 1, paseotest.Message("user_message", "hi")))
	r.sync(t, ag("a1", "idle", t0))
	r.srv.mu.Lock()
	delete(r.srv.store, "a1")
	r.srv.mu.Unlock()
	r.sync(t, ag("a1", "idle", t0.Add(time.Second)))
	if got := r.srv.texts("a1"); strings.Join(got, "|") != "hi" {
		t.Fatalf("a1 = %v", got)
	}
	if b := r.srv.batches[r.srv.batchCount()-1]; !b.Replace || b.WholeAt == nil {
		t.Errorf("the last batch = %+v", b)
	}
}

// A chunk that waited while a Sync sent the whole text does not take its place.
func TestAnOldFirstChunkDoesNotReplaceTheWholeText(t *testing.T) {
	t.Parallel()
	r := newSyncRig(t, "a1")
	r.d.SetTimeline("a1", "ep1", paseotest.Entry(1, 1, paseotest.Message("user_message", "hi")),
		paseotest.Entry(2, 5, paseotest.Message("assistant_message", "all of the answer")))
	r.sync(t, ag("a1", "idle", t0))
	before := r.srv.batchCount()
	ok, err := r.ts.PushStreamEvent(t.Context(), paseo.TimelineStreamEvent{AgentID: "a1", Epoch: "ep1", Seq: 2, Timestamp: t0,
		Item: json.RawMessage(`{"type":"assistant_message","text":"all"}`)})
	if err != nil || ok || r.srv.batchCount() != before {
		t.Errorf("the old chunk was sent: %v, %v", ok, err)
	}
	if got := r.srv.texts("a1"); strings.Join(got, "|") != "hi|all of the answer" {
		t.Errorf("a1 = %v", got)
	}
}

// A server from before the word reads the frame as it always did, and an empty batch as no change.
func TestAnOlderServerReadsABatchWithTheWord(t *testing.T) {
	t.Parallel()
	at := t0
	raw, err := json.Marshal(Frame{Type: TranscriptFrame, Transcript: &TranscriptBatch{Host: "host", AgentID: "a1", Epoch: "ep1", WholeAt: &at}})
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		Type       string `json:"type"`
		Transcript struct {
			Host    string            `json:"host"`
			AgentID string            `json:"agentId"`
			Epoch   string            `json:"epoch"`
			Replace bool              `json:"replace"`
			Entries []TranscriptEntry `json:"entries"`
		} `json:"transcript"`
	}
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	if b := old.Transcript; old.Type != TranscriptFrame || b.AgentID != "a1" || b.Epoch != "ep1" || b.Replace || len(b.Entries) != 0 {
		t.Errorf("an older server reads %+v", old)
	}
	// and such a server, which stores no word, is synced as ever
	r := newSyncRig(t, "a1")
	send := r.srv.send
	r.ts.Send = func(ctx context.Context, b TranscriptBatch) error { b.WholeAt = nil; return send(ctx, b) }
	r.d.SetTimeline("a1", "ep1", paseotest.Entry(1, 1, paseotest.Message("user_message", "hi")))
	r.sync(t, ag("a1", "idle", t0))
	r.sync(t, ag("a1", "idle", t0.Add(time.Second)))
	if got := r.srv.texts("a1"); strings.Join(got, "|") != "hi" {
		t.Errorf("a1 = %v", got)
	}
}
