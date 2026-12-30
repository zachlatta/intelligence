package hostclient

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

// The transcripts of V2 runs. A run's agents are in its container's own Paseo daemon, which no report of
// this host shows. WatchRunTranscripts reads each container's agents every RunTranscriptPoll, and
// sends the server the agents when they changed and what is new in their timelines (TranscriptSync, as for
// this host's own agents). Each container has its own pass, one at a time, and none of the run's own work
// waits for it: a transcript that cannot be read or sent is only tried again. LastRunTranscripts has the last
// words, as the container is about to stop.

// RunTranscripts is what a host with its runner on (runner.Manager) adds for its runs' transcripts.
type RunTranscripts interface {
	TranscriptRuns() []runner.RunContainerRef
	PostRunTranscript(ctx context.Context, ref runner.RunContainerRef, collect string, in runner.RunTranscript) (runner.RunTranscriptAnswer, error)
}

var _ RunTranscripts = (*runner.Manager)(nil)

func (w *Watcher) runTranscriptSender() RunTranscripts {
	s, _ := w.RunContainers.(RunTranscripts)
	return s
}

const (
	runTranscriptPass   = 30 * time.Second // the most one pass takes
	runTranscriptLast   = 5 * time.Second  // the most the last one holds a removal up
	runTranscriptDial   = 3 * time.Second  // connecting holds the run's lock
	runTranscriptWait   = 30 * time.Second // the longest between two tries while they fail
	runTranscriptKept   = time.Hour        // what was sent of a container last seen this long ago is forgotten
	unreadableAfter     = 3                // failed reads in a row before the server is told
	maxTranscriptItem   = 8 << 20          // an item over this is replaced by a note: a request has to hold it
	defaultRunTransPoll = 2 * time.Second
)

type runTranscript struct {
	ref  runner.RunContainerRef
	rc   RunContainers
	post RunTranscripts
	logf func(string, ...any)
	busy uploads
	seen time.Time                          // when the watcher last saw the container; the watcher's own
	cut  atomic.Pointer[context.CancelFunc] // ends the pass that is going
	last atomic.Bool                        // only the last pass is left

	// The rest belongs to who holds busy.
	sync    TranscriptSync
	sent    [32]byte        // the agents the server last took
	done    map[string]bool // agents the server keeps no more of
	collect string          // the removal's command, for the last pass
	unread  int             // failed reads in a row
	told    bool            // the server knows that the container cannot be read
	fails   int             // passes in a row that the container or the server failed
	next    time.Time       // not before then
	lastErr string
	sendErr error // the pass's first failure to reach the server, or its refusal of the container
	held    map[string]heldAgent
}

// heldAgent is an agent whose own timeline could not be read or stored: it alone waits before the next try.
type heldAgent struct {
	fails int
	next  time.Time
	now   bool // it failed in this pass
}

func newRunTranscript(ref runner.RunContainerRef, rc RunContainers, post RunTranscripts, logf func(string, ...any)) *runTranscript {
	t := &runTranscript{ref: ref, rc: rc, post: post, logf: logf, busy: newUploads(), done: map[string]bool{}, held: map[string]heldAgent{}}
	t.sync = TranscriptSync{Timeline: t.timeline, Send: t.send, NoPushes: true, MaxEntries: runner.MaxBotTranscriptEntries}
	return t
}

// WatchRunTranscripts copies the transcripts of this host's run containers until ctx is over.
func (w *Watcher) WatchRunTranscripts(ctx context.Context) {
	post := w.runTranscriptSender()
	if post == nil {
		return
	}
	every := cmp.Or(w.RunTranscriptPoll, defaultRunTransPoll)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		now := time.Now()
		for _, ref := range post.TranscriptRuns() {
			t := w.runTranscript(ref, post)
			t.seen = now
			t.busy.start(func() {
				ctx, cancel := context.WithTimeout(ctx, runTranscriptPass)
				defer cancel()
				t.cut.Store(&cancel)
				if !t.last.Load() && !time.Now().Before(t.next) {
					t.pass(ctx)
				}
			})
		}
		w.runTranscripts.Range(func(k, v any) bool {
			if t, ok := v.(*runTranscript); ok && !t.seen.IsZero() && now.Sub(t.seen) > runTranscriptKept {
				w.runTranscripts.Delete(k)
			}
			return true
		})
	}
}

func (w *Watcher) runTranscript(ref runner.RunContainerRef, post RunTranscripts) *runTranscript {
	if v, ok := w.runTranscripts.Load(ref); ok {
		if t, ok := v.(*runTranscript); ok {
			return t
		}
	}
	t := newRunTranscript(ref, w.RunContainers, post, w.log)
	if v, ok := w.runTranscripts.LoadOrStore(ref, t); ok { // the watcher and the last look may both come first
		if first, ok := v.(*runTranscript); ok {
			return first
		}
	}
	return t
}

