package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// `intelligence environment try` (README, Repository environments, Trying a file): an agent of a V2
// run asks, through the run's agent socket, for one commit of its checkout to be started as a run
// of it would start, up to its passed check, in a second container. This is the host's part.
//
// The try's container is a run container like any other, with an id, network, services and
// directories of its own, made and waited for by the code a run's start uses (containerSpec,
// waitReady, startServices), but isolated for its whole life: it never has an agent socket, a run
// credential, or a gateway token that does more than open tunnels. The commit reaches it as Git packs
// the host copies out of the run's container.
//
// The host asks the server first, which books the try's memory and refuses one there is no room for,
// and tells it how the try ended: nothing in either container has a say in that. The try is recorded
// in the run's directory (tryRecordName) before anything of it exists, so whatever ends the run, or
// the next host client, removes what is left of it (dropTry).

// TryRoute is the agent socket's route for `intelligence environment try`: {"commit"}, answered with a
// line of JSON (TryUpdate) for each thing that happens. The host answers it itself.
const TryRoute = "/v2/environment/try"

// How a try ended. Only the first two say anything about the file.
const (
	TryPassed      = "passed"
	TryFailed      = "failed"
	TryError       = "error"       // Intelligence could not try it
	TryInterrupted = "interrupted" // the run, its container or the host client ended first
	TryRefused     = "refused"     // it never started: no room, no file, another try running
)

// TryPhase is how long one phase of a try took.
type TryPhase struct {
	Phase   string  `json:"phase"`
	Seconds float64 `json:"seconds"`
}

type TryResult struct {
	Result string     `json:"result"`
	Commit string     `json:"commit,omitempty"`
	Error  string     `json:"error,omitempty"`
	Phases []TryPhase `json:"phases,omitempty"`
}

// TryUpdate is one line of TryRoute's answer; the last has the Result.
type TryUpdate struct {
	Line   string     `json:"line,omitempty"`
	Result *TryResult `json:"result,omitempty"`
}

const (
	tryDirName    = "try"      // in the run's directory, which no container sees
	tryRecordName = "try.json" // in tryDirName (tryRecord)

	// tryPrepare bounds packing the commit, and tryCheckout its container's start and checkout.
	tryPrepare  = 10 * time.Minute
	tryCheckout = 10 * time.Minute
)

// tryPhases are the phases a try reports, and maxTryPhases the most of them that are recorded.
var tryPhases = map[string]bool{"container": true, PhaseCloning: true, PhaseServices: true, PhaseSetup: true, PhaseCheck: true}

const (
	maxTryPhases = 20
	maxTryError  = 16 << 10
)

// TryLimit is how long a try of e may take in all.
func TryLimit(e Environment) time.Duration { return tryCheckout + pullAllowance + e.timeouts() }

// tryRecord names the try whose container, services and network may exist.
type tryRecord struct {
	ID string `json:"id"`
}

func readTryRecord(runDir string) (rec tryRecord) {
	b, err := os.ReadFile(filepath.Join(runDir, tryDirName, tryRecordName))
	if err != nil || json.Unmarshal(b, &rec) != nil || !runIDRE.MatchString(rec.ID) {
		return tryRecord{}
	}
	return rec
}

// dropTry removes what is left of the try in the run directory runDir: its container and services,
// its network, then its directories. Nothing is left of most.
func (m *Manager) dropTry(ctx context.Context, runDir string) error {
	dir := filepath.Join(runDir, tryDirName)
	if !exists(dir) {
		return nil
	}
	// One at a time: the try's own end and its run's may both come to it.
	m.mu.Lock()
	if m.drops == nil {
		m.drops = map[string]chan struct{}{}
	}
	turn := m.drops[runDir]
	if turn == nil {
		turn = make(chan struct{}, 1)
		m.drops[runDir] = turn
	}
	m.mu.Unlock()
	select {
	case turn <- struct{}{}:
		defer func() { <-turn }()
	case <-ctx.Done():
		return fmt.Errorf("removing its environment try: %w", ctx.Err())
	}
	if id := readTryRecord(runDir).ID; id != "" {
		if err := errors.Join(m.cfg.Engine.RemoveRun(ctx, id), m.cfg.Network.Remove(ctx, id)); err != nil {
			return fmt.Errorf("removing its environment try: %w", err) // the record stays, for the next to try
		}
		m.mu.Lock()
		delete(m.starts, id)
		m.mu.Unlock()
	}
	if err := removeRunDir(dir); err != nil {
		return fmt.Errorf("removing its environment try's directory: %w", err)
	}
	return nil
}

