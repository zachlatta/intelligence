package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Merging one pushed branch (docs/workflows.md, Merging pushed branches). The container that merges a branch is
// a release's (train_container.go), with one difference: it makes an ordinary merge commit, which keeps the
// branch's own commits, instead of rebasing signed changes on each other.
//
// The merge is made so that anybody makes the same commit again from the same two parents, message and time. So
// the step that pushes does not take the word of the container the repository's checks ran in: it makes the merge
// anew and pushes only that very commit.

// Outcomes of a look at a merged branch's deploy.
const (
	TrainOutcomeLive    = "live"
	TrainOutcomeNotLive = "not_live"
)

// MergeSpec makes a run_container_train command one of a pushed branch: its merge, or with Sha a look at the
// deploy of the merge it became.
type MergeSpec struct {
	BranchID int64  `json:"branchId"`
	Message  string `json:"message,omitempty"`
	Sha      string `json:"sha,omitempty"`  // the merge on the target whose deploy to look at
	Base     string `json:"base,omitempty"` // and what it was made on
}

func (m *MergeSpec) valid(items int) error {
	switch {
	case m.BranchID <= 0:
		return errors.New("merge needs its branch")
	case m.Sha != "" && (items != 0 || !shaRE.MatchString(m.Sha) || !shaRE.MatchString(m.Base)):
		return errors.New("a look at a deploy takes the merge's commits and no item")
	case m.Sha == "" && (items != 1 || strings.TrimSpace(m.Message) == "" || len(m.Message) > 4096):
		return errors.New("a merge takes one item and a message")
	}
	return nil
}

// errOnTarget: the target already has the branch's commit.
var errOnTarget = errors.New("the target already has this commit")

// mergeConflict lists the files a branch conflicts with its target in.
type mergeConflict struct{ files []string }

func (c mergeConflict) Error() string { return "conflicts in " + listed(c.files, 10) }

// makeMerge merges head into base in the checkout dir and returns the merge commit: git's own merge with both
// as its parents, and with later names for the migrations that a newer one on base overtook, given by the merge
// itself. Equal arguments make an equal commit.
func makeMerge(ctx context.Context, env []string, dir, base, head, message string, at time.Time) (string, []MigrationMove, error) {
	stamp := fmt.Sprintf("@%d +0000", at.Unix())
	env = withEnv(env, "GIT_AUTHOR_DATE="+stamp, "GIT_COMMITTER_DATE="+stamp)
	if _, err := git(ctx, env, dir, slices.Concat(noHooks, []string{"checkout", "-q", "--detach", "--force", base})...); err != nil {
		return "", nil, err
	}
	if _, err := git(ctx, env, dir, "clean", "-ffdxq"); err != nil {
		return "", nil, err
	}
	if trainAncestor(ctx, env, dir, head, base) == nil {
		return "", nil, errOnTarget
	}
	if _, err := git(ctx, env, dir, "merge-base", base, head); err != nil {
		return "", nil, errors.New("the branch shares no history with its target")
	}
	_, merr := git(ctx, env, dir, slices.Concat(noHooks, []string{"-c", "merge.conflictStyle=merge", "-c", "rerere.enabled=false",
		"merge", "-q", "--no-ff", "--no-verify", "--no-gpg-sign", "-m", message, head})...)
	if merr != nil {
		files, err := gitPaths(ctx, env, dir, "diff", "--name-only", "--diff-filter=U", "-z")
		if err == nil && len(files) > 0 {
			return "", nil, mergeConflict{files}
		}
		return "", nil, fmt.Errorf("merging: %w", merr)
	}
	merged, err := git(ctx, env, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", nil, err
	}
	tip, moves, err := orderMigrations(ctx, env, dir, base, merged, at)
	if err != nil {
		return "", nil, fmt.Errorf("giving its migrations a time after the target's newest: %w", err)
	}
	parents, err := git(ctx, env, dir, "show", "-s", "--format=%P", tip)
	if err != nil || parents != base+" "+head {
		return "", nil, errors.New("the merge does not have the target and the branch as its parents")
	}
	return tip, moves, nil
}

