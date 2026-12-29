package runner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// The host's side of a repository's environment (environment.go): it pins the file the runner found
// for the run's whole life, starts its services, and keeps every login of the run's out of the
// container while its setup and check run.

// NoServiceRoom starts the error of a start whose host has no room for the run's services: the
// scheduler, which books their memory from then on, places the run again.
const NoServiceRoom = "no room for the run's services: "

// environmentRecovery ends the error of a start that the repository's environment failed, with the way
// back from a bad file on the base branch.
const environmentRecovery = "\nIf " + EnvironmentFile + " on the base branch is what is wrong, every new V2 run of the repository fails like this: " +
	"start one without its environment (Retry without its environment on this run's page, or withoutEnvironment in the API) to fix the file, " +
	"prove it there with `intelligence environment try`, and land it."

// pullAllowance is how much longer a start may take for its services' images.
const pullAllowance = 10 * time.Minute

// setupTokenTTL is longer than any setup and check take, and than a renewal waits (RenewBefore).
const setupTokenTTL = 3 * time.Hour

// envStart is what a start knows of its run's environment, while it waits for the container.
type envStart struct {
	on         bool // the runner looks for the repository's file
	settled    bool // r.st.Environment is what the run uses (nil: none), and nothing the container says changes it
	worked     bool // an earlier container reached setup or work, possibly on another host
	wantInputs bool // the runner was asked for the inputs of a pinned setup
	cpus       float64
	memoryMB   int
	proof      string // what the runner has to hand back before the logins do (giveProof)
}

// loadEnvironment gives a new container the environment the run has pinned already, if it has.
func (m *Manager) loadEnvironment(ctx context.Context, r *run, root string, adopt bool) error {
	pin, ok, err := m.api.pinnedEnvironment(ctx, ownerPath(r.st.RunID), root, r.st.Container)
	if err != nil || !ok {
		return err
	}
	if err := m.applyLimits(ctx, r, pin, adopt); err != nil {
		return err
	}
	if adopt {
		// Only Create drives the setup handshake: its replay goes on with it, or replaces this container (rejoin).
		return nil
	}
	r.env.worked = pin.Worked
	return m.setEnvironment(ctx, r, pin.PinnedEnvironment)
}

// applyLimits runs before the runner gets the pin. On replay the container has yet
// to start. On adoption we have no local record of which limits reached the engine.
func (m *Manager) applyLimits(ctx context.Context, r *run, pin pinAnswer, running bool) error {
	if pin.NoRoom != "" {
		return errors.New(NoServiceRoom + pin.NoRoom)
	}
	if pin.CPUs <= 0 || pin.MemoryMB <= 0 {
		return nil // an older server or a run outside the scheduler
	}
	if running && (r.env.cpus != pin.CPUs || r.env.memoryMB != pin.MemoryMB) {
		eng, ok := m.cfg.Engine.(interface {
			UpdateLimits(context.Context, string, float64, int) error
		})
		if !ok {
			return errors.New("the container engine cannot update run limits")
		}
		if err := eng.UpdateLimits(ctx, r.st.Container, pin.CPUs, pin.MemoryMB); err != nil {
			return fmt.Errorf("updating the run's CPU and memory limits: %w", err)
		}
	}
	r.mu.Lock()
	r.env.cpus, r.env.memoryMB = pin.CPUs, pin.MemoryMB
	r.mu.Unlock()
	return nil
}

// setEnvironment records pin as the run's and hands it to its runner.
func (m *Manager) setEnvironment(ctx context.Context, r *run, pin PinnedEnvironment) error {
	env, err := pin.Environment()
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.st.Environment = &pin
	err = m.save(r)
	if err == nil && r.try == nil && env != nil && len(env.Secrets) > 0 {
		// The token the container started with has no route to them. A try keeps its setup token: it has
		// no run credential to renew one with, and no secret ever reaches it.
		if err = m.renewGateway(ctx, r); err != nil {
			err = fmt.Errorf("the gateway token: %w", err)
		}
	}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	r.env.settled = true
	b, err := json.Marshal(pin)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(r.dir, "io", EnvPinnedName), b, 0o600)
}

