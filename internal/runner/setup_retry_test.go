package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Release each wait explicitly. Keep the ordinary repository, runner, setup store and
// host lifecycle, and record every request capable of changing a credential's lifetime.
type retryRig struct {
	*setupRig
	tick chan time.Time

	mu          sync.Mutex
	asks        int
	statuses    []string
	gitRoots    []string
	mints       int
	heartbeats  int
	deny        bool
	yieldFinish bool
}

func newRetryRig(t *testing.T, files map[string]string) *retryRig {
	t.Helper()
	g := &retryRig{setupRig: newSetupRig(t, files), tick: make(chan time.Time)}
	srv := httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(srv.Close)
	g.cfg.Server = srv.URL
	g.cfg.SetupRetryAfter = func() <-chan time.Time { return g.tick }
	g.restart(t)
	return g
}

func (g *retryRig) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch p := r.URL.Path; {
	case strings.HasSuffix(p, "/credentials"):
		g.mints++
	case strings.HasSuffix(p, "/heartbeat"):
		g.heartbeats++
	case strings.HasSuffix(p, "/git-credential"):
		g.gitRoots = append(g.gitRoots, r.Header.Get(runTokenHeader))
		if g.deny {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	case strings.HasSuffix(p, "/environment/setup-builds"):
		g.asks++
	case strings.HasSuffix(p, "/environment/setup-status"):
		var in struct{ Status string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.statuses = append(g.statuses, in.Status)
		if g.deny || r.Header.Get(runTokenHeader) == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("{}"))
		return
	case strings.HasPrefix(p, "/api/v2/setup-builds/") && strings.HasSuffix(p, "/finish") && g.yieldFinish:
		// The last poll saw room, but the server took it before the finish arrived.
		g.yieldFinish = false
		g.srv.mu.Lock()
		g.srv.builds[len(g.srv.builds)-1].Result = SetupYielded
		g.srv.mu.Unlock()
	}
	g.srv.handler(w, r)
}

func (g *retryRig) requests() (int, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.asks, strings.Join(g.statuses, ",")
}

func (g *retryRig) room(why string) {
	g.srv.mu.Lock()
	defer g.srv.mu.Unlock()
	g.srv.noBuild = why
}

func (g *retryRig) advance(t *testing.T) {
	t.Helper()
	select {
	case g.tick <- time.Now():
	case <-time.After(time.Minute):
		t.Fatal("no waiting ask")
	}
}

func (g *retryRig) waiting() int {
	g.m.mu.Lock()
	defer g.m.mu.Unlock()
	return len(g.m.setupWaits)
}

// buildLock takes the host's build lock once what the run's start did with it is over.
func (g *retryRig) buildLock(t *testing.T) (lock *os.File) {
	t.Helper()
	waitFor(t, "free build lock", func() bool {
		var err error
		if lock, err = g.m.lockSetupBuild(); err != nil {
			t.Fatal(err)
		}
		return lock != nil
	})
	return lock
}

func (g *retryRig) stopped(t *testing.T) {
	t.Helper()
	waitFor(t, "retry to stop", func() bool { return g.waiting() == 0 })
	g.assertNoBuildLeft(t)
}