// tryState is a run's one try at a time.
type tryState struct {
	mu   sync.Mutex
	cur  *envTry
	over bool // the run's container is going: no try starts
}

// stop ends the run's try, if one is running, and waits until it is removed, but no longer than
// wait: whoever stops it goes on to remove what is left (dropTry), and no try starts any more. It
// reports whether the try is over.
func (s *tryState) stop(wait time.Duration) bool {
	s.mu.Lock()
	s.over = true
	t := s.cur
	s.mu.Unlock()
	if t == nil {
		return true
	}
	t.cancel()
	select {
	case <-t.done:
		return true
	case <-time.After(wait):
		return false
	}
}

// idle runs f unless a try is running, and keeps one from starting meanwhile.
func (s *tryState) idle(f func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil && !s.cur.ended() {
		return nil
	}
	return f()
}

// dropIdleTry removes what a try that ended could not remove itself.
func (m *Manager) dropIdleTry(ctx context.Context, r *run) error {
	ctx, cancel := context.WithTimeout(ctx, m.cfg.TryStop)
	defer cancel()
	return r.tries.idle(func() error { return m.dropTry(ctx, r.dir) })
}

// envTry is one try: what it has said so far, for whoever asks, and how it ended.
type envTry struct {
	commit string
	cancel context.CancelFunc
	done   chan struct{} // closed once it is over and removed, before its result is given

	mu      sync.Mutex
	updates []TryUpdate
	more    chan struct{} // closed, and replaced, at each update
	heard   int           // how many were given its result, or are being given it

	// Of the try itself, on its own goroutine.
	source string // the file the server booked it for
	phase  string
	since  time.Time
	phases []TryPhase

	// beforeCheck, when set, runs between the setup and the check, while nothing in the container does.
	beforeCheck func(context.Context) error
}

func newEnvTry(commit string, cancel context.CancelFunc) *envTry {
	return &envTry{commit: commit, cancel: cancel, done: make(chan struct{}), more: make(chan struct{})}
}

func (t *envTry) ended() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

func (t *envTry) add(u TryUpdate) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.updates = append(t.updates, u)
	close(t.more)
	t.more = make(chan struct{})
}

func (t *envTry) say(format string, args ...any) {
	t.add(TryUpdate{Line: fmt.Sprintf(format, args...)})
}

// from is what was said from update n on, and a channel closed when there is more.
func (t *envTry) from(n int) ([]TryUpdate, <-chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.updates[n:], t.more
}

func (t *envTry) wasHeard() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.heard > 0
}

// hear counts n more who were given its result: -1 for one who could not be.
func (t *envTry) hear(n int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.heard += n
}

// began ends the phase before phase ("" for the end), saying how long it took.
func (t *envTry) began(phase string, at time.Time) {
	// The phase is the container's word, which a setup can forge: no more of it is taken than a try has.
	if phase != "" && (!tryPhases[phase] || len(t.phases) >= maxTryPhases-1) {
		return
	}
	if t.phase != "" {
		took := at.Sub(t.since)
		t.phases = append(t.phases, TryPhase{Phase: t.phase, Seconds: took.Seconds()})
		t.say("  %-9s %s", t.phase, took.Round(100*time.Millisecond))
	}
	t.phase, t.since = phase, at
}

