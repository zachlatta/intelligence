// Package repolimit delays new runs that agents launch while their repository has as many open runs
// as it lands in a day (README, The run queue, Open runs per repository). The rule is SQL
// (repository_open_runs_at and workflow_run_may_be_held); the V1 queue, the V2 pool scheduler and the
// burst devbox detector ask it here. Until the server's switch is on it holds nobody: Record notes in
// repository_limit_holds each run it would have held, and Settle until when.
package repolimit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Hold is why a run waits for its repository.
type Hold struct {
	Repository          string
	Open, Landed, Limit int
}

// Reason is h as the run's queue_reason has it.
func (h Hold) Reason() string {
	return fmt.Sprintf("%s already has %d open runs still to land, and takes %d at a time because it landed %d in the last 3 days: "+
		"this new run waits until enough of them land or end", h.Repository, h.Open, h.Limit, h.Landed)
}

const full = `x.open_runs >= x.run_limit`

// Held is every queued run that waits for its repository at now, by id. Only the switch makes them wait.
func Held(ctx context.Context, q querier, now time.Time) (map[string]Hold, error) {
	// Asked first: most passes find no such run, and need not count every repository's.
	const waiting = `FROM workflow_runs r JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
		WHERE r.status = 'queued' AND r.repo <> '' AND workflow_land_step(v.definition) IS NOT NULL
		  AND workflow_run_unbegun(r) AND workflow_run_may_be_held(r)`
	var some bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 `+waiting+`)`).Scan(&some); err != nil || !some {
		return nil, err
	}
	rows, err := q.Query(ctx, `WITH origin AS MATERIALIZED (
			SELECT host, directory, max(origin_url) AS url FROM host_repositories GROUP BY 1, 2
		), waiting AS (SELECT r.id, r.account_id, r.host, r.repo `+waiting+`)
		SELECT w.id::text, x.repository, x.open_runs, x.landed_runs, x.run_limit
		FROM waiting w LEFT JOIN origin o ON o.host = w.host AND o.directory = w.repo
		JOIN repository_open_runs_at($1) x ON x.account_id = w.account_id AND x.repository = repository_name(w.host, w.repo, coalesce(o.url, ''))
		WHERE `+full, now)
	if err != nil {
		return nil, err
	}
	held := map[string]Hold{}
	var id string
	var h Hold
	_, err = pgx.ForEachRow(rows, []any{&id, &h.Repository, &h.Open, &h.Landed, &h.Limit}, func() error {
		held[id] = h
		return nil
	})
	return held, err
}

// At is why run, about to begin on repo (a folder on host, or a V2 run's URL), waits for its
// repository at now; nil when it does not.
func At(ctx context.Context, q querier, run, host, repo string, now time.Time) (*Hold, error) {
	return at(ctx, q, host, repo, now, `SELECT r.account_id FROM workflow_runs r JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
		WHERE r.id = $1 AND workflow_land_step(v.definition) IS NOT NULL AND workflow_run_unbegun(r) AND workflow_run_may_be_held(r)`, run)
}

// AtLaunch is At for a run of workflow that an agent launches with input, before the run is made.
func AtLaunch(ctx context.Context, q querier, workflow, title, summary, input, host, repo string, now time.Time) (*Hold, error) {
	return at(ctx, q, host, repo, now, `SELECT f.account_id FROM workflows f JOIN workflow_versions v ON v.workflow_id = f.id AND v.version = f.version
		WHERE f.id = $1 AND workflow_land_step(v.definition) IS NOT NULL AND workflow_run_carries($2, $3, $4) = ''`, workflow, title, summary, input)
}

func at(ctx context.Context, q querier, host, repo string, now time.Time, applies string, args ...any) (*Hold, error) {
	if repo == "" {
		return nil, nil // its finder is still to choose one
	}
	var account int64
	err := q.QueryRow(ctx, applies, args...).Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var h Hold
	err = q.QueryRow(ctx, `SELECT x.repository, x.open_runs, x.landed_runs, x.run_limit FROM repository_open_runs_at($4) x
		WHERE x.account_id = $1 AND x.repository = repository_name($2, $3,
			coalesce((SELECT max(o.origin_url) FROM host_repositories o WHERE o.host = $2 AND o.directory = $3), ''))
		  AND `+full, account, host, repo, now).Scan(&h.Repository, &h.Open, &h.Landed, &h.Limit)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &h, nil
}

// Record notes that run, which begins now with the switch off, would have waited. Call it before
// anything of the run begins. It works in a savepoint: a record that fails never stops a start.
func Record(ctx context.Context, tx pgx.Tx, run, host, repo string, now time.Time) error {
	return pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		h, err := At(ctx, sp, run, host, repo, now)
		if err != nil || h == nil {
			return err
		}
		return insert(ctx, sp, run, *h, false, now)
	})
}

// insert never waits for run's row: Settle inserts many, and a pass of the pool scheduler locks many runs
// at once, so each could wait for the other. One it finds locked is for the next Settle.
func insert(ctx context.Context, tx pgx.Tx, run string, h Hold, enforced bool, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO repository_limit_holds (account_id, run_id, repository, enforced, reason, open_runs, run_limit, held_at)
		SELECT account_id, id, $2, $3, $4, $5, $6, $7 FROM workflow_runs WHERE id = $1 FOR KEY SHARE SKIP LOCKED
		ON CONFLICT (run_id) WHERE released_at IS NULL DO NOTHING`, run, h.Repository, enforced, h.Reason(), h.Open, h.Limit, now)
	return err
}

