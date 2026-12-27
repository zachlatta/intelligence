package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// Synthetic V2 container starts on a short test clock: a stub server that keeps each run's
// container row as the real one does (a report from an older generation than the row's is
// refused), an engine whose containers stay cloning unless told to come up, and a network fence
// that can fail its removal.

const startRun = "0123abcd-0000-4000-8000-00000000beef"

type phaseRow struct {
	Container  string
	Generation int
	Phase      string
	Detail     string
}

type stubServer struct {
	// minted, when set, runs after a credential of generation gen is minted and before the host
	// hears of it (a slow answer).
	minted  func(gen int)
	mu      sync.Mutex
	gen     int // the newest credential generation minted
	row     *phaseRow
	reports []phaseRow
	revoked []string
	env     map[string]any // the run's pinned environment; nil for none
	envOf   string         // the run that asked about it last: another one has none
	pins    int
	noRoom  string
	booked  EnvResources
	account int64  // the runs' account, as a credential's answer names it
	login   string // the runs' login to their repository; "" for none
	logins  int    // times one was asked for
	tries   []stubTry
	noTry   string // why there is no room for a try
	tryTime int    // a try's limit in seconds; 0: a minute
	shown   any    // what the run's sign-off showed of the environment file; nil: no person signs

	builds  []stubBuild
	noBuild string // why there is no room to save a setup
	over    bool   // a run needs the room of the one being made
}

// stubTry is a try as the server has it.
type stubTry struct{ ID, Commit, Source, Result, Error, Purpose, Run string }

// stubBuild is the making of a saved setup as the server has it.
type stubBuild struct {
	ID, Run, Commit, Source, Result, Error string
	Bytes                                  float64
	Memory                                 float64 // the most its host said it uses
	Removed                                bool    // its host said that its containers are gone
}

func (s *stubServer) built() []stubBuild {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stubBuild(nil), s.builds...)
}

func (s *stubServer) tried() []stubTry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stubTry(nil), s.tries...)
}

