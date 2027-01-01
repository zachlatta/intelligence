package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A deploy starts the new server while the old one still answers, and the new one migrates as it
// starts. So a migration must leave the old version working: it adds, and holds no lock for long.
// One that cannot says so with a mark, on a line of its own:
//
//	-- deploy: restart (why)   the old server stops answering before it runs
//	-- deploy: overlap (why)   the check (runner.OverlapProblems, in preflight) is wrong about it
const (
	DeployRestart = "restart"
	DeployOverlap = "overlap"
)

var deployMark = regexp.MustCompile(`(?im)^[ \t]*--[ \t]*deploy:[ \t]*(restart|overlap)[ \t]*\(([^()\r\n]*[^()\s][^()\r\n]*)\)[ \t]*$`)

// DeployMark is a migration's mark and the reason it gives; "" with none, or without a reason.
func DeployMark(sql string) (mode, why string) {
	m := deployMark.FindStringSubmatch(sql)
	if m == nil {
		return "", ""
	}
	return strings.ToLower(m[1]), strings.TrimSpace(m[2])
}

// PendingRestart names the migrations not applied yet that no older server may run beside.
func PendingRestart(ctx context.Context, p *pgxpool.Pool, dir fs.FS) ([]string, error) {
	names, err := migrationNames(dir)
	if err != nil {
		return nil, err
	}
	applied := map[string]bool{}
	var migrated bool
	if err := p.QueryRow(ctx, "SELECT to_regclass('public.schema_migrations') IS NOT NULL").Scan(&migrated); err != nil {
		return nil, err
	}
	if migrated {
		rows, err := p.Query(ctx, "SELECT version FROM schema_migrations")
		if err != nil {
			return nil, err
		}
		versions, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			applied[v] = true
		}
	}
	var out []string
	for _, name := range names {
		version := strings.TrimSuffix(name, ".sql")
		if applied[version] {
			continue
		}
		sql, err := fs.ReadFile(dir, name)
		if err != nil {
			return nil, err
		}
		if mode, _ := DeployMark(string(sql)); mode == DeployRestart {
			out = append(out, version)
		}
	}
	return out, nil
}

// RestartTried says whether server, running version, has had the running server step aside before.
// Both are the same when a container is started again after it failed.
func RestartTried(ctx context.Context, p *pgxpool.Pool, server, version string) (tried bool, err error) {
	if made, err := restartsMade(ctx, p); err != nil || !made {
		return false, err
	}
	err = p.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM deploy_restarts WHERE server = $1 AND version = $2)", server, version).Scan(&tried)
	return tried, err
}

// RecordRestart notes that server is about to have the running one step aside for migrations. The try it
// returns is for ForgetRestart; 0 is none on record.
func RecordRestart(ctx context.Context, p *pgxpool.Pool, server, version string, migrations []string) (try int64, err error) {
	if made, err := restartsMade(ctx, p); err != nil || !made {
		return 0, err
	}
	err = p.QueryRow(ctx, "INSERT INTO deploy_restarts (server, version, migrations) VALUES ($1, $2, $3) RETURNING id", server, version, migrations).Scan(&try)
	return try, err
}

// ForgetRestart takes back a try that a dump held up: the server may have the running one step aside again.
func ForgetRestart(ctx context.Context, p *pgxpool.Pool, try int64) error {
	if try == 0 {
		return nil
	}
	_, err := p.Exec(ctx, "DELETE FROM deploy_restarts WHERE id = $1", try)
	return err
}

// restartsMade is false only on a database from before the table, where no server leads either.
func restartsMade(ctx context.Context, p *pgxpool.Pool) (made bool, err error) {
	err = p.QueryRow(ctx, "SELECT to_regclass('public.deploy_restarts') IS NOT NULL").Scan(&made)
	return made, err
}

// pace is how a migration goes about its locks. The zero one waits for each as long as it takes, and
// tries once.
type pace struct {
	limit time.Duration // the longest one migration may take; 0: as long as it does
	// lockWait is how long it waits for a table in use. Everything that comes after it on that table
	// waits behind it, so it gives up soon and tries again, lockTries times in all.
	lockWait time.Duration
	together bool // all that is pending is one transaction
}

