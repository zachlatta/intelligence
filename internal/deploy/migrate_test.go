package deploy

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/lead"
)

// deployRig is a database with a server that answers, a table widgets, and a release beside it.
type deployRig struct {
	t      *testing.T
	d      dbtest.DB
	old    *lead.Lead
	aside  atomic.Int32 // how often the old server stopped answering
	onto   func()       // called as it does
	v      string       // the release's version
	result chan error
}

const (
	addColumn = "ALTER TABLE widgets ADD COLUMN size int;"
	restarts  = "-- deploy: restart (the old version reads it)\n"
)

func newDeployRig(t *testing.T) *deployRig {
	t.Helper()
	g := &deployRig{t: t, d: dbtest.New(t), v: "abc1234"}
	g.exec("CREATE TABLE widgets (n int)")
	g.old = lead.New(dbtest.Pool(t, g.d))
	g.old.OnAside(func(aside bool) {
		if aside {
			g.aside.Add(1)
			if g.onto != nil {
				g.onto()
			}
		}
	})
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { g.old.Run(ctx); close(ended) }()
	t.Cleanup(func() { stop(); <-ended })
	g.until("the old server leads", func() bool { return g.old.State() == lead.Leading })
	return g
}

func (g *deployRig) exec(sql string) {
	g.t.Helper()
	if _, err := g.d.Owner.Exec(context.Background(), sql); err != nil {
		g.t.Fatal(err)
	}
}

func (g *deployRig) one(sql string) (s string) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(context.Background(), sql).Scan(&s); err != nil {
		g.t.Fatal(err)
	}
	return s
}

func (g *deployRig) until(what string, ok func() bool) {
	g.t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			g.t.Fatalf("never: %s", what)
		}
	}
}

// dump is a session that holds widgets as pg_dump does, until the returned function commits it. That
// fails when somebody ended the session.
func (g *deployRig) dump(app string) (end func()) {
	cfg, err := pgx.ParseConfig(g.d.OwnerURL)
	if err != nil {
		g.t.Error(err)
		return func() {}
	}
	cfg.RuntimeParams["application_name"] = app
	c, err := pgx.ConnectConfig(context.Background(), cfg)
	if err == nil {
		_, err = c.Exec(context.Background(), "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; LOCK TABLE widgets IN ACCESS SHARE MODE")
	}
	if err != nil {
		g.t.Error(err)
		return func() {}
	}
	return func() {
		g.t.Helper()
		if _, err := c.Exec(context.Background(), "COMMIT"); err != nil {
			g.t.Errorf("the dump was cut short: %v", err)
		}
		_ = c.Close(context.Background())
	}
}

// release starts a server with these migrations, 20990101T0000_m and on.
func (g *deployRig) release(most time.Duration, sqls ...string) {
	g.t.Helper()
	dir := fstest.MapFS{}
	for i, sql := range sqls {
		dir[fmt.Sprintf("209901%02dT0000_m.sql", i+1)] = &fstest.MapFile{Data: []byte(sql)}
	}
	p, v := dbtest.Pool(g.t, g.d), g.v
	g.result = make(chan error, 1)
	ctx := g.t.Context()
	go func() {
		leads := lead.New(p)
		defer leads.Close()
		g.result <- migrate(ctx, p, leads, v, dir, db.Patience{Most: most, Poll: 50 * time.Millisecond})
	}()
}

// waits checks that the release waits for the dump for a while, as the old server answers at once.
func (g *deployRig) waits() {
	g.t.Helper()
	g.until("the release waits", func() bool {
		select {
		case err := <-g.result:
			g.t.Fatalf("the release did not wait: %v", err)
		default:
		}
		return g.one("SELECT count(*)::text FROM deploy_waits WHERE version = 'abc1234' AND status = 'waiting'") == "1"
	})
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		start := time.Now()
		g.one("SELECT count(*)::text FROM widgets")
		if d := time.Since(start); d > 500*time.Millisecond {
			g.t.Errorf("a read of the old server's took %v", d)
		}
	}
	select {
	case err := <-g.result:
		g.t.Fatalf("the release did not wait for the dump to end: %v", err)
	default:
	}
}

