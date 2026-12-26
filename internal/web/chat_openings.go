package web

import (
	"log"
	"math"
	"net/http"

	"github.com/zachlatta/intelligence/internal/timing"
)

// The words an opening of a chat is told in (ts/bots_next/openings.ts); any other is refused.
var (
	chatOpened   = map[string]bool{"load": true, "switch": true}
	chatSources  = map[string]bool{"memory": true, "saved": true, "stream": true}
	chatOutcomes = map[string]bool{"ready": true, "left": true, "hidden": true, "failed": true}
)

// botChatOpeningReport is how long one opening of a bot's chat took. It says nothing of which chat
// it was, or of what is in it. ReportID is random and the same each time a report is sent, so one
// that comes twice is stored once; an older page sends none.
type botChatOpeningReport struct {
	ReportID string   `json:"reportId,omitempty"`
	Opened   string   `json:"opened"`
	Source   string   `json:"source"`
	Outcome  string   `json:"outcome"`
	ShownMS  *float64 `json:"shownMs,omitempty"`
	ReadyMS  *float64 `json:"readyMs,omitempty"`
	EndedMS  *float64 `json:"endedMs,omitempty"`
}

// recordBotChatOpening stores how long a chat took to open (POST /api/bot-chat-openings).
func (a *app) recordBotChatOpening(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var o botChatOpeningReport
		if !decode(w, r, &o) {
			return
		}
		if !chatOpened[o.Opened] || !chatSources[o.Source] || !chatOutcomes[o.Outcome] {
			http.Error(w, "opened must be load or switch, source memory, saved or stream, and outcome ready, left, hidden or failed", http.StatusBadRequest)
			return
		}
		if o.ReportID != "" && !botIDRe.MatchString(o.ReportID) {
			http.Error(w, "reportId must be a random UUID", http.StatusBadRequest)
			return
		}
		ready := o.Outcome == "ready"
		if (o.ReadyMS != nil) != ready || (o.EndedMS != nil) == ready || (ready && o.ShownMS == nil) {
			http.Error(w, "a ready opening has shownMs and readyMs; any other has endedMs, and shownMs if it showed messages", http.StatusBadRequest)
			return
		}
		for _, m := range []*float64{o.ShownMS, o.ReadyMS, o.EndedMS} {
			if m == nil {
				continue
			}
			if math.IsNaN(*m) || *m < 0 {
				http.Error(w, "timings must be milliseconds, 0 or more", http.StatusBadRequest)
				return
			}
			*m = min(*m, maxPageLoadMS)
		}
		if err := timing.RecordChatOpening(r.Context(), a.cfg.DB, timing.ChatOpening{At: a.cfg.Now(), AccountID: v.acct.ID, Client: timingClient(r), ReportID: o.ReportID,
			Opened: o.Opened, Source: o.Source, Outcome: o.Outcome, ShownMS: o.ShownMS, ReadyMS: o.ReadyMS, EndedMS: o.EndedMS}); err != nil {
			log.Print(err)
			http.Error(w, "could not record the opening", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
