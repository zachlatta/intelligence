package web

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// recordLiveCheck: POST /api/workflow-runs/{id}/live-checks {"done","link"} or {"open","owner","by"},
// from the run's host: how the live check of its landed change went (internal/workflow/live_checks.go).
func (a *app) recordLiveCheck(w http.ResponseWriter, r *http.Request) {
	_, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	var c workflow.LiveCheck
	if !decodeWorkflowJSON(w, r, &c) {
		return
	}
	ctx := workflow.WithHostActor(r.Context(), workflow.HostActor{Host: host, AgentID: r.Header.Get(workflow.AgentHeader)})
	_, landed := runnerLanding(r)
	ctx = workflow.WithRunnerReport(ctx, workflow.RunnerReport{Landed: landed})
	msg, err := a.wf.RecordLiveCheck(ctx, host, r.PathValue("id"), c)
	workflowResult(w, msg, err)
}

// runnerLanding is what the agent socket says of a V2 run's checkout: when its HEAD was committed, and
// the newest commit made in it that the base branch has.
func runnerLanding(r *http.Request) (committed int64, landed string) {
	committed, _ = strconv.ParseInt(r.Header.Get(runner.CommittedHeader), 10, 64)
	return committed, r.Header.Get(runner.LandedHeader)
}

// closeLiveCheck: POST /api/live-checks/{id}/close {"result","link"}, from a signed-in browser or an
// agent on any of the account's hosts: whoever does an open check records what they saw.
func (a *app) closeLiveCheck(w http.ResponseWriter, r *http.Request) {
	if _, ok := bearerOf(r); ok {
		a.hostWrite(func(acct accounts.Account, host string) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				a.closeCheck(w, r.WithContext(workflow.WithHostActor(r.Context(), workflow.HostActor{Host: host, AgentID: r.Header.Get(workflow.AgentHeader)})), acct.ID)
			}
		})(w, r)
		return
	}
	a.write(func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { a.closeCheck(w, r, v.acct.ID) }
	})(w, r)
}

func (a *app) closeCheck(w http.ResponseWriter, r *http.Request, account int64) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		workflowMessage(w, http.StatusNotFound, "no such live check")
		return
	}
	var res workflow.LiveCheckResult
	if !decodeWorkflowJSON(w, r, &res) {
		return
	}
	msg, err := a.wf.CloseLiveCheck(r.Context(), account, id, res)
	workflowResult(w, msg, err)
}

// liveCheckRow is one live check, as the run page shows it.
type liveCheckRow struct {
	ID                                  int64
	What, Owner, Result, Link, ClosedBy string
	DueAt, ClosedAt                     *time.Time
	Overdue                             bool
}

func readLiveChecks(ctx context.Context, p *pgxpool.Pool, run string, now time.Time) ([]liveCheckRow, error) {
	rows, err := p.Query(ctx, `SELECT id, what, owner, result, link, closed_by, due_at, closed_at, closed_at IS NULL AND due_at <= $2
		FROM workflow_run_live_checks WHERE run_id = $1::uuid ORDER BY closed_at IS NOT NULL, id`, run, now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (liveCheckRow, error) {
		var c liveCheckRow
		err := row.Scan(&c.ID, &c.What, &c.Owner, &c.Result, &c.Link, &c.ClosedBy, &c.DueAt, &c.ClosedAt, &c.Overdue)
		return c, err
	})
}
