package hostclient

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

type botTranscriptSender interface {
	PostBotTranscript(context.Context, string, string, runner.BotTranscript) error
}

// One upload at a time. The watcher never waits for a read or an upload.
// Collection also runs for cancellations and time limits, which bypass finish.
type botTranscript struct {
	turn     string
	assigned string // start result, authoritative until finish
	post     botTranscriptSender
	busy     chan struct{}
	digest   [32]byte // last acknowledged snapshot, protected by busy

	mu     sync.Mutex
	agent  string
	from   *paseo.Cursor
	final  *paseo.Timeline
	expiry *time.Timer
}

func (w *Watcher) trackBotTranscript(turn, agent string, s *botSessionWatch, bc BotContainers) *botTranscript {
	sender, ok := bc.(botTranscriptSender)
	if !ok {
		return nil
	}
	tr := &botTranscript{turn: turn, assigned: agent, agent: agent, post: sender, busy: make(chan struct{}, 1)}
	if s != nil {
		tr.from = s.from
	}
	tr.expiry = time.AfterFunc(botContainerWatch, func() { w.botTranscripts.CompareAndDelete(turn, tr) })
	w.botTranscripts.Store(turn, tr)
	return tr
}

func (tr *botTranscript) replaced(agent string) {
	if tr == nil {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.agent, tr.from = agent, nil
}

func (tr *botTranscript) poll(c *paseo.Client) {
	if tr == nil {
		return
	}
	select {
	case tr.busy <- struct{}{}:
		go func() {
			defer func() { <-tr.busy }()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			tr.send(ctx, c, "")
		}()
	default:
	}
}

// ended reuses the exact timeline from which the answer was read. If it is
// refused (e.g. finish overtook the start result), collection tries again.
func (w *Watcher) ended(tr *botTranscript, tl paseo.Timeline) {
	if tr == nil || len(tl.Entries) == 0 || len(tl.Entries) > runner.MaxBotTranscriptEntries {
		return
	}
	tr.mu.Lock()
	tr.final = &tl
	tr.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		w.flushBotTranscript(ctx, tr, nil, "")
	}()
}

func (w *Watcher) flushBotTranscript(ctx context.Context, tr *botTranscript, c *paseo.Client, collect string) {
	select {
	case <-ctx.Done():
		return
	case tr.busy <- struct{}{}:
		defer func() { <-tr.busy }()
	}
	if tr.send(ctx, c, collect) {
		tr.expiry.Stop()
		w.botTranscripts.CompareAndDelete(tr.turn, tr)
	}
}

func (w *Watcher) collectBotTranscript(ctx context.Context, turn, command string, rc RunContainers) {
	v, ok := w.botTranscripts.LoadAndDelete(turn)
	if !ok {
		return
	}
	tr := v.(*botTranscript)
	tr.expiry.Stop()
	budget := 3 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/4) // leave time for session collection and removal
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	tr.mu.Lock()
	cached := tr.final != nil
	tr.mu.Unlock()
	var c *paseo.Client
	if !cached {
		c, _ = rc.Paseo(ctx, turn)
	}
	w.flushBotTranscript(ctx, tr, c, command)
}

func (tr *botTranscript) send(ctx context.Context, c *paseo.Client, collect string) bool {
	tr.mu.Lock()
	id, from, final := tr.agent, tr.from, tr.final
	tr.mu.Unlock()
	var tl paseo.Timeline
	if final != nil {
		tl = *final
	} else {
		if c == nil {
			return false
		}
		if collect != "" {
			// A timeline read starts a closed agent again.
			ag, err := c.InspectAgent(ctx, id)
			if err != nil || ag == nil || ag.Status == "closed" {
				return false
			}
		}
		s := botSessionWatch{from: from}
		var err error
		var asked bool
		tl, asked, err = s.timeline(ctx, c, id)
		if err != nil || !asked {
			return false
		}
	}
	if len(tl.Entries) == 0 || len(tl.Entries) > runner.MaxBotTranscriptEntries {
		return false
	}
	// A failed import can hand off to another Paseo agent in the same
	// container. Only finish changes the server's binding. A cancellation
	// skips finish, so collection may still need the original binding.
	replaced := id != tr.assigned
	snapshot := runner.BotTranscript{AgentID: tr.assigned, Epoch: tl.Epoch, Entries: tl.Entries}
	if collect != "" {
		snapshot.AgentID = id
	}
	h := sha256.New()
	if json.NewEncoder(h).Encode(snapshot) != nil {
		return false
	}
	sum := [32]byte(h.Sum(nil))
	if sum == tr.digest {
		return !replaced || collect != ""
	}
	err := tr.post.PostBotTranscript(ctx, tr.turn, collect, snapshot)
	var refusal *runner.APIError
	if collect != "" && replaced && errors.As(err, &refusal) && refusal.Status == 403 {
		snapshot.AgentID = tr.assigned
		err = tr.post.PostBotTranscript(ctx, tr.turn, collect, snapshot)
	}
	if err != nil {
		if collect != "" {
			log.Printf("bot turn %s: its transcript is not saved: %v", tr.turn, err)
		}
		return false
	}
	tr.digest = sum
	return !replaced || collect != ""
}
