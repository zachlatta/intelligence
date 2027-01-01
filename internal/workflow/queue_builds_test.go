package workflow

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func hostMakingSetup(t *testing.T) *containerTrainRig {
	t.Helper()
	g := newContainerTrainRig(t)
	g.addHost("worker-b", false, 8, 16<<30, 8, 14<<30)
	g.exec(`UPDATE hosts SET runtime = 'both'`)
	g.exec(`UPDATE host_minutes SET load1 = 1`)
	g.exec(`INSERT INTO saved_setup_builds (account_id, host, pool, repo, commit_sha, fingerprint, mem, started_at, expires_at)
		VALUES (1, 'worker-a', 'default', 'example.com/team/app', repeat('a', 40), repeat('b', 64), $1, $2, $3)`,
		4<<30, g.now.Add(-time.Minute), g.now.Add(time.Hour))
	return g
}

func TestCapacityReadsLeaveSavedSetupRunning(t *testing.T) {
	t.Parallel()
	for _, read := range []string{"loadCapacity", "BotRoomsTx", "mostRoom"} {
		t.Run(read, func(t *testing.T) {
			t.Parallel()
			g := hostMakingSetup(t)
			ctx := t.Context()
			hosts := []string{"worker-a", "worker-b"}
			err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
				switch read {
				case "loadCapacity":
					_, err := g.e.loadCapacity(ctx, tx, hosts[0], g.wf)
					return err
				case "BotRoomsTx":
					rooms, err := g.e.BotRoomsTx(ctx, tx, hosts)
					if err == nil && len(rooms) != 2 {
						t.Errorf("rooms = %v", rooms)
					}
					return err
				default:
					_, why, err := g.e.mostRoom(ctx, tx, hosts, hosts[0], asking{account: 1, workflowID: g.wf})
					if err == nil && !strings.Contains(why, "2 machines") {
						t.Errorf("expected two candidates, got %q", why)
					}
					return err
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := g.one("SELECT result FROM saved_setup_builds"); got != "running" {
				t.Errorf("build after read = %s", got)
			}
		})
	}
}

func queuedFinderBesideSetup(t *testing.T, free, used int64) *containerTrainRig {
	t.Helper()
	g := hostMakingSetup(t)
	g.exec(`UPDATE host_minutes SET mem_available_min = $1 WHERE host = 'worker-a'`, free<<30)
	g.exec(`INSERT INTO saved_setup_build_minutes (build_id, account_id, minute, mem)
		SELECT id, account_id, $1, $2 FROM saved_setup_builds`, g.now.Truncate(time.Minute), used<<30)
	g.exec(`UPDATE hosts SET providers = '[{"name":"claude","models":[{"id":"sonnet"}]}]'`)
	g.exec(`UPDATE workflow_versions SET definition = '{"host":"worker-a","project":{"mode":"match","provider":"claude","model":"sonnet"},
		"steps":[{"id":"work","title":"Work","instructions":"go"}]}'`)
	g.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, host_named, title, input, status, runtime, created_at, updated_at, estimated_memory_bytes)
		VALUES (1, $1, 1, 'worker-a', true, 'task', 'work', 'queued', 'paseo', $2, $2, $3)`, g.wf, g.now, finderMemory)
	return g
}

func TestFinderAndSetupAdmissionPolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		free, peak int64
		build      string
	}{
		{"light", 7, 8, "running"},
		{"balloon", 5, 8, "running"},
		{"dynamic", 2, 1, "yielded"},
		{"dynamic history", 5, 1, "yielded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := queuedFinderBesideSetup(t, tc.free, 4)
			g.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, created_at, updated_at, estimated_memory_bytes)
				VALUES (1, $1, 1, 'worker-a', 'active', 'work', 'running', 'paseo', $2, $2, $3)`, g.wf, g.now.Add(-time.Hour), tc.peak<<30)
			switch tc.name {
			case "balloon":
				// It had 32 GiB an hour ago.
				g.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, mem_total, mem_available_min) VALUES ('worker-a', $1, 1, 8, $2, $2)`, g.now.Add(-time.Hour), 32<<30)
			case "dynamic", "dynamic history":
				g.e.Limits.DynamicAdmission = true
				// The previous minute also crossed the stop threshold with the build.
				g.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
					SELECT host, minute - interval '1 minute', samples, cpus, cpu_avg_pct, load1, mem_total, 2::bigint << 30
					FROM host_minutes WHERE host = 'worker-a'`)
				g.exec(`INSERT INTO saved_setup_build_minutes (build_id, account_id, minute, mem)
					SELECT build_id, account_id, minute - interval '1 minute', mem FROM saved_setup_build_minutes`)
			}
			if err := g.e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := g.one("SELECT status FROM workflow_runs WHERE title = 'task'"); got != FindingProject {
				t.Errorf("finder %s: %s", got, g.one("SELECT queue_reason FROM workflow_runs WHERE title = 'task'"))
			}
			if got := g.one("SELECT result FROM saved_setup_builds"); got != tc.build {
				t.Errorf("build = %s, want %s", got, tc.build)
			}
		})
	}
}

