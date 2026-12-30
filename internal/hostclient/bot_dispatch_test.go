package hostclient

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestStartTimingIncludesProgressWaitSeparately(t *testing.T) {
	t.Parallel()
	r := Runner{
		Report: func(context.Context, CommandUpdate) error { time.Sleep(20 * time.Millisecond); return nil },
		Exec: func(context.Context, Command) (CommandResult, error) {
			return CommandResult{BotStart: &BotStartTimes{TotalMs: 7}}, nil
		},
	}
	u := r.run(t.Context(), Command{Kind: BotTurnStartKind, received: time.Now().Add(-time.Second)})
	var out struct {
		BotStart struct{ TotalMs, ProgressMs, PickupMs int64 }
	}
	if err := json.Unmarshal(u.Result, &out); err != nil || out.BotStart.TotalMs != 7 || out.BotStart.ProgressMs < 20 || out.BotStart.PickupMs < 1000 {
		t.Fatalf("timing: %s (%v)", u.Result, err)
	}
}
