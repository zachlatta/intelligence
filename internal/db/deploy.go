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
func PendingRestart(ctx context.Context, p *pgxpool.Pool) ([]string, error) {
	return pendingRestart(ctx, p, migrationDir())
}

func pendingRestart(ctx context.Context, p *pgxpool.Pool, dir fs.FS) ([]string, error) {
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

// RecordRestart notes that server is about to have the running one step aside for migrations.
func RecordRestart(ctx context.Context, p *pgxpool.Pool, server, version string, migrations []string) error {
	if made, err := restartsMade(ctx, p); err != nil || !made {
		return err
	}
	_, err := p.Exec(ctx, "INSERT INTO deploy_restarts (server, version, migrations) VALUES ($1, $2, $3)", server, version, migrations)
	return err
}

// restartsMade is false only on a database from before the table, where no server leads either.
func restartsMade(ctx context.Context, p *pgxpool.Pool) (made bool, err error) {
	err = p.QueryRow(ctx, "SELECT to_regclass('public.deploy_restarts') IS NOT NULL").Scan(&made)
	return made, err
}

const (
	// besideLimit is the longest one migration may take beside a server that answers: what it locks
	// is held for that long, and that server's requests wait.
	besideLimit = 10 * time.Second
	// besideLockWait is how long it waits for a table in use. Everything that comes after it on that
	// table waits behind it, so it gives up soon and tries again, besideLockTries times.
	besideLockWait  = time.Second
	besideLockTries = 30
)

// MigrateBeside is Migrate while another server answers on the same database. A migration that
// takes longer than besideLimit is undone, and is an error.
func MigrateBeside(ctx context.Context, p *pgxpool.Pool) error {
	return migrateWithin(ctx, p, migrationDir(), besideLimit)
}

// apply runs one migration and records it. A limit bounds how long it may take, and its waits for
// locks; zero is none.
func apply(ctx context.Context, conn *pgxpool.Conn, version, sql string, limit time.Duration) error {
	for try := 1; ; try++ {
		err := applyOnce(ctx, conn, version, sql, limit)
		var pg *pgconn.PgError
		busy := errors.As(err, &pg) && (pg.Code == "55P03" || pg.Code == "40P01") // lock_not_available, deadlock_detected
		if limit == 0 || !busy || try == besideLockTries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(besideLockWait / 2):
		}
	}
}

func applyOnce(ctx context.Context, conn *pgxpool.Conn, version, sql string, limit time.Duration) error {
	bounded := ctx
	if limit > 0 {
		var cancel context.CancelFunc
		bounded, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	err := pgx.BeginFunc(bounded, conn, func(tx pgx.Tx) error {
		if limit > 0 {
			if _, err := tx.Exec(bounded, fmt.Sprintf("SET LOCAL lock_timeout = %d", besideLockWait.Milliseconds())); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(bounded, sql); err != nil {
			return err
		}
		_, err := tx.Exec(bounded, "INSERT INTO schema_migrations (version) VALUES ($1)", version)
		return err
	})
	if err != nil && ctx.Err() == nil && bounded.Err() != nil {
		return fmt.Errorf("it took more than %v while the server before this one answers, so it was undone: make it shorter, or mark it `-- deploy: restart (why)`: %w", limit, err)
	}
	return err
}
