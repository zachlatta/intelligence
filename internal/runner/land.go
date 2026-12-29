package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Landing (README, V2 workflow runs, Land service; doc 04 §2.3 c). While the server holds the
// repository's land lease for a run, the runner lands the run's commit in its container: fetch the
// base branch, rebase the commit on it in a scratch worktree, run the required checks again unless
// the rebased tree is the attested one, run the public-repository checks on the rebased range, and
// push the rebased commit to the base branch, never with a force. A push rejected because the
// branch moved starts again, up to Tries times with a jittered backoff, and so does a check that failed
// while the branch moved. A conflict, a failing check
// or a failing public check lands nothing and says why: the server sends the run back to Build.

// The outcome of a land. Only LandLanded pushed anything, and only with Pushed set: the remote
// reported the branch updated to Landed by this land's own push. Every other outcome pushed
// nothing, except LandUncertain, which may have.
const (
	LandLanded       = "landed"
	LandConflict     = "conflict"      // the rebase conflicted: Conflict holds the files and hunks
	LandChecksFailed = "checks_failed" // a required check failed on the rebased commit
	LandPublicFailed = "public_failed" // a public-repository check failed on the rebased range
	LandPushFailed   = "push_failed"   // the remote refused the push, or the branch moved before every try
	// LandAlreadyLanded: the base branch already has the commit itself, so this land pushed nothing
	// (a genuine no-op). Landed is the commit asked, and there is no range or deploy of its own.
	LandAlreadyLanded = "already_landed"
	// LandEquivalent: rebased on the base branch, the commit changes nothing; the branch has the same
	// changes from other commits. This land pushed nothing, and who pushed them is not known: patch
	// equivalence proves nothing about it.
	LandEquivalent = "equivalent"
	// LandUncertain: the push may have happened, and nothing proves whether it did (git reported no
	// outcome, the branch was already at the commit, or a delivery of this land started and never
	// recorded how it ended). Nothing retries it on its own.
	LandUncertain = "uncertain"
	// LandReviewNeeded: rebased, the commit is the approved change and its checks passed, but the base
	// branch moved in a way that wants the review gate again (LandCheck.Verdict). Nothing was pushed.
	LandReviewNeeded = "review_needed"
	// LandPatchChanged: the rebased commit is not the change the sign-off approved. Nothing was pushed.
	LandPatchChanged = "patch_changed"
	// LandNotRun: the land stopped before any push: nothing was pushed. A change of the environment
	// file that no try passed stops there (untriedEnvironment).
	LandNotRun = "not_run"
)

// LandProtocol is the version of the land result this runner writes: results without it come from
// an older runner, whose landed outcome did not say whether it pushed.
const LandProtocol = 2

// DefaultLandTries is how many times a land fetches, rebases and pushes before giving up on a
// branch that keeps moving.
const DefaultLandTries = 5

const maxLandText = 16 << 10

// LandTokenName is the file, in a land's out directory, that holds the land-scoped gateway token
// the host derived for this land only (GatewayToken JSON). The runner pushes with it.
const LandTokenName = "land-token.json"

// LandApprovalName is the file, in a land's out directory, with the approval the commit lands on
// (LandApproval JSON); none when the run has no sign-off to compare it with.
const LandApprovalName = "land-approval.json"

// LandResultName is the result `runner land` writes in its out directory.
const LandResultName = "land.json"