func (s *stubServer) handler(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()
	refuse := func(status int, msg string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
	}
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	gen := 0
	if g, ok := in["generation"].(float64); ok {
		gen = int(g)
	}
	if p := r.URL.Path; strings.HasSuffix(p, "/environment/pinned") || strings.HasSuffix(p, "/environment") {
		if run := strings.Split(p, "/")[4]; run != s.envOf {
			if s.envOf != "" {
				s.env = nil
			}
			s.envOf = run
		}
	}
	switch p := r.URL.Path; {
	case strings.HasSuffix(p, "/credentials"):
		if gen < s.gen {
			refuse(http.StatusConflict, "a newer container generation of this run exists")
			return
		}
		s.gen = gen
		if hook := s.minted; hook != nil {
			s.mu.Unlock()
			locked = false
			hook(gen)
		}
		answer(map[string]any{"token": "irt_" + in["container_id"].(string), "generation": gen, "hard_expires_at": time.Now().Add(24 * time.Hour), "account_id": s.account})
	case strings.HasSuffix(p, "/git-credential"):
		s.logins++
		if s.login == "" && s.account != 0 {
			refuse(http.StatusForbidden, "secret refused: this run may not read the repository")
			return
		}
		answer(map[string]any{"token": s.login, "expires_at": time.Now().Add(time.Hour)})
	case strings.HasSuffix(p, "/gateway-tokens"):
		for _, tok := range s.revoked {
			if tok == r.Header.Get(runTokenHeader) {
				refuse(http.StatusUnauthorized, "the run credential is revoked")
				return
			}
		}
		tok := "igt_test"
		if routes, ok := in["routes"].([]any); ok && len(routes) == 1 && routes[0] == "egress" && in["providers"] == nil {
			tok = "igt_setup"
		}
		answer(map[string]any{"token": tok, "expires_at": time.Now().Add(time.Hour)})
	case strings.HasSuffix(p, "/environment/pinned"):
		if s.env == nil {
			answer(map[string]any{"pinned": false})
			return
		}
		answer(s.env)
	case strings.HasSuffix(p, "/environment"):
		if s.env == nil {
			s.env = map[string]any{"pinned": true, "found": in["found"], "commit": in["commit"], "source": in["source"]}
		}
		if s.booked.CPUs != 0 {
			s.env["cpus"], s.env["memory_mb"] = s.booked.CPUs, s.booked.MemoryMB
		}
		s.pins++
		if s.noRoom != "" {
			answer(map[string]any{"pinned": true, "found": true, "commit": in["commit"], "source": in["source"], "no_room": s.noRoom})
			return
		}
		answer(s.env)
	case strings.HasSuffix(p, "/environment/tries"):
		if s.noTry != "" {
			answer(map[string]any{"no_room": s.noTry})
			return
		}
		// As the real one: a commit's checks run in the setup it brings only after a passed try of the run's.
		purpose, _ := in["purpose"].(string)
		if purpose != "" && s.passed(p, in["commit"]) != EnvironmentFingerprint(in["source"].(string)) {
			refuse(http.StatusConflict, "no passing try")
			return
		}
		id := fmt.Sprintf("%08x-0000-4000-8000-00000000c0de", 0xfeed0000+len(s.tries))
		s.tries = append(s.tries, stubTry{ID: id, Commit: in["commit"].(string), Source: in["source"].(string), Purpose: purpose, Run: strings.Split(p, "/")[4]})
		answer(map[string]any{"id": id, "memory_mb": 4096, "cpus": 2, "limit_seconds": cmp.Or(s.tryTime, 60)})
	case strings.HasSuffix(p, "/environment/setup-builds"):
		if s.noBuild != "" {
			answer(map[string]any{"no_room": s.noBuild})
			return
		}
		id := fmt.Sprintf("%08x-0000-4000-8000-00000000b11d", 0xb0110000+len(s.builds))
		s.builds = append(s.builds, stubBuild{ID: id, Run: strings.Split(p, "/")[4], Commit: in["commit"].(string), Source: in["source"].(string)})
		answer(map[string]any{"id": id, "memory_mb": 4096, "cpus": 2, "limit_seconds": cmp.Or(s.tryTime, 60), "token": buildToken, "expires_at": time.Now().Add(time.Hour)})
	case strings.HasPrefix(p, "/api/v2/setup-builds/") && strings.HasSuffix(p, "/alive"):
		for i := range s.builds {
			if b := &s.builds[i]; strings.HasSuffix(p, "/"+b.ID+"/alive") {
				n, _ := in["memory_bytes"].(float64)
				b.Memory = max(b.Memory, n)
			}
		}
		answer(map[string]any{"over": s.over})
	case strings.HasPrefix(p, "/api/v2/setup-builds/") && strings.HasSuffix(p, "/finish"):
		for i := range s.builds {
			b := &s.builds[i]
			if !strings.HasSuffix(p, "/"+b.ID+"/finish") {
				continue
			}
			b.Removed = b.Removed || in["removed"].(bool)
			if b.Result == "" {
				b.Result, b.Error, b.Bytes = in["result"].(string), in["error"].(string), in["bytes"].(float64)
			}
			answer(map[string]string{"result": b.Result})
			return
		}
		answer(map[string]any{})
	case strings.HasSuffix(p, "/finish"):
		for i := range s.tries {
			if strings.HasSuffix(p, "/tries/"+s.tries[i].ID+"/finish") {
				s.tries[i].Result, s.tries[i].Error = in["result"].(string), in["error"].(string)
			}
		}
		answer(map[string]any{})
	case strings.HasSuffix(p, "/tries/passed"):
		shown := s.shown
		if shown == nil {
			shown = map[string]any{"needed": false}
		}
		answer(map[string]any{"fingerprint": s.passed(p, in["commit"]), "signoff": shown})
	case strings.HasSuffix(p, "/checkpoints/latest"):
		refuse(http.StatusNotFound, "no checkpoint")
	case strings.HasSuffix(p, "/revoke"):
		s.revoked = append(s.revoked, r.Header.Get(runTokenHeader))
		answer(map[string]any{})
	case strings.HasSuffix(p, "/container"):
		row := phaseRow{Container: in["container_id"].(string), Generation: gen, Phase: in["phase"].(string)}
		row.Detail, _ = in["detail"].(string)
		if s.row != nil && gen < s.row.Generation {
			refuse(http.StatusConflict, "a newer container generation of this run exists")
			return
		}
		s.row = &row
		s.reports = append(s.reports, row)
		answer(map[string]any{"phase": row.Phase})
	default:
		answer(map[string]any{})
	}
}

