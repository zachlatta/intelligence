package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The containers' sides of the checks of a commit that changes the environment file
// (environment_own.go has the host's).
//
// In the run's container, `intelligence runner setup-change` says whether a commit changes the file,
// and what its checks are. In the empty container, once the file's services, setup and check are done
// as in a try, `intelligence runner checks` runs them, on a clone it makes then: nothing the setup
// did to the first checkout or its Git configuration is part of it.

const (
	// tryChecks is EnvTry in a container that waits, once its environment is ready, for checks to run.
	tryChecks = "checks"

	// RunTheTryFirst is what a gate or a land says of a changed environment file no try has passed.
	RunTheTryFirst = "run the try first"

	// LandChecksName is the file, in a land's out directory, with the outcomes of the checks that ran in
	// the commit's own setup (ownChecks JSON), and LandChecksEnv its SHA-256, which the host passes
	// with the command: an agent that changes the file changes no outcome.
	LandChecksName = "land-checks.json"
	LandChecksEnv  = "INTELLIGENCE_LAND_CHECKS"
)

// Which checks `intelligence runner checks` runs.
const (
	ownGate = "gate" // a gate's
	ownLand = "land" // a land's: the required checks, then the public ones
)

const setupApprovalEnv = "INTELLIGENCE_SETUP_APPROVAL"

// setupChange is what a commit does to the environment file, against where it left the base branch.
type setupChange struct {
	Commit     string `json:"commit"`
	ApprovalOK bool   `json:"approvalOK,omitempty"`
	// BaseFile names the file as the base branch has it now (environmentVersion.id); "" when there is no
	// telling, for a commit without the file.
	BaseFile string `json:"baseFile,omitempty"`
	// Changed: the commit has the file, and not as the base branch has it. The rest is set only then.
	Changed     bool   `json:"changed"`
	Fingerprint string `json:"fingerprint,omitempty"` // "" for a file that is not one (Problem)
	Problem     string `json:"problem,omitempty"`
	Base        string `json:"base,omitempty"`   // the base branch's commit
	OnBase      bool   `json:"onBase,omitempty"` // the commit has all of it: a land would push the commit itself
	// Source and Checks are the commit's gates.yaml, read here, before any setup of the commit's ran.
	Source   string      `json:"source,omitempty"`
	Checks   []GateCheck `json:"checks,omitempty"`
	RebaseOf []string    `json:"rebaseOf,omitempty"`

	older bool // the host's: the container's runner is from before the question
}

// ownChecks are outcomes from an empty container with the commit's own setup.
type ownChecks struct {
	Sha    string        `json:"sha"`
	Base   string        `json:"base"`
	Kind   string        `json:"kind"`
	Checks []GateOutcome `json:"checks"`
}

// changesEnvironment says whether commit has the environment file, and not as base has it.
func changesEnvironment(ctx context.Context, env []string, repo, base, commit string) (bool, error) {
	env = asPushed(env)
	entry := func(commit string) (string, error) {
		return git(ctx, env, repo, "ls-tree", "--full-tree", commit, "--", EnvironmentFile)
	}
	is, err := entry(commit)
	if err != nil || is == "" {
		return false, err
	}
	was, err := entry(base)
	return is != was, err
}

// readSetupChange is what sha does to the environment file, for a run on the base branch ref.
func readSetupChange(ctx context.Context, env []string, repo, ref, sha string, reviewed []string) (setupChange, error) {
	c := setupChange{Commit: sha}
	env = asPushed(env)
	if got, err := git(ctx, env, repo, "rev-parse", "--verify", "--quiet", sha+"^{commit}"); err != nil || got != sha {
		return c, fmt.Errorf("commit %s is not in the checkout", short(sha))
	}
	is, err := environmentAt(ctx, env, repo, sha)
	if err != nil {
		return c, err
	}
	tip, err := git(ctx, env, repo, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		if is.object == "" {
			return c, nil // no file to check in a setup of its own, whatever the base branch has
		}
		return c, fmt.Errorf("the base branch: %w", err)
	}
	was, err := environmentAt(ctx, env, repo, tip)
	if err != nil {
		return c, err
	}
	c.BaseFile = was.id()
	// Where the commit left the base branch: what others changed there since is not its change.
	from := tip
	if bases, err := mergeBases(ctx, env, repo, sha, tip); err != nil {
		return c, err
	} else if len(bases) == 1 {
		from = bases[0]
	}
	if c.Changed, err = changesEnvironment(ctx, env, repo, from, sha); err != nil || !c.Changed {
		return c, err
	}
	c.Base, c.OnBase = tip, from == tip
	found, err := findEnvironment(ctx, env, repo, sha)
	if err == nil {
		_, err = found.Environment()
	}
	switch {
	case err == nil:
		c.Fingerprint = EnvironmentFingerprint(found.Source)
	case IsEnvironmentFailure(err.Error()):
		c.Problem = failureText(err)
	default:
		return c, err
	}
	cfg, source, err := gatesConfigAt(ctx, env, repo, sha)
	if err != nil {
		return c, err
	}
	c.Source, c.Checks = source, cfg.gateChecks()
	c.RebaseOf = RebaseOf(ctx, env, repo, sha, ref, reviewed)
	return c, nil
}