// LastRunTranscripts sends what run's agents said last, as its container is about to stop
// (runner.HostConfig.BeforeRemove). command is the removal's: an ended run has no credential any more. The
// removal never waits longer than runTranscriptLast, nor hears of a failure.
func (w *Watcher) LastRunTranscripts(ctx context.Context, ref runner.RunContainerRef, command string) {
	post := w.runTranscriptSender()
	if post == nil {
		return
	}
	ctx, cancel := lastUpload(ctx, runTranscriptLast)
	defer cancel()
	t := w.runTranscript(ref, post)
	t.last.Store(true)
	if cut := t.cut.Load(); cut != nil {
		(*cut)() // a pass that waits for an absent server would take all the time
	}
	t.busy.wait(ctx, func() {
		t.collect = command
		t.pass(ctx)
		if t.lastErr != "" {
			t.logf("run %s: its last transcripts are not all saved: %s", ref.RunID, t.lastErr)
		}
	})
	w.runTranscripts.CompareAndDelete(ref, t)
}

// pass reads the container's agents once, and sends what is new. A failure is tried again, later each time.
func (t *runTranscript) pass(ctx context.Context) {
	t.sendErr = nil
	list, err := t.read(ctx)
	if err != nil {
		t.unread++
		if t.unread >= unreadableAfter && !t.told {
			if _, perr := t.report(ctx, runner.RunTranscript{Unreadable: true}); perr == nil {
				t.told = true
			}
		}
		t.failed(fmt.Errorf("reading its agents: %w", err))
		return
	}
	t.unread = 0
	if err := t.sendAgents(ctx, list); err != nil {
		t.failed(fmt.Errorf("sending its agents: %w", err))
		return
	}
	var agents []Agent
	for _, a := range list {
		// An archived agent's process has gone, and reading its timeline would start it again.
		if a.ArchivedAt.IsZero() && !t.done[a.ID] && (t.last.Load() || !time.Now().Before(t.held[a.ID].next)) {
			h := t.held[a.ID]
			h.now = false
			t.held[a.ID] = h
			agents = append(agents, Agent{ID: a.ID, Status: a.Status, UpdatedAt: a.UpdatedAt})
		}
	}
	slices.SortStableFunc(agents, func(a, b Agent) int { return b.UpdatedAt.Compare(a.UpdatedAt) }) // the time may run out
	if err = nil; len(agents) > 0 {
		err = t.sync.Sync(ctx, agents)
	}
	for _, a := range agents {
		if !t.held[a.ID].now {
			delete(t.held, a.ID)
		}
	}
	if t.sendErr != nil {
		t.failed(t.sendErr)
		return
	}
	t.fails, t.next = 0, time.Time{}
	if err != nil || len(t.held) == 0 { // what an agent is held for has been said, and is not over
		t.note(err)
	}
}

func (t *runTranscript) read(ctx context.Context) ([]paseo.Agent, error) {
	dctx, cancel := context.WithTimeout(ctx, runTranscriptDial)
	defer cancel()
	c, err := t.rc.Paseo(dctx, t.ref.RunID)
	if err != nil {
		return nil, err
	}
	lctx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	return c.AgentsWithArchived(lctx)
}

func (t *runTranscript) timeline(ctx context.Context, agent string, after *paseo.Cursor) (paseo.Timeline, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := t.rc.Paseo(ctx, t.ref.RunID)
	if err != nil {
		return paseo.Timeline{}, err
	}
	tl, err := c.Timeline(ctx, agent, after)
	if err != nil {
		t.hold(agent)
	}
	return tl, err
}

func retryAfter(fails int) time.Time {
	return time.Now().Add(min(defaultRunTransPoll<<min(fails, 10), runTranscriptWait))
}

func (t *runTranscript) hold(agent string) {
	h := t.held[agent]
	t.held[agent] = heldAgent{fails: h.fails + 1, next: retryAfter(h.fails), now: true}
}

func (t *runTranscript) failed(err error) {
	t.next = retryAfter(t.fails)
	t.fails++
	t.note(err)
}

// note logs an error once, not at each pass.
func (t *runTranscript) note(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if msg != "" && msg != t.lastErr && !errors.Is(err, context.Canceled) {
		t.logf("run %s: its transcripts: %s", t.ref.RunID, msg)
	}
	t.lastErr = msg
}

