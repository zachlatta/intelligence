package dbtest

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/db"
)

// testingT is the name of fn's *testing.T parameter, if fn is a test.
func testingT(fn *ast.FuncDecl) string {
	params := fn.Type.Params.List
	if len(params) != 1 || len(params[0].Names) != 1 {
		return ""
	}
	star, ok := params[0].Type.(*ast.StarExpr)
	if !ok {
		return ""
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "T" {
		return ""
	}
	if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "testing" {
		return ""
	}
	return params[0].Names[0].Name
}

// callsParallel reports whether fn's first statement is t.Parallel().
func callsParallel(fn *ast.FuncDecl, t string) bool {
	if fn.Body == nil || len(fn.Body.List) == 0 {
		return false
	}
	stmt, ok := fn.Body.List[0].(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := stmt.X.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Parallel" {
		return false
	}
	recv, ok := sel.X.(*ast.Ident)
	return ok && recv.Name == t
}

func notParallel(fn *ast.FuncDecl) bool {
	if fn.Doc == nil {
		return false
	}
	for _, line := range strings.Split(fn.Doc.Text(), "\n") {
		if strings.HasPrefix(line, "Not parallel:") {
			return true
		}
	}
	return false
}

// TestParallelCheckReadsTestsAndOptOuts: the check above accepts a test whose first statement is
// t.Parallel() on its own *testing.T, or whose doc comment has a "Not parallel:" line, and no other.
func TestParallelCheckReadsTestsAndOptOuts(t *testing.T) {
	t.Parallel()
	src := `package p

import "testing"

func TestFirst(t *testing.T) { t.Parallel() }

func TestOtherName(tt *testing.T) { tt.Parallel() }

func TestLater(t *testing.T) { _ = 1; t.Parallel() }

func TestSerial(t *testing.T) {}

// TestOptedOut sets the environment.
//
// Not parallel: it calls t.Setenv.
func TestOptedOut(t *testing.T) {}

// TestMentionsIt says Not parallel: only mid-line.
func TestMentionsIt(t *testing.T) {}

func TestMain(m *testing.M) {}
`
	f, err := parser.ParseFile(token.NewFileSet(), "p_test.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"TestFirst": true, "TestOtherName": true, "TestLater": false, "TestSerial": false, "TestOptedOut": true, "TestMentionsIt": false, "TestMain": true}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		param := testingT(fn)
		passes := param == "" || callsParallel(fn, param) || notParallel(fn)
		if passes != want[fn.Name.Name] {
			t.Errorf("%s passes = %v, want %v", fn.Name.Name, passes, want[fn.Name.Name])
		}
	}
}

func requireTestDB(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping database test in -short mode")
	}
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	return base
}

func TestPoolCapsMaxConns(t *testing.T) {
	t.Parallel()
	requireTestDB(t)
	d := New(t)
	if got := d.Owner.Config().MaxConns; got != 4 {
		t.Errorf("Owner MaxConns = %d, want 4", got)
	}
	if got := d.Owner.Config().MinConns; got != 0 {
		t.Errorf("Owner MinConns = %d, want 0", got)
	}
	if got := d.Readonly.Config().MaxConns; got != 4 {
		t.Errorf("Readonly MaxConns = %d, want 4", got)
	}
	if got := d.Readonly.Config().MinConns; got != 0 {
		t.Errorf("Readonly MinConns = %d, want 0", got)
	}
}