// baseEnvironment names the environment file that the base branch of the run's repository has now
// (environmentVersion.id). It asks the repository the host names, from a repository of its own made for
// this: the checkout's remotes, configuration and objects are the run's agents' to write, and have no part.
func (c *Config) baseEnvironment(ctx context.Context) (string, error) {
	url, _, err := CloneURL(c.Repo)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "base-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	env, err := c.cleanGitEnv(dir)
	if err != nil {
		return "", err
	}
	from := "HEAD" // the repository's default branch
	if c.Base != "" {
		from = "refs/heads/" + c.Base
	}
	repo := filepath.Join(dir, "base.git")
	if _, err := git(ctx, env, dir, "init", "--quiet", "--bare", repo); err != nil {
		return "", err
	}
	for _, kv := range promisorConfig(url) {
		if _, err := git(ctx, env, repo, "config", kv[0], kv[1]); err != nil {
			return "", err
		}
	}
	const at = "refs/heads/base"
	if _, err := git(ctx, env, repo, "fetch", "--quiet", "--no-tags", "--depth=1", "--filter=blob:none", "origin", "+"+from+":"+at); err != nil {
		return "", err
	}
	v, err := environmentAt(ctx, env, repo, at)
	return v.id(), err
}

// mainSetupChange is `intelligence runner setup-change --sha SHA [--fetch]`: fetch has it read the base
// branch as it is now, as a land does.
func mainSetupChange(ctx context.Context, c *Config, sha string, fetch bool, reviewed []string) (setupChange, error) {
	dir := c.checkoutDir()
	if dir == "" {
		return setupChange{}, errors.New("this run has no repository")
	}
	branch := landBranch(ctx, c, dir)
	ref := "refs/remotes/origin/" + branch
	if fetch {
		if _, err := git(ctx, c.gitEnv(), dir, slices.Concat(noHooks, []string{"fetch", "--quiet", "--no-tags", "origin", "+refs/heads/" + branch + ":" + ref})...); err != nil {
			return setupChange{}, fmt.Errorf("fetching %s: %w", branch, err)
		}
	}
	res, err := readSetupChange(ctx, c.gitEnv(), dir, ref, sha, reviewed)
	if err == nil && fetch {
		// The host can start a separate container before runner land.
		// Compare the approval first, against the same base it will check.
		if raw := envOf(c.environ(), setupApprovalEnv); raw != "" && res.Changed && res.OnBase {
			var a LandApproval
			if err := json.Unmarshal([]byte(raw), &a); err != nil {
				return res, err
			}
			branch, err := recordedBranch(ctx, c)
			if err != nil {
				return res, err
			}
			url, _, err := CloneURL(c.Repo)
			if err != nil {
				return res, err
			}
			own, env, cleanup, err := ownRepo(ctx, c.gitEnv(), dir, url, c.Work)
			if err != nil {
				return res, err
			}
			defer cleanup()
			base, err := fetchBase(ctx, c.gitEnv(), env, dir, own, branch)
			if err != nil || base != res.Base {
				return res, err
			}
			check, err := CheckLand(ctx, attributesOf(env, base), own, a.v2Query(sha, base))
			if err != nil {
				return res, err
			}
			outcome, _ := check.Verdict()
			res.ApprovalOK = outcome == LandRuleLand
		}
		if res.BaseFile, err = c.baseEnvironment(ctx); err != nil {
			err = fmt.Errorf("reading %s on the base branch: %w", EnvironmentFile, err)
		}
	}
	return res, err
}