// report posts in. The last pass presents the removal's command; a run that has not ended (a start that is
// retried) still has its container's credential instead.
func (t *runTranscript) report(ctx context.Context, in runner.RunTranscript) (runner.RunTranscriptAnswer, error) {
	ans, err := t.post.PostRunTranscript(ctx, t.ref, t.collect, in)
	if t.collect != "" && refusedWith(err, http.StatusUnauthorized) {
		t.collect = ""
		ans, err = t.post.PostRunTranscript(ctx, t.ref, "", in)
	}
	return ans, err
}

func answered(err error) bool {
	var refusal *runner.APIError
	return errors.As(err, &refusal)
}

func refusedWith(err error, status int) bool {
	var refusal *runner.APIError
	return errors.As(err, &refusal) && refusal.Status == status
}

// sendAgents tells the server the container's agents, when they are not as it last heard. Its first answer
// also says where its copies of their transcripts end.
func (t *runTranscript) sendAgents(ctx context.Context, list []paseo.Agent) error {
	slices.SortStableFunc(list, func(a, b paseo.Agent) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	in := runner.RunTranscript{Agents: []runner.RunTranscriptAgent{}}
	for i, a := range list {
		if i == runner.MaxRunTranscriptAgents {
			in.Omitted = len(list) - i
			break
		}
		status := a.Status
		if !a.ArchivedAt.IsZero() {
			status = "closed"
		}
		in.Agents = append(in.Agents, runner.RunTranscriptAgent{ID: a.ID, Parent: a.ParentAgentID(), Title: a.Title, Provider: a.Provider,
			Model: a.ModelName(), Thinking: a.Thinking(), Status: status, CreatedAt: a.CreatedAt})
	}
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	if (len(in.Agents) == 0 || sum == t.sent && t.sync.cursors != nil) && !t.told {
		return nil
	}
	ans, err := t.report(ctx, in)
	if err != nil {
		return err
	}
	for _, id := range ans.Refused {
		if !t.done[id] {
			t.logf("run %s: the server does not take agent %q as this container's", t.ref.RunID, id)
		}
		t.done[id] = true
	}
	t.sent, t.told = sum, false
	if t.sync.cursors == nil {
		cursors := ans.Cursors
		t.sync.Cursors = func(context.Context) (map[string]TranscriptCursor, error) {
			if cursors == nil {
				cursors = map[string]TranscriptCursor{}
			}
			return cursors, nil
		}
	}
	return nil
}

// send answers nil also for what the server will not have: trying it again would change nothing.
func (t *runTranscript) send(ctx context.Context, b TranscriptBatch) error {
	if len(b.Entries) == 0 || t.done[b.AgentID] {
		return nil
	}
	s := runner.BotTranscript{AgentID: b.AgentID, Epoch: b.Epoch}
	for _, e := range b.Entries {
		s.Entries = append(s.Entries, paseo.TimelineEntry{SeqStart: e.SeqStart, SeqEnd: e.SeqEnd, TurnID: e.TurnID, Provider: e.Provider,
			Timestamp: e.At, Item: sendable(e.Item)})
	}
	ans, err := t.report(ctx, runner.RunTranscript{Transcript: &s, Append: !b.Replace})
	switch {
	case refusedWith(err, http.StatusForbidden) || refusedWith(err, http.StatusBadRequest):
		t.logf("run %s: the server does not take the transcript of agent %q: %v", t.ref.RunID, b.AgentID, err)
		t.done[b.AgentID] = true
	case answered(err) && !refusedWith(err, http.StatusUnauthorized) && !refusedWith(err, http.StatusConflict):
		t.hold(b.AgentID) // the server is there: this batch is the trouble
		return err
	case err != nil:
		if t.sendErr == nil {
			t.sendErr = err
		}
		return err
	case ans.Resend:
		return ErrResend
	case ans.Limit != "":
		t.logf("run %s: the transcript of agent %q reached the limit (%s): the server keeps what it has", t.ref.RunID, b.AgentID, ans.Limit)
		t.done[b.AgentID] = true
	}
	return nil
}

// sendable is item, or a note in its place when no request could hold it.
func sendable(item json.RawMessage) json.RawMessage {
	if len(item) <= maxTranscriptItem {
		return item
	}
	why := fmt.Sprintf("(Not saved: this entry has %d MB, more than Intelligence keeps of one.)", len(item)>>20)
	var it struct{ Type, Name, Status string }
	_ = json.Unmarshal(item, &it)
	out := map[string]any{"type": cmp.Or(it.Type, "unknown"), "text": why}
	if it.Type == "tool_call" {
		out = map[string]any{"type": it.Type, "name": it.Name, "status": it.Status, "detail": map[string]any{"type": "plain_text", "text": why}}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return json.RawMessage(`{"type":"unknown"}`)
	}
	return b
}
