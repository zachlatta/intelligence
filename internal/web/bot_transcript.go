package web

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
)

func (a *app) botTurnTranscript(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		box := r.Header.Get(runner.ContainerHeader)
		turn, collect, token := r.PathValue("id"), r.Header.Get(runner.CollectCommandHeader), r.Header.Get(runTokenHeader)
		if box == "" || !uuidPattern.MatchString(turn) || (token == "") == (collect == "") || collect != "" && !uuidPattern.MatchString(collect) {
			workflowMessage(w, 403, "requires a container turn")
			return
		}
		// The end revokes the token. Only a host executing the turn's own
		// collection command may supply the last snapshot then (checked in the write).
		if collect == "" {
			if _, err := a.runCreds.Authenticate(r.Context(), token, runcreds.Binding{Host: host, ContainerID: box, Owner: runcreds.Owner{BotTurnID: turn}}); err != nil {
				runCredentialError(w, err)
				return
			}
		}
		var s runner.BotTranscript
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, runner.MaxBotTranscriptBytes))
		d.DisallowUnknownFields()
		if err := d.Decode(&s); err != nil {
			var large *http.MaxBytesError
			if errors.As(err, &large) || errors.Is(err, runner.ErrBotTranscriptLimit) {
				workflowMessage(w, 413, "transcript too large")
				return
			}
			workflowMessage(w, 400, "invalid transcript")
			return
		}
		if d.Decode(new(json.RawMessage)) != io.EOF || s.Epoch == "" || len(s.Epoch) > 256 || len(s.Entries) == 0 {
			workflowMessage(w, 400, "invalid snapshot")
			return
		}
		last := -1
		for _, e := range s.Entries {
			var item struct{ Type string }
			if e.SeqStart <= last || e.SeqEnd < e.SeqStart || e.SeqEnd > math.MaxInt32 ||
				json.Unmarshal(e.Item, &item) != nil || item.Type == "" {
				workflowMessage(w, 400, "invalid entry")
				return
			}
			last = e.SeqStart
		}
		err := a.reg.StoreBotTranscript(r.Context(), acct.ID, host, turn, box, collect, s, a.cfg.Now())
		if errors.Is(err, fleet.ErrUnknownAgent) {
			workflowMessage(w, 403, "not this turn's agent")
			return
		}
		if err != nil {
			log.Printf("bot turn %s: storing its transcript: %v", turn, err)
			workflowMessage(w, 500, "could not store transcript")
			return
		}
		writeJSON(w, map[string]any{})
	}
}
