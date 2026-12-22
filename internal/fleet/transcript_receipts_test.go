package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

type transcriptRig struct {
	d    dbtest.DB
	r    *Registry
	acct int64
	wf   string
	run  string
}

func newTranscriptRig(t *testing.T, hosts ...string) *transcriptRig {
	t.Helper()
	d := dbtest.New(t)
	r := New(d.Owner)
	var acct int64
	if err := d.Owner.QueryRow(ctx, `INSERT INTO accounts (username, password_hash, role_name)
		VALUES ('alice', 'hash', 'ro_a1') RETURNING id`).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	if len(hosts) == 0 {
		hosts = []string{"host-1"}
	}
	for _, h := range hosts {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen, runtime) VALUES ($1, $2, 'container')`, h, t1); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, $3, $4)`,
			h, acct, "hash-"+h, t1); err != nil {
			t.Fatal(err)
		}
	}
	var wf, run string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES ($1, 'wf', 1, $2, $2) RETURNING id::text`, acct, t1).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
		VALUES ($1, $2, 1, '{}', $3)`, wf, acct, t1); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, created_at, updated_at)
		VALUES ($1, $2, 1, $3, 'run', 'in', 'running', 'container', $4, $4) RETURNING id::text`, acct, wf, hosts[0], t1).Scan(&run); err != nil {
		t.Fatal(err)
	}
	return &transcriptRig{d: d, r: r, acct: acct, wf: wf, run: run}
}

func testSHA(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func claudeFile(runID, sessID, body string) runner.TranscriptFile {
	return runner.TranscriptFile{
		Provider:  "claude",
		SessionID: sessID,
		Path:      ".claude/projects/" + runner.TranscriptPrefix(runID) + "-work-app/" + sessID + ".jsonl",
		Bytes:     int64(len(body)),
		SHA256:    testSHA(body),
	}
}

func checkpointResultJSON(files ...runner.TranscriptFile) json.RawMessage {
	b, _ := json.Marshal(hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			Checkpoint: &runner.CheckpointResult{Head: strings.Repeat("a", 40), Transcripts: files},
		},
	})
	return b
}

func removeResultJSON(gen int, files ...runner.TranscriptFile) json.RawMessage {
	b, _ := json.Marshal(hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			Remove: &runner.RemoveResult{Container: "ir-test-g" + string(rune('0'+gen)), Transcripts: files},
		},
	})
	return b
}

type transcriptRow struct {
	provider      string
	sessionID     string
	bytes         int64
	sha256        string
	commandID     string
	firstCopiedAt time.Time
	copiedAt      time.Time
}

func (g *transcriptRig) row(t *testing.T, host, path string) (transcriptRow, bool) {
	t.Helper()
	var out transcriptRow
	err := g.d.Owner.QueryRow(ctx, `SELECT provider, session_id, bytes, sha256, command_id, first_copied_at, copied_at
		FROM run_agent_transcripts WHERE run_id = $1 AND host = $2 AND path = $3`, g.run, host, path).
		Scan(&out.provider, &out.sessionID, &out.bytes, &out.sha256, &out.commandID, &out.firstCopiedAt, &out.copiedAt)
	if err != nil {
		return transcriptRow{}, false
	}
	return out, true
}

func TestUpdateCommandRecordsTranscriptsAtomically(t *testing.T) {
	t.Parallel()
	g := newTranscriptRig(t, "host-1")
	f1 := claudeFile(g.run, "sess-1", "{\"n\":1}\n")
	f2 := claudeFile(g.run, "sess-1", "{\"n\":1}\n{\"n\":2}\n")

	// Failed removal with transcripts must not record anything.
	failArgs, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: g.run, Collect: true})
	failCmd, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerRemoveKind, failArgs, time.Hour, t1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.r.Claim(ctx, "host-1", ClaimOptions{}, t1); err != nil {
		t.Fatal(err)
	}
	if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
		ID: failCmd.ID, Status: hostclient.CommandFailed, Error: "network busy", Result: removeResultJSON(0, f1),
	}, t1.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.row(t, "host-1", f1.Path); ok {
		t.Fatal("failed removal recorded a transcript row")
	}

	// Succeeded removal commits both command and transcript atomically, without Engine.CommandUpdated.
	remArgs, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: g.run, Collect: true})
	remCmd, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerRemoveKind, remArgs, time.Hour, t1.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.r.Claim(ctx, "host-1", ClaimOptions{}, t1.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	tCommit := t1.Add(5 * time.Second)
	if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
		ID: remCmd.ID, Status: hostclient.CommandSucceeded, Result: removeResultJSON(0, f2),
	}, tCommit); err != nil {
		t.Fatal(err)
	}
	got, ok := g.row(t, "host-1", f2.Path)
	if !ok {
		t.Fatal("UpdateCommand did not commit run_agent_transcripts atomically")
	}
	if got.sha256 != f2.SHA256 || got.bytes != f2.Bytes || got.commandID != remCmd.ID || !got.copiedAt.Equal(tCommit) || !got.firstCopiedAt.Equal(tCommit) {
		t.Fatalf("row = %+v, want sha=%s bytes=%d cmd=%s at=%v", got, f2.SHA256, f2.Bytes, remCmd.ID, tCommit)
	}

	// Repeating the final reply later must not change copied_at.
	if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
		ID: remCmd.ID, Status: hostclient.CommandSucceeded, Result: removeResultJSON(0, f2),
	}, tCommit.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got2, ok := g.row(t, "host-1", f2.Path)
	if !ok || !got2.copiedAt.Equal(tCommit) || !got2.firstCopiedAt.Equal(tCommit) {
		t.Fatalf("duplicate reply changed timestamps: got %+v, want %v", got2, tCommit)
	}
}

func TestUpdateCommandTranscriptWriteFailureIsRetryable(t *testing.T) {
	t.Parallel()
	g := newTranscriptRig(t, "host-1")
	f := claudeFile(g.run, "sess-retry", "{\"n\":1}\n{\"n\":2}\n")

	remArgs, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: g.run, Collect: true})
	remCmd, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerRemoveKind, remArgs, time.Hour, t1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.r.Claim(ctx, "host-1", ClaimOptions{}, t1); err != nil {
		t.Fatal(err)
	}

	// Reject transcript writes to prove the command update rolls back and remains retryable.
	if _, err := g.d.Owner.Exec(ctx, `
		CREATE FUNCTION reject_transcript_write() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'simulated transcript persistence failure';
		END $$;
		CREATE TRIGGER reject_transcript_write_trg
		BEFORE INSERT OR UPDATE ON run_agent_transcripts
		FOR EACH ROW EXECUTE FUNCTION reject_transcript_write();
	`); err != nil {
		t.Fatal(err)
	}

	err = g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
		ID: remCmd.ID, Status: hostclient.CommandSucceeded, Result: removeResultJSON(0, f),
	}, t1.Add(time.Second))
	if err == nil {
		t.Fatal("expected UpdateCommand to fail when transcript persistence fails")
	}
	c, err := g.r.Command(ctx, remCmd.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != hostclient.CommandSent {
		t.Fatalf("command status = %q after rejected receipt write, want %q", c.Status, hostclient.CommandSent)
	}
	if _, ok := g.row(t, "host-1", f.Path); ok {
		t.Fatal("transcript row exists after rolled-back write")
	}
	reclaimed, err := g.r.Claim(ctx, "host-1", ClaimOptions{Replay: true}, t1.Add(2*time.Second))
	if err != nil || len(reclaimed) != 1 || reclaimed[0].ID != remCmd.ID {
		t.Fatalf("expected command to remain redeliverable after rejected write: %+v (%v)", reclaimed, err)
	}

	// Remove the fault and retry: both command and receipt commit atomically.
	if _, err := g.d.Owner.Exec(ctx, `DROP TRIGGER reject_transcript_write_trg ON run_agent_transcripts; DROP FUNCTION reject_transcript_write();`); err != nil {
		t.Fatal(err)
	}
	tRetry := t1.Add(3 * time.Second)
	if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
		ID: remCmd.ID, Status: hostclient.CommandSucceeded, Result: removeResultJSON(0, f),
	}, tRetry); err != nil {
		t.Fatalf("retry UpdateCommand: %v", err)
	}
	c, err = g.r.Command(ctx, remCmd.ID)
	if err != nil || c.Status != hostclient.CommandSucceeded {
		t.Fatalf("command after retry: %+v (%v)", c, err)
	}
	got, ok := g.row(t, "host-1", f.Path)
	if !ok || got.sha256 != f.SHA256 || got.commandID != remCmd.ID || !got.copiedAt.Equal(tRetry) {
		t.Fatalf("row after retry = %+v", got)
	}
}

func TestLateAndDuplicateCheckpointRepliesDoNotOverwriteFinalTranscripts(t *testing.T) {
	t.Parallel()
	g := newTranscriptRig(t, "host-1")
	line1 := claudeFile(g.run, "sess-main", "{\"n\":1}\n")
	line2 := claudeFile(g.run, "sess-main", "{\"n\":1}\n{\"n\":2}\n")
	other := claudeFile(g.run, "sess-other", "{\"only\":\"cp1\"}\n")

	cpArgs, _ := json.Marshal(hostclient.RunContainerCheckpointArgs{RunID: g.run, Reason: "next"})
	cp1, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerCheckpointKind, cpArgs, time.Hour, t1)
	if err != nil {
		t.Fatal(err)
	}
	remArgs, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: g.run, Collect: true})
	rem, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerRemoveKind, remArgs, time.Hour, t1.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET archive_command = $2 WHERE id = $1`, g.run, rem.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := g.r.Claim(ctx, "host-1", ClaimOptions{}, t1.Add(11*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Final removal commits first.
	tFinal := t1.Add(20 * time.Second)
	if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
		ID: rem.ID, Status: hostclient.CommandSucceeded, Result: removeResultJSON(0, line2),
	}, tFinal); err != nil {
		t.Fatal(err)
	}

	// Late first reply of cp1 (carrying older line1 AND an extra path `other`) arrives.
	tLate := t1.Add(30 * time.Second)
	if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
		ID: cp1.ID, Status: hostclient.CommandSucceeded, Result: checkpointResultJSON(line1, other),
	}, tLate); err != nil {
		t.Fatal(err)
	}
	// And a duplicate of cp1 arrives.
	if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
		ID: cp1.ID, Status: hostclient.CommandSucceeded, Result: checkpointResultJSON(line1, other),
	}, tLate.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	// Main path must keep final removal receipt and copied_at.
	gotMain, ok := g.row(t, "host-1", line2.Path)
	if !ok || gotMain.sha256 != line2.SHA256 || gotMain.bytes != line2.Bytes || gotMain.commandID != rem.ID || !gotMain.copiedAt.Equal(tFinal) {
		t.Fatalf("main row overwritten by late checkpoint: %+v, want sha=%s cmd=%s at=%v", gotMain, line2.SHA256, rem.ID, tFinal)
	}
	// Earlier evidence for other path must be preserved.
	gotOther, ok := g.row(t, "host-1", other.Path)
	if !ok || gotOther.sha256 != other.SHA256 || gotOther.commandID != cp1.ID {
		t.Fatalf("other path not preserved: %+v (ok=%v)", gotOther, ok)
	}
}

