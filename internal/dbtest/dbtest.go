// Package dbtest gives each test its own migrated Postgres database and read-only role, on the
// server in TEST_DATABASE_URL (a superuser URL; `make test` starts a throwaway or warm one).
package dbtest

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
)

// DB is one test's database: the owner pool the app writes with, and the read-only pool.
type DB struct {
	Owner    *pgxpool.Pool
	Readonly *pgxpool.Pool
	Name     string // the database
	Role     string // the read-only role

	OwnerURL    string // how Owner connects
	ReadonlyURL string // how Readonly connects
}

// RunWithTemplate runs the package's tests against a shared pool of pre-migrated databases
// (keyed by migration hash across packages and warm Postgres runs) and closes the package's
// pooled connections before exiting. Call it from TestMain.
func RunWithTemplate(m *testing.M) int {
	code := m.Run()
	closeDefaultPool()
	return code
}

// New returns a clean migrated database and read-only role. Clean databases are reset and
// returned to an internal slot pool when the test finishes; databases whose DDL, role, or
// pools were mutated are dropped and recreated on demand.
func New(t testing.TB) DB {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping database test in -short mode")
	}
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Fatal("TEST_DATABASE_URL is not set: run make test or make test-pkg PKG=./internal/yourpackage")
	}
	sp, err := getSlotPool(base)
	if err != nil {
		t.Fatalf("init dbtest pool: %v", err)
	}
	s, err := sp.acquire(context.Background())
	if err != nil {
		t.Fatalf("acquire test database: %v", err)
	}
	t.Cleanup(func() {
		sp.release(s)
	})
	return DB{
		Owner:       s.owner,
		Readonly:    s.readonly,
		Name:        s.name,
		Role:        s.role,
		OwnerURL:    s.ownerURL,
		ReadonlyURL: s.readonlyURL,
	}
}

// Pool is another owner pool on d's database, as a second server instance would have.
func Pool(t testing.TB, d DB) *pgxpool.Pool {
	t.Helper()
	return openPool(t, d.OwnerURL)
}

// Reconnect gives d a fresh read-only pool, so role settings changed since apply.
func Reconnect(t testing.TB, d DB) DB {
	t.Helper()
	markDirty(d.Name)
	d.Readonly.Close()
	d.Readonly = openPool(t, d.ReadonlyURL)
	return d
}

// ReconnectAs gives d a fresh read-only pool that logs in with password, after it changed.
func ReconnectAs(t testing.TB, d DB, role, password string) DB {
	t.Helper()
	markDirty(d.Name)
	u, err := url.Parse(d.ReadonlyURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)
	d.ReadonlyURL = u.String()
	return Reconnect(t, d)
}

