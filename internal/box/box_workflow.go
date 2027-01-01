package box

import (
	"context"
	"github.com/jackc/pgx/v5"
)

// Workflow uses the scheduler's admission and the run's own permissions.
// No host key can construct one through the personal JSON routes.
type Workflow struct {
	Account int64
	RunID   string
}

// Run adopts an admitted workflow placement. Until the workflow caller
// opts in, the original placement remains the only booking. The scheduler
// view switches to the box atomically, without a personal shell epoch.
func (s Store) Run(ctx context.Context, w Workflow, spec Spec) (key Key, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var host string
		if err := tx.QueryRow(ctx, `SELECT p.host FROM run_placements p JOIN workflow_runs r ON r.id=p.run_id
 WHERE r.id=$1 AND r.account_id=$2 AND p.account_id=r.account_id AND r.runtime='container'
 AND r.status IN ('starting','running') AND r.host=p.host AND p.placed_at IS NOT NULL FOR UPDATE OF r,p`, w.RunID, w.Account).Scan(&host); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO boxes(account_id,request_id,owner_kind,run_id,repo,branch,image,created_by_host,phase)
 VALUES($1,$2,'workflow',$3,$4,$5,$6,$7,'starting') ON CONFLICT(run_id) DO UPDATE SET run_id=excluded.run_id
 WHERE boxes.account_id=$1 AND boxes.request_id=$2 AND boxes.repo=$4 AND boxes.branch=$5 AND boxes.image=$6
 AND boxes.deleted_at IS NULL AND boxes.created_by_host=$7 RETURNING id::text,generation`, w.Account, spec.Request, w.RunID, spec.Repo, spec.Branch, spec.Image, host).Scan(&key.ID, &key.Generation); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO box_placements(box_id,account_id,pool,host,req_cpus,req_mem,req_disk,services_mem,labels,gpus,gpu_uuids,placed_at)
 SELECT $1,account_id,pool,host,req_cpus,req_mem,req_disk,services_mem,labels,gpus,gpu_uuids,placed_at
 FROM run_placements WHERE run_id=$2 ON CONFLICT(box_id) DO NOTHING`, key.ID, w.RunID)
		return err
	})
	return
}