// LandResult is what the server keeps of a land: only a landed one pushed anything.
type LandResult struct {
	Outcome string `json:"outcome"`
	Sha     string `json:"sha"`              // the commit asked to land
	Base    string `json:"base,omitempty"`   // the base branch's commit it rebased on (the last try's)
	Landed  string `json:"landed,omitempty"` // the commit pushed (landed only)
	Range   string `json:"range,omitempty"`  // base..landed: what the public checks read
	// Files and Renamed are what base..landed changed (landed only): other live runs on the
	// repository are told, so their builders rebase now when it touches their work.
	Files          int           `json:"files,omitempty"`
	Renamed        []string      `json:"renamed,omitempty"` // "old → new"
	Attempts       int           `json:"attempts"`
	Rechecked      bool          `json:"rechecked"`
	RecheckSkipped string        `json:"recheckSkipped,omitempty"` // why the required checks did not run again
	Checks         []GateOutcome `json:"checks,omitempty"`         // the last try's rechecks and public checks
	// Check is how the rebased commit stood against the approved one (nil: nothing to compare).
	Check    *LandCheck `json:"check,omitempty"`
	Conflict string     `json:"conflict,omitempty"`
	Detail   string     `json:"detail,omitempty"`
	// Deploy is how the landed commit's gates.yaml verifies its deploy (landed only; nil: it does not).
	Deploy *DeployConfig `json:"deploy,omitempty"`
	// Protocol is LandProtocol (0: an older runner). Branch is the base branch landed on. Pushed says
	// the remote reported the branch moved to Landed by this land's own push.
	Protocol int    `json:"protocol,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Pushed   bool   `json:"pushed,omitempty"`
	// InFlight (uncertain only): an earlier delivery of this land may still be running, so the land
	// lease stays held until it expires.
	InFlight bool `json:"inFlight,omitempty"`
	// Receipt binds the result to the request, command and target the host ran it for (host side).
	Receipt *LandReceipt `json:"receipt,omitempty"`
}

// LandOptions: Attested is what lets a rebase that left the tree unchanged skip the recheck.
type LandOptions struct {
	Sha      string        // the run's commit
	Approval *LandApproval // the approval it lands on; nil: nothing to compare
	Attested string        // a commit whose checks passed ("" none): its tree needs no recheck
	Branch   string        // the base branch, like main
	PushURL  string        // where to fetch from and push to; "" is origin
	PushEnv  []string
	// Environment is the fingerprint of the environment file that passed a try at Sha (LandEnvironmentEnv).
	Environment string
	// Signoff is the change of that file the run's sign-off showed (LandSignoffEnv).
	Signoff string
	// Checked are the outcomes of the checks of a commit that changes that file, from an empty container
	// with its own setup (LandChecksName): they never run here.
	Checked *ownChecks
	Scratch string // the scratch worktree goes in a new directory beside this path (<Scratch>-*), outside the checkout
	Tries   int    // zero: DefaultLandTries
	Sleep   func(time.Duration)

	beforePush func(attempt int, landed string) // tests: main moving just before a push
	afterPush  func()                           // tests: git reads failing once the push returned
}

// RunLand lands o.Sha from the checkout repo. The error is for a land that could not run at all
// (a bad commit, a fetch that failed); every other outcome is in the result.
func RunLand(ctx context.Context, env []string, repo string, o LandOptions) (LandResult, error) {
	res, err := runLand(ctx, env, repo, o)
	res.Protocol, res.Branch = LandProtocol, o.Branch
	if err != nil || !res.Pushed {
		// Nothing of this land's is on the branch: no range, files or deploy of its own.
		res.Range, res.Files, res.Renamed, res.Deploy = "", 0, nil, nil
	}
	return res, err
}

func runLand(ctx context.Context, env []string, repo string, o LandOptions) (LandResult, error) {
	env = asPushed(env)
	res := LandResult{Sha: o.Sha}
	if !shaRE.MatchString(o.Sha) || (o.Attested != "" && !shaRE.MatchString(o.Attested)) {
		return res, errors.New("land needs a commit's id")
	}
	if !ValidBranch(o.Branch) {
		return res, fmt.Errorf("%q is not a branch name", o.Branch)
	}
	if o.Scratch == "" {
		return res, errors.New("land needs a scratch directory")
	}
	if _, err := git(ctx, env, repo, "rev-parse", "--verify", "--quiet", o.Sha+"^{commit}"); err != nil {
		return res, fmt.Errorf("commit %s is not in the checkout", short(o.Sha))
	}
	tries := o.Tries
	if tries <= 0 {
		tries = DefaultLandTries
	}
	sleep := o.Sleep
	if sleep == nil {
		sleep = func(d time.Duration) {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
			}
		}
	}
	remote := o.PushURL
	if remote == "" {
		remote = "origin"
	}
	failed := "" // why the last try's checks failed, on a base that moved meanwhile
	netEnv := asPushed(withEnv(env, o.PushEnv...))
	for attempt := 1; attempt <= tries; attempt++ {
		res.Attempts = attempt
		res.Checks, res.Rechecked, res.RecheckSkipped, res.Range, res.Landed = nil, false, "", "", ""
		res.Files, res.Renamed, res.Deploy, res.Check = 0, nil, nil, nil
		if _, err := git(ctx, netEnv, repo, "fetch", "--quiet", "--no-tags", remote,
			"+refs/heads/"+o.Branch+":refs/remotes/origin/"+o.Branch); err != nil {
			return res, fmt.Errorf("fetching %s: %w", o.Branch, err)
		}
		base, err := git(ctx, env, repo, "rev-parse", "--verify", "refs/remotes/origin/"+o.Branch)
		if err != nil {
			return res, err
		}
		res.Base = base
		pushed, err := landOnce(ctx, env, netEnv, repo, remote, o, attempt, &res)
		failed = ""
		if err == nil && (res.Outcome == LandChecksFailed || res.Outcome == LandPublicFailed) && movedPast(ctx, netEnv, repo, remote, o.Branch, base) {
			// Not an answer about the change (land_restart.go).
			failed, res.Outcome, res.Detail = "; on the last try "+res.Detail, "", ""
		}
		if err != nil || res.Outcome != "" {
			return res, err
		}
		if pushed {
			return res, nil
		}
		if attempt < tries {
			sleep(time.Duration(attempt)*2*time.Second + rand.N(time.Second))
		}
	}
	res.Outcome = LandPushFailed
	res.Detail = fmt.Sprintf("%s moved before each of %d pushes: landing gave up for now", o.Branch, tries) + failed
	return res, nil
}

// landOnce is one try: rebase, checks, push. It sets res.Outcome when the land is over (landed,
// or it cannot land), and returns pushed false when the push was rejected because the branch moved.
func landOnce(ctx context.Context, env, netEnv []string, repo, remote string, o LandOptions, attempt int, res *LandResult) (bool, error) {
	base := res.Base
	if _, err := git(ctx, env, repo, "merge-base", "--is-ancestor", o.Sha, base); err == nil {
		// A genuine no-op: the branch has this very commit. This land pushed nothing, and the commit
		// on the branch is the one asked, not the branch's tip.
		res.Outcome, res.Landed = LandAlreadyLanded, o.Sha
		res.Detail = fmt.Sprintf("%s already has %s (at %s): this land pushed nothing", o.Branch, short(o.Sha), short(base))
		return true, nil
	}
	scratch, cleanup, err := addScratchWorktree(ctx, env, repo, o.Scratch, o.Sha)
	if err != nil {
		return false, err
	}
	defer cleanup()
	landed, over, err := landRebase(ctx, env, repo, scratch, &o, res)
	if err != nil || over {
		return false, err
	}
	if landed == base {
		// The rebase dropped every change: the branch has the same changes from other commits. This
		// land pushed nothing; which commits those are, and who pushed them, the patches cannot say.
		res.Outcome = LandEquivalent
		res.Detail = fmt.Sprintf("rebased on %s (%s), %s changes nothing: the branch already has the same changes from other commits. "+
			"This land pushed nothing, and cannot tell who pushed them", o.Branch, short(base), short(o.Sha))
		return true, nil
	}
	landed, moves, err := renameOvertaken(ctx, env, scratch, base, landed, io.Discard)
	if err != nil {
		return false, err
	}
	if len(moves) > 0 {
		o.Attested = "" // its checks passed under other names
	}
	res.Range = base + ".." + landed
	if o.Approval != nil {
		c, err := CheckLand(ctx, env, repo, o.Approval.query(landed, base))
		if err != nil {
			return false, fmt.Errorf("comparing %s with the approved commit, before any push: %w", short(landed), err)
		}
		c.Branch, res.Check = o.Branch, &c
		if outcome, why := c.Verdict(); outcome == LandRuleSignoff {
			res.Outcome, res.Detail = LandPatchChanged, why
			return false, nil
		}
	}
	ownSetup, untried, err := untriedEnvironment(ctx, env, repo, base, landed, o.Sha, o.Environment)
	if err != nil {
		return false, fmt.Errorf("reading %s of %s, before any push: %w", EnvironmentFile, short(landed), err)
	}
	if untried != "" {
		if len(moves) > 0 {
			untried += ". Rename its migrations too, which a newer one on the base branch overtook: " + movesText(moves)
		}
		res.Outcome, res.Detail = LandNotRun, untried
		return false, nil
	}
	unshown, err := unshownEnvironment(ctx, env, repo, base, landed, o.Environment, o.Signoff)
	if err != nil {
		return false, fmt.Errorf("comparing %s of %s with what the sign-off showed, before any push: %w", EnvironmentFile, short(landed), err)
	}
	if unshown != "" {
		res.Outcome, res.Detail = LandNotRun, unshown
		return false, nil
	}
	cfg, _, err := gatesConfigAt(ctx, env, repo, landed)
	if err != nil {
		res.Outcome, res.Detail = LandChecksFailed, Redact(err.Error())
		return false, nil
	}
	required, public := landCheckKinds(cfg.gateChecks())
	need, why, err := recheckNeeded(ctx, env, repo, o, base, landed, cfg)
	if err != nil {
		return false, err
	}
	checkEnv := withLandRange(env, base, landed)
	run := func(checks []GateCheck) ([]GateOutcome, bool) { return runCheckList(ctx, checkEnv, scratch, checks) }
	if ownSetup {
		// Another setup than the run's: its checks ran where nothing of the run's is, or not at all. An earlier
		// pass does not stand for them, for it may be one in the run's own setup.
		need, why = true, ""
		if missing := o.Checked.missing(landed, base, required, public); missing != "" {
			res.Outcome, res.Detail = LandNotRun, missing
			return false, nil
		}
		if o := o.Checked.setupFailure(); o != nil {
			res.Checks = append(res.Checks, *o)
			res.Outcome, res.Detail = LandChecksFailed, "the setup "+short(landed)+" brings failed before its checks"
			return false, nil
		}
		run = o.Checked.outcomes
	}
	if need && len(required) > 0 {
		res.Rechecked = true
		if ownSetup {
			// The start of the container they ran in was their setup.
		} else if o := setUpChecks(ctx, env, repo, landed, scratch+"-setup"); o != nil {
			res.Checks = append(res.Checks, *o)
			res.Outcome, res.Detail = LandChecksFailed, "the environment of the required checks could not be set up"
			return false, nil
		}
		out, ok := run(required)
		res.Checks = append(res.Checks, out...)
		if !ok {
			res.Outcome = LandChecksFailed
			res.Detail = fmt.Sprintf("a required check failed on %s rebased on %s (%s)", short(o.Sha), o.Branch, short(base))
			return false, nil
		}
	} else if !need {
		res.RecheckSkipped = why
	} else {
		res.RecheckSkipped = "the repository declares no required checks"
	}
	if len(public) > 0 {
		out, ok := run(public)
		res.Checks = append(res.Checks, out...)
		if !ok {
			res.Outcome = LandPublicFailed
			res.Detail = fmt.Sprintf("a public-repository check failed on %s", res.Range)
			return false, nil
		}
	}
	if res.Check != nil {
		// Last, so a review is asked for only of a commit whose checks pass.
		if outcome, why := res.Check.Verdict(); outcome == LandRuleReview {
			res.Outcome, res.Detail = LandReviewNeeded, why
			return false, nil
		}
	}
	if o.beforePush != nil {
		o.beforePush(attempt, landed)
	}
	// What the candidate changes and its own deploy configuration, read before the push, so nothing
	// after a push depends on another read: an unreadable summary stops the land before any push,
	// never passes for zero changes. They are the result's only once the push is confirmed.
	files, renamed, err := ChangeSummary(ctx, env, repo, base, landed)
	if err != nil {
		return false, fmt.Errorf("reading what %s changes, before any push: %w", res.Range, err)
	}
	deploy := cfg.Deploy
	out, err := gitOutput(ctx, netEnv, repo, "push", "--porcelain", remote, landed+":refs/heads/"+o.Branch)
	if o.afterPush != nil {
		o.afterPush()
	}
	flag, summary, reported := pushStatus(out, "refs/heads/"+o.Branch)
	switch {
	case reported && (flag == ' ' || flag == '*'):
		// The remote reported the branch moved to landed: this land's push.
		res.Outcome, res.Landed, res.Pushed = LandLanded, landed, true
		res.Files, res.Renamed, res.Deploy = files, renamed, deploy
		return true, nil
	case reported && flag == '!' && (strings.Contains(summary, "[rejected]") || strings.Contains(summary, "non-fast-forward") ||
		strings.Contains(summary, "fetch first")):
		return false, nil // the branch moved: nothing pushed, try again
	case reported && flag == '!':
		res.Outcome = LandPushFailed
		res.Detail = "the remote refused the push, so nothing was pushed: " + lastLines(cleanOutput(out), 20)
		return false, nil
	case reported && flag == '=':
		res.Outcome = LandUncertain
		res.Detail = fmt.Sprintf("%s was already at %s when this land pushed it: something else pushed that very commit, and this land "+
			"cannot tell what. It may have been an earlier delivery of this land", o.Branch, short(landed))
		return false, nil
	}
	res.Outcome = LandUncertain
	said := "git reported no outcome for the branch"
	if err != nil {
		said = "the push failed with no outcome for the branch"
	}
	res.Detail = fmt.Sprintf("pushing %s (%s rebased on %s) to %s: %s, so it may or may not have moved the branch: %s", short(landed),
		short(o.Sha), short(base), o.Branch, said, lastLines(cleanOutput(out), 20))
	return false, nil
}

// pushStatus is what `git push --porcelain` said about ref: its flag (' ' fast-forward, '*' new,
// '=' up to date, '!' rejected, ...) and summary, and whether it said anything about it at all.
func pushStatus(out, ref string) (byte, string, bool) {
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r", "\n"), "\n") {
		if len(line) < 3 || line[1] != '\t' {
			continue
		}
		refs, summary, ok := strings.Cut(line[2:], "\t")
		if !ok {
			continue
		}
		if _, to, _ := strings.Cut(refs, ":"); to == ref {
			return line[0], summary, true
		}
	}
	return 0, "", false
}

// recheckNeeded says whether landed needs the required checks again, and if not, why.
func recheckNeeded(ctx context.Context, env []string, repo string, o LandOptions, base, landed string, cfg GatesConfig) (bool, string, error) {
	if o.Attested == "" {
		return true, "", nil
	}
	tree := func(c string) (string, error) { return git(ctx, env, repo, "rev-parse", c+"^{tree}") }
	lt, err := tree(landed)
	if err != nil {
		return false, "", err
	}
	at, err := tree(o.Attested)
	if err != nil {
		return true, "", nil // an attested commit the checkout lacks proves nothing
	}
	if lt == at {
		return false, "the tree is the one whose checks passed at " + short(o.Attested), nil
	}
	st, err := tree(o.Sha)
	if err != nil || st != at || cfg.RebaseRecheck != RecheckDisjoint {
		return true, "", err
	}
	mb, err := git(ctx, env, repo, "merge-base", o.Sha, base)
	if err != nil {
		return true, "", nil
	}
	theirs, err := gitBytes(ctx, env, repo, "diff", "--name-only", "--no-renames", mb, base)
	if err != nil {
		return true, "", nil
	}
	ours, err := gitBytes(ctx, env, repo, "diff", "--name-only", "--no-renames", mb, o.Sha)
	if err != nil {
		return true, "", nil
	}
	touched := map[string]bool{}
	for _, p := range strings.Fields(string(ours)) {
		touched[p] = true
	}
	for _, p := range strings.Fields(string(theirs)) {
		if touched[p] {
			return true, "", nil
		}
	}
	return false, "the rebase brought in only commits disjoint from the change's paths (rebase_recheck: disjoint)", nil
}

// runCheckList runs checks in dir, quick ones first; after a required failure the rest are skipped.
func runCheckList(ctx context.Context, env []string, dir string, checks []GateCheck) ([]GateOutcome, bool) {
	return runChecksWith(checks, func(c GateCheck) GateOutcome {
		return runCheck(ctx, withEnv(env, "INTELLIGENCE_GATE_CHECK="+c.Name), dir, c)
	})
}

// runChecksWith runs checks with run, quick ones first; after a required failure the rest are skipped.
func runChecksWith(checks []GateCheck, run func(GateCheck) GateOutcome) ([]GateOutcome, bool) {
	var out []GateOutcome
	ok := true
	for _, heavy := range []bool{false, true} {
		for _, c := range checks {
			if c.Heavy != heavy {
				continue
			}
			o := GateOutcome{Name: c.Name, Run: c.Run, Required: c.Required, Heavy: c.Heavy, Result: GateSkipped}
			if ok {
				o = run(c)
				if c.Required && o.Result != GatePass {
					ok = false
				}
			}
			out = append(out, o)
		}
	}
	return out, ok
}

// conflictText is what a conflicting rebase leaves, as Markdown: the conflicted files, their hunks
// with the conflict markers, and git's account of the conflict (its hints dropped).
func conflictText(ctx context.Context, env []string, dir string, o LandOptions, base, rebaseOut string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Rebasing %s on %s (%s) conflicts", short(o.Sha), o.Branch, short(base))
	if files, err := git(ctx, env, dir, "diff", "--name-only", "--diff-filter=U"); err == nil && files != "" {
		b.WriteString(" in:\n\n")
		for _, f := range strings.Split(files, "\n") {
			b.WriteString("- " + f + "\n")
		}
	} else {
		b.WriteString(".\n")
	}
	if diff, err := gitBytes(ctx, env, dir, "diff"); err == nil && len(diff) > 0 {
		d := string(diff)
		if len(d) > maxLandText-2048 {
			d = d[:maxLandText-2048] + "\n…"
		}
		b.WriteString("\n```diff\n" + strings.ReplaceAll(strings.TrimRight(d, "\n"), "```", "` ` `") + "\n```\n")
	}
	var said []string
	for _, line := range strings.Split(strings.ReplaceAll(rebaseOut, "\r", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "hint:") && !strings.HasPrefix(line, "Rebasing (") {
			said = append(said, line)
		}
	}
	if len(said) > 0 {
		b.WriteString("\n```\n" + lastLines(strings.Join(said, "\n"), 10) + "\n```\n")
	}
	return cleanOutput(b.String())
}

// gitOutput runs git and returns its combined output, also on failure.
func gitOutput(ctx context.Context, env []string, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = dir, env
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

// landPush is where `runner land` pushes and the credential it pushes with: a file repository
// (tests, local mirrors) is origin itself; an https one goes through the gateway's /git/ route
// with the land-scoped token the host left in the out directory.
func landPush(c *Config, out string) (string, []string, error) {
	u, err := url.Parse(c.Repo)
	if err != nil {
		return "", nil, err
	}
	if u.Scheme == "file" {
		return "", nil, nil
	}
	b, err := os.ReadFile(filepath.Join(out, LandTokenName))
	if err != nil {
		return "", nil, errors.New("the host left no land token: only the land service pushes")
	}
	var g GatewayToken
	if json.Unmarshal(b, &g) != nil || !strings.HasPrefix(g.Token, "igt_") {
		return "", nil, errors.New("the land token is not a gateway token")
	}
	gw := strings.TrimRight(envOf(c.environ(), "INTELLIGENCE_GATEWAY_URL"), "/")
	gu, err := url.Parse(gw)
	if gw == "" || err != nil || gu.Host == "" || (gu.Scheme != "https" && gu.Scheme != "http") {
		return "", nil, errors.New("the container has no gateway URL to push through")
	}
	path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	push := gw + "/git/" + path + ".git"
	auth := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("run:"+g.Token))
	return push, []string{
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http." + gw + "/.extraHeader", "GIT_CONFIG_VALUE_0=" + auth,
		"NO_PROXY=" + gu.Hostname(), "no_proxy=" + gu.Hostname(),
	}, nil
}

// readLandApproval is the approval the host left in out, nil when it left none.
func readLandApproval(out string) (*LandApproval, error) {
	b, err := os.ReadFile(filepath.Join(out, LandApprovalName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the land's approval: %w", err)
	}
	var a LandApproval
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, fmt.Errorf("the land's approval: %w", err)
	}
	return &a, nil
}

// landBranch is the base branch a run lands on: its configured base, else origin's default, else main.
func landBranch(ctx context.Context, c *Config, repo string) string {
	if c.Base != "" {
		return c.Base
	}
	if ref, err := git(ctx, c.gitEnv(), repo, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		if b := strings.TrimPrefix(ref, "refs/remotes/origin/"); ValidBranch(b) {
			return b
		}
	}
	return "main"
}

// LandDeadlineEnv carries the host's deadline for `runner land` (Unix seconds): a land whose host
// client stopped mid-land stops by itself when its lease would expire.
const LandDeadlineEnv = "INTELLIGENCE_LAND_DEADLINE"

// mainLand is `intelligence runner land --sha SHA [--attested SHA] --out DIR`. Its scratch
// worktree is named for its out directory, which the host names for the land request, so two
// requests never share one; and one land runs at a time in a container (the work directory's land
// lock).
//
// A land that stops before any push says so (LandNotRun) in its result as well as its error. Only
// a failure before RunLand returns an outcome is that: RunLand fails only before a push, every push
// ending in an outcome. Once RunLand has an outcome the push may have happened, so a failure to
// record it (a full disk, a write limit) is never LandNotRun: the runner records what it can (a
// compact uncertain result) or nothing, and the host, finding no full result, reports the land
// uncertain.
func mainLand(ctx context.Context, c *Config, sha, attested, out string) (LandResult, error) {
	res, ran, err := mainLandLocked(ctx, c, sha, attested, out)
	if err == nil {
		return res, nil
	}
	var rec LandResult
	if ran {
		rec = LandResult{Outcome: LandUncertain, Sha: sha, Protocol: LandProtocol, Attempts: res.Attempts, Base: res.Base, Branch: res.Branch,
			Detail: "the land ran (" + res.Outcome + ") but the runner could not record its result: it may have pushed"}
	} else {
		rec = LandResult{Outcome: LandNotRun, Sha: sha, Protocol: LandProtocol, Detail: Redact(err.Error())}
	}
	if b, merr := json.Marshal(rec); merr == nil && os.MkdirAll(out, 0o700) == nil {
		_ = writeLandResult(filepath.Join(out, LandResultName), b)
	}
	return res, err
}

// writeLandResult writes a land result file (tests: a write that fails).
var writeLandResult = func(path string, b []byte) error { return writeFileAtomic(path, b, 0o600) }

// mainLandLocked lands and records the result; ran says RunLand returned an outcome, so a push may
// have happened whatever the error.
func mainLandLocked(ctx context.Context, c *Config, sha, attested, out string) (LandResult, bool, error) {
	dir := c.checkoutDir()
	if dir == "" {
		return LandResult{}, false, errors.New("this run has no repository")
	}
	push, pushEnv, err := landPush(c, out)
	if err != nil {
		return LandResult{}, false, err
	}
	approval, err := readLandApproval(out)
	if err != nil {
		return LandResult{}, false, err
	}
	lands := filepath.Join(c.Work, ".land")
	if err := os.MkdirAll(lands, 0o700); err != nil {
		return LandResult{}, false, err
	}
	unlock, err := lockFile(ctx, filepath.Join(lands, ".lock"))
	if err != nil {
		return LandResult{}, false, fmt.Errorf("waiting for the container's land lock: %w", err)
	}
	defer unlock()
	env := c.gitEnv()
	tried := envOf(env, LandEnvironmentEnv)
	checked, err := readLandChecks(out, envOf(env, LandChecksEnv))
	if err != nil {
		return LandResult{}, false, err
	}
	shown := envOf(env, LandSignoffEnv)
	for _, k := range []string{LandEnvironmentEnv, LandChecksEnv, LandSignoffEnv} {
		env = withoutEnv(env, k)
	}
	if c.GitName != "" && c.GitEmail != "" {
		env = withEnv(env, "GIT_COMMITTER_NAME="+c.GitName, "GIT_COMMITTER_EMAIL="+c.GitEmail)
	}
	res, err := RunLand(ctx, env, dir, LandOptions{Sha: sha, Attested: attested, Approval: approval, Branch: landBranch(ctx, c, dir),
		Environment: tried, Signoff: shown, Checked: checked, PushURL: push, PushEnv: pushEnv, Scratch: filepath.Join(lands, sha[:12])})
	if err != nil {
		return res, false, err // before any push: RunLand never fails after one
	}
	b, err := json.Marshal(res)
	if err != nil {
		return res, true, err
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		return res, true, err
	}
	return res, true, writeLandResult(filepath.Join(out, LandResultName), b)
}

// landDeadline is the deadline LandDeadlineEnv carries, if any.
func landDeadline(v string) (time.Time, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, false
	}
	return time.Unix(n, 0), true
}

// ReadLandResult reads a `runner land` result from dir without following symlinks or reading
// non-regular or oversized files.
func ReadLandResult(dir string) (LandResult, error) {
	var r LandResult
	b, err := readGuestResult(dir, LandResultName, maxAttemptResultBytes)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil || !shaRE.MatchString(r.Sha) || r.Outcome == "" {
		return r, errors.New("not a land result")
	}
	return r, nil
}

// landArgs reads `runner land`'s flags.
func landArgs(args []string) (sha, attested, out string, ok bool) {
	for i := 0; i+1 < len(args); i += 2 {
		switch v := args[i+1]; args[i] {
		case "--sha":
			sha = v
		case "--attested":
			attested = v
		case "--out":
			out = v
		default:
			return "", "", "", false
		}
	}
	ok = len(args)%2 == 0 && shaRE.MatchString(sha) && (attested == "" || shaRE.MatchString(attested)) && filepath.IsAbs(out)
	return sha, attested, filepath.Clean(out), ok
}