// startTry starts a try of commit for r, or finds the one of it that is running or that ended with
// nobody left to hear how: a call that was cut off, made again, goes on where it was.
func (m *Manager) startTry(r *run, commit string) (*envTry, error) {
	r.tries.mu.Lock()
	defer r.tries.mu.Unlock()
	if r.tries.over {
		return nil, errors.New("the run's container is going away")
	}
	if t := r.tries.cur; t != nil {
		switch {
		case t.commit == commit && (!t.ended() || !t.wasHeard()):
			return t, nil
		case !t.ended():
			return nil, fmt.Errorf("a try of %s is running, and a run has one at a time: wait for it to end", short(t.commit))
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := newEnvTry(commit, cancel)
	r.tries.cur = t
	go func() {
		defer cancel()
		res := m.runTry(ctx, r, t)
		res.Commit = commit
		// It is removed and recorded: over before anyone reads how, for they may ask for another at once.
		close(t.done)
		t.add(TryUpdate{Result: &res})
	}()
	return t, nil
}

func refusedTry(format string, args ...any) TryResult {
	return TryResult{Result: TryRefused, Error: fmt.Sprintf(format, args...)}
}

// runTry is one try, from the commit in the run's checkout to its recorded result. When it returns
// nothing of the try is left, or its record is, for the next one to remove it by.
func (m *Manager) runTry(ctx context.Context, r *run, t *envTry) TryResult {
	pctx, cancel := context.WithTimeout(ctx, tryPrepare)
	defer cancel()
	if err := m.dropTry(pctx, r.dir); err != nil {
		return refusedTry("an earlier try is not removed yet: %v", err)
	}
	name := "try-" + t.commit[:12]
	packed := filepath.Join(r.dir, "io", name)
	_ = os.RemoveAll(packed)
	defer func() { _ = os.RemoveAll(packed) }()
	res, err := m.cfg.Engine.Exec(pctx, r.st.Container, m.cfg.User, WorkDir,
		[]string{"intelligence", "runner", "try-commit", "--sha", t.commit, "--out", filepath.Join(IODir, name)})
	if err == nil && res.ExitCode != 0 {
		err = errors.New(strings.TrimPrefix(strings.TrimSpace(lastLines(redactOutput(res.Output), maxFailureLines)), "intelligence runner try-commit: "))
	}
	if err != nil {
		return refusedTry("%v", err)
	}
	// From here on what the run's container wrote is copied, and it can change nothing of the copy.
	ioRoot, err := os.OpenRoot(filepath.Join(r.dir, "io"))
	if err != nil {
		return refusedTry("%v", err)
	}
	defer func() { _ = ioRoot.Close() }()
	var tc tryCommit
	b, err := readRootRegularBounded(ioRoot, filepath.Join(name, tryCommitName), maxIOFile)
	if err == nil {
		err = json.Unmarshal([]byte(b), &tc)
	}
	if err != nil || tc.Commit != t.commit || !ValidBranch(tc.Base) {
		return refusedTry("the run's container packed no commit to try")
	}
	e, err := tc.Environment.Environment()
	if err != nil {
		return TryResult{Result: TryFailed, Error: failureText(err)}
	}
	if e == nil {
		return refusedTry("%s has no %s: there is nothing to try", short(t.commit), EnvironmentFile)
	}
	t.source = tc.Environment.Source
	booked, err := m.api.startTry(pctx, r, t.commit, t.source)
	if err != nil {
		return refusedTry("%v", err)
	}
	if booked.NoRoom != "" {
		return refusedTry("no room now, try again later: %s", booked.NoRoom)
	}
	t.say("Trying %s, %s %s, in an empty container of the run's image (up to %s).", short(t.commit), EnvironmentFile,
		EnvironmentFingerprint(t.source)[:12], seconds(booked.LimitSeconds))
	out := m.tryIn(ctx, r, t, booked, func(file, to string) error {
		return copyRootFile(ioRoot, filepath.Join(name, file), to)
	})
	t.began("", m.now())
	out.Phases = t.phases
	t.say("Removing its container and services.")
	cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer ccancel()
	if err := m.dropTryNow(cctx, r.dir); err != nil {
		m.cfg.Logf("runner: run %s: %v", r.st.RunID, err) // the next heartbeat, try or removal tries again
	}
	if err := m.recordTry(cctx, r, booked.ID, out); err != nil {
		m.cfg.Logf("runner: run %s: recording its environment try: %v", r.st.RunID, err)
		if out.Result == TryPassed {
			out.Result, out.Error = TryError, "it passed, but Intelligence could not record it, so it does not count: "+err.Error()
		}
	}
	return out
}

// dropTryNow is dropTry, again after a moment when the engine or the network has one.
func (m *Manager) dropTryNow(ctx context.Context, runDir string) (err error) {
	for _, wait := range []time.Duration{0, time.Second, 5 * time.Second} {
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(wait):
		}
		if err = m.dropTry(ctx, runDir); err == nil {
			return nil
		}
	}
	return err
}

func (m *Manager) recordTry(ctx context.Context, r *run, id string, out TryResult) (err error) {
	for _, wait := range []time.Duration{0, time.Second, 5 * time.Second} {
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(wait):
		}
		err = m.api.finishTry(ctx, r, id, out)
		var ae *APIError
		if err == nil || (errors.As(err, &ae) && ae.Status < 500) {
			return err
		}
	}
	return err
}