// sameMerge makes the merge of head into base again, from tip's own time, and says whether it is tip.
func sameMerge(ctx context.Context, env []string, dir, base, head, tip, message string) error {
	when, err := git(ctx, env, dir, "show", "-s", "--format=%ct", tip)
	if err != nil {
		return err
	}
	sec, err := strconv.ParseInt(when, 10, 64)
	if err != nil {
		return err
	}
	scratch, err := os.MkdirTemp(filepath.Dir(dir), ".merge-again-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	for _, args := range [][]string{{"init", "--quiet", "--template="}, {"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--", dir, base, head}} {
		if _, err := git(ctx, env, scratch, args...); err != nil {
			return err
		}
	}
	again, _, err := makeMerge(ctx, env, scratch, base, head, message, time.Unix(sec, 0))
	if err != nil {
		return err
	}
	if again != tip {
		return fmt.Errorf("%s is not the merge of %s into %s", short(tip), short(head), short(base))
	}
	return nil
}

// fetchTarget makes the bare repository repo with branch's whole history at dst, from remote.
func fetchTarget(ctx context.Context, env, netEnv []string, repo, saved, remote, branch, dst string) (string, error) {
	if err := os.MkdirAll(repo, 0o700); err != nil {
		return "", err
	}
	if _, err := git(ctx, env, repo, "init", "--quiet", "--bare", "--template="); err != nil {
		return "", err
	}
	if info, err := os.Stat(saved); err == nil && info.IsDir() {
		_, _ = git(ctx, env, repo, "fetch", "-q", "--no-tags", "--", saved, "HEAD") // only so that less is sent
	}
	if _, err := git(ctx, netEnv, repo, "fetch", "-q", "--no-tags", "--no-recurse-submodules", "--", remote, "+refs/heads/"+branch+":"+dst); err != nil {
		return "", fmt.Errorf("fetching %s: %w", branch, err)
	}
	return git(ctx, env, repo, "rev-parse", "--verify", dst+"^{commit}")
}

// mergePrepare makes the merge of in's one branch and runs the checks on it.
func mergePrepare(ctx context.Context, env, netEnv []string, remote, bare, statePath string, in TrainPrepareInput) (TrainPrepareOutput, error) {
	it := in.Items[0]
	out := TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Items: []ContainerTrainItemResult{{RequestID: it.RequestID, RunID: it.RunID, Status: "queued", HeadSHA: it.HeadSHA}}}
	fail := func(err error) (TrainPrepareOutput, error) {
		out.Detail = Redact(err.Error())
		return out, nil
	}
	parent := filepath.Dir(in.WorkDir)
	base, err := fetchTarget(ctx, env, netEnv, bare, filepath.Join(parent, RepoCopyDir), remote, in.Branch, "refs/intelligence/target")
	if err != nil {
		return fail(err)
	}
	out.Base = base
	if _, err := git(ctx, env, bare, "bundle", "unbundle", filepath.Join(in.BundlesDir, trainBundleFile(it.BundleID))); err != nil {
		return fail(fmt.Errorf("reading the pushed commits: %w", err))
	}
	if _, err := git(ctx, env, bare, "rev-parse", "--verify", it.HeadSHA+"^{commit}"); err != nil {
		return fail(errors.New("the pushed commits do not have the approved one"))
	}
	scratch := filepath.Join(filepath.Dir(statePath), "merge")
	if err := checkoutTrainWorktree(ctx, env, bare, scratch, in.Branch, base, it.HeadSHA); err != nil {
		return fail(err)
	}
	tip, moves, err := makeMerge(ctx, env, scratch, base, it.HeadSHA, in.Merge.Message, time.Now())
	res := &out.Items[0]
	var conflict mergeConflict
	switch {
	case errors.As(err, &conflict):
		out.Outcome, out.Detail = TrainOutcomeConflict, conflict.Error()
		res.Status, res.ConflictFiles = PlanConflict, conflict.files
		return out, nil
	case errors.Is(err, errOnTarget):
		res.Status = PlanOnMain
		return fail(err)
	case err != nil:
		return fail(err)
	}
	if _, err := git(ctx, env, bare, "fetch", "-q", "--no-tags", "--", scratch, tip); err != nil {
		return fail(err)
	}
	count, err := git(ctx, env, bare, "rev-list", "--count", base+".."+tip)
	if err != nil {
		return fail(err)
	}
	commits, _ := strconv.Atoi(count)
	train := PlannedTrain{Base: base, Tip: tip, Items: []PlanOutcome{{RunID: it.RunID, Sha: it.HeadSHA, State: PlanTrain, Base: base, Tip: tip, Commits: commits, Migrations: moves}}}
	res.Status, res.BaseSHA, res.RebasedSHA, res.Commits, res.Migrations = "applied", base, tip, commits, moves
	if _, err := git(ctx, env, bare, "cat-file", "-e", base+":"+ReleaseFile); err == nil {
		// What a release of this repository checks, a merge checks too: the target's own file says it.
		src, err := configBlob(ctx, env, bare, base+":"+ReleaseFile)
		if err != nil {
			return fail(err)
		}
		if in.Rules, err = ParseReleaseRules(src); err != nil {
			return fail(fmt.Errorf("reading %s on the target: %w", ReleaseFile, err))
		}
	}
	return prepareChecks(ctx, env, bare, statePath, in, train, map[string]ContainerTrainItem{it.RunID: it}, out.Items)
}

