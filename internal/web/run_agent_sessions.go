package web

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// maxReportedAgents bounds the agents one agent-sessions report carries (as a move's runner
// report is bounded).
const maxReportedAgents = 500

var (
	providerNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	sessionUUIDRE  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

var errSessionsContainer = errors.New("the report is not from the run's container and generation: report its phase first")

// reportRunAgentSessions is POST /api/v2/runs/{id}/container/agent-sessions {"container_id",
// "generation", "agents": [{"id", "parent", "provider", "session_id"}]}: the sessions the agents
// of the run's own Paseo daemon hold, as the run's host read them (README, Agent API gateway,
// Which agent made a call). The run must be a container run placed on the calling host, and the
// report from the container and generation it runs (409 otherwise). Each agent with a UUID
// session becomes or refreshes a run_agent_sessions row (first and last seen, and the role the
// run gave the agent when first seen); one with no session yet, or any other value, is left out.
// It answers {"run_id", "recorded"}. The daemon is inside the container, so what it says is the
// guest's account of its agents: the views built on it say so (guest_reported).
func (a *app) reportRunAgentSessions(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Generation  int    `json:"generation"`
			Agents      []struct {
				ID        string `json:"id"`
				Parent    string `json:"parent"`
				Provider  string `json:"provider"`
				SessionID string `json:"session_id"`
			} `json:"agents"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if !validContainerID(in.ContainerID) || in.Generation < 0 || len(in.Agents) > maxReportedAgents {
			workflowMessage(w, http.StatusBadRequest, "want a container_id, a generation and at most 500 agents")
			return
		}
		var ids, parents, providers, sessions []string
		seen := map[[3]string]bool{} // one row per (agent, provider, session): the upsert touches each once
		for _, ag := range in.Agents {
			if ag.ID == "" || len(ag.ID) > 200 || len(ag.Parent) > 200 || !providerNameRE.MatchString(ag.Provider) {
				workflowMessage(w, http.StatusBadRequest, "each agent wants an id and a parent of at most 200 bytes and a provider name")
				return
			}
			s := strings.ToLower(strings.TrimSpace(ag.SessionID))
			if !sessionUUIDRE.MatchString(s) {
				continue // no session yet, or not one a client sends: nothing to match on
			}
			k := [3]string{ag.ID, ag.Provider, s}
			if seen[k] {
				continue
			}
			seen[k] = true
			ids, parents, providers, sessions = append(ids, ag.ID), append(parents, ag.Parent), append(providers, ag.Provider), append(sessions, s)
		}
		runID := r.PathValue("id")
		now := a.now()
		recorded := 0
		err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			if err := placedContainerRun(r.Context(), tx, acct.ID, runID, host); err != nil {
				return err
			}
			var gen int
			var container string
			err := tx.QueryRow(r.Context(), `SELECT generation, container_id FROM containers WHERE run_id = $1 AND current`, runID).Scan(&gen, &container)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				return errSessionsContainer
			case err != nil:
				return err
			case in.Generation < gen:
				return runcreds.ErrStaleGeneration
			case in.Generation != gen || in.ContainerID != container:
				return errSessionsContainer
			}
			if len(ids) == 0 {
				return nil
			}
			tag, err := tx.Exec(r.Context(), `INSERT INTO run_agent_sessions (run_id, account_id, provider, session_id, agent_id, parent_id, host,
					container_id, generation, role_at_report, step, first_seen_at, last_seen_at)
				SELECT wr.id, wr.account_id, x.provider, x.session_id, x.agent_id, x.parent_id, $6, $7, $8,
					CASE WHEN x.agent_id = wr.orchestrator_id THEN 'orchestrator'
					     WHEN x.agent_id = wr.project_agent_id THEN 'project_finder' ELSE '' END,
					wr.step, $9, $9
				FROM workflow_runs wr,
					unnest($2::text[], $3::text[], $4::text[], $5::text[]) AS x(agent_id, parent_id, provider, session_id)
				WHERE wr.id = $1
				ON CONFLICT (run_id, provider, session_id, agent_id) DO UPDATE SET
					last_seen_at = greatest(run_agent_sessions.last_seen_at, EXCLUDED.last_seen_at),
					parent_id = CASE WHEN run_agent_sessions.parent_id = '' THEN EXCLUDED.parent_id ELSE run_agent_sessions.parent_id END,
					role_at_report = CASE WHEN run_agent_sessions.role_at_report = '' THEN EXCLUDED.role_at_report
					                      ELSE run_agent_sessions.role_at_report END`,
				runID, ids, parents, providers, sessions, host, in.ContainerID, in.Generation, now)
			recorded = int(tag.RowsAffected())
			return err
		})
		if errors.Is(err, errSessionsContainer) {
			workflowMessage(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]any{"run_id": runID, "recorded": recorded})
	}
}