// tryIn makes the try's container and follows it to its end. copyIn copies one packed file of the
// commit.
func (m *Manager) tryIn(ctx context.Context, r *run, t *envTry, booked tryBooking, copyIn func(name, to string) error) TryResult {
	lctx, cancel := context.WithTimeout(ctx, booked.limit())
	defer cancel()
	spec := trySpec{dir: r.dir, image: r.st.Image, repo: r.st.Repo, branch: r.st.Branch, base: r.st.Base, copyIn: copyIn,
		giveToken: func(ctx context.Context, tr *run) error { return m.giveTryToken(ctx, r, tr, r.currentRoot()) }}
	tr, err := m.makeTry(lctx, spec, t, booked)
	if err == nil {
		stop := m.keepTryOnline(lctx, r, tr)
		_, err = m.waitReady(lctx, tr)
		stop()
	}
	switch {
	case err == nil:
		return TryResult{Result: TryPassed}
	case ctx.Err() != nil:
		return TryResult{Result: TryInterrupted, Error: "the run's container or its host client ended first"}
	case IsEnvironmentFailure(err.Error()):
		return TryResult{Result: TryFailed, Error: failureText(err)}
	case lctx.Err() != nil:
		return TryResult{Result: TryFailed, Error: "it was stopped at its limit, " + seconds(booked.LimitSeconds) + " in all"}
	}
	return TryResult{Result: TryError, Error: redactOutput(err.Error())}
}

// trySpec is what a try is of, and where it is: a run's, or the host's own (setupbuild.go).
type trySpec struct {
	dir                       string // tryDirName in it is the try's
	image, repo, branch, base string
	cpuShares                 int                                      // ContainerSpec's
	copyIn                    func(name, to string) error              // copies one packed file of the commit
	giveToken                 func(ctx context.Context, tr *run) error // leaves the setup's gateway token in its io directory
}

