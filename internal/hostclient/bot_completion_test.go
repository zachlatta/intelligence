package hostclient

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

func TestContainerCompletion(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"push", "continues", "disconnect", "unsupported", "coalesced"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f, w := newSessionContainers(t)
			const interval = 500 * time.Millisecond
			w.BotContainerPoll = interval
			if mode == "unsupported" {
				f.d.FailRequest("fetch_agents_request", "not available")
			}
			res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, nil))
			if err != nil {
				t.Fatal(err)
			}
			id := res.AgentID
			deadline := time.Now().Add(time.Second)
			for len(f.d.Requests("fetch_agents_request")) == 0 {
				if time.Now().After(deadline) {
					t.Fatal("never subscribed to turn updates")
				}
				time.Sleep(time.Millisecond)
			}
			if mode == "disconnect" {
				f.d.DropAll()
			}
			answer := "First"
			began := time.Now()
			f.d.Write(id, paseotest.Message("assistant_message", answer))
			f.d.MoveAgent(id, "idle")
			if mode == "continues" || mode == "coalesced" {
				time.Sleep(350 * time.Millisecond)
				f.d.MoveAgent(id, "running")
				if mode == "continues" {
					time.Sleep(350 * time.Millisecond)
				}
				answer = "Last"
				began = time.Now()
				f.d.Write(id, paseotest.Message("assistant_message", answer))
				f.d.MoveAgent(id, "idle")
			}
			for range 3 {
				f.d.MoveAgent(id, "idle")
			}
			select {
			case got := <-f.finished:
				d := time.Since(began)
				if got.Answer != answer || d < interval-10*time.Millisecond || mode == "push" && d > 850*time.Millisecond {
					t.Fatalf("after %v got %+v, want %q after stable idle", d, got, answer)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing completion")
			}
			f.d.MoveAgent(id, "idle")
			select {
			case extra := <-f.finished:
				t.Fatalf("duplicate %+v", extra)
			case <-time.After(interval + 50*time.Millisecond):
			}
		})
	}
}
