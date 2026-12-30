package runner

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// The runner's part in a land that the host pushes (land_push.go).
//
// A land goes by the repository on record, the runner's own Git configuration and the commits as data. It
// reads the base branch from the repository on record, and decides, in a bare repository of the runner's
// own over the checkout's objects, which Git names by their content. Only the rebase's and the checks'
// working files are a worktree of the checkout, as the checks' setup expects, with its hooks off.
//
// The runner does not push. It leaves the commits as packs for the host, which has the push's login and
// repeats every decision on its own copy.

const (
	// LandReady is what `runner land --push host` ends with, between the runner and the host only: the commit
	// is rebased and checked, and packed for the host to push.
	LandReady = "ready"

	landHistoryName = "land-history.pack" // the commits and trees the host needs
	landFilesName   = "land-files.pack"   // and the files
)

var landOfferFiles = []string{landHistoryName, landFilesName}

// noHooks has a git command in the run's checkout run none of its hooks, its file monitor included.
var noHooks = []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}

// isolatedGitEnv is env with a HOME and a git configuration of the runner's own, in dir, and no git setting
// of env's but who commits.
func isolatedGitEnv(env []string, dir string) ([]string, error) {
	name, err := writeRunnerGitConfig(dir)
	if err != nil {
		return nil, err
	}
	kept := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, "GIT_") || strings.HasPrefix(kv, "GIT_COMMITTER_") || strings.HasPrefix(kv, "GIT_AUTHOR_") {
			kept = append(kept, kv)
		}
	}
	return asPushed(withEnv(kept, "HOME="+dir, "XDG_CONFIG_HOME="+dir, "GIT_CONFIG_GLOBAL="+name, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0")), nil
}

// ownRepo is a bare repository of the runner's own in a new directory in parent, with the objects of
// checkout and nothing else of it: no hook, setting or ref. Its origin is the repository url. env is the one
// for git in it.
func ownRepo(ctx context.Context, env []string, checkout, url, parent string) (repo string, own []string, cleanup func(), err error) {
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", nil, nil, err
	}
	dir, err := os.MkdirTemp(parent, "own-*")
	if err != nil {
		return "", nil, nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) } // the link to the objects, never what it names
	defer func() {
		if err != nil {
			cleanup()
		}
	}()
	if own, err = isolatedGitEnv(env, dir); err != nil {
		return "", nil, nil, err
	}
	objects, err := git(ctx, own, checkout, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return "", nil, nil, err
	}
	repo = filepath.Join(dir, "own.git")
	if _, err = git(ctx, own, dir, "init", "--quiet", "--bare", "--template=", repo); err != nil {
		return "", nil, nil, err
	}
	if err = os.RemoveAll(filepath.Join(repo, "objects")); err != nil {
		return "", nil, nil, err
	}
	if err = os.Symlink(objects, filepath.Join(repo, "objects")); err != nil {
		return "", nil, nil, err
	}
	config := [][2]string{{"core.hooksPath", os.DevNull}, {"gc.auto", "0"}, {"maintenance.auto", "false"}, {"remote.origin.url", url}}
	if partial, _ := git(ctx, own, checkout, "config", "--get", "remote.origin.promisor"); partial == "true" {
		config = append(config, promisorConfig(url)...) // it lacks files, which git asks the repository for
	}
	for _, kv := range config {
		if _, err = git(ctx, own, repo, "config", kv[0], kv[1]); err != nil {
			return "", nil, nil, err
		}
	}
	return repo, own, cleanup, nil
}

// fetchBase brings the base branch, as the repository on record has it now, into own, and has the
// checkout's origin ref say the same for the checks that read it.
func fetchBase(ctx context.Context, env, ownEnv []string, checkout, own, branch string) (string, error) {
	ref := "refs/remotes/origin/" + branch
	// What own says it has, so that only what is new is sent.
	if tip, err := git(ctx, ownEnv, checkout, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
		_, _ = git(ctx, ownEnv, own, "update-ref", "refs/intelligence/have", tip)
	}
	if _, err := git(ctx, ownEnv, own, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", "origin",
		"+refs/heads/"+branch+":"+ref); err != nil {
		return "", fmt.Errorf("fetching %s: %w", branch, err)
	}
	base, err := git(ctx, ownEnv, own, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	_, err = git(ctx, env, checkout, slices.Concat(noHooks, []string{"update-ref", ref, base})...)
	return base, err
}

// recordedBranch is the branch a run lands on: its configured base, else the default branch of the
// repository on record.
func recordedBranch(ctx context.Context, c *Config) (string, error) {
	if c.Base != "" {
		return c.Base, nil
	}
	url, _, err := CloneURL(c.Repo)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "branch-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	env, err := isolatedGitEnv(c.gitEnv(), dir)
	if err != nil {
		return "", err
	}
	// In dir, which is in no repository: no configuration but the runner's.
	out, err := git(ctx, withEnv(env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir)), dir, "ls-remote", "--symref", "--", url, "HEAD")
	if err != nil {
		return "", fmt.Errorf("reading the repository's default branch: %w", err)
	}
	tip, err := parseTip(out)
	return tip.Branch, err
}

