package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// BotTranscript is a snapshot of a single container turn, starting after any import.
// Replacing the snapshot bounds the stored transcript as well as each request.
type BotTranscript struct {
	AgentID string     `json:"agentId"`
	Epoch   string     `json:"epoch"`
	Entries botEntries `json:"entries"`
}

const (
	MaxBotTranscriptBytes   = 16 << 20
	MaxBotTranscriptEntries = 8192
)

// Stop decoding at the count limit even if millions of empty entries
// would fit inside the request's byte limit.
type botEntries []paseo.TimelineEntry

var ErrBotTranscriptLimit = errors.New("too many bot transcript entries")

func (entries *botEntries) UnmarshalJSON(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if tok, err := d.Token(); err != nil || tok != json.Delim('[') || *entries != nil {
		return errors.New("expected one array of entries")
	}
	*entries = botEntries{}
	for d.More() {
		if len(*entries) == MaxBotTranscriptEntries {
			return ErrBotTranscriptLimit
		}
		var e paseo.TimelineEntry
		if err := d.Decode(&e); err != nil {
			return err
		}
		*entries = append(*entries, e)
	}
	_, err := d.Token()
	return err
}

// PostBotTranscript uses the same binding as finish until collection. Neither route is
// available on the guest's agent socket.
func (m *Manager) PostBotTranscript(ctx context.Context, turnID, collect string, snapshot BotTranscript) error {
	r := m.get(turnID)
	if r == nil || r.st.BotID == "" {
		return ErrNoRun
	}
	if len(snapshot.Entries) > MaxBotTranscriptEntries {
		return ErrBotTranscriptLimit
	}
	return m.api.postBotTurn(ctx, turnID, checkpointAuth{Root: r.currentRoot(), Collect: collect}, r.st.Container, "transcript", snapshot, nil)
}