func TestRetiredGenerationMoveAndPinnedControlsProtectTranscriptReceipts(t *testing.T) {
	t.Parallel()
	t.Run("move to second host", func(t *testing.T) {
		t.Parallel()
		g := newTranscriptRig(t, "host-1", "host-2")
		h1Old := claudeFile(g.run, "sess-h1", "{\"n\":1}\n")
		h1Final := claudeFile(g.run, "sess-h1", "{\"n\":1}\n{\"n\":2}\n")
		h2Final := claudeFile(g.run, "sess-h2", "{\"host\":2}\n")

		cpArgs, _ := json.Marshal(hostclient.RunContainerCheckpointArgs{RunID: g.run, Reason: "next"})
		cp2, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerCheckpointKind, cpArgs, time.Hour, t1)
		if err != nil {
			t.Fatal(err)
		}
		// Retirement removal on host-1 (NOT workflow_runs.archive_command).
		rem1Args, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: g.run, Collect: true})
		rem1, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerRemoveKind, rem1Args, time.Hour, t1.Add(5*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		// Final archive removal on host-2 (IS workflow_runs.archive_command).
		rem2Args, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: g.run, Collect: true})
		rem2, err := g.r.Enqueue(ctx, "host-2", hostclient.RunContainerRemoveKind, rem2Args, time.Hour, t1.Add(10*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET host = 'host-2', archive_command = $2 WHERE id = $1`, g.run, rem2.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := g.r.Claim(ctx, "host-1", ClaimOptions{}, t1.Add(11*time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := g.r.Claim(ctx, "host-2", ClaimOptions{}, t1.Add(11*time.Second)); err != nil {
			t.Fatal(err)
		}

		tRem1 := t1.Add(15 * time.Second)
		if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
			ID: rem1.ID, Status: hostclient.CommandSucceeded, Result: removeResultJSON(0, h1Final),
		}, tRem1); err != nil {
			t.Fatal(err)
		}
		tRem2 := t1.Add(20 * time.Second)
		if err := g.r.UpdateCommand(ctx, "host-2", hostclient.CommandUpdate{
			ID: rem2.ID, Status: hostclient.CommandSucceeded, Result: removeResultJSON(1, h2Final),
		}, tRem2); err != nil {
			t.Fatal(err)
		}

		// Delayed first valid reply of cp2 on host-1, followed by its duplicate.
		if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
			ID: cp2.ID, Status: hostclient.CommandSucceeded, Result: checkpointResultJSON(h1Old),
		}, t1.Add(25*time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
			ID: cp2.ID, Status: hostclient.CommandSucceeded, Result: checkpointResultJSON(h1Old),
		}, t1.Add(26*time.Second)); err != nil {
			t.Fatal(err)
		}

		got1, ok := g.row(t, "host-1", h1Final.Path)
		if !ok || got1.sha256 != h1Final.SHA256 || got1.commandID != rem1.ID || !got1.copiedAt.Equal(tRem1) {
			t.Fatalf("host-1 final receipt overwritten: %+v", got1)
		}
		got2, ok := g.row(t, "host-2", h2Final.Path)
		if !ok || got2.sha256 != h2Final.SHA256 || got2.commandID != rem2.ID || !got2.copiedAt.Equal(tRem2) {
			t.Fatalf("host-2 final receipt altered: %+v", got2)
		}
	})

	t.Run("pinned return control", func(t *testing.T) {
		t.Parallel()
		g := newTranscriptRig(t, "host-1")
		g0CP := claudeFile(g.run, "sess-g0", "{\"g\":0,\"n\":1}\n")
		g0Rem := claudeFile(g.run, "sess-g0", "{\"g\":0,\"n\":2}\n")
		g1CP := claudeFile(g.run, "sess-g1", "{\"g\":1,\"n\":1}\n")
		g1Rem := claudeFile(g.run, "sess-g1", "{\"g\":1,\"n\":2}\n")

		cpArgs, _ := json.Marshal(hostclient.RunContainerCheckpointArgs{RunID: g.run, Reason: "next"})
		remArgs, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: g.run, Collect: true})

		cp0, _ := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerCheckpointKind, cpArgs, time.Hour, t1)
		rem0, _ := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerRemoveKind, remArgs, time.Hour, t1.Add(5*time.Second))
		cp1, _ := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerCheckpointKind, cpArgs, time.Hour, t1.Add(10*time.Second))
		rem1, _ := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerRemoveKind, remArgs, time.Hour, t1.Add(15*time.Second))
		if _, err := g.r.Claim(ctx, "host-1", ClaimOptions{}, t1.Add(16*time.Second)); err != nil {
			t.Fatal(err)
		}

		// Gen 0 retires, then Gen 1 runs on the same pinned host and finishes.
		tR0 := t1.Add(20 * time.Second)
		if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{ID: rem0.ID, Status: hostclient.CommandSucceeded, Result: removeResultJSON(0, g0Rem)}, tR0); err != nil {
			t.Fatal(err)
		}
		tC1 := t1.Add(21 * time.Second)
		if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{ID: cp1.ID, Status: hostclient.CommandSucceeded, Result: checkpointResultJSON(g1CP)}, tC1); err != nil {
			t.Fatal(err)
		}
		tR1 := t1.Add(22 * time.Second)
		if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{ID: rem1.ID, Status: hostclient.CommandSucceeded, Result: removeResultJSON(1, g1Rem)}, tR1); err != nil {
			t.Fatal(err)
		}
		// Late cp0 from Gen 0 arrives after both removals.
		if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{ID: cp0.ID, Status: hostclient.CommandSucceeded, Result: checkpointResultJSON(g0CP)}, t1.Add(30*time.Second)); err != nil {
			t.Fatal(err)
		}

		got0, ok := g.row(t, "host-1", g0Rem.Path)
		if !ok || got0.sha256 != g0Rem.SHA256 || got0.commandID != rem0.ID || !got0.copiedAt.Equal(tR0) {
			t.Fatalf("gen 0 final receipt = %+v", got0)
		}
		got1, ok := g.row(t, "host-1", g1Rem.Path)
		if !ok || got1.sha256 != g1Rem.SHA256 || got1.commandID != rem1.ID || !got1.copiedAt.Equal(tR1) || !got1.firstCopiedAt.Equal(tC1) {
			t.Fatalf("gen 1 final receipt = %+v", got1)
		}
	})

	t.Run("account host isolation", func(t *testing.T) {
		t.Parallel()
		g := newTranscriptRig(t, "host-1")
		var otherAcct int64
		if err := g.d.Owner.QueryRow(ctx, `INSERT INTO accounts (username, password_hash, role_name)
			VALUES ('bob', 'hash', 'ro_a2') RETURNING id`).Scan(&otherAcct); err != nil {
			t.Fatal(err)
		}
		if _, err := g.d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen, runtime) VALUES ('host-other', $1, 'container')`, t1); err != nil {
			t.Fatal(err)
		}
		if _, err := g.d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-other', $1, 'hash-other', $2)`, otherAcct, t1); err != nil {
			t.Fatal(err)
		}
		f := claudeFile(g.run, "sess-evil", "{\"n\":1}\n")
		args, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: g.run, Collect: true})
		c, err := g.r.Enqueue(ctx, "host-other", hostclient.RunContainerRemoveKind, args, time.Hour, t1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.r.Claim(ctx, "host-other", ClaimOptions{}, t1); err != nil {
			t.Fatal(err)
		}
		if err := g.r.UpdateCommand(ctx, "host-other", hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded, Result: removeResultJSON(0, f)}, t1.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, ok := g.row(t, "host-other", f.Path); ok {
			t.Fatal("host from another account wrote run_agent_transcripts")
		}
	})
}