// passed is the fingerprint of the file that passed a try at commit in the run path names.
func (s *stubServer) passed(path string, commit any) (fingerprint string) {
	for _, t := range s.tries {
		if t.Purpose == "" && t.Result == TryPassed && t.Commit == commit && t.Run == strings.Split(path, "/")[4] {
			fingerprint = EnvironmentFingerprint(t.Source)
		}
	}
	return fingerprint
}

func (s *stubServer) current() phaseRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row == nil {
		return phaseRow{}
	}
	return *s.row
}

func (s *stubServer) phases() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.reports {
		out = append(out, r.Phase)
	}
	return out
}

func (s *stubServer) revokedTokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.revoked...)
}

// startEngine's containers report cloning and stay there (a slow clone), but for the generations
// in up, which come up ready.
type startEngine struct {
	// stopping, when set, runs as a container's stop begins (a slow stop).
	stopping func(container string)
	// exec, when set, answers what runs in a container (none answers).
	exec      func(argv []string) ExecResult
	mu        sync.Mutex
	up        map[int]bool
	running   map[string]bool
	stopErr   error
	removeErr error
}

func (e *startEngine) Run(_ context.Context, s ContainerSpec) error {
	var io string
	for _, m := range s.Mounts {
		if m.Target == IODir {
			io = m.Source
		}
	}
	gen, _ := strconv.Atoi(s.Labels[LabelGeneration])
	e.mu.Lock()
	phase := PhaseCloning
	if e.up[gen] {
		phase = PhaseReady
	}
	e.running[s.Name] = true
	e.mu.Unlock()
	b, _ := json.Marshal(Status{Phase: phase, Head: strings.Repeat("a", 40)})
	return os.WriteFile(filepath.Join(io, StatusName), b, 0o600)
}

func (e *startEngine) Exec(_ context.Context, _, _, _ string, argv []string) (ExecResult, error) {
	if e.exec != nil {
		return e.exec(argv), nil
	}
	return ExecResult{ExitCode: 1, Output: "No such container"}, nil
}

func (e *startEngine) Stop(_ context.Context, container string, _ time.Duration) error {
	e.mu.Lock()
	hook, err := e.stopping, e.stopErr
	e.mu.Unlock()
	if err != nil {
		return err
	}
	if hook != nil {
		hook(container)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.running, container)
	return nil
}

func (e *startEngine) RemoveRun(_ context.Context, runID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.removeErr != nil {
		return e.removeErr
	}
	n, _ := netfw.NamesFor(runID)
	for c := range e.running {
		if strings.HasPrefix(c, "ir-"+n.Short+"-") {
			delete(e.running, c)
		}
	}
	return nil
}

func (e *startEngine) RemoveContainer(_ context.Context, container string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.removeErr != nil {
		return e.removeErr
	}
	delete(e.running, container)
	return nil
}

func (e *startEngine) Running(_ context.Context, container string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running[container], nil
}

func (e *startEngine) live() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.running)
}

type startNetwork struct {
	mu        sync.Mutex
	created   int
	removed   int
	removeErr error
	live      map[string]bool
}

// left is the networks not removed.
func (n *startNetwork) left() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return sortedKeys(mapOf(n.live))
}

func mapOf(m map[string]bool) map[string]string {
	out := map[string]string{}
	for k := range m {
		out[k] = ""
	}
	return out
}

func (n *startNetwork) Create(_ context.Context, runID string, _ netfw.Policy) (netfw.Network, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.created++
	if n.live == nil {
		n.live = map[string]bool{}
	}
	n.live[runID] = true
	return netfw.Network{RunID: runID}, nil
}

func (n *startNetwork) Remove(_ context.Context, runID string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.removeErr != nil {
		return n.removeErr
	}
	n.removed++
	delete(n.live, runID)
	return nil
}