func openPool(t testing.TB, dsn string) *pgxpool.Pool {
	t.Helper()
	p, err := newPool(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func newPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 4
	cfg.MinConns = 0
	return pgxpool.NewWithConfig(ctx, cfg)
}

// withDB is base pointed at database name, as user/pass when user is set.
func withDB(base, name, user, pass string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	u.Path = "/" + name
	if user != "" {
		u.User = url.UserPassword(user, pass)
	}
	return u.String(), nil
}

// Reader is the read pool of the account that owns host, made (and given the host) if no account
// does: it reads as the SQL API does for that account, only that account's rows.
func Reader(t testing.TB, d DB, host string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	var role string
	err := d.Owner.QueryRow(ctx, "SELECT a.role_name FROM host_keys k JOIN accounts a ON a.id = k.account_id WHERE k.host = $1", host).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		var id int64
		if err := d.Owner.QueryRow(ctx, "SELECT nextval(pg_get_serial_sequence('accounts', 'id'))").Scan(&id); err != nil {
			t.Fatal(err)
		}
		if role, err = roles.RoleName(id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES ($1, $2, '-', $3)`, id, fmt.Sprintf("reader%d", id), role); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, md5(random()::text), now())`, host, id); err != nil {
			t.Fatal(err)
		}
		err = nil
	}
	if err != nil {
		t.Fatal(err)
	}
	p, err := roles.Pool(ctx, role)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// --- Reusable DB slot pool ---

var (
	poolMu      sync.Mutex
	defaultPool *slotPool
)

func getSlotPool(base string) (*slotPool, error) {
	poolMu.Lock()
	defer poolMu.Unlock()
	if defaultPool != nil && defaultPool.base == base {
		return defaultPool, nil
	}
	if defaultPool != nil {
		defaultPool.closeAll()
	}
	sp := newSlotPool(base, db.MigrationHash())
	defaultPool = sp
	db.SetAccountPoolCache(sp)
	return sp, nil
}

func newSlotPool(base, hash string) *slotPool {
	return &slotPool{
		base:        base,
		hash:        hash,
		tmplName:    "tmpl_" + hash,
		tmplLockKey: tmplLockKeyFor(hash),
		slotClass:   slotClassFor(hash),
		byName:      make(map[string]*slot),
		byReadonly:  make(map[*pgxpool.Pool]*slot),
		made:        make(map[string]bool),
		disk:        diskOf,
		patience:    spacePatience,
		freed:       make(chan struct{}, 1),
		dropped:     make(chan struct{}, 1),
	}
}

func tmplLockKeyFor(hash string) int64 {
	h64 := fnv.New64a()
	_, _ = h64.Write([]byte("dbtest-tmpl-" + hash))
	return int64(h64.Sum64() & 0x7fffffffffffffff)
}

func slotClassFor(hash string) int32 {
	h32 := fnv.New32a()
	_, _ = h32.Write([]byte("dbtest-slot-" + hash))
	return int32(h32.Sum32() & 0x7fffffff)
}

// gcLockKey serializes dropStaleVersions, and looking for room (withRoom), across concurrent test
// binaries.
const gcLockKey int64 = 0x6462746573746763 // "dbtestgc"

func closeDefaultPool() {
	db.SetAccountPoolCache(nil)
	poolMu.Lock()
	sp := defaultPool
	defaultPool = nil
	poolMu.Unlock()
	if sp != nil {
		sp.closeAll()
	}
	closeUpgradeTemplates()
}

func markDirty(dbName string) {
	poolMu.Lock()
	sp := defaultPool
	poolMu.Unlock()
	if sp == nil {
		return
	}
	sp.mu.Lock()
	s := sp.byName[dbName]
	if s != nil {
		s.dirty.Store(true)
		delete(sp.byReadonly, s.readonly)
	}
	sp.mu.Unlock()
}

type slot struct {
	id          int32
	name        string
	role        string
	pass        string
	ownerURL    string
	readonlyURL string
	owner       *pgxpool.Pool
	readonly    *pgxpool.Pool
	fingerprint string
	dirty       atomic.Bool
	warm        bool // free, and one of the maxWarmSlots; under the slotPool's mu

	// resetConn is the slot's own backend for resets, opened on the first one. Only the test
	// releasing the slot resets it, so it needs no lock.
	resetConn *pgx.Conn

	acctMu       sync.Mutex
	accountPools map[accountPoolKey]*pgxpool.Pool
}

// accountPoolKey tells an account's page pool from its SQL pool.
type accountPoolKey struct {
	role string
	kind db.PoolKind
}

// resetApplicationName names a slot's reset connection in pg_stat_activity.
const resetApplicationName = "dbtest-reset"

// resetConnection is the slot's reset backend. Resets run there, not on an Owner pool backend:
// clearing accounts fires an FK cascade query per referencing table (58) and row, which costs a
// backend that has not run them ~50 ms of planning and a warm one ~2 ms, and the Owner pool's
// backends mostly end with each test while this one stays warm.
func (s *slot) resetConnection(ctx context.Context) (*pgx.Conn, error) {
	if s.resetConn != nil && !s.resetConn.IsClosed() {
		return s.resetConn, nil
	}
	cfg, err := pgx.ParseConfig(s.ownerURL)
	if err != nil {
		return nil, err
	}
	cfg.RuntimeParams["application_name"] = resetApplicationName
	// Set once for the session, never changed: changing session_replication_role clears the
	// backend's plan cache, and the inspect query is costly to plan. Replica skips FK triggers.
	cfg.RuntimeParams["session_replication_role"] = "replica"
	cfg.RuntimeParams["plan_cache_mode"] = "force_generic_plan"
	// A writer that never finishes fails the reset (and the slot is made again) instead of hanging it.
	cfg.RuntimeParams["lock_timeout"] = "5s"
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s.resetConn = c
	return c, nil
}

func (s *slot) closeResetConn() {
	if s.resetConn != nil {
		_ = s.resetConn.Close(context.Background())
		s.resetConn = nil
	}
}

func (s *slot) closeAccountPools() {
	s.acctMu.Lock()
	pools := s.accountPools
	s.accountPools = nil
	s.acctMu.Unlock()
	for _, p := range pools {
		p.Close()
	}
}

type slotPool struct {
	base        string
	hash        string
	tmplName    string
	tmplLockKey int64
	slotClass   int32

	mu         sync.Mutex
	free       []*slot
	byName     map[string]*slot
	byReadonly map[*pgxpool.Pool]*slot
	all        []*slot
	warm       int // the free slots that are warm

	disk     func(context.Context, *pgx.Conn) (diskSpace, bool)
	migrate  func(context.Context, *pgxpool.Pool) error
	patience time.Duration // how long acquire waits for room on the disk
	freed    chan struct{} // a database given back while a test waits for room
	dropped  chan struct{} // a database dropped, so there is room, for the test that looks for it
	waiting  atomic.Int32  // the tests that found no room and wait for it
	looking  sync.Mutex    // held by the one of them that looks for room

	adminMu  sync.Mutex
	admin    *pgx.Conn
	nextHint int32
	made     map[string]bool // this process's databases that exist, those still being opened too

	resetSQLMu sync.Mutex
	fpSQL      string   // cached fast fingerprint SQL (includes migration-seeded tables)
	inspectSQL string   // cached single-query prepared inspect SQL (fingerprint + dirty tables/seqs/roles)
	lockSQL    string   // locks every public table against writes, so a reset waits for writers in flight
	addedSQL   []string // deletes the rows of each seeded table that the migrations did not make
}

// fingerprintExpr is a fast SQL expression returning a deterministic digest of the slot's
// schema (tables, views, indexes, columns via relnatts, RLS, ACLs, options), constraints,
// policies, triggers, functions, schemas, schema_migrations count, and read-only role
// credentials/settings.
// Parameter $1 is the read-only role name.
const fingerprintExpr = `(
	(SELECT count(*)::text || ':' || coalesce(sum(oid::bigint), 0)::text || ':' ||
		coalesce(sum(relnatts::bigint), 0)::text || ':' ||
		count(*) FILTER (WHERE relrowsecurity)::text || ':' ||
		coalesce(sum(octet_length(coalesce(relacl::text, ''))), 0)::text || ':' ||
		coalesce(sum(octet_length(coalesce(reloptions::text, ''))), 0)::text
		FROM pg_class
		WHERE relkind IN ('r','p','v','m','f','i','I') AND relnamespace >= 2200)
	|| '#' ||
	(SELECT count(*)::text FROM pg_constraint WHERE connamespace = 2200)
	|| '#' ||
	(SELECT count(*)::text FROM pg_policy)
	|| '#' ||
	(SELECT count(*)::text || ':' || coalesce(sum(oid::bigint), 0)::text
		FROM pg_trigger WHERE NOT tgisinternal)
	|| '#' ||
	coalesce((SELECT count(*)::text || ':' || md5(string_agg(proname || ':' || coalesce(prosrc, ''), '|' ORDER BY oid))
		FROM pg_proc WHERE pronamespace >= 2200), '0')
	|| '#' ||
	(SELECT count(*)::text FROM pg_namespace
		WHERE oid >= 2200 AND nspname NOT LIKE 'pg_toast%' AND nspname NOT LIKE 'pg_temp%')
	|| '#' ||
	(SELECT count(*)::text FROM public.schema_migrations)
	|| '#' ||
	coalesce((SELECT rolsuper::text || ':' || rolbypassrls::text || ':' || rolcreaterole::text || ':' || coalesce(rolpassword, '')
		FROM pg_authid WHERE rolname = $1), 'MISSING')
	|| '#' ||
	coalesce((SELECT string_agg(cfg, ',' ORDER BY cfg)
		FROM pg_db_role_setting s JOIN pg_roles r ON r.oid = s.setrole, unnest(s.setconfig) AS cfg
		WHERE r.rolname = $1), '')
)`

func (sp *slotPool) adminConnLocked(ctx context.Context) (*pgx.Conn, error) {
	if sp.admin != nil && !sp.admin.IsClosed() {
		return sp.admin, nil
	}
	c, err := pgx.Connect(ctx, sp.base)
	if err != nil {
		return nil, fmt.Errorf("connect TEST_DATABASE_URL: %w", err)
	}
	sp.admin = c
	return c, nil
}

// withTemplateLocked runs use while the template exists and no cleanup can drop it, building it
// first if it is missing. The caller holds a slot, so a cleanup keeps the template afterwards too.
func (sp *slotPool) withTemplateLocked(ctx context.Context, admin *pgx.Conn, use func() error) error {
	for {
		if _, err := admin.Exec(ctx, "SELECT pg_advisory_lock_shared($1)", sp.tmplLockKey); err != nil {
			return err
		}
		exists, err := databaseExists(ctx, admin, sp.tmplName)
		if err == nil && exists {
			err = use()
		}
		_, _ = admin.Exec(context.Background(), "SELECT pg_advisory_unlock_shared($1)", sp.tmplLockKey)
		if err != nil || exists {
			return err
		}
		if err := sp.buildTemplateLocked(ctx, admin); err != nil {
			return err
		}
	}
}

func databaseExists(ctx context.Context, admin *pgx.Conn, name string) (exists bool, err error) {
	err = admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists)
	return exists, err
}