func TestConcurrentOverlappingTranscriptDeliveries(t *testing.T) {
	t.Parallel()
	g := newTranscriptRig(t, "host-1")
	a1 := claudeFile(g.run, "sess-a", "{\"a\":1}\n")
	b1 := claudeFile(g.run, "sess-b", "{\"b\":1}\n")
	a2 := claudeFile(g.run, "sess-a", "{\"a\":1}\n{\"a\":2}\n")
	b2 := claudeFile(g.run, "sess-b", "{\"b\":1}\n{\"b\":2}\n")

	cpArgs, _ := json.Marshal(hostclient.RunContainerCheckpointArgs{RunID: g.run, Reason: "next"})
	cp, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerCheckpointKind, cpArgs, time.Hour, t1)
	if err != nil {
		t.Fatal(err)
	}
	remArgs, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: g.run, Collect: true})
	rem, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerRemoveKind, remArgs, time.Hour, t1.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.r.Claim(ctx, "host-1", ClaimOptions{}, t1.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	errs := make(chan error, 2)
	go func() {
		defer wg.Done()
		errs <- g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
			ID: cp.ID, Status: hostclient.CommandSucceeded, Result: checkpointResultJSON(b1, a1),
		}, t1.Add(3*time.Second))
	}()
	go func() {
		defer wg.Done()
		errs <- g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
			ID: rem.ID, Status: hostclient.CommandSucceeded, Result: removeResultJSON(0, a2, b2),
		}, t1.Add(4*time.Second))
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []runner.TranscriptFile{a2, b2} {
		got, ok := g.row(t, "host-1", want.Path)
		if !ok || got.sha256 != want.SHA256 || got.commandID != rem.ID {
			t.Fatalf("path %s = %+v, want sha=%s cmd=%s", want.Path, got, want.SHA256, rem.ID)
		}
	}
}

