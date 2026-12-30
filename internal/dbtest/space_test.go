package dbtest

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// sizedMigrate creates a ~28 MB database (matching a full migrated schema's footprint on disk)
// without replaying hundreds of production migrations. The padding table lives in a separate
// schema so resetSlot's public-schema inspection never scans or hashes it.
func sizedMigrate(ctx context.Context, p *pgxpool.Pool) error {
	if err := minimalMigrate(ctx, p); err != nil {
		return err
	}
	_, err := p.Exec(ctx, `
		CREATE SCHEMA pad;
		CREATE TABLE pad.fill (b text);
		ALTER TABLE pad.fill ALTER COLUMN b SET STORAGE EXTERNAL;
		INSERT INTO pad.fill SELECT repeat('x', 8000) FROM generate_series(1, 2600);`)
	return err
}

func newSizedSlotPool(base, hash string) *slotPool {
	sp := newSlotPool(base, hash)
	sp.migrate = sizedMigrate
	return sp
}

// isolatedServer starts a fast local Postgres in t.TempDir() for tests that need their own
// database catalog (e.g. mocking disk space) without needing a real size-capped Docker tmpfs.
// Falls back to smallServer when local Postgres binaries are unavailable or running as root.
func isolatedServer(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping database test in -short mode")
	}
	bindir := pgBinDir()
	if bindir == "" || os.Geteuid() == 0 {
		base, _ := smallServer(t)
		return base
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	_ = ln.Close()

	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	logFile := filepath.Join(dir, "pg.log")
	// A subtest name in t.TempDir can leave only 11 bytes for GOTMPDIR
	// before the Postgres socket exceeds Linux's 107-byte limit.
	sock, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "pgsock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sock) })
	initCmd := exec.Command(filepath.Join(bindir, "initdb"),
		"--no-sync", "-D", data, "-U", "postgres", "--auth=trust", "--encoding=UTF8", "--locale=C")
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("initdb: %v\n%s", err, out)
	}
	opts := fmt.Sprintf("-h 127.0.0.1 -p %s -k %s -c fsync=off -c full_page_writes=off -c synchronous_commit=off -c wal_level=minimal -c max_wal_senders=0 -c max_connections=200 -c shared_buffers=16MB -c autovacuum=off -c jit=off", port, sock)
	pgCtl := filepath.Join(bindir, "pg_ctl")
	if out, err := exec.Command(pgCtl, "-D", data, "-l", logFile, "-w", "-t", "30", "-o", opts, "start").CombinedOutput(); err != nil {
		pgLog, _ := os.ReadFile(logFile)
		t.Fatalf("pg_ctl start: %v\n%s\n%s", err, out, pgLog)
	}
	t.Cleanup(func() {
		_, _ = exec.Command(pgCtl, "-D", data, "-m", "immediate", "stop").CombinedOutput()
	})
	return "postgres://postgres@127.0.0.1:" + port + "/postgres?sslmode=disable"
}

const smallData = "/var/lib/postgresql/18/docker"

// smallServer is a Postgres of the test's own whose disk, a tmpfs, has room for its files and about
// eight test databases. Never the shared one: these tests fill it. It stops by itself after ten
// minutes, go test's own limit, since a killed test cannot remove it and its disk is memory.
func smallServer(t *testing.T) (base string, sh func(script string) string) {
	t.Helper()
	const image = "postgres:18-bookworm" // the one scripts/with-test-postgres uses
	docker := func(args ...string) (string, error) {
		out, err := exec.Command("docker", args...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if _, err := docker("image", "inspect", image); err != nil {
		t.Skip("no Docker, or not the test Postgres image")
	}
	out, err := docker("run", "-d", "--rm", "--pull=never", "--tmpfs", smallData+":rw,size=320m",
		"-e", "POSTGRES_PASSWORD=test", "-p", "127.0.0.1::5432", "--entrypoint", "timeout", image,
		"-s", "INT", "600", "docker-entrypoint.sh", "postgres",
		"-c", "fsync=off", "-c", "full_page_writes=off", "-c", "wal_level=minimal", "-c", "max_wal_senders=0",
		"-c", "min_wal_size=32MB", "-c", "max_wal_size=64MB", "-c", "shared_buffers=16MB", "-c", "autovacuum=off")
	if err != nil {
		t.Fatalf("docker run: %v\n%s", err, out)
	}
	id := out[strings.LastIndexByte(out, '\n')+1:]
	// -v: the image declares a volume, and docker rm leaves a container's volume behind without it.
	t.Cleanup(func() { _, _ = docker("rm", "-f", "-v", id) })
	port, err := docker("port", id, "5432/tcp")
	if err != nil {
		t.Fatalf("docker port: %v\n%s", err, port)
	}
	port, _, _ = strings.Cut(port, "\n")
	base = "postgres://postgres:test@" + port + "/postgres?sslmode=disable"
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		c, err := pgx.Connect(t.Context(), base)
		if err == nil {
			_ = c.Close(t.Context())
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the small Postgres does not answer: %v", err)
		}
	}
	return base, func(script string) string {
		t.Helper()
		out, err := docker("exec", id, "sh", "-c", script)
		if err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}
		return out
	}
}

