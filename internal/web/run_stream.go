package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
)

// runStreamTail is how many of an agent's last transcript entries the run page's stream starts
// from: the page links to the whole transcript for what comes before.
const runStreamTail = 150

// transitionKinds are the run events that move a run along its workflow or between it and Zach:
// the run page shows them as dividers in its live chat, and the rest as quiet lines.
var transitionKinds = map[string]bool{
	"started": true, "submitted": true, "workspace": true, "next": true, "skip": true, "back": true,
	"done": true, "fail": true, "cancel": true, "ask": true, "reply": true, "signoff_approved": true, "approval_ended": true, "denied": true,
	"signoff_required": true, "stalled": true, "resume": true,
}

// runPageStream is GET /api/workflow-runs/{id}/stream: Server-Sent Events that keep the run page
// live, read through the signed-in account's read-only role. It sends, in order:
//
//   - run: the run's state (runStreamRun), first and whenever it changes;
//   - agents: its agents (runStreamAgents), first and whenever they change;
//   - run_event: each of its events (runStreamEvent), oldest first, rendered as the page shows them;
//   - blocks: each agent's transcript as rendered blocks (runStreamBlocks), starting from its last
//     runStreamTail entries, then its tail again whenever it changes;
//   - ready, once the above have been sent; then the same events as things change;
//   - done, a few seconds after the run finishes (once its last transcript lines are in), and the
//     stream ends.
//
// Every event that moves the stream on carries an id; a client that reconnects with it as
// Last-Event-ID is sent only what came after.
func (a *app) runPageStream(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !workflowIDRe.MatchString(id) {
			http.NotFound(w, r)
			return
		}
		cursor, err := parseStreamCursor(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		ctx := r.Context()
		// Subscribe before the first reads, so no change between a read and the wait is missed.
		runWake, stopRun := a.changes.Subscribe(fleet.WorkflowRunTopic(id))
		defer stopRun()
		row, found, err := readRunRow(ctx, v, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !found {
			http.NotFound(w, r)
			return
		}
		agentsWake, stopAgents := a.changes.Subscribe(fleet.AgentsTopic(row.Host))
		defer stopAgents()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		s := &runPageStreamer{a: a, v: v, w: w, flusher: flusher, ctx: ctx, id: id, cursor: cursor,
			hosts: map[string]string{}, subs: map[string]func(){}, dirty: map[string]bool{}, wake: make(chan struct{}, 1)}
		defer s.stopSubs()
		if err := s.snapshot(row); err != nil {
			s.fail(err)
			return
		}
		if err := s.send("ready", "", s.state); err != nil {
			return
		}

		grace := a.sseTerminalGrace
		if grace <= 0 {
			grace = defaultSSETerminalGrace
		}
		var graceTimer *time.Timer
		var graceCh <-chan time.Time
		startGrace := func() {
			if graceTimer == nil {
				graceTimer = time.NewTimer(grace)
				graceCh = graceTimer.C
			}
		}
		defer func() {
			if graceTimer != nil {
				graceTimer.Stop()
			}
		}()
		if row.FinishedAt != nil {
			if a.cfg.Now().Sub(*row.FinishedAt) >= grace {
				_ = s.send("done", s.cursor.encode(), s.state)
				return
			}
			startGrace()
		}
		interval := a.sseKeepalive
		if interval <= 0 {
			interval = defaultSSEInterval
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-graceCh:
				if err := s.flushAll(); err == nil {
					_ = s.send("done", s.cursor.encode(), s.state)
				}
				return
			case <-ticker.C:
				// a missed wake costs at most an interval, and nothing wakes for a host that went away
				if err := s.syncAgents(); err != nil {
					return
				}
				if err := s.flushAll(); err != nil {
					return
				}
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				flusher.Flush()
			case <-runWake:
				rr, ok, err := readRunRow(ctx, v, id)
				if err != nil || !ok {
					return
				}
				if err := s.update(rr); err != nil {
					return
				}
				if rr.FinishedAt != nil {
					startGrace()
				}
			case <-agentsWake:
				if err := s.syncAgents(); err != nil {
					return
				}
			case <-s.wake:
				if err := s.flushDirty(); err != nil {
					return
				}
			}
		}
	}
}