// TestSlotIsolationPreventsLeaks verifies that slot reuse never leaks triggers, functions,
// indexes, owner session GUCs (e.g. TimeZone), or SET ROLE state on cached account-role pools.
//
// Not parallel: sequential subtests intentionally pop the slot released by the prior subtest.
func TestSlotIsolationPreventsLeaks(t *testing.T) {
	requireTestDB(t)
	ctx := context.Background()

	// 1. Session GUC on owner pool + SET ROLE on cached account-role pool must reset on reuse.
	var gucSlot string
	t.Run("poison_guc_and_role", func(t *testing.T) {
		d := New(t)
		gucSlot = d.Name
		for range 4 {
			if _, err := d.Owner.Exec(ctx, `SELECT set_config('TimeZone', 'Pacific/Kiritimati', false)`); err != nil {
				t.Fatal(err)
			}
		}
		roles := db.NewAccountRoles(d.Owner, d.Readonly)
		defer roles.Close()
		role, err := roles.RoleName(1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', $1)`, role); err != nil {
			t.Fatal(err)
		}
		p, err := roles.Pool(ctx, role)
		if err != nil {
			t.Fatal(err)
		}
		c, err := p.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Exec(ctx, "SET ROLE "+d.Role); err != nil {
			c.Release()
			t.Fatal(err)
		}
		c.Release()
	})
	t.Run("observe_guc_and_role_clean", func(t *testing.T) {
		d := New(t)
		if d.Name != gucSlot {
			t.Logf("note: got slot %s instead of %s", d.Name, gucSlot)
		}
		var tz string
		if err := d.Owner.QueryRow(ctx, `SHOW TimeZone`).Scan(&tz); err != nil {
			t.Fatal(err)
		}
		if tz == "Pacific/Kiritimati" {
			t.Errorf("owner session TimeZone leaked across slot reuse")
		}
		roles := db.NewAccountRoles(d.Owner, d.Readonly)
		defer roles.Close()
		role, err := roles.RoleName(1)
		if err != nil {
			t.Fatal(err)
		}
		p, err := roles.Pool(ctx, role)
		if err != nil {
			t.Fatal(err)
		}
		for range 4 {
			var cu string
			if err := p.QueryRow(ctx, `SELECT current_user`).Scan(&cu); err != nil {
				t.Fatal(err)
			}
			if cu != role {
				t.Fatalf("cached account pool ran as %q after SET ROLE, want %q", cu, role)
			}
		}
	})

	// 2. Trigger and function DDL must invalidate the slot so the next test gets a clean DB.
	t.Run("poison_trigger_and_function", func(t *testing.T) {
		d := New(t)
		if _, err := d.Owner.Exec(ctx, `
			CREATE FUNCTION leak_fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'leaked trigger'; END $$;
			CREATE TRIGGER leak_trg BEFORE INSERT ON hosts FOR EACH ROW EXECUTE FUNCTION leak_fn()`); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("observe_trigger_and_function_clean", func(t *testing.T) {
		d := New(t)
		var trg, fn bool
		if err := d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'leak_trg')`).Scan(&trg); err != nil {
			t.Fatal(err)
		}
		if err := d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_proc WHERE proname = 'leak_fn')`).Scan(&fn); err != nil {
			t.Fatal(err)
		}
		if trg || fn {
			t.Errorf("DDL leaked across slot reuse: trigger=%v function=%v", trg, fn)
		}
	})

	// 3. Index DDL must invalidate the slot so the next test gets a clean DB.
	t.Run("poison_index", func(t *testing.T) {
		d := New(t)
		if _, err := d.Owner.Exec(ctx, `CREATE INDEX leak_idx ON hosts (connected)`); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("observe_index_clean", func(t *testing.T) {
		d := New(t)
		var idx bool
		if err := d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_class WHERE relname = 'leak_idx' AND relkind = 'i')`).Scan(&idx); err != nil {
			t.Fatal(err)
		}
		if idx {
			t.Errorf("index leaked across slot reuse")
		}
	})
}

// TestAnEndedTestLeavesOneConnectionAtMost: connections cost Postgres tens of megabytes each, so the slot
// of a test that has ended keeps one of the test's for the next, and none when something still used one at
// the end. Beside it only the slot's own reset connection stays.
//
// Not parallel: a test beside it could take the released slot and connect to it.
func TestAnEndedTestLeavesOneConnectionAtMost(t *testing.T) {
	base := requireTestDB(t)
	ctx := context.Background()
	watch, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close(ctx)
	var d DB
	open := func() (n int) {
		t.Helper()
		if err := watch.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND application_name <> $2`, d.Name, resetApplicationName).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Closing is not instant: the server ends a backend after its client has gone.
	wantOpen := func(want int, when string) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			got := open()
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s the slot has %d connections open, want %d", when, got, want)
			}
		}
	}

	var late *pgxpool.Conn
	t.Run("test", func(t *testing.T) {
		d = New(t)
		roles := db.NewAccountRoles(d.Owner, d.Readonly)
		defer roles.Close()
		role, err := roles.RoleName(1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', $1)`, role); err != nil {
			t.Fatal(err)
		}
		account, err := roles.Pool(ctx, role)
		if err != nil {
			t.Fatal(err)
		}
		var conns []*pgxpool.Conn
		for _, p := range []*pgxpool.Pool{d.Owner, d.Owner, d.Owner, d.Readonly, d.Readonly, account, account} {
			c, err := p.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, c)
		}
		late = conns[0]
		for _, c := range conns[1:] {
			c.Release()
		}
		if got := open(); got != len(conns) {
			t.Fatalf("the running test has %d connections open, want its %d: idle ones are its to use again", got, len(conns))
		}
	})
	wantOpen(1, "with one still in use after its test,")
	late.Release()
	wantOpen(0, "after its test")

	// The slot itself was kept, and works.
	t.Run("next", func(t *testing.T) {
		next := New(t)
		if next.Name != d.Name {
			t.Fatalf("got slot %s, want the released %s", next.Name, d.Name)
		}
		var accounts int
		if err := next.Readonly.QueryRow(ctx, `SELECT count(*) FROM accounts`).Scan(&accounts); err != nil || accounts != 0 {
			t.Fatalf("the next test sees %d accounts (%v), want none", accounts, err)
		}
		var conns []*pgxpool.Conn
		for _, p := range []*pgxpool.Pool{next.Owner, next.Owner, next.Owner, next.Readonly} {
			c, err := p.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, c)
		}
		for _, c := range conns {
			c.Release()
		}
	})
	wantOpen(1, "after a test that had given all back,")
}