func (sp *slotPool) buildTemplateLocked(ctx context.Context, admin *pgx.Conn) error {
	dropStaleVersions(ctx, admin, sp.hash)
	if _, err := admin.Exec(ctx, "SELECT pg_advisory_lock($1)", sp.tmplLockKey); err != nil {
		return err
	}
	defer admin.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", sp.tmplLockKey) //nolint:errcheck

	if exists, err := databaseExists(ctx, admin, sp.tmplName); err != nil || exists {
		return err
	}

	return sp.withRoom(ctx, admin, true, func() error { return sp.migrateTemplate(ctx, admin) })
}

// migrateTemplate makes the template. The caller has its lock.
func (sp *slotPool) migrateTemplate(ctx context.Context, admin *pgx.Conn) error {
	// One name per version, under its lock: what a killed build left is this build's to replace.
	tmpName := sp.tmplName + buildSuffix
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{tmpName}.Sanitize()+" WITH (FORCE)"); err != nil {
		return err
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{tmpName}.Sanitize()); err != nil {
		return err
	}
	tmpURL, err := withDB(sp.base, tmpName, "", "")
	if err != nil {
		return err
	}
	cfg, err := pgxpool.ParseConfig(tmpURL)
	if err != nil {
		return err
	}
	cfg.MaxConns = 2
	cfg.MinConns = 0
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	migrateFn := sp.migrate
	if migrateFn == nil {
		migrateFn = db.Migrate
	}
	migErr := migrateFn(ctx, p)
	var tmplMeta string
	if migErr == nil {
		tmplMeta, migErr = inspectTemplateMeta(ctx, p)
	}
	p.Close()
	if migErr != nil {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{tmpName}.Sanitize()+" WITH (FORCE)")
		return fmt.Errorf("migrate template: %w", migErr)
	}
	if _, err := admin.Exec(ctx, "COMMENT ON DATABASE "+pgx.Identifier{tmpName}.Sanitize()+" IS "+quoteLiteral(tmplMeta)); err != nil {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{tmpName}.Sanitize()+" WITH (FORCE)")
		return fmt.Errorf("comment template: %w", err)
	}
	if _, err := admin.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{tmpName}.Sanitize()+" RENAME TO "+pgx.Identifier{sp.tmplName}.Sanitize()); err != nil {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{tmpName}.Sanitize()+" WITH (FORCE)")
		return fmt.Errorf("rename template: %w", err)
	}
	return nil
}

// buildSuffix ends the name of a template that is still being migrated.
const buildSuffix = "_build"

// extractMigrationHash returns the 12-hex-char migration hash embedded in the name of a dbtest
// template ("tmpl_<hash>", or "tmpl_<hash>_build" while it is made), slot ("s_<hash>_<id>") or slot
// role ("ro_<hash>_<id>..."), or "" for any other name.
func extractMigrationHash(name string) string {
	kind, rest, _ := strings.Cut(name, "_")
	h, _, numbered := strings.Cut(rest, "_")
	switch {
	case !isHex12(h):
	case kind == "tmpl" && (!numbered || rest == h+buildSuffix), (kind == "s" || kind == "ro") && numbered:
		return h
	}
	return ""
}

