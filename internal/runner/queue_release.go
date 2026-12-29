package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
)

// ReleaseFile supplements the shadow file. Every rule must agree with the
// server's independently pinned policy. No deployed host has a release adapter.
const ReleaseFile = ".intelligence/release.json"

// Only the ordinary land service can authorize a change to the setup file.
const EnvironmentLandReason = "Changes to " + EnvironmentFile + " must land the ordinary way, without --train."

// workflowFiles is where GitHub reads a repository's Actions workflows. The App that pushes releases may
// not write there.
const workflowFiles = ".github/workflows"

const WorkflowLandReason = "Changes to " + workflowFiles + " must land the ordinary way, without --train."

// IsWorkflowFile says whether path is GitHub's workflow folder or in it, in any case: some file systems
// make no difference between them.
func IsWorkflowFile(path string) bool {
	top, rest, _ := strings.Cut(path, "/")
	next, _, _ := strings.Cut(rest, "/")
	return strings.EqualFold(top+"/"+next, workflowFiles)
}

// ReleaseRules are a repository's release policy. The file is public, so it names no host: the target
// that the server and the host each pin does.
type ReleaseRules struct {
	Branch, Lane, Watch                     string
	Schema, Ancestors                       []string
	MigrationOrder                          string   // timestamp or timestamp-legacy
	Migrations                              []string // literal roots containing timestamped SQL migrations
	Preflight, Suite, Docker, Compatibility string
	CI                                      []string
	Conditional                             map[string]string
	Health, BotStart                        string
	Post                                    []string
}

// TrainHost is the local adapter. It deliberately cannot address a network
// remote or inherit a credential helper. The server supplies the target,
// checkout root and policy, never a workflow move or a plan command.
type TrainHost struct {
	Dir, Remote, Name string
	Rules             ReleaseRules
	Bundle            func(context.Context, string) (string, error)
	// Before is asked right before each check of a triage; an error starts none. Nil: none is asked.
	Before func(context.Context) error
}

type TrainBuild struct {
	Train                  PlannedTrain
	Out                    []PlanOutcome
	Checkout, Host, Remote string
	Rules                  ReleaseRules
	Checks                 []GateCheck
	Post                   []string
}

type TrainProof struct {
	Head, Base, Checkout, Host string
	Outcomes                   []GateOutcome
	Failed                     string
}

func (p TrainProof) Green(b TrainBuild) bool {
	if p.Head != b.Train.Tip || p.Base != b.Train.Base || p.Checkout != b.Checkout || p.Host != b.Host || p.Failed != "" || len(p.Outcomes) != len(b.Checks) || len(b.Checks) == 0 {
		return false
	}
	for i, c := range b.Checks {
		o := p.Outcomes[i]
		if o.Name != c.Name || o.Run != c.Run || o.Result != GatePass || o.ExitCode != 0 {
			return false
		}
	}
	return true
}

func (h TrainHost) repo() string { return queueRepoDir(h.Dir, h.Remote) }
func (h TrainHost) env() []string {
	return queueIdentity([]string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_ALLOW_PROTOCOL=file", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1"})
}

// Current verifies the actual target and protections on every observation.
func (h TrainHost) Current(ctx context.Context) (string, error) {
	if !filepath.IsAbs(h.Remote) || !filepath.IsAbs(h.Dir) || !ValidBranch(h.Rules.Branch) || h.Name == "" {
		return "", errors.New("no authorized local release host or branch")
	}
	for _, key := range []string{"receive.denyNonFastForwards", "receive.denyDeletes", "core.bare"} {
		if v, err := git(ctx, h.env(), h.Remote, "config", "--local", "--bool", "--get", key); err != nil || v != "true" {
			return "", fmt.Errorf("missing protection: %s", key)
		}
	}
	out, err := git(ctx, h.env(), h.Remote, "ls-remote", "--symref", "--", h.Remote, "HEAD")
	if err != nil {
		return "", err
	}
	tip, err := parseTip(out)
	if err != nil || tip.Branch != h.Rules.Branch {
		return "", errors.New("default branch does not match the authorized branch")
	}
	return tip.Commit, nil
}

func (r ReleaseRules) validMigrations() bool {
	if len(r.Migrations) == 0 || r.MigrationOrder != "timestamp" && r.MigrationOrder != "timestamp-legacy" {
		return false
	}
	for _, p := range r.Migrations {
		if !validRepoPattern(p) || !strings.HasSuffix(p, "/") {
			return false
		}
	}
	return true
}

