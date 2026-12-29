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
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// procEngine runs the real POSIX attempt scripts (attemptLaunchScript, attemptAliveScript,
// attemptSignalScript) as real OS processes with setsid, /proc verification, and real signals.
// It maps IODir (/run/intelligence/sock) to the host's io directory and prepends binDir
// (holding a synthetic `intelligence` shim) to PATH.
type procEngine struct {
	startEngine
	ioDir    string
	binDir   string
	pathOnly bool
	baseFile string // the environment file of the base branch, as `runner setup-change` names it
}

func (e *procEngine) Exec(ctx context.Context, _, _, _ string, argv []string) (ExecResult, error) {
	if res, ok := ownNothing(argv, e.baseFile); ok {
		return res, nil
	}
	mapped := make([]string, len(argv))
	for i, a := range argv {
		if a == IODir || strings.HasPrefix(a, IODir+"/") {
			mapped[i] = e.ioDir + strings.TrimPrefix(a, IODir)
		} else {
			mapped[i] = a
		}
	}
	cmd := exec.CommandContext(ctx, mapped[0], mapped[1:]...)
	path := e.binDir + ":" + os.Getenv("PATH")
	if e.pathOnly {
		path = e.binDir
	}
	cmd.Env = append(os.Environ(), "PATH="+path)
	out, err := cmd.CombinedOutput()
	res := ExecResult{Output: string(out)}
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		res.ExitCode = ee.ExitCode()
		return res, nil
	case err != nil:
		return res, err
	}
	return res, nil
}

// ownNothing answers `runner setup-change`, for a container whose commits leave the environment file alone.
func ownNothing(argv []string, baseFile string) (ExecResult, bool) {
	i := slices.Index(argv, "setup-change")
	if i < 0 {
		return ExecResult{}, false
	}
	return ExecResult{Output: `{"commit":"` + argv[i+2] + `","baseFile":"` + baseFile + `"}` + "\n"}, true
}

type procHost struct {
	t      *testing.T
	m      *Manager
	eng    *procEngine
	dir    string
	ioDir  string
	binDir string
	cfg    HostConfig
	tokens *atomic.Int32
}

const (
	attemptTestRun  = "0123abcd-0000-4000-8000-00000000b001"
	attemptTestCmd1 = "0123abcd-0000-4000-8000-00000000d001"
	attemptTestCmd2 = "0123abcd-0000-4000-8000-00000000d002"
	attemptTestCont = "ir-0123abcd0000-g1"
)

