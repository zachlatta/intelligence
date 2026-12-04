package capacity

import (
	"context"
	"encoding/json"
	"time"
)

// DiscoverEvery is how often Loop reads the host again (it runs commands: docker, nvidia-smi).
const DiscoverEvery = 5 * time.Minute

// checkEvery is how often Loop looks for a new stream.
const checkEvery = 5 * time.Second

// diskStep is how much free disk must change before it is news: the rest is churn.
const diskStep = 1 << 30

// Loop sends the host's capacity up its stream: once on each new stream, and again when it
// changes. What a server refuses (an older one does not know the frame) it does not send again on
// the same stream unless the capacity changes.
type Loop struct {
	Discover   func(ctx context.Context) Report
	Send       func(ctx context.Context, r Report) error
	Generation func() (uint64, bool) // the stream now, and whether there is one
	Logf       func(format string, args ...any)

	have       bool
	found      Report
	foundAt    time.Time
	sentGen    uint64
	sentKey    string
	sentFree   uint64
	sentAny    bool
	refusedKey string
}

// Run sends until ctx ends.
func (l *Loop) Run(ctx context.Context) {
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		l.step(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// step reads the host when it is due, and sends what the stream has not had.
func (l *Loop) step(ctx context.Context, now time.Time) {
	gen, ok := l.Generation()
	if !ok {
		return
	}
	if !l.have || now.Sub(l.foundAt) >= DiscoverEvery {
		l.found, l.foundAt, l.have = l.Discover(ctx), now, true
	}
	key := changeKey(l.found)
	if l.sentAny && gen == l.sentGen && key == l.sentKey && absDiff(l.found.DiskFree, l.sentFree) < diskStep {
		return // this stream has it
	}
	if gen == l.sentGen && key == l.refusedKey {
		return // this stream refused it
	}
	sctx, cancel := context.WithTimeout(ctx, time.Minute)
	err := l.Send(sctx, l.found)
	cancel()
	l.sentGen = gen
	if err != nil {
		l.sentAny, l.refusedKey = false, key
		if l.Logf != nil {
			l.Logf("capacity: %v", err)
		}
		return
	}
	l.sentAny, l.sentKey, l.sentFree, l.refusedKey = true, key, l.found.DiskFree, ""
}

// changeKey is what of a report counts as a change: all of it but free disk, which changes when
// it moves diskStep from what was sent.
func changeKey(r Report) string {
	r.DiskFree = 0
	b, _ := json.Marshal(r)
	return string(b)
}

func absDiff(a, b uint64) uint64 {
	if a > b {
		return a - b
	}
	return b - a
}
