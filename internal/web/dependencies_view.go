package web

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// dependencyItem represents one upstream or downstream link in a run or proposal's dependency graph.
type dependencyItem struct {
	ID           string
	Kind         string // "run" or "proposal"
	URL          string
	ShortID      string
	Title        string
	WorkflowName string
	Status       string
	Condition    string
	State        string // "waiting", "satisfied", "blocked", "overridden" (for upstream deps)
	Host         string
	Repo         string
}

func depURL(kind, id string) string {
	if kind == "proposal" {
		return "/workflow-proposals/" + id
	}
	return "/workflow-runs/" + id
}

func depShortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func readRunDependencies(ctx context.Context, p *pgxpool.Pool, runID string) (upstream, downstream []dependencyItem, err error) {
	rows, err := p.Query(ctx, `SELECT
			coalesce(resolved_run_id::text, depends_on_proposal_id::text),
			target_kind,
			target_title,
			target_workflow_name,
			target_status,
			condition,
			state,
			coalesce((SELECT a.assigned_host FROM workflow_run_assigned_hosts a WHERE a.run_id = resolved_run_id), target_host),
			target_repo
		FROM workflow_run_dependency_status
		WHERE run_id = $1
		ORDER BY id`, runID)
	if err != nil {
		return nil, nil, err
	}
	upstream, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (dependencyItem, error) {
		var d dependencyItem
		if err := r.Scan(&d.ID, &d.Kind, &d.Title, &d.WorkflowName, &d.Status, &d.Condition, &d.State, &d.Host, &d.Repo); err != nil {
			return d, err
		}
		d.URL = depURL(d.Kind, d.ID)
		d.ShortID = depShortID(d.ID)
		return d, nil
	})
	if err != nil {
		return nil, nil, err
	}

	dRows, err := p.Query(ctx, `SELECT id, kind, title, workflow_name, status, condition
		FROM (
			SELECT dr.id::text AS id, 'run' AS kind,
				coalesce(nullif(dr.task_summary, ''), dr.title) AS title,
				coalesce(w.name, '') AS workflow_name,
				dr.status AS status,
				d.condition AS condition,
				dr.created_at AS created_at
			FROM workflow_run_dependencies d
			JOIN workflow_runs dr ON dr.id = d.run_id
			LEFT JOIN workflows w ON w.id = dr.workflow_id
			WHERE d.depends_on_run_id = $1
			UNION ALL
			SELECT dp.id::text AS id, 'proposal' AS kind,
				dp.summary AS title,
				coalesce(w.name, dp.before_state->>'name', '') AS workflow_name,
				dp.effective_status AS status,
				pd.condition AS condition,
				dp.created_at AS created_at
			FROM workflow_proposal_dependencies pd
			JOIN workflow_proposal_status dp ON dp.id = pd.proposal_id
			LEFT JOIN workflows w ON w.id = dp.workflow_id
			WHERE dp.started_run_id IS NULL
			  AND pd.depends_on_run_id = $1
		) sub
		ORDER BY created_at, id`, runID)
	if err != nil {
		return nil, nil, err
	}
	downstream, err = pgx.CollectRows(dRows, func(r pgx.CollectableRow) (dependencyItem, error) {
		var d dependencyItem
		if err := r.Scan(&d.ID, &d.Kind, &d.Title, &d.WorkflowName, &d.Status, &d.Condition); err != nil {
			return d, err
		}
		d.URL = depURL(d.Kind, d.ID)
		d.ShortID = depShortID(d.ID)
		return d, nil
	})
	return upstream, downstream, err
}

