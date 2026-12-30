package hostclient

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

func TestContainerCompletion(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"push", "continues", "disconnect", "unsupported", "coalesced", "background", "wake"} {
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
			for len(f.d.Requests("fetch_agents_request")) == 0 || len(f.d.Requests("fetch_agent_request")) == 0 {
				if time.Now().After(deadline) {
					t.Fatal("never subscribed and inspected the running agent")
				}
				time.Sleep(time.Millisecond)
			}
			if mode == "disconnect" {
				f.d.DropAll()
			}
			if mode == "background" || mode == "wake" {
				agents := f.d.Agents()
				for _, a := range agents {
					if a["id"] == id {
						a["waitingOn"] = 1
					}
				}
				f.d.SetAgents(agents...)
			}
			answer := "First"
			began := time.Now()
			f.d.Write(id, paseotest.Message("assistant_message", answer))
			f.d.MoveAgent(id, "idle")
			if mode == "continues" || mode == "coalesced" || mode == "wake" {
				time.Sleep(350 * time.Millisecond)
				f.d.MoveAgent(id, "running")
				if mode == "continues" || mode == "wake" {
					time.Sleep(350 * time.Millisecond)
				}
				answer = "Last"
				began = time.Now()
				f.d.Write(id, paseotest.Message("assistant_message", answer))
				f.d.MoveAgent(id, "idle")
			}
			// Repeat the same snapshot. MoveAgent advances updatedAt, which
			// correctly starts another quiet interval if a poll intervenes.
			for _, a := range f.d.Agents() {
				if a["id"] == id {
					for range 3 {
						f.d.Push("agent_update", map[string]any{"kind": "upsert", "agent": a})
					}
				}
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

// Once the subscription has gone, a whole continuation can fit between
// consecutive idle polls. Only updatedAt distinguishes them.
func TestContainerPollOnlyCompletion(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"unchanged", "continued"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f, w := newSessionContainers(t)
			const interval = 400 * time.Millisecond
			w.BotContainerPoll = interval
			res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, nil))
			if err != nil {
				t.Fatal(err)
			}
			id := res.AgentID
			inspections := func() int { return len(f.d.Requests("fetch_agent_request")) }
			waitFor := func(n int) {
				t.Helper()
				for deadline := time.Now().Add(3 * time.Second); inspections() < n; {
					if time.Now().After(deadline) {
						t.Fatalf("missing inspection %d", n)
					}
					time.Sleep(time.Millisecond)
				}
			}
			waitFor(1)
			f.d.DropAll()
			want := "First"
			f.d.Write(id, paseotest.Message("assistant_message", want))
			f.d.MoveAgent(id, "idle")
			waitFor(inspections() + 1)
			firstIdle := inspections()
			wantPolls := 2 // confirmation and final check after timeline
			if mode == "continued" {
				time.Sleep(interval / 3)
				f.d.MoveAgent(id, "running")
				want = "Last"
				f.d.Write(id, paseotest.Message("assistant_message", want))
				f.d.MoveAgent(id, "idle")
				wantPolls++
			}
			select {
			case got := <-f.finished:
				if n := inspections() - firstIdle; got.Answer != want || n != wantPolls {
					t.Fatalf("got %q after %d further inspections, want %q after %d", got.Answer, n, want, wantPolls)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no answer after stream loss")
			}
		})
	}
}