func isHex12(s string) bool {
	if len(s) != 12 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// dropStaleVersions drops what migration versions other than keepHash no longer use: each slot
// database (with its roles) that is not in use, and the template and leftover roles of a version
// with no slot in use. It runs before every CREATE DATABASE, not once per process, so the server
// holds this version and the slots in use, whatever ended meanwhile, and a full suite never runs
// out of space for what other runs left. It waits for another process's cleanup, whose space this
// one needs too. A database it cannot drop is left for the next cleanup. With no keepHash it does
// the same to every version.
func dropStaleVersions(ctx context.Context, admin *pgx.Conn, keepHash string) {
	stale := func() map[string][]string {
		rows, err := admin.Query(ctx, `SELECT datname::text FROM pg_database WHERE datname LIKE 'tmpl\_%' OR datname LIKE 's\_%'
			UNION ALL SELECT rolname::text FROM pg_roles WHERE rolname LIKE 'ro\_%'`)
		if err != nil {
			return nil
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil
		}
		byHash := map[string][]string{}
		for _, name := range names {
			if h := extractMigrationHash(name); h != "" && h != keepHash {
				byHash[h] = append(byHash[h], name)
			}
		}
		return byHash
	}
	if len(stale()) == 0 {
		return
	}
	if _, err := admin.Exec(ctx, "SELECT pg_advisory_lock($1)", gcLockKey); err != nil {
		return
	}
	defer admin.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", gcLockKey) //nolint:errcheck
	// Asked once, not slot by slot: with hundreds in use that is hundreds of queries, while every
	// process that needs a database waits for this lock.
	held := heldSlots(ctx, admin)
	for hash, names := range stale() {
		for _, name := range names {
			if id, err := strconv.ParseInt(strings.TrimPrefix(name, "s_"+hash+"_"), 10, 32); err == nil && !held[slotLock{slotClassFor(hash), int32(id)}] {
				dropIdleSlot(ctx, admin, hash, int32(id))
			}
		}
		dropIdleTemplate(ctx, admin, hash)
	}
}

// slotLock is the advisory lock of a slot: its version's class and its number.
type slotLock struct{ class, id int32 }

// heldSlots are the slots in use. Without an answer it is empty, and dropIdleSlot asks for each.
func heldSlots(ctx context.Context, admin *pgx.Conn) map[slotLock]bool {
	held := map[slotLock]bool{}
	rows, err := admin.Query(ctx, `SELECT classid::bigint, objid::bigint FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 2 AND granted`)
	if err != nil {
		return held
	}
	var class, id int64
	_, _ = pgx.ForEachRow(rows, []any{&class, &id}, func() error {
		held[slotLock{int32(class), int32(id)}] = true
		return nil
	})
	return held
}

// dropIdleSlot drops slot id of version hash unless a process holds it, this one included: a session
// can take a lock it already has once more, so what it holds itself is looked up first. It holds
// the slot's own lock meanwhile, so nobody claims a database that is going. The lock alone says
// whether a slot is in use: a process that has ended is connected for a moment longer, and the drop
// cuts that.
func dropIdleSlot(ctx context.Context, admin *pgx.Conn, hash string, id int32) {
	class := slotClassFor(hash)
	var idle bool
	if err := admin.QueryRow(ctx, `SELECT CASE WHEN EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 2
			AND classid = $1::int::oid AND objid = $2::int::oid AND pid = pg_backend_pid())
		THEN false ELSE pg_try_advisory_lock($1::int, $2::int) END`, class, id).Scan(&idle); err != nil || !idle {
		return
	}
	defer admin.Exec(context.Background(), "SELECT pg_advisory_unlock($1::int, $2::int)", class, id) //nolint:errcheck
	dropSlotDB(ctx, admin, fmt.Sprintf("s_%s_%d", hash, id), fmt.Sprintf("ro_%s_%d", hash, id))
}

// dropIdleTemplate drops version hash's template, and what is left of its roles, unless a slot of
// it is in use or its template is being made or copied. A process holds its slot before it needs the
// template, and waits on the template's lock while this has it.
func dropIdleTemplate(ctx context.Context, admin *pgx.Conn, hash string) {
	key := tmplLockKeyFor(hash)
	var free bool
	if err := admin.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&free); err != nil || !free {
		return
	}
	defer admin.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", key) //nolint:errcheck
	var used bool
	if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 2 AND classid = $1::oid)`, slotClassFor(hash)).Scan(&used); err != nil || used {
		return
	}
	for _, name := range []string{"tmpl_" + hash, "tmpl_" + hash + buildSuffix} {
		_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize())
	}
	dropRoles(ctx, admin, "ro_"+hash+"_")
}

// dropRoles drops the roles whose names start with prefix, the longest first: a slot's account
// roles are members of its read-only role.
func dropRoles(ctx context.Context, admin *pgx.Conn, prefix string) {
	rows, err := admin.Query(ctx, "SELECT rolname::text FROM pg_roles WHERE starts_with(rolname, $1) ORDER BY length(rolname) DESC", prefix)
	if err != nil {
		return
	}
	roles, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	for _, r := range roles {
		_, _ = admin.Exec(ctx, "DROP ROLE IF EXISTS "+pgx.Identifier{r}.Sanitize())
	}
}

// inspectTemplateMeta returns "empty1,...|seeded1,...|sequence1,...|row1,..." for all public base tables
// (excluding schema_migrations) right after migrations run, so no process ever needs to connect
// to the template DB again after it is renamed into place. The rows are a digest of each that the seeded
// tables hold: any other row there is a test's.
func inspectTemplateMeta(ctx context.Context, p *pgxpool.Pool) (string, error) {
	rows, err := p.Query(ctx, `
		SELECT tablename FROM pg_tables
		WHERE schemaname = 'public' AND tablename <> 'schema_migrations'
		ORDER BY tablename`)
	if err != nil {
		return "", err
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	batch := &pgx.Batch{}
	for _, tbl := range tables {
		batch.Queue("SELECT EXISTS (SELECT 1 FROM " + pgx.Identifier{"public", tbl}.Sanitize() + " LIMIT 1)")
	}
	br := p.SendBatch(ctx, batch)
	var emptyTables, seededTables []string
	for _, tbl := range tables {
		var hasRows bool
		if err := br.QueryRow().Scan(&hasRows); err != nil {
			_ = br.Close()
			return "", err
		}
		if hasRows {
			seededTables = append(seededTables, tbl)
		} else {
			emptyTables = append(emptyTables, tbl)
		}
	}
	_ = br.Close()

	// Topologically sort emptyTables in FK deletion order (children before parents). Resets skip FK
	// triggers (session_replication_role = replica), so this only keeps their order readable.
	emptyTables = sortChildrenFirst(ctx, p, emptyTables)

	seqRows, err := p.Query(ctx, `
		SELECT sequencename FROM pg_sequences
		WHERE schemaname = 'public'
		ORDER BY sequencename`)
	if err != nil {
		return "", err
	}
	seqs, err := pgx.CollectRows(seqRows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	var seededRows []string
	for _, tbl := range seededTables {
		rows, err := p.Query(ctx, "SELECT md5(t::text) FROM "+pgx.Identifier{"public", tbl}.Sanitize()+" AS t ORDER BY 1")
		if err != nil {
			return "", err
		}
		digests, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return "", err
		}
		seededRows = append(seededRows, digests...)
	}
	return strings.Join([]string{strings.Join(emptyTables, ","), strings.Join(seededTables, ","), strings.Join(seqs, ","), strings.Join(seededRows, ",")}, "|"), nil
}

// sortChildrenFirst orders tables so referencing (child) tables appear before referenced (parent)
// tables using Kahn's algorithm. Any tables involved in FK cycles are appended deterministically.
func sortChildrenFirst(ctx context.Context, p *pgxpool.Pool, tables []string) []string {
	inSet := make(map[string]bool, len(tables))
	for _, t := range tables {
		inSet[t] = true
	}
	rows, err := p.Query(ctx, `
		SELECT DISTINCT c.relname, r.relname
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		JOIN pg_class r ON r.oid = con.confrelid
		WHERE con.contype = 'f' AND con.connamespace = 'public'::regnamespace
		  AND c.relname <> r.relname`)
	if err != nil {
		return tables
	}
	// Edge child -> parent means child must be deleted before parent (parent waits on child).
	parentsOf := make(map[string][]string, len(tables))
	inDegree := make(map[string]int, len(tables))
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			rows.Close()
			return tables
		}
		if inSet[child] && inSet[parent] {
			parentsOf[child] = append(parentsOf[child], parent)
			inDegree[parent]++
		}
	}
	rows.Close()

	var queue []string
	for _, t := range tables {
		if inDegree[t] == 0 {
			queue = append(queue, t)
		}
	}
	out := make([]string, 0, len(tables))
	placed := make(map[string]bool, len(tables))
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		out = append(out, cur)
		placed[cur] = true
		for _, par := range parentsOf[cur] {
			inDegree[par]--
			if inDegree[par] == 0 {
				queue = append(queue, par)
			}
		}
	}
	for _, t := range tables {
		if !placed[t] {
			out = append(out, t)
		}
	}
	return out
}

// claimSlotIDLocked acquires a cluster-wide session advisory lock for an unused slot ID.
func (sp *slotPool) claimSlotIDLocked(ctx context.Context, admin *pgx.Conn) (int32, error) {
	for attempt := 0; attempt < 2048; attempt++ {
		var candidate int32
		err := admin.QueryRow(ctx, `
			SELECT i FROM generate_series($2::int, $2::int + 1023) AS i
			WHERE NOT EXISTS (
				SELECT 1 FROM pg_locks
				WHERE locktype = 'advisory' AND classid = $1::oid AND objid = i::oid
			)
			ORDER BY i LIMIT 1`, sp.slotClass, sp.nextHint).Scan(&candidate)
		if err != nil {
			// Fallback to starting from 0 if hint ran past 1024.
			sp.nextHint = 0
			continue
		}
		var ok bool
		if err := admin.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::int, $2::int)", sp.slotClass, candidate).Scan(&ok); err != nil {
			return 0, err
		}
		if ok {
			sp.nextHint = candidate + 1
			return candidate, nil
		}
		sp.nextHint = candidate + 1
	}
	return 0, errors.New("exhausted dbtest slot IDs")
}

// open claims a cluster-wide slot ID and attaches to its database, or makes it. An error leaves
// neither. urgent is withRoom's.
func (sp *slotPool) open(ctx context.Context, urgent bool) (_ *slot, err error) {
	sp.adminMu.Lock()
	admin, err := sp.adminConnLocked(ctx)
	if err != nil {
		sp.adminMu.Unlock()
		return nil, err
	}
	id, err := sp.claimSlotIDLocked(ctx, admin)
	if err != nil {
		sp.adminMu.Unlock()
		return nil, err
	}
	name := fmt.Sprintf("s_%s_%d", sp.hash, id)
	role := fmt.Sprintf("ro_%s_%d", sp.hash, id)
	pass := fmt.Sprintf("pw_%s_%d", sp.hash, id)
	var savedFP string
	var dbExists, roleExists bool
	err = admin.QueryRow(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM pg_database WHERE datname = $1),
			EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $2),
			coalesce((SELECT shobj_description(oid, 'pg_database') FROM pg_database WHERE datname = $1), '')`,
		name, role).Scan(&dbExists, &roleExists, &savedFP)
	if dbExists {
		sp.made[name] = true
	}
	sp.adminMu.Unlock()
	defer func() {
		if err != nil {
			sp.giveUp(id, name, role)
		}
	}()
	if err != nil {
		return nil, err
	}
	s, err := sp.initSlot(ctx, id, name, role, pass, dbExists, roleExists, savedFP, urgent)
	if err != nil {
		return nil, err
	}

	sp.mu.Lock()
	sp.byName[s.name] = s
	sp.byReadonly[s.readonly] = s
	sp.all = append(sp.all, s)
	sp.mu.Unlock()
	return s, nil
}