// pinFound pins the environment the runner found on origin, once it has said so. It reports how
// much longer the start may take for it.
func (m *Manager) pinFound(ctx context.Context, r *run) (time.Duration, error) {
	if r.try != nil {
		return m.pinTried(ctx, r)
	}
	b, err := readIO(r, EnvFoundName)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var left foundEnvironment
	if err := json.Unmarshal([]byte(b), &left); err != nil || !shaRE.MatchString(left.Commit) {
		return 0, errors.New("the runner's " + EnvFoundName + " is not an environment")
	}
	found := left.PinnedEnvironment
	// The host reads the file itself, before anything acts on it.
	if _, err := found.Environment(); err != nil {
		return 0, err
	}
	ans, err := m.api.pinEnvironment(ctx, r.st.owner(), r.st.Root, r.st.Container, r.st.Generation, found)
	if err != nil {
		if found.Found {
			return 0, fmt.Errorf("recording the run's environment: %w", err)
		}
		// A run with no file starts as it always has, whatever the server says.
		m.cfg.Logf("runner: run %s: recording that it has no environment: %v", r.st.RunID, err)
		ans = pinAnswer{PinnedEnvironment: found}
	}
	if err := m.applyLimits(ctx, r, ans, true); err != nil {
		return 0, err
	}
	if err := m.setEnvironment(ctx, r, ans.PinnedEnvironment); err != nil {
		return 0, err
	}
	if ans.PinnedEnvironment == found {
		m.giveSetup(ctx, r, left)
	}
	return m.startAllowance(r), nil // of the environment just set
}

// startAllowance is how much longer a start may take for the run's environment.
func (m *Manager) startAllowance(r *run) time.Duration {
	e := r.environment()
	if e == nil {
		return 0
	}
	return e.timeouts() + pullAllowance
}

// environment is the run's parsed environment, nil for none.
func (r *run) environment() *Environment {
	if r.st.Environment == nil {
		return nil
	}
	e, err := r.st.Environment.Environment() // setEnvironment refused one that does not parse
	if err != nil {
		return nil
	}
	return e
}

// environmentPhase does the host's part of a services, setup or check phase and gives the runner
// its go.
func (m *Manager) environmentPhase(ctx context.Context, r *run, phase string) error {
	e := r.environment()
	if e == nil {
		return fmt.Errorf("the runner reported %s, but the run has no environment", phase)
	}
	if err := m.isolate(ctx, r); err != nil {
		return err
	}
	if r.setup != nil {
		r.setup.begun = true
	}
	switch {
	case phase == PhaseSetup && r.setup.given() && r.setup.again == "":
		// Before the runner can use it: whoever follows the start knows what to do if it does not serve.
		if err := m.noteStep(r, func(st *startRecord) { st.SavedID, st.Saved = r.setup.id, &r.setup.copy }); err != nil {
			return err
		}
		if err := writeFileAtomic(filepath.Join(r.dir, "io", EnvSetupCopyName), nil, 0o600); err != nil {
			return err
		}
	case phase == PhaseCheck && r.try != nil && r.try.beforeCheck != nil:
		// The setup is over and nothing of it runs (confine): what it left stays as it is until the go.
		if err := r.try.beforeCheck(ctx); err != nil {
			return err
		}
	case phase == PhaseServices:
		if err := m.startServices(ctx, r, *e, r.env.cpus); err != nil {
			if ctx.Err() != nil || errors.Is(err, errRunRemoved) || m.stillStarting(r) != nil {
				return err
			}
			return environmentError(err)
		}
	}
	return writeFileAtomic(filepath.Join(r.dir, "io", envGoName(phase)), []byte("go\n"), 0o600)
}

// isolate takes the run's logins out of the container before the setup's first command: its gateway
// token gives way to one that opens tunnels only (no provider, no PDW, no secret), and its agent
// socket, which fetches Git tokens and secrets, refuses everything. The run's record says so first, for
// a host client that restarts meanwhile.
func (m *Manager) isolate(ctx context.Context, r *run) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.st.Isolated {
		return nil
	}
	r.closed.Store(true)
	r.st.Isolated = true
	if err := m.save(r); err != nil {
		return err
	}
	if err := m.renewGateway(ctx, r); err != nil {
		return fmt.Errorf("the setup's gateway token: %w", err)
	}
	return nil
}

// giveProof leaves the runner a random value in the io directory. The runner takes it before
// anything of the repository's runs and hands it back once none of that is left running.
func (m *Manager) giveProof(r *run) error {
	r.env.proof = rand.Text()
	return writeFileAtomic(filepath.Join(r.dir, "io", EnvProofName), []byte(r.env.proof), 0o600)
}

// restoreLogins gives the container back what isolate took, before any agent starts. The status that
// says the setup and check are over does not count alone, for the setup could write it: the
// host's proof does.
func (m *Manager) restoreLogins(ctx context.Context, r *run) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.st.Isolated {
		return nil
	}
	if done, err := readIO(r, EnvDoneName); err != nil || r.env.proof == "" || done != r.env.proof {
		return environmentError(errors.New("the container said its setup was over while it was still running"))
	}
	if r.try != nil {
		return nil // a try has no logins to give back
	}
	r.st.Isolated = false
	if err := m.renewGateway(ctx, r); err != nil {
		r.st.Isolated = true
		return fmt.Errorf("the gateway token: %w", err)
	}
	r.closed.Store(false)
	return nil
}

