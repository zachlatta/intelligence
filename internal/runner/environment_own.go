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
	"slices"
	"strings"
	"time"
)

// The checks of a commit that changes the environment file (README, Repository environments, A
// commit that changes the file). The run is pinned to the setup it started with, so its gate's and
// land's checks would judge such a commit with the old one. Once that very commit, with that very file,
// has passed a try of the run, they run in the setup it brings instead; until then they do not run, and
// say to try it first.
//
// That setup has not landed, so nobody has signed it off: it gets what a try gets and no more. The
// checks run in a second container, empty as a try's and made by the same code (makeTry), with no
// login, PDW access, secret or agent socket for its whole life. The run's container, agents and pinned
// environment are not part of it, it is removed afterwards, and nothing of it is kept or copied into
// anything another run starts from. What is run is read from the commit in the run's container before
// the setup has run anywhere, and an outcome missing for any of it is no result.

// ownRun is one use of an empty container for a commit's checks.
type ownRun struct {
	attempt string // attemptKindGate or attemptKindLand
	command string
	kind    string // ownGate or ownLand
	change  setupChange
}

const ownResultsDirName = "own-checks" // in the run's directory, which no container sees

// ownResultPath is where the host keeps what the checks of a gate command gave, for the command
// delivered again.
func ownResultPath(r *run, command string) string {
	return filepath.Join(r.dir, ownResultsDirName, attemptKindGate+"-"+command+".json")
}

// readSetupChange asks r's container what sha does to the environment file (setupChange). The runner is
// named by its path, as in a container of the commit's own: the run's PATH has no say in which one answers.
func (m *Manager) readSetupChange(ctx context.Context, r *run, sha string, fetch bool, reviewed []string, approval *LandApproval) (setupChange, error) {
	var c setupChange
	argv := []string{RunnerBinary, "runner", "setup-change", "--sha", sha}
	if fetch {
		argv = append(argv, "--fetch")
	}
	var vars []string
	if approval != nil {
		// V2 requires the original commit itself, even with a saved patch.
		// A missing commit must stop both comparisons before checks.
		a := *approval
		a.Patch = nil
		b, err := json.Marshal(a)
		if err != nil {
			return c, err
		}
		vars = append(vars, setupApprovalEnv+"="+string(b))
	}
	if len(reviewed) > 0 {
		vars = append(vars, GateReviewedEnv+"="+strings.Join(reviewed, ","))
	}
	res, err := m.cfg.Engine.Exec(ctx, r.st.Container, m.cfg.User, WorkDir, withVars(argv, vars))
	if err == nil && res.ExitCode == 2 && strings.Contains(res.Output, "usage: intelligence runner") {
		// A container started before the runner knew the question keeps that runner. Its commits are checked
		// as they were then, in the run's own setup: no other is started for them.
		return setupChange{Commit: sha, older: true}, nil
	}
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("(exit %d): %s", res.ExitCode, lastLines(redactOutput(res.Output), maxFailureLines))
	}
	if err == nil {
		err = lastJSON(res.Output, &c)
	}
	if err == nil && (c.Commit != sha || (c.Changed && !shaRE.MatchString(c.Base))) {
		err = errors.New("the runner's answer is about another commit")
	}
	if err != nil {
		return c, fmt.Errorf("reading whether %s changes %s: %w", short(sha), EnvironmentFile, err)
	}
	return c, nil
}

// lastJSON reads the last line of a command's output that is a JSON object into v.
func lastJSON(output string, v any) error {
	for _, line := range slices.Backward(strings.Split(output, "\n")) {
		if strings.HasPrefix(line, "{") {
			return json.Unmarshal([]byte(line), v)
		}
	}
	return errors.New("the runner gave no answer")
}