func TestSetupRetryUsesNewHeadAndCurrentLogin(t *testing.T) {
	t.Parallel()
	g := newRetryRig(t, nil)
	g.room("no room")
	s := g.start(t)
	r := g.m.get(s.run)
	if r.copy.login != "" || g.waiting() != 1 {
		t.Fatal("the wait retained a Git login or did not start")
	}
	lock, err := g.m.lockSetupBuild()
	if err != nil || lock == nil {
		t.Fatal("held the host's build lock while waiting")
	}
	_ = lock.Close()
	next := setupYAML + "env: {MODE: newer}\n"
	g.gh.write(t, EnvironmentFile, next)
	head := g.gh.push(t, "update setup")
	const login = "new-test-login"
	g.gh.set(login, nil)
	g.srv.mu.Lock()
	g.srv.login = login
	g.srv.mu.Unlock()
	root := "current-test-root"
	r.root.Store(&root)
	g.room("another is being made")
	g.advance(t)
	waitFor(t, "second refusal", func() bool { n, _ := g.requests(); return n == 2 })
	g.room("")
	g.advance(t)
	g.stopped(t)
	if builds := g.srv.built(); len(builds) != 1 || builds[0].Commit != head || builds[0].Source != next || builds[0].Result != SetupSaved {
		t.Fatalf("built %+v", builds)
	}
	if copies := g.setups(t); len(copies) != 1 || copies[0].Commit != head {
		t.Fatalf("saved the wrong commit: %+v", copies)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.mints != 1 || g.heartbeats != 0 || len(g.gitRoots) != 3 || g.gitRoots[1] != root || g.gitRoots[2] != root {
		t.Fatal("a retry renewed the run or reused an old login")
	}
}

func TestLocalBusyWaitsOncePerRepositoryAndStopsAtFreshCopy(t *testing.T) {
	t.Parallel()
	g := newRetryRig(t, nil)
	lock, err := g.m.lockSetupBuild()
	if err != nil || lock == nil {
		t.Fatal(err)
	}
	g.start(t)
	g.start(t)
	if n, statuses := g.requests(); n != 0 || !strings.Contains(statuses, "busy") || g.waiting() != 1 {
		t.Fatalf("local contention: %d asks, %s, %d waits", n, statuses, g.waiting())
	}
	g.advance(t)
	waitFor(t, "busy retry", func() bool { _, s := g.requests(); return strings.Count(s, "busy") >= 3 })
	_ = lock.Close()
	// A different start can make one during the wait.
	g.start(t)
	g.advance(t)
	g.stopped(t)
	if n, statuses := g.requests(); n != 1 || !strings.HasSuffix(statuses, "fresh") {
		t.Fatalf("fresh setup: %d asks, %s", n, statuses)
	}
	// A later container can start with a fresh copy after its old waiter was lost.
	g.start(t)
	if n, statuses := g.requests(); n != 1 || !strings.HasSuffix(statuses, "fresh,fresh") {
		t.Fatalf("starting with a fresh setup: %d asks, %s", n, statuses)
	}
}

func TestLocalSetupRetryAfterTheLockIsReleased(t *testing.T) {
	t.Parallel()
	g := newRetryRig(t, nil)
	lock, err := g.m.lockSetupBuild()
	if err != nil || lock == nil {
		t.Fatal(err)
	}
	g.start(t)
	g.srv.mu.Lock()
	g.srv.account++
	g.srv.mu.Unlock()
	other := g.start(t)
	_ = lock.Close()
	if g.waiting() != 2 {
		t.Fatal("two accounts with the same repository shared a wait")
	}
	g.m.detach(other.run)
	waitFor(t, "only the first account waiting", func() bool { return g.waiting() == 1 })
	g.advance(t)
	g.stopped(t)
	if b := g.srv.built(); len(b) != 1 || b[0].Result != SetupSaved || b[0].Run == other.run {
		t.Fatalf("after the lock was released: %+v", b)
	}
}

func TestSetupRetryHonorsAnUnmadeRecord(t *testing.T) {
	t.Parallel()
	g := newRetryRig(t, map[string]string{"check.sh": "test \"$(git rev-parse --abbrev-ref HEAD)\" != " + setupBuildBranch + "\n"})
	g.room("no room")
	g.start(t)
	g.room("")
	g.start(t) // the check in this start's build fails on the same commit
	g.advance(t)
	g.stopped(t)
	if n, statuses := g.requests(); n != 2 || !strings.HasSuffix(statuses, "unmade") {
		t.Fatalf("repeated a known failure: %d asks, %s", n, statuses)
	}
}

func TestSetupRetryAfterYield(t *testing.T) {
	t.Parallel()
	for _, race := range []bool{false, true} {
		t.Run(map[bool]string{false: "poll", true: "finish"}[race], func(t *testing.T) {
			t.Parallel()
			g := newRetryRig(t, nil)
			if race {
				g.yieldFinish = true
				g.start(t)
			} else {
				if err := os.WriteFile(g.hold, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				g.n++
				if _, err := g.begin(copyRun(0), 0); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "setup", func() bool {
					return exists(filepath.Join(g.m.setupBuildDir(), tryDirName, "io", envGoName(PhaseSetup)))
				})
				g.srv.mu.Lock()
				g.srv.over = true
				g.srv.mu.Unlock()
				g.settle()
				g.srv.mu.Lock()
				g.srv.over = false
				g.srv.mu.Unlock()
				if err := os.Remove(g.hold); err != nil {
					t.Fatal(err)
				}
			}
			if g.waiting() != 1 {
				t.Fatal("yield did not schedule another ask")
			}
			g.advance(t)
			g.stopped(t)
			b := g.srv.built()
			if len(b) != 2 || b[0].Result != SetupYielded || b[1].Result != SetupSaved {
				t.Fatalf("after yield: %+v", b)
			}
		})
	}
}

func TestSetupRetryStopsWithItsRunOrPermission(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"removed", "detached", "closed", "revoked"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			g := newRetryRig(t, nil)
			g.room("no room")
			s := g.start(t)
			if g.waiting() != 1 {
				t.Fatal("no wait")
			}
			g.room("")
			switch end {
			case "removed":
				if _, err := g.m.Remove(context.Background(), s.run, false); err != nil {
					t.Fatal(err)
				}
			case "detached":
				g.m.detach(s.run)
			case "closed":
				g.m.Close()
			case "revoked":
				g.mu.Lock()
				g.deny = true
				g.mu.Unlock()
				g.advance(t)
			}
			g.stopped(t)
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.asks != 1 || g.heartbeats != 0 || g.mints != 1 {
				t.Fatalf("after %s: %d asks, %d heartbeats, %d mints", end, g.asks, g.heartbeats, g.mints)
			}
		})
	}
}

func TestSetupRetryStopsOnPersistentFailure(t *testing.T) {
	t.Parallel()
	for _, invalid := range []bool{false, true} {
		t.Run(map[bool]string{false: "failed check", true: "invalid file"}[invalid], func(t *testing.T) {
			t.Parallel()
			g := newRetryRig(t, nil)
			g.room("no room")
			g.start(t)
			if invalid {
				g.gh.write(t, EnvironmentFile, "version: 2\n")
			} else {
				g.gh.write(t, "check.sh", "exit 1\n")
			}
			g.gh.push(t, "change default branch")
			g.room("")
			g.advance(t)
			g.stopped(t)
			if invalid {
				if n, status := g.requests(); n != 1 || !strings.Contains(status, "invalid") {
					t.Fatalf("invalid: %d asks, %s", n, status)
				}
			} else if saved := g.setups(t); len(saved) != 1 || saved[0].Unmade == "" {
				t.Fatal("the failure was not remembered")
			}
		})
	}
}