func newProcHost(t *testing.T, repo, shimScript string) *procHost {
	t.Helper()
	var tokens atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/gateway-tokens") {
			n := tokens.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      fmt.Sprintf("igt_testlandtoken_0123456789abcdef_%d", n),
				"expires_at": time.Now().Add(time.Hour),
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	t.Cleanup(hs.Close)

	stateDir, err := os.MkdirTemp("", "ia")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })

	n, err := netfw.NamesFor(attemptTestRun)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stateDir, n.Short)
	ioDir := filepath.Join(dir, "io")
	if err := os.MkdirAll(ioDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	st := state{
		RunID:      attemptTestRun,
		Container:  attemptTestCont,
		Generation: 1,
		Repo:       repo,
		Branch:     "wf-1",
		Root:       "irt_test",
	}
	b, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(dir, "run.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	shimPath := filepath.Join(binDir, "intelligence")
	if err := os.WriteFile(shimPath, []byte("#!/bin/sh\n"+shimScript+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	eng := &procEngine{
		startEngine: startEngine{up: map[int]bool{}, running: map[string]bool{attemptTestCont: true}},
		ioDir:       ioDir,
		binDir:      binDir,
	}
	cfg := HostConfig{
		StateDir:         stateDir,
		Server:           hs.URL,
		Key:              func() (string, error) { return "hk_test", nil },
		Engine:           eng,
		Network:          &startNetwork{},
		Policy:           netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		Heartbeat:        time.Hour,
		StopGrace:        time.Second,
		AttemptPoll:      25 * time.Millisecond,
		AttemptLiveness:  150 * time.Millisecond,
		AttemptStopGrace: 400 * time.Millisecond,
		AttemptOrphanTTL: time.Hour,
		Logf:             t.Logf,
	}
	h := &procHost{t: t, eng: eng, dir: dir, ioDir: ioDir, binDir: binDir, cfg: cfg, tokens: &tokens}
	h.restart()
	// Ensure any stray background process groups spawned by the test are cleaned up on failure.
	t.Cleanup(func() {
		entries, _ := os.ReadDir(ioDir)
		for _, e := range entries {
			if pid, err := readAttemptIntIn(ioDir, e.Name(), attemptPIDFile); err == nil && pid > 1 {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
	})
	return h
}

func (h *procHost) restart() {
	h.t.Helper()
	m, err := NewManager(h.cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(m.Close)
	h.m = m
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return len(strings.Fields(string(b)))
}

func TestValidCommandID(t *testing.T) {
	t.Parallel()
	good := []string{
		attemptTestCmd1,
		"c5",
		"A1_b2.c3-d4",
		strings.Repeat("a", 128),
	}
	for _, id := range good {
		if !ValidCommandID(id) {
			t.Errorf("ValidCommandID(%q) = false, want true", id)
		}
	}
	bad := []string{
		"",
		".",
		"..",
		".hidden",
		"-leading-dash",
		"_leading-under",
		"a..b",
		"../etc/passwd",
		"a/b",
		`a\b`,
		"a b",
		"a\tb",
		"a\nb",
		"a\x00b",
		"a;id",
		"a$(id)",
		"a`id`",
		"a|b",
		"a&b",
		"a'b",
		`a"b`,
		strings.Repeat("a", 129),
	}
	for _, id := range bad {
		if ValidCommandID(id) {
			t.Errorf("ValidCommandID(%q) = true, want false", id)
		}
	}
	// Manager.Gate and Manager.Verify refuse invalid command IDs.
	h := newProcHost(t, "file:///srv/app.git", "exit 0")
	sha := strings.Repeat("a", 40)
	for _, id := range []string{"", "../bad", "a/b", "bad;cmd", "a..b"} {
		if _, err := h.m.Gate(t.Context(), attemptTestRun, id, sha, nil, nil); err == nil {
			t.Errorf("Gate accepted invalid cmdID %q", id)
		}
		if _, err := h.m.Verify(t.Context(), attemptTestRun, id, sha, ""); err == nil {
			t.Errorf("Verify accepted invalid cmdID %q", id)
		}
	}
}

// Context cancellation / host restart mid-Gate leaves the container process running and
// preserves io/gate-<cmdID>; a restarted Manager with the same cmd.ID rejoins it and returns
// the GateResult with only one execution.
func TestGateSurvivesHostRestartRejoinsAndRunsOnce(t *testing.T) {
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

	h := newProcHost(t, "https://github.com/acme/app", shim)

	// First host process starts Gate, then shuts down (ctx canceled) mid-check.
	ctx1, cancel1 := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		_, err := h.m.Gate(ctx1, attemptTestRun, attemptTestCmd1, sha, nil, nil)
		errCh <- err
	}()
	waitForFile(t, started, 5*time.Second)
	cancel1()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Gate returned %v, want context.Canceled", err)
	}

	// Attempt directory must still exist on disk and process must still be alive.
	outDir := filepath.Join(h.ioDir, "gate-"+attemptTestCmd1)
	pid, err := readAttemptIntIn(h.ioDir, "gate-"+attemptTestCmd1, attemptPIDFile)
	if err != nil || pid <= 1 {
		t.Fatalf("pid file missing or invalid after cancel: err=%v pid=%d", err, pid)
	}
	if st, err := h.m.attemptAlive(t.Context(), attemptTestCont, pid, attemptMarker(attemptKindGate, attemptTestCmd1)); err != nil || st != attemptAliveYes {
		t.Fatalf("container process died on host cancel: st=%v err=%v", st, err)
	}

	// Restarted host runs Resume (must keep live attempt) and redelivers the same cmdID.
	h.restart()
	if err := h.m.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	type gateOut struct {
		res GateResult
		err error
	}
	doneCh := make(chan gateOut, 1)
	go func() {
		res, err := h.m.Gate(t.Context(), attemptTestRun, attemptTestCmd1, sha, nil, nil)
		doneCh <- gateOut{res, err}
	}()

	// Release the in-container check; the rejoined Manager should collect its result.
	time.Sleep(80 * time.Millisecond)
	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := <-doneCh
	if got.err != nil || got.res.Head != sha || !got.res.Passed() || len(got.res.Checks) != 1 {
		t.Fatalf("rejoined Gate: %+v %v", got.res, got.err)
	}
	if n := countLines(t, execLog); n != 1 {
		t.Fatalf("gate executed %d times, want 1", n)
	}
	// Once finished and read, io/gate-<cmdID> and attempts metadata are cleaned up.
	if _, err := os.Stat(outDir); !os.IsNotExist(err) {
		t.Fatalf("attempt io dir left behind after completion: %v", err)
	}
}

// If a Gate finishes while the host is down, the restarted Manager returns the saved result
// (or saved failure error) immediately without re-running.
func TestGateFinishedWhileHostDownReturnsSavedResultWithoutRerunning(t *testing.T) {
	t.Parallel()
	for _, failExit := range []bool{false, true} {
		name := "pass"
		if failExit {
			name = "error"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			started := filepath.Join(tmp, "started")
			release := filepath.Join(tmp, "release")
			execLog := filepath.Join(tmp, "execs")
			sha := strings.Repeat("b", 40)

			body := fmt.Sprintf(`printf '{"head":"%s","source":".intelligence/gates.yaml","checks":[{"name":"test","run":"make test","required":true,"result":"pass","exitCode":0}]}\n' > "$out/result.json"`, sha)
			if failExit {
				body = `echo "boom with token igt_testleakedsecret_0123456789abcdef" >&2; exit 2`
			}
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
%s
`, execLog, started, release, body)

			h := newProcHost(t, "https://github.com/acme/app", shim)
			ctx1, cancel1 := context.WithCancel(t.Context())
			errCh := make(chan error, 1)
			go func() {
				_, err := h.m.Gate(ctx1, attemptTestRun, attemptTestCmd1, sha, nil, nil)
				errCh <- err
			}()
			waitForFile(t, started, 5*time.Second)
			cancel1()
			if err := <-errCh; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel: %v", err)
			}

			// Let it finish completely while host is "down".
			if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			outDir := filepath.Join(h.ioDir, "gate-"+attemptTestCmd1)
			waitForFile(t, filepath.Join(outDir, attemptExitFile), 5*time.Second)

			// Restart host and redeliver same cmdID.
			h.restart()
			if err := h.m.Resume(t.Context()); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			res, err := h.m.Gate(t.Context(), attemptTestRun, attemptTestCmd1, sha, nil, nil)
			if failExit {
				if err == nil || !strings.Contains(err.Error(), "exit 2") || strings.Contains(err.Error(), "igt_testleakedsecret_0123456789abcdef") {
					t.Fatalf("expected redacted exit 2 error, got res=%+v err=%v", res, err)
				}
			} else {
				if err != nil || res.Head != sha || !res.Passed() {
					t.Fatalf("saved Gate result: %+v %v", res, err)
				}
			}
			if n := countLines(t, execLog); n != 1 {
				t.Fatalf("gate executed %d times, want 1", n)
			}
			if _, err := os.Stat(outDir); !os.IsNotExist(err) {
				t.Fatalf("attempt dir left behind: %v", err)
			}
		})
	}
}

// Land restart rejoin (both still running and finished while host down) plus LandTokenName
// security: 0600 perms, no token leak in logs/errors, no leftover token file after exit/rejoin,
// and no unnecessary token minting/overwriting when rejoining.
func TestLandSurvivesHostRestartRejoinsAndCleansToken(t *testing.T) {
	t.Parallel()
	for _, finishWhileDown := range []bool{false, true} {
		name := "rejoin_running"
		if finishWhileDown {
			name = "finished_while_down"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			started := filepath.Join(tmp, "started")
			release := filepath.Join(tmp, "release")
			execLog := filepath.Join(tmp, "execs")
			sha := strings.Repeat("a", 40)
			base := strings.Repeat("b", 40)
			pushed := strings.Repeat("c", 40)

			resJSON, _ := json.Marshal(LandResult{
				Outcome: LandLanded, Sha: sha, Base: base, Landed: pushed, Range: base + ".." + pushed,
				Files: 1, Attempts: 1, Rechecked: true, Protocol: LandProtocol, Branch: "main", Pushed: true,
				Checks: []GateOutcome{{Name: "test", Result: GatePass, Required: true}},
			})

			shim := fmt.Sprintf(`set -eu
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--out" ]; then out="$a"; fi
  prev="$a"
done
echo run >> %q
test -f "$out/%s"
touch %q
while [ ! -f %q ]; do sleep 0.05 2>/dev/null || sleep 1; done
# Verify the token is still intact when ready to push.
grep -q "igt_testlandtoken_0123456789abcdef_1" "$out/%s"
printf '%%s\n' %q > "$out/%s"
`, execLog, LandTokenName, started, release, LandTokenName, string(resJSON), LandResultName)

			h := newProcHost(t, "https://github.com/acme/app", shim)
			g := 1
			req := LandRequest{
				RunID: attemptTestRun, Sha: sha, Attested: sha, RequestID: 11,
				CommandID: attemptTestCmd1, Generation: &g, Repo: "https://github.com/acme/app",
			}

			ctx1, cancel1 := context.WithCancel(t.Context())
			errCh := make(chan error, 1)
			go func() {
				_, err := h.m.Land(ctx1, req)
				errCh <- err
			}()
			waitForFile(t, started, 5*time.Second)

			// Verify LandTokenName has 0600 permissions while active.
			outDir := filepath.Join(h.ioDir, "land-"+attemptTestCmd1)
			tokPath := filepath.Join(outDir, LandTokenName)
			fi, err := os.Stat(tokPath)
			if err != nil {
				t.Fatalf("expected active land token at %s: %v", tokPath, err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 {
				t.Fatalf("land token perms = %o, want 0600", perm)
			}
			tokModBefore := fi.ModTime()

			// Simulate host restart (context canceled).
			cancel1()
			if err := <-errCh; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled Land returned %v, want context.Canceled", err)
			}
			// Token and outDir must stay intact while container process is running.
			if _, err := os.Stat(tokPath); err != nil {
				t.Fatalf("land token was prematurely deleted on host cancel: %v", err)
			}

			if finishWhileDown {
				if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				waitForFile(t, filepath.Join(outDir, attemptExitFile), 5*time.Second)
			}

			h.restart()
			if err := h.m.Resume(t.Context()); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			if finishWhileDown {
				// Resume immediately scrubs LandTokenName from any already-finished land attempt.
				if _, err := os.Stat(tokPath); !os.IsNotExist(err) {
					t.Fatalf("Resume left LandTokenName on disk for finished land: %v", err)
				}
			}

			req2 := req
			req2.Redelivery = true
			type landOut struct {
				res LandResult
				err error
			}
			doneCh := make(chan landOut, 1)
			go func() {
				res, err := h.m.Land(t.Context(), req2)
				doneCh <- landOut{res, err}
			}()

			if !finishWhileDown {
				// Give rejoin a moment to attach; token must NOT be overwritten or re-minted.
				time.Sleep(80 * time.Millisecond)
				if n := h.tokens.Load(); n != 1 {
					t.Fatalf("rejoining running land minted %d tokens, want 1", n)
				}
				if fi2, err := os.Stat(tokPath); err != nil || !fi2.ModTime().Equal(tokModBefore) {
					t.Fatalf("active land token changed during rejoin: err=%v before=%v after=%v", err, tokModBefore, fi2)
				}
				if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			got := <-doneCh
			if got.err != nil || got.res.Outcome != LandLanded || !got.res.Pushed || got.res.Landed != pushed {
				t.Fatalf("rejoined Land: %+v %v", got.res, got.err)
			}
			if h.tokens.Load() != 1 {
				t.Fatalf("minted %d land tokens, want 1", h.tokens.Load())
			}
			if n := countLines(t, execLog); n != 1 {
				t.Fatalf("land executed %d times, want 1", n)
			}
			// No LandTokenName or attempt directory left on disk after completion.
			if _, err := os.Stat(tokPath); !os.IsNotExist(err) {
				t.Fatalf("land token still exists after completion: %v", err)
			}
			if _, err := os.Stat(outDir); !os.IsNotExist(err) {
				t.Fatalf("land io dir still exists after completion: %v", err)
			}
		})
	}
}

// Land must never leak LandTokenName contents in logs/errors and must remove the token on failure.
func TestLandRedactsTokenFromOutputAndCleansUpOnFailure(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 40)
	shim := fmt.Sprintf(`set -eu
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--out" ]; then out="$a"; fi
  prev="$a"
done
cat "$out/%s" >&2
exit 1
`, LandTokenName)

	h := newProcHost(t, "https://github.com/acme/app", shim)
	g := 1
	res, err := h.m.Land(t.Context(), LandRequest{
		RunID: attemptTestRun, Sha: sha, RequestID: 12,
		CommandID: attemptTestCmd1, Generation: &g, Repo: "https://github.com/acme/app",
	})
	if err != nil || res.Outcome != LandUncertain {
		t.Fatalf("failed land: %+v %v", res, err)
	}
	if strings.Contains(res.Detail, "igt_testlandtoken_0123456789abcdef") {
		t.Fatalf("land error leaked token: %q", res.Detail)
	}
	outDir := filepath.Join(h.ioDir, "land-"+attemptTestCmd1)
	if _, err := os.Stat(outDir); !os.IsNotExist(err) {
		t.Fatalf("land io dir still exists after failure: %v", err)
	}
}

// Verify survives host restart (rejoin while running AND finished while host down).
func TestVerifySurvivesHostRestartRejoinsAndFinishedWhileDown(t *testing.T) {
	t.Parallel()
	for _, finishWhileDown := range []bool{false, true} {
		name := "rejoin_running"
		if finishWhileDown {
			name = "finished_while_down"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			started := filepath.Join(tmp, "started")
			release := filepath.Join(tmp, "release")
			execLog := filepath.Join(tmp, "execs")
			sha := strings.Repeat("d", 40)
			base := strings.Repeat("e", 40)

			resJSON, _ := json.Marshal(VerifyResult{
				Outcome: VerifyVerified, Sha: sha, Polls: 3, Detail: "verified",
			})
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
printf '%%s\n' %q > "$out/%s"
`, execLog, started, release, string(resJSON), VerifyResultName)

			h := newProcHost(t, "https://github.com/acme/app", shim)
			ctx1, cancel1 := context.WithCancel(t.Context())
			errCh := make(chan error, 1)
			go func() {
				_, err := h.m.Verify(ctx1, attemptTestRun, attemptTestCmd1, sha, base)
				errCh <- err
			}()
			waitForFile(t, started, 5*time.Second)
			cancel1()
			if err := <-errCh; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel: %v", err)
			}

			outDir := filepath.Join(h.ioDir, "verify-"+attemptTestCmd1)
			if finishWhileDown {
				if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				waitForFile(t, filepath.Join(outDir, attemptExitFile), 5*time.Second)
			}

			h.restart()
			if err := h.m.Resume(t.Context()); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			type verifyOut struct {
				res VerifyResult
				err error
			}
			doneCh := make(chan verifyOut, 1)
			go func() {
				res, err := h.m.Verify(t.Context(), attemptTestRun, attemptTestCmd1, sha, base)
				doneCh <- verifyOut{res, err}
			}()
			if !finishWhileDown {
				time.Sleep(80 * time.Millisecond)
				if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got := <-doneCh
			if got.err != nil || got.res.Outcome != VerifyVerified || got.res.Sha != sha {
				t.Fatalf("rejoined Verify: %+v %v", got.res, got.err)
			}
			if n := countLines(t, execLog); n != 1 {
				t.Fatalf("verify executed %d times, want 1", n)
			}
			if _, err := os.Stat(outDir); !os.IsNotExist(err) {
				t.Fatalf("verify io dir left behind: %v", err)
			}
		})
	}
}

// Starting a new cmd.ID cleanly terminates a stale prior attempt's process group (both
// SIGTERM-cooperative and SIGTERM-ignoring -> SIGKILL after grace) and verifies PID safety so
// a tampered pid file (PID 1 or an unrelated process) is never signaled.
func TestNewCommandIDTerminatesPriorAttemptAndRespectsPIDSafety(t *testing.T) {
	t.Parallel()
	for _, ignoreTerm := range []bool{false, true} {
		name := "sigterm"
		if ignoreTerm {
			name = "sigkill_after_grace"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			started1 := filepath.Join(tmp, "started1")
			childPIDFile := filepath.Join(tmp, "child.pid")
			sha := strings.Repeat("a", 40)

			trapLine := ""
			if ignoreTerm {
				trapLine = `trap '' TERM`
			}
			// cmd1 hangs forever (with a child sleep in the same process group); cmd2 succeeds immediately.
			shim := fmt.Sprintf(`set -eu
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--out" ]; then out="$a"; fi
  prev="$a"
done
case "$out" in
  *%s)
    %s
    sleep 60 &
    echo $! > %q
    touch %q
    wait
    ;;
  *)
    printf '{"head":"%s","source":".intelligence/gates.yaml","checks":[{"name":"test","run":"make test","required":true,"result":"pass","exitCode":0}]}\n' > "$out/result.json"
    ;;
esac
`, attemptTestCmd1, trapLine, childPIDFile, started1, sha)

			h := newProcHost(t, "https://github.com/acme/app", shim)
			ctx1, cancel1 := context.WithCancel(t.Context())
			errCh := make(chan error, 1)
			go func() {
				_, err := h.m.Gate(ctx1, attemptTestRun, attemptTestCmd1, sha, nil, nil)
				errCh <- err
			}()
			waitForFile(t, started1, 5*time.Second)
			cancel1()
			if err := <-errCh; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel cmd1: %v", err)
			}

			oldOut := filepath.Join(h.ioDir, "gate-"+attemptTestCmd1)
			oldPID, err := readAttemptIntIn(h.ioDir, "gate-"+attemptTestCmd1, attemptPIDFile)
			if err != nil || oldPID <= 1 {
				t.Fatalf("missing old pid: %v %d", err, oldPID)
			}
			childB, err := os.ReadFile(childPIDFile)
			if err != nil {
				t.Fatalf("missing child pid: %v", err)
			}
			childPID, err := strconv.Atoi(strings.TrimSpace(string(childB)))
			if err != nil || childPID <= 1 {
				t.Fatalf("bad child pid: %v %d", err, childPID)
			}

			// Start cmd2 on a restarted Manager: it must terminate cmd1's process group before running.
			h.restart()
			res, err := h.m.Gate(t.Context(), attemptTestRun, attemptTestCmd2, sha, nil, nil)
			if err != nil || !res.Passed() {
				t.Fatalf("cmd2 Gate: %+v %v", res, err)
			}
			if st, _ := h.m.attemptAlive(t.Context(), attemptTestCont, oldPID, attemptMarker(attemptKindGate, attemptTestCmd1)); st == attemptAliveYes {
				t.Fatalf("prior attempt pid %d is still alive after cmd2 ran", oldPID)
			}
			// Child in the prior process group must also be gone.
			if err := syscall.Kill(childPID, 0); err == nil {
				// Reap race: check /proc/<childPID>/stat is not live (Z is ok if un-reaped by init).
				if statB, rerr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", childPID)); rerr == nil {
					if idx := strings.LastIndex(string(statB), ") "); idx >= 0 && !strings.HasPrefix(string(statB)[idx+2:], "Z ") {
						t.Fatalf("prior attempt child pid %d is still live: %s", childPID, statB)
					}
				}
			}
			if _, err := os.Stat(oldOut); !os.IsNotExist(err) {
				t.Fatalf("prior attempt dir %s not cleaned up", oldOut)
			}
		})
	}

	// PID safety: if the container tampers with a prior attempt's pid file to point at PID 1 or an
	// unrelated live process, terminating the prior attempt must NOT signal either process.
	t.Run("pid_safety_never_kills_unrelated", func(t *testing.T) {
		t.Parallel()
		sha := strings.Repeat("a", 40)
		shim := fmt.Sprintf(`set -eu
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--out" ]; then out="$a"; fi
  prev="$a"
done
printf '{"head":"%s","source":".intelligence/gates.yaml","checks":[{"name":"test","run":"make test","required":true,"result":"pass","exitCode":0}]}\n' > "$out/result.json"
`, sha)
		h := newProcHost(t, "https://github.com/acme/app", shim)

		// Spawn an unrelated process in its own process group.
		bystander := exec.Command("sleep", "60")
		bystander.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := bystander.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = syscall.Kill(-bystander.Process.Pid, syscall.SIGKILL)
			_ = bystander.Wait()
		})

		// Plant two tampered prior attempt directories: one pointing to PID 1, one to bystander.
		for _, tc := range []struct {
			id  string
			pid int
		}{
			{"tamper-pid1", 1},
			{"tamper-bystander", bystander.Process.Pid},
		} {
			out := filepath.Join(h.ioDir, "gate-"+tc.id)
			if err := os.MkdirAll(out, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(out, attemptPIDFile), []byte(strconv.Itoa(tc.pid)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		res, err := h.m.Gate(t.Context(), attemptTestRun, attemptTestCmd2, sha, nil, nil)
		if err != nil || !res.Passed() {
			t.Fatalf("Gate with tampered prior pids: %+v %v", res, err)
		}
		if err := syscall.Kill(bystander.Process.Pid, 0); err != nil {
			t.Fatalf("unrelated bystander process %d was killed: %v", bystander.Process.Pid, err)
		}
	})
}

