package dbtest

// Room on the test server's disk. It is a small tmpfs, and one full suite and the tests of a few
// other runs, each on migrations of its own, can want more databases at once than it holds, all of
// them in use. A full disk fails more than the CREATE DATABASE that filled it: every write of every
// other test, and Postgres itself once its write-ahead log finds no room. So a database is only
// made while a reserve stays free, and otherwise the test waits for one.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// databaseBytes is more than a test database takes: 26 MB when made, 34 at most after a suite.
	databaseBytes = 40 << 20
	// maxReserve is what stays free on a disk of 4 GB or more, and an eighth on a smaller one: for
	// what the tests going write and the write-ahead log.
	maxReserve = 512 << 20

	minPause = 50 * time.Millisecond
	maxPause = time.Second
	// spacePatience is how long a test waits for room. Below the 10 minutes go test gives a package.
	spacePatience = 5 * time.Minute
)

type diskSpace struct{ free, total int64 }

// noRoom is the error of a database not made because the reserve would not stay free.
type noRoom struct{ diskSpace }

func (e noRoom) Error() string {
	return fmt.Sprintf("the test Postgres has %d of %d MB free, too little for another database", e.free>>20, e.total>>20)
}

// outOfSpace says whether err is a full disk's: this package's own or Postgres's.
func outOfSpace(err error) bool {
	var full noRoom
	var pg *pgconn.PgError
	return errors.As(err, &full) || errors.As(err, &pg) && (pg.Code == "53100" || strings.Contains(pg.Message, "No space left on device"))
}

// diskOf asks the server itself how much room its data directory has, since that is in a container
// of its own. It takes about 3 ms. False where the server has no df to run.
func diskOf(ctx context.Context, admin *pgx.Conn) (diskSpace, bool) {
	var line string
	err := pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "CREATE TEMP TABLE IF NOT EXISTS dbtest_df (line text) ON COMMIT DELETE ROWS"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "COPY dbtest_df FROM PROGRAM 'df -Pk .'"); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "SELECT line FROM dbtest_df WHERE line NOT LIKE 'Filesystem%' LIMIT 1").Scan(&line)
	})
	if outOfSpace(err) {
		return diskSpace{}, true
	}
	f := strings.Fields(line)
	if err != nil || len(f) < 4 {
		return diskSpace{}, false
	}
	total, err1 := strconv.ParseInt(f[1], 10, 64)
	free, err2 := strconv.ParseInt(f[3], 10, 64)
	return diskSpace{free << 10, total << 10}, err1 == nil && err2 == nil
}

// promiseClass is the class of the advisory locks that say a session was promised room for one
// database and is still making it. No slot's class is negative.
const promiseClass int32 = -1

// withRoom runs create, which makes one database, if the disk has room for it. Looking and taking
// are one step for every process on the server: under the cleanup's lock it takes a promise, which
// the others count as a whole database until create returns and its files are on the disk. So they
// make theirs side by side, a template as it migrates too, and a killed process's promise ends with
// its session.
//
// Locks go slot, template, cleanup, promise. Who has the cleanup's lock only ever tries the slots'
// and templates' and never waits for room with it, so nobody waits in a circle.
func (sp *slotPool) withRoom(ctx context.Context, admin *pgx.Conn, urgent bool, create func() error) error {
	if err := sp.promise(ctx, admin, urgent); err != nil {
		return err
	}
	defer admin.Exec(context.Background(), "SELECT pg_advisory_unlock($1::int, pg_backend_pid())", promiseClass) //nolint:errcheck
	return create()
}

func (sp *slotPool) promise(ctx context.Context, admin *pgx.Conn, urgent bool) error {
	if _, err := admin.Exec(ctx, "SELECT pg_advisory_lock($1)", gcLockKey); err != nil {
		return err
	}
	defer admin.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", gcLockKey) //nolint:errcheck
	if err := sp.makeRoom(ctx, admin, urgent); err != nil {
		return err
	}
	_, err := admin.Exec(ctx, "SELECT pg_advisory_lock($1::int, pg_backend_pid())", promiseClass)
	return err
}

// makeRoom checks that the disk has room for another database, those promised and the reserve, and
// otherwise drops every database nobody holds, of any version. If all are held it returns noRoom.
// With urgent half the reserve is enough: a process with no database yet must get one, or it never
// ends.
func (sp *slotPool) makeRoom(ctx context.Context, admin *pgx.Conn, urgent bool) error {
	for tidied := false; ; tidied = true {
		// Before the disk: a promise that ends in between is then counted twice, not missed.
		var promised int64
		if err := admin.QueryRow(ctx, `SELECT count(*) FROM pg_locks
			WHERE locktype = 'advisory' AND objsubid = 2 AND classid = $1::int::oid`, promiseClass).Scan(&promised); err != nil {
			return err
		}
		d, ok := sp.disk(ctx, admin)
		d.free -= promised * databaseBytes
		reserve := min(d.total/8, maxReserve)
		if urgent {
			reserve /= 2
		}
		if !ok || d.free >= databaseBytes+reserve {
			return nil
		}
		if tidied {
			return noRoom{d}
		}
		dropUnheld(ctx, admin)
	}
}

// dropUnheld drops every database no process holds, this version's too, and lets Postgres remove
// the part of its write-ahead log it no longer needs.
func dropUnheld(ctx context.Context, admin *pgx.Conn) {
	dropStaleVersions(ctx, admin, "")
	var wal int64
	if err := admin.QueryRow(ctx, "SELECT coalesce(sum(size), 0)::bigint FROM pg_ls_waldir()").Scan(&wal); err == nil && wal > 128<<20 {
		_, _ = admin.Exec(ctx, "CHECKPOINT")
	}
}

// acquire returns a clean database for one test: one the process has free, or else one it opens.
// While the server's disk has no room for another it waits, for a test of this process to give one
// back or for another process to end.
func (sp *slotPool) acquire(ctx context.Context) (*slot, error) {
	began, pause := time.Now(), minPause
	for {
		if s := sp.takeFree(); s != nil {
			return s, nil
		}
		waited := time.Since(began)
		s, err := sp.open(ctx, waited > sp.patience/5)
		if err == nil || !outOfSpace(err) {
			return s, err
		}
		if waited >= sp.patience {
			return nil, fmt.Errorf("waited %s for room: %w", waited.Round(time.Second), err)
		}
		timer := time.NewTimer(pause)
		select {
		case <-sp.freed:
		case <-timer.C:
			pause = min(2*pause, maxPause)
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		timer.Stop()
	}
}

func (sp *slotPool) takeFree() *slot {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	n := len(sp.free)
	if n == 0 {
		return nil
	}
	s := sp.free[n-1]
	sp.free = sp.free[:n-1]
	if n > 1 {
		sp.gaveBack() // one more test can go on
	}
	return s
}

// gaveBack wakes a test that waits for room.
func (sp *slotPool) gaveBack() {
	select {
	case sp.freed <- struct{}{}:
	default:
	}
}