func readRunRow(ctx context.Context, v viewer, id string) (runRow, bool, error) {
	rows, err := v.pool.Query(ctx, runRowSelect+"WHERE r.id = $1", id)
	if err != nil {
		return runRow{}, false, err
	}
	list, err := pgx.CollectRows(rows, scanRunRow)
	if err != nil || len(list) == 0 {
		return runRow{}, false, err
	}
	return list[0], true, nil
}

// runPageStreamer is one open run page stream: what it has sent, and the transcripts it follows.
type runPageStreamer struct {
	a       *app
	v       viewer
	w       http.ResponseWriter
	flusher http.Flusher
	ctx     context.Context
	id      string
	cursor  *streamCursor // eventID, and per agent: epoch, its last block's first seq, last seq, and a signature of that block's entries

	row    runRow
	state  runStreamRun
	agents []runStreamAgent
	hosts  map[string]string // each agent's host
	note   string            // transcriptNote

	mu    sync.Mutex
	subs  map[string]func() // agent id -> stop following its transcript
	dirty map[string]bool   // agents whose transcripts changed since their last flush
	wake  chan struct{}
}

func (s *runPageStreamer) send(event, id string, payload any) error {
	return writeSSE(s.w, s.flusher, event, id, payload)
}

func (s *runPageStreamer) fail(err error) {
	if !errors.Is(err, context.Canceled) {
		log.Printf("run stream %s: %v", s.id, err)
	}
}

func runStreamState(r runRow) runStreamRun {
	st := runStreamRun{Status: r.Status, StatusLabel: r.StatusLabel(), Step: r.Step, CurrentActivity: r.CurrentActivity,
		Terminal: r.FinishedAt != nil || runTerminal(r.Status)}
	if r.Step >= 0 && r.Step < len(r.Steps) {
		st.StepTitle = r.Steps[r.Step].Title
	}
	return st
}

// snapshot sends the run, its agents, its events after the cursor and its transcripts.
func (s *runPageStreamer) snapshot(r runRow) error {
	s.row, s.state = r, runStreamState(r)
	if err := s.send("run", "", s.state); err != nil {
		return err
	}
	if err := s.syncAgents(); err != nil {
		return err
	}
	if err := s.flushEvents(); err != nil {
		return err
	}
	return s.flushAll()
}

// update sends what changed in the run: its state, its new events, and its agents (a new
// orchestrator or sub-agent starts with the run's own change).
func (s *runPageStreamer) update(r runRow) error {
	s.row = r
	if err := s.flushEvents(); err != nil {
		return err
	}
	if st := runStreamState(r); st != s.state {
		s.state = st
		if err := s.send("run", "", st); err != nil {
			return err
		}
	}
	return s.syncAgents()
}

func (s *runPageStreamer) flushEvents() error {
	events, err := readRunPageEvents(s.ctx, s.v.pool, s.id, s.cursor.eventID)
	if err != nil {
		return err
	}
	title := func(step *int) string {
		if step == nil || *step < 0 || *step >= len(s.row.Steps) {
			return ""
		}
		return s.row.Steps[*step].Title
	}
	for _, e := range events {
		if s.row.QueuedAtCreation && e.Kind == "started" {
			e.Kind = "submitted"
		}
		var html bytes.Buffer
		if err := workflowsTmpl.ExecuteTemplate(&html, "run-event-body", e); err != nil {
			return err
		}
		s.cursor.eventID = e.ID
		ev := runStreamEvent{ID: e.ID, Kind: e.Kind, Step: e.Step, ToStep: e.ToStep, StepTitle: title(e.Step), ToStepTitle: title(e.ToStep),
			At: e.At.UTC(), HTML: html.String(), Transition: transitionKinds[e.Kind]}
		if err := s.send("run_event", s.cursor.encode(), ev); err != nil {
			return err
		}
	}
	return nil
}