// makeTry starts the try's container. Its record comes before anything that would need removing.
func (m *Manager) makeTry(ctx context.Context, spec trySpec, t *envTry, booked tryBooking) (*run, error) {
	name, err := ContainerName(booked.ID, 0)
	if err != nil {
		return nil, err
	}
	// Everything the container is told of the run: its repository, branch and image. No credential.
	tr := &run{dir: filepath.Join(spec.dir, tryDirName), env: envStart{on: true, cpus: booked.CPUs}, try: t,
		st: state{RunID: booked.ID, Container: name, Image: spec.image, Repo: spec.repo, Branch: spec.branch, Base: spec.base, Isolated: true}}
	tr.closed.Store(true)
	commit := filepath.Join(tr.dir, "io", TryCommitDir)
	if err := os.Mkdir(tr.dir, 0o700); err != nil {
		return nil, err
	}
	rec, err := json.Marshal(tryRecord{ID: booked.ID})
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(filepath.Join(tr.dir, tryRecordName), rec, 0o600); err != nil {
		return nil, err
	}
	for _, d := range []string{commit, filepath.Join(tr.dir, "work")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	for _, f := range []string{tryCommitName, tryHistoryName, tryFilesName} {
		if err := spec.copyIn(f, filepath.Join(commit, f)); err != nil {
			return nil, fmt.Errorf("copying the commit: %w", err)
		}
	}
	if err := m.giveProof(tr); err != nil {
		return nil, err
	}
	if err := spec.giveToken(ctx, tr); err != nil {
		return nil, err
	}
	t.began("container", m.now())
	if _, err := m.cfg.Network.Create(ctx, booked.ID, m.cfg.Policy); err != nil {
		return nil, fmt.Errorf("the try's network: %w", err)
	}
	env := m.runnerEnv(tr.st)
	env[EnvPaseo], env[EnvEnvironment], env[EnvTry] = "off", "on", "on"
	cs, err := m.containerSpec(tr, env, booked.limit(), booked.CPUs, booked.MemoryMB, 0)
	if err != nil {
		return nil, err
	}
	cs.CPUShares = spec.cpuShares
	return tr, m.cfg.Engine.Run(ctx, cs)
}

// giveTryToken gives the try the setup's gateway token, which opens tunnels and nothing else, derived
// from the run's credential root.
func (m *Manager) giveTryToken(ctx context.Context, r, tr *run, root string) error {
	g, err := m.api.deriveSetupToken(ctx, root, r.st.Container, setupTokenTTL)
	if err != nil {
		return fmt.Errorf("the try's gateway token: %w", err)
	}
	return writeGateway(tr, g)
}

func writeGateway(r *run, g GatewayToken) error {
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(r.dir, "io", GatewayName), b, 0o600)
}

// keepTryOnline gives the try a new token when the run's credential is renewed, which ends the
// tokens derived from the old one, until stop.
func (m *Manager) keepTryOnline(ctx context.Context, r, tr *run) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	root := r.currentRoot()
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			now := r.currentRoot()
			if now == root {
				continue
			}
			if err := m.giveTryToken(ctx, r, tr, now); err != nil {
				m.cfg.Logf("runner: run %s: %v", r.st.RunID, err)
				continue
			}
			root = now
		}
	}()
	return func() { cancel(); <-done }
}

// pinTried is pinFound for a try: the file its container read from the commit, if it is the one
// the server booked.
func (m *Manager) pinTried(r *run) (time.Duration, error) {
	b, err := readIO(r, EnvFoundName)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var found PinnedEnvironment
	if err := json.Unmarshal([]byte(b), &found); err != nil || !found.Found || found.Commit != r.try.commit || found.Source != r.try.source {
		return 0, fmt.Errorf("the try's container did not read the %s of %s that was booked", EnvironmentFile, short(r.try.commit))
	}
	if err := m.setEnvironment(r, found); err != nil {
		return 0, err
	}
	return m.startAllowance(r), nil
}

// failureText is an environment's failure without what only a run's start says around it.
func failureText(err error) string {
	return redactOutput(strings.TrimPrefix(strings.TrimPrefix(err.Error(), containerFailed), environmentMark))
}

// copyRootFile copies the regular file name of root to the new file to.
func copyRootFile(root *os.Root, name, to string) error {
	from, err := openRootRegular(root, name)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(&cappedWriter{w: f, left: maxTryPack}, from)
	return errors.Join(err, f.Close())
}