func dueImmediateFinderRetry(g *containerTrainRig) {
	g.t.Helper()
	g.exec(`UPDATE hosts SET features = array_append(features, 'start_retry_keys') WHERE name = 'worker-a'`)
	cmd := g.one(`INSERT INTO commands (host, kind, args, status, error, created_at, expires_at)
		VALUES ('worker-a', $1, '{}', 'failed', 'try again', $2, $3) RETURNING id::text`,
		hostclient.CreateAgentKind, g.now, g.now.Add(time.Minute))
	g.exec(`UPDATE workflow_runs SET priority = 'immediate', status = 'finding_project',
		pending_command = $1, launch_command = $1, project_command = $1, start_retry_at = $2`, cmd, g.now)
}

func TestQueueBypassClaimsOnlyNeededSetupMemory(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"hand", "immediate", "start now", "retry"} {
		for _, tc := range []struct {
			name  string
			free  int64
			build string
		}{
			{"needs memory", 1, "yielded"},
			{"room for both", 12, "running"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				g := queuedFinderBesideSetup(t, tc.free, 4)
				// CPU alone must neither stop this start nor displace the build.
				g.exec(`UPDATE host_minutes SET cpu_avg_pct = 100 WHERE host = 'worker-a'`)
				start := g.e.StartQueued
				switch mode {
				case "hand":
					g.exec(`UPDATE workflow_runs SET started_by_hand = true`)
				case "immediate":
					g.exec(`UPDATE workflow_runs SET priority = 'immediate'`)
				case "start now":
					id := g.one("SELECT id::text FROM workflow_runs")
					start = func(ctx context.Context) error { return g.e.StartNow(ctx, 1, id) }
				case "retry":
					dueImmediateFinderRetry(g)
					start = g.e.RetryStarts
				}
				if err := start(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := g.one("SELECT status FROM workflow_runs"); got != FindingProject {
					t.Fatalf("finder %s: %s", got, g.one("SELECT queue_reason FROM workflow_runs"))
				}
				if got := g.one("SELECT count(*)::text FROM commands WHERE status <> 'failed'"); got != "1" {
					t.Fatalf("sent %s commands, want 1", got)
				}
				if got := g.one("SELECT result FROM saved_setup_builds"); got != tc.build {
					t.Errorf("build %s, want %s", got, tc.build)
				}
			})
		}
	}
}

func TestImmediateRetryClaimsSetupBelowReserve(t *testing.T) {
	t.Parallel()
	g := queuedFinderBesideSetup(t, 1, 4)
	dueImmediateFinderRetry(g)
	// Even with the build reclaimed, 5 GiB cannot cover this floor.
	g.exec(`UPDATE hosts SET limits = jsonb_build_object('reservedMemoryBytes', $1::bigint) WHERE name = 'worker-a'`, 6<<30)
	if err := g.e.RetryStarts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.one("SELECT start_retries::text FROM workflow_runs"); got != "1" {
		t.Fatalf("sent %s retries, want 1", got)
	}
	if got := g.one("SELECT result FROM saved_setup_builds"); got != "yielded" {
		t.Errorf("build %s despite the retry below the reserve", got)
	}
}