func (h TrainHost) policy(ctx context.Context, base string) error {
	return h.policyAt(ctx, h.Remote, base)
}

// Only exit 1 proves non-ancestry. A missing object or a failed read
// must leave the result unknown.
func trainAncestor(ctx context.Context, env []string, repo, base, tip string) error {
	_, err := git(ctx, env, repo, "merge-base", "--is-ancestor", base, tip)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit != nil && exit.ExitCode() == 1 && ctx.Err() == nil {
		return ErrTrainMismatch
	}
	return err
}

func (h TrainHost) policyAt(ctx context.Context, repo, base string) error {
	r := h.Rules
	watch, err := time.ParseDuration(r.Watch)
	if err != nil || watch <= 0 || len(r.CI) == 0 || len(r.Post) == 0 || len(r.Schema) == 0 || r.Ancestors == nil || r.Conditional == nil {
		return fmt.Errorf("%w: incomplete release policy", ErrTrainMismatch)
	}
	fields := []string{r.Lane, r.Preflight, r.Docker, r.Compatibility, r.Health, r.BotStart}
	if r.Suite != "" { // Docker may be the whole suite
		fields = append(fields, r.Suite)
	}
	if !r.validMigrations() {
		return fmt.Errorf("%w: migration roots require literal directories and a known order", ErrTrainMismatch)
	}
	for _, p := range r.Schema {
		if !validRepoPattern(p) {
			return fmt.Errorf("%w: invalid schema pattern", ErrTrainMismatch)
		}
	}
	for p, name := range r.Conditional {
		if !validRepoPattern(p) {
			return fmt.Errorf("%w: invalid conditional pattern", ErrTrainMismatch)
		}
		fields = append(fields, name)
	}
	for _, group := range [][]string{fields, r.CI, r.Post, r.Schema} {
		for _, v := range group {
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("%w: empty release rule", ErrTrainMismatch)
			}
		}
	}
	for _, a := range r.Ancestors {
		if !shaRE.MatchString(a) {
			return fmt.Errorf("%w: invalid required ancestor", ErrTrainMismatch)
		}
		if err := trainAncestor(ctx, h.env(), repo, a, base); err != nil {
			return err
		}
	}
	queue, err := configBlob(ctx, h.env(), repo, base+":"+QueueFile)
	if err != nil {
		return err
	}
	if cfg, err := ParseQueueFile(queue); err != nil || cfg.Mode != QueueLand {
		return fmt.Errorf("%w: base did not opt in", ErrTrainMismatch)
	}
	src, err := configBlob(ctx, h.env(), repo, base+":"+ReleaseFile)
	if err != nil {
		return err
	}
	var file ReleaseRules
	d := json.NewDecoder(bytes.NewReader(src))
	d.DisallowUnknownFields()
	if d.Decode(&file) != nil || d.Decode(new(any)) != io.EOF || !reflect.DeepEqual(r, file) {
		return ErrTrainMismatch
	}
	return nil
}

func (h TrainHost) Assemble(ctx context.Context, items []PlanItem) (TrainBuild, error) {
	var b TrainBuild
	base, err := h.Current(ctx)
	if err != nil {
		return b, err
	}
	if err = h.policy(ctx, base); err != nil {
		return b, err
	}
	if len(items) == 0 || h.Bundle == nil {
		return b, errors.New("no changes or bundle reader")
	}
	b, _, err = h.assemble(ctx, items, base, PlanOptions{})
	if err != nil || len(b.Train.Items) == 0 {
		return b, err
	}
	b.Checkout, err = os.MkdirTemp(h.Dir, "tested-")
	return b, err
}