// The image declares a volume, so each container has one of its own, which must go with it.
func TestTheSmallServerLeavesNoVolume(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping database test in -short mode")
	}
	var volume string
	t.Run("server", func(t *testing.T) {
		_, sh := smallServer(t)
		out, err := exec.Command("docker", "inspect", "-f", `{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}}{{end}}{{end}}`,
			strings.TrimSpace(sh("hostname"))).Output()
		if err != nil {
			t.Fatal(err)
		}
		volume = strings.TrimSpace(string(out))
	})
	if volume == "" {
		t.Skip("no small server, or its image declares no volume")
	}
	if exec.Command("docker", "volume", "inspect", volume).Run() == nil {
		_ = exec.Command("docker", "volume", "rm", volume).Run()
		t.Errorf("the small server left its volume %s behind", volume)
	}
}

// The same without Docker: a stand-in for the command writes down what it is asked, and something
// that only lets a client in stands in for Postgres.
// Not parallel: it changes PATH, where smallServer finds docker.
func TestTheSmallServerIsRemovedWithItsVolume(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if _, err := c.Read(make([]byte, 1024)); err == nil { // the startup message
					_, _ = io.WriteString(c, "R\x00\x00\x00\x08\x00\x00\x00\x00Z\x00\x00\x00\x05I") // no password, ready
					_, _ = io.Copy(io.Discard, c)
				}
			}()
		}
	}()
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\ncase $1 in run) echo small-server ;; port) echo " + ln.Addr().String() + " ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil { //nolint:gosec // a command must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
	t.Run("server", func(t *testing.T) { smallServer(t) })
	asked, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(asked), "\nrm -f -v small-server\n") {
		t.Errorf("the small server's volume is not removed with it; docker was asked:\n%s", asked)
	}
}

// A full suite and the tests of a few other runs, each on migrations of its own, all at work at
// once, want more databases than the disk holds. The cleanup has nothing to drop: all are in use.
func TestRunsOfSeveralVersionsShareADiskTooSmallForAll(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping database test in -short mode")
	}
	base, sh := smallServer(t)
	ctx := t.Context()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	const started = "SELECT pg_postmaster_start_time()::text || ' ' || (SELECT count(*) FROM pg_stat_activity WHERE pid = $1)"
	var before, after string
	if err := admin.QueryRow(ctx, started, admin.PgConn().PID()).Scan(&before); err != nil {
		t.Fatal(err)
	}

	// Three runs with six tests at once each: 18 databases and 3 templates on a disk for about 8.
	const versions, atOnce, tests = 3, 6, 18
	var wg sync.WaitGroup
	var ran atomic.Int32
	for v := range versions {
		sp := newSizedSlotPool(base, fmt.Sprintf("deadbeef010%d", v))
		t.Cleanup(sp.closeAll)
		queue := make(chan int, tests)
		for i := range tests {
			queue <- i
		}
		close(queue)
		var run sync.WaitGroup
		for range atOnce {
			run.Go(func() {
				for i := range queue {
					s, err := sp.acquire(ctx)
					if err != nil {
						t.Errorf("version %d, test %d: %v", v, i, err)
						return
					}
					if _, err := s.owner.Exec(ctx, `INSERT INTO accounts (username, password_hash, role_name)
						SELECT 'user' || i, repeat('x', 200), 'role' || i FROM generate_series(1, 2000) i`); err != nil {
						t.Errorf("version %d, test %d writes: %v", v, i, err)
					}
					time.Sleep(20 * time.Millisecond)
					sp.release(s)
					ran.Add(1)
				}
			})
		}
		wg.Go(func() {
			run.Wait()
			sp.closeAll() // as a test process does when it ends
		})
	}
	wg.Wait()
	if got := ran.Load(); got != versions*tests {
		t.Errorf("%d of %d tests ran", got, versions*tests)
	}
	if err := admin.QueryRow(ctx, started, admin.PgConn().PID()).Scan(&after); err != nil || after != before {
		t.Errorf("Postgres crashed on its full disk: up since %q, then %q (%v)", before, after, err)
	}
	t.Logf("disk at the end:\n%s", sh("df -m "+smallData))
}