func TestImmediateStartWaitsForNeededSetupLock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		retry              bool
		free               int64
		whileLocked, build string
	}{
		{"start", false, 1, "0", "yielded"},
		{"retry", true, 1, "0", "yielded"},
		{"room for both", false, 12, "1", "running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := queuedFinderBesideSetup(t, tc.free, 4)
			start := g.e.StartQueued
			if tc.retry {
				dueImmediateFinderRetry(g)
				start = g.e.RetryStarts
			} else {
				g.exec(`UPDATE workflow_runs SET priority = 'immediate'`)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, "SELECT FROM saved_setup_builds FOR UPDATE"); err != nil {
					return err
				}
				if err := start(ctx); err != nil {
					return err
				}
				if got := g.one("SELECT count(*)::text FROM commands WHERE status <> 'failed'"); got != tc.whileLocked {
					t.Fatalf("sent %s commands while locked, want %s", got, tc.whileLocked)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := start(ctx); err != nil {
				t.Fatal(err)
			}
			if got := g.one("SELECT count(*)::text FROM commands WHERE status <> 'failed'"); got != "1" {
				t.Fatalf("sent %s commands after unlock", got)
			}
			if got := g.one("SELECT result FROM saved_setup_builds"); got != tc.build {
				t.Errorf("after unlock: build %s, want %s", got, tc.build)
			}
		})
	}
}

func TestResidentResumeClaimsSetupMemoryForReserve(t *testing.T) {
	t.Parallel()
	g := queuedFinderBesideSetup(t, 1, 4)
	// Reply while waiting so admission sees the resident agent. A hand-started
	// run bypasses the soft limits, leaving just the hard reserve to enforce.
	id := g.one(`UPDATE workflow_runs SET status = $1, workspace_id = 'workspace', orchestrator_id = 'agent',
		project_selected = true, started_by_hand = true RETURNING id::text`, Waiting)
	g.exec(`INSERT INTO agent_minutes (host, agent_id, minute, mem_max)
		SELECT host, orchestrator_id, $1, estimated_memory_bytes FROM workflow_runs`, g.now.Truncate(time.Minute))
	g.exec(`UPDATE hosts SET limits = jsonb_build_object('reservedMemoryBytes', $1::bigint) WHERE name = 'worker-a'`, 2<<30)
	if err := g.e.Reply(t.Context(), 1, id, "continue"); err != nil {
		t.Fatal(err)
	}
	if got := g.one("SELECT status FROM workflow_runs"); got != Running {
		t.Fatalf("resume %s: %s", got, g.one("SELECT queue_reason FROM workflow_runs"))
	}
	if got := g.one("SELECT result FROM saved_setup_builds"); got != "yielded" {
		t.Errorf("build %s with only 1 GiB free below the 2 GiB reserve", got)
	}
}

func TestFinderClaimsSetupMemoryDespiteNewHostReport(t *testing.T) {
	t.Parallel()
	g := queuedFinderBesideSetup(t, 1, 4)
	// Commit a CPU report from another connection after the queue picks
	// the finder and before it launches. The original fit needed the build.
	reported := false
	g.e.Logf = func(format string, args ...any) {
		if strings.Contains(fmt.Sprintf(format, args...), "decision=dequeue") {
			g.exec(`UPDATE host_minutes SET cpu_avg_pct = 100 WHERE host = 'worker-a'`)
			reported = true
		}
	}
	if err := g.e.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !reported {
		t.Fatal("no intervening host report")
	}
	if got := g.one("SELECT status FROM workflow_runs"); got != FindingProject {
		t.Fatalf("finder %s: %s", got, g.one("SELECT queue_reason FROM workflow_runs"))
	}
	if got := g.one("SELECT result FROM saved_setup_builds"); got != "yielded" {
		t.Errorf("build %s after the finder started using its memory", got)
	}
}