// changeObjects are the ids of what a check may read beside the files of commit sha: the files
// base has otherwise, and those of the commits between them.
func changeObjects(ctx context.Context, env []string, repo, base, sha string) (string, error) {
	var ids strings.Builder
	since, err := gitBytes(ctx, env, repo, "rev-list", "--objects", "--no-object-names", base+".."+sha)
	if err != nil {
		return "", err
	}
	ids.Write(since)
	from, err := mergeBases(ctx, env, repo, base, sha)
	if err != nil {
		return "", err
	}
	for _, commit := range append(from, base) {
		if err := changedFiles(ctx, env, repo, commit, sha, &ids); err != nil {
			return "", err
		}
	}
	return ids.String(), nil
}

// ownCheckout is a fresh clone of the packed commit sha in dir, with origin's base branch at base.
func (c *Config) ownCheckout(ctx context.Context, dir, packs, sha, base string) (repo string, env []string, err error) {
	cloneURL, name, err := CloneURL(c.Repo)
	if err != nil {
		return "", nil, err
	}
	// Git's own configuration here is the runner's, not what the setup left in HOME.
	if env, err = c.cleanGitEnv(dir); err != nil {
		return "", nil, err
	}
	env = asPushed(env)
	repo = filepath.Join(dir, name)
	tc, err := c.clonePacked(ctx, env, cloneURL, packs, repo)
	if err != nil {
		return "", nil, err
	}
	if tc.Commit != sha {
		return "", nil, fmt.Errorf("the host packed %s, not %s", short(tc.Commit), short(sha))
	}
	_, err = git(ctx, env, repo, "update-ref", "refs/remotes/origin/"+tc.Base, base)
	return repo, env, err
}

