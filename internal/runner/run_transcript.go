package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"
)

// A V2 run's transcripts: its host reads the agents of the run's container and their timelines, and
// posts what is new (POST /api/v2/runs/{id}/container/transcript). hostclient has the watcher, and
// fleet the server's side; a bot turn's are BotTranscript, which carries the entries here too.

// What the server keeps of a run's transcripts: each agent's within the limits of a bot turn's
// (MaxBotTranscriptEntries, MaxBotTranscriptBytes), and all of the run's agents within these.
const (
	MaxRunTranscriptBytes  = 64 << 20
	MaxRunTranscriptAgents = maxRunAgents
)

// TranscriptCursor is where the server's copy of an agent's transcript ends.
type TranscriptCursor struct {
	Epoch        string `json:"epoch"`
	LastSeqStart int    `json:"lastSeqStart"`
	LastSeqEnd   int    `json:"lastSeqEnd"`
}

// RunTranscriptAgent is an agent of a run's container, as its Paseo daemon has it.
type RunTranscriptAgent struct {
	ID        string    `json:"id"`
	Parent    string    `json:"parent,omitempty"`
	Title     string    `json:"title,omitempty"`
	Provider  string    `json:"provider,omitempty"`
	Model     string    `json:"model,omitempty"`
	Thinking  string    `json:"thinking,omitempty"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt,omitzero"`
}

// RunTranscript is one report: the container's agents, that it cannot be read, or what is new in
// one agent's timeline (Append: after what the server has; otherwise in place of it).
type RunTranscript struct {
	ContainerID string               `json:"containerId"`
	Generation  int                  `json:"generation"`
	Agents      []RunTranscriptAgent `json:"agents,omitempty"`
	Omitted     int                  `json:"omitted,omitempty"` // agents past MaxRunTranscriptAgents, which Agents lacks
	Unreadable  bool                 `json:"unreadable,omitempty"`
	Transcript  *BotTranscript       `json:"transcript,omitempty"`
	Append      bool                 `json:"append,omitempty"`
}

// RunTranscriptAnswer is the server's: to agents, where its copy of each one's transcript ends and
// which it refuses (they are not this container's); to a transcript, Resend when it cannot place an
// append, and Limit when it keeps no more of the agent's ("agent" or "run", whose limit it is).
type RunTranscriptAnswer struct {
	Cursors map[string]TranscriptCursor `json:"cursors,omitempty"`
	Refused []string                    `json:"refused,omitempty"`
	Resend  bool                        `json:"resend,omitempty"`
	Limit   string                      `json:"limit,omitempty"`
}

// RunContainerRef is a run's container on this host.
type RunContainerRef struct {
	RunID      string
	Generation int
}

// saysThings is whether r is a workflow run's container, past its start, with agents to read.
func (r *run) saysThings() bool { return r.st.BotID == "" && r.st.Paseo && r.ready.Load() }

// TranscriptRuns are the runs' containers here whose Paseo daemon can be read, bot turns' left out.
func (m *Manager) TranscriptRuns() []RunContainerRef {
	m.mu.Lock()
	runs := make([]*run, 0, len(m.runs))
	for _, r := range m.runs {
		runs = append(runs, r)
	}
	m.mu.Unlock()
	var out []RunContainerRef
	for _, r := range runs {
		if !r.saysThings() || r.removed.Load() || !r.mu.TryLock() { // locked at a checkpoint: the next look has it
			continue
		}
		out = append(out, RunContainerRef{r.st.RunID, r.st.Generation})
		r.mu.Unlock()
	}
	return out
}

// PostRunTranscript sends in for run's container of generation, with the container's run credential or,
// once the run has ended, collect, the command that removes it. The guest's agent socket does not
// forward this route.
func (m *Manager) PostRunTranscript(ctx context.Context, ref RunContainerRef, collect string, in RunTranscript) (RunTranscriptAnswer, error) {
	var out RunTranscriptAnswer
	r := m.get(ref.RunID)
	if r == nil || r.st.BotID != "" || r.st.Generation != ref.Generation {
		return out, ErrNoRun
	}
	in.ContainerID, in.Generation = r.st.Container, r.st.Generation
	b, err := encodeTranscript(in)
	if err != nil {
		return out, err
	}
	name, val := checkpointAuth{Root: r.currentRoot(), Collect: collect}.header()
	return out, m.api.postAs(ctx, "/api/v2/runs/"+ref.RunID+"/container/transcript", name, val, encoded(b), &out)
}

// encodeTranscript is v as JSON without escaping HTML, which can take an item to six times its size.
func encodeTranscript(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	if buf.Len() > MaxBotTranscriptBytes {
		return nil, errors.New("transcript too large for one request")
	}
	return buf.Bytes(), nil
}