func TestFinderRetriesLockedSetupClaim(t *testing.T) {
	t.Parallel()
	g := queuedFinderBesideSetup(t, 1, 4)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT FROM saved_setup_builds FOR UPDATE"); err != nil {
			return err
		}
		if err := g.e.StartQueued(ctx); err != nil {
			return err
		}
		if got := g.one("SELECT status FROM workflow_runs"); got != Queued {
			t.Errorf("while locked: finder %s", got)
		}
		if got := g.one("SELECT count(*)::text FROM commands"); got != "0" {
			t.Errorf("sent %s commands while waiting for the lock", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := g.e.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	if got := g.one("SELECT status FROM workflow_runs"); got != FindingProject {
		t.Errorf("after unlock: finder %s", got)
	}
	if got := g.one("SELECT result FROM saved_setup_builds"); got != "yielded" {
		t.Errorf("after unlock: build %s", got)
	}
}

func TestFinderFitsBesideLockedSetup(t *testing.T) {
	t.Parallel()
	g := queuedFinderBesideSetup(t, 7, 4)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT FROM saved_setup_builds FOR UPDATE"); err != nil {
			return err
		}
		return g.e.StartQueued(ctx)
	}); err != nil {
		t.Fatal(err)
	}
	if got := g.one("SELECT status FROM workflow_runs"); got != FindingProject {
		t.Errorf("finder %s despite spare room", got)
	}
	if got := g.one("SELECT result FROM saved_setup_builds"); got != "running" {
		t.Errorf("build = %s", got)
	}
}

func TestV1AdmissionTakesOnlyNeededSetupMemory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		free, used    int64
		status, build string
	}{
		{"spare room", 12, 1, FindingProject, "running"},
		{"needs booked memory", 4, 0, FindingProject, "yielded"},
		{"needs measured memory", 1, 4, FindingProject, "yielded"},
		{"still too full", 1, 1, Queued, "running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := queuedFinderBesideSetup(t, tc.free, tc.used)
			if err := g.e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := g.one("SELECT status FROM workflow_runs"); got != tc.status {
				t.Errorf("status = %s, want %s (%s)", got, tc.status, g.one("SELECT queue_reason || error FROM workflow_runs"))
			}
			if got := g.one("SELECT result FROM saved_setup_builds"); got != tc.build {
				t.Errorf("build = %s, want %s", got, tc.build)
			}
		})
	}
}

func passedOverWorkerA(ctx context.Context, tx pgx.Tx, g *containerTrainRig) error {
	g.t.Helper()
	u := &usualRoom{lacking: map[string]string{"worker-a": "usually lacks it"}}
	why, err := g.e.passedOver(ctx, tx, u, []string{"worker-a", "worker-b"}, asking{account: 1, workflowID: g.wf})
	if err == nil && why != "worker-a has room now, but usually lacks it" {
		g.t.Errorf("passed over %q, want worker-a", why)
	}
	return err
}

func TestPassedOverLeavesSetupClaimable(t *testing.T) {
	t.Parallel()
	g := queuedFinderBesideSetup(t, 1, 4)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
		if err := passedOverWorkerA(ctx, tx, g); err != nil {
			return err
		}
		// Use other connections while the look's transaction is still open.
		if _, err := g.p.Exec(ctx, "SELECT FROM saved_setup_builds FOR UPDATE NOWAIT"); err != nil {
			t.Errorf("lock the build after a look: %v", err)
		}
		if err := g.e.StartQueued(ctx); err != nil {
			return err
		}
		if got := g.one("SELECT status FROM workflow_runs"); got != FindingProject {
			t.Errorf("finder %s: %s", got, g.one("SELECT queue_reason FROM workflow_runs"))
		}
		if got := g.one("SELECT result FROM saved_setup_builds"); got != "yielded" {
			t.Errorf("build %s after the finder took its memory", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPassedOverNamesHostWithLockedSetup(t *testing.T) {
	t.Parallel()
	g := queuedFinderBesideSetup(t, 1, 4)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := pgx.BeginFunc(ctx, g.p, func(locked pgx.Tx) error {
		if _, err := locked.Exec(ctx, "SELECT FROM saved_setup_builds FOR UPDATE"); err != nil {
			return err
		}
		return pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error { return passedOverWorkerA(ctx, tx, g) })
	}); err != nil {
		t.Fatal(err)
	}
}