// Settle brings the record up to now: with the switch on (enforce) it adds the queued runs that wait,
// and it ends each hold whose run may go, or would have gone. The runs of one repository go in the
// order they were held, each taking a place, so a run that would still wait takes none.
func Settle(ctx context.Context, db *pgxpool.Pool, enforce bool, now time.Time) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var alone bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('repository-limit-holds', 0))`).Scan(&alone); err != nil || !alone {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repository_limit_holds SET released_at = $2, release_reason = 'switched' WHERE released_at IS NULL AND enforced <> $1`, enforce, now); err != nil {
			return err
		}
		if enforce {
			held, err := Held(ctx, tx, now)
			if err != nil {
				return err
			}
			for id, h := range held {
				if err := insert(ctx, tx, id, h, true, now); err != nil {
					return err
				}
			}
		}
		return release(ctx, tx, now)
	})
}

func release(ctx context.Context, tx pgx.Tx, now time.Time) error {
	var some bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repository_limit_holds WHERE released_at IS NULL)`).Scan(&some); err != nil || !some {
		return err
	}
	// room is how many more runs the repository takes: NULL without a limit, or with no open run to count.
	rows, err := tx.Query(ctx, `SELECT h.id, h.account_id, h.repository, x.run_limit - x.open_runs,
			h.enforced AND NOT (r.status = 'queued' AND workflow_run_unbegun(r)), NOT workflow_run_may_be_held(r),
			h.enforced OR r.finished_at IS NULL
		FROM repository_limit_holds h JOIN workflow_runs r ON r.id = h.run_id
		LEFT JOIN repository_open_runs_at($1) x ON x.account_id = h.account_id AND x.repository = h.repository
		WHERE h.released_at IS NULL ORDER BY h.held_at, r.created_at, h.id`, now)
	if err != nil {
		return err
	}
	type hold struct {
		id, account                    int64
		repository                     string
		room                           *int
		started, exempt, takesPlaceNow bool
	}
	holds, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (hold, error) {
		var h hold
		return h, row.Scan(&h.id, &h.account, &h.repository, &h.room, &h.started, &h.exempt, &h.takesPlaceNow)
	})
	if err != nil {
		return err
	}
	type repository struct {
		account int64
		name    string
	}
	taken := map[repository]int{}
	for _, h := range holds {
		k := repository{h.account, h.repository}
		why := ""
		switch {
		case h.started:
			why = "started"
		case h.exempt:
			why = "exempt"
		case h.room == nil || *h.room > taken[k]:
			why = "room"
		default:
			continue
		}
		if h.takesPlaceNow && why != "started" {
			taken[k]++
		}
		if _, err := tx.Exec(ctx, `UPDATE repository_limit_holds SET released_at = $2, release_reason = $3 WHERE id = $1`, h.id, now, why); err != nil {
			return err
		}
	}
	return nil
}
