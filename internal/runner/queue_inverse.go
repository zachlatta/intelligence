package runner

import (
	"context"
	"errors"
	"os"
	"slices"
	"time"
)

var errUnsafeInverse = errors.New("cannot independently rebuild this change while preserving applied migrations")

// Keep infrastructure failures distinct from a change whose build failed.
func changeBuildFailed(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		// A failed checkout restoration is also a host error.
		parts := joined.Unwrap()
		return len(parts) == 1 && changeBuildFailed(parts[0])
	}
	var build *BuildError
	return errors.As(err, &build) && build != nil && build.Outcome.Result == GateFail
}

// ErrTrainTimedOut is a release step that ran out of time: a rebuild of generated files, or a check
// that could not reach a verdict. It is no verdict on a change; the server caps how often it repeats.
var ErrTrainTimedOut = errors.New("a release step ran out of time")

// ErrTrainStep is a check of a triage that may not start any more: a change left the release, or the queue
// stopped, since the one before it.
var ErrTrainStep = errors.New("the release no longer allows this check")

// TrainTimedOut says err is a step that ran out of time, as ErrTrainTimedOut or a build's timeout.
func TrainTimedOut(err error) bool {
	var build *BuildError
	return errors.Is(err, ErrTrainTimedOut) || errors.As(err, &build) && build != nil && build.Outcome.Result == GateTimeout
}

// Invert a range as one tree change, including merges. Use the original
// base's build instructions for both planning and recovery.
func inverseRange(ctx context.Context, env []string, repo, root, base, tip, from, to string, policy migrationPolicy, isolation TrainIsolation) (string, []string, error) {
	list, err := landListAt(ctx, env, repo, base)
	if err != nil {
		return "", nil, err
	}
	files, err := changedPaths(ctx, env, repo, from, to)
	if err != nil {
		return "", nil, err
	}
	keep, err := policy.inventory(files)
	if err != nil {
		return "", nil, err
	}
	tree, conflicts, err := replayed(ctx, env, repo, to, from, tip)
	if err != nil {
		return "", nil, err
	}
	for _, file := range conflicts {
		if !slices.Contains(files, file) || (!slices.Contains(keep, file) && (!list.built(file) || list.Build == "")) {
			return "", conflicts, nil
		}
	}
	build := slices.ContainsFunc(files, list.built)
	if build && list.Build == "" {
		return "", nil, errUnsafeInverse
	}
	dir, err := os.MkdirTemp(root, "inverse-")
	if err != nil {
		return "", nil, err
	}
	if _, err := git(ctx, env, repo, "worktree", "add", "--quiet", "--detach", dir, tip); err != nil {
		return "", nil, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, _ = git(cleanup, env, repo, "worktree", "remove", "--force", dir)
	}()
	r := rebaser{o: RebaseOptions{isolation: isolation}, env: withEnv(env, "GIT_LITERAL_PATHSPECS=1"), buildEnv: env, dir: dir, base: tip, list: list}
	if _, err := r.git(ctx, "read-tree", "--reset", "-u", tree); err != nil {
		return "", nil, err
	}
	for _, file := range files {
		if policy.migration(file) || list.built(file) {
			// A later build can remove an output added by this member.
			// With neither copy present there is nothing to restore.
			index, err := r.git(ctx, "ls-files", "-z", "--", file)
			if err != nil {
				return "", nil, err
			}
			if index == "" {
				atTip, err := r.git(ctx, "ls-tree", "-z", "--name-only", "HEAD", "--", file)
				if err != nil {
					return "", nil, err
				}
				if atTip == "" {
					continue
				}
			}
			if _, err := r.git(ctx, "restore", "--source=HEAD", "--staged", "--worktree", "--", file); err != nil {
				return "", nil, err
			}
		}
	}
	if _, err := r.git(ctx, "commit", "--allow-empty", "-qm", "Revert approved change"); err != nil {
		return "", nil, err
	}
	result, err := r.finish(ctx, build, tip)
	if err != nil {
		return "", nil, err
	}
	changed, err := changedPaths(ctx, env, repo, tip, result.Head)
	if err != nil {
		return "", nil, err
	}
	if slices.ContainsFunc(changed, policy.migration) {
		return "", nil, errUnsafeInverse
	}
	return result.Head, nil, nil
}
