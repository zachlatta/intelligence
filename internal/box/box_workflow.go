package box

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Owner is supplied by trusted callers. Personal JSON routes construct
// only Personal, never a workflow identity from a request body.
type Owner interface{ binding() binding }

type binding struct {
	Account     int64
	Host        string
	kind, runID string
}

func (p Personal) binding() binding {
	return binding{Account: p.Account, Host: p.Host, kind: "personal"}
}

// Workflow adopts an existing scheduler admission. Only that run can
// access the box, even among other runs of the same account.
type Workflow struct {
	Account       int64
	RunID         string
	reportingHost string
}

func (w Workflow) binding() binding {
	return binding{Account: w.Account, Host: w.reportingHost, kind: "workflow", runID: w.RunID}
}

func (s Store) Run(ctx context.Context, w Workflow, spec Spec) (Key, error) {
	b, err := s.Create(ctx, w, spec)
	return b.Key, err
}

// Lock the same placement the scheduler granted. A resume cannot silently
// move the stored workspace to a different host.
func (a binding) admittedHost(ctx context.Context, tx pgx.Tx) (string, error) {
	if a.kind == "personal" {
		return a.Host, nil
	}
	var host string
	err := tx.QueryRow(ctx, `SELECT p.host FROM run_placements p JOIN workflow_runs r ON r.id=p.run_id
 WHERE r.id=$1 AND r.account_id=$2 AND p.account_id=r.account_id AND r.runtime='container'
 AND r.status IN ('starting','running') AND r.host=p.host AND p.placed_at IS NOT NULL FOR UPDATE OF r,p`, a.runID, a.Account).Scan(&host)
	return host, err
}

func (a binding) placeWorkflow(ctx context.Context, tx pgx.Tx, id string) (int, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO box_placements(box_id,account_id,pool,host,req_cpus,req_mem,req_disk,services_mem,labels,gpus,gpu_uuids,placed_at)
 SELECT $1,account_id,pool,host,req_cpus,req_mem,req_disk,services_mem,labels,gpus,gpu_uuids,placed_at
 FROM run_placements WHERE run_id=$2 AND account_id=$3 AND host=$4
 ON CONFLICT(box_id) DO UPDATE SET placed_at=excluded.placed_at,lost_at=NULL,req_cpus=excluded.req_cpus,
 req_mem=excluded.req_mem,req_disk=excluded.req_disk,services_mem=excluded.services_mem,labels=excluded.labels,
 gpus=excluded.gpus,gpu_uuids=excluded.gpu_uuids WHERE box_placements.host=excluded.host`, id, a.runID, a.Account, a.Host); err != nil {
		return 0, err
	}
	var gen int
	err := tx.QueryRow(ctx, `UPDATE boxes SET phase='starting' WHERE id=$1 AND run_id=$2 AND phase='queued'
 AND EXISTS(SELECT FROM box_placements WHERE box_id=$1 AND host=$3) RETURNING generation`, id, a.runID, a.Host).Scan(&gen)
	return gen, err
}