// giveUp drops what is left of a slot that could not be opened, and its claim. The next claim
// starts from the first ID again: a slot another process has left there needs no room.
func (sp *slotPool) giveUp(id int32, name, role string) {
	ctx := context.Background()
	sp.adminMu.Lock()
	defer sp.adminMu.Unlock()
	admin, err := sp.adminConnLocked(ctx)
	if err != nil {
		return
	}
	sp.dropOwnLocked(ctx, admin, name, role)
	_, _ = admin.Exec(ctx, "SELECT pg_advisory_unlock($1::int, $2::int)", sp.slotClass, id)
	sp.nextHint = 0
}

// Get implements db.AccountPoolCache, returning the running test's account-role pool if it has one.
func (sp *slotPool) Get(readonly *pgxpool.Pool, role string, kind db.PoolKind) (*pgxpool.Pool, bool) {
	sp.mu.Lock()
	s := sp.byReadonly[readonly]
	sp.mu.Unlock()
	if s == nil || s.dirty.Load() {
		return nil, false
	}
	s.acctMu.Lock()
	p := s.accountPools[accountPoolKey{role, kind}]
	s.acctMu.Unlock()
	return p, p != nil
}

// Put implements db.AccountPoolCache, taking ownership of a newly opened account-role pool for the slot.
func (sp *slotPool) Put(readonly *pgxpool.Pool, role string, kind db.PoolKind, pool *pgxpool.Pool) bool {
	sp.mu.Lock()
	s := sp.byReadonly[readonly]
	sp.mu.Unlock()
	if s == nil || s.dirty.Load() {
		return false
	}
	s.acctMu.Lock()
	defer s.acctMu.Unlock()
	if s.dirty.Load() {
		return false
	}
	if s.accountPools == nil {
		s.accountPools = make(map[accountPoolKey]*pgxpool.Pool)
	}
	if _, exists := s.accountPools[accountPoolKey{role, kind}]; exists {
		return false
	}
	s.accountPools[accountPoolKey{role, kind}] = pool
	return true
}

