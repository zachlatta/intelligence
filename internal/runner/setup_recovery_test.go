package runner

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDeferredSetupRecoversFromTemporaryFailures(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"report", "start", "timeout"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			g := newRetryRig(t, nil)
			var failed atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (failure == "report" && strings.HasSuffix(r.URL.Path, "/setup-status") ||
					failure == "start" && strings.HasSuffix(r.URL.Path, "/setup-builds")) && !failed.Swap(true) {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				g.serve(w, r)
			}))
			t.Cleanup(srv.Close)
			g.cfg.Server = srv.URL
			g.restart(t)
			switch failure {
			case "report":
				lock, err := g.m.lockSetupBuild()
				if err != nil || lock == nil {
					t.Fatal("could not hold the local lock")
				}
				g.start(t)
				_ = lock.Close()
			case "start":
				g.start(t)
			case "timeout":
				g.srv.tryTime = 1
				if err := os.WriteFile(g.hold, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				g.start(t)
				if builds := g.srv.built(); len(builds) != 1 || builds[0].Result != SetupFailed ||
					!strings.Contains(builds[0].Error, stoppedAtLimit) || len(g.setups(t)) != 0 {
					t.Fatalf("expected an unrecorded timeout, got %+v", builds)
				}
				g.srv.mu.Lock()
				g.srv.tryTime = 60
				g.srv.mu.Unlock()
				if err := os.Remove(g.hold); err != nil {
					t.Fatal(err)
				}
			}
			if g.waiting() != 1 {
				t.Fatal("temporary failure stopped the retry")
			}
			g.advance(t)
			g.stopped(t)
			if builds := g.srv.built(); len(builds) == 0 || builds[len(builds)-1].Result != SetupSaved {
				t.Fatalf("no recovery: %+v", builds)
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.mints != 1 || g.heartbeats != 0 || len(g.gitRoots) != 2 {
				t.Fatal("retry extended a credential or did not get a new Git login")
			}
		})
	}
}

func TestDeferredSetupTransfersToLiveRequester(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"detached", "revoked"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			g := newRetryRig(t, nil)
			const revoked = "old-test-root"
			const current = "second-test-root"
			var booked atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				root := r.Header.Get(runTokenHeader)
				if root == revoked {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/setup-builds") && root == current {
					booked.Store(true)
				}
				g.serve(w, r)
			}))
			t.Cleanup(srv.Close)
			g.cfg.Server = srv.URL
			g.restart(t)
			g.room("no room")
			first, second := g.start(t), g.start(t)
			if g.waiting() != 1 {
				t.Fatal("expected one waiter for both requesting runs")
			}
			root := current
			g.m.get(second.run).root.Store(&root)
			if end == "detached" {
				g.m.detach(first.run)
			} else {
				old := revoked
				g.m.get(first.run).root.Store(&old)
			}
			g.room("")
			g.advance(t)
			g.stopped(t)
			if b := g.srv.built(); len(b) != 1 || b[0].Result != SetupSaved || b[0].Run != second.run || !booked.Load() {
				t.Fatalf("the second requester lost its retry: %+v", b)
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.mints != 2 || g.heartbeats != 0 || g.gitRoots[len(g.gitRoots)-1] != current {
				t.Fatal("the successor did not use its own current login")
			}
		})
	}
}