func (n *startNetwork) counts() (int, int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.created, n.removed
}

type startRig struct {
	m   *Manager
	srv *stubServer
	eng *startEngine
	nw  *startNetwork
	dir string // the run's directory
	cfg HostConfig
}

// restart is the host client restarted: a new manager on the same state directory.
func (rig *startRig) restart(t *testing.T) {
	t.Helper()
	rig.m.Close()
	m, err := NewManager(rig.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	rig.m = m
}

func newStartRig(t *testing.T) *startRig {
	t.Helper()
	srv := &stubServer{gen: -1}
	hs := httptest.NewServer(http.HandlerFunc(srv.handler))
	t.Cleanup(hs.Close)
	state, err := os.MkdirTemp("", "ir")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	eng := &startEngine{up: map[int]bool{}, running: map[string]bool{}}
	nw := &startNetwork{}
	cfg := HostConfig{StateDir: state, Server: hs.URL, Key: func() (string, error) { return "hk_test", nil }, Engine: eng, Network: nw,
		Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})), Heartbeat: time.Hour, StopGrace: time.Second, Logf: t.Logf}
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	dir, _ := m.runDir(startRun)
	return &startRig{m: m, srv: srv, eng: eng, nw: nw, dir: dir, cfg: cfg}
}

func startSpec(gen int) CreateSpec {
	return CreateSpec{RunID: startRun, Generation: gen, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
		Repo: "https://github.com/acme/app", Branch: "wf-task-1", NoPaseo: true}
}

func containerOf(gen int) string {
	c, _ := ContainerName(startRun, gen)
	return c
}

// A start whose host command runs out of time mid-clone tears its container down and says so: the
// server's row says failed, not cloning, though the command's context had ended. A removal after
// the manager let go of the run then finds what the failed start left and reports it removed.
func TestAStartThatRunsOutOfTimeSaysFailedThenRemoved(t *testing.T) {
	t.Parallel()
	rig := newStartRig(t)
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	_, err := rig.m.Create(ctx, startSpec(0))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("create: %v", err)
	}
	row := rig.srv.current()
	if row.Phase != PhaseFailed || row.Generation != 0 || row.Container != containerOf(0) || !strings.Contains(row.Detail, "deadline exceeded") {
		t.Fatalf("after the failed start the row is %+v (phases %v)", row, rig.srv.phases())
	}
	if !strings.Contains(strings.Join(rig.srv.phases(), ","), PhaseCloning) {
		t.Fatalf("phases %v, want cloning before the failure", rig.srv.phases())
	}
	if rig.eng.live() != 0 {
		t.Fatal("the container is left")
	}
	if c, r := rig.nw.counts(); c != 1 || r != 1 {
		t.Fatalf("network created %d, removed %d", c, r)
	}
	if got := rig.srv.revokedTokens(); len(got) != 1 || got[0] != "irt_"+containerOf(0) {
		t.Fatalf("revoked %v", got)
	}
	if len(rig.m.Runs()) != 0 {
		t.Fatal("the manager still holds the failed start")
	}

	// The run ended: its removal (with a last checkpoint, which there is no container for).
	res, err := rig.m.Remove(t.Context(), startRun, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Container != containerOf(0) {
		t.Fatalf("removed %+v", res)
	}
	if row := rig.srv.current(); row.Phase != PhaseRemoved || row.Generation != 0 || row.Container != containerOf(0) {
		t.Fatalf("after removal the row is %+v", row)
	}
	if _, err := os.Stat(rig.dir); !os.IsNotExist(err) {
		t.Fatal("the run's directory is left, with nothing in it to keep")
	}
}