const lockTries = 30

var (
	// beside a server that answers: what a migration locks is held for its limit at most, and that
	// server's requests wait.
	beside = pace{limit: 10 * time.Second, lockWait: time.Second}
	// alone, no request waits, and a dump that began just before is soon found to hold the table.
	alone = pace{lockWait: 3 * time.Second}
	// the same, for a server that stepped aside and goes on when one of the migrations fails.
	together = pace{lockWait: alone.lockWait, together: true}
)

// MigrateBeside applies dir's migrations while another server answers on the same database. One that
// takes longer than its limit is undone, and is an error. One that a dump holds up is ErrDump.
func MigrateBeside(ctx context.Context, p *pgxpool.Pool, dir fs.FS) error {
	return migrateWithin(ctx, p, dir, beside)
}

// MigrateAlone applies dir's migrations while no other server answers. One that a dump holds up is ErrDump.
func MigrateAlone(ctx context.Context, p *pgxpool.Pool, dir fs.FS) error {
	return migrateWithin(ctx, p, dir, alone)
}

// MigrateTogether is MigrateAlone in one transaction, for when another server stepped aside: all of dir's
// migrations go in, or none does. That server goes on when one fails, or when a dump holds one up (ErrDump). It
// then finds its tables as they were, and a migration that copies one takes what it still writes there.
func MigrateTogether(ctx context.Context, p *pgxpool.Pool, dir fs.FS) error {
	return migrateWithin(ctx, p, dir, together)
}

type migration struct{ version, sql string }

// apply runs migrations in one transaction and records them, at pace by.
func apply(ctx context.Context, conn *pgxpool.Conn, ms []migration, by pace) error {
	for try := 1; ; try++ {
		err := applyOnce(ctx, conn, ms, by)
		var pg *pgconn.PgError
		busy := errors.As(err, &pg) && (pg.Code == "55P03" || pg.Code == "40P01") // lock_not_available, deadlock_detected
		if by.lockWait == 0 || !busy {
			return err
		}
		// not tried again beside a dump: each try holds up that table's other users, and all would fail
		if dump, derr := DumpRunning(ctx, conn); derr != nil {
			return errors.Join(err, derr)
		} else if dump {
			return fmt.Errorf("%w: %w", ErrDump, err)
		}
		if try == lockTries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(by.lockWait / 2):
		}
	}
}

func applyOnce(ctx context.Context, conn *pgxpool.Conn, ms []migration, by pace) error {
	bounded := ctx
	if by.limit > 0 {
		var cancel context.CancelFunc
		bounded, cancel = context.WithTimeout(ctx, by.limit)
		defer cancel()
	}
	at := ms[0].version
	err := pgx.BeginFunc(bounded, conn, func(tx pgx.Tx) error {
		if by.lockWait > 0 {
			if _, err := tx.Exec(bounded, fmt.Sprintf("SET LOCAL lock_timeout = %d", by.lockWait.Milliseconds())); err != nil {
				return err
			}
		}
		for _, m := range ms {
			at = m.version
			if _, err := tx.Exec(bounded, m.sql); err != nil {
				return err
			}
			if _, err := tx.Exec(bounded, "INSERT INTO schema_migrations (version) VALUES ($1)", m.version); err != nil {
				return err
			}
			if by.together {
				// what waits for the commit runs now: the next one could not alter a table with a trigger that waits
				if _, err := tx.Exec(bounded, "SET CONSTRAINTS ALL IMMEDIATE; SET CONSTRAINTS ALL DEFERRED"); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err == nil {
		return nil
	}
	if ctx.Err() == nil && bounded.Err() != nil {
		err = fmt.Errorf("it took more than %v while the server before this one answers, so it was undone: make it shorter, or mark it `-- deploy: restart (why)`: %w", by.limit, err)
	}
	return fmt.Errorf("migration %s: %w", at, err)
}
