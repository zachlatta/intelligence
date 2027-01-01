package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runner"
)

// storeRunTranscript is POST /api/v2/runs/{id}/container/transcript (runner.RunTranscript): what the run's
// host read in the run's container, its agents or what is new in one's timeline. It takes the container's run
// credential, or, once the run has ended, the command that removes the container
// (runner.CollectCommandHeader); fleet.StoreRunTranscript checks that the container is the run's now. It
// answers runner.RunTranscriptAnswer.
func (a *app) storeRunTranscript(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		runID := r.PathValue("id")
		var in runner.RunTranscript
		if !decodeTranscript(w, r, &in, func() *runner.BotTranscript { return in.Transcript }) {
			return
		}
		if !uuidPattern.MatchString(runID) || !validContainerID(in.ContainerID) || in.Generation < 0 || len(in.Agents) > runner.MaxRunTranscriptAgents ||
			in.Transcript != nil && (len(in.Agents) > 0 || in.Unreadable) {
			workflowMessage(w, http.StatusBadRequest, "want a containerId, a generation, and either at most 500 agents or one transcript")
			return
		}
		collect := ""
		if collecting(r) {
			if collect = strings.TrimSpace(r.Header.Get(collectCommandHeader)); !uuidPattern.MatchString(collect) {
				workflowMessage(w, http.StatusUnauthorized, errNoCollect.Error())
				return
			}
		} else if _, ok := a.runRoot(w, r, host, runID, in.ContainerID); !ok {
			return
		}
		ans, err := a.reg.StoreRunTranscript(r.Context(), acct.ID, host, runID, collect, in, a.now())
		switch {
		case errors.Is(err, fleet.ErrNotRunContainer) && collect != "":
			workflowMessage(w, http.StatusUnauthorized, errNoCollect.Error())
		case errors.Is(err, fleet.ErrNotRunContainer):
			workflowMessage(w, http.StatusConflict, err.Error())
		case errors.Is(err, fleet.ErrUnknownAgent):
			workflowMessage(w, http.StatusForbidden, "not an agent of this container")
		case err != nil:
			log.Printf("run %s: storing its transcripts: %v", runID, err)
			workflowMessage(w, http.StatusInternalServerError, "could not store transcript")
		default:
			writeJSON(w, ans)
		}
	}
}

// transcriptNote is what a V2 run's page says of its agents' messages beside showing them: why none are
// there, or what is missing from them. "" for a V1 run, and when nothing is known to be missing. agents are the
// run's.
func transcriptNote(ctx context.Context, p *pgxpool.Pool, run runRow, agents []agentRow) (string, error) {
	var can, online, gone bool
	var phase string
	var unread *time.Time
	var omitted int
	err := p.QueryRow(ctx, `SELECT h.run_transcripts_since IS NOT NULL AND (r.finished_at IS NULL OR r.finished_at >= h.run_transcripts_since),
			coalesce((SELECT hs.online FROM host_status hs WHERE hs.name = r.host), false),
			coalesce(rc.status, ''), coalesce((rc.state ->> 'daemon_gone')::boolean, false), (rc.state ->> 'transcripts_unread_since')::timestamptz,
			coalesce((rc.state ->> 'transcripts_omitted')::int, 0)
		FROM workflow_runs r LEFT JOIN hosts h ON h.name = r.host LEFT JOIN containers rc ON rc.run_id = r.id AND rc.current AND rc.host = r.host
		WHERE r.id = $1::uuid AND r.runtime = 'container'`, run.ID).Scan(&can, &online, &phase, &gone, &unread, &omitted)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil // a V1 run
	}
	if err != nil {
		return "", err
	}
	var notes []string
	ended := run.FinishedAt != nil
	missing := "" // what keeps new messages from coming
	switch {
	case ended || phase == "" || phase == "removed":
	case !can:
		missing = fmt.Sprintf("The Intelligence client on %s is too old to send the messages of agents in containers. They show here once it has updated.", run.Host)
	case !online:
		missing = fmt.Sprintf("%s is not connected just now, so its agents' messages cannot be read. They show here once it is back.", run.Host)
	case unread != nil || gone:
		missing = "The agents' messages cannot be read from the run's container just now. Intelligence keeps trying, and they show here once it can."
	}
	said := false // something of them is there
	var cut []string
	for _, a := range agents {
		said = said || a.Entries > 0
		switch who := cmp.Or(a.Title, a.ID); a.Limit {
		case "agent":
			notes = append(notes, fmt.Sprintf("The transcript of %s reached the most that is kept of one agent (%d entries or %d MB): what it did after that is not saved.",
				who, runner.MaxBotTranscriptEntries, runner.MaxBotTranscriptBytes>>20))
		case "run":
			cut = append(cut, who)
		}
	}
	if len(cut) > 0 {
		notes = append(notes, fmt.Sprintf("The run's transcripts reached the most that is kept of one run (%d MB): what these agents did after that is not saved: %s.",
			runner.MaxRunTranscriptBytes>>20, strings.Join(cut, ", ")))
	}
	if omitted > 0 {
		notes = append(notes, fmt.Sprintf("The run has %s more than the %d whose messages are kept.", plural(omitted, "agent"), runner.MaxRunTranscriptAgents))
	}
	switch {
	case missing != "":
		notes = append([]string{missing}, notes...)
	case !ended || said || len(cut) > 0: // it is all there, or its agents have yet to speak
	case phase == "" || run.Orchestrator == "" && run.ProjectAgent == "": // no agent ran
	case !can:
		notes = append(notes, fmt.Sprintf("Nothing to show: this run ended before %s sent Intelligence the messages of agents in containers, so none were saved.", run.Host))
	case unread != nil || gone:
		notes = append(notes, "Nothing to show: the agents' messages could not be read from the run's container before it was removed.")
	default:
		notes = append(notes, "Nothing to show: no messages of its agents were saved before the run's container was removed.")
	}
	return strings.Join(notes, " "), nil
}

// orchestratorURL is the transcript page of run's orchestrator, "" while the server does not know that agent.
func orchestratorURL(run runRow, agents []agentRow) string {
	for _, a := range agents {
		if a.ID == run.Orchestrator && a.ID != "" {
			return a.URL()
		}
	}
	return ""
}