// untried is why c may not be checked yet, "" when the file with the fingerprint tried passed a try
// at the commit.
func (c setupChange) untried(tried string) string {
	why := ""
	switch {
	case c.Problem != "":
		why = c.Problem
	case tried != c.Fingerprint:
		why = fmt.Sprintf("no passing try of %s with this file is recorded for this run", short(c.Commit))
	default:
		return ""
	}
	return fmt.Sprintf("%s: %s changes %s, so its checks run in the setup it brings, and %s. A commit made anew, by a rebase too, needs a try of its own. "+
		"Run `intelligence environment try` in the checkout until it passes, then have the checks run again (intelligence workflow next --recheck)",
		RunTheTryFirst, short(c.Commit), EnvironmentFile, why)
}

// ownGate is Gate for a commit that changes the environment file; nil for any other.
func (m *Manager) ownGate(ctx context.Context, r *run, command, sha string, reviewed []string) (*GateResult, error) {
	// An older gate's checks are of no more use, wherever they run.
	r.tries.supersede(attemptKindGate, command)
	if g := readOwnResult(r, command, sha); g != nil {
		return g, nil
	}
	c, err := m.readSetupChange(ctx, r, sha, false, reviewed, nil)
	if err != nil || !c.Changed {
		return nil, err
	}
	unlock, err := lockFile(ctx, attemptLockPath(r, attemptKindGate))
	if err != nil {
		return nil, err
	}
	err = m.stopPriorAttempts(ctx, r, attemptKindGate, command)
	unlock()
	if err != nil {
		return nil, err
	}
	tried, _, err := m.api.triedEnvironment(ctx, r, sha, 0)
	if err != nil {
		return nil, fmt.Errorf("asking the server for the commit's environment try: %w", err)
	}
	g := &GateResult{Head: sha, Source: c.Source, Checks: []GateOutcome{}, RebaseOf: c.RebaseOf}
	if why := c.untried(tried); why != "" {
		g.Checks = failedSetup(c.Checks, why)
		return g, nil
	}
	if len(c.Checks) == 0 {
		return g, nil
	}
	err = m.withOwnSetup(ctx, r, ownRun{attempt: attemptKindGate, command: command, kind: ownGate, change: c}, func(o ownChecks) error {
		g.Checks = o.Checks
		return writeOwnResult(r, command, *g)
	}, func() bool {
		saved := readOwnResult(r, command, sha)
		if saved != nil {
			g = saved
		}
		return saved != nil
	})
	return g, err
}

// failedSetup are the outcomes of checks whose setup is not there: it failed, and none of them ran.
func failedSetup(checks []GateCheck, why string) []GateOutcome {
	out := []GateOutcome{{Name: setUpCheck, Run: "the setup of " + EnvironmentFile, Required: true, Result: GateFail, ExitCode: 1, Output: cleanOutput(why)}}
	for _, heavy := range []bool{false, true} {
		for _, c := range checks {
			if c.Heavy == heavy {
				out = append(out, GateOutcome{Name: c.Name, Run: c.Run, Required: c.Required, Heavy: c.Heavy, Result: GateSkipped})
			}
		}
	}
	return out
}

func readOwnResult(r *run, command, sha string) *GateResult {
	var g GateResult
	b, err := os.ReadFile(ownResultPath(r, command))
	if err != nil || json.Unmarshal(b, &g) != nil || g.Head != sha {
		return nil
	}
	return &g
}

// writeOwnResult keeps g for command, and no older command's.
func writeOwnResult(r *run, command string, g GateResult) error {
	path := ownResultPath(r, command)
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b, 0o600)
}

// ownLandSetup is what a land has to do with the environment file.
type ownLandSetup struct {
	asked   bool       // the server and the container were asked for the rest
	own     bool       // the commit changes the file: its checks never run in the run's container
	checked *ownChecks // their outcomes; nil when there are none, or when the runner is about to refuse the land
	tried   string     // LandEnvironmentEnv
	shown   string     // LandSignoffEnv
	// withheld: the commit's file passed its try, and the container's runner is not told, for it cannot compare
	// it with the sign-off (olderRunnerLand).
	withheld bool
}

