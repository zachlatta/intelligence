package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// faultEngine wraps procEngine so tests can inject transient docker exec failures (like exit 128
// at container pids limit) or block/fail specific attempt probes or signals.
type faultEngine struct {
	*procEngine
	mu          sync.Mutex
	failAliveN  int
	failAliveRC int
	failSignal  bool
	noopSignal  bool
	failLaunch  bool
	onAlive     func(ctx context.Context) (ExecResult, error, bool)
}

func (e *faultEngine) Exec(ctx context.Context, container, user, dir string, argv []string) (ExecResult, error) {
	if len(argv) >= 4 && argv[0] == "sh" && argv[1] == "-c" {
		switch argv[3] {
		case attemptArg0Launch:
			e.mu.Lock()
			fl := e.failLaunch
			e.mu.Unlock()
			if fl {
				return ExecResult{ExitCode: 128, Output: "OCI runtime exec failed"}, nil
			}
		case attemptArg0Alive:
			e.mu.Lock()
			cb := e.onAlive
			failN := e.failAliveN
			failRC := e.failAliveRC
			if e.failAliveN > 0 {
				e.failAliveN--
			}
			e.mu.Unlock()
			if cb != nil {
				if res, err, handled := cb(ctx); handled {
					return res, err
				}
			}
			if failN > 0 {
				rc := failRC
				if rc == 0 {
					rc = 128
				}
				return ExecResult{ExitCode: rc, Output: "OCI runtime exec failed: pids limit"}, nil
			}
		case attemptArg0Signal:
			e.mu.Lock()
			fs := e.failSignal
			ns := e.noopSignal
			e.mu.Unlock()
			if fs {
				return ExecResult{ExitCode: 128, Output: "OCI runtime exec failed"}, nil
			}
			if ns {
				return ExecResult{ExitCode: 0}, nil
			}
		}
	}
	return e.procEngine.Exec(ctx, container, user, dir, argv)
}

func newFaultHost(t *testing.T, repo, shimScript string) (*procHost, *faultEngine) {
	t.Helper()
	h := newProcHost(t, repo, shimScript)
	fe := &faultEngine{procEngine: h.eng}
	h.cfg.Engine = fe
	h.restart()
	return h, fe
}

// A transient docker exec failure (non-zero exit with err==nil) during waitAttempt
// must NOT mark the live Gate attempt dead or delete its I/O directory.
func TestProbeFailureDuringGateDoesNotKillOrDeleteAttempt(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	started := filepath.Join(tmp, "started")
	release := filepath.Join(tmp, "release")
	execLog := filepath.Join(tmp, "execs")
	sha := strings.Repeat("a", 40)

	shim := fmt.Sprintf(`set -eu
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--out" ]; then out="$a"; fi
  prev="$a"
done
echo run >> %q
touch %q
while [ ! -f %q ]; do sleep 0.05 2>/dev/null || sleep 1; done
printf '{"head":"%s","source":".intelligence/gates.yaml","checks":[{"name":"test","run":"make test","required":true,"result":"pass","exitCode":0}]}\n' > "$out/result.json"
`, execLog, started, release, sha)

	h, fe := newFaultHost(t, "https://github.com/acme/app", shim)
	var probes atomic.Int32
	fe.onAlive = func(context.Context) (ExecResult, error, bool) {
		if probes.Add(1) <= 2 {
			return ExecResult{ExitCode: 128, Output: "OCI runtime exec failed: pids limit"}, nil, true
		}
		return ExecResult{}, nil, false
	}

	type gateOut struct {
		res GateResult
		err error
	}
	done := make(chan gateOut, 1)
	go func() {
		res, err := h.m.Gate(t.Context(), attemptTestRun, attemptTestCmd1, sha, nil)
		done <- gateOut{res, err}
	}()
	waitForFile(t, started, 5*time.Second)

	// Wait until at least 2 failed probes have occurred while the gate is still running.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && probes.Load() < 2 {
		time.Sleep(20 * time.Millisecond)
	}
	if probes.Load() < 2 {
		t.Fatalf("expected >=2 probes, got %d", probes.Load())
	}
	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || !got.res.Passed() {
		t.Fatalf("Gate failed on transient probe error: %+v %v", got.res, got.err)
	}
	if n := countLines(t, execLog); n != 1 {
		t.Fatalf("expected 1 execution, got %d", n)
	}
}

