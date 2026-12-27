package runner

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Intercept one part of the host protocol, keeping the rig's real retry loop.
func (g *retryRig) intercept(t *testing.T, handle func(http.ResponseWriter, *http.Request) bool) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !handle(w, req) {
			g.serve(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	g.cfg.Server = srv.URL
	g.restart(t)
}

func TestSetupRetryCancelsRefreshAndHandsOff(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"detach", "remove"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			g := newRetryRig(t, nil)
			var ended atomic.Bool
			var nextRoot string
			booking := make(chan struct{}, 1)
			g.intercept(t, func(w http.ResponseWriter, req *http.Request) bool {
				p := req.URL.Path
				if !ended.Load() || !(strings.HasSuffix(p, "/git-credential") ||
					strings.HasSuffix(p, "/setup-status") || strings.HasSuffix(p, "/setup-builds")) {
					return false
				}
				if req.Header.Get(runTokenHeader) != nextRoot {
					t.Error("used a departed requester's credential after cancellation")
					w.WriteHeader(http.StatusForbidden)
					return true
				}
				if strings.HasSuffix(p, "/setup-builds") {
					booking <- struct{}{}
				}
				return false
			})
			g.room("no room")
			first, second := g.start(t), g.start(t)
			nextRoot = g.m.get(second.run).currentRoot()
			if nextRoot == "" || nextRoot == g.m.get(first.run).currentRoot() {
				t.Fatal("expected distinct run credentials")
			}
			g.gh.write(t, "README.md", "a new default branch commit\n")
			head := g.gh.push(t, "move the default branch")
			fetching, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			g.gh.set(copyLogin, func() {
				close(fetching)
				<-release
			})
			g.room("")
			g.advance(t)
			select {
			case <-fetching:
			case <-time.After(10 * time.Second):
				t.Fatal("retry never entered git fetch")
			}
			// The first fetch owns the store lock. Only cancelling it lets a
			// successor refresh and book before the blocked Git server replies.
			const nextLogin = "second-test-login"
			g.gh.set(nextLogin, nil)
			g.srv.mu.Lock()
			g.srv.login = nextLogin
			g.srv.mu.Unlock()
			ended.Store(true)
			if end == "detach" {
				g.m.detach(first.run)
			} else if _, err := g.m.Remove(t.Context(), first.run, false); err != nil {
				t.Fatal(err)
			}
			select {
			case <-booking:
			case <-time.After(5 * time.Second):
				t.Fatal("the departed run's blocked fetch held up the next requester")
			}
			g.stopped(t)
			if b := g.srv.built(); len(b) != 1 || b[0].Run != second.run || b[0].Commit != head || b[0].Result != SetupSaved {
				t.Fatal("the live requester did not save the refreshed setup")
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.mints != 2 || g.heartbeats != 0 || len(g.gitRoots) != 4 || g.gitRoots[3] != nextRoot {
				t.Fatal("handoff extended credentials or failed to get the successor's own login")
			}
		})
	}
}

func TestSetupRetryCancelsRunRequests(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"git-credential", "setup-status", "setup-builds"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			g := newRetryRig(t, nil)
			inFlight, canceled := make(chan struct{}), make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			var armed atomic.Bool
			g.intercept(t, func(w http.ResponseWriter, req *http.Request) bool {
				if !strings.HasSuffix(req.URL.Path, "/"+path) || !armed.Swap(false) {
					return false
				}
				// Read the body so the server can observe the client disconnect.
				_, _ = io.Copy(io.Discard, req.Body)
				close(inFlight)
				select {
				case <-req.Context().Done():
					close(canceled)
				case <-release:
					w.WriteHeader(http.StatusForbidden)
				}
				return true
			})
			g.room("no room")
			s := g.start(t)
			if path == "setup-status" {
				lock, err := g.m.lockSetupBuild()
				if err != nil || lock == nil {
					t.Fatal("could not hold the local build lock")
				}
				defer func() { _ = lock.Close() }()
			}
			armed.Store(true)
			g.advance(t)
			select {
			case <-inFlight:
			case <-time.After(10 * time.Second):
				t.Fatal("no authenticated retry request")
			}
			g.m.detach(s.run)
			select {
			case <-canceled:
			case <-time.After(5 * time.Second):
				t.Fatal("the authenticated request outlived its run")
			}
			g.stopped(t)
			if asks, statuses := g.requests(); asks != 1 || statuses != "" {
				t.Fatal("detached requester made another authenticated request")
			}
		})
	}
}