func (h TrainHost) assemble(ctx context.Context, items []PlanItem, base string, opts PlanOptions) (TrainBuild, PlanResult, error) {
	var b TrainBuild
	q := PlanRequest{Remote: h.Remote, Branch: h.Rules.Branch, Items: items}
	rebase := func(ctx context.Context, env []string, dir, head, onto string) (RebaseResult, error) {
		if _, err := git(ctx, env, dir, "checkout", "-q", "--detach", "--force", head); err != nil {
			return RebaseResult{}, err
		}
		if _, err := git(ctx, env, dir, "clean", "-ffdxq"); err != nil {
			return RebaseResult{}, err
		}
		merges, err := hasMerges(ctx, env, dir, onto, head)
		if err != nil {
			return RebaseResult{}, err
		}
		r, err := ontoBase(ctx, env, dir, onto, head, merges, RebaseOptions{ListAt: base, isolation: opts.isolation})
		return RebaseResult{Head: r.Head, Conflicts: r.Conflict}, err
	}
	res, err := PlanQueue(ctx, q, PlanOptions{
		Dir: h.Dir, Env: h.env(), Bundle: h.Bundle, Rebase: rebase,
		release: true, fetch: opts.fetch, isolation: opts.isolation, schema: h.Rules.Schema, migrations: h.Rules.Migrations, migrationOrder: h.Rules.MigrationOrder,
	})
	if err != nil {
		return b, res, err
	}
	if res.Base != base || res.Mode != QueueLand || res.Answers(q) != nil {
		return b, res, errors.New("base or plan changed")
	}
	b.Out = res.Out
	if len(res.Trains) == 0 {
		return b, res, nil
	}
	b.Train = res.Trains[0]
	b.Host, b.Remote, b.Rules = h.Name, h.Remote, h.Rules
	b.Checks, b.Post, err = h.commands(ctx, b.Train)
	if err != nil {
		return b, res, err
	}
	return b, res, err
}

func matchesAny(patterns, files []string) bool {
	for _, p := range patterns {
		for _, f := range files {
			if (LandListEntry{Path: p}).matches(f) {
				return true
			}
		}
	}
	return false
}

// trainGate lets the ordinary command join merge Intelligence's gates into the
// combined preflight already on the train. Keep the sealed command verbatim,
// including in the receipt. Only the self-deploy policy knows what this
// repository's make preflight runs. Never infer coverage from shell fragments.
func (r ReleaseRules) trainGate(checks []GateCheck, c GateCheck) GateCheck {
	if r.Health != SelfDeployURL {
		return c
	}
	switch {
	case c.Name == "preflight" && c.Public && (c.Run == "scripts/preflight -fetch=false" || c.Run == "make preflight"):
	case c.Name == "lint-go" && !c.Public && c.Run == "make lint-go":
	default:
		return c
	}
	for _, have := range checks {
		if have.Name == "preflight" && have.Required &&
			(have.Run == "scripts/preflight -fetch=false && make lint-go" || have.Run == "make preflight") {
			c.Run = have.Run
			break
		}
	}
	return c
}

func (h TrainHost) commands(ctx context.Context, t PlannedTrain) ([]GateCheck, []string, error) {
	files, err := changedPaths(ctx, h.env(), h.repo(), t.Base, t.Tip)
	if err != nil {
		return nil, nil, err
	}
	if slices.Contains(files, EnvironmentFile) {
		return nil, nil, fmt.Errorf("%w: train changes %s, which must land the ordinary way", ErrTrainMismatch, EnvironmentFile)
	}
	if slices.ContainsFunc(files, IsWorkflowFile) {
		return nil, nil, fmt.Errorf("%w: train changes %s, which must land the ordinary way", ErrTrainMismatch, workflowFiles)
	}
	if len(files) == 0 {
		return nil, nil, fmt.Errorf("%w: empty train", ErrTrainMismatch)
	}
	r := h.Rules
	post := []string{"health:" + r.Health, "bot:" + r.BotStart}
	for _, name := range r.CI {
		post = append(post, "ci:"+name)
	}
	for p, name := range r.Conditional {
		if matchesAny([]string{p}, files) {
			post = append(post, "ci:"+name)
		}
	}
	for _, name := range r.Post {
		post = append(post, "post:"+name)
	}
	checks := []GateCheck{}
	// Each command runs once, however many ask for it, with the longest limit any of them gives it. The
	// policy's name for it wins, since the name says whether the check takes the host's test line.
	join := func(c GateCheck, policy bool) {
		i := slices.IndexFunc(checks, func(have GateCheck) bool { return have.Run == c.Run })
		if i < 0 {
			checks = append(checks, c)
			return
		}
		have := checks[i]
		have.Timeout = max(have.Timeout, c.Timeout)
		have.Required, have.Heavy, have.Public = have.Required || c.Required, have.Heavy || c.Heavy, have.Public || c.Public
		if !policy {
			checks[i] = have
			return
		}
		have.Name = c.Name
		checks = append(slices.Delete(checks, i, i+1), have)
	}
	add := func(name, command string) {
		join(GateCheck{Name: name, Run: command, Timeout: time.Hour, Required: true}, true)
	}
	add("preflight", r.Preflight)
	policy := migrationPolicy{roots: r.Migrations, schema: r.Schema, orderName: r.MigrationOrder, live: t.Base}
	if why, _, err := policy.screen(ctx, h.env(), h.repo(), t.Base, t.Tip, files, true); err != nil {
		return nil, nil, err
	} else if why != "" {
		return nil, nil, fmt.Errorf("%w: %s", ErrTrainMismatch, why)
	}
	if policy.sensitive(files) {
		if len(t.Items) != 1 {
			return nil, nil, fmt.Errorf("%w: schema change requires isolation", ErrTrainMismatch)
		}
		add("compatibility", r.Compatibility)
	}
	// The base's checks stay in: a change does not weaken what it is measured by.
	for _, at := range []string{t.Base, t.Tip} {
		cfg, _, err := gatesConfigAt(ctx, h.env(), h.repo(), at)
		if err != nil {
			return nil, nil, err
		}
		for _, c := range cfg.Checks {
			if c.Smoke {
				post = append(post, "smoke:"+c.Name+":"+c.Run)
				continue
			}
			join(r.trainGate(checks, c), false)
		}
	}
	if r.Suite != "" {
		add("suite", r.Suite)
	}
	add("docker", r.Docker)
	slices.Sort(post)
	return checks, slices.Compact(post), nil
}

