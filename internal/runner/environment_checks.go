package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// The environment of a repair run's checks (README, Repository environments, A bad file on the base
// branch). A run started without its environment has no services and none of the file's values, so a
// required check that needs them could never pass, and the repaired file never land. For a commit
// that passed a try of the run, its checks therefore get that commit's environment: the host starts
// the file's services beside the run container for as long as the checks take, and the runner runs
// the file's setup first, in a checkout of its own, then every check as it always does.
//
// The file is the server's record of the passed try, never the container's word. The services are
// ones any run of that commit would have, fenced, labelled and removed with the run's; what the run
// pinned, none, stays as it is.

// repairs says that the run was started without its environment.
func (r *run) repairs() bool { return r.st.Environment != nil && r.st.Environment.Without }

const (
	// checkRoomWait is how long checks wait for room for their services, asking each checkRoomEvery.
	checkRoomWait  = 10 * time.Minute
	checkRoomEvery = 10 * time.Second
)

// checkEnvironmentFor is the `env` arguments for the checks of commit sha in r's container, whose
// services run until done is called. For all but a repair run that is checkEnv, and nothing starts.
func (m *Manager) checkEnvironmentFor(ctx context.Context, r *run, sha string) (vars []string, done func(), err error) {
	if !r.repairs() {
		return r.checkEnv(), func() {}, nil
	}
	select {
	case r.checking <- struct{}{}: // a gate's checks and a land's would take each other's services away
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	free := func() { <-r.checking }
	source, err := m.bookChecks(ctx, r, sha)
	if err != nil || source == "" {
		free()
		return nil, func() {}, err
	}
	done = func() {
		defer free()
		cctx, cancel := m.cleanupContext(ctx)
		defer cancel()
		m.dropCheckServices(cctx, r)
	}
	e, err := ParseEnvironment([]byte(source))
	if err == nil {
		// Whatever a host client that died left has these services' names.
		err = m.removeServices(ctx, r.st.RunID, r.st.Generation)
	}
	if err == nil {
		sctx, cancel := context.WithTimeout(ctx, pullAllowance+e.timeouts())
		err = m.startServices(sctx, r, e, r.env.cpus)
		cancel()
	}
	if err != nil {
		done()
		return nil, nil, fmt.Errorf("the services of %s at %s, for its checks: %w", EnvironmentFile, short(sha), err)
	}
	c := e.forChecks()
	c.Setup = e.Setup
	if c.Setup == nil {
		c.Setup = &EnvSetup{TimeoutSeconds: int(DefaultSetupTimeout / time.Second)} // AgentsSetup, if there is one
	}
	b, err := json.Marshal(c)
	if err != nil {
		done()
		return nil, nil, err
	}
	return []string{EnvCheckEnvironment + "=" + string(b)}, done, nil
}

// bookChecks is the environment file that passed a try of r at sha, its services' memory booked; "" when
// none did. It waits a while for room.
func (m *Manager) bookChecks(ctx context.Context, r *run, sha string) (string, error) {
	for until := time.Now().Add(checkRoomWait); ; {
		var out struct {
			Source string `json:"source"`
			NoRoom string `json:"no_room"`
		}
		if err := m.api.post(ctx, r.st.owner()+"/environment/checks", r.currentRoot(),
			map[string]any{"container_id": r.st.Container, "commit": sha}, &out); err != nil {
			return "", fmt.Errorf("asking the server for the environment of the checks: %w", err)
		}
		if out.NoRoom == "" {
			return out.Source, nil
		}
		if time.Now().After(until) {
			return "", errors.New("no room for the services of the checks now, try again later: " + out.NoRoom)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(checkRoomEvery):
		}
	}
}

// dropCheckServices removes the services r's checks had and what was booked for them. What it cannot
// remove goes with the run container, and stays booked until then.
func (m *Manager) dropCheckServices(ctx context.Context, r *run) {
	err := m.removeServices(ctx, r.st.RunID, r.st.Generation)
	if err == nil {
		err = m.api.post(ctx, r.st.owner()+"/environment/checks/finish", r.currentRoot(), map[string]any{"container_id": r.st.Container}, nil)
	}
	if err != nil {
		m.cfg.Logf("runner: run %s: after its checks: %v", r.st.RunID, err)
	}
}

// setUpCheck names the outcome of a setup that failed before the checks.
const setUpCheck = "environment-setup"

// setUpChecks runs the setup EnvCheckEnvironment in env asks for, if it does, on a checkout of sha at
// dir, apart from the one the checks get, as a run's setup is. nil when the checks can go on.
func setUpChecks(ctx context.Context, env []string, repo, sha, dir string) *GateOutcome {
	var e checkEnvironment
	if v := envOf(env, EnvCheckEnvironment); v == "" || json.Unmarshal([]byte(v), &e) != nil || e.Setup == nil {
		return nil // runCheck says what is wrong with one that does not parse
	}
	start := time.Now()
	err := func() error {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		if _, err := git(ctx, env, repo, "worktree", "add", "--detach", "--force", dir, sha); err != nil {
			return err
		}
		defer func() {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, _ = git(cctx, env, repo, "worktree", "remove", "--force", dir)
			_ = os.RemoveAll(dir)
			_, _ = git(cctx, env, repo, "worktree", "prune")
		}()
		run := e.Setup.Run
		if len(run) == 0 && isScript(filepath.Join(dir, AgentsSetup)) {
			run = []string{"./" + AgentsSetup}
		}
		limit := time.Duration(e.Setup.TimeoutSeconds) * time.Second
		sctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		with := e.apply(withoutEnv(env, EnvCheckEnvironment))
		for _, cmd := range run {
			if err := runEnvironmentCommand(sctx, with, dir, "setup", cmd, limit); err != nil {
				return err
			}
		}
		return nil
	}()
	if err == nil {
		return nil
	}
	return &GateOutcome{Name: setUpCheck, Run: "the setup of " + EnvironmentFile, Required: true, Result: GateFail, ExitCode: 1,
		DurationMS: time.Since(start).Milliseconds(), Output: cleanOutput(failureText(err))}
}

// isScript says whether name is an executable file.
func isScript(name string) bool {
	fi, err := os.Stat(name)
	if err != nil || fi == nil {
		return false
	}
	return fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
}
