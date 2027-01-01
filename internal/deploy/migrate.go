// Package deploy is what a new server does to the database as it starts, beside the one that answers.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/lead"
)

// patience is how long a release waits for a database dump. The deploy tool has to wait longer than that for
// the new server's health (deploy/proxy/README.md), and a deploy's verification longer than that and the
// build (deploy_timeout in .intelligence/gates.yaml).
var patience = db.Patience{Most: 20 * time.Minute, Poll: 2 * time.Second}

// Migrate brings the database up to date with version's migrations. leads is the new server's.
func Migrate(ctx context.Context, owner *pgxpool.Pool, leads *lead.Lead, version string) error {
	return migrate(ctx, owner, leads, version, db.Migrations(), patience)
}

// migrate brings the database up to date. When a database dump holds up a migration, it waits for the dump
// to end and goes on, for as long as patience has it, while the server that answers does so as before.
// Every deploy comes through here, whoever asked for it, and whenever the dump began.
func migrate(ctx context.Context, owner *pgxpool.Pool, leads *lead.Lead, v string, dir fs.FS, patience db.Patience) error {
	server, err := os.Hostname()
	if err != nil {
		return err
	}
	for {
		err := migrateNow(ctx, owner, leads, server, v, dir)
		if !errors.Is(err, db.ErrDump) {
			return err
		}
		log.Printf("migrate: %v", err)
		if err := db.WaitForDump(ctx, owner, server, v, patience); err != nil {
			return err
		}
	}
}

// migrateNow is migrate up to the first migration that a dump holds up (db.ErrDump). While another server
// answers on the database, each migration may hold its locks only briefly (db.MigrateBeside). One marked
// `-- deploy: restart` has that server step aside first, and nothing answers until this one does. When one of
// the migrations then fails, that server goes on, so they all go in or none does (db.MigrateTogether).
// It steps aside once for each new server: a container's restart policy starts the one that failed again at
// once, and that must not take the running server down each time. It does not step aside while a dump
// runs. For one that begins as it does, it comes back, and that does not count as its one time.
func migrateNow(ctx context.Context, owner *pgxpool.Pool, leads *lead.Lead, server, v string, dir fs.FS) error {
	restart, err := db.PendingRestart(ctx, owner, dir)
	if err != nil {
		return err
	}
	if len(restart) > 0 {
		tried, err := db.RestartTried(ctx, owner, server, v)
		if err != nil {
			return err
		}
		if tried {
			answers, err := leaderReturns(ctx, owner)
			if err != nil {
				return err
			}
			if answers {
				return fmt.Errorf("this server has failed at %s before, so the one that answers is left to go on: deploy again to try again", strings.Join(restart, ", "))
			}
		}
		if err := noDump(ctx, owner); err != nil {
			return err
		}
		try, err := db.RecordRestart(ctx, owner, server, v, restart)
		if err != nil {
			return err
		}
		log.Printf("migrate: the server that answers steps aside for %s", strings.Join(restart, ", "))
		bounded, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if err := leads.TakeOver(bounded); err != nil {
			return err
		}
		if err = noDump(ctx, owner); err == nil {
			err = db.MigrateTogether(ctx, owner, dir)
		}
		if errors.Is(err, db.ErrDump) {
			leads.Close() // the server that stepped aside answers again
			if err := db.ForgetRestart(ctx, owner, try); err != nil {
				return err
			}
		}
		return err
	}
	beside, err := lead.Other(ctx, owner)
	if err != nil {
		return err
	}
	if beside {
		return db.MigrateBeside(ctx, owner, dir)
	}
	return db.MigrateAlone(ctx, owner, dir)
}

// noDump is db.ErrDump while a dump runs.
func noDump(ctx context.Context, owner *pgxpool.Pool) error {
	running, err := db.DumpRunning(ctx, owner)
	if err == nil && running {
		return db.ErrDump
	}
	return err
}

// leaderReturns waits a while for a server to lead: one that stepped aside takes a moment to go on
// after the one it did so for has failed.
func leaderReturns(ctx context.Context, owner *pgxpool.Pool) (bool, error) {
	for try := 0; ; try++ {
		leads, err := lead.Other(ctx, owner)
		if err != nil || leads || try == 40 {
			return leads, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