// If the liveness probe fails (exit 128) or signals fail during terminateAttempt,
// starting a new cmdID must return an error, keep the prior attempt intact, and NOT launch a
// duplicate check alongside the live one.
func TestProbeFailureInTerminateAttemptRefusesDuplicateStart(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"probe_fail", "signal_fail", "survives_sigkill"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			started := filepath.Join(tmp, "started")
			execLog := filepath.Join(tmp, "execs")
			sha := strings.Repeat("a", 40)

			shim := fmt.Sprintf(`set -eu
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--out" ]; then out="$a"; fi
  prev="$a"
done
echo "$out" >> %q
touch %q
sleep 60
`, execLog, started)

			h, fe := newFaultHost(t, "https://github.com/acme/app", shim)
			ctx1, cancel1 := context.WithCancel(t.Context())
			errCh := make(chan error, 1)
			go func() {
				_, err := h.m.Gate(ctx1, attemptTestRun, attemptTestCmd1, sha, nil)
				errCh <- err
			}()
			waitForFile(t, started, 5*time.Second)
			waitForFile(t, filepath.Join(h.ioDir, "gate-"+attemptTestCmd1, attemptPIDFile), 5*time.Second)
			cancel1()
			if err := <-errCh; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel cmd1: %v", err)
			}

			fe.mu.Lock()
			switch mode {
			case "probe_fail":
				fe.failAliveN = 10
				fe.failAliveRC = 128
			case "signal_fail":
				fe.failSignal = true
			case "survives_sigkill":
				fe.noopSignal = true
			}
			fe.mu.Unlock()

			if _, err := h.m.Gate(t.Context(), attemptTestRun, attemptTestCmd2, sha, nil); err == nil {
				t.Fatalf("%s: expected Gate for cmd2 to fail rather than launch duplicate", mode)
			}
			if n := countLines(t, execLog); n != 1 {
				t.Fatalf("%s: launched duplicate check (%d executions, want 1)", mode, n)
			}
			oldOut := filepath.Join(h.ioDir, "gate-"+attemptTestCmd1)
			if _, err := os.Stat(oldOut); err != nil {
				t.Fatalf("%s: prior attempt dir was deleted despite unconfirmed termination: %v", mode, err)
			}
			// Clear fault so normal cleanup works cleanly.
			fe.mu.Lock()
			fe.failAliveN = 0
			fe.failSignal = false
			fe.noopSignal = false
			fe.mu.Unlock()
		})
	}
}

// A probe failure during Resume (pruneRunAttempts) must NOT delete a live attempt
// or its LandTokenName.
func TestProbeFailureInResumeDoesNotPruneLiveAttempt(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	started := filepath.Join(tmp, "started")
	sha := strings.Repeat("a", 40)

	shim := fmt.Sprintf(`set -eu
touch %q
sleep 60
`, started)

	h, fe := newFaultHost(t, "https://github.com/acme/app", shim)
	g := 1
	req := LandRequest{
		RunID: attemptTestRun, Sha: sha, Attested: sha, RequestID: 21,
		CommandID: attemptTestCmd1, Generation: &g, Repo: "https://github.com/acme/app",
	}
	ctx1, cancel1 := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		_, err := h.m.Land(ctx1, req)
		errCh <- err
	}()
	waitForFile(t, started, 5*time.Second)
	cancel1()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel land: %v", err)
	}

	// Inject probe failures during Resume.
	fe.mu.Lock()
	fe.failAliveN = 10
	fe.failAliveRC = 128
	fe.mu.Unlock()

	h.restart()
	if err := h.m.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	outDir := filepath.Join(h.ioDir, "land-"+attemptTestCmd1)
	if _, err := os.Stat(filepath.Join(outDir, LandTokenName)); err != nil {
		t.Fatalf("Resume deleted live land token on probe failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.dir, attemptsDirName, "land-"+attemptTestCmd1+".json")); err != nil {
		t.Fatalf("Resume deleted live attempt metadata on probe failure: %v", err)
	}
}

