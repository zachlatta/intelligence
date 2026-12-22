package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/scheduler"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// v2Host is one simulated container host in a multi-host V2 host-loss fixture.
type v2Host struct {
	name   string
	key    string
	daemon *paseotest.Daemon
	state  string
	copies string
	eng    *fakeEngine
	nw     *fakeNetwork
	m      *runner.Manager
	w      *hostclient.Watcher
	cfg    runner.HostConfig
}

func newV2Host(t *testing.T, g *v2Rig, name string, srvURL string, clientHostCfg func(*runner.HostConfig)) *v2Host {
	t.Helper()
	key := keyOf(t, g.h, name)
	if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen, stream_id, runtime, arch, cpus, mem_total, disk_of, disk_total, disk_free, docker_version, capacity_at)
		VALUES ($1, now(), gen_random_uuid(), 'container', 'amd64', 8, 34359738368, 'docker', 1099511627776, 1099511627776, '27.3.1', now())
		ON CONFLICT (name) DO UPDATE SET last_seen = now(), stream_id = gen_random_uuid(), lifecycle = 'ready', runtime = 'container', arch = 'amd64', cpus = 8,
			mem_total = 34359738368, disk_of = 'docker', disk_total = 1099511627776, disk_free = 1099511627776, docker_version = '27.3.1', capacity_at = now()`, name); err != nil {
		t.Fatal(err)
	}
	daemon := paseotest.New(t, e2eDaemonToken)
	eng := &fakeEngine{t: t, daemon: daemon, specs: map[string]runner.ContainerSpec{},
		stops: map[string]context.CancelFunc{}, dones: map[string]chan struct{}{}, runs: map[string]string{}}
	nw := &fakeNetwork{created: map[string]int{}, removed: map[string]int{}}
	state, err := os.MkdirTemp("", "ir-"+name+"-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	copies := t.TempDir()
	cfg := g.cfg
	cfg.StateDir = state
	cfg.TranscriptDir = copies
	cfg.Server = srvURL
	cfg.Key = func() (string, error) { return key, nil }
	cfg.Engine = eng
	cfg.Network = nw
	cfg.Policy = netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9}))
	if clientHostCfg != nil {
		clientHostCfg(&cfg)
	}
	m, err := runner.NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return &v2Host{
		name: name, key: key, daemon: daemon, state: state, copies: copies,
		eng: eng, nw: nw, m: m, w: &hostclient.Watcher{RunContainers: m}, cfg: cfg,
	}
}

func deliverHost(t *testing.T, g *v2Rig, hostName string, w *hostclient.Watcher) []string {
	t.Helper()
	ctx := t.Context()
	var kinds []string
	for range 12 {
		cmds, err := g.reg.Claim(ctx, hostName, fleet.ClaimOptions{}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if len(cmds) == 0 {
			return kinds
		}
		for _, c := range cmds {
			kinds = append(kinds, c.Kind)
			res, err := w.Execute(ctx, c.Wire())
			u := hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded}
			u.Result, _ = json.Marshal(res)
			if err != nil {
				u.Status, u.Error = hostclient.CommandFailed, err.Error()
			}
			if err := g.reg.UpdateCommand(ctx, hostName, u, time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := g.h.srv.wf.CommandUpdated(ctx, c.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Fatalf("%s never ran out of commands", hostName)
	return nil
}

func loseHost(t *testing.T, g *v2Rig, hostName string, ago time.Duration) {
	t.Helper()
	if _, err := g.d.Owner.Exec(t.Context(),
		`UPDATE hosts SET stream_id = NULL, last_seen = now() - $2::interval WHERE name = $1`,
		hostName, ago.String()); err != nil {
		t.Fatal(err)
	}
}

func reconnectHost(t *testing.T, g *v2Rig, hostName string) {
	t.Helper()
	if _, err := g.d.Owner.Exec(t.Context(),
		`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = now() WHERE name = $1`,
		hostName); err != nil {
		t.Fatal(err)
	}
}

func runCheckoutDir(stateDir, runID string) string {
	short := strings.ReplaceAll(runID, "-", "")[:12]
	return filepath.Join(stateDir, short, "work", "app")
}

// TestV2HostLossCleanupAutoMoveAndTerminalLoss reproduces both host-loss cleanup failures:
//  1. Auto placement: host-a lost -> run moves to host-b and completes -> host-a reconnects ->
//     host-a's abandoned guest is stopped/removed, network/credentials retired, uncheckpointed
//     work preserved separately, and both hosts' final transcript bytes & receipts kept without
//     overwriting host-b's checkpoint, phase, or run outcome.
//  2. Hard affinity: first loss of host-a waits and restarts on host-a preserving surviving
//     checkout -> second loss of host-a fails terminally -> host-a reconnects -> abandoned guest
//     is stopped/removed, uncheckpointed work preserved separately, final transcripts recorded,
//     and terminal run is never restarted.
func TestV2HostLossCleanupAutoMoveAndTerminalLoss(t *testing.T) {
	t.Parallel()

	t.Run("auto placement move to host-b then host-a reconnects", func(t *testing.T) {
		t.Parallel()
		g := newV2Rig(t)
		srv := httptest.NewServer(anon(g.h))
		t.Cleanup(srv.Close)

		// Add host-b alongside host-a (host-a is g.m / g.w; make host-a preferred initially by
		// keeping host-b offline until we lose host-a, so the run deterministically starts on host-a).
		hostB := newV2Host(t, g, "host-b", srv.URL, nil)
		loseHost(t, g, "host-b", 10*time.Minute)
		g.pass() // marks host-b lost so auto placement puts run on host-a

		def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
		def.Host = workflow.HostAuto
		wf := g.workflow("Auto host-loss cleanup", def)
		run := g.start(wf, "auto move test")
		g.pass()
		g.deliver()

		status, host, step := g.run(run)
		if status != workflow.Running || host != "host-a" || step != 0 {
			t.Fatalf("initial run = (%q, %q, %d), want (running, host-a, 0)", status, host, step)
		}

		// At step boundary on host-a: commit a change, add an untracked draft, write first part of agent log.
		coA := runCheckoutDir(g.state, run)
		if err := os.WriteFile(filepath.Join(coA, "feature.txt"), []byte("committed-on-a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		e2eGit(t, coA, "add", "feature.txt")
		e2eGit(t, coA, "commit", "-q", "-m", "work on host-a")
		if err := os.WriteFile(filepath.Join(coA, "draft.txt"), []byte("untracked-draft-on-a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		relA := writeTermClaude(t, g.state, run, termSessMain, termLine1)

		// Move to step 1 -> triggers checkpoint on host-a.
		mustSockMove(t, g.state, run, "", `{"move":"next","note":"checkpoint at step boundary"}`)
		if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint" {
			t.Fatalf("step boundary on host-a ran %v, want [run_container_checkpoint]", kinds)
		}

		// Verify checkpoint receipt on host-a has line1.
		rowBefore, ok := queryTermTranscript(t, g, run, "host-a", relA)
		if !ok || rowBefore.bytes != int64(len(termLine1)) {
			t.Fatalf("checkpoint receipt on host-a = (%+v, %v), want %d bytes", rowBefore, ok, len(termLine1))
		}

		// Append more log bytes and save work OUTSIDE the checkpoint on host-a.
		writeTermClaude(t, g.state, run, termSessMain, termLine1+termLine2)
		if err := os.WriteFile(filepath.Join(coA, "uncheckpointed.txt"), []byte("saved-after-checkpoint\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Bring host-b online, lose host-a (stream_id NULL, last_seen 6 minutes ago).
		reconnectHost(t, g, "host-b")
		loseHost(t, g, "host-a", 6*time.Minute)
		g.pass()

		// Replacement on host-b should now be placed and run from checkpoint.
		deliverHost(t, g, "host-b", hostB.w)
		status, host, step = g.run(run)
		if status != workflow.Running || host != "host-b" || step != 1 {
			t.Fatalf("after move to host-b: (%q, %q, %d), want (running, host-b, 1)", status, host, step)
		}

		// Verify host-b restored checkpointed commit & untracked draft, and does NOT have host-a's uncheckpointed file.
		coB := runCheckoutDir(hostB.state, run)
		if b, err := os.ReadFile(filepath.Join(coB, "feature.txt")); err != nil || string(b) != "committed-on-a\n" {
			t.Fatalf("host-b feature.txt = %q, %v", b, err)
		}
		if b, err := os.ReadFile(filepath.Join(coB, "draft.txt")); err != nil || string(b) != "untracked-draft-on-a\n" {
			t.Fatalf("host-b draft.txt = %q, %v", b, err)
		}

		// Host-b writes its own session log and completes the run.
		relB := writeTermClaude(t, hostB.state, run, termSessHostB, termLine3)
		mustSockMove(t, hostB.state, run, "", `{"move":"done","note":"completed on host-b"}`)
		deliverHost(t, g, "host-b", hostB.w)

		status, host, _ = g.run(run)
		if status != workflow.Succeeded || host != "host-b" {
			t.Fatalf("after completion on host-b: (%q, %q), want (succeeded, host-b)", status, host)
		}

		// Record host-b's run_containers state and latest checkpoint before host-a reconnects.
		var rcHostBefore, rcPhaseBefore string
		var rcGenBefore int
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT host, generation, phase FROM run_containers WHERE run_id = $1`, run).
			Scan(&rcHostBefore, &rcGenBefore, &rcPhaseBefore); err != nil {
			t.Fatal(err)
		}

		// Host-a reconnects!
		reconnectHost(t, g, "host-a")
		g.pass()
		kindsA := g.deliver()
		if !strings.Contains(strings.Join(kindsA, ","), hostclient.RunContainerRemoveKind) {
			t.Fatalf("after host-a reconnected, host-a ran %v, want scoped %s", kindsA, hostclient.RunContainerRemoveKind)
		}

		// Verify host-a's old container is stopped and removed!
		gen0Name, err := runner.ContainerName(run, 0)
		if err != nil {
			t.Fatal(err)
		}
		if running, _ := g.eng.Running(t.Context(), gen0Name); running {
			t.Fatalf("abandoned container %s on host-a is still running after reconnect cleanup", gen0Name)
		}

		// Verify host-a's final session bytes on disk AND receipt in run_agent_transcripts!
		wantABody := termLine1 + termLine2
		if b, err := os.ReadFile(filepath.Join(g.copies, filepath.FromSlash(relA))); err != nil || string(b) != wantABody {
			t.Fatalf("host-a copied transcript = %q (%v), want %q", b, err, wantABody)
		}
		rowA, ok := queryTermTranscript(t, g, run, "host-a", relA)
		if !ok || rowA.bytes != int64(len(wantABody)) || rowA.sha256 != termSHA(wantABody) {
			t.Fatalf("host-a final transcript receipt = (%+v, %v), want %d bytes sha %s", rowA, ok, len(wantABody), termSHA(wantABody))
		}
		// Host-b's receipt is also preserved!
		rowB, ok := queryTermTranscript(t, g, run, "host-b", relB)
		if !ok || rowB.bytes != int64(len(termLine3)) || rowB.sha256 != termSHA(termLine3) {
			t.Fatalf("host-b final transcript receipt = (%+v, %v), want %d bytes", rowB, ok, len(termLine3))
		}

		// Verify uncheckpointed work on host-a was preserved separately!
		var cleanupStatus, recoveryDir string
		var recoveryKept bool
		if err := g.d.Owner.QueryRow(t.Context(),
			`SELECT status, recovery_kept, recovery_dir FROM run_container_cleanups WHERE run_id = $1 AND host = 'host-a' AND generation = 0`, run).
			Scan(&cleanupStatus, &recoveryKept, &recoveryDir); err != nil {
			t.Fatalf("query run_container_cleanups: %v", err)
		}
		if cleanupStatus != "succeeded" || !recoveryKept || recoveryDir == "" {
			t.Fatalf("cleanup = (%q, kept=%v, dir=%q), want (succeeded, true, non-empty)", cleanupStatus, recoveryKept, recoveryDir)
		}
		recoveredFile := filepath.Join(g.state, filepath.FromSlash(recoveryDir), "app", "uncheckpointed.txt")
		if b, err := os.ReadFile(recoveredFile); err != nil || string(b) != "saved-after-checkpoint\n" {
			t.Fatalf("preserved uncheckpointed file %s = %q (%v), want saved-after-checkpoint", recoveredFile, b, err)
		}

		// Verify host-b's run_containers phase/host/generation and workflow_runs status were NOT overwritten!
		var rcHostAfter, rcPhaseAfter string
		var rcGenAfter int
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT host, generation, phase FROM run_containers WHERE run_id = $1`, run).
			Scan(&rcHostAfter, &rcGenAfter, &rcPhaseAfter); err != nil {
			t.Fatal(err)
		}
		if rcHostAfter != rcHostBefore || rcGenAfter != rcGenBefore || rcPhaseAfter != rcPhaseBefore {
			t.Fatalf("run_containers changed from (%s, g%d, %s) to (%s, g%d, %s)",
				rcHostBefore, rcGenBefore, rcPhaseBefore, rcHostAfter, rcGenAfter, rcPhaseAfter)
		}
	})

	t.Run("hard affinity first loss restarts on host-a then second loss cleans up on reconnect", func(t *testing.T) {
		t.Parallel()
		g := newV2Rig(t)

		def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
		def.Host = "host-a" // hard affinity
		wf := g.workflow("Pinned host-loss cleanup", def)
		run := g.start(wf, "pinned test")
		g.pass()
		g.deliver()

		// Step boundary on gen 0: checkpoint + save extra work & log outside checkpoint.
		coA := runCheckoutDir(g.state, run)
		if err := os.WriteFile(filepath.Join(coA, "first.txt"), []byte("gen0-commit\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		e2eGit(t, coA, "add", "first.txt")
		e2eGit(t, coA, "commit", "-q", "-m", "gen0 commit")
		relA := writeTermClaude(t, g.state, run, termSessMain, termLine1)
		mustSockMove(t, g.state, run, "", `{"move":"next","note":"checkpoint gen 0"}`)
		g.deliver()

		// Save extra uncheckpointed work before first loss.
		if err := os.WriteFile(filepath.Join(coA, "surviving.txt"), []byte("survived-first-loss\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// First loss of host-a -> waits in queue (hard affinity), NO cleanup armed!
		loseHost(t, g, "host-a", 6*time.Minute)
		g.pass()
		status, _, _ := g.run(run)
		if status != workflow.Queued {
			t.Fatalf("after first loss: status = %q, want queued", status)
		}
		var cleanups int
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM run_container_cleanups WHERE run_id = $1`, run).Scan(&cleanups); err != nil {
			t.Fatal(err)
		}
		if cleanups != 0 {
			t.Fatalf("first pinned loss armed %d cleanups, want 0", cleanups)
		}

		// Host-a returns -> scheduler restarts run on host-a (gen 1) preserving surviving checkout!
		reconnectHost(t, g, "host-a")
		g.pass()
		g.deliver()
		status, host, step := g.run(run)
		if status != workflow.Running || host != "host-a" || step != 1 {
			t.Fatalf("after first pinned retry: (%q, %q, %d), want (running, host-a, 1)", status, host, step)
		}
		if b, err := os.ReadFile(filepath.Join(coA, "surviving.txt")); err != nil || string(b) != "survived-first-loss\n" {
			t.Fatalf("surviving checkout file = %q (%v), want survived-first-loss", b, err)
		}

		// Append more log bytes and save more uncheckpointed work on gen 1.
		writeTermClaude(t, g.state, run, termSessMain, termLine1+termLine2)
		if err := os.WriteFile(filepath.Join(coA, "gen1-uncheckpointed.txt"), []byte("gen1-extra\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Second loss of host-a -> terminal failure!
		loseHost(t, g, "host-a", 6*time.Minute)
		g.pass()
		status, _, _ = g.run(run)
		if status != workflow.Failed {
			t.Fatalf("after second loss: status = %q, want failed", status)
		}

		// Host-a reconnects -> abandoned gen 1 guest is stopped/removed, work preserved, final transcripts recorded!
		reconnectHost(t, g, "host-a")
		g.pass()
		kindsA := g.deliver()
		if !strings.Contains(strings.Join(kindsA, ","), hostclient.RunContainerRemoveKind) {
			t.Fatalf("after terminal loss reconnect, host-a ran %v, want scoped %s", kindsA, hostclient.RunContainerRemoveKind)
		}

		gen1Name, err := runner.ContainerName(run, 1)
		if err != nil {
			t.Fatal(err)
		}
		if running, _ := g.eng.Running(t.Context(), gen1Name); running {
			t.Fatalf("abandoned container %s on host-a is still running after terminal loss cleanup", gen1Name)
		}

		// Run stays failed (never restarted).
		status, _, _ = g.run(run)
		if status != workflow.Failed {
			t.Fatalf("status after reconnect = %q, want failed", status)
		}

		// Final transcript bytes & receipt on host-a.
		wantBody := termLine1 + termLine2
		if b, err := os.ReadFile(filepath.Join(g.copies, filepath.FromSlash(relA))); err != nil || string(b) != wantBody {
			t.Fatalf("host-a copied transcript = %q (%v), want %q", b, err, wantBody)
		}
		rowA, ok := queryTermTranscript(t, g, run, "host-a", relA)
		if !ok || rowA.bytes != int64(len(wantBody)) || rowA.sha256 != termSHA(wantBody) {
			t.Fatalf("host-a final transcript receipt = (%+v, %v), want %d bytes", rowA, ok, len(wantBody))
		}

		// Uncheckpointed work preserved separately and visible in run_container_cleanups.
		var cleanupStatus, recoveryDir string
		var recoveryKept bool
		if err := g.d.Owner.QueryRow(t.Context(),
			`SELECT status, recovery_kept, recovery_dir FROM run_container_cleanups WHERE run_id = $1 AND host = 'host-a' AND generation = 1`, run).
			Scan(&cleanupStatus, &recoveryKept, &recoveryDir); err != nil {
			t.Fatalf("query run_container_cleanups: %v", err)
		}
		if cleanupStatus != "succeeded" || !recoveryKept || recoveryDir == "" {
			t.Fatalf("cleanup = (%q, kept=%v, dir=%q), want (succeeded, true, non-empty)", cleanupStatus, recoveryKept, recoveryDir)
		}
		recoveredFile := filepath.Join(g.state, filepath.FromSlash(recoveryDir), "app", "gen1-uncheckpointed.txt")
		if b, err := os.ReadFile(recoveredFile); err != nil || string(b) != "gen1-extra\n" {
			t.Fatalf("preserved file %s = %q (%v), want gen1-extra", recoveredFile, b, err)
		}
	})
}