func TestSetupWaitPrunesDetachedRequesters(t *testing.T) {
	t.Parallel()
	g := newRetryRig(t, nil)
	g.room("no room")
	first := g.start(t)
	owner := g.m.get(first.run)
	for i := 0; i < 3; i++ {
		other := g.start(t)
		g.m.detach(other.run)
		g.advance(t)
		waitFor(t, "another refusal", func() bool { n, _ := g.requests(); return n == 3+2*i })
		g.m.mu.Lock()
		pending := g.m.setupWaits[owner.copy.id]
		onlyOwner := len(pending) == 1 && pending[0] == owner
		g.m.mu.Unlock()
		if !onlyOwner {
			t.Fatal("waiter retained a detached requester behind the live owner")
		}
	}
	g.room("")
	g.advance(t)
	g.stopped(t)
	if b := g.srv.built(); len(b) != 1 || b[0].Run != first.run || b[0].Result != SetupSaved {
		t.Fatal("lost the original requester")
	}
}

func TestSetupRetryRefusedCredential(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/git-credential", http.StatusUnauthorized},
		{"/setup-status", http.StatusForbidden},
		{"/setup-builds", http.StatusUnauthorized},
	} {
		for _, rotate := range []bool{true, false} {
			name := map[bool]string{true: "renewed", false: "revoked"}[rotate]
			t.Run(name+tc.path, func(t *testing.T) {
				t.Parallel()
				g := newRetryRig(t, nil)
				var armed, refused, retried atomic.Bool
				var requester *run
				const replacement = "irt_synthetic_replacement"
				g.intercept(t, func(w http.ResponseWriter, req *http.Request) bool {
					if !armed.Load() || !strings.HasSuffix(req.URL.Path, tc.path) {
						return false
					}
					root := req.Header.Get(runTokenHeader)
					if refused.Swap(true) {
						if !rotate || root != replacement {
							t.Error("retried with a refused credential")
						}
						retried.Store(true)
						return false
					}
					if root == "" || root != requester.currentRoot() {
						t.Error("the retry did not send the original root")
					}
					if rotate {
						// Renewal publishes its replacement while the old request is in flight.
						requester.mu.Lock()
						requester.setRoot(rootCredential{Token: replacement, HardExpiresAt: requester.st.RootExpires})
						requester.mu.Unlock()
					}
					w.WriteHeader(tc.status)
					return true
				})
				g.room("no room")
				s := g.start(t)
				requester = g.m.get(s.run)
				armed.Store(true)
				g.room("")
				if tc.path == "/setup-status" {
					lock, err := g.m.lockSetupBuild()
					if err != nil || lock == nil {
						t.Fatal("could not take the build lock")
					}
					defer func() { _ = lock.Close() }()
				}
				g.advance(t)
				if rotate {
					g.advance(t)
					if tc.path == "/setup-status" {
						waitFor(t, "renewed status report", retried.Load)
						g.m.detach(s.run)
					}
				}
				g.stopped(t)
				if !refused.Load() || retried.Load() != rotate {
					t.Fatal("did not distinguish rotation from revocation")
				}
				builds := g.srv.built()
				if rotate && tc.path != "/setup-status" {
					if len(builds) != 1 || builds[0].Result != SetupSaved {
						t.Fatal("the renewed requester did not save the setup")
					}
				} else if len(builds) != 0 {
					t.Fatal("started a build without authorization or the local lock")
				}
				g.mu.Lock()
				defer g.mu.Unlock()
				if g.mints != 1 || g.heartbeats != 0 {
					t.Fatal("retry extended the run credential")
				}
			})
		}
	}
}

func TestFreshSetupRetriesStatusOnly(t *testing.T) {
	t.Parallel()
	for _, initial := range []bool{false, true} {
		t.Run(map[bool]string{false: "waiting", true: "starting"}[initial], func(t *testing.T) {
			t.Parallel()
			g := newRetryRig(t, nil)
			var failed atomic.Bool
			g.intercept(t, func(w http.ResponseWriter, req *http.Request) bool {
				if strings.HasSuffix(req.URL.Path, "/setup-status") && !failed.Swap(true) {
					w.WriteHeader(http.StatusServiceUnavailable)
					return true
				}
				return false
			})
			if !initial {
				g.room("no room")
				g.start(t)
				g.room("")
			}
			g.start(t) // another requester saves the setup
			if initial {
				g.start(t) // a fresh copy on the initial start
			} else {
				g.advance(t)
			}
			g.advance(t)
			g.stopped(t)
			want := 2
			if initial {
				want = 1
			}
			if n, statuses := g.requests(); !failed.Load() || n != want || statuses != "fresh" {
				t.Fatalf("expected a successful fresh report without a new build, got %d asks and %q", n, statuses)
			}
		})
	}
}