// Processes that look for room at the same moment do not all take the same room: with one version
// they race for the slots, with several for the templates too, whose size only shows once migrated.
func TestProcessesThatLookAtOnceDoNotTakeTheSameRoom(t *testing.T) {
	t.Parallel()
	const processes, fits = 5, 4 // how many databases fit, templates included
	for name, versions := range map[string]int{"one version": 1, "a version each": processes} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := isolatedServer(t)
			count := func(ctx context.Context, c *pgx.Conn) (n int64, err error) {
				err = c.QueryRow(ctx, `SELECT count(*) FROM pg_database
					WHERE datname ~ '^(s|tmpl)_' AND datname !~ '_build$'`).Scan(&n)
				return n, err
			}
			pools := make([]*slotPool, processes)
			for i := range pools {
				pools[i] = newMinimalSlotPool(base, fmt.Sprintf("deadbeef%d%03d", versions, i%versions))
				pools[i].patience = 800 * time.Millisecond
				pools[i].disk = func(ctx context.Context, c *pgx.Conn) (diskSpace, bool) {
					n, err := count(ctx, c)
					time.Sleep(100 * time.Millisecond) // so the others look before this one takes it
					const total = 320 << 20
					return diskSpace{(fits-n)*databaseBytes + (total/8+n*growthBytes)/2, total}, err == nil
				}
			}
			if versions == 1 {
				mustAcquire(t, pools[0])
			}
			var made atomic.Int64
			var wg sync.WaitGroup
			for _, sp := range pools {
				wg.Go(func() {
					if _, err := sp.acquire(t.Context()); err == nil {
						made.Add(1)
					} else if !outOfSpace(err) {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			admin, err := pgx.Connect(t.Context(), base)
			if err != nil {
				t.Fatal(err)
			}
			defer admin.Close(context.Background())
			if n, err := count(t.Context(), admin); err != nil || n > fits || made.Load() == 0 {
				t.Errorf("%d databases on a disk for %d, %d processes got one (%v)", n, fits, made.Load(), err)
			}
			for _, sp := range pools {
				sp.closeAll()
			}
			dropUnheld(t.Context(), admin)
		})
	}
}

// Databases nobody holds go when the disk is full, those of the version that needs the room too,
// and the ones in use stay.
func TestADatabaseThatDoesNotFitTakesTheRoomOfIdleOnes(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping database test in -short mode")
	}
	base, sh := smallServer(t)
	const mine, other = "deadbeef0110", "deadbeef0111"
	idleMine, busy, sp := newSizedSlotPool(base, mine), newSizedSlotPool(base, other), newSizedSlotPool(base, mine)
	for _, p := range []*slotPool{idleMine, busy, sp} {
		t.Cleanup(p.closeAll)
	}
	held := mustAcquire(t, busy)
	idleMine.nextHint = 50 // past those sp tries first, so it cannot take them as they are
	mustAcquire(t, idleMine)
	mustAcquire(t, idleMine)
	own := mustAcquire(t, sp)
	idleMine.closeAll()
	admin, err := pgx.Connect(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	waitHeld(t, admin, mine, 1)
	// Something else takes the disk but for less than a database.
	sh("cd " + smallData + ` && dd if=/dev/zero of=ballast bs=1M count=$(($(df -Pm . | awk 'NR==2{print $4}') - 20)) 2>&1`)

	sp.disk = func(context.Context, *pgx.Conn) (diskSpace, bool) { return diskSpace{}, false }
	sp.patience = 20 * time.Second
	made := mustAcquire(t, sp) // finds the disk full only as Postgres says so
	slotWorks(t, sp, made)
	slotWorks(t, sp, own)
	slotWorks(t, busy, held)

	// With every database in use there is nothing to drop: it says so, and leaves the disk alone.
	sp.disk = diskOf
	sp.patience = 300 * time.Millisecond
	for {
		if _, err := sp.acquire(t.Context()); err != nil {
			if !outOfSpace(err) || !strings.Contains(err.Error(), "MB free") {
				t.Errorf("without room: %v", err)
			}
			break
		}
	}
	slotWorks(t, busy, held)
	// A test that ends gives its database to the one that waits.
	sp.patience = 20 * time.Second
	time.AfterFunc(200*time.Millisecond, func() { sp.release(own) })
	if got := mustAcquire(t, sp); got != own {
		t.Errorf("got %s, want %s, which the process's own test gave back", got.name, own.name)
	}
}
