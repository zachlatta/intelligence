package dbtest

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	upgradeBaseMilestone = 200
	upgradeMilestoneStep = 40
)

type upgradeMilestone struct {
	once sync.Once
	name string
	err  error
}

type upgradeCache struct {
	base       string
	prefix     string
	migDir     string
	names      []string
	mu         sync.Mutex
	milestones map[int]*upgradeMilestone
	seq        atomic.Int64
}

var (
	upgradeMu  sync.Mutex
	defaultUpg *upgradeCache
)

func migrationsDir() (string, []string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", nil, err
	}
	var dir string
	for cur := wd; ; cur = filepath.Dir(cur) {
		cand := filepath.Join(cur, "internal", "db", "migrations")
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			dir = cand
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", nil, fmt.Errorf("could not locate internal/db/migrations from %s", wd)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return dir, names, nil
}

func applyMigrations(ctx context.Context, p *pgxpool.Pool, migDir string, names []string) error {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	for _, name := range names {
		sql, err := os.ReadFile(filepath.Join(migDir, name))
		if err != nil {
			return err
		}
		version := strings.TrimSuffix(name, ".sql")
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1)", version)
			return err
		})
		if err != nil {
			return fmt.Errorf("migration %s: %w", version, err)
		}
	}
	return nil
}

func getUpgradeCache(base string) (*upgradeCache, error) {
	upgradeMu.Lock()
	defer upgradeMu.Unlock()
	if defaultUpg != nil && defaultUpg.base == base {
		return defaultUpg, nil
	}
	dir, names, err := migrationsDir()
	if err != nil {
		return nil, err
	}
	c := &upgradeCache{
		base:       base,
		prefix:     fmt.Sprintf("upg_%d_%04x", os.Getpid(), rand.IntN(1<<16)),
		migDir:     dir,
		names:      names,
		milestones: make(map[int]*upgradeMilestone),
	}
	defaultUpg = c
	return c, nil
}

func closeUpgradeTemplates() {
	upgradeMu.Lock()
	c := defaultUpg
	defaultUpg = nil
	upgradeMu.Unlock()
	if c == nil {
		return
	}
	c.mu.Lock()
	var names []string
	for _, m := range c.milestones {
		if m.name != "" {
			names = append(names, m.name)
		}
	}
	c.milestones = nil
	c.mu.Unlock()
	if len(names) == 0 {
		return
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, c.base)
	if err != nil {
		return
	}
	defer admin.Close(ctx)
	for _, name := range names {
		_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	}
}

func milestoneIndexFor(idx int) int {
	if idx < upgradeBaseMilestone {
		return 0
	}
	return upgradeBaseMilestone + ((idx-upgradeBaseMilestone)/upgradeMilestoneStep)*upgradeMilestoneStep
}

func prevMilestoneIndex(m int) int {
	if m <= upgradeBaseMilestone {
		return 0
	}
	return m - upgradeMilestoneStep
}

func (c *upgradeCache) ensureMilestone(ctx context.Context, idx int) (string, error) {
	if idx <= 0 {
		return "", nil
	}
	c.mu.Lock()
	m := c.milestones[idx]
	if m == nil {
		m = &upgradeMilestone{}
		c.milestones[idx] = m
	}
	c.mu.Unlock()

	m.once.Do(func() {
		prev := prevMilestoneIndex(idx)
		var prevName string
		if prev > 0 {
			var err error
			prevName, err = c.ensureMilestone(ctx, prev)
			if err != nil {
				m.err = err
				return
			}
		}
		dbName := fmt.Sprintf("%s_m%d", c.prefix, idx)
		admin, err := pgx.Connect(ctx, c.base)
		if err != nil {
			m.err = err
			return
		}
		defer admin.Close(context.Background())

		createSQL := "CREATE DATABASE " + pgx.Identifier{dbName}.Sanitize()
		if prevName != "" {
			createSQL += " TEMPLATE " + pgx.Identifier{prevName}.Sanitize() + " STRATEGY FILE_COPY"
		}
		if _, err := admin.Exec(ctx, createSQL); err != nil {
			m.err = err
			return
		}
		dbURL, err := withDB(c.base, dbName, "", "")
		if err != nil {
			_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)")
			m.err = err
			return
		}
		p, err := newPool(ctx, dbURL)
		if err != nil {
			_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)")
			m.err = err
			return
		}
		err = applyMigrations(ctx, p, c.migDir, c.names[prev:idx])
		p.Close()
		if err != nil {
			_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)")
			m.err = err
			return
		}
		m.name = dbName
	})
	return m.name, m.err
}

// NewBeforeMigration returns a fresh database migrated up to (but not including) the shipped
// migration named before (exact filename, or a unique suffix when before begins with "_"). It
// clones from process-local milestone templates so upgrade tests do not replay hundreds of early
// migrations from scratch. Only Owner, Name, and OwnerURL are populated; Readonly is nil.
func NewBeforeMigration(t testing.TB, before string) DB {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping database test in -short mode")
	}
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Fatal("TEST_DATABASE_URL is not set: run make test or make test-pkg PKG=./internal/yourpackage")
	}
	c, err := getUpgradeCache(base)
	if err != nil {
		t.Fatalf("init upgrade cache: %v", err)
	}
	idx := -1
	for i, n := range c.names {
		if n == before || (strings.HasPrefix(before, "_") && strings.HasSuffix(n, before)) {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("migration %q is not shipped", before)
	}

	ctx := context.Background()
	mIdx := milestoneIndexFor(idx)
	tmplName, err := c.ensureMilestone(ctx, mIdx)
	if err != nil {
		t.Fatalf("build upgrade milestone %d: %v", mIdx, err)
	}

	dbName := fmt.Sprintf("%s_t%d", c.prefix, c.seq.Add(1))
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect TEST_DATABASE_URL: %v", err)
	}
	createSQL := "CREATE DATABASE " + pgx.Identifier{dbName}.Sanitize()
	if tmplName != "" {
		createSQL += " TEMPLATE " + pgx.Identifier{tmplName}.Sanitize() + " STRATEGY FILE_COPY"
	}
	_, createErr := admin.Exec(ctx, createSQL)
	_ = admin.Close(ctx)
	if createErr != nil {
		t.Fatalf("create upgrade test database: %v", createErr)
	}

	ownerURL, err := withDB(base, dbName, "", "")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := newPool(ctx, ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		owner.Close()
		c, err := pgx.Connect(context.Background(), base)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)")
	})

	if idx > mIdx {
		if err := applyMigrations(ctx, owner, c.migDir, c.names[mIdx:idx]); err != nil {
			t.Fatalf("migrate before %s: %v", before, err)
		}
	}
	return DB{
		Owner:    owner,
		Name:     dbName,
		OwnerURL: ownerURL,
	}
}