func TestSetupPublicationFailureAfterFinish(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"place", "store lock", "rotated", "revoked"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			g := newRetryRig(t, nil)
			name := "read.lock"
			if failure == "store lock" {
				name = "fill.lock"
			}
			lock := filepath.Join(g.m.saved.dir, name)
			var finished atomic.Bool
			var reports atomic.Int32
			g.intercept(t, func(w http.ResponseWriter, req *http.Request) bool {
				switch p := req.URL.Path; {
				case strings.HasSuffix(p, "/finish") && !finished.Swap(true):
					// Make opening the lock fail immediately, after staging and
					// before the accepted finish reaches the host.
					if err := os.Rename(lock, lock+".original"); err != nil {
						t.Error(err)
					}
					if err := os.Mkdir(lock, 0o700); err != nil {
						t.Error(err)
					}
				case strings.HasSuffix(p, "/setup-status"):
					r := g.m.get(copyRun(0))
					if req.Header.Get(runTokenHeader) != r.currentRoot() {
						t.Error("status used a stale credential")
					}
					if reports.Add(1) == 1 {
						switch failure {
						case "store lock":
							w.WriteHeader(http.StatusServiceUnavailable)
							return true
						case "rotated":
							r.mu.Lock()
							r.setRoot(rootCredential{Token: "irt_synthetic_replacement", HardExpiresAt: r.st.RootExpires})
							r.mu.Unlock()
							w.WriteHeader(http.StatusUnauthorized)
							return true
						case "revoked":
							w.WriteHeader(http.StatusForbidden)
							return true
						}
					}
				}
				return false
			})
			g.start(t)
			if b := g.srv.built(); len(b) != 1 || b[0].Result != SetupSaved || len(g.setups(t)) != 0 {
				t.Fatal("expected an accepted finish with no local setup")
			}
			if failure == "revoked" {
				if reports.Load() != 1 || g.waiting() != 0 {
					t.Fatal("definitive refusal did not stop the retry")
				}
				return
			}
			if _, statuses := g.requests(); statuses != "publish" || g.waiting() != 1 {
				t.Fatalf("expected a publication failure while waiting, got %q and %d waits", statuses, g.waiting())
			}
			if err := os.Rename(lock, lock+".blocked"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(lock+".original", lock); err != nil {
				t.Fatal(err)
			}
			g.advance(t)
			g.stopped(t)
			if b := g.srv.built(); len(b) != 2 || b[1].Result != SetupSaved || len(g.setups(t)) != 1 {
				t.Fatal("the next attempt did not publish the setup")
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.mints != 1 || g.heartbeats != 0 {
				t.Fatal("reporting or retrying extended the run's credential")
			}
		})
	}
}

func TestYieldAtFinishWithStoreBusy(t *testing.T) {
	t.Parallel()
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "saved", true: "unmade"}[failed], func(t *testing.T) {
			t.Parallel()
			g := newRetryRig(t, nil)
			ready := g.hold + "-ready"
			if failed {
				g.gh.write(t, "check.sh", "test \"$(git rev-parse --abbrev-ref HEAD)\" != "+setupBuildBranch+" || test -f "+ready+"\n")
				g.gh.push(t, "check for a prerequisite")
			}
			g.yieldFinish = true
			held := make(chan *os.File, 1)
			var first atomic.Bool
			g.intercept(t, func(w http.ResponseWriter, req *http.Request) bool {
				if strings.HasSuffix(req.URL.Path, "/finish") && !first.Swap(true) {
					lock, err := g.m.saved.lockFill(req.Context())
					if err != nil {
						t.Error(err)
					}
					held <- lock
				}
				return false
			})
			g.start(t)
			select {
			case lock := <-held:
				if lock == nil {
					t.Fatal("could not hold the store lock through yield")
				}
				_ = lock.Close()
			case <-time.After(time.Second):
				t.Fatal("the build never finished")
			}
			if copies := g.setups(t); len(copies) != 0 {
				t.Error("the yielded build published a local result")
			}
			if err := os.WriteFile(ready, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			g.advance(t)
			g.stopped(t)
			builds := g.srv.built()
			if len(builds) != 2 || builds[0].Result != SetupYielded {
				t.Fatal("a yielded build suppressed the next attempt")
			}
			if builds[1].Result != SetupSaved {
				t.Fatalf("unexpected result after yield: %s", builds[1].Result)
			}
		})
	}
}