func TestV2HostLossShortDisconnectAndSameHostReturnWithoutCheckout(t *testing.T) {
	t.Parallel()

	t.Run("short disconnect does not trigger loss or cleanup", func(t *testing.T) {
		t.Parallel()
		g := newV2Rig(t)
		def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
		wf := g.workflow("Short disconnect", def)
		run := g.start(wf, "short disconnect test")
		g.pass()
		g.deliver()

		// Disconnect for 1 minute (< 5m LostAfter).
		loseHost(t, g, "host-a", time.Minute)
		g.pass()

		status, host, _ := g.run(run)
		if status != workflow.Running || host != "host-a" {
			t.Fatalf("after 1m disconnect: (%q, %q), want (running, host-a)", status, host)
		}
		var cleanups int
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM run_container_cleanups WHERE run_id = $1`, run).Scan(&cleanups); err != nil {
			t.Fatal(err)
		}
		if cleanups != 0 {
			t.Fatalf("short disconnect armed %d cleanups, want 0", cleanups)
		}
		reconnectHost(t, g, "host-a")
		g.pass()
		if kinds := g.deliver(); len(kinds) != 0 {
			t.Fatalf("after short disconnect reconnect, host-a ran %v, want none", kinds)
		}
		gen0, _ := runner.ContainerName(run, 0)
		if running, _ := g.eng.Running(t.Context(), gen0); !running {
			t.Fatalf("container %s stopped on short disconnect", gen0)
		}
	})

	t.Run("first pinned retry without surviving checkout restores from checkpoint", func(t *testing.T) {
		t.Parallel()
		g := newV2Rig(t)
		def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
		def.Host = "host-a"
		wf := g.workflow("Pinned without checkout", def)
		run := g.start(wf, "pinned no checkout")
		g.pass()
		g.deliver()

		coA := runCheckoutDir(g.state, run)
		if err := os.WriteFile(filepath.Join(coA, "checkpointed.txt"), []byte("from-checkpoint\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		e2eGit(t, coA, "add", "checkpointed.txt")
		e2eGit(t, coA, "commit", "-q", "-m", "checkpointed commit")
		mustSockMove(t, g.state, run, "", `{"move":"next","note":"save checkpoint"}`)
		g.deliver()

		loseHost(t, g, "host-a", 6*time.Minute)
		g.pass()

		// Simulate checkout loss on host-a before it returns.
		if err := os.RemoveAll(coA); err != nil {
			t.Fatal(err)
		}

		reconnectHost(t, g, "host-a")
		g.pass()
		g.deliver()

		status, host, step := g.run(run)
		if status != workflow.Running || host != "host-a" || step != 1 {
			t.Fatalf("after return without checkout: (%q, %q, %d), want (running, host-a, 1)", status, host, step)
		}
		if b, err := os.ReadFile(filepath.Join(coA, "checkpointed.txt")); err != nil || string(b) != "from-checkpoint\n" {
			t.Fatalf("restored checkpointed.txt = %q (%v), want from-checkpoint", b, err)
		}
	})
}

func TestV2HostLossProlongedAbsenceAndHostProcessRestart(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	now := time.Now().UTC()
	g.sched.Now = func() time.Time { return now }

	def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	def.Host = "host-a"
	wf := g.workflow("Prolonged absence", def)
	run := g.start(wf, "prolonged absence test")
	g.pass()
	g.deliver()

	// First loss + pinned retry so gen 1 is running.
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET stream_id = NULL, last_seen = $1 WHERE name = 'host-a'`, now.Add(-6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	g.pass()
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $1 WHERE name = 'host-a'`, now); err != nil {
		t.Fatal(err)
	}
	g.pass()
	g.deliver()

	coA := runCheckoutDir(g.state, run)
	if err := os.WriteFile(filepath.Join(coA, "late-draft.txt"), []byte("after-48h\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	relA := writeTermClaude(t, g.state, run, termSessMain, termLine1+termLine2)

	// Second loss -> terminal failure.
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET stream_id = NULL, last_seen = $1 WHERE name = 'host-a'`, now.Add(-6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	g.pass()

	// Advance 48 hours while host-a stays offline and run scheduler passes repeatedly:
	// no cleanup commands should be wasted/expired while host-a is offline.
	for _, h := range []time.Duration{6 * time.Hour, 24 * time.Hour, 48 * time.Hour} {
		now = now.Add(h)
		g.pass()
	}
	var st string
	var attempts int
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT status, attempts FROM run_container_cleanups WHERE run_id = $1`, run).Scan(&st, &attempts); err != nil {
		t.Fatal(err)
	}
	if st != "pending" || attempts != 0 {
		t.Fatalf("during 48h offline: status=%q attempts=%d, want (pending, 0)", st, attempts)
	}

	// Simulate host-a process restart (new Manager + Resume on same StateDir) and reconnect after 48h!
	g.m.Close()
	m2, err := runner.NewManager(g.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m2.Close)
	if err := m2.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.m = m2
	g.w = &hostclient.Watcher{RunContainers: m2}

	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $1 WHERE name = 'host-a'`, now); err != nil {
		t.Fatal(err)
	}
	g.pass()
	deliverHost(t, g, "host-a", g.w)

	gen1, _ := runner.ContainerName(run, 1)
	if running, _ := g.eng.Running(t.Context(), gen1); running {
		t.Fatalf("container %s still running after 48h absence + host restart", gen1)
	}
	rowA, ok := queryTermTranscript(t, g, run, "host-a", relA)
	if !ok || rowA.bytes != int64(len(termLine1+termLine2)) {
		t.Fatalf("transcript after 48h + restart = (%+v, %v)", rowA, ok)
	}
	var recoveryDir string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT status, recovery_dir FROM run_container_cleanups WHERE run_id = $1`, run).Scan(&st, &recoveryDir); err != nil {
		t.Fatal(err)
	}
	if st != "succeeded" || recoveryDir == "" {
		t.Fatalf("after 48h reconnect: status=%q recoveryDir=%q", st, recoveryDir)
	}
	if b, err := os.ReadFile(filepath.Join(g.state, filepath.FromSlash(recoveryDir), "app", "late-draft.txt")); err != nil || string(b) != "after-48h\n" {
		t.Fatalf("preserved late-draft.txt = %q (%v)", b, err)
	}
}

func TestV2HostLossLegacyClientExpiredRetriesAndCancelWhileQueued(t *testing.T) {
	t.Parallel()

	t.Run("legacy client rejects unknown scoped fields and server marks failed without infinite retries", func(t *testing.T) {
		t.Parallel()
		g := newV2Rig(t)
		def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
		def.Host = "host-a"
		wf := g.workflow("Legacy client", def)
		run := g.start(wf, "legacy client test")
		g.pass()
		g.deliver()

		// Cancel while queued after first loss -> arms terminal_loss cleanup for gen 0.
		loseHost(t, g, "host-a", 6*time.Minute)
		g.pass()
		if err := g.h.srv.wf.Cancel(t.Context(), g.h.acct.ID, run); err != nil {
			t.Fatalf("Cancel queued run after host loss: %v", err)
		}

		reconnectHost(t, g, "host-a")
		g.pass()

		cmds, err := g.reg.Claim(t.Context(), "host-a", fleet.ClaimOptions{}, time.Now())
		if err != nil || len(cmds) != 1 || cmds[0].Kind != hostclient.RunContainerRemoveKind {
			t.Fatalf("claimed = %+v (%v), want 1 scoped run_container_remove", cmds, err)
		}
		// Simulate an old hostclient decoding with DisallowUnknownFields into the old 2-field struct.
		var legacy struct {
			RunID   string `json:"runId"`
			Collect bool   `json:"collect,omitempty"`
		}
		dec := json.NewDecoder(strings.NewReader(string(cmds[0].Args)))
		dec.DisallowUnknownFields()
		legacyErr := dec.Decode(&legacy)
		if legacyErr == nil || !strings.Contains(legacyErr.Error(), "unknown field") {
			t.Fatalf("legacy client decode = %v, want unknown field rejection", legacyErr)
		}
		// Report legacy client's fail-closed rejection back to the server.
		if err := g.reg.UpdateCommand(t.Context(), "host-a", hostclient.CommandUpdate{
			ID:     cmds[0].ID,
			Status: hostclient.CommandFailed,
			Error:  "run_container_remove args: " + legacyErr.Error(),
		}, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := g.h.srv.wf.CommandUpdated(t.Context(), cmds[0].ID); err != nil {
			t.Fatal(err)
		}

		// Server must mark cleanup failed immediately (no retry loop) and keep error observable.
		var st, lastErr string
		var attempts int
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT status, attempts, last_error FROM run_container_cleanups WHERE run_id = $1`, run).
			Scan(&st, &attempts, &lastErr); err != nil {
			t.Fatal(err)
		}
		if st != "failed" || attempts != 1 || !strings.Contains(lastErr, "unknown field") {
			t.Fatalf("legacy refusal cleanup = (status=%q, attempts=%d, err=%q)", st, attempts, lastErr)
		}
		// Another scheduler pass must NOT re-enqueue.
		g.pass()
		if more, err := g.reg.Claim(t.Context(), "host-a", fleet.ClaimOptions{}, time.Now()); err != nil || len(more) != 0 {
			t.Fatalf("after legacy refusal, extra commands = %+v (%v), want 0", more, err)
		}
	})

	t.Run("expired cleanup commands retry up to max_attempts then mark failed", func(t *testing.T) {
		t.Parallel()
		g := newV2Rig(t)
		now := time.Now().UTC()
		g.sched.Now = func() time.Time { return now }

		def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
		def.Host = "host-a"
		wf := g.workflow("Bounded retries", def)
		run := g.start(wf, "bounded retries test")
		g.pass()
		g.deliver()

		loseHost(t, g, "host-a", 6*time.Minute)
		g.pass()
		if err := g.h.srv.wf.Cancel(t.Context(), g.h.acct.ID, run); err != nil {
			t.Fatal(err)
		}
		now = time.Now().UTC().Add(time.Minute)
		// Keep host-a online at each step, but never answer the cleanup command so it expires.
		for range scheduler.DefaultCleanupMaxAttempts {
			if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $1 WHERE name = 'host-a'`, now); err != nil {
				t.Fatal(err)
			}
			g.pass() // dispatches attempt i+1
			now = now.Add(30 * time.Minute)
			if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $1 WHERE name = 'host-a'`, now); err != nil {
				t.Fatal(err)
			}
			g.pass() // expires attempt i+1 and schedules next (or fails on last)
			now = now.Add(20 * time.Minute)
		}

		var st, lastErr string
		var attempts int
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT status, attempts, last_error FROM run_container_cleanups WHERE run_id = $1`, run).
			Scan(&st, &attempts, &lastErr); err != nil {
			t.Fatal(err)
		}
		if st != "failed" || attempts != scheduler.DefaultCleanupMaxAttempts || lastErr == "" {
			t.Fatalf("after bounded retries: status=%q attempts=%d lastErr=%q", st, attempts, lastErr)
		}
	})
}

func TestV2HostLossLateReportsAndAccountIsolation(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	srv := httptest.NewServer(anon(g.h))
	t.Cleanup(srv.Close)
	hostB := newV2Host(t, g, "host-b", srv.URL, nil)
	loseHost(t, g, "host-b", 10*time.Minute)
	g.pass()

	def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	def.Host = workflow.HostAuto
	wf := g.workflow("Late reports & RLS", def)
	run := g.start(wf, "late reports")
	g.pass()
	g.deliver()

	// Move run from host-a to host-b.
	reconnectHost(t, g, "host-b")
	loseHost(t, g, "host-a", 6*time.Minute)
	g.pass()
	deliverHost(t, g, "host-b", hostB.w)

	gen0, _ := runner.ContainerName(run, 0)
	// Late reports from host-a must all be refused (409) and never overwrite host-b's state.
	authA := map[string]string{"Authorization": "Bearer " + g.key}
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/api/v2/runs/" + run + "/container", `{"container_id":"` + gen0 + `","generation":0,"phase":"ready"}`},
		{"/api/v2/runs/" + run + "/container/usage", `{"container_id":"` + gen0 + `","generation":0,"running":true,"cpu_usage_usec":1000}`},
		{"/api/v2/runs/" + run + "/container/agent-sessions", `{"container_id":"` + gen0 + `","generation":0,"agents":[{"id":"a1","provider":"claude","session_id":"` + termSessMain + `"}]}`},
		{"/api/v2/runs/" + run + "/credentials", `{"container_id":"` + gen0 + `","generation":0}`},
	} {
		rec := call(t, anon(g.h), http.MethodPost, tc.path, tc.body, authA)
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusConflict {
			t.Fatalf("late %s from lost host-a = %d %s, want 403 or 409", tc.path, rec.Code, rec.Body)
		}
	}

	// Verify account isolation (RLS) on run_container_cleanups via /api/sql:
	// Account 1 sees its own cleanup row; Account 2 sees 0 rows.
	code, res1 := sqlPost(t, g.h, q(`SELECT run_id::text, host, generation, status FROM run_container_cleanups`))
	if code != http.StatusOK || len(res1.Rows) != 1 {
		t.Fatalf("account 1 sql on run_container_cleanups: code=%d rows=%v, want 1 row", code, res1.Rows)
	}
	otherAcct, err := g.h.store.Create(t.Context(), "other-acct", "other-password-123")
	if err != nil {
		t.Fatal(err)
	}
	other := &testServer{Handler: g.h.Handler, srv: g.h.srv, d: g.h.d, fixture: &fixture{
		acct:   otherAcct,
		cookie: sessionFor(t, g.h.store, otherAcct),
	}}
	code2, res2 := sqlPost(t, other, q(`SELECT run_id::text FROM run_container_cleanups`))
	if code2 != http.StatusOK || len(res2.Rows) != 0 {
		t.Fatalf("account 2 sql on run_container_cleanups: code=%d rows=%v, want 0 rows (RLS isolation)", code2, res2.Rows)
	}
}

func TestV2HostLossPDWChildRetirementAndDefaultStartup(t *testing.T) {
	t.Parallel()
	g, ch := newPDWRig(t)
	ctx := t.Context()

	// Grant the workflow PDW read access so the container gets the pdw route & startup reminder.
	def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	def.Host = "host-a"
	wf := g.workflow("PDW host-loss", def)

	var acct int64
	if err := g.d.Owner.QueryRow(ctx, `SELECT account_id FROM workflows WHERE id = $1`, wf).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	if err := ch.broker.PutRoot(ctx, acct, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.CreateCatalog(ctx, acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.Grant(ctx, acct, "owner", secretbroker.GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: wf}); err != nil {
		t.Fatal(err)
	}

	run := g.start(wf, "pdw host loss test")
	g.pass()
	g.deliver()

	// Verify default PDW startup reminder was written in gen 0.
	short := strings.ReplaceAll(run, "-", "")[:12]
	startupFile := filepath.Join(g.state, short, "work", "home", ".claude", "CLAUDE.md")
	if b, err := os.ReadFile(startupFile); err != nil || !strings.Contains(string(b), runner.PDWStartupCall) {
		t.Fatalf("gen 0 PDW startup file = %q (%v), want PDWStartupCall", b, err)
	}

	// Exercise PDW through the container's gateway relay to mint a real PDW child token.
	gen0, _ := runner.ContainerName(run, 0)
	if code, body, typ := g.pdwCall(run, "skills__skill_read", startHereCall); code != http.StatusOK {
		t.Fatalf("pdw call in gen 0 failed: %d %s %s", code, typ, body)
	}
	var livePDW int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM derived_credentials WHERE kind = 'pdw_token' AND revoked_at IS NULL`).Scan(&livePDW); err != nil || livePDW != 1 {
		t.Fatalf("live PDW child tokens before loss = %d (%v), want 1", livePDW, err)
	}

	// First loss of host-a -> revokes run_credentials (host_lost) -> DB cascade revokes PDW child!
	loseHost(t, g, "host-a", 6*time.Minute)
	g.pass()

	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM derived_credentials WHERE kind = 'pdw_token' AND revoked_at IS NULL`).Scan(&livePDW); err != nil || livePDW != 0 {
		t.Fatalf("live PDW child tokens after host_lost = %d (%v), want 0", livePDW, err)
	}
	// Sweep broker PDW revocations and verify upstream synthetic PDW received the child revoke!
	if _, err := ch.broker.Sweep(ctx); err != nil {
		t.Fatalf("broker.Sweep: %v", err)
	}
	var revokeResult string
	if err := g.d.Owner.QueryRow(ctx, `SELECT revoke_result FROM derived_credentials WHERE kind = 'pdw_token' ORDER BY minted_at DESC LIMIT 1`).Scan(&revokeResult); err != nil || revokeResult != "ok" {
		t.Fatalf("PDW child revoke_result = %q (%v), want ok", revokeResult, err)
	}

	// Reconnect host-a -> first pinned retry starts gen 1 with default PDW startup preserved!
	reconnectHost(t, g, "host-a")
	g.pass()
	g.deliver()
	if b, err := os.ReadFile(startupFile); err != nil || !strings.Contains(string(b), runner.PDWStartupCall) {
		t.Fatalf("gen 1 PDW startup file after pinned retry = %q (%v), want PDWStartupCall", b, err)
	}
	if running, _ := g.eng.Running(ctx, gen0); running {
		t.Fatalf("gen 0 %s still running after gen 1 started on host-a", gen0)
	}
}
