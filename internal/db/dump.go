package db

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A dump (pg_dump, the nightly backup) holds every table in one transaction until it ends, in ACCESS
// SHARE mode: reads and writes go on beside it, and an ALTER TABLE cannot. It may take many minutes. A
// release whose migration needs such a table waits for the dump here, holding nothing, so that the
// server before it answers as ever. The dump itself is never touched.

// ErrDump is a migration that a running dump holds up. Nothing of that migration was kept.
var ErrDump = errors.New("a database dump (pg_dump) holds the tables")

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// DumpRunning says whether pg_dump is at work on the database. It goes by the name that pg_dump gives
// its sessions, which every role may read.
func DumpRunning(ctx context.Context, q rowQuerier) (running bool, err error) {
	err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
		WHERE datname = current_database() AND application_name = 'pg_dump')`).Scan(&running)
	return running, err
}

// Patience is how long a release waits for dumps in all, and how often it looks.
type Patience struct{ Most, Poll time.Duration }

// What deploy_waits.status says.
const (
	waitWaiting = "waiting"
	waitOver    = "over"
	waitGaveUp  = "gave_up"
	waitStopped = "stopped"
)

// WaitForDump returns once no dump runs, or with an error when patience ends. The time counts from the
// first wait of server at version, so a container that is started again after it gave up waits no
// longer. deploy_waits says meanwhile what the release waits for.
func WaitForDump(ctx context.Context, p *pgxpool.Pool, server, version string, patience Patience) error {
	until, err := beginWait(ctx, p, server, version, patience.Most)
	if err != nil {
		return err
	}
	log.Printf("migrate: waiting for a database dump (pg_dump) to end, until %s at the latest", until.UTC().Format(time.RFC3339))
	for {
		running, err := DumpRunning(ctx, p)
		switch {
		case ctx.Err() != nil:
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			noteWait(last, p, server, version, waitStopped, "it was told to stop while it waited for a database dump (pg_dump) to end, so it did not go live. "+
				"The deploy tool may allow a new server too little time to become healthy")
			return ctx.Err()
		case err != nil:
			return err
		case !running:
			log.Print("migrate: the database dump ended")
			noteWait(ctx, p, server, version, waitOver, "the database dump ended")
			return nil
		case !time.Now().Before(until):
			why := fmt.Sprintf("a database dump (pg_dump) still ran after %v, so the migrations could not, and this version did not go live. "+
				"See whether the backup is stuck, then deploy again", patience.Most)
			noteWait(ctx, p, server, version, waitGaveUp, why)
			return errors.New(why)
		}
		noteWait(ctx, p, server, version, waitWaiting, waitingDetail(until))
		select {
		case <-ctx.Done():
		case <-time.After(patience.Poll):
		}
	}
}

func waitingDetail(until time.Time) string {
	return "it waits for a database dump (pg_dump) to end before its migrations, until " + until.UTC().Format(time.RFC3339) + " at the latest"
}

// beginWait records the wait, and returns when it has to end.
func beginWait(ctx context.Context, p *pgxpool.Pool, server, version string, most time.Duration) (time.Time, error) {
	until := time.Now().Add(most)
	made, err := waitsMade(ctx, p)
	if err != nil || !made {
		return until, err
	}
	err = p.QueryRow(ctx, `INSERT INTO deploy_waits (server, version, status, detail, until) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (server, version) DO UPDATE SET status = excluded.status, seen_at = now() RETURNING until`,
		server, version, waitWaiting, waitingDetail(until), until).Scan(&until)
	return until, err
}

// noteWait only tells others: the release goes on without it.
func noteWait(ctx context.Context, p *pgxpool.Pool, server, version, status, detail string) {
	made, err := waitsMade(ctx, p)
	if err == nil && made {
		_, err = p.Exec(ctx, "UPDATE deploy_waits SET status = $3, detail = $4, seen_at = now() WHERE server = $1 AND version = $2", server, version, status, detail)
	}
	if err != nil {
		log.Printf("migrate: could not record the wait for the dump: %v", err)
	}
}

// waitsMade is false only while the migration that makes the table is itself to come.
func waitsMade(ctx context.Context, p *pgxpool.Pool) (made bool, err error) {
	err = p.QueryRow(ctx, "SELECT to_regclass('public.deploy_waits') IS NOT NULL").Scan(&made)
	return made, err
}

// DeployWait says, for people, what holds up the newest release: that it waits for a dump now, or that it
// did not go live for one after since. It is "" when nothing does.
func DeployWait(ctx context.Context, q rowQuerier, since time.Time) (string, error) {
	var version, detail string
	// a server that waits writes every few seconds, so an older word of it is of one that was killed
	err := q.QueryRow(ctx, `SELECT version, detail FROM (SELECT * FROM deploy_waits ORDER BY seen_at DESC LIMIT 1) w
		WHERE status = 'waiting' AND seen_at > now() - interval '30 seconds' OR status IN ('gave_up', 'stopped') AND seen_at > $1`, since).Scan(&version, &detail)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(version) > 12 {
		version = version[:12]
	}
	return fmt.Sprintf("The new version %s is not live yet: %s.", version, detail), nil
}