func (h TrainHost) clean(ctx context.Context, dir, head string) bool {
	at, err := git(ctx, h.env(), dir, "rev-parse", "HEAD")
	if err != nil || at != head {
		return false
	}
	status, err := git(ctx, h.env(), dir, "status", "--porcelain", "--untracked-files=all")
	return err == nil && status == ""
}

func (h TrainHost) validate(ctx context.Context, b TrainBuild) error {
	base, err := h.Current(ctx)
	if err != nil {
		return err
	}
	if b.Train.Base != base {
		return errors.New("base changed")
	}
	return h.CheckRange(ctx, b)
}

// CheckRange verifies the exact range and its required checks even after
// the branch has advanced to the tested tip.
func (h TrainHost) CheckRange(ctx context.Context, b TrainBuild) error {
	return h.checkRange(ctx, h.Remote, b)
}

func (h TrainHost) checkRange(ctx context.Context, repo string, b TrainBuild) error {
	base := b.Train.Base
	if !shaRE.MatchString(base) || base == b.Train.Tip || len(b.Train.Items) == 0 || b.Host != h.Name || b.Remote != h.Remote || !reflect.DeepEqual(b.Rules, h.Rules) || filepath.Dir(b.Checkout) != h.Dir || !shaRE.MatchString(b.Train.Tip) {
		return ErrTrainMismatch
	}
	if err := h.policyAt(ctx, repo, base); err != nil {
		return err
	}
	if err := trainAncestor(ctx, h.env(), h.repo(), base, b.Train.Tip); err != nil {
		return err
	}
	checks, post, err := h.commands(ctx, b.Train)
	if err != nil {
		return err
	}
	if !slices.Equal(checks, b.Checks) || !slices.Equal(post, b.Post) {
		return ErrTrainMismatch
	}
	return nil
}

func (h TrainHost) Test(ctx context.Context, b TrainBuild) (TrainProof, error) {
	p := TrainProof{Head: b.Train.Tip, Base: b.Train.Base, Checkout: b.Checkout, Host: h.Name}
	if err := h.validate(ctx, b); err != nil {
		return p, err
	}
	if _, err := git(ctx, h.env(), h.repo(), "worktree", "add", "--quiet", "--detach", p.Checkout, p.Head); err != nil {
		return p, err
	}
	for _, c := range b.Checks {
		if !h.clean(ctx, p.Checkout, p.Head) {
			return p, errors.New("checkout changed")
		}
		o := runCheck(ctx, withEnv(h.env(), "INTELLIGENCE_LAND_RANGE="+p.Base+".."+p.Head), p.Checkout, c)
		o.Output = "" // only the verdict and command belong in the receipt
		p.Outcomes = append(p.Outcomes, o)
		if ctx.Err() != nil {
			return p, ctx.Err()
		}
		if o.Result != GatePass {
			p.Failed = c.Name
			return p, nil
		}
	}
	if !h.clean(ctx, p.Checkout, p.Head) {
		return p, errors.New("checks changed checkout")
	}
	return p, nil
}

