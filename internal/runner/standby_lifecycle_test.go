package runner

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// The real manager owns the slot, bind directories, status poll, expiry
// ticker and teardown. Track the two resources normally held by Docker.
type standbyHost struct {
	Engine
	Network
	m                    *Manager
	mu                   sync.Mutex
	memory               resources.Sample
	containers, networks map[string]bool
	starts               int
	failStop             bool
}

func (h *standbyHost) Create(_ context.Context, id string, _ netfw.Policy) (netfw.Network, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.networks[id] = true
	return netfw.Network{}, nil
}

func (h *standbyHost) Run(_ context.Context, s ContainerSpec) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	id := s.Labels[standbyLabel]
	h.starts++
	h.containers[id] = true
	c := Config{IO: filepath.Join(h.m.standbyDir(id), "io"), RunID: id}
	c.report(Status{Phase: phaseStandby})
	return nil
}

func (h *standbyHost) Stop(context.Context, string, time.Duration) error {
	if h.failStop {
		return errors.New("stop failed")
	}
	return nil
}

func (h *standbyHost) RemoveRun(_ context.Context, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.containers, id)
	return nil
}

func (h *standbyHost) Remove(_ context.Context, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.networks, id)
	return nil
}

func (h *standbyHost) sample(time.Time) resources.Sample {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.memory
}

func newStandbyHost(t *testing.T) *standbyHost {
	t.Helper()
	h := &standbyHost{containers: map[string]bool{}, networks: map[string]bool{}, memory: resources.Sample{MemAvailable: 8 << 30}}
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	m, err := NewManager(HostConfig{Engine: h, Network: h, StateDir: t.TempDir(), Server: "https://example.com", Key: func() (string, error) { return "test", nil }, Client: client, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	h.m = m
	m.bots.sample = h.sample
	return h
}

func (h *standbyHost) ready(t *testing.T) *standby {
	t.Helper()
	synctest.Wait()
	h.m.bots.mu.Lock()
	defer h.m.bots.mu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.m.bots.slot
	if s == nil || s.expires.IsZero() || s.ctx.Err() != nil || len(h.containers) != 1 || len(h.networks) != 1 || !h.containers[s.id] || !h.networks[s.id] {
		t.Fatal("no exclusive ready standby")
	}
	if _, err := os.Stat(h.m.standbyDir(s.id)); err != nil {
		t.Fatal(err)
	}
	return s
}

func (h *standbyHost) empty(t *testing.T) {
	t.Helper()
	synctest.Wait()
	h.m.bots.mu.Lock()
	defer h.m.bots.mu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	dirs, err := filepath.Glob(h.m.standbyDir("*"))
	if err != nil || len(dirs) != 0 || h.m.bots.slot != nil || len(h.containers) != 0 || len(h.networks) != 0 {
		t.Fatalf("standby cleanup: directories %v, containers %v, networks %v, error %v", dirs, h.containers, h.networks, err)
	}
}

// Simulate a host restart after the turn network was created, before the
// standby directory moved. A cold fallback may already own that network.
func TestStandbyInterruptedNetworkSwitch(t *testing.T) {
	for _, mode := range []string{"interrupted", "cold fallback"} {
		t.Run(mode, func(t *testing.T) {
			h := newStandbyHost(t)
			m := h.m
			defer m.Close()
			ioDir := filepath.Join(m.standbyDir(otherTurn), "io")
			if err := os.MkdirAll(ioDir, 0700); err != nil {
				t.Fatal(err)
			}
			c := Config{IO: ioDir, RunID: otherTurn}
			c.report(Status{Phase: phaseStandby})
			h.containers[otherTurn], h.networks[otherTurn] = true, true
			dir, err := m.runDir(botTurnRun)
			if err != nil {
				t.Fatal(err)
			}
			d := Docker{Command: filepath.Join(t.TempDir(), "missing")}
			if err := m.bindStandby(t.Context(), d, otherTurn, CreateSpec{RunID: botTurnRun}, dir, "example"); err == nil || !h.networks[botTurnRun] {
				t.Fatalf("did not interrupt the network switch: %v", err)
			}
			cold := mode == "cold fallback"
			if cold {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}
			if h.containers[otherTurn] || h.networks[otherTurn] || h.networks[botTurnRun] != cold {
				t.Fatalf("after restart: containers %v, networks %v", h.containers, h.networks)
			}
		})
	}
}

func TestStandbyEviction(t *testing.T) {
	for _, mode := range []string{"expiry", "low memory", "pressure", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newStandbyHost(t)
				defer h.m.Close()
				h.m.offerStandby(standbyKey{image: "image"})
				time.Sleep(time.Second)
				s := h.ready(t)
				switch mode {
				case "shutdown":
					h.m.Close()
				case "expiry":
					time.Sleep(time.Until(s.expires) - time.Millisecond)
					if h.ready(t) != s {
						t.Fatal("changed standby before idle deadline")
					}
					time.Sleep(time.Millisecond)
				default:
					h.mu.Lock()
					if mode == "low memory" {
						h.memory.MemAvailable = 1 << 30
					} else {
						high := 2.0
						h.memory.PSIMemSome = &high
					}
					h.mu.Unlock()
					time.Sleep(time.Second)
				}
				h.empty(t)
			})
		})
	}
}

func TestStandbyAfterLongTurn(t *testing.T) {
	for _, mode := range []string{"saved", "discarded", "session lost", "stop failed", "tight", "busy", "already ready"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newStandbyHost(t)
				m := h.m
				defer m.Close()
				key := standbyKey{image: "image", memory: 1024, pdw: true}
				dir, err := m.runDir(sessTurn)
				if err != nil {
					t.Fatal(err)
				}
				r := &run{dir: dir, st: state{RunID: sessTurn, BotID: sessBot, Container: "example"}, spare: key}
				m.runs[sessTurn] = r
				writeSession(t, filepath.Join(dir, "work", "home", claudeFile), sessContent)
				m.offerStandby(key)
				time.Sleep(time.Second)
				first := h.ready(t)
				if mode != "already ready" {
					time.Sleep(standbyLife + time.Second)
					h.empty(t)
				}
				s := claudeSession()
				switch mode {
				case "tight":
					h.memory.MemAvailable = 1 << 30
				case "session lost":
					s.SessionID = sessID2
				case "busy":
					m.runs[sessTurn2] = &run{st: state{RunID: sessTurn2, BotID: sessBot2}}
				case "stop failed":
					h.failStop = true
				}
				if mode != "discarded" {
					if err := m.KeepBotSession(s); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := m.Remove(t.Context(), sessTurn, false); (err != nil) != h.failStop {
					t.Fatalf("remove: %v", err)
				}
				time.Sleep(time.Second)
				switch mode {
				case "saved":
					next := h.ready(t)
					if next == first || next.key != key || h.starts != 2 {
						t.Fatal("expected one matching replacement")
					}
					time.Sleep(standbyLife)
				case "already ready":
					if h.ready(t) != first || h.starts != 1 {
						t.Fatal("replaced a ready spare")
					}
					time.Sleep(standbyLife)
				}
				h.empty(t)
			})
		})
	}
}