// serveTry answers TryRoute. The try goes on when the caller goes away: asked again, it is found.
func (p agentProxy) serveTry(w http.ResponseWriter, req *http.Request) {
	var in struct {
		Commit string `json:"commit"`
	}
	dec := json.NewDecoder(io.LimitReader(req.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || !shaRE.MatchString(in.Commit) {
		sockMessage(w, http.StatusBadRequest, "want {\"commit\": <a full commit id of the run's checkout>}")
		return
	}
	if p.r.st.Repo == "" {
		sockMessage(w, http.StatusConflict, "this run has no repository")
		return
	}
	t, err := p.m.startTry(p.r, in.Commit)
	if err != nil {
		sockMessage(w, http.StatusConflict, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	enc, flush := json.NewEncoder(w), http.NewResponseController(w)
	for n := 0; ; {
		updates, more := t.from(n)
		for _, u := range updates {
			if u.Result != nil {
				t.hear(1) // first: once it is read, the same commit is a new try
			}
			if enc.Encode(u) != nil || flush.Flush() != nil {
				if u.Result != nil {
					t.hear(-1)
				}
				return
			}
			n++
			if u.Result != nil {
				return
			}
		}
		select {
		case <-req.Context().Done():
			return
		case <-more:
		}
	}
}

// tryBooking is the server's answer to a try it lets start: its id, and the size of its container.
type tryBooking struct {
	ID           string  `json:"id"`
	MemoryMB     int     `json:"memory_mb"`
	CPUs         float64 `json:"cpus"`
	LimitSeconds int     `json:"limit_seconds"`
	// NoRoom is why the host cannot take the try beside what it already holds: nothing is booked.
	NoRoom string `json:"no_room,omitempty"`
}

func (b tryBooking) limit() time.Duration { return time.Duration(b.LimitSeconds) * time.Second }

// startTry records r's try of commit, whose environment file is source, and books its memory.
func (a api) startTry(ctx context.Context, r *run, commit, source string) (tryBooking, error) {
	var out tryBooking
	err := a.post(ctx, r.st.owner()+"/environment/tries", r.currentRoot(), map[string]any{"container_id": r.st.Container,
		"generation": r.st.Generation, "commit": commit, "source": source}, &out)
	if err == nil && out.NoRoom == "" && (!runIDRE.MatchString(out.ID) || out.LimitSeconds <= 0) {
		err = errors.New("the server booked no try")
	}
	return out, err
}

// reportable is a try's error and phases within what the server takes: one it refused would stay running
// there.
func reportable(msg string, phases []TryPhase) (string, []TryPhase) {
	if len(phases) > maxTryPhases {
		phases = phases[:maxTryPhases]
	}
	if msg = strings.ReplaceAll(strings.ToValidUTF8(msg, "?"), "\x00", ""); len(msg) > maxTryError {
		msg = strings.ToValidUTF8(msg[:maxTryError-len("…")], "") + "…"
	}
	return msg, phases
}

func (a api) finishTry(ctx context.Context, r *run, id string, res TryResult) error {
	res.Error, res.Phases = reportable(res.Error, res.Phases)
	return a.post(ctx, r.st.owner()+"/environment/tries/"+id+"/finish", r.currentRoot(), map[string]any{"container_id": r.st.Container,
		"result": res.Result, "error": res.Error, "phases": res.Phases}, nil)
}

// triedEnvironment is what a land of commit under request may land of the environment file: the
// fingerprint of the one that passed a try at it, "" for none, or landAnyEnvironment.
func (a api) triedEnvironment(ctx context.Context, r *run, commit string, request int64) (string, error) {
	var out struct {
		Fingerprint string `json:"fingerprint"`
		Revert      bool   `json:"revert"`
	}
	err := a.post(ctx, r.st.owner()+"/environment/tries/passed", r.currentRoot(), map[string]any{"container_id": r.st.Container,
		"commit": commit, "land_request": request}, &out)
	var ae *APIError
	if out.Revert || (errors.As(err, &ae) && ae.Status == http.StatusNotFound) { // a server from before tries records none
		return landAnyEnvironment, nil
	}
	if err == nil && out.Fingerprint != "" && !sha256RE.MatchString(out.Fingerprint) {
		err = errors.New("the server's answer is no fingerprint")
	}
	return out.Fingerprint, err
}