// Context cancellation mid-inspectAttempt probe must NOT treat a live attempt as dead
// and delete it; and an unknown probe failure during Land rejoin must report InFlight=true and
// preserve the attempt dir and token.
func TestProbeUnknownInLandRejoinReportsInFlightAndPreservesState(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	started := filepath.Join(tmp, "started")
	sha := strings.Repeat("a", 40)

	shim := fmt.Sprintf(`set -eu
touch %q
sleep 60
`, started)

	h, fe := newFaultHost(t, "https://github.com/acme/app", shim)
	g := 1
	req := LandRequest{
		RunID: attemptTestRun, Sha: sha, Attested: sha, RequestID: 22,
		CommandID: attemptTestCmd1, Generation: &g, Repo: "https://github.com/acme/app",
	}
	ctx1, cancel1 := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		_, err := h.m.Land(ctx1, req)
		errCh <- err
	}()
	waitForFile(t, started, 5*time.Second)
	cancel1()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel land: %v", err)
	}

	// Host shutdown cancels ctx right during inspectAttempt's liveness probe:
	// must return context.Canceled and leave attempt dir + token + started receipt intact.
	ctx2, cancel2 := context.WithCancel(t.Context())
	fe.onAlive = func(context.Context) (ExecResult, error, bool) {
		cancel2()
		return ExecResult{ExitCode: 137, Output: "killed"}, nil, true
	}
	h.restart()
	req2 := req
	req2.Redelivery = true
	if _, err := h.m.Land(ctx2, req2); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on mid-probe cancel, got %v", err)
	}
	outDir := filepath.Join(h.ioDir, "land-"+attemptTestCmd1)
	if _, err := os.Stat(filepath.Join(outDir, LandTokenName)); err != nil {
		t.Fatalf("mid-probe cancel deleted land token: %v", err)
	}

	// Now simulate non-canceled probe failure (e.g., container at pids limit exit 128):
	// Land must report LandUncertain with InFlight=true and NOT delete the live token/dir.
	fe.onAlive = func(context.Context) (ExecResult, error, bool) {
		return ExecResult{ExitCode: 128, Output: "pids limit"}, nil, true
	}
	res, err := h.m.Land(t.Context(), req2)
	if err != nil || res.Outcome != LandUncertain || !res.InFlight {
		t.Fatalf("expected LandUncertain InFlight=true on unknown probe, got %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(outDir, LandTokenName)); err != nil {
		t.Fatalf("unknown probe deleted live land token: %v", err)
	}

	// Also verify a fresh Land whose launchAttempt fails while container is running reports
	// InFlight=true and preserves attempt state rather than releasing the lease early.
	h2, fe2 := newFaultHost(t, "https://github.com/acme/app", "exit 0")
	fe2.mu.Lock()
	fe2.failLaunch = true
	fe2.mu.Unlock()
	req3 := LandRequest{
		RunID: attemptTestRun, Sha: sha, Attested: sha, RequestID: 23,
		CommandID: attemptTestCmd2, Generation: &g, Repo: "https://github.com/acme/app",
	}
	res3, err := h2.m.Land(t.Context(), req3)
	if err != nil || res3.Outcome != LandUncertain || !res3.InFlight {
		t.Fatalf("expected LandUncertain InFlight=true on launch error while container running, got %+v %v", res3, err)
	}
}

