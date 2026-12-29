package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// checksEngine is procEngine with the services of a repair run's checks.
type checksEngine struct {
	*procEngine
	mu  sync.Mutex
	log []string // "run" for each service started, "remove" for each time some were there to remove
}

func (e *checksEngine) Exec(ctx context.Context, container, user, dir string, argv []string) (ExecResult, error) {
	if strings.HasPrefix(container, attemptTestCont+"-") {
		return ExecResult{}, nil // the service's ready command
	}
	return e.procEngine.Exec(ctx, container, user, dir, argv)
}

func (e *checksEngine) PullPublic(context.Context, string) error                { return nil }
func (e *checksEngine) HasImage(context.Context, string) bool                   { return true }
func (e *checksEngine) RemoveUnusedImage(context.Context, string) (bool, error) { return false, nil }

func (e *checksEngine) RunService(_ context.Context, s ServiceSpec) error {
	e.mu.Lock()
	e.log = append(e.log, "run")
	e.mu.Unlock()
	e.startEngine.mu.Lock()
	defer e.startEngine.mu.Unlock()
	e.running[s.Name()] = true
	return nil
}

func (e *checksEngine) RemoveServices(context.Context, string, int) error {
	e.startEngine.mu.Lock()
	n := len(e.running)
	for name := range e.running {
		if strings.HasPrefix(name, attemptTestCont+"-") {
			delete(e.running, name)
		}
	}
	gone := len(e.running) < n
	e.startEngine.mu.Unlock()
	if gone {
		e.mu.Lock()
		e.log = append(e.log, "remove")
		e.mu.Unlock()
	}
	return nil
}

func (e *checksEngine) events() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.log)
}

func (e *checksEngine) up() bool {
	e.startEngine.mu.Lock()
	defer e.startEngine.mu.Unlock()
	return e.running[attemptTestCont+"-postgres"]
}

// repairHost is the host of a repair run (started without its environment), whose every commit passed a
// try. What it runs in the container logs a line to execs, then waits for release.
type repairHost struct {
	*procHost
	eng            *checksEngine
	started, execs string
	release        string
	mu             sync.Mutex
	booked, freed  int
	tokensMinted   int
	refuseTried    bool
}

var checksSha = strings.Repeat("a", 40)