func (sp *slotPool) initSlot(ctx context.Context, id int32, name, role, pass string, dbExists, roleExists bool, savedFP string, urgent bool) (*slot, error) {
	ownerURL, err := withDB(sp.base, name, "", "")
	if err != nil {
		return nil, err
	}
	roURL, err := withDB(sp.base, name, role, pass)
	if err != nil {
		return nil, err
	}

	if err := sp.ensureSchemaInfo(ctx); err != nil {
		return nil, err
	}
	if dbExists && roleExists && savedFP != "" {
		owner, err := newPool(ctx, ownerURL)
		if err == nil {
			ro, err2 := newPool(ctx, roURL)
			if err2 == nil {
				s := &slot{
					id:          id,
					name:        name,
					role:        role,
					pass:        pass,
					ownerURL:    ownerURL,
					readonlyURL: roURL,
					owner:       owner,
					readonly:    ro,
					fingerprint: savedFP,
				}
				if sp.resetSlot(ctx, s, false) {
					return s, nil
				}
				s.closeResetConn()
				owner.Close()
				ro.Close()
			} else {
				owner.Close()
			}
		}
		// Existing slot was dirty or unreadable; drop and recreate cleanly.
		sp.adminMu.Lock()
		if admin, err := sp.adminConnLocked(ctx); err == nil {
			sp.dropOwnLocked(ctx, admin, name, role)
		}
		sp.adminMu.Unlock()
	} else if dbExists {
		sp.adminMu.Lock()
		if admin, err := sp.adminConnLocked(ctx); err == nil {
			sp.dropOwnLocked(ctx, admin, name, role)
		}
		sp.adminMu.Unlock()
	}

	sp.adminMu.Lock()
	firstForProcess := len(sp.made) == 0
	if firstForProcess {
		// Reserve the process's single urgent slot before releasing adminMu so only one
		// concurrent test can dip into the reserve when the disk is tight.
		sp.made[name] = true
	}
	sp.adminMu.Unlock()

	// Use a dedicated connection for template cloning so parallel tests copy databases side by side
	// instead of serializing on adminMu; withRoom's advisory promises guard disk space across them.
	copyConn, err := pgx.Connect(ctx, sp.base)
	if err == nil {
		defer copyConn.Close(context.Background())
		dropStaleVersions(ctx, copyConn, sp.hash)
		err = sp.withTemplateLocked(ctx, copyConn, func() error {
			err := sp.withRoom(ctx, copyConn, urgent || firstForProcess, func() error {
				_, err := copyConn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+
					" TEMPLATE "+pgx.Identifier{sp.tmplName}.Sanitize()+" STRATEGY FILE_COPY")
				if err == nil {
					sp.adminMu.Lock()
					sp.made[name] = true
					sp.adminMu.Unlock()
				}
				return err
			})
			if outOfSpace(err) && !errors.As(err, new(noRoom)) { // makeRoom has tidied already
				dropUnheld(ctx, copyConn) // for the next try
			}
			return err
		})
	}
	if err != nil {
		if firstForProcess {
			sp.adminMu.Lock()
			delete(sp.made, name)
			sp.adminMu.Unlock()
		}
		return nil, err
	}

	owner, err := newPool(ctx, ownerURL)
	if err != nil {
		return nil, err
	}
	if err := db.EnsureReadonlyRole(ctx, owner, role, pass); err != nil {
		owner.Close()
		return nil, err
	}
	ro, err := newPool(ctx, roURL)
	if err != nil {
		owner.Close()
		return nil, err
	}
	var fp string
	if err := owner.QueryRow(ctx, sp.fpSQL, role).Scan(&fp); err != nil {
		owner.Close()
		ro.Close()
		return nil, fmt.Errorf("fingerprint slot %s: %w", name, err)
	}
	// Persist fingerprint on the database so future test processes can verify & reuse it. Not on the
	// admin connection: tests that look for room keep that busy, and this one has its database.
	_, _ = owner.Exec(ctx, "COMMENT ON DATABASE "+pgx.Identifier{name}.Sanitize()+" IS "+quoteLiteral(fp))

	return &slot{
		id:          id,
		name:        name,
		role:        role,
		pass:        pass,
		ownerURL:    ownerURL,
		readonlyURL: roURL,
		owner:       owner,
		readonly:    ro,
		fingerprint: fp,
	}, nil
}

func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func (sp *slotPool) ensureSchemaInfo(ctx context.Context) error {
	sp.resetSQLMu.Lock()
	if sp.fpSQL != "" {
		sp.resetSQLMu.Unlock()
		return nil
	}
	sp.resetSQLMu.Unlock()

	sp.adminMu.Lock()
	admin, err := sp.adminConnLocked(ctx)
	var meta string
	if err == nil {
		err = sp.withTemplateLocked(ctx, admin, func() error {
			return admin.QueryRow(ctx,
				"SELECT coalesce(shobj_description(oid, 'pg_database'), '') FROM pg_database WHERE datname = $1",
				sp.tmplName).Scan(&meta)
		})
	}
	sp.adminMu.Unlock()
	if err != nil {
		return err
	}

	parts := strings.SplitN(meta, "|", 4)
	var emptyTables, seededTables, seqs, addedSQL []string
	if len(parts) > 0 && parts[0] != "" {
		emptyTables = strings.Split(parts[0], ",")
	}
	if len(parts) > 1 && parts[1] != "" {
		seededTables = strings.Split(parts[1], ",")
	}
	if len(parts) > 2 && parts[2] != "" {
		seqs = strings.Split(parts[2], ",")
	}
	if len(parts) > 3 {
		for _, tbl := range seededTables {
			addedSQL = append(addedSQL, "DELETE FROM "+pgx.Identifier{"public", tbl}.Sanitize()+" AS t WHERE md5(t::text) <> ALL ("+quoteLiteral("{"+parts[3]+"}")+")")
		}
	}

	// Extend fingerprintExpr with a content digest of every migration-seeded table so any
	// mutation to seeded rows (e.g. a provider's plan in settings) is detected and triggers slot recreate.
	fpExpr := fingerprintExpr
	if len(seededTables) > 0 {
		var extra strings.Builder
		for _, tbl := range seededTables {
			ident := pgx.Identifier{"public", tbl}.Sanitize()
			fmt.Fprintf(&extra, " || '#' || coalesce((SELECT md5(string_agg(t::text, '|' ORDER BY t::text)) FROM %s AS t), '')", ident)
		}
		fpExpr = "(" + fpExpr + extra.String() + ")"
	}
	fpSQL := "SELECT md5(" + fpExpr + ")"

	var tblCases []string
	for _, tbl := range emptyTables {
		ident := pgx.Identifier{"public", tbl}.Sanitize()
		tblCases = append(tblCases, fmt.Sprintf("CASE WHEN EXISTS (SELECT 1 FROM %s LIMIT 1) THEN %s END", ident, quoteLiteral(tbl)))
	}
	tblArr := "ARRAY[]::text[]"
	if len(tblCases) > 0 {
		tblArr = "array_remove(ARRAY[" + strings.Join(tblCases, ",") + "], NULL)"
	}

	var seqCases []string
	for _, seq := range seqs {
		reg := quoteLiteral(pgx.Identifier{"public", seq}.Sanitize())
		seqCases = append(seqCases, fmt.Sprintf("CASE WHEN pg_sequence_last_value(%s::regclass) IS NOT NULL THEN %s END", reg, quoteLiteral(seq)))
	}
	seqArr := "ARRAY[]::text[]"
	if len(seqCases) > 0 {
		seqArr = "array_remove(ARRAY[" + strings.Join(seqCases, ",") + "], NULL)"
	}

	inspectSQL := fmt.Sprintf(`SELECT
		md5(%s),
		%s,
		%s,
		EXISTS (
			SELECT 1 FROM pg_authid r
			WHERE starts_with(r.rolname, $1 || '_a')
			  AND (
				r.rolsuper OR r.rolbypassrls OR r.rolcreaterole
				OR NOT EXISTS (
					SELECT 1 FROM pg_db_role_setting s
					WHERE s.setrole = r.oid
					  AND 'default_transaction_read_only=on' = ANY (s.setconfig)
					  AND 'statement_timeout=10s' = ANY (s.setconfig)
				)
			  )
		)`,
		fpExpr, tblArr, seqArr)

	var locked []string
	for _, tbl := range append(append([]string{}, emptyTables...), seededTables...) {
		locked = append(locked, pgx.Identifier{"public", tbl}.Sanitize())
	}
	lockSQL := "SELECT 1"
	if len(locked) > 0 {
		lockSQL = "LOCK TABLE " + strings.Join(locked, ", ") + " IN EXCLUSIVE MODE"
	}

	sp.resetSQLMu.Lock()
	if sp.fpSQL == "" {
		sp.fpSQL = fpSQL
		sp.inspectSQL = inspectSQL
		sp.lockSQL = lockSQL
		sp.addedSQL = addedSQL
	}
	sp.resetSQLMu.Unlock()
	return nil
}