// A failed start keeps a checkout an earlier container left (work no checkpoint has), and so does
// the removal that ends the run, which cannot take its last checkpoint without a container: it
// says so rather than reporting a clean collection.
func TestRemovalKeepsTheCheckoutAFailedStartLeft(t *testing.T) {
	t.Parallel()
	rig := newStartRig(t)
	checkout := filepath.Join(rig.dir, "work", "app")
	if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "wip.txt"), []byte("half done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(1500*time.Millisecond, cancel) // the host client stops mid-start
	if _, err := rig.m.Create(ctx, startSpec(0)); !errors.Is(err, context.Canceled) {
		t.Fatalf("create: %v", err)
	}
	if row := rig.srv.current(); row.Phase != PhaseFailed {
		t.Fatalf("row %+v", row)
	}
	res, err := rig.m.Remove(t.Context(), startRun, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checkpoint != nil || !strings.Contains(res.CheckpointError, "kept") {
		t.Fatalf("remove %+v, want no checkpoint and why", res)
	}
	if b, err := os.ReadFile(filepath.Join(checkout, "wip.txt")); err != nil || string(b) != "half done\n" {
		t.Fatalf("the surviving checkout is gone: %v", err)
	}
	if row := rig.srv.current(); row.Phase != PhaseRemoved || !strings.Contains(row.Detail, "kept") {
		t.Fatalf("row %+v", row)
	}
	if _, err := os.Stat(filepath.Join(rig.dir, "io")); !os.IsNotExist(err) {
		t.Fatal("the run's io directory is left")
	}
	if _, err := os.Stat(filepath.Join(rig.dir, "run.json")); !os.IsNotExist(err) {
		t.Fatal("the run's record is left")
	}
}

// Cleanup that fails does not look like success: the failed start's error and report name it, the
// removal fails and is not reported removed, and a later removal, once cleanup works, finishes.
func TestFailedCleanupDoesNotLookSuccessful(t *testing.T) {
	t.Parallel()
	rig := newStartRig(t)
	rig.nw.removeErr = errors.New("the network fence is busy")
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	_, err := rig.m.Create(ctx, startSpec(0))
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "the network fence is busy") {
		t.Fatalf("create: %v", err)
	}
	if row := rig.srv.current(); row.Phase != PhaseFailed || !strings.Contains(row.Detail, "the network fence is busy") {
		t.Fatalf("row %+v", row)
	}
	if _, err := rig.m.Remove(t.Context(), startRun, true); err == nil || !strings.Contains(err.Error(), "the network fence is busy") {
		t.Fatalf("remove: %v", err)
	}
	if row := rig.srv.current(); row.Phase == PhaseRemoved {
		t.Fatalf("an incomplete removal reported removed: %+v", row)
	}
	rig.nw.mu.Lock()
	rig.nw.removeErr = nil
	rig.nw.mu.Unlock()
	if _, err := rig.m.Remove(t.Context(), startRun, true); err != nil {
		t.Fatal(err)
	}
	if row := rig.srv.current(); row.Phase != PhaseRemoved || row.Container != containerOf(0) {
		t.Fatalf("row %+v", row)
	}
	if _, r := rig.nw.counts(); r != 1 {
		t.Fatalf("network removed %d times", r)
	}
}