func (g *deployRig) ends() error {
	g.t.Helper()
	select {
	case err := <-g.result:
		return err
	case <-time.After(30 * time.Second):
		g.t.Fatal("the release did not end")
		return nil
	}
}

func (g *deployRig) migrated() {
	g.t.Helper()
	if err := g.ends(); err != nil {
		g.t.Fatalf("the release failed: %v", err)
	}
	if n := g.one("SELECT count(*)::text FROM information_schema.columns WHERE table_name = 'widgets' AND column_name = 'size'"); n != "1" {
		g.t.Error("the migration did not run")
	}
}

func TestAReleaseWaitsForADumpAndThenMigrates(t *testing.T) {
	t.Parallel()
	g := newDeployRig(t)
	end := g.dump("pg_dump")
	g.release(time.Minute, addColumn)
	g.waits()
	end()
	g.migrated()
	if g.aside.Load() != 0 || g.old.State() != lead.Leading {
		t.Error("the old server stopped answering")
	}
	if s := g.one("SELECT status FROM deploy_waits"); s != "over" {
		t.Errorf("the wait is %q after it", s)
	}
}

// The dump starts after the release found the table in use by something else.
func TestAReleaseWaitsForADumpThatStartsAsItMigrates(t *testing.T) {
	t.Parallel()
	g := newDeployRig(t)
	read := g.dump("something else")
	g.release(time.Minute, addColumn)
	g.until("the migration waits for the table", func() bool {
		return g.one("SELECT count(*)::text FROM pg_locks WHERE relation = 'widgets'::regclass AND NOT granted") == "1"
	})
	end := make(chan func(), 1)
	go func() { end <- g.dump("pg_dump") }()
	stop := <-end
	read()
	g.waits()
	stop()
	g.migrated()
}

func TestAReleaseGivesUpOnAStuckDump(t *testing.T) {
	t.Parallel()
	g := newDeployRig(t)
	end := g.dump("pg_dump")
	g.release(time.Second, addColumn)
	if err := g.ends(); err == nil || !strings.Contains(err.Error(), "pg_dump") || !strings.Contains(err.Error(), "deploy again") {
		t.Fatalf("a stuck dump: %v; want an error that names it and says what to do", err)
	}
	if s := g.one("SELECT status || ': ' || detail FROM deploy_waits"); !strings.HasPrefix(s, "gave_up: ") || !strings.Contains(s, "pg_dump") {
		t.Errorf("the wait says %q", s)
	}
	// its container's restart policy starts it again: no new wait
	g.release(time.Hour, addColumn)
	if err := g.ends(); err == nil || !strings.Contains(err.Error(), "pg_dump") {
		t.Fatalf("started again: %v", err)
	}
	end() // nobody cut it short
	if g.old.State() != lead.Leading || g.aside.Load() != 0 {
		t.Error("the old server stopped answering")
	}
	g.release(time.Hour, addColumn)
	g.migrated()
}

func TestAReleaseWithoutMigrationsNeverWaits(t *testing.T) {
	t.Parallel()
	g := newDeployRig(t)
	end := g.dump("pg_dump")
	start := time.Now()
	g.release(time.Minute)
	if err := g.ends(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("it took %v", d)
	}
	// nor does one that takes nothing the dump holds
	g.release(time.Minute, "CREATE TABLE gadgets (n int);")
	if err := g.ends(); err != nil {
		t.Fatal(err)
	}
	if n := g.one("SELECT count(*)::text FROM deploy_waits"); n != "0" {
		t.Errorf("%s waits", n)
	}
	end()
}

