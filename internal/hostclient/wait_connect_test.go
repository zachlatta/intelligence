package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

func TestWatcherExecuteWaitsWhilePaseoConnecting(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	var dialReady atomic.Bool

	w := &Watcher{
		RetryEvery: 20 * time.Millisecond,
		Dial: func(ctx context.Context) (*paseo.Client, error) {
			if !dialReady.Load() {
				return nil, errors.New("paseo starting")
			}
			return paseo.Dial(ctx, paseo.Target{URL: d.URL(), Token: tok, ClientID: "test"})
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// Give Watcher.Run a moment to start its dial loop before Execute arrives.
	time.Sleep(30 * time.Millisecond)

	// Allow Paseo to connect 80ms later while Execute is already waiting.
	go func() {
		time.Sleep(80 * time.Millisecond)
		dialReady.Store(true)
	}()

	args, _ := json.Marshal(AgentArgs{AgentID: "a1", Text: "hello after reconnect", Behavior: Steer})
	cmd := Command{
		ID:        "cmd-1",
		Kind:      SendMessageKind,
		Args:      args,
		ExpiresAt: time.Now().Add(5 * time.Second),
	}
	if _, err := w.Execute(ctx, cmd); err != nil {
		t.Fatalf("Execute while Paseo connecting failed: %v", err)
	}
	if len(d.Requests("send_agent_message_request")) != 1 {
		t.Fatalf("expected 1 send_agent_message_request after reconnect, got %d", len(d.Requests("send_agent_message_request")))
	}
}
