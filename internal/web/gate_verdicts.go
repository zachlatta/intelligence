package web

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// gateVerdict is one line of a V1 run page's Gate verdicts: a reviewer's verdict and the work it is
// on, or (Unchecked) a gate the run left with no verdict asked for, and why.
type gateVerdict struct {
	Step                          int
	Gate, Result                  string
	Agent, Title, Provider, Model string
	Host                          string
	Work, Sha, Report             string
	Summary, Unchecked            string
	At                            time.Time
	PassedAt                      *time.Time // when the run last left the gate on it
}

func (g gateVerdict) Who() string { return orText(g.Title, g.Agent) }

func orText(s, other string) string {
	if s == "" {
		return other
	}
	return s
}

// readGateVerdicts are run runID's, a V1 run's, in the order they were given.
func readGateVerdicts(ctx context.Context, p *pgxpool.Pool, runID string, steps []workflow.Step) ([]gateVerdict, error) {
	rows, err := p.Query(ctx, `SELECT a.step, a.result, a.agent_id, coalesce(h.agent->>'title', ''), coalesce(h.agent->>'provider', ''), coalesce(h.agent->>'model', ''),
			coalesce(h.host, r.host), a.work, a.sha, a.report_name, a.log_tail, '' AS unchecked, a.created_at AS at,
			(SELECT max(g.passed_at) FROM gate_passes g WHERE g.attestation_id = a.id)
		FROM gate_attestations a JOIN workflow_runs r ON r.id = a.run_id
		LEFT JOIN LATERAL (SELECT host, agent FROM workflow_run_agents WHERE run_id = a.run_id AND agent_id = a.agent_id ORDER BY captured_at DESC LIMIT 1) h ON true
		WHERE a.run_id = $1 AND a.kind = 'review' AND r.runtime = 'paseo'
		UNION ALL
		SELECT step, '', '', '', '', '', '', '', '', '', '', unchecked, passed_at, passed_at FROM gate_passes WHERE run_id = $1 AND unchecked <> ''
		ORDER BY at`, runID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (gateVerdict, error) {
		var g gateVerdict
		err := row.Scan(&g.Step, &g.Result, &g.Agent, &g.Title, &g.Provider, &g.Model, &g.Host, &g.Work, &g.Sha, &g.Report, &g.Summary, &g.Unchecked, &g.At, &g.PassedAt)
		if g.Step < len(steps) {
			g.Gate = steps[g.Step].Title
		}
		return g, err
	})
}

// saveGateReviews is PUT /api/gate-reviews {"enforced": true or false}: whether the account's V1 runs'
// gates need a recorded verdict.
func (a *app) saveGateReviews(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req gateReviewsSetting
		if !decode(w, r, &req) {
			return
		}
		if req.Enforced == nil {
			http.Error(w, `send "enforced" as true or false`, http.StatusBadRequest)
			return
		}
		if err := a.wf.SetGateReviews(r.Context(), v.acct.ID, v.acct.Username, *req.Enforced); err != nil {
			log.Printf("gate verdicts setting: %v", err)
			http.Error(w, "could not save the setting", http.StatusInternalServerError)
			return
		}
		writeJSON(w, req)
	}
}