// maxIOFile is more than any environment file the runner leaves for the host.
const maxIOFile = 1 << 20

// readIO reads a file the container left in its io directory: a regular one, and no more of it
// than maxIOFile, whatever is there.
func readIO(r *run, name string) (string, error) {
	root, err := os.OpenRoot(filepath.Join(r.dir, "io"))
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	return readRootRegularBounded(root, name, maxIOFile)
}

// finderBefore is the run's container on this host when it had no repository (its project
// finder's) and spec's has one, nil otherwise. Its agent's session is reported while its daemon still
// answers.
func (m *Manager) finderBefore(ctx context.Context, spec CreateSpec) *run {
	if spec.Repo == "" || spec.BotID != "" {
		return nil
	}
	r := m.record(spec.RunID)
	if r == nil || r.st.Repo != "" {
		return nil
	}
	if err := m.reportAgentSessions(ctx, r); err != nil {
		m.cfg.Logf("runner: run %s: reporting its project finder's session: %v", spec.RunID, err)
	}
	return r
}

// dropFinderWork removes the work directory a project finder's container left, its HOME included,
// and returns its transcripts' receipts. The finder is an agent of the run: a git configuration,
// a hook or a checkout it left would otherwise have a say in the clone, and so in the environment that
// is pinned from it.
func (m *Manager) dropFinderWork(finder *run) ([]TranscriptFile, error) {
	if finder == nil {
		return nil, nil
	}
	finder.mu.Lock()
	defer finder.mu.Unlock()
	m.collectTranscripts(finder)
	if err := removeRunDir(filepath.Join(finder.dir, "work")); err != nil {
		return nil, fmt.Errorf("removing its project finder's work directory: %w", err)
	}
	return finder.st.Transcripts, nil
}

// checkEnv is the `env` arguments that give the checks a `runner gate`, land or verify runs the
// run's environment, from the host's own record of it; none for a run without one.
func (r *run) checkEnv() []string {
	e := r.environment()
	if e == nil || (len(e.Env) == 0 && len(e.Services) == 0) {
		return nil
	}
	b, err := json.Marshal(e.forChecks())
	if err != nil {
		return nil
	}
	return []string{EnvCheckEnvironment + "=" + string(b)}
}

// withVars is argv run with the environment variables vars.
func withVars(argv, vars []string) []string {
	if len(vars) == 0 {
		return argv
	}
	return append(append([]string{"env"}, vars...), argv...)
}

// removeServices removes the services of one generation of a run, on an engine that has any.
func (m *Manager) removeServices(ctx context.Context, runID string, generation int) error {
	eng, ok := m.cfg.Engine.(ServiceEngine)
	if !ok {
		return nil
	}
	if err := eng.RemoveServices(ctx, runID, generation); err != nil {
		return fmt.Errorf("removing its services: %w", err)
	}
	return nil
}

type pinAnswer struct {
	Worked bool `json:"worked,omitempty"`
	Pinned bool `json:"pinned"`
	PinnedEnvironment
	// NoRoom is why the run's host cannot take its services beside what it already holds.
	NoRoom   string  `json:"no_room,omitempty"`
	CPUs     float64 `json:"cpus,omitempty"`
	MemoryMB int     `json:"memory_mb,omitempty"`
}

// pinnedEnvironment is the environment the run has pinned; ok false when it has settled none.
func (a api) pinnedEnvironment(ctx context.Context, owner, root, container string) (pinAnswer, bool, error) {
	var out pinAnswer
	err := a.post(ctx, owner+"/environment/pinned", root, map[string]string{"container_id": container}, &out)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return pinAnswer{}, false, nil // a server from before environments
	}
	return out, err == nil && out.Pinned, err
}

// pinEnvironment pins found for the run unless it has one, and answers with the one it has.
func (a api) pinEnvironment(ctx context.Context, owner, root, container string, generation int, found PinnedEnvironment) (pinAnswer, error) {
	var out pinAnswer
	err := a.post(ctx, owner+"/environment", root, map[string]any{"container_id": container, "generation": generation,
		"found": found.Found, "commit": found.Commit, "source": found.Source}, &out)
	if err == nil && !out.Pinned {
		err = errors.New("the server kept no environment")
	}
	return out, err
}

// SetupRoute is the only route of a setup's gateway token, which opens the gateway's CONNECT port and
// nothing else (RouteEgress names no route of its own).
const SetupRoute = gatewayauth.RouteEgress

// deriveSetupToken derives a setup's gateway token from a run's credential.
func (a api) deriveSetupToken(ctx context.Context, root, container string, ttl time.Duration) (GatewayToken, error) {
	return a.deriveRoutes(ctx, root, container, []string{SetupRoute}, ttl)
}
