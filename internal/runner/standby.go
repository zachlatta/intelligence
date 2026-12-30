package runner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

const (
	phaseStandby   = "standby"
	standbyLife    = 2 * time.Minute
	standbyBoot    = 30 * time.Second
	standbyLabel   = "intelligence.standby"
	standbyPrefix  = ".idle-"
	standbyReceipt = "standby"
	standbyBinding = "turn"
	envStandby     = "INTELLIGENCE_RUNNER_STANDBY"
)

// Only deployment settings. No turn, session, agent or bot data travels to
// the builder. Models are the fleet's extra Claude model definitions.
type standbyKey struct {
	image, models string
	cpus          float64
	memory, pids  int
	pdw           bool
	ttl           time.Duration
}

func (s CreateSpec) standbyKey() standbyKey {
	if !s.BotSession || s.BotID == "" || s.Generation != 0 || s.NoPaseo || s.Repo != "" || s.Base != "" {
		return standbyKey{}
	}
	k := standbyKey{image: s.Image, cpus: s.CPUs, memory: s.MemoryMB, pids: s.PidsLimit, ttl: s.TTL, pdw: slices.Contains(s.Routes, "pdw")}
	if len(s.ClaudeModels) > 0 {
		b, err := json.Marshal(s.ClaudeModels)
		if err != nil {
			return standbyKey{}
		}
		k.models = string(b)
	}
	return k
}

type botStandbys struct {
	mu     sync.Mutex
	slot   *standby
	sample func(time.Time) resources.Sample
}

// Give each sampler its own reader. Boot, claim and idle checks can overlap.
func (p *botStandbys) sampler() func(time.Time) resources.Sample {
	if p.sample != nil {
		return p.sample
	}
	return new(resources.Reader).Sample
}

type standby struct {
	id      string
	key     standbyKey
	ctx     context.Context
	cancel  context.CancelFunc
	expires time.Time
	taken   bool
}

func (p *botStandbys) reserve(ctx context.Context, key standbyKey) *standby {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.slot != nil || ctx.Err() != nil {
		return nil
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	id := fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	ctx, cancel := context.WithCancel(ctx)
	p.slot = &standby{id: id, key: key, ctx: ctx, cancel: cancel}
	return p.slot
}

func (p *botStandbys) publish(s *standby, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s.expires = now.Add(standbyLife)
}

// Ownership moves exactly once. A miss never waits for a boot in progress.
func (p *botStandbys) take(key standbyKey, now time.Time, room bool) *standby {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.slot
	if s == nil {
		return nil
	}
	if s.key != key || !room || s.ctx.Err() != nil {
		s.cancel()
		return nil
	}
	if s.expires.IsZero() {
		return nil
	}
	s.cancel()
	if !now.Before(s.expires) {
		return nil
	}
	s.taken = true
	return s
}

func (p *botStandbys) release(s *standby) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.slot == s {
		p.slot = nil
	}
}

func (p *botStandbys) claimed(s *standby) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return s.taken
}

func standbyRoom(sample resources.Sample) bool {
	return sample.MemAvailable >= 4<<30 && (sample.PSIMemSome == nil || *sample.PSIMemSome < 1)
}

func (m *Manager) standbyDir(id string) string {
	return filepath.Join(m.cfg.StateDir, standbyPrefix+id)
}
func standbyName(id string) string { return "ir-idle-" + id }

func (m *Manager) offerStandby(key standbyKey) {
	if key.image == "" {
		return
	}
	m.background(func(ctx context.Context) {
		sample := m.bots.sampler()
		if !standbyRoom(sample(time.Now())) {
			return
		}
		s := m.bots.reserve(ctx, key)
		if s == nil {
			return
		}
		defer func() {
			s.cancel()
			if m.bots.claimed(s) {
				return
			}
			if err := m.discardStandby(ctx, s.id); err != nil {
				m.cfg.Logf("runner: removing idle bot container: %v", err)
				return // keep the slot occupied until restart
			}
			m.bots.release(s)
		}()
		if err := m.buildStandby(s); err != nil {
			if s.ctx.Err() == nil {
				m.cfg.Logf("runner: preparing idle bot container: %v", err)
			}
			return
		}
		m.bots.publish(s, time.Now())
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case now := <-tick.C:
				if !now.Before(s.expires) || !standbyRoom(sample(now)) {
					return
				}
			}
		}
	})
}