// Startup cleanup (Resume) removes stale orphaned attempt directories (wrong container, crashed
// without exit, expired finished) and scrubs finished land tokens while preserving recent finished
// results and live running attempts.
func TestResumeCleansStaleOrphansButPreservesRecentFinished(t *testing.T) {
	t.Parallel()
	h := newProcHost(t, "https://github.com/acme/app", "exit 0")
	sha := strings.Repeat("a", 40)

	// 1. Legacy/wrong-container orphan (no metadata or wrong container): should be removed.
	legacyDir := filepath.Join(h.ioDir, "gate-old123")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wrongContDir := filepath.Join(h.ioDir, "gate-wrongcont")
	if err := os.MkdirAll(wrongContDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeAttemptMeta(filepath.Join(h.dir, attemptsDirName, "gate-wrongcont.json"), attemptMeta{
		Kind: attemptKindGate, CommandID: "wrongcont", Container: "ir-other-g0", Sha: sha,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Dead attempt without exit file: should be removed.
	deadDir := filepath.Join(h.ioDir, "verify-dead1")
	if err := os.MkdirAll(deadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deadDir, attemptPIDFile), []byte("999999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeAttemptMeta(filepath.Join(h.dir, attemptsDirName, "verify-dead1.json"), attemptMeta{
		Kind: attemptKindVerify, CommandID: "dead1", Container: attemptTestCont, Sha: sha,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Old completed attempt (mtime > AttemptOrphanTTL): should be removed.
	oldDoneDir := filepath.Join(h.ioDir, "gate-olddone")
	if err := os.MkdirAll(oldDoneDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldExit := filepath.Join(oldDoneDir, attemptExitFile)
	if err := os.WriteFile(oldExit, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(oldExit, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := writeAttemptMeta(filepath.Join(h.dir, attemptsDirName, "gate-olddone.json"), attemptMeta{
		Kind: attemptKindGate, CommandID: "olddone", Container: attemptTestCont, Sha: sha,
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Recent finished land attempt with leftover token: dir kept for redelivery, token scrubbed!
	recentLandDir := filepath.Join(h.ioDir, "land-"+attemptTestCmd1)
	if err := os.MkdirAll(recentLandDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recentLandDir, attemptExitFile), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recentLandDir, LandTokenName), []byte(`{"token":"igt_old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeAttemptMeta(filepath.Join(h.dir, attemptsDirName, "land-"+attemptTestCmd1+".json"), attemptMeta{
		Kind: attemptKindLand, CommandID: attemptTestCmd1, Container: attemptTestCont, Sha: sha,
	}); err != nil {
		t.Fatal(err)
	}

	if err := h.m.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	for _, gone := range []string{legacyDir, wrongContDir, deadDir, oldDoneDir} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("expected stale orphan %s to be pruned", gone)
		}
	}
	if _, err := os.Stat(filepath.Join(recentLandDir, attemptExitFile)); err != nil {
		t.Errorf("recent finished land attempt should be preserved for redelivery: %v", err)
	}
	if _, err := os.Stat(filepath.Join(recentLandDir, LandTokenName)); !os.IsNotExist(err) {
		t.Errorf("leftover land token on finished attempt should be scrubbed on Resume")
	}
}