// BisectTrain finds the first failing change in items using O(log B) binary search over prefix
// tips. The caller must have already verified that base passes and tip fails.
func BisectTrain(items []PlanOutcome, tip string, fails func(string) (bool, error)) (PlanOutcome, bool, error) {
	if len(items) == 0 {
		return PlanOutcome{}, false, nil
	}
	lo, hi := 0, len(items)-1
	testedRed := items[hi].Tip == tip
	for lo < hi {
		mid := lo + (hi-lo)/2
		bad, err := fails(items[mid].Tip)
		if err != nil {
			return PlanOutcome{}, false, err
		}
		if bad {
			hi = mid
			testedRed = true
		} else {
			lo = mid + 1
		}
	}
	if !testedRed {
		bad, err := fails(items[lo].Tip)
		if err != nil {
			return PlanOutcome{}, false, err
		}
		if !bad {
			return PlanOutcome{}, false, nil
		}
	}
	return items[lo], true, nil
}

// Triage runs the failed command in fresh checkouts. These observations
// cannot produce a green receipt. A binary search over prefix tips identifies
// the introducing change in O(log B) checks.
func (h TrainHost) Triage(ctx context.Context, b TrainBuild, p TrainProof) (string, string, error) {
	n := len(p.Outcomes) - 1
	if n < 0 || n >= len(b.Checks) || p.Failed == "" || p.Failed != b.Checks[n].Name {
		return "", "", errors.New("no failed check")
	}
	fails := func(head string) (bool, error) {
		dir, err := os.MkdirTemp(h.Dir, "triage-")
		if err != nil {
			return false, err
		}
		if _, err := git(ctx, h.env(), h.repo(), "worktree", "add", "--quiet", "--detach", dir, head); err != nil {
			return false, err
		}
		defer func() {
			_, _ = git(context.WithoutCancel(ctx), h.env(), h.repo(), "worktree", "remove", "--force", dir)
		}()
		if h.Before != nil {
			if err := h.Before(ctx); err != nil {
				return false, errors.Join(ErrTrainStep, err)
			}
		}
		o := runCheck(ctx, withEnv(h.env(), "INTELLIGENCE_LAND_RANGE="+p.Base+".."+head), dir, b.Checks[n])
		if o.Result != GatePass && o.Result != GateFail {
			return false, errors.New("inconclusive check")
		}
		return o.Result == GateFail, nil
	}
	red, err := fails(p.Head)
	if err != nil {
		return "", "", err
	}
	base, err := fails(p.Base)
	if err != nil {
		return "", "", err
	}
	if base {
		return "", "red on base: " + p.Failed, nil
	}
	if !red {
		return "", "passed alone: " + p.Failed, nil
	}
	culprit, found, err := BisectTrain(b.Train.Items, p.Head, fails)
	if err != nil {
		return "", "", err
	}
	if found {
		return culprit.RunID, "change failed " + p.Failed, nil
	}
	return "", "inconsistent result: " + p.Failed, nil
}

// ErrTrainUnsent is returned only before Git is asked to send anything.
var ErrTrainUnsent = errors.New("push was not started")

func (h TrainHost) Push(ctx context.Context, b TrainBuild, p TrainProof) error {
	if !p.Green(b) || !h.clean(ctx, b.Checkout, b.Train.Tip) {
		return fmt.Errorf("%w: missing checkout or exact passing receipt", ErrTrainUnsent)
	}
	if err := h.validate(ctx, b); err != nil {
		return fmt.Errorf("%w: %v", ErrTrainUnsent, err)
	}
	_, err := git(ctx, h.env(), h.repo(), "-c", "core.hooksPath=/dev/null", "push", "--no-follow-tags", "--", h.Remote, b.Train.Tip+":refs/heads/"+h.Rules.Branch)
	return err
}

// PushRevert pushes one ordinary fast-forward revert commit prepared by TakeBack onto the
// deployed tip. It refuses non-fast-forwards, branch drift, and multi-commit ranges.
func (h TrainHost) PushRevert(ctx context.Context, b TrainBuild, revertSHA string) error {
	if !shaRE.MatchString(revertSHA) || revertSHA == b.Train.Tip || b.Remote != h.Remote || !reflect.DeepEqual(b.Rules, h.Rules) {
		return errors.New("revert push needs a valid revert commit for the deployed tip")
	}
	tip, err := h.Current(ctx)
	if err != nil || tip != b.Train.Tip {
		return errors.New("branch moved before revert push")
	}
	if err := h.policy(ctx, b.Train.Base); err != nil {
		return err
	}
	parent, err := git(ctx, h.env(), h.repo(), "rev-parse", revertSHA+"^")
	if err != nil || parent != b.Train.Tip {
		return errors.New("revert commit must be a direct child of the deployed tip")
	}
	count, err := git(ctx, h.env(), h.repo(), "rev-list", "--count", b.Train.Tip+".."+revertSHA)
	if err != nil || count != "1" {
		return errors.New("revert push must advance by exactly one commit")
	}
	_, err = git(ctx, h.env(), h.repo(), "-c", "core.hooksPath=/dev/null", "push", "--no-follow-tags", "--", h.Remote, revertSHA+":refs/heads/"+h.Rules.Branch)
	return err
}

