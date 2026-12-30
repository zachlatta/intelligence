package web

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/schedule"
)

// The workflow schedule pages read through the account's role (workflow_schedule_status,
// workflow_schedules, workflow_schedule_firings) and change schedules only through
// /api/workflow-schedules (workflow_schedules.ts).

//go:embed workflow_schedules.html
var workflowSchedulesHTML string

// wsRow carries workflow_schedule_status's counts beside the schedule, so the list needs one query.
type wsRow struct {
	ID, Name, Status, WorkflowID, WorkflowName, Cron, Timezone, Host, Repo, Overlap, QueuePriority string
	LastOutcome, LastRunID, LastRunStatus, CreatedBy, Source, EndReason                            string
	EverySeconds                                                                                   *int
	RunAt, NextFireAt, LastFiredAt, ApprovedAt                                                     *time.Time
	FiredCount                                                                                     int
	RunsMayEnd                                                                                     bool
	Live, Started, Skipped, Missed, Refused                                                        int64
	Uses                                                                                           schedule.Model
	PendingModel                                                                                   *schedule.ModelChange
	UpdatedAt                                                                                      time.Time
	ModelNow, ModelAsked                                                                           string // Uses and PendingModel, in words
	PendingHost                                                                                    *schedule.HostChange
	Revision                                                                                       int
}

// HostChangeVersion is what a decision on its change of host as shown names.
func (r wsRow) HostChangeVersion() string {
	return schedule.Schedule{PendingHost: r.PendingHost, Revision: r.Revision}.HostChangeVersion()
}

// waitingHosts are the schedules of rows with a change of host waiting for approval.
func waitingHosts(rows []wsRow) []wsRow {
	var out []wsRow
	for _, r := range rows {
		if r.PendingHost != nil {
			out = append(out, r)
		}
	}
	return out
}

// Version is what an approval of it as shown names.
func (r wsRow) Version() string { return schedule.Schedule{UpdatedAt: r.UpdatedAt}.Version() }

// waitingModels are the schedules of rows with a change of model waiting for approval.
func waitingModels(rows []wsRow) []wsRow {
	var out []wsRow
	for _, r := range rows {
		if r.PendingModel != nil {
			out = append(out, r)
		}
	}
	return out
}

// groupOption is a model group to choose. A schedule or workflow may still name it by one of its Aliases.
type groupOption struct {
	Token   string   `json:"token"`
	Name    string   `json:"name"`
	Aliases []string `json:"token_aliases"`
}

func (g groupOption) Is(token string) bool {
	return g.Token == token || slices.Contains(g.Aliases, token)
}

// modelGroupNames are the names of the account's model groups by their tokens, old ones too.
func modelGroupNames(groups []groupOption) map[string]string {
	names := map[string]string{}
	for _, g := range groups {
		for _, token := range append([]string{g.Token}, g.Aliases...) {
			names[token] = g.Name
		}
	}
	return names
}

func readModelGroups(ctx context.Context, p *pgxpool.Pool) ([]groupOption, error) {
	rows, err := p.Query(ctx, "SELECT token, name, token_aliases FROM model_groups WHERE deleted_at IS NULL ORDER BY lower(name), id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[groupOption])
}

// Cadence is when it runs, in words.
func (r wsRow) Cadence() string { return schedule.CadenceText(r.Cron, r.EverySeconds, r.RunAt) }

func readWorkflowSchedules(ctx context.Context, p *pgxpool.Pool) ([]wsRow, error) {
	rows, err := p.Query(ctx, `SELECT id::text, name, status, workflow_id::text, workflow_name, cron, timezone, every_seconds, run_at,
		host, repo, overlap, queue_priority, next_fire_at, last_fired_at, fired_count, coalesce(last_outcome, ''), coalesce(last_run_id::text, ''),
		coalesce(last_run_status, ''), live_runs, started, skipped, missed, refused, created_by, source, end_reason, approved_at, runs_may_end,
		orchestrator_model_group, orchestrator_provider, orchestrator_model, orchestrator_thinking, pending_model, updated_at, pending_host, revision
		FROM workflow_schedule_status
		ORDER BY CASE WHEN status = 'pending_approval' OR approved_at IS NULL AND status = 'paused' THEN 0 ELSE CASE status WHEN 'active' THEN 1 WHEN 'paused' THEN 2 ELSE 3 END END, next_fire_at NULLS LAST, name`)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (wsRow, error) {
		var s wsRow
		err := r.Scan(&s.ID, &s.Name, &s.Status, &s.WorkflowID, &s.WorkflowName, &s.Cron, &s.Timezone, &s.EverySeconds, &s.RunAt,
			&s.Host, &s.Repo, &s.Overlap, &s.QueuePriority, &s.NextFireAt, &s.LastFiredAt, &s.FiredCount, &s.LastOutcome, &s.LastRunID,
			&s.LastRunStatus, &s.Live, &s.Started, &s.Skipped, &s.Missed, &s.Refused, &s.CreatedBy, &s.Source, &s.EndReason, &s.ApprovedAt, &s.RunsMayEnd,
			&s.Uses.ModelGroup, &s.Uses.Provider, &s.Uses.Model, &s.Uses.Thinking, &s.PendingModel, &s.UpdatedAt, &s.PendingHost, &s.Revision)
		return s, err
	})
	if err != nil {
		return nil, err
	}
	groups, err := readModelGroups(ctx, p)
	if err != nil {
		return nil, err
	}
	names := modelGroupNames(groups)
	for i := range list {
		list[i].ModelNow = list[i].Uses.Text(names)
		if list[i].PendingModel != nil {
			list[i].ModelAsked = list[i].PendingModel.Text(names)
		}
	}
	return list, nil
}