// resetSlot verifies the slot's schema/role/seed fingerprint and discovers dirty tables,
// sequences, and tampered account roles in a single prepared query on the slot's reset
// connection, once the test's own connections are closed (but one, see closeTestConns). It then deletes every
// row of every dirty table there, where session_replication_role is replica, which skips FK
// triggers: deleting accounts otherwise runs a cascade query per referencing table (58) and row.
// Skipping them cannot strand a row, because every table holding rows is dirty and emptied whole,
// a seeded table loses each row that a test added, and one whose own rows a test changed fails the fingerprint.
// Intact account roles are retained across resets.
// Returns true if the slot is clean and safe to reuse.
func (sp *slotPool) resetSlot(ctx context.Context, s *slot, warm bool) bool {
	if s.dirty.Load() {
		return false
	}
	if err := sp.ensureSchemaInfo(ctx); err != nil {
		return false
	}

	conn, err := s.resetConnection(ctx)
	if err != nil {
		return false
	}
	s.closeTestConns(ctx, warm)
	ok, err := sp.inspectAndClear(ctx, conn, s)
	if err != nil {
		s.closeResetConn()
		return false
	}
	return ok
}

// keepWarm says whether s, whose test has ended, is one of the maxWarmSlots that keep a connection. It is
// until a test takes it, or it is dropped.
func (sp *slotPool) keepWarm(s *slot) bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if !s.warm && sp.warm < maxWarmSlots {
		s.warm = true
		sp.warm++
	}
	return s.warm
}

func (sp *slotPool) coolLocked(s *slot) {
	if s.warm {
		s.warm = false
		sp.warm--
	}
}

// inspectAndClear checks and clears the slot in one transaction that first locks every table
// against writes. A test's background writer can still be inside an insert at release (a server's
// last timing flush after its context ends): its nextval already shows the sequence as used while
// its uncommitted row does not show the table as dirty, so without the lock the sequence restarts
// under a row that then survives, and the next test's insert collides with it. The lock waits for
// that writer; the inspect after it sees the row. It reports whether the slot is clean, and an
// error when the connection is no longer fit to use.
func (sp *slotPool) inspectAndClear(ctx context.Context, conn *pgx.Conn, s *slot) (bool, error) {
	b := &pgx.Batch{}
	b.Queue("BEGIN")
	b.Queue(sp.lockSQL)
	for _, q := range sp.addedSQL { // first, so what the seeded tables still hold is the migrations' own
		b.Queue(q)
	}
	b.Queue(sp.inspectSQL, s.role)
	br := conn.SendBatch(ctx, b)
	_, errBegin := br.Exec()
	_, errLock := br.Exec()
	var errAdded error
	for range sp.addedSQL {
		_, err := br.Exec()
		errAdded = errors.Join(errAdded, err)
	}
	var gotFP string
	var dirtyTables, dirtySeqs []string
	var rolesTampered bool
	errInspect := br.QueryRow().Scan(&gotFP, &dirtyTables, &dirtySeqs, &rolesTampered)
	errClose := br.Close()
	if errBegin != nil || errLock != nil || errAdded != nil || errInspect != nil || errClose != nil {
		_, _ = conn.Exec(context.Background(), "ROLLBACK")
		return false, errors.Join(errBegin, errLock, errAdded, errInspect, errClose)
	}
	if gotFP != s.fingerprint || rolesTampered {
		_, _ = conn.Exec(context.Background(), "ROLLBACK")
		return false, nil
	}
	clear := &pgx.Batch{}
	for _, tbl := range dirtyTables {
		clear.Queue("DELETE FROM " + pgx.Identifier{"public", tbl}.Sanitize())
	}
	if len(dirtySeqs) > 0 {
		// setval, not ALTER SEQUENCE ... RESTART: that is DDL, and invalidates every cached plan that
		// names the sequence (the inspect query, each INSERT that takes a default from it).
		names := make([]string, len(dirtySeqs))
		for i, seq := range dirtySeqs {
			names[i] = pgx.Identifier{"public", seq}.Sanitize()
		}
		clear.Queue("SELECT setval(seqrelid, seqstart, false) FROM pg_sequence WHERE seqrelid = ANY($1::regclass[])", names)
	}
	clear.Queue("COMMIT")
	if err := conn.SendBatch(ctx, clear).Close(); err != nil {
		_, _ = conn.Exec(context.Background(), "ROLLBACK")
		return false, err
	}
	return true, nil
}

// maxWarmSlots is how many of a process's free slots keep a connection for the next test. An idle backend
// keeps the catalog and plans it has read, tens of megabytes, so not every slot does: on a machine with
// many CPUs a suite has a slot for each. But a new backend reads the catalog and plans every query again,
// and when each test began with new ones the bot, web and db packages took twice as long. Four slots are
// as many as a CI machine has CPUs, and takeFree gives a warm one first.
const maxWarmSlots = 4