// A start replaced by a newer generation on the same host stops waiting, and its failure neither
// retires the replacement (its container, network, credential, place in the manager) nor
// overwrites the replacement's row.
func TestAStaleStartDoesNotRetireItsReplacement(t *testing.T) {
	t.Parallel()
	rig := newStartRig(t)
	stale := make(chan error, 1)
	go func() {
		_, err := rig.m.Create(t.Context(), startSpec(0))
		stale <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for rig.srv.current().Phase != PhaseCloning {
		if time.Now().After(deadline) {
			t.Fatal("generation 0 never started cloning")
		}
		time.Sleep(10 * time.Millisecond)
	}
	rig.eng.mu.Lock()
	rig.eng.up[1] = true
	rig.eng.mu.Unlock()
	res, err := rig.m.Create(t.Context(), startSpec(1))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-stale:
		if err == nil || !strings.Contains(err.Error(), "newer generation") {
			t.Fatalf("the stale start: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stale start is still waiting")
	}
	if ok, _ := rig.eng.Running(t.Context(), res.Container); !ok {
		t.Fatal("the stale start stopped its replacement")
	}
	if _, r := rig.nw.counts(); r != 0 {
		t.Fatal("the stale start removed the run's network")
	}
	for _, tok := range rig.srv.revokedTokens() {
		if tok == "irt_"+containerOf(1) {
			t.Fatal("the stale start revoked its replacement's credential")
		}
	}
	if runs := rig.m.Runs(); len(runs) != 1 {
		t.Fatalf("the manager holds %v", runs)
	}
	if row := rig.srv.current(); row.Phase != PhaseReady || row.Generation != 1 {
		t.Fatalf("the replacement's row is %+v", row)
	}
	if _, err := os.Stat(filepath.Join(rig.dir, "run.json")); err != nil {
		t.Fatalf("the replacement's record: %v", err)
	}
	// Its removal removes the replacement.
	if _, err := rig.m.Remove(t.Context(), startRun, true); err != nil {
		t.Fatal(err)
	}
	if row := rig.srv.current(); row.Phase != PhaseRemoved || row.Generation != 1 {
		t.Fatalf("row %+v", row)
	}
}

// assertReplacementLive checks generation gen is the run's live, recorded, ready container.
func assertReplacementLive(t *testing.T, rig *startRig, gen int) {
	t.Helper()
	if ok, _ := rig.eng.Running(t.Context(), containerOf(gen)); !ok {
		t.Fatalf("generation %d's container is not running", gen)
	}
	if runs := rig.m.Runs(); len(runs) != 1 {
		t.Fatalf("the manager holds %v", runs)
	}
	b, err := os.ReadFile(filepath.Join(rig.dir, "run.json"))
	var st state
	if err != nil || json.Unmarshal(b, &st) != nil || st.Generation != gen || st.Failed {
		t.Fatalf("the run's record: %s (%v)", b, err)
	}
	if _, err := ReadStatus(filepath.Join(rig.dir, "io")); err != nil {
		t.Fatalf("generation %d's status file: %v", gen, err)
	}
	if c, r := rig.nw.counts(); c-r != 1 {
		t.Fatalf("network created %d, removed %d: the run has none", c, r)
	}
	for _, tok := range rig.srv.revokedTokens() {
		if tok == "irt_"+containerOf(gen) {
			t.Fatalf("generation %d's credential was revoked", gen)
		}
	}
	if row := rig.srv.current(); row.Phase != PhaseReady || row.Generation != gen {
		t.Fatalf("the row is %+v", row)
	}
}

// A newer generation that starts while a failed older one is still stopping its container waits
// for that teardown, rather than coming up only to have the old one remove its container,
// network, record and status file from under it.
func TestANewGenerationDuringAStaleStopIsLeftWhole(t *testing.T) {
	t.Parallel()
	rig := newStartRig(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	rig.eng.stopping = func(c string) {
		if c == containerOf(0) {
			once.Do(func() { close(entered) })
			<-release
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	stale := make(chan error, 1)
	go func() {
		_, err := rig.m.Create(ctx, startSpec(0))
		stale <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("generation 0 never began its teardown")
	}
	rig.eng.mu.Lock()
	rig.eng.up[1] = true
	rig.eng.mu.Unlock()
	fresh := make(chan error, 1)
	go func() {
		_, err := rig.m.Create(t.Context(), startSpec(1))
		fresh <- err
	}()
	time.Sleep(300 * time.Millisecond) // generation 1 gets every chance to come up meanwhile
	close(release)
	for _, c := range []struct {
		name string
		ch   chan error
		ok   bool
	}{{"generation 0", stale, false}, {"generation 1", fresh, true}} {
		select {
		case err := <-c.ch:
			if (err == nil) != c.ok {
				t.Fatalf("%s: %v", c.name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s never finished", c.name)
		}
	}
	assertReplacementLive(t, rig, 1)
}

// An older generation whose credential's answer arrives after a newer generation started stands
// down: it neither detaches nor removes the newer one, and its own credential is revoked.
func TestALateCredentialDoesNotDisturbTheNewerGeneration(t *testing.T) {
	t.Parallel()
	rig := newStartRig(t)
	minted, release := make(chan struct{}), make(chan struct{})
	rig.srv.minted = func(gen int) {
		if gen == 0 {
			close(minted)
			<-release
		}
	}
	stale := make(chan error, 1)
	go func() {
		_, err := rig.m.Create(t.Context(), startSpec(0))
		stale <- err
	}()
	select {
	case <-minted:
	case <-time.After(10 * time.Second):
		t.Fatal("generation 0's credential was never minted")
	}
	rig.eng.mu.Lock()
	rig.eng.up[1] = true
	rig.eng.mu.Unlock()
	if _, err := rig.m.Create(t.Context(), startSpec(1)); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case err := <-stale:
		if err == nil || !strings.Contains(err.Error(), "newer generation") {
			t.Fatalf("the late start: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the late start never finished")
	}
	assertReplacementLive(t, rig, 1)
	if got := rig.srv.revokedTokens(); len(got) != 1 || got[0] != "irt_"+containerOf(0) {
		t.Fatalf("revoked %v, want generation 0's alone", got)
	}
}

// A start still waiting for its container when the run is removed stops waiting at once, and
// neither tears down again nor reports failed (or ready) over the removal.
func TestAStartEndsWhenItsRunIsRemoved(t *testing.T) {
	t.Parallel()
	rig := newStartRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := rig.m.Create(ctx, startSpec(0)) // its time would run for most of an hour
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for rig.srv.current().Phase != PhaseCloning {
		if time.Now().After(deadline) {
			t.Fatal("the start never began cloning")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := rig.m.Remove(t.Context(), startRun, true); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "removed") || strings.Contains(err.Error(), "cleanup failed") {
			t.Fatalf("the start: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the start is still waiting after its run was removed")
	}
	cancel()
	phases := rig.srv.phases()
	if last := phases[len(phases)-1]; last != PhaseRemoved {
		t.Fatalf("phases %v: the removal was overwritten", phases)
	}
	if row := rig.srv.current(); row.Phase != PhaseRemoved || row.Generation != 0 {
		t.Fatalf("row %+v", row)
	}
	if rig.eng.live() != 0 || len(rig.m.Runs()) != 0 {
		t.Fatal("a container or the run is left")
	}
	if _, err := os.Stat(rig.dir); !os.IsNotExist(err) {
		t.Fatal("the run's directory is left")
	}
	if _, r := rig.nw.counts(); r != 1 {
		t.Fatalf("the network was removed %d times, want once (by the removal)", r)
	}
	if got := rig.srv.revokedTokens(); len(got) != 1 {
		t.Fatalf("revoked %v, want once (by the removal)", got)
	}
}

// A removal run again (its answer lost, or the host client restarted) keeps the checkout the first
// one kept, never deleting the run's only copy of its work; a partial clone beside it goes, as do
// the run's record (its credential) and io. A run with only a partial clone keeps nothing.
func TestARepeatedRemovalKeepsTheCheckout(t *testing.T) {
	t.Parallel()
	rig := newStartRig(t)
	work := filepath.Join(rig.dir, "work")
	checkout := filepath.Join(work, "app")
	for _, d := range []string{filepath.Join(checkout, ".git"), filepath.Join(work, "app.clone", ".git")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checkout, "wip.txt"), []byte("half done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	if _, err := rig.m.Create(ctx, startSpec(0)); err == nil {
		t.Fatal("the start came up")
	}
	kept := func(when string) {
		t.Helper()
		if b, err := os.ReadFile(filepath.Join(checkout, "wip.txt")); err != nil || string(b) != "half done\n" {
			t.Fatalf("%s: the checkout's work is gone: %v", when, err)
		}
		for _, gone := range []string{filepath.Join(work, "app.clone"), filepath.Join(rig.dir, "io"), filepath.Join(rig.dir, "run.json")} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Fatalf("%s: %s is left", when, gone)
			}
		}
	}
	for i, when := range []string{"the removal", "the removal again", "the removal after a restart"} {
		if i == 2 {
			rig.restart(t)
		}
		res, err := rig.m.Remove(t.Context(), startRun, true)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if !strings.Contains(res.CheckpointError, "kept") {
			t.Fatalf("%s: %+v, want why there is no checkpoint", when, res)
		}
		kept(when)
	}
	if rig.eng.live() != 0 {
		t.Fatal("a container is left")
	}

	// Only a partial clone of its repository: nothing to keep, so the run's directory goes.
	other := newStartRig(t)
	if err := os.MkdirAll(filepath.Join(other.dir, "work", "app.clone", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	octx, ocancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer ocancel()
	if _, err := other.m.Create(octx, startSpec(0)); err == nil {
		t.Fatal("the start came up")
	}
	other.restart(t)
	if _, err := other.m.Remove(t.Context(), startRun, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other.dir); !os.IsNotExist(err) {
		t.Fatal("a run with only a partial clone kept its directory")
	}
}

// A repository whose name ends in .clone: its checkout (work/app.clone) is the work, and only
// work/app.clone.clone is a clone in progress, through the first removal, a removal run again and
// one after a restart. What says so on the host (kept.json) names the checkout and holds no
// credential.
func TestAKeptCheckoutNamedLikeAClone(t *testing.T) {
	t.Parallel()
	rig := newStartRig(t)
	work := filepath.Join(rig.dir, "work")
	checkout := filepath.Join(work, "app.clone")
	for _, d := range []string{filepath.Join(checkout, ".git"), filepath.Join(work, "app.clone.clone", ".git")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checkout, "draft.txt"), []byte("draft\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := startSpec(0)
	spec.Repo = "https://github.com/acme/app.clone"
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(1500*time.Millisecond, cancel)
	if _, err := rig.m.Create(ctx, spec); err == nil {
		t.Fatal("the start came up")
	}
	for i, when := range []string{"the removal", "the removal again", "the removal after a restart"} {
		if i == 2 {
			rig.restart(t)
		}
		res, err := rig.m.Remove(t.Context(), startRun, true)
		if err != nil || !strings.Contains(res.CheckpointError, "kept") {
			t.Fatalf("%s: %+v %v", when, res, err)
		}
		if b, err := os.ReadFile(filepath.Join(checkout, "draft.txt")); err != nil || string(b) != "draft\n" {
			t.Fatalf("%s: the checkout's work is gone: %v", when, err)
		}
		if _, err := os.Stat(filepath.Join(work, "app.clone.clone")); !os.IsNotExist(err) {
			t.Fatalf("%s: the clone in progress is left", when)
		}
		b, err := os.ReadFile(filepath.Join(rig.dir, keptName))
		if err != nil || !strings.Contains(string(b), `"app.clone"`) || strings.Contains(string(b), "irt_") {
			t.Fatalf("%s: %s is %q (%v)", when, keptName, b, err)
		}
		for _, gone := range []string{"io", "run.json"} {
			if _, err := os.Stat(filepath.Join(rig.dir, gone)); !os.IsNotExist(err) {
				t.Fatalf("%s: %s is left", when, gone)
			}
		}
	}
}

// A start whose first credential is minted but not yet answered when the run is removed stands
// down once it is: the completed removal wins, and the start neither recreates the run's record,
// directory or network nor reports anything, and its credential is revoked.
func TestARemovalWinsOverAStartsInFlightCredential(t *testing.T) {
	t.Parallel()
	rig := newStartRig(t)
	minted, release := make(chan struct{}), make(chan struct{})
	rig.srv.minted = func(gen int) {
		close(minted)
		<-release
	}
	done := make(chan error, 1)
	go func() {
		_, err := rig.m.Create(t.Context(), startSpec(0))
		done <- err
	}()
	select {
	case <-minted:
	case <-time.After(10 * time.Second):
		t.Fatal("the start's credential was never minted")
	}
	if _, err := rig.m.Remove(t.Context(), startRun, true); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "removed") {
			t.Fatalf("the start: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the start never finished")
	}
	if _, err := os.Stat(rig.dir); !os.IsNotExist(err) {
		t.Fatal("the start recreated the run's directory after its removal")
	}
	if c, _ := rig.nw.counts(); c != 0 {
		t.Fatal("the start made the run's network after its removal")
	}
	if rig.eng.live() != 0 || len(rig.m.Runs()) != 0 {
		t.Fatal("a container or the run is left")
	}
	if p := rig.srv.phases(); len(p) != 0 {
		t.Fatalf("the start reported %v after its run's removal", p)
	}
	if got := rig.srv.revokedTokens(); len(got) != 1 || got[0] != "irt_"+containerOf(0) {
		t.Fatalf("revoked %v, want the start's credential", got)
	}
}
