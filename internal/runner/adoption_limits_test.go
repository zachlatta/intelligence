package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type recoveringEngine struct {
	*serviceEngine
	fail    atomic.Bool
	updated chan EnvResources
}

func (e *recoveringEngine) UpdateLimits(ctx context.Context, _ string, cpus float64, memory int) error {
	if e.fail.Swap(false) {
		return errors.New("engine temporarily unavailable")
	}
	select {
	case e.updated <- EnvResources{CPUs: cpus, MemoryMB: memory}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestResumeRetriesBookedLimitsWhileAdopted(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"lookup", "update"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			rig, eng := newServiceRig(t)
			want := EnvResources{CPUs: 3, MemoryMB: 8192}
			rig.srv.booked = want
			repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nresources: {cpus: 3, memoryMB: 8192}\n"})
			stopBeforeResize(t, rig.m, envSpec(repo, 0))
			e := &recoveringEngine{serviceEngine: eng, updated: make(chan EnvResources, 1)}
			e.fail.Store(failure == "update")
			var unavailable atomic.Bool
			unavailable.Store(failure == "lookup")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if unavailable.Swap(false) {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				rig.srv.handler(w, r)
			}))
			t.Cleanup(srv.Close)
			rig.cfg.Engine, rig.cfg.Server = e, srv.URL
			rig.restart(t)
			if err := rig.m.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}
			r := rig.m.get(startRun)
			if r == nil || r.sock == nil || r.done == nil || len(rig.m.Runs()) != 1 {
				t.Fatal("the running container lost its socket or renewal loop")
			}
			select {
			case got := <-e.updated:
				if got != want {
					t.Fatalf("reconciled to %+v", got)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("no retry after temporary failure")
			}
			rig.m.Close()
			if r.env.cpus != want.CPUs || len(eng.ran) != 1 {
				t.Fatal("adoption did not retain the raised CPU count on the surviving container")
			}
		})
	}
}

func TestResumeRefusedDuringLimitRetry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		renew  bool
	}{
		{"renewed", http.StatusUnauthorized, true},
		{"renewed forbidden", http.StatusForbidden, true},
		{"revoked unauthorized", http.StatusUnauthorized, false},
		{"revoked", http.StatusForbidden, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig, eng := newServiceRig(t)
			want := EnvResources{CPUs: 3, MemoryMB: 8192}
			rig.srv.booked = want
			repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nresources: {cpus: 3, memoryMB: 8192}\n"})
			stopBeforeResize(t, rig.m, envSpec(repo, 0))
			e := &recoveringEngine{serviceEngine: eng, updated: make(chan EnvResources, 1)}
			const replacement = "irt_synthetic_renewal"
			var lookups atomic.Int32
			inFlight := make(chan string, 1)
			refuse := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch p := req.URL.Path; {
				case strings.HasSuffix(p, "/environment/pinned"):
					root := req.Header.Get(runTokenHeader)
					switch lookups.Add(1) {
					case 1:
						w.WriteHeader(http.StatusServiceUnavailable) // retry after adoption
						return
					case 2:
						inFlight <- root
						select {
						case <-refuse:
							w.WriteHeader(tc.status)
						case <-req.Context().Done():
						}
						return
					}
					if !tc.renew || root != replacement {
						t.Error("retried with a refused credential")
						w.WriteHeader(tc.status)
						return
					}
				case strings.HasSuffix(p, "/heartbeat"):
					w.WriteHeader(http.StatusOK)
					return
				case strings.HasSuffix(p, "/credentials"):
					_ = json.NewEncoder(w).Encode(map[string]any{"token": replacement, "hard_expires_at": time.Now().Add(72 * time.Hour)})
					return
				}
				rig.srv.handler(w, req)
			}))
			t.Cleanup(srv.Close)
			rig.cfg.Engine, rig.cfg.Server = e, srv.URL
			rig.cfg.RenewBefore = 48 * time.Hour
			rig.restart(t)
			if err := rig.m.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}
			r := rig.m.get(startRun)
			if r == nil || r.sock == nil || r.done == nil {
				t.Fatal("run was not adopted")
			}
			select {
			case root := <-inFlight:
				if root == "" || root != r.currentRoot() || root == replacement {
					t.Fatal("lookup did not use the original credential")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("no background lookup")
			}
			if tc.renew {
				if err := rig.m.renew(t.Context(), r); err != nil {
					t.Fatal(err)
				}
				if r.currentRoot() != replacement {
					t.Fatal("renewal did not rotate the credential")
				}
			}
			close(refuse)
			select {
			case <-r.done:
				if tc.renew {
					t.Fatal("refusal of the old credential detached the renewed run")
				}
				rig.m.bgDone.Wait() // detach finishes closing the socket after renewal stops
				if len(rig.m.Runs()) != 0 || lookups.Load() != 2 || len(e.updated) != 0 {
					t.Fatal("revoked run stayed active or retried its limits")
				}
				if err := r.sock.l.(*net.UnixListener).SetDeadline(time.Time{}); !errors.Is(err, net.ErrClosed) {
					t.Fatalf("revoked run's socket was not closed: %v", err)
				}
			case got := <-e.updated:
				rig.m.bgDone.Wait()
				if !tc.renew || got != want || rig.m.get(startRun) != r || len(eng.ran) != 1 || r.env.cpus != want.CPUs {
					t.Fatalf("unexpected reconciliation after refusal: %+v", got)
				}
				if err := r.sock.l.(*net.UnixListener).SetDeadline(time.Time{}); err != nil {
					t.Fatalf("renewed run lost its socket: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("refusal neither detached the run nor reconciled its limits")
			}
		})
	}
}