func readProposalDependencies(ctx context.Context, p *pgxpool.Pool, proposalID string) (upstream, downstream []dependencyItem, err error) {
	rows, err := p.Query(ctx, `SELECT
			coalesce(resolved_run_id::text, depends_on_proposal_id::text),
			target_kind,
			target_title,
			target_workflow_name,
			target_status,
			condition,
			state,
			coalesce((SELECT a.assigned_host FROM workflow_run_assigned_hosts a WHERE a.run_id = resolved_run_id), target_host),
			target_repo
		FROM workflow_proposal_dependency_status
		WHERE proposal_id = $1
		ORDER BY id`, proposalID)
	if err != nil {
		return nil, nil, err
	}
	upstream, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (dependencyItem, error) {
		var d dependencyItem
		if err := r.Scan(&d.ID, &d.Kind, &d.Title, &d.WorkflowName, &d.Status, &d.Condition, &d.State, &d.Host, &d.Repo); err != nil {
			return d, err
		}
		d.URL = depURL(d.Kind, d.ID)
		d.ShortID = depShortID(d.ID)
		return d, nil
	})
	if err != nil {
		return nil, nil, err
	}

	dRows, err := p.Query(ctx, `SELECT id, kind, title, workflow_name, status, condition
		FROM (
			SELECT dr.id::text AS id, 'run' AS kind,
				coalesce(nullif(dr.task_summary, ''), dr.title) AS title,
				coalesce(w.name, '') AS workflow_name,
				dr.status AS status,
				d.condition AS condition,
				dr.created_at AS created_at
			FROM workflow_run_dependencies d
			JOIN workflow_runs dr ON dr.id = d.run_id
			LEFT JOIN workflows w ON w.id = dr.workflow_id
			WHERE d.depends_on_proposal_id = $1
			UNION ALL
			SELECT dp.id::text AS id, 'proposal' AS kind,
				dp.summary AS title,
				coalesce(w.name, dp.before_state->>'name', '') AS workflow_name,
				dp.effective_status AS status,
				pd.condition AS condition,
				dp.created_at AS created_at
			FROM workflow_proposal_dependencies pd
			JOIN workflow_proposal_status dp ON dp.id = pd.proposal_id
			LEFT JOIN workflows w ON w.id = dp.workflow_id
			WHERE dp.started_run_id IS NULL
			  AND pd.depends_on_proposal_id = $1
		) sub
		ORDER BY created_at, id`, proposalID)
	if err != nil {
		return nil, nil, err
	}
	downstream, err = pgx.CollectRows(dRows, func(r pgx.CollectableRow) (dependencyItem, error) {
		var d dependencyItem
		if err := r.Scan(&d.ID, &d.Kind, &d.Title, &d.WorkflowName, &d.Status, &d.Condition); err != nil {
			return d, err
		}
		d.URL = depURL(d.Kind, d.ID)
		d.ShortID = depShortID(d.ID)
		return d, nil
	})
	return upstream, downstream, err
}

func readProposalDependencyCounts(ctx context.Context, p *pgxpool.Pool, proposalIDs []string) (up map[string][]dependencyItem, down map[string][]dependencyItem, err error) {
	up = map[string][]dependencyItem{}
	down = map[string][]dependencyItem{}
	if len(proposalIDs) == 0 {
		return up, down, nil
	}
	rows, err := p.Query(ctx, `SELECT
			proposal_id::text,
			coalesce(resolved_run_id::text, depends_on_proposal_id::text),
			target_kind,
			target_title,
			target_status,
			condition,
			state
		FROM workflow_proposal_dependency_status
		WHERE proposal_id = ANY($1::uuid[])
		ORDER BY id`, proposalIDs)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var pid string
		var d dependencyItem
		if err := rows.Scan(&pid, &d.ID, &d.Kind, &d.Title, &d.Status, &d.Condition, &d.State); err != nil {
			rows.Close()
			return nil, nil, err
		}
		d.URL = depURL(d.Kind, d.ID)
		d.ShortID = depShortID(d.ID)
		up[pid] = append(up[pid], d)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	dRows, err := p.Query(ctx, `SELECT depends_on_proposal_id::text, proposal_id::text, dp.summary, dp.effective_status, pd.condition
		FROM workflow_proposal_dependencies pd
		JOIN workflow_proposal_status dp ON dp.id = pd.proposal_id
		WHERE pd.depends_on_proposal_id = ANY($1::uuid[])
		ORDER BY pd.id`, proposalIDs)
	if err != nil {
		return nil, nil, err
	}
	for dRows.Next() {
		var targetPID string
		var d dependencyItem
		d.Kind = "proposal"
		if err := dRows.Scan(&targetPID, &d.ID, &d.Title, &d.Status, &d.Condition); err != nil {
			dRows.Close()
			return nil, nil, err
		}
		d.URL = depURL(d.Kind, d.ID)
		d.ShortID = depShortID(d.ID)
		down[targetPID] = append(down[targetPID], d)
	}
	return up, down, dRows.Err()
}