// attributesOf is env with git reading the attributes of files from commit's own .gitattributes, as a
// bare repository has none checked out.
func attributesOf(env []string, commit string) []string {
	return withEnv(env, "GIT_ATTR_SOURCE="+commit)
}

// writeOffer packs into dir all the host needs to repeat the land's decisions and push landed: the history
// of its commits, what changed between them, and the files the rules are read from.
func writeOffer(ctx context.Context, env []string, repo, dir, base, landed string, o LandOptions) error {
	approved, reviewed := comparedWith(o.Approval, o.Sha)
	var history []string
	for _, c := range []string{landed, base, o.Sha, approved, reviewed, o.Attested} {
		if !slices.Contains(history, c) && hasCommit(ctx, env, repo, c) {
			history = append(history, c)
		}
	}
	if err := packObjects(ctx, env, repo, strings.Join(history, "\n")+"\n", filepath.Join(dir, landHistoryName), "--revs", "--filter=blob:none"); err != nil {
		return err
	}
	ids, err := offerObjects(ctx, env, repo, base, landed, o.Sha, approved, reviewed)
	if err != nil {
		return err
	}
	return packObjects(ctx, env, repo, ids, filepath.Join(dir, landFilesName))
}

// comparedWith is the commits a land is compared with, beside the one it is of.
func comparedWith(a *LandApproval, sha string) (approved, reviewed string) {
	if a == nil {
		return sha, ""
	}
	return a.Sha, a.Reviewed
}

func hasCommit(ctx context.Context, env []string, repo, c string) bool {
	if !shaRE.MatchString(c) {
		return false
	}
	_, err := git(ctx, env, repo, "cat-file", "-e", c+"^{commit}")
	return err == nil
}

// offerObjects lists, a line each, the objects that deciding about landed on base reads, and those the push
// sends: the trees say which, so a list made where some are missing still names them.
func offerObjects(ctx context.Context, env []string, repo, base, landed, sha, approved, reviewed string) (string, error) {
	var ids strings.Builder
	since, err := gitBytes(ctx, env, repo, "rev-list", "--objects", "--no-object-names", "--missing=allow-any", base+".."+landed)
	if err != nil {
		return "", err
	}
	ids.Write(since)
	pairs := [][2]string{{base, landed}}
	for _, c := range slices.Compact([]string{sha, approved, reviewed}) {
		if !hasCommit(ctx, env, repo, c) {
			continue
		}
		from, err := mergeBases(ctx, env, repo, base, c)
		if err != nil {
			return "", err
		}
		for _, f := range from {
			pairs = append(pairs, [2]string{f, c}, [2]string{f, base})
		}
	}
	for _, p := range pairs {
		if err := changedFiles(ctx, env, repo, p[0], p[1], &ids); err != nil {
			return "", err
		}
	}
	// Each commit by itself: of the two sides, for the host puts them on the base one after the other, and of
	// what is pushed.
	for _, rng := range []string{base + "..." + sha, base + ".." + landed} {
		commits, err := git(ctx, env, repo, "rev-list", "--no-merges", rng)
		if err != nil {
			return "", err
		}
		each, err := gitInput(ctx, env, repo, commits+"\n", "diff-tree", "--stdin", "-r", "-z", "--raw", "--no-commit-id", "--no-abbrev", "--no-renames")
		if err != nil {
			return "", err
		}
		fileVersions(each, &ids)
	}
	// The approved commit's too: its patch is read with the attributes it has.
	for _, c := range []string{base, landed, sha, approved} {
		if c != base && c != landed && !hasCommit(ctx, env, repo, c) {
			continue
		}
		if err := ruleFiles(ctx, env, repo, c, &ids); err != nil {
			return "", err
		}
	}
	return ids.String(), nil
}

// wholeOffer is an error when repo lacks an object that offerObjects names.
func wholeOffer(ctx context.Context, env []string, repo, base, landed, sha string, a *LandApproval) error {
	approved, reviewed := comparedWith(a, sha)
	ids, err := offerObjects(ctx, env, repo, base, landed, sha, approved, reviewed)
	if err != nil {
		return err
	}
	have, err := gitInput(ctx, env, repo, ids, "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(have, "\n") {
		if id, missing := strings.CutSuffix(line, " missing"); missing {
			return fmt.Errorf("the runner left out %s, which the land needs", short(id))
		}
	}
	return nil
}

