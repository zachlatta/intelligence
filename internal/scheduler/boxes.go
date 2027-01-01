package scheduler

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// PlaceBox shares the pool lock and the placement pass's measurements with
// workflows. An empty host means queued. Resume must find its original disk.
func PlaceBox(ctx context.Context, tx pgx.Tx, account int64, id string, now time.Time) (string, error) {
	req := Request{Arch: "amd64"}
	err := tx.QueryRow(ctx, `SELECT pool,coalesce(host,''),req_cpus,req_mem,services_mem,req_disk,labels,gpus
 FROM box_placements p JOIN boxes b ON b.id=p.box_id
 WHERE p.account_id=$1 AND p.box_id=$2 AND b.phase='queued' AND b.desired_state='running' FOR UPDATE`, account, id).
		Scan(&req.Pool, &req.Host, &req.CPUs, &req.Mem, &req.services, &req.Disk, &req.Labels, &req.GPUs)
	if err != nil {
		return "", err
	}
	if err := lockPool(ctx, tx, account, req.Pool); err != nil {
		return "", err
	}
	hosts, err := loadHosts(ctx, tx, account, req.Pool, now)
	if err != nil {
		return "", err
	}
	hosts = slices.DeleteFunc(hosts, func(h *host) bool { return h.ephemeral || !h.durable })
	if req.Host != "" {
		req.Disk = 0
	} // already in box_bookings
	candidates, h := weigh(hosts, req, "", DefaultWeights)
	if h == nil {
		_, err = tx.Exec(ctx, "UPDATE box_placements SET queue_reason=$2 WHERE box_id=$1", id, queueReason(req, hosts, candidates))
		return "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE box_placements SET host=$2,placed_at=$3,gpu_uuids=coalesce($4::text[],'{}'),queue_reason='',lost_at=NULL WHERE box_id=$1`, id, h.name, now, h.takeGPUs(req)); err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, "UPDATE boxes SET phase='starting',updated_at=$2 WHERE id=$1", id, now)
	return h.name, err
}