// olderRunnerLand is why a changed file that passed its try does not land from a container with a runner from
// before sign-offs showed the file. That runner itself can only say that it knows of no try.
const olderRunnerLand = "this run's container started before Intelligence compared a changed " + EnvironmentFile + " with what the sign-off showed, so no added or modified " +
	"version of it lands from this run, though its try passed. Nothing was pushed. Start a new run, whose container has the present runner, for this change"

// explain is res as the run is told of it.
func (l ownLandSetup) explain(res LandResult) LandResult {
	if l.withheld && res.Outcome == LandNotRun && strings.Contains(res.Detail, "no passing try of ") {
		res.Detail = olderRunnerLand
	}
	return res
}

// ownLandChecks runs the checks of a land of q.Sha that changes the environment file: all of them, whatever
// passed at a gate before (q.Attested). A commit that leaves the file alone, or that puts one back (tried
// is landAnyEnvironment), has its checks run as they always do.
func (m *Manager) ownLandChecks(ctx context.Context, r *run, q LandRequest) (ownLandSetup, error) {
	var tried, shown string
	err := whileServerAway(ctx, func() (err error) {
		tried, shown, err = m.api.triedEnvironment(ctx, r, q.Sha, q.RequestID)
		return err
	})
	if err != nil {
		return ownLandSetup{}, fmt.Errorf("asking the server for the commit's environment try: %w", err)
	}
	l := ownLandSetup{tried: tried, shown: shown}
	if tried == landAnyEnvironment {
		return l, nil
	}
	r.tries.supersede(attemptKindLand, q.CommandID)
	c, err := m.readSetupChange(ctx, r, q.Sha, true, nil, q.Approval)
	if err != nil {
		return l, err
	}
	if c.older && shown != signoffNotNeeded {
		// That runner does not compare what it lands with the sign-off, and read nothing for one. It lands
		// no changed file it has no passed try of, so it is told of none.
		l.withheld, l.tried = tried != "", ""
	}
	if l.own = c.Changed; !l.own {
		return l, nil
	}
	signed := shown == signoffNotNeeded || shown == environmentStep(c.BaseFile, c.Fingerprint)
	if c.untried(tried) != "" || !c.OnBase || (q.Approval != nil && !c.ApprovalOK) || !signed || len(c.Checks) == 0 {
		return l, nil
	}
	required, public := landCheckKinds(c.Checks)
	c.Checks = slices.Concat(required, public)
	err = m.withOwnSetup(ctx, r, ownRun{attempt: attemptKindLand, command: q.CommandID, kind: ownLand, change: c}, func(o ownChecks) error {
		l.checked = &o
		return nil
	}, func() bool { return false })
	return l, err
}

// supersede ends the checks of another command of the same kind that run in an empty container.
func (s *tryState) supersede(attempt, command string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil && s.cur.attempt == attempt && s.cur.command != command {
		s.cur.cancel()
	}
}

