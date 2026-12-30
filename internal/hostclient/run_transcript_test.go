package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

// With no pushes, a tool call that ends after later entries started is still noticed, at the cost of reading
// from it while it runs, but not from far back.
func TestSyncWithoutPushesSeesALateToolResult(t *testing.T) {
	t.Parallel()
	entry := func(start, end int, item string) paseo.TimelineEntry {
		return paseo.TimelineEntry{SeqStart: start, SeqEnd: end, Item: json.RawMessage(item)}
	}
	const running, done = `{"type":"tool_call","status":"running"}`, `{"type":"tool_call","status":"completed"}`
	all := []paseo.TimelineEntry{entry(1, 1, `{"type":"user_message","text":"go"}`), entry(2, 2, running), entry(3, 3, running), entry(4, 4, `{"type":"assistant_message","text":"both run"}`)}
	var from []int
	var sent []string
	s := &TranscriptSync{NoPushes: true,
		Cursors: func(context.Context) (map[string]TranscriptCursor, error) { return map[string]TranscriptCursor{}, nil },
		Timeline: func(_ context.Context, _ string, after *paseo.Cursor) (paseo.Timeline, error) {
			tl := paseo.Timeline{Epoch: "e"}
			seq := 0
			if after != nil {
				seq = after.Seq
			}
			from = append(from, seq)
			for _, e := range all {
				if e.SeqStart > seq {
					tl.Entries = append(tl.Entries, e)
				}
			}
			return tl, nil
		},
		Send: func(_ context.Context, b TranscriptBatch) error {
			for _, e := range b.Entries {
				sent = append(sent, fmt.Sprintf("%d-%d", e.SeqStart, e.SeqEnd))
			}
			return nil
		}}
	pass := func(status string, wantFrom int, want ...string) {
		t.Helper()
		from, sent = nil, nil
		if err := s.Sync(t.Context(), []Agent{{ID: "a", Status: status}}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(from, []int{wantFrom}) || !slices.Equal(sent, want) {
			t.Fatalf("read from %v and sent %v, want %d and %v", from, sent, wantFrom, want)
		}
	}
	pass("running", 0, "1-1", "2-2", "3-3", "4-4")
	pass("running", 1)
	all[2] = entry(3, 5, done)
	pass("running", 1, "3-5")
	all[1] = entry(2, 6, done)
	pass("running", 1, "2-6")
	pass("running", 3)
	all = append(all, entry(7, 7, running), entry(7+maxReread+1, 7+maxReread+1, `{"type":"assistant_message","text":"far on"}`))
	pass("running", 3, "7-7", "208-208")
	pass("running", 207)
	all[4] = entry(7, 300, done)
	pass("idle", 6, "7-300") // once it stops, all of it
}

func TestAnEntryNoRequestCanHoldLeavesANote(t *testing.T) {
	t.Parallel()
	small := json.RawMessage(`{"type":"tool_call","name":"Bash"}`)
	if got := sendable(small); string(got) != string(small) {
		t.Fatal(string(got))
	}
	for _, kind := range []string{"tool_call", "assistant_message"} {
		big := json.RawMessage(`{"type":"` + kind + `","name":"Bash","status":"completed","text":"` + strings.Repeat("x", maxTranscriptItem) + `"}`)
		got := string(sendable(big))
		if len(got) > 400 || !strings.Contains(got, `"type":"`+kind+`"`) || !strings.Contains(got, "Not saved: this entry has 8 MB") {
			t.Errorf("%s: %s", kind, got[:min(len(got), 400)])
		}
	}
}

// lateServer refuses the command of a removal, as it does while the run has not ended.
type lateServer struct {
	RunContainers
	tried []string
	err   error
}

func (*lateServer) TranscriptRuns() []runner.RunContainerRef { return nil }

func (l *lateServer) PostRunTranscript(_ context.Context, _ runner.RunContainerRef, collect string, _ runner.RunTranscript) (runner.RunTranscriptAnswer, error) {
	l.tried = append(l.tried, collect)
	if collect != "" {
		return runner.RunTranscriptAnswer{}, &runner.APIError{Status: 401}
	}
	return runner.RunTranscriptAnswer{}, l.err
}

// A container removed before its run ends (a start that is retried) still has its credential, and its last
// transcripts go with it.
func TestLastTranscriptsOfARunThatGoesOn(t *testing.T) {
	t.Parallel()
	l := &lateServer{}
	r := newRunTranscript(runner.RunContainerRef{RunID: "r"}, l, l, t.Logf)
	r.collect = "command"
	for range 2 {
		if _, err := r.report(t.Context(), runner.RunTranscript{}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(l.tried, []string{"command", "", ""}) {
		t.Fatalf("tried %q", l.tried)
	}
}

// While the server fails, the tries come further apart, and never more than a while.
func TestTranscriptTriesComeFurtherApart(t *testing.T) {
	t.Parallel()
	r := newRunTranscript(runner.RunContainerRef{}, nil, nil, t.Logf)
	var last time.Duration
	for range 20 {
		r.failed(errors.New("away"))
		wait := time.Until(r.next)
		if wait < last-time.Second || wait > runTranscriptWait {
			t.Fatalf("waits %s after %s", wait, last)
		}
		last = wait
	}
	if last < runTranscriptWait-time.Second {
		t.Fatalf("still tries every %s", last)
	}
}

// A batch ends at its most entries or its most bytes, whichever comes first; without MaxEntries, as for the
// host's own agents, the bytes alone count.
func TestUploadBatches(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		most    int   // MaxEntries
		sizes   []int // each entry's text
		batches []int
	}{
		{"exactly the most", 3, []int{1, 1, 1}, []int{3}},
		{"one more", 3, []int{1, 1, 1, 1}, []int{3, 1}},
		{"no most", 0, []int{1, 1, 1, 1}, []int{4}},
		{"one over the bytes", 3, []int{5000}, []int{1}},
		{"over the bytes between small ones", 3, []int{1, 5000, 1, 1, 1, 1}, []int{1, 1, 3, 1}},
	} {
		var tl paseo.Timeline
		for i, n := range tc.sizes {
			tl.Entries = append(tl.Entries, paseo.TimelineEntry{SeqStart: i + 1, SeqEnd: i + 1,
				Item: json.RawMessage(`{"type":"assistant_message","text":"` + strings.Repeat("x", n) + `"}`)})
		}
		var got []int
		var replaced []bool
		s := &TranscriptSync{MaxBatch: 2000, MaxEntries: tc.most, cursors: map[string]TranscriptCursor{},
			Send: func(_ context.Context, b TranscriptBatch) error {
				got, replaced = append(got, len(b.Entries)), append(replaced, b.Replace)
				return nil
			}}
		if err := s.upload(t.Context(), "a", tl, true, nil); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, tc.batches) || !replaced[0] || slices.Contains(replaced[1:], true) {
			t.Errorf("%s: batches of %v (replacing %v), want %v", tc.name, got, replaced, tc.batches)
		}
	}
}
