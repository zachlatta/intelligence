package runner

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A host client that updates itself is gone at once, wherever its starts are, while their containers run on.
// The server then sends the create command again. A start whose repository's environment was already being made
// ready goes on in the container it has (rejoin): its services, setup and check are not done a second time. Any
// other start, and any whose record or container does not say plainly where it is, begins again from nothing.

// startRecord is what a start keeps in run.json for the host client that follows it to its end.
type startRecord struct {
	// Proof is what the runner hands back once the setup and check are over (giveProof). It is only here and
	// in the runner's memory.
	Proof string `json:"proof"`
	// Began is when the container was made: the start's time runs from then, whoever follows it.
	Began time.Time `json:"began"`
	// Reported is the newest phase of the container the server took.
	Reported string `json:"reported,omitempty"`
	// Saved is the saved setup the runner was told to use, nil for none, and Again why it did not serve.
	SavedID copyID           `json:"saved_id,omitzero"`
	Saved   *savedCopyRecord `json:"saved,omitempty"`
	Again   string           `json:"again,omitempty"`
}

// recordStart records a start as its container is made. Before this there is nothing to go on with.
func (m *Manager) recordStart(r *run) error {
	if !r.env.on || r.env.proof == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.st.Start = &startRecord{Proof: r.env.proof, Began: m.now().UTC()}
	return m.save(r)
}

// noteStep changes the record of r's start, for one that keeps one.
func (m *Manager) noteStep(r *run, change func(*startRecord)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.st.Start == nil {
		return nil
	}
	change(r.st.Start)
	return m.save(r)
}

// lostWithClient is why a rejoined start whose setup had not begun has no saved setup.
const lostWithClient = "the host client was replaced before the setup began"

// rejoinTries bounds how often a rejoin asks a server that does not answer, a second apart at first.
const rejoinTries = 5

// rejoin takes over the start of spec that an earlier host client of this host left in container, and has it in
// m.runs. nil when there is none to go on with: the caller then starts from nothing. With an error, the
// start is over and the caller fails it.
func (m *Manager) rejoin(ctx context.Context, spec CreateSpec, container string) (*run, error) {
	removal := m.removalAsked(spec.RunID) // before the lock, so that none is missed
	defer m.lockRun(spec.RunID)()
	if !m.firstStartHere(spec.RunID, spec.Generation) || m.removedBefore(spec.RunID, spec.Generation) {
		return nil, nil
	}
	r, err := m.load(spec.RunID)
	if err != nil || !r.startedAs(spec, container) || !m.goesOn(ctx, r) {
		return nil, nil
	}
	r.env = envStart{on: true, settled: true, cpus: spec.CPUs, memoryMB: spec.MemoryMB, proof: r.st.Start.Proof}
	// The renewal loop and socket Resume gave it: this start has its own. First, for the loop may be
	// replacing the credential.
	m.detach(spec.RunID)
	if r, err = m.reloadStart(r); err != nil {
		return nil, nil
	}
	if err := m.stillOurs(ctx, r, removal); err != nil {
		if strings.HasPrefix(err.Error(), NoServiceRoom) {
			m.noteStart(spec.RunID, spec.Generation)
			return r, err
		}
		m.cfg.Logf("runner: run %s: starting %s again from nothing: %v", spec.RunID, container, err)
		return nil, nil
	}
	if m.saved != nil && m.cfg.SavedSetups {
		r.setup = r.st.Start.setup(r.st.Isolated)
	}
	if err := m.serveAgentSock(r); err != nil {
		m.cfg.Logf("runner: run %s: starting %s again from nothing: %v", spec.RunID, container, err)
		return nil, nil
	}
	r.rejoined = true
	m.noteStart(spec.RunID, spec.Generation)
	m.mu.Lock()
	m.runs[spec.RunID] = r
	m.mu.Unlock()
	m.cfg.Logf("runner: run %s: going on with the start of %s that the last host client left", spec.RunID, container)
	return r, nil
}

// reloadStart is r's record as it is now, with r's view of the environment.
func (m *Manager) reloadStart(r *run) (*run, error) {
	now, err := m.load(r.st.RunID)
	if err == nil {
		now.env = r.env
	}
	return now, err
}

// firstStartHere says whether this host client has begun no start of generation gen of runID, or of a newer
// one: what it began itself it follows already, or has ended.
func (m *Manager) firstStartHere(runID string, gen int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.started[runID]
	return !ok || g < gen
}

// startedAs says whether r is the record of a start of just spec, in container, that got as far as having the
// run's environment.
func (r *run) startedAs(spec CreateSpec, container string) bool {
	st := r.st
	return st.Start != nil && st.Start.Proof != "" && !st.Start.Began.IsZero() && !st.Failed && st.Root != "" &&
		spec.BotID == "" && st.BotID == "" && st.Container == container && st.Generation == spec.Generation &&
		st.Image == spec.Image && st.Repo == spec.Repo && st.Branch == spec.Branch && st.Base == spec.Base &&
		st.Paseo == !spec.NoPaseo && st.CapTokens == spec.CapTokens &&
		slices.Equal(st.Providers, spec.Providers) && slices.Equal(st.Routes, spec.Routes) && r.environment() != nil
}

// goesOn says whether r's container is past its checkout and runs, or its environment failed while no host
// client looked: that is the start's outcome, as it would have been with one.
func (m *Manager) goesOn(ctx context.Context, r *run) bool {
	s, err := ReadStatus(filepath.Join(r.dir, "io"))
	if err != nil || s.RunID != r.st.RunID {
		return false
	}
	switch s.Phase {
	case PhaseServices, PhaseSetup, PhaseCheck, PhaseStarting, PhaseReady:
		running, err := m.cfg.Engine.Running(ctx, r.st.Container)
		return err == nil && running
	case PhaseFailed:
		return IsEnvironmentFailure(s.Error)
	}
	return false
}

// stillOurs has the server confirm that the run's credential is good, which a newer generation, another host
// or the run's end has taken away; applies the limits booked for the run; and gives the container the gateway
// token it is to have now, for the last host client may have stopped between recording and writing it. A
// removal ends the asking: it waits for the lock the caller holds.
func (m *Manager) stillOurs(ctx context.Context, r *run, removal <-chan struct{}) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-removal:
			cancel()
		case <-ctx.Done():
		}
	}()
	for wait, try := time.Second, 1; ; wait, try = 2*wait, try+1 {
		err := m.api.heartbeat(ctx, r.st.Root, r.st.Container)
		if err == nil {
			err = m.loadEnvironment(ctx, r, r.st.Root, true)
		}
		if err == nil {
			r.mu.Lock()
			err = m.renewGateway(ctx, r)
			r.mu.Unlock()
		}
		if err == nil || adoptionRefused(err) || !canRetrySetup(err) || try == rejoinTries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// setup is the start's part in the saved setups as the last host client left it. One it was still
// copying is not used: the runner looks for none it was not told of.
func (s *startRecord) setup(begun bool) *startSetup {
	if s.Saved == nil {
		return &startSetup{why: lostWithClient, begun: begun}
	}
	done := make(chan struct{})
	close(done)
	return &startSetup{id: s.SavedID, done: done, copy: *s.Saved, again: s.Again, begun: begun}
}
