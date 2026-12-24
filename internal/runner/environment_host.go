package runner

import (
	"context"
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

// pullAllowance is how much longer a start may take for its services' images.
const pullAllowance = 10 * time.Minute

// setupTokenTTL is longer than any setup and check take.
const setupTokenTTL = MaxEnvironmentTotal + pullAllowance

// envStart is what a start knows of its run's environment, while it waits for the container.
type envStart struct {
	on       bool // the runner looks for the repository's file
	pinned   bool // settled: r.st.Environment is what the run uses
	cpus     float64
	isolated bool // the container has only the setup's token, and its agent socket is closed
}

// loadEnvironment gives a new container the environment the run has pinned already, if it has.
func (m *Manager) loadEnvironment(ctx context.Context, r *run) error {
	pin, ok, err := m.api.pinnedEnvironment(ctx, r.st.owner(), r.st.Root, r.st.Container)
	if err != nil || !ok {
		return err
	}
	return m.setEnvironment(r, pin)
}

// setEnvironment records pin as the run's and hands it to its runner.
func (m *Manager) setEnvironment(r *run, pin PinnedEnvironment) error {
	if _, err := pin.Environment(); err != nil {
		return err
	}
	r.st.Environment = &pin
	if err := m.save(r); err != nil {
		return err
	}
	r.env.pinned = true
	b, err := json.Marshal(pin)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(r.dir, "io", EnvPinnedName), b, 0o600)
}

// pinFound pins the environment the runner found on origin, once it has said so. It reports how
// much longer the start may take for it.
func (m *Manager) pinFound(ctx context.Context, r *run) (time.Duration, error) {
	b, err := os.ReadFile(filepath.Join(r.dir, "io", EnvFoundName))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var found PinnedEnvironment
	if err := json.Unmarshal(b, &found); err != nil || !shaRE.MatchString(found.Commit) {
		return 0, errors.New("the runner's " + EnvFoundName + " is not an environment")
	}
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
	if ans.NoRoom != "" {
		return 0, errors.New(NoServiceRoom + ans.NoRoom)
	}
	return m.startAllowance(r), m.setEnvironment(r, ans.PinnedEnvironment)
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
	if phase == PhaseServices {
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
// socket, which fetches Git tokens and secrets, refuses everything.
func (m *Manager) isolate(ctx context.Context, r *run) error {
	if r.env.isolated {
		return nil
	}
	r.closed.Store(true)
	r.env.isolated = true
	g, err := m.api.deriveSetupToken(ctx, r.st.Root, r.st.Container, setupTokenTTL)
	if err != nil {
		return fmt.Errorf("the setup's gateway token: %w", err)
	}
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(r.dir, "io", GatewayName), b, 0o600)
}

// restoreLogins gives the container back what isolate took, once its setup and check are done and
// before any agent starts.
func (m *Manager) restoreLogins(ctx context.Context, r *run) error {
	if !r.env.isolated {
		return nil
	}
	if err := m.renewGateway(ctx, r); err != nil {
		return fmt.Errorf("the gateway token: %w", err)
	}
	r.env.isolated = false
	r.closed.Store(false)
	return nil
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
	Pinned bool `json:"pinned"`
	PinnedEnvironment
	// NoRoom is why the run's host cannot take its services beside what it already holds.
	NoRoom string `json:"no_room,omitempty"`
}

// pinnedEnvironment is the environment the run has pinned; ok false when it has settled none.
func (a api) pinnedEnvironment(ctx context.Context, owner, root, container string) (PinnedEnvironment, bool, error) {
	var out pinAnswer
	err := a.post(ctx, owner+"/environment/pinned", root, map[string]string{"container_id": container}, &out)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return PinnedEnvironment{}, false, nil // a server from before environments
	}
	return out.PinnedEnvironment, err == nil && out.Pinned, err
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

// deriveSetupToken derives a gateway token that opens the gateway's CONNECT port and nothing else
// (gatewayauth.RouteEgress names no route of its own).
func (a api) deriveSetupToken(ctx context.Context, root, container string, ttl time.Duration) (GatewayToken, error) {
	return a.deriveRoutes(ctx, root, container, []string{gatewayauth.RouteEgress}, ttl)
}
