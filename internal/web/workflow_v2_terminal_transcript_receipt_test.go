package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	termSessMain  = "4d1e2f30-0000-4000-8000-0000000000a1"
	termSessOther = "4d1e2f30-0000-4000-8000-0000000000a2"
	termSessHostB = "4d1e2f30-0000-4000-8000-0000000000b1"
	termLine1     = `{"step":1,"msg":"first"}` + "\n"
	termLine2     = `{"step":2,"msg":"second"}` + "\n"
	termLine3     = `{"step":3,"msg":"third"}` + "\n"
)

func termSHA(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func writeTermClaude(t *testing.T, stateDir, runID, sessID, body string) string {
	t.Helper()
	short := strings.ReplaceAll(runID, "-", "")[:12]
	p := filepath.Join(stateDir, short, "work", "home", ".claude", "projects", "-work-app", sessID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return ".claude/projects/" + runner.TranscriptPrefix(runID) + "-work-app/" + sessID + ".jsonl"
}

type termTranscriptRow struct {
	provider      string
	sessionID     string
	bytes         int64
	sha256        string
	commandID     string
	firstCopiedAt time.Time
	copiedAt      time.Time
}

func queryTermTranscript(t *testing.T, g *v2Rig, runID, host, relPath string) (termTranscriptRow, bool) {
	t.Helper()
	var r termTranscriptRow
	err := g.d.Owner.QueryRow(t.Context(), `SELECT provider, session_id, bytes, sha256, command_id, first_copied_at, copied_at
		FROM run_agent_transcripts WHERE run_id = $1 AND host = $2 AND path = $3`, runID, host, relPath).
		Scan(&r.provider, &r.sessionID, &r.bytes, &r.sha256, &r.commandID, &r.firstCopiedAt, &r.copiedAt)
	if err != nil {
		return termTranscriptRow{}, false
	}
	return r, true
}

func startV2TermRun(t *testing.T, g *v2Rig) (string, string) {
	t.Helper()
	wf := g.workflow("Term receipt", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run := g.start(wf, "test terminal receipt")
	g.pass()
	g.deliver()
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("run status = %q, want running", status)
	}
	var orch string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil {
		t.Fatal(err)
	}
	return run, orch
}

func mustSockMove(t *testing.T, stateDir, run, agent, body string) {
	t.Helper()
	sock := filepath.Join(stateDir, strings.ReplaceAll(run, "-", "")[:12], "io", runner.AgentSockName)
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://agent/api/workflow-runs/"+run+"/moves", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if agent != "" {
		req.Header.Set(workflow.AgentHeader, agent)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("sockMove %s: %v", body, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sockMove %s: %d %s", body, resp.StatusCode, b)
	}
}

func runViaHostRunner(t *testing.T, w *hostclient.Watcher, cmd hostclient.Command, disconnect bool) (*hostclient.Runner, hostclient.CommandUpdate) {
	t.Helper()
	var mu sync.Mutex
	var last hostclient.CommandUpdate
	gotFinal := make(chan hostclient.CommandUpdate, 1)
	r := &hostclient.Runner{
		Exec:  w.Execute,
		Retry: 5 * time.Millisecond,
		Report: func(_ context.Context, u hostclient.CommandUpdate) error {
			mu.Lock()
			last = u
			mu.Unlock()
			if u.Status == hostclient.CommandSucceeded || u.Status == hostclient.CommandFailed {
				select {
				case gotFinal <- u:
				default:
				}
				if disconnect {
					return errors.New("stream disconnected")
				}
			}
			return nil
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	r.Handle(ctx, cmd)
	<-gotFinal
	cancel()
	r.Wait()
	mu.Lock()
	defer mu.Unlock()
	return r, last
}

func TestV2TerminalTranscriptReceiptNormalAndSameProcessRecovery(t *testing.T) {
	t.Parallel()
	for _, sameProcessDisconnect := range []bool{false, true} {
		name := "normal delivery"
		if sameProcessDisconnect {
			name = "same-process disconnect and replay"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newV2Rig(t)
			ctx := t.Context()
			run, orch := startV2TermRun(t, g)

			// Step 1: write line1, move next -> checkpoint succeeds.
			rel := writeTermClaude(t, g.state, run, termSessMain, termLine1)
			mustSockMove(t, g.state, run, orch, `{"move":"next","summary":"step 1 done"}`)
			if kinds := g.deliver(); strings.Join(kinds, ",") != hostclient.RunContainerCheckpointKind {
				t.Fatalf("after next ran %v, want checkpoint", kinds)
			}
			cpRow, ok := queryTermTranscript(t, g, run, "host-a", rel)
			if !ok || cpRow.sha256 != termSHA(termLine1) {
				t.Fatalf("after checkpoint row = %+v (ok=%v)", cpRow, ok)
			}

			// Step 2: append line2, move done -> archive removal queued.
			writeTermClaude(t, g.state, run, termSessMain, termLine1+termLine2)
			mustSockMove(t, g.state, run, orch, `{"move":"done","summary":"all done"}`)

			cmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now())
			if err != nil || len(cmds) != 1 || cmds[0].Kind != hostclient.RunContainerRemoveKind {
				t.Fatalf("claimed %+v (%v)", cmds, err)
			}
			archiveCmd := cmds[0]

			hr, u := runViaHostRunner(t, g.w, archiveCmd.Wire(), sameProcessDisconnect)
			if u.Status != hostclient.CommandSucceeded {
				t.Fatalf("archive status = %+v", u)
			}

			tFinal := time.Now().UTC().Truncate(time.Microsecond)
			if sameProcessDisconnect {
				// Reconnect with Replay: true; original hostclient.Runner resends cached full result.
				reclaimed, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{Replay: true}, tFinal)
				if err != nil || len(reclaimed) != 1 || reclaimed[0].ID != archiveCmd.ID || reclaimed[0].Attempts != 2 {
					t.Fatalf("reclaimed %+v (%v)", reclaimed, err)
				}
				var resent hostclient.CommandUpdate
				delivered := make(chan struct{})
				hr.Report = func(_ context.Context, up hostclient.CommandUpdate) error {
					resent = up
					close(delivered)
					return nil
				}
				hr.Handle(ctx, reclaimed[0].Wire())
				<-delivered
				hr.Wait()
				u = resent
			}

			if err := g.reg.UpdateCommand(ctx, "host-a", u, tFinal); err != nil {
				t.Fatal(err)
			}
			if err := g.h.srv.wf.CommandUpdated(ctx, archiveCmd.ID); err != nil {
				t.Fatal(err)
			}

			// Verify host file bytes, commands row, and run_agent_transcripts row.
			hostBytes, err := os.ReadFile(filepath.Join(g.copies, filepath.FromSlash(rel)))
			if err != nil || string(hostBytes) != termLine1+termLine2 {
				t.Fatalf("host file = %q (%v), want %q", hostBytes, err, termLine1+termLine2)
			}
			cRow, err := g.reg.Command(ctx, archiveCmd.ID)
			if err != nil || cRow.Status != hostclient.CommandSucceeded {
				t.Fatalf("command row = %+v (%v)", cRow, err)
			}
			got, ok := queryTermTranscript(t, g, run, "host-a", rel)
			if !ok || got.sha256 != termSHA(termLine1+termLine2) || got.bytes != int64(len(termLine1+termLine2)) ||
				got.commandID != archiveCmd.ID || got.provider != "claude" || got.sessionID != termSessMain ||
				!got.copiedAt.Equal(tFinal) || !got.firstCopiedAt.Equal(cpRow.firstCopiedAt) {
				t.Fatalf("final row = %+v, want sha=%s cmd=%s copiedAt=%v firstCopiedAt=%v",
					got, termSHA(termLine1+termLine2), archiveCmd.ID, tFinal, cpRow.firstCopiedAt)
			}

			// Repeating the final reply must not change copied_at.
			if err := g.reg.UpdateCommand(ctx, "host-a", u, tFinal.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			if err := g.h.srv.wf.CommandUpdated(ctx, archiveCmd.ID); err != nil {
				t.Fatal(err)
			}
			gotAgain, _ := queryTermTranscript(t, g, run, "host-a", rel)
			if !gotAgain.copiedAt.Equal(tFinal) {
				t.Fatalf("repeating final reply changed copied_at: %v -> %v", tFinal, gotAgain.copiedAt)
			}
		})
	}
}

func TestV2TerminalTranscriptReceiptHostRestartRecoveryAndUncertainty(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		uncertain bool
		corrupt   func(t *testing.T, g *v2Rig, cmdID string, hostNow *atomic.Int64)
	}{
		{name: "ordinary restart recovers final receipt"},
		{
			name:      "missing receipt reports uncertainty",
			uncertain: true,
			corrupt: func(t *testing.T, g *v2Rig, cmdID string, _ *atomic.Int64) {
				if err := os.Remove(filepath.Join(g.state, "remove-receipts", cmdID+".json")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:      "damaged receipt reports uncertainty",
			uncertain: true,
			corrupt: func(t *testing.T, g *v2Rig, cmdID string, _ *atomic.Int64) {
				p := filepath.Join(g.state, "remove-receipts", cmdID+".json")
				if err := os.WriteFile(p, []byte(`{"broken":true}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:      "expired receipt reports uncertainty",
			uncertain: true,
			corrupt: func(_ *testing.T, _ *v2Rig, _ string, hostNow *atomic.Int64) {
				hostNow.Add(int64(48 * time.Hour))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var hostNow atomic.Int64
			hostNow.Store(time.Now().UTC().UnixNano())
			g := newV2RigWith(t, func(c *runner.HostConfig, _ string) {
				c.Now = func() time.Time { return time.Unix(0, hostNow.Load()).UTC() }
			})
			ctx := t.Context()
			run, orch := startV2TermRun(t, g)

			rel := writeTermClaude(t, g.state, run, termSessMain, termLine1)
			mustSockMove(t, g.state, run, orch, `{"move":"next","summary":"step 1 done"}`)
			g.deliver()
			cpRow, ok := queryTermTranscript(t, g, run, "host-a", rel)
			if !ok || cpRow.sha256 != termSHA(termLine1) {
				t.Fatalf("checkpoint row = %+v", cpRow)
			}

			writeTermClaude(t, g.state, run, termSessMain, termLine1+termLine2)
			mustSockMove(t, g.state, run, orch, `{"move":"done","summary":"done"}`)

			cmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now())
			if err != nil || len(cmds) != 1 || cmds[0].Kind != hostclient.RunContainerRemoveKind {
				t.Fatalf("claimed %+v (%v)", cmds, err)
			}
			archiveCmd := cmds[0]

			// Execute archive on original host client, disconnect BEFORE Registry.UpdateCommand.
			_, firstUp := runViaHostRunner(t, g.w, archiveCmd.Wire(), true)
			if firstUp.Status != hostclient.CommandSucceeded {
				t.Fatalf("first attempt status = %+v", firstUp)
			}
			if tc.corrupt != nil {
				tc.corrupt(t, g, archiveCmd.ID, &hostNow)
			}

			// Restart host client (new Manager + new hostclient.Runner on same StateDir).
			restarted := g.restartedHost()
			reclaimed, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{Replay: true}, time.Now())
			if err != nil || len(reclaimed) != 1 || reclaimed[0].ID != archiveCmd.ID || reclaimed[0].Attempts != 2 {
				t.Fatalf("reclaimed %+v (%v)", reclaimed, err)
			}
			_, replayUp := runViaHostRunner(t, restarted, reclaimed[0].Wire(), false)

			tCommit := time.Now().UTC().Truncate(time.Microsecond)
			if err := g.reg.UpdateCommand(ctx, "host-a", replayUp, tCommit); err != nil {
				t.Fatal(err)
			}
			if err := g.h.srv.wf.CommandUpdated(ctx, archiveCmd.ID); err != nil {
				t.Fatal(err)
			}

			// Host file bytes must still hold line1+line2 in all cases.
			hostBytes, err := os.ReadFile(filepath.Join(g.copies, filepath.FromSlash(rel)))
			if err != nil || string(hostBytes) != termLine1+termLine2 {
				t.Fatalf("host bytes = %q (%v)", hostBytes, err)
			}
			cRow, err := g.reg.Command(ctx, archiveCmd.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, ok := queryTermTranscript(t, g, run, "host-a", rel)
			if !ok {
				t.Fatal("missing transcript row")
			}

			if tc.uncertain {
				if cRow.Status != hostclient.CommandFailed || !strings.Contains(cRow.Error, "uncertain") {
					t.Fatalf("expected uncertain failed command, got %+v", cRow)
				}
				var res hostclient.CommandResult
				_ = json.Unmarshal(cRow.Result, &res)
				if res.RunContainer == nil || res.RunContainer.Remove == nil || !res.RunContainer.Remove.Uncertain {
					t.Fatalf("expected structured Uncertain=true, got %s", cRow.Result)
				}
				// Earlier checkpoint row must remain intact.
				if got.sha256 != cpRow.sha256 || got.commandID != cpRow.commandID {
					t.Fatalf("uncertain redelivery altered earlier checkpoint row: %+v vs %+v", got, cpRow)
				}
				return
			}

			if cRow.Status != hostclient.CommandSucceeded {
				t.Fatalf("replayed command status = %+v", cRow)
			}
			var res hostclient.CommandResult
			_ = json.Unmarshal(cRow.Result, &res)
			if res.RunContainer == nil || res.RunContainer.Remove == nil || !res.RunContainer.Remove.Replayed {
				t.Fatalf("expected Replayed=true, got %s", cRow.Result)
			}
			if got.sha256 != termSHA(termLine1+termLine2) || got.bytes != int64(len(termLine1+termLine2)) ||
				got.commandID != archiveCmd.ID || !got.copiedAt.Equal(tCommit) {
				t.Fatalf("final transcript row = %+v, want sha=%s cmd=%s", got, termSHA(termLine1+termLine2), archiveCmd.ID)
			}
		})
	}
}

func TestV2TerminalTranscriptReceiptStopBeforeCommandUpdatedAndLateCheckpoint(t *testing.T) {
	t.Parallel()
	t.Run("stop after UpdateCommand before CommandUpdated", func(t *testing.T) {
		t.Parallel()
		g := newV2Rig(t)
		ctx := t.Context()
		run, orch := startV2TermRun(t, g)

		rel := writeTermClaude(t, g.state, run, termSessMain, termLine1)
		mustSockMove(t, g.state, run, orch, `{"move":"next","summary":"step 1"}`)
		g.deliver()

		writeTermClaude(t, g.state, run, termSessMain, termLine1+termLine2)
		mustSockMove(t, g.state, run, orch, `{"move":"done","summary":"done"}`)
		cmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now())
		if err != nil || len(cmds) != 1 {
			t.Fatalf("claimed %+v (%v)", cmds, err)
		}
		_, u := runViaHostRunner(t, g.w, cmds[0].Wire(), false)
		tCommit := time.Now().UTC().Truncate(time.Microsecond)
		// Commit ONLY Registry.UpdateCommand (simulate server crash before Engine.CommandUpdated).
		if err := g.reg.UpdateCommand(ctx, "host-a", u, tCommit); err != nil {
			t.Fatal(err)
		}
		got, ok := queryTermTranscript(t, g, run, "host-a", rel)
		if !ok || got.sha256 != termSHA(termLine1+termLine2) || got.commandID != cmds[0].ID || !got.copiedAt.Equal(tCommit) {
			t.Fatalf("before CommandUpdated row = %+v, want atomic commit", got)
		}
		// Calling CommandUpdated later must be a no-op that preserves copied_at.
		if err := g.h.srv.wf.CommandUpdated(ctx, cmds[0].ID); err != nil {
			t.Fatal(err)
		}
		got2, _ := queryTermTranscript(t, g, run, "host-a", rel)
		if !got2.copiedAt.Equal(tCommit) {
			t.Fatalf("CommandUpdated changed copied_at: %v -> %v", tCommit, got2.copiedAt)
		}
	})

	t.Run("late first checkpoint reply and duplicate after final", func(t *testing.T) {
		t.Parallel()
		g := newV2Rig(t)
		ctx := t.Context()
		run, orch := startV2TermRun(t, g)

		relMain := writeTermClaude(t, g.state, run, termSessMain, termLine1)
		relOther := writeTermClaude(t, g.state, run, termSessOther, termLine1)
		mustSockMove(t, g.state, run, orch, `{"move":"next","summary":"step 1"}`)
		cpCmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now())
		if err != nil || len(cpCmds) != 1 || cpCmds[0].Kind != hostclient.RunContainerCheckpointKind {
			t.Fatalf("claimed cp %+v (%v)", cpCmds, err)
		}
		// Execute cp1 on host, but HOLD its first valid reply!
		_, heldCP := runViaHostRunner(t, g.w, cpCmds[0].Wire(), true)

		// Remove other session and append line2 to main before done.
		short := strings.ReplaceAll(run, "-", "")[:12]
		_ = os.Remove(filepath.Join(g.state, short, "work", "home", ".claude", "projects", "-work-app", termSessOther+".jsonl"))
		writeTermClaude(t, g.state, run, termSessMain, termLine1+termLine2)
		mustSockMove(t, g.state, run, orch, `{"move":"done","summary":"done"}`)

		// Claim and commit archive removal FIRST.
		remCmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now())
		if err != nil || len(remCmds) != 1 || remCmds[0].Kind != hostclient.RunContainerRemoveKind {
			t.Fatalf("claimed remove %+v (%v)", remCmds, err)
		}
		_, remUp := runViaHostRunner(t, g.w, remCmds[0].Wire(), false)
		tFinal := time.Now().UTC().Truncate(time.Microsecond)
		if err := g.reg.UpdateCommand(ctx, "host-a", remUp, tFinal); err != nil {
			t.Fatal(err)
		}
		if err := g.h.srv.wf.CommandUpdated(ctx, remCmds[0].ID); err != nil {
			t.Fatal(err)
		}

		// Now deliver the held first valid reply of cp1 AND its duplicate!
		for i := range 2 {
			if err := g.reg.UpdateCommand(ctx, "host-a", heldCP, tFinal.Add(time.Duration(i+1)*time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := g.h.srv.wf.CommandUpdated(ctx, cpCmds[0].ID); err != nil {
				t.Fatal(err)
			}
		}

		gotMain, ok := queryTermTranscript(t, g, run, "host-a", relMain)
		if !ok || gotMain.sha256 != termSHA(termLine1+termLine2) || gotMain.commandID != remCmds[0].ID || !gotMain.copiedAt.Equal(tFinal) {
			t.Fatalf("main row overwritten by late cp1: %+v", gotMain)
		}
		gotOther, ok := queryTermTranscript(t, g, run, "host-a", relOther)
		if !ok || gotOther.sha256 != termSHA(termLine1) || gotOther.commandID != cpCmds[0].ID {
			t.Fatalf("earlier evidence for other path lost: %+v (ok=%v)", gotOther, ok)
		}
	})

	t.Run("rejected receipt write rolls back and retries cleanly", func(t *testing.T) {
		t.Parallel()
		g := newV2Rig(t)
		ctx := t.Context()
		run, orch := startV2TermRun(t, g)

		mustSockMove(t, g.state, run, orch, `{"move":"next","summary":"step 1"}`)
		g.deliver()
		rel := writeTermClaude(t, g.state, run, termSessMain, termLine1+termLine2)
		mustSockMove(t, g.state, run, orch, `{"move":"done","summary":"done"}`)
		cmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now())
		if err != nil || len(cmds) != 1 {
			t.Fatalf("claimed %+v (%v)", cmds, err)
		}
		_, u := runViaHostRunner(t, g.w, cmds[0].Wire(), false)

		if _, err := g.d.Owner.Exec(ctx, `
			CREATE FUNCTION fail_v2_receipt() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'injected receipt write failure'; END $$;
			CREATE TRIGGER fail_v2_receipt_trg BEFORE INSERT OR UPDATE ON run_agent_transcripts
			FOR EACH ROW EXECUTE FUNCTION fail_v2_receipt();
		`); err != nil {
			t.Fatal(err)
		}
		if err := g.reg.UpdateCommand(ctx, "host-a", u, time.Now()); err == nil {
			t.Fatal("expected UpdateCommand error on rejected receipt write")
		}
		cRow, _ := g.reg.Command(ctx, cmds[0].ID)
		if cRow.Status != hostclient.CommandSent {
			t.Fatalf("command status = %q after rejected write, want sent", cRow.Status)
		}

		if _, err := g.d.Owner.Exec(ctx, `DROP TRIGGER fail_v2_receipt_trg ON run_agent_transcripts; DROP FUNCTION fail_v2_receipt();`); err != nil {
			t.Fatal(err)
		}
		// Restarted host replays from local removal receipt on reconnect!
		restarted := g.restartedHost()
		reclaimed, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{Replay: true}, time.Now())
		if err != nil || len(reclaimed) != 1 || reclaimed[0].ID != cmds[0].ID {
			t.Fatalf("reclaimed %+v (%v)", reclaimed, err)
		}
		_, replayUp := runViaHostRunner(t, restarted, reclaimed[0].Wire(), false)
		if err := g.reg.UpdateCommand(ctx, "host-a", replayUp, time.Now()); err != nil {
			t.Fatalf("retry UpdateCommand: %v", err)
		}
		if err := g.h.srv.wf.CommandUpdated(ctx, cmds[0].ID); err != nil {
			t.Fatal(err)
		}
		got, ok := queryTermTranscript(t, g, run, "host-a", rel)
		if !ok || got.sha256 != termSHA(termLine1+termLine2) || got.commandID != cmds[0].ID {
			t.Fatalf("after retry row = %+v", got)
		}
	})
}

func TestV2TerminalTranscriptReceiptMoveAndPinnedControls(t *testing.T) {
	t.Parallel()
	for _, restartOldHost := range []bool{false, true} {
		name := "move with delayed checkpoint"
		if restartOldHost {
			name = "move with old host restart and delayed checkpoint"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newV2Rig(t)
			ctx := t.Context()

			// Register second container host host-b in the same account.
			keyB := keyOf(t, g.h, "host-b")
			if _, err := g.d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen, stream_id, runtime, arch, cpus, mem_total, disk_of, disk_total, disk_free, docker_version, capacity_at)
				VALUES ('host-b', now(), gen_random_uuid(), 'container', 'amd64', 8, 34359738368, 'docker', 1099511627776, 1099511627776, '27.3.1', now())`); err != nil {
				t.Fatal(err)
			}
			daemonB := paseotest.New(t, e2eDaemonToken)
			engB := &fakeEngine{t: t, daemon: daemonB, specs: map[string]runner.ContainerSpec{},
				stops: map[string]context.CancelFunc{}, dones: map[string]chan struct{}{}, runs: map[string]string{}}
			nwB := &fakeNetwork{created: map[string]int{}, removed: map[string]int{}}
			stateB, err := os.MkdirTemp("", "ir")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(stateB) })
			copiesB := t.TempDir()
			cfgB := g.cfg
			cfgB.StateDir, cfgB.TranscriptDir = stateB, copiesB
			cfgB.Key = func() (string, error) { return keyB, nil }
			cfgB.Engine, cfgB.Network = engB, nwB
			mB, err := runner.NewManager(cfgB)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(mB.Close)
			wB := &hostclient.Watcher{RunContainers: mB}

			// Start run on host-a (gen 0).
			run, orch := startV2TermRun(t, g)
			relA := writeTermClaude(t, g.state, run, termSessMain, termLine1)
			mustSockMove(t, g.state, run, orch, `{"move":"next","summary":"step 1"}`)
			cpCmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now())
			if err != nil || len(cpCmds) != 1 || cpCmds[0].Kind != hostclient.RunContainerCheckpointKind {
				t.Fatalf("claimed cp %+v (%v)", cpCmds, err)
			}
			// Execute cp on host-a, HOLD its first valid reply.
			_, heldCP := runViaHostRunner(t, g.w, cpCmds[0].Wire(), true)

			// Append line2 on host-a before host-a retires its generation.
			writeTermClaude(t, g.state, run, termSessMain, termLine1+termLine2)

			// Enqueue retirement removal on host-a (NOT workflow_runs.archive_command).
			remAArgs, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: run, Collect: true})
			remACmd, err := g.reg.Enqueue(ctx, "host-a", hostclient.RunContainerRemoveKind, remAArgs, time.Hour, time.Now().Add(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			claimedA, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now().Add(2*time.Second))
			if err != nil || len(claimedA) != 1 || claimedA[0].ID != remACmd.ID {
				t.Fatalf("claimed remA %+v (%v)", claimedA, err)
			}
			_, remAUp := runViaHostRunner(t, g.w, claimedA[0].Wire(), restartOldHost)
			if restartOldHost {
				restartedA := g.restartedHost()
				reclaimedA, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{Replay: true}, time.Now().Add(3*time.Second))
				if err != nil {
					t.Fatal(err)
				}
				var found *fleet.Command
				for i := range reclaimedA {
					if reclaimedA[i].ID == remACmd.ID {
						found = &reclaimedA[i]
					}
				}
				if found == nil {
					t.Fatalf("remA not redelivered: %+v", reclaimedA)
				}
				_, remAUp = runViaHostRunner(t, restartedA, found.Wire(), false)
			}
			tRemA := time.Now().UTC().Truncate(time.Microsecond)
			if err := g.reg.UpdateCommand(ctx, "host-a", remAUp, tRemA); err != nil {
				t.Fatal(err)
			}
			if err := g.h.srv.wf.CommandUpdated(ctx, remACmd.ID); err != nil {
				t.Fatal(err)
			}

			// Move run to host-b (gen 1), run session there, and complete archive_command on host-b.
			if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET host = 'host-b' WHERE id = $1`, run); err != nil {
				t.Fatal(err)
			}
			if _, err := mB.Create(ctx, runner.CreateSpec{
				RunID: run, Generation: 1, Image: "ghcr.io/acme/intelligence-runtime@" + testImageDigest,
				Repo: g.repo, Branch: "wf-move", Providers: []string{"claude"}, MemoryMB: 512,
			}); err != nil {
				t.Fatal(err)
			}
			relB := writeTermClaude(t, stateB, run, termSessHostB, termLine3)
			mustSockMove(t, stateB, run, orch, `{"move":"done","summary":"done on host-b"}`)
			claimedB, err := g.reg.Claim(ctx, "host-b", fleet.ClaimOptions{}, time.Now().Add(4*time.Second))
			if err != nil || len(claimedB) != 1 || claimedB[0].Kind != hostclient.RunContainerRemoveKind {
				t.Fatalf("claimed remB %+v (%v)", claimedB, err)
			}
			_, remBUp := runViaHostRunner(t, wB, claimedB[0].Wire(), false)
			tRemB := time.Now().UTC().Truncate(time.Microsecond)
			if err := g.reg.UpdateCommand(ctx, "host-b", remBUp, tRemB); err != nil {
				t.Fatal(err)
			}
			if err := g.h.srv.wf.CommandUpdated(ctx, claimedB[0].ID); err != nil {
				t.Fatal(err)
			}

			// Now deliver the delayed first valid reply of host-a's checkpoint AND its duplicate!
			for i := range 2 {
				if err := g.reg.UpdateCommand(ctx, "host-a", heldCP, tRemB.Add(time.Duration(i+1)*time.Second)); err != nil {
					t.Fatal(err)
				}
				if err := g.h.srv.wf.CommandUpdated(ctx, cpCmds[0].ID); err != nil {
					t.Fatal(err)
				}
			}

			// Verify both final records preserve run, host, generation, session, bytes, hash, command_id, copied_at.
			gotA, ok := queryTermTranscript(t, g, run, "host-a", relA)
			if !ok || gotA.sha256 != termSHA(termLine1+termLine2) || gotA.commandID != remACmd.ID ||
				gotA.sessionID != termSessMain || !gotA.copiedAt.Equal(tRemA) {
				t.Fatalf("host-a final receipt overwritten: %+v", gotA)
			}
			gotB, ok := queryTermTranscript(t, g, run, "host-b", relB)
			if !ok || gotB.sha256 != termSHA(termLine3) || gotB.commandID != claimedB[0].ID ||
				gotB.sessionID != termSessHostB || !gotB.copiedAt.Equal(tRemB) {
				t.Fatalf("host-b final receipt altered: %+v", gotB)
			}
			cA, _ := g.reg.Command(ctx, remACmd.ID)
			cB, _ := g.reg.Command(ctx, claimedB[0].ID)
			var rA, rB hostclient.CommandResult
			_ = json.Unmarshal(cA.Result, &rA)
			_ = json.Unmarshal(cB.Result, &rB)
			if rA.RunContainer == nil || rA.RunContainer.Remove == nil || rA.RunContainer.Remove.Generation == nil || *rA.RunContainer.Remove.Generation != 0 {
				t.Fatalf("host-a remove generation lost: %s", cA.Result)
			}
			if rB.RunContainer == nil || rB.RunContainer.Remove == nil || rB.RunContainer.Remove.Generation == nil || *rB.RunContainer.Remove.Generation != 1 {
				t.Fatalf("host-b remove generation lost: %s", cB.Result)
			}
		})
	}
}