// closeTestConns closes the connections the ended test had, except one Owner connection when the slot is
// to stay warm. The owner and read-only pools stay open and connect again when used. A connection still in
// use, by a server's last write for one, closes when it is given back; so nothing here waits for it. The
// account pools go too: the next test's come from db.AccountRoles, which checks the role's password.
func (s *slot) closeTestConns(ctx context.Context, warm bool) {
	s.acctMu.Lock()
	pools := s.accountPools
	s.accountPools = nil
	s.acctMu.Unlock()
	for _, p := range pools {
		go p.Close()
	}
	s.readonly.Reset()
	if !warm || !keepOne(ctx, s.owner) {
		s.owner.Reset()
	}
}

// keepOne closes all of p's connections but one, which it makes like new. It says no, and p is to be
// reset, when there is none to keep or another is in use: only a reset closes that one as it comes back.
func keepOne(ctx context.Context, p *pgxpool.Pool) bool {
	idle := p.AcquireAllIdle(ctx)
	inUse := int(p.Stat().TotalConns()) > len(idle)
	kept := false
	for _, c := range idle {
		if !inUse && !kept && likeNew(ctx, c.Conn()) {
			kept = true
		} else {
			_ = c.Conn().Close(ctx)
		}
		c.Release()
	}
	return kept
}

// likeNew undoes what a test can leave on a session, and keeps what the backend has read: DISCARD ALL
// without the plans. A session that listens, or has statements that a test prepared by name, is not kept.
func likeNew(ctx context.Context, c *pgx.Conn) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	b := &pgx.Batch{}
	for _, q := range []string{"CLOSE ALL", "SET SESSION AUTHORIZATION DEFAULT", "RESET ROLE", "RESET ALL",
		"SELECT pg_advisory_unlock_all()", "DISCARD TEMP", "DISCARD SEQUENCES"} {
		b.Queue(q)
	}
	fresh := false
	b.Queue(`SELECT NOT EXISTS (SELECT 1 FROM pg_listening_channels()) AND NOT EXISTS (SELECT 1 FROM pg_prepared_statements WHERE from_sql)`).
		QueryRow(func(r pgx.Row) error { return r.Scan(&fresh) })
	return c.SendBatch(ctx, b).Close() == nil && fresh
}

func (sp *slotPool) release(s *slot) {
	ctx := context.Background()
	if sp.resetSlot(ctx, s, sp.keepWarm(s)) {
		sp.mu.Lock()
		sp.free = append(sp.free, s)
		sp.mu.Unlock()
		signal(sp.freed)
		return
	}

	// Dirty slot (DDL, role, or pool mutated): close pools, drop DB & roles, release lock.
	sp.mu.Lock()
	delete(sp.byName, s.name)
	delete(sp.byReadonly, s.readonly)
	sp.coolLocked(s)
	sp.mu.Unlock()

	s.closeResetConn()
	s.closeAccountPools()
	s.owner.Close()
	s.readonly.Close()

	sp.adminMu.Lock()
	if admin, err := sp.adminConnLocked(ctx); err == nil {
		sp.dropOwnLocked(ctx, admin, s.name, s.role)
		_, _ = admin.Exec(ctx, "SELECT pg_advisory_unlock($1::int, $2::int)", sp.slotClass, s.id)
	}
	sp.adminMu.Unlock()
	signal(sp.dropped)
}

// dropOwnLocked drops a database this process holds. The caller has adminMu.
func (sp *slotPool) dropOwnLocked(ctx context.Context, admin *pgx.Conn, name, role string) {
	dropSlotDB(ctx, admin, name, role)
	delete(sp.made, name)
}

func dropSlotDB(ctx context.Context, admin *pgx.Conn, name, role string) {
	_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	dropRoles(ctx, admin, role+"_a")
	_, _ = admin.Exec(ctx, "DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize())
}

func (sp *slotPool) closeAll() {
	sp.mu.Lock()
	all := sp.all
	sp.all = nil
	sp.free = nil
	sp.byName = make(map[string]*slot)
	sp.byReadonly = make(map[*pgxpool.Pool]*slot)
	sp.mu.Unlock()

	for _, s := range all {
		s.closeResetConn()
		s.closeAccountPools()
		s.owner.Close()
		s.readonly.Close()
	}

	sp.adminMu.Lock()
	sp.made = make(map[string]bool)
	if sp.admin != nil {
		_ = sp.admin.Close(context.Background())
		sp.admin = nil
	}
	sp.adminMu.Unlock()
}

// SecretBroker makes a login role for the secret broker on d (db.EnsureSecretBrokerRole) and
// returns a pool that connects as it, as `intelligence secret-broker` does. The role is dropped
// when the test ends.
func SecretBroker(t testing.TB, d DB) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	role := d.Role + "_sb"
	if err := db.EnsureSecretBrokerRole(ctx, d.Owner, role, "broker-pass"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = d.Owner.Exec(c, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", role)
		_, _ = d.Owner.Exec(c, "REVOKE CONNECT ON DATABASE "+pgx.Identifier{d.Name}.Sanitize()+" FROM "+pgx.Identifier{role}.Sanitize())
		_, _ = d.Owner.Exec(c, "DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize())
	})
	u, err := url.Parse(d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, "broker-pass")
	return openPool(t, u.String())
}

// OpenTransactions is how many of the test's own connections are in a transaction and doing nothing in
// it: what a call that leaves the server, made now, would keep locked.
func OpenTransactions(ctx context.Context, d DB) (int, error) {
	var n int
	err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND state LIKE 'idle in transaction%'`).Scan(&n)
	return n, err
}

// ContainerHost registers name as a ready container host of account, with room for a run, and the
// runtime image its runs start from.
func ContainerHost(ctx context.Context, d DB, account int64, name string) error {
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, 'key of ' || $1, now())`, []any{name, account}},
		{`INSERT INTO hosts (name, last_seen, connected, stream_id, runtime, arch, cpus, mem_total, disk_of, disk_total, disk_free, docker_version, capacity_at)
			VALUES ($1, now(), true, gen_random_uuid(), 'container', 'amd64', 8, 34359738368, 'docker', 1099511627776, 1099511627776, '27.3.1', now())`, []any{name}},
		{`INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform, versions,
				gateway_ca_sha256, catalog, catalog_captured_at, manifest, published_by, published_at)
			VALUES ('sha256:' || repeat('b', 64), 'ghcr.io/example/runtime', 'ghcr.io/example/runtime@sha256:' || repeat('b', 64), 'test', 'abc', 'linux/amd64',
				'{}', repeat('a', 64), '[]', now(), '{}', 'builder', now())`, nil},
	} {
		if _, err := d.Owner.Exec(ctx, q.sql, q.args...); err != nil {
			return err
		}
	}
	return nil
}
