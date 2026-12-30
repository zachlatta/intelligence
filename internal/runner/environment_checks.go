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
// required check that needs them could never pass. A commit that changes the file has its checks elsewhere
// (environment_own.go). For any other commit that passed a try of the run (the file stands and what its
// setup runs was repaired), and for a deploy's smoke checks, they get that commit's environment: the host starts
// the file's services beside the run container for as long as the checks take, over a restart of the host
// client too, and the runner runs the file's setup first, in a checkout of its own, then every check as
// it always does.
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

// checkHold is the services of a repair run's checks. They are the tracked attempt's they were started
// for (attempt.go), not of the command that waits for it nor of this host client: they go when the attempt
// is over, whoever started it (followChecks).
type checkHold struct {
	attempt string        // attemptDirName, once there is one
	over    chan struct{} // closed once the services are gone
}

// checkEnvironmentFor is the `env` arguments for the checks of commit sha in r's container, for an attempt
// that is about to start. For all but a repair run that is checkEnv, and hold is nil: nothing starts. A
// repair run gets the file that passed a try at sha only when it is the base branch's. The
// caller ends hold (endChecks), or has it follow the attempt (followChecks).
func (m *Manager) checkEnvironmentFor(ctx context.Context, r *run, sha string) (vars []string, hold *checkHold, err error) {
	if !r.repairs() {
		return r.checkEnv(), nil, nil
	}
	// They run beside the run's logins, so only in a setup the base branch has: a tried file that is not that
	// one has its checks in a container of its own (environment_own.go), or none.
	base, err := m.readSetupChange(ctx, r, sha, true, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	if hold, err = r.holdChecks(ctx); err != nil { // a gate's checks and a land's would take each other's services away
		return nil, nil, err
	}
	source, err := m.bookChecks(ctx, r, sha)
	if err != nil || source == "" {
		r.releaseChecks(hold)
		return nil, nil, err
	}
	if !base.older && EnvironmentFingerprint(source) != base.BaseFile {
		m.endChecks(ctx, r, hold)
		return nil, nil, nil
	}
	e, err := ParseEnvironment([]byte(source))
	if err == nil {
		// Whatever a host client that died left has these services' names.
		err = m.removeServices(ctx, r.st.RunID, r.st.Generation)
	}
	if err == nil {
		sctx, cancel := context.WithTimeout(ctx, pullAllowance+e.timeouts())
		r.mu.Lock()
		cpus := r.env.cpus
		r.mu.Unlock()
		err = m.startServices(sctx, r, e, cpus)
		cancel()
	}
	if err != nil {
		m.endChecks(ctx, r, hold)
		return nil, nil, fmt.Errorf("the services of %s at %s, for its checks: %w", EnvironmentFile, short(sha), err)
	}
	c := e.forChecks()
	c.Setup = e.Setup
	if c.Setup == nil {
		c.Setup = &EnvSetup{TimeoutSeconds: int(DefaultSetupTimeout / time.Second)} // AgentsSetup, if there is one
	}
	b, err := json.Marshal(c)
	if err != nil {
		m.endChecks(ctx, r, hold)
		return nil, nil, err
	}
	return []string{EnvCheckEnvironment + "=" + string(b)}, hold, nil
}

// holdChecks waits until no checks of r have services, and has the next ones be the caller's.
func (r *run) holdChecks(ctx context.Context) (*checkHold, error) {
	select {
	case r.checking <- struct{}{}:
		return &checkHold{over: make(chan struct{})}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *run) releaseChecks(hold *checkHold) {
	close(hold.over)
	<-r.checking
}

// endChecks removes the services of hold, nil for none.
func (m *Manager) endChecks(ctx context.Context, r *run, hold *checkHold) {
	if hold == nil {
		return
	}
	cctx, cancel := m.cleanupContext(ctx)
	defer cancel()
	m.dropCheckServices(cctx, r)
	r.releaseChecks(hold)
}

// followChecks ends hold, nil for none, once the attempt meta names is over. When this host client stops
// first, the services stay beside the attempt, for the next one to follow (resumeChecks).
func (m *Manager) followChecks(r *run, hold *checkHold, meta attemptMeta) {
	if hold == nil {
		return
	}
	hold.attempt = attemptDirName(meta.Kind, meta.CommandID)
	r.held.Store(hold)
	m.background(func(ctx context.Context) {
		if m.awaitAttemptOver(ctx, r, meta) {
			m.endChecks(ctx, r, hold)
		}
	})
}

// awaitAttemptOver waits until the attempt has ended, died or been removed; false when ctx ended first.
// One that cannot be told dead is running.
func (m *Manager) awaitAttemptOver(ctx context.Context, r *run, meta attemptMeta) bool {
	ioDir, dirName := filepath.Join(r.dir, "io"), attemptDirName(meta.Kind, meta.CommandID)
	metaPath := attemptMetaPath(r, meta.Kind, meta.CommandID)
	tick := time.NewTicker(m.attemptPoll())
	defer tick.Stop()
	// It may be starting still, with no pid yet.
	probe := time.Now().Add(max(attemptStartTimeout, m.attemptLiveness()))
	for {
		if _, ended := readAttemptOutcomeIn(ioDir, dirName); ended || !exists(metaPath) || !attemptDirExistsNoFollow(ioDir, dirName) {
			return true
		}
		if time.Now().After(probe) {
			st, _, _, _ := m.inspectAttempt(ctx, r, meta.Kind, meta.CommandID, meta.Sha)
			if ctx.Err() == nil && st != attemptStateRunning && st != attemptStateUnknown {
				return true
			}
			probe = time.Now().Add(m.attemptLiveness())
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
}

// awaitChecksOver waits for the services of the attempt dirName, which is over, to be gone.
func (r *run) awaitChecksOver(ctx context.Context, dirName string) {
	if hold := r.held.Load(); hold != nil && hold.attempt == dirName {
		select {
		case <-hold.over:
		case <-ctx.Done():
		}
	}
}

// resumeChecks is for a run a restarted host client found: the services of checks that go on in its
// container stay until those are over, and any others, of checks that are not running, go.
func (m *Manager) resumeChecks(ctx context.Context, r *run) {
	hold, err := r.holdChecks(ctx)
	if err != nil {
		return
	}
	metas, _ := filepath.Glob(filepath.Join(r.dir, attemptsDirName, "*.json"))
	for _, path := range metas {
		meta, err := readAttemptMeta(path)
		if err != nil || !meta.Services || meta.Container != r.st.Container {
			continue
		}
		if _, ended := readAttemptOutcomeIn(filepath.Join(r.dir, "io"), attemptDirName(meta.Kind, meta.CommandID)); !ended {
			m.followChecks(r, hold, meta)
			return
		}
	}
	m.endChecks(ctx, r, hold)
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

// setUpChecks runs the setup EnvCheckEnvironment in env asks for, if it does, on a checkout of sha beside
// scratch, apart from the one the checks get, as a run's setup is. nil when the checks can go on.
func setUpChecks(ctx context.Context, env []string, repo, sha, scratch string) *GateOutcome {
	var e checkEnvironment
	if v := envOf(env, EnvCheckEnvironment); v == "" || json.Unmarshal([]byte(v), &e) != nil || e.Setup == nil {
		return nil // runCheck says what is wrong with one that does not parse
	}
	start := time.Now()
	err := func() error {
		dir, cleanup, err := addScratchWorktree(ctx, env, repo, scratch, sha)
		if err != nil {
			return err
		}
		defer cleanup()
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