// wsFiring is one row of a schedule's firing history.
type wsFiring struct {
	Slot, At                                       time.Time
	Kind, Outcome, Reason, RunID, RunStatus, Actor string
}

func readFirings(ctx context.Context, p *pgxpool.Pool, id string) ([]wsFiring, error) {
	rows, err := p.Query(ctx, `SELECT f.slot, f.created_at, f.kind, f.outcome, f.reason, coalesce(f.run_id::text, ''), coalesce(r.status, ''), f.actor
		FROM workflow_schedule_firings f LEFT JOIN workflow_runs r ON r.id = f.run_id
		WHERE f.schedule_id = $1 ORDER BY f.created_at DESC, f.id DESC LIMIT 100`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (wsFiring, error) {
		var f wsFiring
		err := r.Scan(&f.Slot, &f.At, &f.Kind, &f.Outcome, &f.Reason, &f.RunID, &f.RunStatus, &f.Actor)
		return f, err
	})
}

// wsEndRequest is one run's requests to end the schedule, with one outcome.
type wsEndRequest struct {
	At                     time.Time
	Outcome, Reason, RunID string
	Attempts               int
}

func readEndRequests(ctx context.Context, p *pgxpool.Pool, id string) ([]wsEndRequest, error) {
	rows, err := p.Query(ctx, `SELECT last_at, outcome, reason, run_id::text, attempts FROM workflow_schedule_end_requests
		WHERE schedule_id = $1 ORDER BY last_at DESC, id DESC LIMIT 20`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (wsEndRequest, error) {
		var e wsEndRequest
		return e, r.Scan(&e.At, &e.Outcome, &e.Reason, &e.RunID, &e.Attempts)
	})
}

type namedOption struct{ ID, Name string }

// scheduleChoices are what a schedule form offers: the account's workflows, model groups, hosts (no
// burst devbox: a schedule may not use one) and repositories.
func scheduleChoices(ctx context.Context, p *pgxpool.Pool) (workflows []namedOption, groups []groupOption, hosts, repos []string, err error) {
	rows, err := p.Query(ctx, "SELECT id::text, name FROM workflows WHERE deleted_at IS NULL ORDER BY lower(name), id")
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if workflows, err = pgx.CollectRows(rows, pgx.RowToStructByPos[namedOption]); err != nil {
		return nil, nil, nil, nil, err
	}
	if groups, err = readModelGroups(ctx, p); err != nil {
		return nil, nil, nil, nil, err
	}
	rows, err = p.Query(ctx, "SELECT name FROM host_status WHERE NOT archived AND NOT ephemeral ORDER BY name")
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if hosts, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return nil, nil, nil, nil, err
	}
	rows, err = p.Query(ctx, "SELECT DISTINCT directory FROM host_repositories ORDER BY directory")
	if err != nil {
		return nil, nil, nil, nil, err
	}
	repos, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return workflows, groups, hosts, repos, err
}

// runScheduleRef is the schedule that started a run, for its page.
type runScheduleRef struct{ ID, Name, When string }

func readRunSchedule(ctx context.Context, p *pgxpool.Pool, run string) (*runScheduleRef, error) {
	var ref runScheduleRef
	var cron string
	var every *int
	var at *time.Time
	err := p.QueryRow(ctx, `SELECT s.id::text, s.name, s.cron, s.every_seconds, s.run_at FROM workflow_runs r
		JOIN workflow_schedules s ON s.id = r.schedule_id WHERE r.id = $1`, run).Scan(&ref.ID, &ref.Name, &cron, &every, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ref.When = schedule.CadenceText(cron, every, at)
	return &ref, nil
}

func workflowSchedulePage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, err := schedule.Load(r.Context(), v.pool, r.PathValue("id"))
		if errors.Is(err, schedule.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		firings, err := readFirings(r.Context(), v.pool, s.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		endRequests, err := readEndRequests(r.Context(), v.pool, s.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		workflows, groups, hosts, repos, err := scheduleChoices(r.Context(), v.pool)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var workflowName string
		for _, o := range workflows {
			if o.ID == s.WorkflowID {
				workflowName = o.Name
			}
		}
		names := modelGroupNames(groups)
		asked := ""
		if s.PendingModel != nil {
			asked = s.PendingModel.Text(names)
		}
		renderSchedules(w, "wfschedule", map[string]any{"Groups": groups, "ModelNow": s.Uses().Text(names), "ModelAsked": asked,
			"Version": cfg.Version, "Now": cfg.Now(), "S": s, "WorkflowName": workflowName,
			"Firings": firings, "EndRequests": endRequests, "Workflows": workflows, "Hosts": hosts, "Repos": repos, "Dictation": dictationPath(cfg)})
	}
}

func newWorkflowSchedulePage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		workflows, groups, hosts, repos, err := scheduleChoices(r.Context(), v.pool)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		renderSchedules(w, "newwfschedule", map[string]any{"Groups": groups, "Version": cfg.Version, "Now": cfg.Now(), "Workflows": workflows,
			"Hosts": hosts, "Repos": repos, "Chosen": r.URL.Query().Get("workflow"), "Dictation": dictationPath(cfg)})
	}
}

// WaitsForApproval: pending, or staged paused by a host and not yet approved (approval keeps it
// paused until its owner resumes it).
func (r wsRow) WaitsForApproval() bool {
	return r.Status == "pending_approval" || r.Status == "paused" && r.ApprovedAt == nil
}