// TestAWarmConnectionIsLikeNew: the connection a slot keeps for its next test has nothing on it that the
// ended test set, and one that cannot be made so is not kept.
//
// Not parallel: a test beside it could take the released slot.
func TestAWarmConnectionIsLikeNew(t *testing.T) {
	requireTestDB(t)
	ctx := context.Background()
	const state = `SELECT pg_backend_pid(), concat_ws(' ', session_user=current_user, current_setting('TimeZone')=(SELECT reset_val FROM pg_settings WHERE name='TimeZone'),
		current_setting('row_security'), nullif(current_setting('dbtest.kept', true), ''), to_regclass('pg_temp.left_here'),
		(SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid()),
		(SELECT count(*) FROM pg_listening_channels()), (SELECT count(*) FROM pg_prepared_statements WHERE from_sql))`
	const clean = "t t on 0 0 0"
	ended := func(leave ...string) (pid int) {
		t.Helper()
		t.Run("test", func(t *testing.T) {
			d := New(t)
			var got string
			if err := d.Owner.QueryRow(ctx, state).Scan(&pid, &got); err != nil {
				t.Fatal(err)
			}
			if got != clean {
				t.Errorf("a test begins with %q on its connection, want %q", got, clean)
			}
			for _, q := range leave {
				if _, err := d.Owner.Exec(ctx, q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
		})
		return pid
	}
	first := ended("SELECT 1")
	second := ended("SET TimeZone='Asia/Tokyo'", "SET row_security=off", "SET dbtest.kept='x'", "SELECT pg_advisory_lock(424242)",
		"CREATE TEMP TABLE left_here(a int)", "SET ROLE pg_read_all_data")
	third := ended()
	if first != second || second != third {
		t.Errorf("tests one after the other had the backends %d, %d and %d, want one that stays warm", first, second, third)
	}
	for _, q := range []string{"LISTEN left_here", "PREPARE left_here AS SELECT 1"} {
		before := ended(q)
		if after := ended(); after == before {
			t.Errorf("a connection was kept after %s", q)
		}
	}
}

// TestFewSlotsStayWarm: however many tests run side by side, few connections stay when they have ended.
//
// Not parallel: it counts the connections of every slot of this process.
func TestFewSlotsStayWarm(t *testing.T) {
	base := requireTestDB(t)
	sp, err := getSlotPool(base)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // slots that were warm and are again count once
		t.Run("tests", func(t *testing.T) {
			for range maxWarmSlots + 2 {
				if _, err := New(t).Owner.Exec(t.Context(), "SELECT 1"); err != nil {
					t.Fatal(err)
				}
			}
		})
		sp.mu.Lock()
		open, warm := 0, sp.warm
		for _, s := range sp.free {
			open += int(s.owner.Stat().TotalConns() + s.readonly.Stat().TotalConns())
		}
		sp.mu.Unlock()
		if open != maxWarmSlots || warm != maxWarmSlots {
			t.Errorf("%d connections are open and %d slots count as warm, want %d", open, warm, maxWarmSlots)
		}
	}
}

// TestResetClearsRowsOnItsOwnConnection: a released slot comes back with every row gone and every
// sequence restarted, and the reset ran on the slot's own reset connection, not on one of the
// Owner pool's backends: deleting accounts fires an FK cascade per referencing table and row, and
// skipping those (session_replication_role) clears that backend's plan cache, which the next
// test's backends must keep.
//
// Not parallel: the second subtest pops the slot the first released.
func TestResetClearsRowsOnItsOwnConnection(t *testing.T) {
	requireTestDB(t)
	ctx := context.Background()
	var filled string
	t.Run("fill", func(t *testing.T) {
		d := New(t)
		filled = d.Name
		for _, name := range []string{"ann", "bob", "cat"} {
			var id int64
			if err := d.Owner.QueryRow(ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ($1, 'x', $1 || '_role') RETURNING id`, name).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Owner.Exec(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'w', 1, now(), now())`, id); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Owner.Exec(ctx, `INSERT INTO settings (account_id, scope, key, value) VALUES ($1, 'owner', 'time_zone', '{}')`, id); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := d.Owner.Exec(ctx, `INSERT INTO settings (scope, key, value) VALUES ('devbox', 'server_limits', '{}')`); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("observe", func(t *testing.T) {
		d := New(t)
		if d.Name != filled {
			t.Fatalf("got slot %s, want the released %s", d.Name, filled)
		}
		var accounts, workflows, added, seeded int64
		if err := d.Owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM accounts), (SELECT count(*) FROM workflows),
			count(*) FILTER (WHERE scope <> 'provider'), count(*) FILTER (WHERE scope = 'provider') FROM settings`).Scan(&accounts, &workflows, &added, &seeded); err != nil {
			t.Fatal(err)
		}
		if accounts != 0 || workflows != 0 || added != 0 || seeded == 0 {
			t.Fatalf("reset left %d accounts, %d workflows, %d settings that the test made and %d that the migrations made", accounts, workflows, added, seeded)
		}
		var id int64
		if err := d.Owner.QueryRow(ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ('dan', 'x', 'dan_role') RETURNING id`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if id != 1 {
			t.Errorf("first account after reset has id %d, want 1 (sequence restarted)", id)
		}
		var resetters int64
		if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND application_name = $1`, resetApplicationName).Scan(&resetters); err != nil {
			t.Fatal(err)
		}
		if resetters != 1 {
			t.Errorf("%d backends named %s on the slot, want its one reset connection", resetters, resetApplicationName)
		}
	})
}

// TestAChangedSeededRowDoesNotReachTheNextTest: a row that the migrations made, changed or deleted, is as they
// made it in the next test's database.
//
// Not parallel: each subtest would pop the slot the one before released.
func TestAChangedSeededRowDoesNotReachTheNextTest(t *testing.T) {
	requireTestDB(t)
	ctx := context.Background()
	const providers = `SELECT string_agg(key || value::text, ' ' ORDER BY key) FROM settings WHERE scope = 'provider'`
	var made string
	for _, change := range []string{`UPDATE settings SET value = '{"enabled": true}' WHERE scope = 'provider'`, `DELETE FROM settings`, `SELECT 1`} {
		t.Run(change, func(t *testing.T) {
			d := New(t)
			var got string
			if err := d.Owner.QueryRow(ctx, providers).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if made == "" {
				made = got
			}
			if got != made {
				t.Errorf("the providers' settings are %s, want %s", got, made)
			}
			if _, err := d.Owner.Exec(ctx, change); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestResetWaitsForAWriteStillInFlight: a test's background writer (a server's last timing flush
// after its context ends) can still be inside an insert when the slot is released. The reset must
// wait for it and clear its row, not see the sequence it advanced as dirty while the uncommitted
// row is invisible, which restarts the sequence under a row that survives: the next test's insert
// then collides with it.
//
// Not parallel: the second subtest pops the slot the first released.
func TestResetWaitsForAWriteStillInFlight(t *testing.T) {
	requireTestDB(t)
	ctx := context.Background()
	var filled string
	t.Run("write_in_flight_at_release", func(t *testing.T) {
		d := New(t)
		filled = d.Name
		writer, err := pgx.Connect(ctx, d.OwnerURL)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := writer.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ('late', 'x', 'late_role')`); err != nil {
			t.Fatal(err)
		}
		// Runs before the slot's release (cleanups run last-registered first): the insert commits
		// while the reset is under way.
		t.Cleanup(func() {
			go func() {
				time.Sleep(300 * time.Millisecond)
				_ = tx.Commit(ctx)
				_ = writer.Close(ctx)
			}()
		})
	})
	t.Run("observe", func(t *testing.T) {
		d := New(t)
		if d.Name != filled {
			t.Fatalf("got slot %s, want the released %s", d.Name, filled)
		}
		var accounts int64
		if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM accounts`).Scan(&accounts); err != nil {
			t.Fatal(err)
		}
		if accounts != 0 {
			t.Errorf("the in-flight insert's row survived the reset (%d accounts)", accounts)
		}
		if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ('next', 'x', 'next_role')`); err != nil {
			t.Errorf("the next test's insert: %v", err)
		}
	})
}

// TestGCStaleHashesDropsIdleAndSparesActive verifies that dropStaleVersions drops template/slot
// databases and roles belonging to idle stale migration hashes while sparing those that hold a
// slot advisory lock.
func TestGCStaleHashesDropsIdleAndSparesActive(t *testing.T) {
	t.Parallel()
	base := requireTestDB(t)
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)

	// Two synthetic 12-hex-char hashes distinct from db.MigrationHash().
	idleHash := inventedHash()
	busyHash := inventedHash()
	if idleHash == db.MigrationHash() || busyHash == db.MigrationHash() {
		t.Fatal("synthetic test hash collided with MigrationHash")
	}

	// Hold a slot advisory lock for busyHash on a separate connection so GC must spare it. Take it
	// before creating busyHash's databases so a concurrent GC from another test binary or worktree
	// never sees them unlocked.
	holder, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = holder.Close(context.Background())
		for _, sql := range []string{
			"DROP DATABASE IF EXISTS s_" + idleHash + "_0 WITH (FORCE)",
			"DROP DATABASE IF EXISTS tmpl_" + idleHash + " WITH (FORCE)",
			"DROP ROLE IF EXISTS ro_" + idleHash + "_0_a1",
			"DROP ROLE IF EXISTS ro_" + idleHash + "_0",
			"DROP DATABASE IF EXISTS s_" + busyHash + "_0 WITH (FORCE)",
			"DROP DATABASE IF EXISTS tmpl_" + busyHash + " WITH (FORCE)",
			"DROP ROLE IF EXISTS ro_" + busyHash + "_0",
		} {
			_, _ = admin.Exec(context.Background(), sql)
		}
	}()
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_lock($1::int, 0)", slotClassFor(busyHash)); err != nil {
		t.Fatal(err)
	}

	// Create idle and busy stale hash DBs + roles, with other tests' cleanups kept out until all exist.
	if _, err := admin.Exec(ctx, "SELECT pg_advisory_lock($1)", gcLockKey); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"CREATE DATABASE tmpl_" + idleHash,
		"CREATE DATABASE s_" + idleHash + "_0",
		"CREATE ROLE ro_" + idleHash + "_0 LOGIN",
		"CREATE ROLE ro_" + idleHash + "_0_a1 LOGIN IN ROLE ro_" + idleHash + "_0",
		"CREATE DATABASE tmpl_" + busyHash,
		"CREATE DATABASE s_" + busyHash + "_0",
		"CREATE ROLE ro_" + busyHash + "_0 LOGIN",
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	dropStaleVersions(ctx, admin, db.MigrationHash())
	if _, err := admin.Exec(ctx, "SELECT pg_advisory_unlock($1)", gcLockKey); err != nil {
		t.Fatal(err)
	}

	dbExists := func(name string) bool {
		var ok bool
		if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	roleExists := func(name string) bool {
		var ok bool
		if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", name).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}

	if dbExists("tmpl_"+idleHash) || dbExists("s_"+idleHash+"_0") {
		t.Errorf("idle stale hash DBs were not garbage-collected")
	}
	if roleExists("ro_"+idleHash+"_0") || roleExists("ro_"+idleHash+"_0_a1") {
		t.Errorf("idle stale hash roles were not garbage-collected")
	}
	if !dbExists("tmpl_"+busyHash) || !dbExists("s_"+busyHash+"_0") || !roleExists("ro_"+busyHash+"_0") {
		t.Errorf("active (advisory-locked) stale hash was wrongly dropped by GC")
	}
}

// The cache holds a page pool and a SQL pool per role: a test that asks for one never gets the other.
func TestCachedAccountPoolsKeepTheirKind(t *testing.T) {
	t.Parallel()
	requireTestDB(t)
	ctx := t.Context()
	d := New(t)
	first := db.NewAccountRoles(d.Owner, d.Readonly)
	defer first.Close()
	role, err := first.RoleName(1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', $1)`, role); err != nil {
		t.Fatal(err)
	}
	page, err := first.Pool(ctx, role)
	if err != nil {
		t.Fatal(err)
	}
	sql, err := first.SQLPool(ctx, role)
	if err != nil {
		t.Fatal(err)
	}
	first.Close()
	second := db.NewAccountRoles(d.Owner, d.Readonly)
	defer second.Close()
	page2, err := second.Pool(ctx, role)
	if err != nil {
		t.Fatal(err)
	}
	sql2, err := second.SQLPool(ctx, role)
	if err != nil {
		t.Fatal(err)
	}
	if page == sql || page2 != page || sql2 != sql {
		t.Errorf("cached pools: page %p then %p, SQL %p then %p", page, page2, sql, sql2)
	}
}

const shortModeHelperEnv = "INTELLIGENCE_DBTEST_SHORT_HELPER"

func TestShortModeHelper(t *testing.T) {
	t.Parallel()
	switch os.Getenv(shortModeHelperEnv) {
	case "new":
		_ = New(t)
		t.Fatal("New did not skip in -short mode")
	case "before":
		_ = NewBeforeMigration(t, "0002_host_keys.sql")
		t.Fatal("NewBeforeMigration did not skip in -short mode")
	default:
		t.Skip("only invoked by TestNewSkipsInShortMode")
	}
}

func TestNewSkipsInShortMode(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"new", "before"} {
		for _, dbURL := range []string{"", "postgres://invalid.invalid:1/db"} {
			name := mode + "/unset"
			if dbURL != "" {
				name = mode + "/set"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.short", "-test.run=^TestShortModeHelper$", "-test.v")
				cmd.Env = append(os.Environ(), shortModeHelperEnv+"="+mode, "TEST_DATABASE_URL="+dbURL)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("expected skip in -short mode, got err=%v:\n%s", err, out)
				}
				if !strings.Contains(string(out), "--- SKIP: TestShortModeHelper") {
					t.Fatalf("expected SKIP output in -short mode:\n%s", out)
				}
			})
		}
	}
}