// mergeDeploy looks at the deploy of the merge in.Merge.Sha as a land's verification does (RunVerify), with the
// target read through the gateway.
func mergeDeploy(ctx context.Context, env, netEnv []string, remote, bare string, in TrainPrepareInput) (TrainPrepareOutput, error) {
	out := TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Base: in.Merge.Base, Tip: in.Merge.Sha}
	fail := func(err error) (TrainPrepareOutput, error) {
		out.Detail = Redact(err.Error())
		return out, nil
	}
	parent := filepath.Dir(in.WorkDir)
	if _, err := fetchTarget(ctx, env, netEnv, bare, filepath.Join(parent, RepoCopyDir), remote, in.Branch, "refs/intelligence/target"); err != nil {
		return fail(err)
	}
	if err := checkoutTrainWorktree(ctx, env, bare, in.WorkDir, in.Branch, in.Merge.Base, in.Merge.Sha); err != nil {
		return fail(err)
	}
	proxyAddr, stop, err := serveTrainEgress(env, in.GatewayPath)
	if err != nil {
		return fail(err)
	}
	defer stop()
	repoEnv, err := readTrainEnvironmentAt(ctx, env, bare, in.Merge.Sha)
	if err != nil {
		return fail(err)
	}
	res, err := RunVerify(ctx, containerTrainExecEnv(netEnv, repoEnv, proxyAddr), in.WorkDir, VerifyOptions{Sha: in.Merge.Sha, Base: in.Merge.Base,
		Branch: in.Branch, Remote: remote, Scratch: filepath.Join(parent, "smoke")})
	if err != nil {
		return fail(err)
	}
	out.Outcome, out.Detail, out.Checks = TrainOutcomeLive, Redact(res.Detail), res.Checks
	if res.Failed() {
		out.Outcome = TrainOutcomeNotLive
	}
	return out, nil
}

// deployAt is how commit says its deploy is looked at, nil when it does not.
func deployAt(ctx context.Context, env []string, repo, commit string) (*DeployConfig, error) {
	cfg, _, err := gatesConfigAt(ctx, env, repo, commit)
	return cfg.Deploy, err
}

// itemsDigest binds a receipt to what a command was to do.
func (a ContainerTrainArgs) itemsDigest() string {
	if a.Merge == nil {
		return TrainDigest(a.Items)
	}
	return TrainDigest([]any{a.Items, *a.Merge})
}

// MergeMessage is the merge commit's message for a pushed branch, whose title is one line.
func MergeMessage(title, target string) string {
	title = strings.Join(strings.Fields(title), " ")
	return "Merge into " + target + ": " + cmp.Or(title, "a pushed branch")
}