// syncAgents sends the run's agents when they changed, and follows each one's transcript.
func (s *runPageStreamer) syncAgents() error {
	rows, err := runAgents(s.ctx, s.v.pool, s.row)
	if err != nil {
		return err
	}
	agents := make([]runStreamAgent, 0, len(rows))
	for _, ag := range rows {
		role := "sub-agent"
		switch ag.ID {
		case s.row.Orchestrator:
			role = "orchestrator"
		case s.row.ProjectAgent:
			role = "project"
		default:
			if ag.Container && ag.Depth == 0 { // an earlier container's
				role = "orchestrator"
			}
		}
		agents = append(agents, runStreamAgent{ID: ag.ID, Title: ag.Title, Provider: ag.Provider, Model: ag.Model, Status: ag.Status,
			ParentID: ag.Parent, Depth: ag.Depth, Role: role, URL: ag.URL()})
		s.hosts[ag.ID] = ag.Host
	}
	note, err := transcriptNote(s.ctx, s.v.pool, s.row, rows)
	if err != nil {
		return err
	}
	if s.agents != nil && slices.Equal(agents, s.agents) && note == s.note {
		return nil
	}
	added := []string{}
	for _, ag := range agents {
		s.mu.Lock()
		_, known := s.subs[ag.ID]
		s.mu.Unlock()
		if !known {
			s.follow(ag.ID)
			added = append(added, ag.ID)
		}
	}
	s.agents, s.note = agents, note
	if err := s.send("agents", "", runStreamAgents{Agents: agents, Note: note}); err != nil {
		return err
	}
	for _, id := range added {
		if err := s.flushAgent(id); err != nil {
			return err
		}
	}
	return nil
}

// follow marks agent dirty, and wakes the stream, whenever its transcript changes.
func (s *runPageStreamer) follow(agent string) {
	ch, stop := s.a.changes.Subscribe(fleet.TranscriptTopic(s.hosts[agent], agent))
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-s.ctx.Done():
				return
			case <-ch:
				s.mu.Lock()
				s.dirty[agent] = true
				s.mu.Unlock()
				select {
				case s.wake <- struct{}{}:
				default:
				}
			}
		}
	}()
	s.mu.Lock()
	s.subs[agent] = func() { close(done); stop() }
	s.mu.Unlock()
}

func (s *runPageStreamer) stopSubs() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, stop := range s.subs {
		stop()
	}
}