// TakeBack prepares one unsigned revert for a fresh handover. The migration
// files remain in place. Nothing here dispatches it.
func (h TrainHost) TakeBack(ctx context.Context, b TrainBuild, id string) (string, error) {
	// Older builds did not distinguish source files from migrations.
	// Equality of two incomplete policies cannot authorize a revert.
	if !b.Rules.validMigrations() || !h.Rules.validMigrations() {
		return "", errors.New("revert needs verified migration roots")
	}
	tip, err := h.Current(ctx)
	if err != nil || tip != b.Train.Tip || b.Remote != h.Remote || !reflect.DeepEqual(b.Rules, h.Rules) {
		return "", errors.New("revert needs the deployed tip")
	}
	for _, it := range b.Train.Items {
		if it.RunID == id {
			policy := migrationPolicy{roots: b.Rules.Migrations, schema: b.Rules.Schema, orderName: b.Rules.MigrationOrder}
			back, conflicts, err := inverseRange(ctx, h.env(), h.repo(), h.Dir, b.Train.Base, tip, it.Base, it.Tip, policy, nil)
			if len(conflicts) > 0 {
				return "", errors.New("revert conflicts in " + listed(conflicts, 5))
			}
			return back, err
		}
	}
	return "", errors.New("unknown change")
}

// ExcludesPush checks the branch side of a reservation. When the head
// is unpublished the caller must also check the worktree's history.
func (h TrainHost) ExcludesPush(ctx context.Context, base, candidate, observed string) bool {
	if !shaRE.MatchString(base) || !shaRE.MatchString(candidate) || !shaRE.MatchString(observed) ||
		len(candidate) != len(observed) || base == candidate || observed == candidate {
		return false
	}
	if shallow, err := git(ctx, h.env(), h.Remote, "rev-parse", "--is-shallow-repository"); err != nil || shallow != "false" {
		return false
	}
	if _, err := git(ctx, h.env(), h.Remote, "merge-base", "--is-ancestor", base, observed); err != nil {
		return false
	}
	if observed != base {
		_, err := git(ctx, h.env(), h.Remote, "rev-parse", "--verify", "--quiet", candidate+"^{commit}")
		if err == nil {
			if !errors.Is(trainAncestor(ctx, h.env(), h.Remote, observed, candidate), ErrTrainMismatch) {
				return false
			}
		} else if !gitSaysNo(ctx, err) {
			return false
		}
	}
	history, err := git(ctx, h.env(), h.Remote, "rev-list", "--max-count=4097", base+".."+observed)
	commits := strings.Fields(history)
	return err == nil && len(commits) <= 4096 && !slices.Contains(commits, candidate)
}

// ContainsPush says whether candidate is in the branch's history up to observed: nil when it is,
// ErrTrainMismatch when a complete history has no such commit. Any other error proves nothing.
func (h TrainHost) ContainsPush(ctx context.Context, candidate, observed string) error {
	if !shaRE.MatchString(candidate) || !shaRE.MatchString(observed) {
		return errTrainRead
	}
	if shallow, err := git(ctx, h.env(), h.Remote, "rev-parse", "--is-shallow-repository"); err != nil || shallow != "false" {
		return errTrainRead
	}
	if _, err := git(ctx, h.env(), h.Remote, "rev-parse", "--verify", "--quiet", observed+"^{commit}"); err != nil {
		return errTrainRead
	}
	if _, err := git(ctx, h.env(), h.Remote, "rev-parse", "--verify", "--quiet", candidate+"^{commit}"); err != nil {
		if gitSaysNo(ctx, err) {
			return ErrTrainMismatch // observed and its whole history are here, and candidate is not
		}
		return errTrainRead
	}
	return trainAncestor(ctx, h.env(), h.Remote, candidate, observed)
}