// A concurrent waitAttempt in the same Manager whose attempt is superseded by a newer
// cmdID must return promptly rather than hanging until context deadline.
func TestSupersededWaiterReturnsPromptlyInSameManager(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	started1 := filepath.Join(tmp, "started1")
	sha := strings.Repeat("a", 40)

	shim := fmt.Sprintf(`set -eu
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--out" ]; then out="$a"; fi
  prev="$a"
done
case "$out" in
  *%s)
    touch %q
    sleep 60
    ;;
  *)
    printf '{"head":"%s","source":".intelligence/gates.yaml","checks":[{"name":"test","run":"make test","required":true,"result":"pass","exitCode":0}]}\n' > "$out/result.json"
    ;;
esac
`, attemptTestCmd1, started1, sha)

	h := newProcHost(t, "https://github.com/acme/app", shim)
	h.cfg.AttemptPoll = 80 * time.Millisecond
	h.restart()

	ctx1, cancel1 := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel1()
	err1Ch := make(chan error, 1)
	go func() {
		_, err := h.m.Gate(ctx1, attemptTestRun, attemptTestCmd1, sha, nil)
		err1Ch <- err
	}()
	waitForFile(t, started1, 5*time.Second)

	// Start cmd2 on the SAME Manager while cmd1 is actively waiting.
	res2, err2 := h.m.Gate(t.Context(), attemptTestRun, attemptTestCmd2, sha, nil)
	if err2 != nil || !res2.Passed() {
		t.Fatalf("cmd2 Gate: %+v %v", res2, err2)
	}

	// cmd1's waiter must return promptly (never hang for the 30s timeout).
	select {
	case err1 := <-err1Ch:
		if err1 == nil {
			t.Fatal("superseded cmd1 unexpectedly succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("superseded cmd1 waiter hung instead of returning promptly")
	}
}

// Container-controlled symlinks, FIFOs, directories, and oversized files in
// r.dir/io/<kind>-<cmdID> must be rejected without leaking host files, blocking Resume, or OOMing.
func TestAttemptFileReadRejectsSymlinksFIFODirAndOversized(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 40)

	t.Run("symlink_output_log_does_not_leak_host_file", func(t *testing.T) {
		t.Parallel()
		secretFile := filepath.Join(t.TempDir(), "host-secret.txt")
		const secretContent = "TOP_SECRET_HOST_CONTENT_DO_NOT_LEAK"
		if err := os.WriteFile(secretFile, []byte(secretContent+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		h := newProcHost(t, "https://github.com/acme/app", "exit 0")
		outDir := filepath.Join(h.ioDir, "gate-"+attemptTestCmd1)
		if err := os.MkdirAll(outDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeAttemptMeta(filepath.Join(h.dir, attemptsDirName, "gate-"+attemptTestCmd1+".json"), attemptMeta{
			Kind: attemptKindGate, CommandID: attemptTestCmd1, Container: attemptTestCont, Sha: sha,
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secretFile, filepath.Join(outDir, attemptLogFile)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, attemptExitFile), []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		_, err := h.m.Gate(t.Context(), attemptTestRun, attemptTestCmd1, sha, nil)
		if err == nil {
			t.Fatal("expected exit 1 error")
		}
		if strings.Contains(err.Error(), secretContent) {
			t.Fatalf("Gate leaked symlinked host file contents: %v", err)
		}
	})

	t.Run("symlink_result_and_symlink_dir_rejected", func(t *testing.T) {
		t.Parallel()
		outside := t.TempDir()
		validGate := fmt.Sprintf(`{"head":"%s","source":".intelligence/gates.yaml","checks":[]}`, sha)
		outsideFile := filepath.Join(outside, "result.json")
		if err := os.WriteFile(outsideFile, []byte(validGate), 0o600); err != nil {
			t.Fatal(err)
		}

		parent := t.TempDir()
		// Symlinked result file inside a real dir.
		realDir := filepath.Join(parent, "gate-symfile")
		if err := os.MkdirAll(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(realDir, GateResultName)); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadGateResult(realDir); err == nil {
			t.Fatal("ReadGateResult followed symlinked result.json")
		}

		// Symlinked attempt directory pointing to outside dir containing real result.json.
		symDir := filepath.Join(parent, "gate-symdir")
		if err := os.Symlink(outside, symDir); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadGateResult(symDir); err == nil {
			t.Fatal("ReadGateResult followed symlinked attempt directory")
		}

		// Directory in place of result.json.
		dirAsFile := filepath.Join(parent, "gate-dirfile")
		if err := os.MkdirAll(filepath.Join(dirAsFile, GateResultName), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadGateResult(dirAsFile); err == nil {
			t.Fatal("ReadGateResult accepted directory as result.json")
		}

		// Oversized result.json (> 4 MiB).
		bigDir := filepath.Join(parent, "gate-big")
		if err := os.MkdirAll(bigDir, 0o700); err != nil {
			t.Fatal(err)
		}
		bigData := make([]byte, (5<<20)+1024)
		for i := range bigData {
			bigData[i] = ' '
		}
		if err := os.WriteFile(filepath.Join(bigDir, GateResultName), bigData, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadGateResult(bigDir); err == nil {
			t.Fatal("ReadGateResult accepted oversized >4MiB file")
		}

		// ReadLandResult and ReadVerifyResult also reject symlinks and oversized files.
		if err := os.Symlink(outsideFile, filepath.Join(realDir, LandResultName)); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadLandResult(realDir); err == nil {
			t.Fatal("ReadLandResult followed symlinked land.json")
		}
		if err := os.Symlink(outsideFile, filepath.Join(realDir, VerifyResultName)); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadVerifyResult(realDir); err == nil {
			t.Fatal("ReadVerifyResult followed symlinked verify.json")
		}
		if err := os.WriteFile(filepath.Join(bigDir, LandResultName), bigData, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadLandResult(bigDir); err == nil {
			t.Fatal("ReadLandResult accepted oversized >4MiB file")
		}
		if err := os.WriteFile(filepath.Join(bigDir, VerifyResultName), bigData, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadVerifyResult(bigDir); err == nil {
			t.Fatal("ReadVerifyResult accepted oversized >4MiB file")
		}
	})

	t.Run("fifo_at_pid_does_not_hang_resume", func(t *testing.T) {
		t.Parallel()
		h := newProcHost(t, "https://github.com/acme/app", "exit 0")
		outDir := filepath.Join(h.ioDir, "gate-"+attemptTestCmd1)
		if err := os.MkdirAll(outDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeAttemptMeta(filepath.Join(h.dir, attemptsDirName, "gate-"+attemptTestCmd1+".json"), attemptMeta{
			Kind: attemptKindGate, CommandID: attemptTestCmd1, Container: attemptTestCont, Sha: sha,
		}); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(outDir, attemptPIDFile), 0o600); err != nil {
			t.Fatal(err)
		}

		done := make(chan error, 1)
		go func() {
			done <- h.m.Resume(t.Context())
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Resume hung on FIFO at pid file")
		}
	})

	t.Run("symlink_fifo_dir_oversized_at_pid_and_exit", func(t *testing.T) {
		t.Parallel()
		ioDir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside-int")
		if err := os.WriteFile(outside, []byte("42\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mk := func(name string) string {
			d := filepath.Join(ioDir, name)
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
			return d
		}
		// Symlinked pid and exit.
		d1 := mk("gate-sym")
		_ = os.Symlink(outside, filepath.Join(d1, attemptPIDFile))
		_ = os.Symlink(outside, filepath.Join(d1, attemptExitFile))
		if _, err := readAttemptIntIn(ioDir, "gate-sym", attemptPIDFile); err == nil {
			t.Fatal("readAttemptIntIn followed symlinked pid")
		}
		if _, ok := readAttemptOutcomeIn(ioDir, "gate-sym"); ok {
			t.Fatal("readAttemptOutcomeIn followed symlinked exit")
		}
		// FIFO at exit and output.log (must not block!).
		d2 := mk("gate-fifo")
		if err := syscall.Mkfifo(filepath.Join(d2, attemptExitFile), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := readAttemptOutcomeIn(ioDir, "gate-fifo"); ok {
			t.Fatal("readAttemptOutcomeIn accepted FIFO exit")
		}
		// Directory at pid and exit.
		d3 := mk("gate-dir")
		_ = os.MkdirAll(filepath.Join(d3, attemptPIDFile), 0o700)
		_ = os.MkdirAll(filepath.Join(d3, attemptExitFile), 0o700)
		if _, err := readAttemptIntIn(ioDir, "gate-dir", attemptPIDFile); err == nil {
			t.Fatal("readAttemptIntIn accepted directory as pid")
		}
		if _, ok := readAttemptOutcomeIn(ioDir, "gate-dir"); ok {
			t.Fatal("readAttemptOutcomeIn accepted directory as exit")
		}
		// Oversized pid (> 64 bytes).
		d4 := mk("gate-bigpid")
		_ = os.WriteFile(filepath.Join(d4, attemptPIDFile), []byte(strings.Repeat("9", 128)+"\n"), 0o600)
		if _, err := readAttemptIntIn(ioDir, "gate-bigpid", attemptPIDFile); err == nil {
			t.Fatal("readAttemptIntIn accepted oversized pid")
		}
	})
}

// Swapping io/land-<cmdID> to a symlink during land setup or cleanup must never write
// LandTokenName outside io/ and must never delete files outside io/.
func TestLandTokenWriteAndCleanupResistSymlinkSwap(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 40)
	outside := t.TempDir()
	outsideToken := filepath.Join(outside, LandTokenName)

	// Part A: Container plants a symlink at io/land-<cmdID> -> outside while token mint is in flight.
	// Also verify out does not even exist yet during the token mint HTTP call.
	t.Run("swap_during_token_mint_does_not_write_outside", func(t *testing.T) {
		t.Parallel()
		var ioDir string
		var existedDuringMint atomic.Bool
		hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/gateway-tokens") {
				out := filepath.Join(ioDir, "land-"+attemptTestCmd1)
				if _, err := os.Lstat(out); err == nil {
					existedDuringMint.Store(true)
				}
				// Simulate container planting a symlink at io/land-<cmdID> -> outside during token mint.
				_ = os.RemoveAll(out)
				_ = os.Symlink(outside, out)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":      "igt_testlandtoken_0123456789abcdef",
					"expires_at": time.Now().Add(time.Hour),
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}))
		t.Cleanup(hs.Close)

		stateDir, err := os.MkdirTemp("", "is")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
		n, _ := netfw.NamesFor(attemptTestRun)
		dir := filepath.Join(stateDir, n.Short)
		ioDir = filepath.Join(dir, "io")
		_ = os.MkdirAll(ioDir, 0o700)
		_ = os.MkdirAll(filepath.Join(dir, "work"), 0o700)
		st := state{RunID: attemptTestRun, Container: attemptTestCont, Generation: 1, Repo: "https://github.com/acme/app", Branch: "wf-1", Root: "irt_test"}
		b, _ := json.Marshal(st)
		_ = os.WriteFile(filepath.Join(dir, "run.json"), b, 0o600)

		// Shim checks that outside never received land-token.json while Land is running!
		var leakedDuringExec atomic.Bool
		binDir := t.TempDir()
		checkOut := filepath.Join(t.TempDir(), "saw-outside")
		shim := fmt.Sprintf("#!/bin/sh\nif [ -e %q ]; then touch %q; fi\nexit 0\n", outsideToken, checkOut)
		_ = os.WriteFile(filepath.Join(binDir, "intelligence"), []byte(shim), 0o755)
		eng := &procEngine{startEngine: startEngine{up: map[int]bool{}, running: map[string]bool{attemptTestCont: true}}, ioDir: ioDir, binDir: binDir}
		m, err := NewManager(HostConfig{
			StateDir: stateDir, Server: hs.URL, Key: func() (string, error) { return "hk_test", nil },
			Engine: eng, Network: &startNetwork{}, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
			Heartbeat: time.Hour, StopGrace: time.Second, AttemptPoll: 25 * time.Millisecond, Logf: t.Logf,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)

		g := 1
		_, _ = m.Land(t.Context(), LandRequest{
			RunID: attemptTestRun, Sha: sha, RequestID: 31, CommandID: attemptTestCmd1,
			Generation: &g, Repo: "https://github.com/acme/app",
		})
		if existedDuringMint.Load() {
			t.Fatal("io/land-<cmdID> was created BEFORE token mint completed")
		}
		if _, err := os.Stat(checkOut); err == nil {
			leakedDuringExec.Store(true)
		}
		if leakedDuringExec.Load() {
			t.Fatalf("LandTokenName was written to symlink target %s during Land!", outsideToken)
		}
		if _, err := os.Stat(outsideToken); !os.IsNotExist(err) {
			t.Fatalf("LandTokenName escaped io/ into symlink target %s!", outsideToken)
		}
	})

	// Part B: Swapping io/land-<cmdID> -> outside before cleanup/scrub/Resume must NOT delete
	// outside/land-token.json; it may only unlink the symlink itself.
	t.Run("cleanup_and_scrub_do_not_remove_symlink_target", func(t *testing.T) {
		t.Parallel()
		victimDir := t.TempDir()
		victimToken := filepath.Join(victimDir, LandTokenName)
		if err := os.WriteFile(victimToken, []byte("keep-me\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		h := newProcHost(t, "https://github.com/acme/app", "exit 0")
		symOut := filepath.Join(h.ioDir, "land-"+attemptTestCmd1)
		if err := os.Symlink(victimDir, symOut); err != nil {
			t.Fatal(err)
		}

		scrubLandTokens(h.dir)
		if _, err := os.Stat(victimToken); err != nil {
			t.Fatalf("scrubLandTokens followed symlink and deleted outside token: %v", err)
		}
		cleanupAttempt(&run{dir: h.dir}, attemptKindLand, attemptTestCmd1)
		if _, err := os.Stat(victimToken); err != nil {
			t.Fatalf("cleanupAttempt followed symlink and deleted outside token: %v", err)
		}
		if _, err := os.Lstat(symOut); !os.IsNotExist(err) {
			t.Fatalf("expected symlink %s itself to be unlinked, err=%v", symOut, err)
		}
	})
}

// Surgical fix 1 regression test: attemptAliveScript must NEVER turn a tool/fork failure
// (failing tr/sed/cut/grep shims on PATH) into "dead" (exit 0); it must return non-zero
// (attemptAliveUnknown) when the process is still present in /proc and tools fail.
func TestAttemptAliveScriptFailsClosedOnToolFailure(t *testing.T) {
	t.Parallel()
	marker := attemptMarker(attemptKindGate, attemptTestCmd1)
	pidFile := filepath.Join(t.TempDir(), "pid")

	// Start a real session/process-group leader with the exact attempt marker in /proc/<pid>/cmdline.
	// Write the PID file atomically so waitForFile never sees an empty file, and follow sleep with
	// ":" so shells like Alpine's ash do not exec-replace themselves with sleep (dropping the marker).
	launch := fmt.Sprintf(`setsid sh -c 'printf "%%s\n" "$$" > "$1.tmp" && mv -f "$1.tmp" "$1"; sleep 60; :' %q %q </dev/null >/dev/null 2>&1 &`, marker, pidFile)
	if out, err := exec.Command("sh", "-c", launch).CombinedOutput(); err != nil {
		t.Fatalf("launch tracked proc: %v: %s", err, out)
	}
	waitForFile(t, pidFile, 5*time.Second)
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pidStr := strings.TrimSpace(string(b))
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 1 {
		t.Fatalf("bad pid %q: %v", pidStr, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })

	// Helper to run attemptAliveScript with a custom PATH.
	runAlive := func(pathEnv string) (int, string) {
		cmd := exec.Command("sh", "-c", attemptAliveScript, attemptArg0Alive, pidStr, marker)
		cmd.Env = []string{"PATH=" + pathEnv}
		out, err := cmd.CombinedOutput()
		rc := 0
		if ee, ok := err.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("exec sh: %v", err)
		}
		return rc, string(out)
	}

	// Hold ForkLock while a shim is open for writing so a process another parallel test forks
	// meanwhile cannot inherit the descriptor and make running it fail with "text file busy"
	// (as in deploy/devbox/unlock_test.go's copyExe).
	installFailingShim := func(dir, name string, exitCode int) {
		t.Helper()
		script := fmt.Sprintf("#!/bin/sh\nexit %d\n", exitCode)
		syscall.ForkLock.RLock()
		err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755)
		syscall.ForkLock.RUnlock()
		if err != nil {
			t.Fatal(err)
		}
	}

	// Control: real PATH reports alive (exit 0).
	if rc, out := runAlive(os.Getenv("PATH")); rc != 0 || strings.TrimSpace(out) != "alive" {
		t.Fatalf("real PATH: rc=%d out=%q, want 0/alive", rc, out)
	}

	// Failing sed, cut, grep shims (real tr still reachable): must still report alive without
	// invoking sed/cut/grep or misreporting dead.
	failTextTools := t.TempDir()
	for _, tool := range []string{"sed", "cut", "grep"} {
		installFailingShim(failTextTools, tool, 128)
	}
	if rc, out := runAlive(failTextTools + ":" + os.Getenv("PATH")); rc != 0 || strings.TrimSpace(out) != "alive" {
		t.Fatalf("failing sed/cut/grep shims: rc=%d out=%q, want 0/alive", rc, out)
	}

	// Failing tr shims and missing tr (all using a shim-only PATH so dash/ash can never fall
	// through to system tr): MUST exit non-zero and NEVER print "dead" exit 0!
	failTr1, failTr128, missingTr := t.TempDir(), t.TempDir(), t.TempDir()
	installFailingShim(failTr1, "tr", 1)
	installFailingShim(failTr128, "tr", 128)
	for _, tc := range []struct {
		name string
		dir  string
	}{
		{"failing tr (exit 1)", failTr1},
		{"failing tr (exit 128)", failTr128},
		{"missing tr", missingTr},
	} {
		rc, out := runAlive(tc.dir)
		if rc == 0 || strings.TrimSpace(out) == "dead" {
			t.Fatalf("%s reported rc=%d out=%q; must fail non-zero (unknown), never dead", tc.name, rc, out)
		}

		// Also verify Manager.attemptAlive maps this to attemptAliveUnknown.
		h := newProcHost(t, "https://github.com/acme/app", "exit 0")
		h.eng.binDir = tc.dir
		h.eng.pathOnly = true
		st, aerr := h.m.attemptAlive(t.Context(), attemptTestCont, pid, marker)
		if st != attemptAliveUnknown || aerr == nil {
			t.Fatalf("Manager.attemptAlive with %s: st=%v err=%v, want attemptAliveUnknown", tc.name, st, aerr)
		}
	}

	// Once the process is actually killed, it reports dead (exit 0) even with all failing shims
	// on a shim-only PATH.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); os.IsNotExist(err) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	failAll := t.TempDir()
	for _, tool := range []string{"tr", "sed", "cut", "grep"} {
		installFailingShim(failAll, tool, 128)
	}
	if rc, out := runAlive(failAll); rc != 0 || strings.TrimSpace(out) != "dead" {
		t.Fatalf("killed process with failing shims: rc=%d out=%q, want 0/dead", rc, out)
	}
}

// Surgical fix 2 regression test: openAttemptSubRootFrom must never hang when the attempt
// directory is a FIFO or is concurrently swapped with a FIFO via RENAME_EXCHANGE.
func TestOpenAttemptSubRootNeverHangsOnFIFODirSwap(t *testing.T) {
	t.Parallel()
	ioDir := t.TempDir()
	dirName := "land-" + attemptTestCmd1
	fifoName := "fifo-swap"

	// Subtest A: Direct FIFO in place of the attempt directory itself.
	directName := "gate-direct-fifo"
	if err := syscall.Mkfifo(filepath.Join(ioDir, directName), 0o600); err != nil {
		t.Fatal(err)
	}
	doneDirect := make(chan struct{})
	go func() {
		defer close(doneDirect)
		if sub, closeFn, err := openAttemptSubRoot(ioDir, directName); err == nil {
			closeFn()
			t.Errorf("openAttemptSubRoot succeeded on direct FIFO %v", sub)
		}
		_, _ = readAttemptIntIn(ioDir, directName, attemptPIDFile)
		_, _ = readAttemptOutcomeIn(ioDir, directName)
	}()
	select {
	case <-doneDirect:
	case <-time.After(2 * time.Second):
		t.Fatal("openAttemptSubRoot hung on direct FIFO directory")
	}

	// Subtest B: Tight RENAME_EXCHANGE loop swapping a real directory and a FIFO while
	// openAttemptSubRoot and readAttemptIntIn run concurrently.
	if err := os.MkdirAll(filepath.Join(ioDir, dirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ioDir, dirName, attemptPIDFile), []byte("42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(ioDir, fifoName), 0o600); err != nil {
		t.Fatal(err)
	}
	dirFD, err := unix.Open(ioDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	stopSwap := make(chan struct{})
	var swapWG sync.WaitGroup
	swapWG.Add(1)
	go func() {
		defer swapWG.Done()
		for {
			select {
			case <-stopSwap:
				return
			default:
				_ = unix.Renameat2(dirFD, dirName, dirFD, fifoName, unix.RENAME_EXCHANGE)
			}
		}
	}()

	doneRace := make(chan struct{})
	go func() {
		defer close(doneRace)
		for range 400 {
			if sub, closeFn, err := openAttemptSubRoot(ioDir, dirName); err == nil {
				closeFn()
				_ = sub
			}
			_, _ = readAttemptIntIn(ioDir, dirName, attemptPIDFile)
		}
	}()
	select {
	case <-doneRace:
	case <-time.After(5 * time.Second):
		close(stopSwap)
		t.Fatal("openAttemptSubRoot hung during concurrent FIFO RENAME_EXCHANGE swap")
	}
	close(stopSwap)
	swapWG.Wait()
}

// waitAttempt polls files on AttemptPoll (default 100ms) while probing container liveness on the
// separate time-based AttemptLiveness cadence (default 10s), so many file polls happen without
// firing docker exec until AttemptLiveness elapses.
func TestWaitAttemptLivenessProbeIsTimeBased(t *testing.T) {
	t.Parallel()
	// Verify defaults on a Manager with zero AttemptPoll/AttemptLiveness.
	hDef := newProcHost(t, "https://github.com/acme/app", "exit 0")
	hDef.cfg.AttemptPoll = 0
	hDef.cfg.AttemptLiveness = 0
	hDef.restart()
	if got := hDef.m.attemptPoll(); got != 100*time.Millisecond {
		t.Fatalf("default attemptPoll = %v, want 100ms", got)
	}
	if got := hDef.m.attemptLiveness(); got != 10*time.Second {
		t.Fatalf("default attemptLiveness = %v, want 10s", got)
	}

	tmp := t.TempDir()
	started := filepath.Join(tmp, "started")
	release := filepath.Join(tmp, "release")
	sha := strings.Repeat("a", 40)

	shim := fmt.Sprintf(`set -eu
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--out" ]; then out="$a"; fi
  prev="$a"
done
touch %q
while [ ! -f %q ]; do sleep 0.05 2>/dev/null || sleep 1; done
printf '{"head":"%s","source":".intelligence/gates.yaml","checks":[{"name":"test","run":"make test","required":true,"result":"pass","exitCode":0}]}\n' > "$out/result.json"
`, started, release, sha)

	h, fe := newFaultHost(t, "https://github.com/acme/app", shim)
	baseNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var clockOffset atomic.Int64
	var nowCalls atomic.Int64
	nowTick := make(chan struct{}, 1)
	h.cfg.Now = func() time.Time {
		t := baseNow.Add(time.Duration(clockOffset.Load()))
		nowCalls.Add(1)
		select {
		case nowTick <- struct{}{}:
		default:
		}
		return t
	}
	waitNowCalls := func(want int64) int64 {
		t.Helper()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			if n := nowCalls.Load(); n >= want {
				return n
			}
			select {
			case <-nowTick:
			case <-timer.C:
				t.Fatalf("timed out waiting for %d Now() calls (got %d)", want, nowCalls.Load())
			}
		}
	}
	h.cfg.AttemptPoll = 10 * time.Millisecond
	h.cfg.AttemptLiveness = 0 // exercise the 10s default directly
	h.restart()

	var probes atomic.Int32
	probeFired := make(chan struct{}, 4)
	fe.onAlive = func(context.Context) (ExecResult, error, bool) {
		probes.Add(1)
		select {
		case probeFired <- struct{}{}:
		default:
		}
		return ExecResult{}, nil, false
	}

	type gateOut struct {
		res GateResult
		err error
	}
	done := make(chan gateOut, 1)
	go func() {
		res, err := h.m.Gate(t.Context(), attemptTestRun, attemptTestCmd1, sha, nil)
		done <- gateOut{res, err}
	}()
	waitForFile(t, started, 5*time.Second)

	// Wait for runTrackedAttempt's StartedAt (1), waitAttempt's initial nextProbe (2), and at
	// least 5 poll ticks (3..7) at +0s so nextProbe is guaranteed to be initialized to +10s
	// before advancing the virtual clock.
	waitNowCalls(7)
	if n := probes.Load(); n != 0 {
		t.Fatalf("fired %d liveness probes at +0s before 10s AttemptLiveness elapsed", n)
	}

	// Advance to +9s and wait for multiple poll ticks to observe +9s: still zero probes.
	clockOffset.Store(int64(9 * time.Second))
	at9 := nowCalls.Load()
	waitNowCalls(at9 + 3)
	if n := probes.Load(); n != 0 {
		t.Fatalf("fired %d liveness probes at +9s before 10s AttemptLiveness elapsed", n)
	}

	// Advance past 10s: exactly one liveness probe must fire and reschedule nextProbe to +20.1s.
	clockOffset.Store(int64(10*time.Second + 100*time.Millisecond))
	probeTimer := time.NewTimer(5 * time.Second)
	select {
	case <-probeFired:
		probeTimer.Stop()
	case <-probeTimer.C:
		t.Fatalf("expected 1 liveness probe after 10s elapsed, got %d", probes.Load())
	}
	// fe.onAlive fires inside attemptAlive strictly before waitAttempt reschedules nextProbe via
	// m.now().Add(liveness), so waiting for afterProbe+1 guarantees nextProbe is now +20.1s.
	afterProbe := nowCalls.Load()
	waitNowCalls(afterProbe + 1)

	// Advance to +15s and wait for multiple poll ticks: must NOT re-fire before +20.1s.
	clockOffset.Store(int64(15 * time.Second))
	at15 := nowCalls.Load()
	waitNowCalls(at15 + 3)
	if n := probes.Load(); n != 1 {
		t.Fatalf("liveness probe re-fired at +15s without waiting another 10s: got %d probes", n)
	}

	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || !got.res.Passed() {
		t.Fatalf("Gate: %+v %v", got.res, got.err)
	}
}
