package hostclient

import (
	"context"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

type transcriptBinding struct {
	fakeBotContainers
	assigned, stored string
}

func (b *transcriptBinding) PostBotTranscript(_ context.Context, _, _ string, s runner.BotTranscript) error {
	if s.AgentID != b.assigned {
		return &runner.APIError{Status: 403}
	}
	b.stored = s.AgentID
	return nil
}

type slowTranscript struct{ fakeBotContainers }

func (s *slowTranscript) PostBotTranscript(ctx context.Context, _, _ string, _ runner.BotTranscript) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestBotTranscriptLeavesTimeForRemoval(t *testing.T) {
	t.Parallel()
	b := &slowTranscript{}
	w := &Watcher{RunContainers: b}
	tr := w.trackBotTranscript("turn", "agent", nil, b)
	tr.final = &paseo.Timeline{Epoch: "one", Entries: []paseo.TimelineEntry{{Item: []byte(`{"type":"tool_call"}`)}}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := w.collectBotContainer(ctx, "collect", BotWorkspaceCollectArgs{TurnID: tr.turn, Discard: true})
	if err != nil || len(b.removed) != 1 || ctx.Err() != nil {
		t.Fatalf("removing after a slow upload: %v, %v, %d removals", err, ctx.Err(), len(b.removed))
	}
}

func TestBotTranscriptAfterSessionFallback(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"finished", "canceled"} {
		t.Run(end, func(t *testing.T) {
			w := &Watcher{}
			b := &transcriptBinding{assigned: "first"}
			tr := w.trackBotTranscript("turn", b.assigned, &botSessionWatch{from: &paseo.Cursor{Seq: 20}}, b)
			defer tr.expiry.Stop()
			tr.replaced("second")
			if tr.from != nil {
				t.Fatal("kept old session boundary")
			}
			tr.final = &paseo.Timeline{Epoch: "new", Entries: []paseo.TimelineEntry{{SeqStart: 1, SeqEnd: 1, Item: []byte(`{"type":"user_message"}`)}}}
			w.flushBotTranscript(t.Context(), tr, nil, "")
			if b.stored != "first" {
				t.Error("no live work under the assigned ID")
			}
			if _, ok := w.botTranscripts.Load(tr.turn); !ok {
				t.Fatal("lost the snapshot before finish could change the assigned ID")
			}
			if end == "finished" {
				b.assigned = "second"
			}
			tr.final.Entries = append(tr.final.Entries, paseo.TimelineEntry{SeqStart: 2, SeqEnd: 2, Item: []byte(`{"type":"assistant_message"}`)})
			b.stored = ""
			w.flushBotTranscript(t.Context(), tr, nil, "collect")
			if b.stored != b.assigned {
				t.Error("no final work under the assigned ID")
			}
		})
	}
}