// take makes t the run's one try, once the one there is, or the checks, are over.
func (s *tryState) take(ctx context.Context, t *envTry) error {
	for {
		s.mu.Lock()
		cur := s.cur
		switch {
		case s.over:
			s.mu.Unlock()
			return errors.New("the run's container is going away")
		case cur == nil || cur.ended():
			s.cur = t
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		select {
		case <-cur.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// withOwnSetup runs o's checks in an empty container with the setup their commit brings, and gives done
// their outcomes: every check of o.change has one. A setup that fails now is one too (setUpCheck). have
// says, once it is this command's turn, that nothing is left to do.
func (m *Manager) withOwnSetup(ctx context.Context, r *run, o ownRun, done func(ownChecks) error, have func() bool) error {
	c := o.change
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := newEnvTry(c.Commit, cancel)
	t.attempt, t.command = o.attempt, o.command
	if err := r.tries.take(ctx, t); err != nil {
		return err
	}
	defer close(t.done)
	if have() {
		return nil
	}
	res := ownChecks{Sha: c.Commit, Base: c.Base, Kind: o.kind}
	setup, err := m.checkInOwnSetup(ctx, r, t, o, &res)
	if err != nil {
		return fmt.Errorf("the checks of %s in the setup it brings: %w", short(c.Commit), err)
	}
	if setup != "" {
		res.Checks = failedSetup(c.Checks, "the setup passed its try, and failed when it was started again for the checks: "+setup)
	}
	return done(res)
}

// checkInOwnSetup is one empty container, from the commit in the run's checkout to its removal. setup
// is why its setup failed.
func (m *Manager) checkInOwnSetup(ctx context.Context, r *run, t *envTry, o ownRun, res *ownChecks) (setup string, err error) {
	c := o.change
	pctx, cancel := context.WithTimeout(ctx, tryPrepare)
	defer cancel()
	if err := m.dropTry(pctx, r.dir); err != nil {
		return "", fmt.Errorf("an earlier try is not removed yet: %w", err)
	}
	packed, err := m.packTry(pctx, r, c.Commit, "--base", c.Base)
	if err != nil {
		return "", err
	}
	defer packed.drop()
	if t.source = packed.Environment.Source; EnvironmentFingerprint(t.source) != c.Fingerprint {
		return "", fmt.Errorf("the run's container packed another %s than the one tried", EnvironmentFile)
	}
	booked, err := m.bookOwnChecks(ctx, r, o, t.source)
	if err != nil {
		return "", err
	}
	out := m.tryIn(ctx, r, t, booked, packed.copyIn, func(ctx context.Context, tr *run) error {
		return m.execOwnChecks(ctx, tr, o, packed, res)
	})
	t.began("", m.now())
	out.Phases = t.phases
	m.endTry(ctx, r, booked.ID, &out)
	switch out.Result {
	case TryPassed:
		return "", nil
	case TryFailed:
		return out.Error, nil
	}
	return "", errors.New(out.Error)
}

// execOwnChecks runs o's checks in tr's container, whose environment is ready and whose setup has ended.
func (m *Manager) execOwnChecks(ctx context.Context, tr *run, o ownRun, packed *packedCommit, res *ownChecks) error {
	c := o.change
	// The commit again, from the host: the setup could write what the container was started with.
	name := "packs-" + strings.ToLower(rand.Text())
	io, err := os.OpenRoot(filepath.Join(tr.dir, "io"))
	if err != nil {
		return err
	}
	defer func() { _ = io.Close() }()
	if err := io.Mkdir(name, 0o700); err != nil {
		return err
	}
	for _, f := range tryCommitFiles {
		if err := copyRootFile(packed.root, filepath.Join(packed.name, f), func() (*os.File, error) {
			return io.OpenFile(filepath.Join(name, f), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		}); err != nil {
			return fmt.Errorf("copying the commit: %w", err)
		}
	}
	argv := []string{RunnerBinary, "runner", "checks", "--sha", c.Commit, "--base", c.Base, "--packs", filepath.Join(IODir, name), "--run", o.kind}
	// tr's environment is the file the server has a passed try of: its values and services.
	out, err := m.cfg.Engine.Exec(ctx, tr.st.Container, m.cfg.User, WorkDir, withVars(argv, tr.checkEnv()))
	if err = errors.Join(ctx.Err(), err); err != nil {
		return err // checks that were stopped say nothing, whatever they left
	}
	if out.ExitCode != 0 {
		return fmt.Errorf("the runner could not run them (exit %d): %s", out.ExitCode, lastLines(redactOutput(out.Output), maxFailureLines))
	}
	var got ownChecks
	if err := lastJSON(out.Output, &got); err != nil {
		return err
	}
	if got.Sha != c.Commit || got.Base != c.Base || got.Kind != o.kind {
		return errors.New("the runner checked something else")
	}
	return res.take(got.Checks, c.Checks)
}

// take makes got, what the container says of the checks want, c's outcomes: one for each of want, and
// nothing else. A land's public checks are not run once a required one failed.
func (c *ownChecks) take(got []GateOutcome, want []GateCheck) error {
	if checksPassed(got) || c.Kind == ownGate {
		if err := hasOutcomes(got, want); err != nil {
			return err
		}
	}
	for _, o := range got {
		if !slices.ContainsFunc(want, func(w GateCheck) bool { return w.Name == o.Name && w.Run == o.Run && w.Required == o.Required }) {
			return fmt.Errorf("the runner ran %q, which the commit does not declare", o.Name)
		}
	}
	c.Checks = got
	return nil
}

// bookOwnChecks has the server record the use of the setup and book its memory, waiting a while for
// room. The server books none for a commit without a passed try.
func (m *Manager) bookOwnChecks(ctx context.Context, r *run, o ownRun, source string) (tryBooking, error) {
	var limit time.Duration
	for _, c := range o.change.Checks {
		limit += c.Timeout
	}
	for until := time.Now().Add(checkRoomWait); ; {
		booked, err := m.api.startTry(ctx, r, o.change.Commit, source, map[string]any{"purpose": o.attempt, "checks_seconds": int(limit / time.Second)})
		if err != nil || booked.NoRoom == "" {
			return booked, err
		}
		if time.Now().After(until) {
			return booked, errors.New("no room for them now, try again later: " + booked.NoRoom)
		}
		select {
		case <-ctx.Done():
			return booked, ctx.Err()
		case <-time.After(checkRoomEvery):
		}
	}
}

// packedCommit is a commit r's container packed into its io directory.
type packedCommit struct {
	tryCommit
	root *os.Root
	name string // its directory in root
	path string
}

func (p *packedCommit) drop() {
	_ = p.root.Close()
	_ = os.RemoveAll(p.path)
}

// copyIn copies one of the packed files to the new file to.
func (p *packedCommit) copyIn(file, to string) error {
	return copyRootFile(p.root, filepath.Join(p.name, file), func() (*os.File, error) {
		return os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	})
}

// packTry has r's container pack commit sha. From here on what it wrote is copied, and it can change
// nothing of a copy.
func (m *Manager) packTry(ctx context.Context, r *run, sha string, more ...string) (*packedCommit, error) {
	name := "try-" + sha[:12]
	p := &packedCommit{name: name, path: filepath.Join(r.dir, "io", name)}
	_ = os.RemoveAll(p.path)
	argv := append([]string{RunnerBinary, "runner", "try-commit", "--sha", sha}, more...)
	res, err := m.cfg.Engine.Exec(ctx, r.st.Container, m.cfg.User, WorkDir, append(argv, "--out", filepath.Join(IODir, name)))
	if err == nil && res.ExitCode != 0 {
		err = errors.New(strings.TrimPrefix(strings.TrimSpace(lastLines(redactOutput(res.Output), maxFailureLines)), "intelligence runner try-commit: "))
	}
	if err == nil {
		p.root, err = os.OpenRoot(filepath.Join(r.dir, "io"))
	}
	if err != nil {
		_ = os.RemoveAll(p.path)
		return nil, err
	}
	b, err := readRootRegularBounded(p.root, filepath.Join(name, tryCommitName), maxIOFile)
	if err == nil {
		err = json.Unmarshal([]byte(b), &p.tryCommit)
	}
	if err != nil || p.Commit != sha || !ValidBranch(p.Base) {
		p.drop()
		return nil, errors.New("the run's container packed no commit to try")
	}
	return p, nil
}

// endTry removes what is left of a try and records how it ended.
func (m *Manager) endTry(ctx context.Context, r *run, id string, out *TryResult) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	if err := m.dropTryNow(ctx, r.dir); err != nil {
		m.cfg.Logf("runner: run %s: %v", r.st.RunID, err) // the next heartbeat, try or removal tries again
	}
	if err := m.recordTry(ctx, r, id, *out); err != nil {
		m.cfg.Logf("runner: run %s: recording its environment try: %v", r.st.RunID, err)
		if out.Result == TryPassed {
			out.Result, out.Error = TryError, "it passed, but Intelligence could not record it, so it does not count: "+err.Error()
		}
	}
}

// oldTryServer says that err is a server's from before tries, which records none.
func oldTryServer(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}