func newRepairHost(t *testing.T) *repairHost {
	t.Helper()
	tmp := t.TempDir()
	h := &repairHost{started: filepath.Join(tmp, "started"), execs: filepath.Join(tmp, "execs"), release: filepath.Join(tmp, "release")}
	h.procHost = newProcHost(t, "https://github.com/acme/app", fmt.Sprintf(`set -eu
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--out" ]; then out="$a"; fi
  prev="$a"
done
echo "$2" >> %q
case "${INTELLIGENCE_CHECK_ENVIRONMENT:-}" in *postgres*) ;; *) echo "no environment"; exit 9;; esac
touch %q
while [ ! -f %q ]; do sleep 0.05 2>/dev/null || sleep 1; done
sha=%s
printf '{"head":"%%s","checks":[{"name":"test","run":"make test","required":true,"result":"pass","exitCode":0}]}\n' "$sha" > "$out/result.json"
printf '{"outcome":"conflict","sha":"%%s","protocol":%d,"attempts":1}\n' "$sha" > "$out/land.json"
printf '{"outcome":"verified","sha":"%%s"}\n' "$sha" > "$out/verify.json"
`, h.execs, h.started, h.release, checksSha, LandProtocol))
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		out := map[string]any{}
		switch p := r.URL.Path; {
		case strings.HasSuffix(p, "/environment/checks"):
			h.booked++
			out["source"] = "version: 1\n" + tryService
		case strings.HasSuffix(p, "/environment/checks/finish"):
			h.freed++
		case strings.HasSuffix(p, "/environment/tries/passed") && h.refuseTried:
			w.WriteHeader(http.StatusForbidden)
			out["message"] = "not now"
		case strings.HasSuffix(p, "/gateway-tokens"):
			h.tokensMinted++
			out["token"], out["expires_at"] = "igt_testlandtoken_0123456789abcdef", time.Now().Add(time.Hour)
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(hs.Close)
	b, err := json.Marshal(state{RunID: attemptTestRun, Container: attemptTestCont, Generation: 1, Repo: "https://github.com/acme/app",
		Branch: "wf-1", Root: "irt_test", Environment: &PinnedEnvironment{Without: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, "run.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	h.eng = &checksEngine{procEngine: h.procHost.eng}
	h.eng.baseFile = EnvironmentFingerprint("version: 1\n" + tryService) // the one that passed the try
	h.cfg.Server, h.cfg.Engine = hs.URL, h.eng
	h.resume()
	h.mu.Lock()
	h.freed = 0 // a host client that starts gives back what it does not know to be in use
	h.mu.Unlock()
	return h
}

func (h *repairHost) resume() {
	h.t.Helper()
	h.restart()
	if err := h.m.Resume(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
}

// runChecks runs one of the commands that run checks on m, as the server sends it.
func runChecks(ctx context.Context, m *Manager, kind, cmd string) error {
	switch kind {
	case attemptKindGate:
		g, err := m.Gate(ctx, attemptTestRun, cmd, checksSha, nil, nil)
		if err == nil && !g.Passed() {
			err = fmt.Errorf("%+v", g)
		}
		return err
	case attemptKindVerify:
		v, err := m.Verify(ctx, attemptTestRun, cmd, checksSha, "")
		if err == nil && v.Outcome != VerifyVerified {
			err = fmt.Errorf("%+v", v)
		}
		return err
	}
	gen := 1
	l, err := m.Land(ctx, LandRequest{RunID: attemptTestRun, RequestID: 7, CommandID: cmd, Sha: checksSha, Generation: &gen})
	if err == nil && l.Outcome != LandConflict {
		err = fmt.Errorf("%+v", l)
	}
	return err
}

func (h *repairHost) begin(ctx context.Context, kind, cmd string) <-chan error {
	done := make(chan error, 1)
	m := h.m
	go func() { done <- runChecks(ctx, m, kind, cmd) }()
	return done
}

func (h *repairHost) letGo() {
	h.t.Helper()
	if err := os.WriteFile(h.release, nil, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// eventually waits for what the host does on its own.
func (h *repairHost) eventually(what string, ok func() bool) {
	h.t.Helper()
	for until := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			h.t.Fatalf("%s: not in 10 s (services %v)", what, h.eng.events())
		}
	}
}

// freedAll says whether the services' booking was given back.
func (h *repairHost) freedAll() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.booked > 0 && h.freed > 0
}

// startAndStop begins kind's command cmd, and stops the host client once it runs in the container.
func (h *repairHost) startAndStop(kind, cmd string) {
	h.t.Helper()
	ctx, cancel := context.WithCancel(h.t.Context())
	defer cancel()
	done := h.begin(ctx, kind, cmd)
	waitForFile(h.t, h.started, 10*time.Second)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		h.t.Fatalf("the stopped host's %s: %v", kind, err)
	}
	h.m.Close()
	if !h.eng.up() {
		h.t.Fatalf("the services went with the host client: %v", h.eng.events())
	}
}

// The checks of a repair run go on in the container while the host client restarts, and so do their
// services: the next host client waits for the same checks beside them, and removes them, once, when the
// checks are over.
func TestARepairRunsChecksKeepTheirServicesOverARestart(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{attemptKindGate, attemptKindLand, attemptKindVerify} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			h := newRepairHost(t)
			h.startAndStop(kind, attemptTestCmd1)
			h.resume()
			done := h.begin(t.Context(), kind, attemptTestCmd1)
			select {
			case err := <-done:
				t.Fatalf("the rejoined %s ended: %v", kind, err)
			case <-time.After(400 * time.Millisecond): // more than one look at whether it is alive
			}
			if !h.eng.up() || h.freedAll() {
				t.Fatalf("the services went while the checks ran: %v", h.eng.events())
			}
			h.letGo()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := h.eng.events(); !slices.Equal(got, []string{"run", "remove"}) || !h.freedAll() {
				t.Errorf("services %v, booking given back: %v", got, h.freedAll())
			}
			if n := countLines(t, h.execs); n != 1 {
				t.Errorf("the checks ran %d times", n)
			}
		})
	}
}