func (m *Manager) buildStandby(s *standby) error {
	// Let an in-flight Docker create return before cleanup. Killing its CLI
	// could let the daemon finish creating a container after we removed it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), standbyBoot)
	defer cancel()
	dir := m.standbyDir(s.id)
	ioDir := filepath.Join(dir, "io")
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	for _, d := range []string{ioDir, filepath.Join(dir, "work")} {
		if err := os.Mkdir(d, 0700); err != nil {
			return err
		}
	}
	k := s.key
	if k.models != "" {
		if err := os.WriteFile(filepath.Join(ioDir, ClaudeModelsName), []byte(k.models), 0600); err != nil {
			return err
		}
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if _, err := m.cfg.Network.Create(ctx, s.id, netfw.Policy{}); err != nil {
		return err
	}
	r := &run{dir: dir, st: state{RunID: s.id, Container: standbyName(s.id), Branch: "idle", Image: k.image}}
	env := m.runnerEnv(r.st)
	env[envStandby] = "on"
	env[EnvAgentSock] = filepath.Join(IODir, AgentSockName)
	if k.pdw {
		env[EnvPDW] = "on"
	}
	ttl := k.ttl
	if ttl <= 0 {
		ttl = 48 * time.Hour
	}
	cs, err := m.containerSpec(r, env, standbyLife+standbyBoot+ttl, k.cpus, k.memory, k.pids)
	if err != nil {
		return err
	}
	cs.Labels[standbyLabel] = s.id
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if err := m.cfg.Engine.Run(ctx, cs); err != nil {
		return err
	}
	sample := m.bots.sampler()
	pressure := time.NewTicker(time.Second)
	defer pressure.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case now := <-pressure.C:
			if !standbyRoom(sample(now)) {
				return errors.New("insufficient memory for idle container")
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
			st, err := ReadStatus(ioDir)
			if err == nil && st.Phase == phaseStandby && st.RunID == s.id {
				return nil
			}
			if st.Phase == PhaseFailed || st.Phase == PhaseReady {
				return errors.New("idle daemon failed to start")
			}
		}
	}
}

// Docker labels are immutable. A host-only receipt moves with the bind
// mounts so the ordinary removal and retry paths can find the physical
// container even after losing run.json or restarting the host client.
func readStandby(dir string) (owner, physical string, err error) {
	data, err := os.ReadFile(filepath.Join(dir, standbyReceipt))
	if errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	owner, physical, ok := strings.Cut(string(data), " ")
	if !ok || !runIDRE.MatchString(owner) || !runIDRE.MatchString(physical) || physical == owner {
		return "", "", errors.New("invalid standby receipt")
	}
	return owner, physical, nil
}

func (m *Manager) removePhysical(ctx context.Context, id string) error {
	if d, ok := m.cfg.Engine.(Docker); ok {
		return d.removeLabelled(ctx, standbyLabel+"="+id, LabelRun+"="+id)
	}
	return m.cfg.Engine.RemoveRun(ctx, id)
}

func (m *Manager) removeRun(ctx context.Context, id string) error {
	dir, err := m.runDir(id)
	if err != nil {
		return err
	}
	owner, physical, err := readStandby(dir)
	if err != nil {
		return err
	}
	if owner != "" && owner != id {
		return errors.New("misplaced standby receipt")
	}
	receipt := physical != ""
	if r, err := m.load(id); err == nil && r.st.StandbyID != "" {
		saved := r.st.StandbyID
		if !runIDRE.MatchString(saved) || saved == id || r.st.BotID == "" || receipt && saved != physical {
			return errors.New("inconsistent standby identity")
		}
		physical = saved
	}
	if physical == "" {
		return m.cfg.Engine.RemoveRun(ctx, id)
	}
	if err := m.removePhysical(ctx, physical); err != nil {
		return err
	}
	if receipt {
		return os.Remove(filepath.Join(dir, standbyReceipt))
	}
	return nil
}

