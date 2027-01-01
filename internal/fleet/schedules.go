package fleet

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/settings"
)

type engineSchedule struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Status    string     `json:"status"`
	Provider  string     `json:"provider"`
	NextRunAt *time.Time `json:"next_run_at"`
}

// RecordSchedules stores the schedules of a host's own daemon, received at at, in place of the last
// ones. A report with an Error keeps those. An active one of a provider that is off is paused.
func (r *Registry) RecordSchedules(ctx context.Context, host string, rep hostclient.ScheduleReport, at time.Time) error {
	collected := rep.CollectedAt
	if collected.IsZero() {
		collected = at
	}
	list := []engineSchedule{}
	for _, s := range rep.Schedules {
		if s.ID != "" {
			list = append(list, engineSchedule{s.ID, s.Name, s.Status, s.Provider, nullTime(s.NextRunAt)})
		}
	}
	schedules, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO hosts (name, last_seen, schedules_at, schedules_error, engine_schedules) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (name) DO UPDATE SET schedules_at = EXCLUDED.schedules_at, schedules_error = EXCLUDED.schedules_error,
			engine_schedules = CASE WHEN EXCLUDED.schedules_error = '' THEN EXCLUDED.engine_schedules ELSE hosts.engine_schedules END`,
			host, at, collected, rep.Error, schedules); err != nil {
			return err
		}
		if rep.Error != "" {
			return nil
		}
		return PauseDisabledSchedulesTx(ctx, tx, host, at)
	})
}

// PauseDisabledSchedulesTx has host ("" for every host) pause the active schedules its daemon has of a
// provider that is off, but for those it is pausing already.
func PauseDisabledSchedulesTx(ctx context.Context, tx pgx.Tx, host string, at time.Time) error {
	rows, err := tx.Query(ctx, `SELECT h.name, s->>'id' FROM hosts h, jsonb_array_elements(h.engine_schedules) s
		WHERE ($1 = '' OR h.name = $1) AND s->>'status' = 'active' AND s->>'provider' IN (`+settings.ProvidersOffSQL+`)
			AND NOT EXISTS (SELECT 1 FROM commands c WHERE c.host = h.name AND c.kind = 'pause_schedule' AND c.args->>'scheduleId' = s->>'id'
				AND c.status IN ('queued', 'sent', 'running'))`, host)
	if err != nil {
		return err
	}
	type active struct{ Host, ID string }
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[active])
	if err != nil {
		return err
	}
	for _, s := range list {
		args, err := json.Marshal(hostclient.ScheduleArgs{ScheduleID: s.ID})
		if err != nil {
			return err
		}
		if _, err := EnqueueTx(ctx, tx, s.Host, hostclient.PauseScheduleKind, args, 24*time.Hour, at); err != nil {
			return err
		}
	}
	return nil
}