func TestForcedOverlapOlderCheckpointNeverOverwritesCommittedRemoval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		archive bool
		seeded  bool
	}{
		{name: "archive/no earlier row", archive: true, seeded: false},
		{name: "archive/earlier row", archive: true, seeded: true},
		{name: "retired generation/no earlier row", archive: false, seeded: false},
		{name: "retired generation/earlier row", archive: false, seeded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newTranscriptRig(t, "host-1", "host-2")
			old := claudeFile(g.run, "sess-overlap", "{\"n\":1}\n")
			final := claudeFile(g.run, "sess-overlap", "{\"n\":1}\n{\"n\":2}\n")

			cpArgs, _ := json.Marshal(hostclient.RunContainerCheckpointArgs{RunID: g.run, Reason: "next"})
			remArgs, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: g.run, Collect: true})

			cp0, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerCheckpointKind, cpArgs, time.Hour, t1)
			if err != nil {
				t.Fatal(err)
			}
			cp, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerCheckpointKind, cpArgs, time.Hour, t1.Add(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			rem, err := g.r.Enqueue(ctx, "host-1", hostclient.RunContainerRemoveKind, remArgs, time.Hour, t1.Add(2*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if tc.archive {
				if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET archive_command = $2 WHERE id = $1`, g.run, rem.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				// Retired generation on host-1 after moving the run to host-2 (archive_command is elsewhere).
				rem2, err := g.r.Enqueue(ctx, "host-2", hostclient.RunContainerRemoveKind, remArgs, time.Hour, t1.Add(2500*time.Millisecond))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET host = 'host-2', archive_command = $2 WHERE id = $1`, g.run, rem2.ID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := g.r.Claim(ctx, "host-1", ClaimOptions{}, t1.Add(3*time.Second)); err != nil {
				t.Fatal(err)
			}
			if tc.seeded {
				if err := g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
					ID: cp0.ID, Status: hostclient.CommandSucceeded, Result: checkpointResultJSON(old),
				}, t1.Add(3*time.Second)); err != nil {
					t.Fatal(err)
				}
			}

			// Hold the removal's transaction just before commit, exactly as UpdateCommand executes it.
			tx, err := g.d.Owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			tRem := t1.Add(4 * time.Second)
			if _, err := tx.Exec(ctx, `UPDATE commands SET status = 'succeeded', result = $2, finished_at = $3 WHERE id = $1`,
				rem.ID, []byte(removeResultJSON(0, final)), tRem); err != nil {
				t.Fatal(err)
			}
			var res hostclient.CommandResult
			_ = json.Unmarshal(removeResultJSON(0, final), &res)
			c := rem
			c.Status = hostclient.CommandSucceeded
			if err := RecordContainerTranscriptsTx(ctx, tx, c, res, tRem); err != nil {
				t.Fatal(err)
			}

			// Start the overlapping older checkpoint UpdateCommand while the removal holds its lock.
			done := make(chan error, 1)
			go func() {
				done <- g.r.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{
					ID: cp.ID, Status: hostclient.CommandSucceeded, Result: checkpointResultJSON(old),
				}, t1.Add(5*time.Second))
			}()
			select {
			case err := <-done:
				t.Fatalf("older checkpoint did not wait behind removal transaction: %v", err)
			case <-time.After(150 * time.Millisecond):
			}

			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}

			got, ok := g.row(t, "host-1", final.Path)
			if !ok || got.commandID != rem.ID || got.sha256 != final.SHA256 || got.bytes != final.Bytes || !got.copiedAt.Equal(tRem) {
				t.Fatalf("overlapping older checkpoint overwrote final receipt: got %+v, want cmd=%s sha=%s copiedAt=%v",
					got, rem.ID, final.SHA256, tRem)
			}
		})
	}
}