// Nobody has to ask for the result again: the services of checks that end go all the same, also when
// they ended while no host client ran.
func TestARepairRunsServicesGoWithoutARedelivery(t *testing.T) {
	t.Parallel()
	for _, down := range []bool{false, true} {
		t.Run(fmt.Sprintf("ended while down %v", down), func(t *testing.T) {
			t.Parallel()
			h := newRepairHost(t)
			h.startAndStop(attemptKindGate, attemptTestCmd1)
			if down {
				h.letGo()
				waitForFile(t, filepath.Join(h.ioDir, "gate-"+attemptTestCmd1, attemptExitFile), 10*time.Second)
			}
			h.resume()
			h.letGo()
			h.eventually("the services go", func() bool { return !h.eng.up() && h.freedAll() })
			// The result is still there for the command, which starts nothing.
			if err := runChecks(t.Context(), h.m, attemptKindGate, attemptTestCmd1); err != nil {
				t.Error(err)
			}
			if got := h.eng.events(); !slices.Equal(got, []string{"run", "remove"}) {
				t.Errorf("services %v", got)
			}
		})
	}
}

// Checks of another kind wait for the services of those a restart left running, rather than take them
// away, and a newer command of the same kind ends the old checks and has services of its own.
func TestARepairRunsNextChecksWaitForTheServicesOfTheLast(t *testing.T) {
	t.Parallel()
	for _, next := range []string{attemptKindVerify, attemptKindGate} {
		t.Run(next, func(t *testing.T) {
			t.Parallel()
			h := newRepairHost(t)
			h.startAndStop(attemptKindGate, attemptTestCmd1)
			h.resume()
			done := h.begin(t.Context(), next, attemptTestCmd2)
			if next == attemptKindVerify {
				select {
				case err := <-done:
					t.Fatalf("it did not wait: %v", err)
				case <-time.After(300 * time.Millisecond):
				}
				if got := h.eng.events(); !slices.Equal(got, []string{"run"}) {
					t.Fatalf("services %v while the gate's checks ran", got)
				}
			} else {
				h.eventually("the new gate's checks run", func() bool { return countLines(t, h.execs) == 2 })
			}
			h.letGo()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := h.eng.events(); !slices.Equal(got, []string{"run", "remove", "run", "remove"}) {
				t.Errorf("services %v", got)
			}
		})
	}
}

// A land whose commit's try the server refuses to answer for leaves nothing: no token was ever made, no
// directory is in the container's io, and no service started.
func TestALandRefusedForItsTryLeavesNoToken(t *testing.T) {
	t.Parallel()
	h := newRepairHost(t)
	h.refuseTried = true
	gen := 1
	l, err := h.m.Land(t.Context(), LandRequest{RunID: attemptTestRun, RequestID: 7, CommandID: attemptTestCmd1, Sha: checksSha, Generation: &gen})
	if err != nil || l.Outcome != LandNotRun || !strings.Contains(l.Detail, "environment try") {
		t.Fatalf("%+v (%v)", l, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.tokensMinted != 0 || exists(filepath.Join(h.ioDir, "land-"+attemptTestCmd1)) || exists(h.execs) || len(h.eng.events()) != 0 {
		t.Errorf("%d tokens made, services %v", h.tokensMinted, h.eng.events())
	}
}
