package hostclient

import (
	"context"
	"time"
)

// What the transcripts of a bot's turn (bot_transcript.go) and of a run (run_transcript.go) share on the host:
// each container's go one upload at a time, nothing waits for one, and the last one, as the container is
// removed, has a budget.

// uploads lets one upload go at a time.
type uploads chan struct{}

func newUploads() uploads { return make(uploads, 1) }

// start runs f by itself, unless an upload is going.
func (u uploads) start(f func()) {
	select {
	case u <- struct{}{}:
		go func() {
			defer func() { <-u }()
			f()
		}()
	default:
	}
}

// wait runs f after the upload that is going, or not at all once ctx is over.
func (u uploads) wait(ctx context.Context, f func()) {
	select {
	case <-ctx.Done():
	case u <- struct{}{}:
		defer func() { <-u }()
		f()
	}
}

// lastUpload is the time the last upload has, most at most: it leaves a removal most of its own.
func lastUpload(ctx context.Context, most time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		most = min(most, time.Until(deadline)/4)
	}
	return context.WithTimeout(ctx, most)
}