// mainOwnChecks is `intelligence runner checks --sha SHA --base SHA --packs DIR --run KIND`, in a
// container that holds no login: the checks of KIND at SHA, with the environment the host passes.
func mainOwnChecks(ctx context.Context, c *Config, sha, base, packs, kind string) (ownChecks, error) {
	res := ownChecks{Sha: sha, Base: base, Kind: kind}
	if !c.Try {
		return res, errors.New("only a container with nothing of the run's runs a commit's checks in its own setup")
	}
	dir, err := os.MkdirTemp(c.Work, ".checks-*")
	if err != nil {
		return res, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	repo, env, err := c.ownCheckout(ctx, dir, packs, sha, base)
	if err != nil {
		return res, err
	}
	proxy, stop, err := c.serveEgress()
	if err != nil {
		return res, err
	}
	defer stop()
	// What the setup had: none of the run's settings, routes or logins (setupEnv).
	checkEnv := asPushed(withEnv(c.setupEnv(proxy), "GIT_TERMINAL_PROMPT=0"))
	if v := envOf(c.environ(), EnvCheckEnvironment); v != "" {
		checkEnv = withEnv(checkEnv, EnvCheckEnvironment+"="+v)
	}
	scratch := filepath.Join(dir, "scratch")
	if kind == ownGate {
		g, err := runGates(ctx, env, checkEnv, repo, sha, scratch, nil)
		res.Checks = g.Checks
		return res, err
	}
	cfg, _, err := gatesConfigAt(ctx, env, repo, sha)
	if err != nil {
		return res, err
	}
	wt, cleanup, err := addScratchWorktree(ctx, env, repo, scratch, sha)
	if err != nil {
		return res, err
	}
	defer cleanup()
	checkEnv = withLandRange(checkEnv, base, sha)
	required, public := landCheckKinds(cfg.gateChecks())
	var ok bool
	if res.Checks, ok = runCheckList(ctx, checkEnv, wt, required); ok {
		out, _ := runCheckList(ctx, checkEnv, wt, public)
		res.Checks = append(res.Checks, out...)
	}
	return res, nil
}

// fitted is c as JSON in no more than an exec's output holds: the checks' output is cut as far as that
// takes.
func (c ownChecks) fitted() ([]byte, error) {
	c.Checks = slices.Clone(c.Checks)
	if b, err := json.Marshal(c); err == nil && len(b) <= maxExecOutput*3/4 {
		return b, nil
	}
	// Reserve the existing output budget for required evidence.
	for i := range c.Checks {
		if r := c.Checks[i].Tests; r != nil && len(r.Tests) > 0 {
			c.Checks[i].Tests = &checkReport{State: "truncated"}
		}
	}
	for keep := maxGateOutput; ; keep /= 2 {
		for i := range c.Checks {
			if out := c.Checks[i].Output; len(out) > keep {
				c.Checks[i].Output = "…" + strings.ToValidUTF8(out[len(out)-keep:], "")
			}
		}
		b, err := json.Marshal(c)
		if err != nil || len(b) <= maxExecOutput*3/4 || keep == 0 {
			return b, err
		}
	}
}

// outcomeOf is the outcome got has for want; false when it has none, or ran it as something else.
func outcomeOf(got []GateOutcome, want GateCheck) (GateOutcome, bool) {
	i := slices.IndexFunc(got, func(o GateOutcome) bool { return o.Name == want.Name })
	if i < 0 || got[i].Run != want.Run || got[i].Required != want.Required {
		return GateOutcome{}, false
	}
	return got[i], true
}

// hasOutcomes is an error that names a check of want that got has no outcome for.
func hasOutcomes(got []GateOutcome, want []GateCheck) error {
	for _, w := range want {
		if _, ok := outcomeOf(got, w); !ok {
			return fmt.Errorf("the check %s has no outcome", w.Name)
		}
	}
	return nil
}

// missing is why c, nil for none, does not have the outcomes a land of landed on base needs, "" when it
// does: every check's, whatever passed on this tree before, for that was no land's.
func (c *ownChecks) missing(landed, base string, required, public []GateCheck) string {
	want := slices.Concat(public, required)
	const again = ": nothing was pushed. Land it again"
	switch {
	case len(want) == 0:
		return ""
	case c == nil:
		return "its checks did not run in the setup it brings" + again
	case c.Sha != landed || c.Base != base:
		return fmt.Sprintf("its checks ran on %s for %s, and it would land as %s on %s%s", short(c.Sha), short(c.Base), short(landed), short(base), again)
	case !checksPassed(c.Checks):
		// What failed stopped the rest: outcomes says so.
		return ""
	}
	if err := hasOutcomes(c.Checks, want); err != nil {
		return "in the setup it brings, " + err.Error() + again
	}
	return ""
}

// setupFailure is the outcome of the commit's own setup when that failed before the checks.
func (c *ownChecks) setupFailure() *GateOutcome {
	if c == nil || len(c.Checks) == 0 || c.Checks[0].Name != setUpCheck {
		return nil
	}
	return &c.Checks[0]
}

// outcomes are the outcomes c has for checks, as runCheckList gives them. A check it has none for was
// skipped, after a failure.
func (c *ownChecks) outcomes(checks []GateCheck) ([]GateOutcome, bool) {
	var out []GateOutcome
	ok := true
	for _, w := range checks {
		o := GateOutcome{Name: w.Name, Run: w.Run, Required: w.Required, Heavy: w.Heavy, Result: GateSkipped}
		if got, ok := outcomeOf(c.Checks, w); ok {
			o = got
		}
		ok = ok && (!w.Required || o.Result == GatePass)
		out = append(out, o)
	}
	return out, ok
}

// landCheckKinds are a land's required checks and its public-repository ones.
func landCheckKinds(checks []GateCheck) (required, public []GateCheck) {
	for _, c := range checks {
		if c.Public {
			public = append(public, c)
		} else {
			required = append(required, c)
		}
	}
	return required, public
}

func withLandRange(env []string, base, landed string) []string {
	return withEnv(env, "INTELLIGENCE_GATE_SHA="+landed, "INTELLIGENCE_LAND_BASE="+base, "INTELLIGENCE_LAND_RANGE="+base+".."+landed)
}

// checksPassed reports whether every required one of checks passed.
func checksPassed(checks []GateOutcome) bool { return GateResult{Checks: checks}.Passed() }

// readLandChecks is what the host left in out of the checks that ran in the commit's own setup, nil
// for none. sum is the file's SHA-256, from the host's command.
func readLandChecks(out, sum string) (*ownChecks, error) {
	if sum == "" {
		return nil, nil
	}
	b, err := os.ReadFile(filepath.Join(out, LandChecksName))
	if err != nil {
		return nil, fmt.Errorf("the land's checks: %w", err)
	}
	if fileSum(b) != sum {
		return nil, errors.New("the land's checks are not the ones the host left")
	}
	var c ownChecks
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("the land's checks: %w", err)
	}
	return &c, nil
}

func fileSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ownChecksArgs reads the flags of `runner setup-change` and `runner checks`.
func ownChecksArgs(args []string) (map[string]string, bool) {
	out := map[string]string{}
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--fetch":
			out[a] = a
		case "--sha", "--base", "--packs", "--run":
			if i++; i == len(args) {
				return nil, false
			}
			v := args[i]
			switch {
			case a == "--packs" && !filepath.IsAbs(v), a == "--run" && v != ownGate && v != ownLand,
				a != "--packs" && a != "--run" && !shaRE.MatchString(v):
				return nil, false
			}
			out[a] = v
		default:
			return nil, false
		}
	}
	return out, out["--sha"] != ""
}
