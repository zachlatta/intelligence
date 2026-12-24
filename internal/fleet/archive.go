package fleet

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// hostAccountIDTx is the account host belongs to, or nil when it has left its account.
func hostAccountIDTx(ctx context.Context, tx pgx.Tx, host string) (*int64, error) {
	var acct int64
	err := tx.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = $1`, host).Scan(&acct)
	if errors.Is(err, pgx.ErrNoRows) { // a devbox torn down: its key is gone, its box is still the account's
		err = tx.QueryRow(ctx, `SELECT account_id FROM devbox_instances WHERE host_name = $1 ORDER BY created_at DESC LIMIT 1`, host).Scan(&acct)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &acct, nil
}

// ActiveRunsError refuses to archive a host that active workflow runs depend on: archiving would
// hide the host they wait on. Runs is how many there are.
type ActiveRunsError struct {
	Host string
	Runs int
}

func (e *ActiveRunsError) Error() string {
	s := "s"
	if e.Runs == 1 {
		s = ""
	}
	return fmt.Sprintf("%s has %d active run%s (queued, starting, running, waiting or stalled): let them finish or cancel them, then archive it", e.Host, e.Runs, s)
}

// activeRunStatuses are the workflow_runs statuses a host is still needed for.
const activeRunStatuses = `('queued','finding_project','starting','running','waiting','parked_signoff','stalled')`

// SetArchived archives host at at, or brings it back (archived false). An archived host
// (hosts.archived_at, host_status.availability = 'archived') keeps its key and all it reported,
// takes no new work, raises no silent-host alert and is left out of Host monitoring, the machines
// page and the host pickers; it stays archived if it reports again. Archiving an archived host
// keeps when it was first archived. A host with active runs is not archived (*ActiveRunsError);
// unarchiving is never refused. An unknown host is ErrUnknownHost.
func (r *Registry) SetArchived(ctx context.Context, host string, archived bool, at time.Time) error {
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		var was *time.Time
		err := tx.QueryRow(ctx, "SELECT archived_at FROM hosts WHERE name = $1 FOR UPDATE", host).Scan(&was)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownHost
		}
		if err != nil {
			return err
		}
		if archived == (was != nil) {
			return nil
		}
		if !archived {
			if _, err := tx.Exec(ctx, "UPDATE hosts SET archived_at = NULL WHERE name = $1", host); err != nil {
				return err
			}
			acctID, err := hostAccountIDTx(ctx, tx, host)
			if err != nil {
				return err
			}
			return audit.RecordTx(ctx, tx, audit.Entry{
				CreatedAt:  at,
				AccountID:  acctID,
				Action:     "host.unarchive",
				ObjectType: "host",
				ObjectID:   host,
				Summary:    map[string]any{"host": host, "before": map[string]any{"archived": true}, "after": map[string]any{"archived": false}},
			})
		}
		var runs int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM workflow_runs WHERE host = $1 AND status IN "+activeRunStatuses, host).Scan(&runs); err != nil {
			return err
		}
		if runs > 0 {
			return &ActiveRunsError{Host: host, Runs: runs}
		}
		if _, err := tx.Exec(ctx, "UPDATE hosts SET archived_at = $2 WHERE name = $1", host, at); err != nil {
			return err
		}
		acctID, err := hostAccountIDTx(ctx, tx, host)
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  at,
			AccountID:  acctID,
			Action:     "host.archive",
			ObjectType: "host",
			ObjectID:   host,
			Summary:    map[string]any{"host": host, "before": map[string]any{"archived": false}, "after": map[string]any{"archived": true}},
		})
	})
}