func TestTheOldServerNeverStepsAsideDuringADump(t *testing.T) {
	t.Parallel()
	g := newDeployRig(t)
	end := g.dump("pg_dump")
	g.release(time.Minute, restarts+addColumn)
	g.waits()
	if g.aside.Load() != 0 || g.old.State() != lead.Leading {
		t.Fatal("the old server stepped aside while the dump ran")
	}
	end()
	g.migrated()
	if n := g.aside.Load(); n != 1 {
		t.Errorf("the old server stepped aside %d times, want once", n)
	}
}

// The dump starts after the release looked, as the old server steps aside: it answers again at once.
func TestTheOldServerComesBackForADumpThatStartsAsItStepsAside(t *testing.T) {
	t.Parallel()
	g := newDeployRig(t)
	ends := make(chan func(), 1)
	g.onto = func() {
		if g.aside.Load() == 1 {
			ends <- g.dump("pg_dump")
		}
	}
	g.release(time.Minute, restarts+addColumn)
	var end func()
	select {
	case end = <-ends:
	case <-time.After(30 * time.Second):
		t.Fatal("the old server did not step aside")
	}
	g.until("the old server answers again", func() bool { return g.old.State() == lead.Leading })
	g.waits()
	if n := g.one("SELECT count(*)::text FROM deploy_restarts"); n != "0" {
		t.Errorf("%s tries on record: the server would not try again", n)
	}
	end()
	g.migrated()
	if n := g.one("SELECT count(*)::text FROM deploy_restarts"); n != "1" {
		t.Errorf("%s tries on record, want 1", n)
	}
}

// The first copies a table that the old server writes, for the second to stop or to wait.
const copies = restarts + "CREATE TABLE gadgets AS SELECT * FROM widgets;"

// nothingCopied checks that the old server answers on the tables it knows, and has it write there.
func (g *deployRig) nothingCopied() {
	g.t.Helper()
	g.until("the old server answers again", func() bool { return g.old.State() == lead.Leading })
	if s := g.one("SELECT coalesce(to_regclass('gadgets')::text, 'none') || ' ' || (SELECT count(*) FROM schema_migrations WHERE version LIKE '2099%')"); s != "none 0" {
		g.t.Errorf("of the migrations that did not all go in, this stayed: %s", s)
	}
	g.exec("INSERT INTO widgets VALUES (7)")
}

func (g *deployRig) copied() {
	g.t.Helper()
	g.migrated()
	if s := g.one("SELECT coalesce(string_agg(n::text, ' '), 'nothing') FROM gadgets"); s != "7" {
		g.t.Errorf("the copy has %s, want what the old server wrote before this release: 7", s)
	}
}

// When one of a release's migrations stops, the old server goes on, so none of them may stay: one that copies a
// table never runs again, and would miss what the old server writes from then on.
func TestAReleaseThatStopsHalfwayChangesNothing(t *testing.T) {
	t.Parallel()
	g := newDeployRig(t)
	g.exec("CREATE TABLE bad AS SELECT 1 AS n")
	second := restarts + addColumn + "DO $$ BEGIN IF EXISTS (SELECT 1 FROM bad) THEN RAISE EXCEPTION 'a difference'; END IF; END $$;"
	g.release(time.Minute, copies, second)
	if err := g.ends(); err == nil || !strings.Contains(err.Error(), "20990102T0000_m") || !strings.Contains(err.Error(), "a difference") {
		t.Fatalf("the release: %v; want the error of the second migration", err)
	}
	g.nothingCopied()
	g.exec("DELETE FROM bad")
	g.v = "abc1235"
	g.release(time.Minute, copies, second)
	g.copied()
}

// The same for a dump that starts after the first one ran.
func TestAReleaseThatADumpStopsHalfwayChangesNothing(t *testing.T) {
	t.Parallel()
	g := newDeployRig(t)
	g.release(time.Minute, copies+"SELECT pg_sleep(1);", restarts+addColumn)
	g.until("the first migration runs", func() bool {
		return g.one("SELECT count(*)::text FROM pg_stat_activity WHERE datname = current_database() AND wait_event = 'PgSleep'") == "1"
	})
	end := g.dump("pg_dump")
	g.waits()
	g.nothingCopied()
	end()
	g.copied()
}