// The host may die between moving the directories and saving run.json.
// Nothing has been sent and no gateway token was issued at that point.
func (m *Manager) reapUnrecorded(ctx context.Context, dir string) error {
	id, physical, err := readStandby(dir)
	if err != nil || id == "" {
		return err
	}
	want, err := m.runDir(id)
	if err != nil || dir != want {
		return errors.New("misplaced standby receipt")
	}
	if err := m.removePhysical(ctx, physical); err != nil {
		return err
	}
	if err := m.cfg.Network.Remove(ctx, id); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

func (m *Manager) discardStandby(ctx context.Context, id string) error {
	ctx, cancel := m.cleanupContext(ctx)
	defer cancel()
	if err := m.removePhysical(ctx, id); err != nil {
		return err
	}
	if err := m.cfg.Network.Remove(ctx, id); err != nil {
		return err
	}
	// The host may have stopped mid-switch, before the directory moved.
	// A cold fallback with its own directory now owns the turn network.
	dir := m.standbyDir(id)
	owner, physical, err := readStandby(dir)
	if err != nil {
		return err
	}
	if owner != "" {
		turn, err := m.runDir(owner)
		if err != nil || physical != id {
			return errors.New("misplaced standby receipt")
		}
		if _, err := os.Lstat(turn); errors.Is(err, os.ErrNotExist) {
			if err := m.cfg.Network.Remove(ctx, owner); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	return os.RemoveAll(dir)
}

func (m *Manager) takeStandby(ctx context.Context, spec CreateSpec, dir, name string) string {
	d, ok := m.cfg.Engine.(Docker)
	if !ok {
		return ""
	}
	m.bots.mu.Lock()
	available := m.bots.slot != nil
	m.bots.mu.Unlock()
	if !available {
		return ""
	}
	key := spec.standbyKey()
	if !spec.ResumeBot {
		key = standbyKey{}
	}
	sample := m.bots.sampler()
	s := m.bots.take(key, time.Now(), standbyRoom(sample(time.Now())))
	if s == nil {
		return ""
	}
	if err := m.bindStandby(ctx, d, s.id, spec, dir, name); err != nil {
		m.cfg.Logf("runner: discarding idle bot container: %v", err)
		if err := m.discardStandby(ctx, s.id); err != nil {
			m.cfg.Logf("runner: idle cleanup: %v", err)
			return "" // do not replenish while an abandoned container may remain
		}
		m.bots.release(s)
		return ""
	}
	m.bots.release(s)
	return s.id
}

func checkStandby(dir, id string) error {
	ioDir := filepath.Join(dir, "io")
	st, err := ReadStatus(ioDir)
	if err != nil || st.Phase != phaseStandby || st.RunID != id {
		return errors.New("idle daemon not ready")
	}
	home := filepath.Join(dir, "work", "home")
	for _, path := range []string{
		filepath.Join(dir, standbyReceipt), filepath.Join(dir, "work", "bot"),
		filepath.Join(ioDir, AgentSockName), filepath.Join(ioDir, GatewayName), filepath.Join(ioDir, standbyBinding),
		filepath.Join(home, ".claude", "projects"), filepath.Join(home, ".codex", "sessions"),
		filepath.Join(home, ".gemini", "antigravity-cli", "conversations"),
	} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return errors.New("idle container already has turn state")
		}
	}
	return nil
}

func (m *Manager) bindStandby(ctx context.Context, d Docker, id string, spec CreateSpec, dir, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return errors.New("turn directory already exists")
	}
	from := m.standbyDir(id)
	ioDir := filepath.Join(from, "io")
	if err := checkStandby(from, id); err != nil {
		return err
	}
	// Record both networks before creating the second one.
	if err := writeFileAtomic(filepath.Join(from, standbyReceipt), []byte(spec.RunID+" "+id), 0600); err != nil {
		return err
	}
	if _, err := m.cfg.Network.Create(ctx, spec.RunID, m.cfg.Policy); err != nil {
		return err
	}
	old, _ := netfw.NamesFor(id)
	next, _ := netfw.NamesFor(spec.RunID)
	for _, cmd := range [][]string{
		{"rename", standbyName(id), name},
		{"network", "disconnect", old.Network, name},
		{"network", "connect", next.Network, name},
	} {
		if _, err := d.cmd(ctx, cmd...); err != nil {
			return err
		}
	}
	if err := m.cfg.Network.Remove(ctx, id); err != nil {
		return err
	}
	cred, err := readGuest(ioDir, PaseoCredName, maxGuestFile)
	if err != nil {
		return err
	}
	c, err := paseo.Dial(ctx, paseo.Target{URL: PaseoSockURL, Socket: filepath.Join(ioDir, PaseoSockName), Token: strings.TrimSpace(string(cred)), ClientID: "standby"})
	if err != nil {
		return err
	}
	defer c.Close()
	if agents, err := c.AgentsWithArchived(ctx); err != nil || len(agents) != 0 {
		return errors.New("idle daemon unavailable or already used")
	}
	data := spec.BotID + " " + spec.RunID + " " + spec.Branch + "\n"
	if err := writeFileAtomic(filepath.Join(ioDir, standbyBinding), []byte(data), 0600); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
			if status, err := ReadStatus(ioDir); err == nil && status.Phase == PhaseReady && status.RunID == spec.RunID {
				return os.Rename(from, dir)
			}
		}
	}
}