func (s *runPageStreamer) flushDirty() error {
	s.mu.Lock()
	ids := make([]string, 0, len(s.dirty))
	for id := range s.dirty {
		ids = append(ids, id)
	}
	clear(s.dirty)
	s.mu.Unlock()
	slices.Sort(ids)
	for _, id := range ids {
		if err := s.flushAgent(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *runPageStreamer) flushAll() error {
	for _, ag := range s.agents {
		if err := s.flushAgent(ag.ID); err != nil {
			return err
		}
	}
	return nil
}

// flushAgent sends agent's blocks from the start of the last one it sent (its tail may have
// grown, a tool call finished, or more blocks followed), or, for a transcript it has not sent (or
// one the host replaced), from its last runStreamTail entries; nothing when the tail is unchanged.
func (s *runPageStreamer) flushAgent(agent string) error {
	out, pos, ok, err := agentStreamBlocks(s.ctx, s.a.cfg.Now(), s.v, s.hosts[agent], agent, s.cursor.agents[agent])
	if err != nil || pos == nil {
		return err
	}
	s.cursor.agents[agent] = pos
	if !ok {
		return nil
	}
	return s.send("blocks", s.cursor.encode(), out)
}

// agentStreamBlocks is what a stream sends next of agent's transcript on host, given cur, where
// it is (nil: nothing sent yet): its blocks from the start of the last one sent (its tail may have
// grown, a tool call finished, or more blocks followed), or, for a transcript not sent yet (or one
// the host replaced), from its last runStreamTail entries. It answers
// the stream's new position (nil: unchanged) and whether there is anything to send.
func agentStreamBlocks(ctx context.Context, now time.Time, v viewer, host, agent string, cur *agentStreamPos) (runStreamBlocks, *agentStreamPos, bool, error) {
	var none runStreamBlocks
	var epoch string
	err := v.pool.QueryRow(ctx, `SELECT epoch FROM transcripts WHERE host = $1 AND agent_id = $2`, host, agent).Scan(&epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, nil, false, nil
	}
	if err != nil {
		return none, nil, false, err
	}
	reset := cur == nil || cur.epoch != epoch
	from, truncated := 0, false
	if reset {
		// the first entry of the last runStreamTail, if there are more
		err := v.pool.QueryRow(ctx, `SELECT seq_start FROM transcript_entries WHERE host = $1 AND agent_id = $2
			ORDER BY seq_start DESC OFFSET $3 LIMIT 1`, host, agent, runStreamTail).Scan(&from)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			from = 0
		case err != nil:
			return none, nil, false, err
		default:
			from, truncated = from+1, true
		}
	} else {
		from = cur.seqStart
	}
	tr, err := v.reg.Transcript(ctx, host, agent, from)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, nil, false, nil
	}
	if err != nil {
		return none, nil, false, err
	}
	if tr.Epoch != epoch { // replaced between the reads: the next wake sends it
		return none, nil, false, nil
	}
	if truncated && len(tr.Entries) > 0 {
		from = tr.Entries[0].SeqStart
	}
	blocks := buildBlocks(tr.Entries)
	if len(blocks) == 0 {
		if reset {
			return none, &agentStreamPos{epoch: epoch}, false, nil
		}
		return none, nil, false, nil
	}
	tail := blocks[len(blocks)-1]
	lastEnd := tr.Entries[len(tr.Entries)-1].SeqEnd
	sig := blockSignature(tail)
	if !reset && len(blocks) == 1 && tail.Seq == cur.seqStart && lastEnd == cur.seqEnd && sig == cur.textLen {
		return none, nil, false, nil
	}
	base := "/hosts/" + host + "/agents/" + agent
	out := runStreamBlocks{AgentID: agent, Epoch: epoch, From: from, Reset: reset, Truncated: truncated, URL: base,
		Blocks: make([]runStreamBlock, 0, len(blocks))}
	data := blocksData{Base: base, Now: now}
	for _, b := range blocks {
		var html bytes.Buffer
		if err := blocksTmpl.ExecuteTemplate(&html, "block", pairOf{data, b}); err != nil {
			return none, nil, false, err
		}
		blk := runStreamBlock{Seq: b.Seq, Kind: b.Kind, HTML: html.String()}
		if at := b.Entries[0].At; !at.IsZero() {
			at = at.UTC()
			blk.At = &at
		}
		out.Blocks = append(out.Blocks, blk)
	}
	return out, &agentStreamPos{epoch: epoch, seqStart: tail.Seq, seqEnd: lastEnd, textLen: sig}, true, nil
}

// blockSignature tells a block's entries apart from the same seqs before they changed: a tool
// call that finished, or a message that grew. It is non-negative and fits the cursor's field.
func blockSignature(b block) int {
	h := fnv.New32a()
	for _, e := range b.Entries {
		_, _ = fmt.Fprintf(h, "%d:%d:%s:%d:%d;", e.SeqStart, e.SeqEnd, e.Status, len(e.Text), len(e.Item))
	}
	return int(h.Sum32() & 0x7fffffff)
}
