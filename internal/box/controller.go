package box

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

func idleDecision(age time.Duration, attached, active bool) string {
	switch {
	case attached || active:
		return ""
	case age >= 24*time.Hour:
		return "stop"
	case age >= 23*time.Hour:
		return "warn"
	}
	return ""
}

// Report is accepted only for the host and generation that hold the disk.
// A missing probe can never be evidence of inactivity.
func (s Store) Report(ctx context.Context, a Actor, k Key, phase string, active bool, manifest string) error {
	return s.Observe(ctx, a, boxwire.Report{ID: k.ID, Generation: k.Generation, Phase: phase, Active: active, Manifest: manifest})
}

func (s Store) Observe(ctx context.Context, a Actor, in boxwire.Report) error {
	k := Key{ID: in.ID, Generation: in.Generation}
	phase, active, manifest := in.Phase, in.Active, in.Manifest
	var kinds []string
	for _, kind := range []string{"unpushed", "dirty", "ignored", "untracked", "unknown"} {
		if strings.Contains(in.Inspection, kind) {
			kinds = append(kinds, kind)
		}
	}
	if len(kinds) == 0 {
		kinds = []string{"unknown"}
	}
	return s.change(ctx, a, k, "", func(tx pgx.Tx, b Status) error {
		if a.Host != b.Host {
			return ErrConflict
		}
		now := s.Now()
		switch phase {
		case "running":
			if b.Phase != "running" && b.Phase != "starting" {
				return ErrConflict
			}
			var attached bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM box_terminals WHERE box_id=$1 AND generation=$2 AND state='attached')", k.ID, k.Generation).Scan(&attached); err != nil {
				return err
			}
			active = active || b.Phase == "starting"
			decision := idleDecision(now.Sub(b.LastActivity), attached, active)
			if decision == "stop" {
				if err := stop(ctx, tx, b, now); err != nil {
					return err
				}
				return record(ctx, tx, a, b, "idle_stop")
			}
			if decision == "warn" && b.Warned == nil {
				if err := record(ctx, tx, a, b, "idle_warning"); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE boxes SET phase='running',storage_path='boxes/'||id::text||'/work',recovery_status='',updated_at=$2,
 last_activity_at=CASE WHEN $3 THEN $2 ELSE last_activity_at END,
 idle_warned_at=CASE WHEN $3 THEN NULL WHEN $4 THEN coalesce(idle_warned_at,$2) ELSE idle_warned_at END WHERE id=$1`, k.ID, now, active || attached, decision == "warn"); err != nil {
				return err
			}
		case "stopped":
			if b.Phase != "stopping" && b.Phase != "removing" {
				return ErrConflict
			}
			recovery := strings.Join(kinds, ", ") + " work"
			if manifest == "" {
				recovery = "storage unavailable"
			}
			if _, err := tx.Exec(ctx, `UPDATE box_terminals SET state='exited',detached_at=coalesce(detached_at,$3)
 WHERE box_id=$1 AND generation=$2 AND state<>'exited'`, k.ID, k.Generation, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE boxes SET phase='stopped',desired_state='stopped',updated_at=$2,
 snapshot_meta=jsonb_build_object('manifest',$3::text),recovery_status=$4 WHERE id=$1`, k.ID, now, manifest, recovery); err != nil {
				return err
			}
		case "deleted":
			if b.Phase != "removing" || manifest == "" || manifest != b.Manifest {
				return ErrConflict
			}
			if _, err := tx.Exec(ctx, `UPDATE boxes SET phase='deleted',deleted_at=$2,updated_at=$2 WHERE id=$1`, k.ID, now); err != nil {
				return err
			}
		case "failed":
			if b.Phase != "running" && b.Phase != "starting" {
				return ErrConflict
			}
			if err := stop(ctx, tx, b, now); err != nil {
				return err
			}
			return record(ctx, tx, a, b, "failed")
		default:
			return ErrConflict
		}
		if _, err := tx.Exec(ctx, `UPDATE box_containers SET phase=$3,updated_at=$4,paseo_health=CASE WHEN $3='running' THEN 'ready' ELSE '' END
 WHERE box_id=$1 AND generation=$2`, k.ID, k.Generation, phase, now); err != nil {
			return err
		}
		if b.Phase != phase {
			return record(ctx, tx, a, b, phase)
		}
		return nil
	})
}

// Sweep retries queued admissions, ends access on confirmed loss, and
// records one reminder per stopped generation. It never discards files.
func (s Store) Sweep(ctx context.Context) error {
	now := s.Now()
	// Display sockets are process-local. Expire an abandoned attachment
	// after a server restart without ending its terminal.
	if _, err := s.DB.Exec(ctx, `UPDATE box_terminals SET state='detached',detached_at=$1
 WHERE state='attached' AND last_activity_at<$1::timestamptz-interval '90 seconds'`, now); err != nil {
		return err
	}
	rows, err := s.DB.Query(ctx, `SELECT b.account_id,b.id::text,b.generation FROM boxes b
 JOIN box_placements p ON p.box_id=b.id LEFT JOIN hosts h ON h.name=p.host
 WHERE b.owner_kind='personal' AND (b.phase='queued' OR
 (b.phase='stopped' AND b.stopped_at<=$1::timestamptz-interval '30 days' AND b.reminder_sent_at IS NULL) OR
 (b.phase IN ('running','starting') AND (h.name IS NULL OR h.lifecycle IN ('retired','lost') OR h.archived_at IS NOT NULL
 OR NOT EXISTS (SELECT FROM host_keys k WHERE k.host=h.name AND k.account_id=b.account_id)
 OR h.ephemeral OR h.last_seen<$1::timestamptz-interval '5 minutes' OR NOT EXISTS(SELECT FROM shell_sessions e WHERE e.box_id=b.id AND e.ended_at IS NULL))))
 ORDER BY b.updated_at`, now)
	if err != nil {
		return err
	}
	type item struct {
		account int64
		k       Key
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (item, error) {
		var x item
		err := r.Scan(&x.account, &x.k.ID, &x.k.Generation)
		return x, err
	})
	if err != nil {
		return err
	}
	var failures []error
	for _, x := range items {
		a := Actor{Account: x.account}
		err = s.change(ctx, a, x.k, "", func(tx pgx.Tx, b Status) error {
			switch b.Phase {
			case "queued":
				return place(ctx, tx, a.Account, b.ID, now)
			case "stopped":
				if b.Reminder != nil || b.Stopped == nil || now.Sub(*b.Stopped) < 30*24*time.Hour {
					return nil
				}
				if _, err := tx.Exec(ctx, "UPDATE boxes SET reminder_sent_at=$2 WHERE id=$1", b.ID, now); err != nil {
					return err
				}
				return record(ctx, tx, a, b, "retained_30_days")
			case "starting", "running":
				var available bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM hosts h JOIN shell_sessions e ON e.host=h.name
 WHERE e.box_id=$1 AND e.ended_at IS NULL AND NOT h.ephemeral AND EXISTS(SELECT FROM host_keys k WHERE k.host=h.name AND k.account_id=e.account_id) AND h.lifecycle NOT IN ('lost','retired') AND h.archived_at IS NULL AND h.last_seen>=$2)`, b.ID, now.Add(-5*time.Minute)).Scan(&available); err != nil || available {
					return err
				}
				if err := stop(ctx, tx, b, now); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, "UPDATE box_placements SET lost_at=$2 WHERE box_id=$1", b.ID, now); err != nil {
					return err
				}
				return record(ctx, tx, a, b, "lost")
			}
			return nil
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