// fileEntry says whether mode is that of a file or a link, whose content is an object of the repository.
func fileEntry(mode string) bool { return strings.HasPrefix(mode, "100") || mode == "120000" }

// changedFiles adds to ids both versions of every file that differs between commits a and b.
func changedFiles(ctx context.Context, env []string, repo, a, b string, ids *strings.Builder) error {
	out, err := gitBytes(ctx, env, repo, "diff-tree", "-r", "-z", "--raw", "--no-abbrev", "--no-renames", a, b)
	if err != nil {
		return err
	}
	fileVersions(string(out), ids)
	return nil
}

// fileVersions adds to ids both versions of every file in raw, which git diff-tree -r -z --raw wrote.
func fileVersions(raw string, ids *strings.Builder) {
	for f := range strings.SplitSeq(raw, "\x00") {
		// ":<old mode> <new mode> <old id> <new id> <status>", then the path.
		m := strings.Fields(f)
		if len(m) != 5 || !strings.HasPrefix(m[0], ":") {
			continue
		}
		if fileEntry(m[0][1:]) && shaRE.MatchString(m[2]) {
			ids.WriteString(m[2] + "\n")
		}
		if fileEntry(m[1]) && shaRE.MatchString(m[3]) {
			ids.WriteString(m[3] + "\n")
		}
	}
}

// ruleFiles adds to ids the files of commit that say how it lands, and its Git attributes.
func ruleFiles(ctx context.Context, env []string, repo, commit string, ids *strings.Builder) error {
	out, err := gitBytes(ctx, env, repo, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		meta, p, _ := strings.Cut(entry, "\t")
		m := strings.Fields(meta)
		if len(m) == 3 && fileEntry(m[0]) && (path.Base(p) == ".gitattributes" ||
			slices.Contains([]string{GatesFile, gatesAgents, EnvironmentFile, LandListFile}, p)) {
			ids.WriteString(m[2] + "\n")
		}
	}
	return nil
}

// pushArgs is the push of commit landed to branch at url, if the branch is still at base: with no hook,
// helper, redirect, tag or submodule, whatever configuration says.
func pushArgs(url, branch, base, landed string) []string {
	ref := "refs/heads/" + branch
	return []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "credential.helper=", "-c", "core.askPass=", "-c", "http.cookieFile=",
		"-c", "http.followRedirects=false", "push", "--porcelain", "--no-follow-tags", "--recurse-submodules=no",
		"--force-with-lease=" + ref + ":" + base, "--", url, landed + ":" + ref}
}

// pushEnded sets in res how git's push of landed ended, from what git said (out) and its error, and says
// whether the land is over: not when the branch moved, which pushed nothing. Only a named decision of the
// remote, or git's own rejection, proves that, and either only beside a new reading of the branch that does not
// have landed (arrived: whether it has, and whether that is known). All else is uncertain.
func (res *LandResult) pushEnded(branch, landed, out string, err error, arrived func() (has, known bool)) (over bool) {
	flag, summary, reported := pushStatus(out, "refs/heads/"+branch)
	mine, named := reported && flag == '!' && gitRejected(summary), reported && flag == '!' && remoteRefused(summary)
	if mine || named {
		has, known := arrived()
		absent := known && !has
		mine, named = mine && absent, named && absent
	}
	switch {
	case reported && (flag == ' ' || flag == '*'):
		// The remote reported the branch moved to landed: this land's push.
		res.Outcome, res.Landed, res.Pushed = LandLanded, landed, true
		return true
	case mine:
		return false // the branch moved, and nothing was pushed: try again
	case named:
		res.Outcome, res.Refused = LandPushFailed, cleanOutput(summary)
		res.Detail = "the remote refused the push " + cleanOutput(summary) + ", so nothing was pushed: " + lastLines(cleanOutput(out), 20)
		return true
	case reported && flag == '=':
		res.Outcome, res.Candidate = LandUncertain, landed
		res.Detail = fmt.Sprintf("%s was already at %s when this land pushed it: something else pushed that very commit, and this land "+
			"cannot tell what. It may have been an earlier delivery of this land", branch, short(landed))
		return true
	}
	res.Outcome, res.Candidate = LandUncertain, landed
	said := "git reported no outcome for the branch"
	if reported {
		said = "git's word on the branch does not prove that it was refused (" + cleanOutput(summary) + ")"
	} else if err != nil {
		said = "the push failed with no outcome for the branch"
	}
	res.Detail = fmt.Sprintf("pushing %s (%s rebased on %s) to %s: %s, so it may or may not have moved the branch: %s", short(landed),
		short(res.Sha), short(res.Base), branch, said, lastLines(cleanOutput(out), 20))
	return true
}
