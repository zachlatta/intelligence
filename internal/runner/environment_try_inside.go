package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// The containers' sides of `intelligence environment try` (environment_try.go has the host's).
//
// In the run's container, `intelligence runner try-commit` packs one commit of the checkout: its
// history (commits and trees, as the runner's own blobless clone has it) and its files. Git names
// each object by its content, so a pack that is not the commit's cannot be taken for it.
//
// In the try's container, `intelligence runner` with EnvTry makes its clone from that pack rather than
// from origin, with origin's base branch at the commit, as it would be once landed. From there on
// it is a run's own start: the same checkout, services, setup and check (Prepare,
// readyEnvironment). Then it says ready and ends: no agent, daemon, checkpoint or login.

const (
	// EnvTry is "on" in a try's container.
	EnvTry = "INTELLIGENCE_RUNNER_TRY"
	// TryCommitDir is the packed commit, in the try's IODir.
	TryCommitDir = "commit"

	tryCommitName  = "commit.json"  // tryCommit
	tryHistoryName = "history.pack" // the commit's commits, trees and tags
	tryFilesName   = "files.pack"   // its files
)

const (
	maxTryPack = 2 << 30 // each pack; more is a commit too large to try
	maxTryTags = 2000
)

// tryCommit is what goes with a packed commit.
type tryCommit struct {
	Commit string   `json:"commit"`
	Base   string   `json:"base"` // origin's base branch
	Tags   []tryTag `json:"tags,omitempty"`
	// Environment is the commit's file, for the host to book its services by. What the try uses is what
	// its own container reads from the commit.
	Environment PinnedEnvironment `json:"environment"`
}

type tryTag struct {
	Ref string `json:"ref"`
	ID  string `json:"id"`
}

var tagRefRE = regexp.MustCompile(`^refs/tags/[A-Za-z0-9][A-Za-z0-9._/+-]{0,199}$`)

// EnvironmentFingerprint identifies an environment file's content: its SHA-256, in hex.
func EnvironmentFingerprint(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}

// asPushed is env with git reading objects as a push sends them, whatever replacement refs the
// checkout has.
func asPushed(env []string) []string { return withEnv(env, "GIT_NO_REPLACE_OBJECTS=1") }

// writeTryCommit packs commit sha of repo into out, for a run whose base branch is base.
func writeTryCommit(ctx context.Context, env []string, repo, base, sha, out string) (tryCommit, error) {
	env = asPushed(env)
	tc := tryCommit{Commit: sha, Base: base}
	if got, err := git(ctx, env, repo, "rev-parse", "--verify", "--quiet", sha+"^{commit}"); err != nil || got != sha {
		return tc, fmt.Errorf("commit %s is not in the run's checkout", short(sha))
	}
	var err error
	if tc.Environment, err = findEnvironment(ctx, env, repo, sha); err != nil {
		return tc, err
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		return tc, err
	}
	refs, err := git(ctx, env, repo, "for-each-ref", "--merged="+sha, "--format=%(objectname) %(refname)", "refs/tags")
	if err != nil {
		return tc, err
	}
	history := sha + "\n"
	for _, line := range strings.Split(refs, "\n") {
		id, ref, ok := strings.Cut(line, " ")
		if ok && shaRE.MatchString(id) && tagRefRE.MatchString(ref) && len(tc.Tags) < maxTryTags {
			tc.Tags = append(tc.Tags, tryTag{Ref: ref, ID: id})
			history += id + "\n"
		}
	}
	if err := packObjects(ctx, env, repo, history, filepath.Join(out, tryHistoryName), "--revs", "--filter=blob:none"); err != nil {
		return tc, err
	}
	tree, err := gitBytes(ctx, env, repo, "ls-tree", "--full-tree", "-r", "-z", sha)
	if err != nil {
		return tc, err
	}
	var files strings.Builder
	for _, entry := range strings.Split(string(tree), "\x00") {
		// "<mode> blob <id>\t<path>"; a submodule's commit is not in the repository.
		if f := strings.Fields(entry); len(f) >= 3 && f[1] == "blob" {
			files.WriteString(f[2] + "\n")
		}
	}
	if err := packObjects(ctx, env, repo, files.String(), filepath.Join(out, tryFilesName)); err != nil {
		return tc, err
	}
	b, err := json.Marshal(tc)
	if err != nil {
		return tc, err
	}
	return tc, writeFileAtomic(filepath.Join(out, tryCommitName), b, 0o600)
}

// errTryTooLarge ends a pack over maxTryPack.
var errTryTooLarge = fmt.Errorf("the commit is over %d GiB packed: too large to try", maxTryPack>>30)

// cappedWriter fails once more than left bytes were written to w.
type cappedWriter struct {
	w    io.Writer
	left int64
}

func (c *cappedWriter) Write(b []byte) (int, error) {
	if c.left -= int64(len(b)); c.left < 0 {
		return 0, errTryTooLarge
	}
	return c.w.Write(b)
}

// packObjects writes a pack of the objects list names to file.
func packObjects(ctx context.Context, env []string, repo, list, file string, args ...string) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"pack-objects", "--stdout", "--quiet"}, args...)...)
	cmd.Dir, cmd.Env, cmd.Stdin = repo, env, strings.NewReader(list)
	out := &cappedWriter{w: f, left: maxTryPack}
	var errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &errb
	err = cmd.Run()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	switch {
	case out.left < 0:
		return errTryTooLarge
	case err != nil:
		return fmt.Errorf("packing the commit: %w: %s", err, Redact(lastLines(strings.TrimSpace(errb.String()), 5)))
	}
	return nil
}

// cloneTryCommit makes tmp what a clone of cloneURL would be with origin's base branch at the packed
// commit in the io directory.
func (c *Config) cloneTryCommit(ctx context.Context, env []string, cloneURL, tmp string) error {
	dir := filepath.Join(c.IO, TryCommitDir)
	b, err := os.ReadFile(filepath.Join(dir, tryCommitName))
	if err != nil {
		return err
	}
	var tc tryCommit
	if err := json.Unmarshal(b, &tc); err != nil || !shaRE.MatchString(tc.Commit) || !ValidBranch(tc.Base) {
		return errors.New("the host's " + tryCommitName + " is not a commit to try")
	}
	if _, err := git(ctx, env, c.Work, "init", "--quiet", "--", tmp); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"remote", "add", "origin", cloneURL},
		// As `git clone --filter=blob:none` leaves it: files of other commits may be missing.
		{"config", "core.repositoryFormatVersion", "1"},
		{"config", "extensions.partialClone", "origin"},
		{"config", "remote.origin.promisor", "true"},
		{"config", "remote.origin.partialCloneFilter", "blob:none"},
	} {
		if _, err := git(ctx, env, tmp, args...); err != nil {
			return err
		}
	}
	for _, name := range []string{tryHistoryName, tryFilesName} {
		if err := indexPack(ctx, env, tmp, filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	if _, err := git(ctx, env, tmp, "cat-file", "-e", tc.Commit+"^{commit}"); err != nil {
		return fmt.Errorf("the packed files are not commit %s: %w", short(tc.Commit), err)
	}
	for _, tag := range tc.Tags {
		if !tagRefRE.MatchString(tag.Ref) || !shaRE.MatchString(tag.ID) {
			return errors.New("the host's " + tryCommitName + " has a bad tag")
		}
		if _, err := git(ctx, env, tmp, "update-ref", tag.Ref, tag.ID); err != nil {
			return err
		}
	}
	if _, err := git(ctx, env, tmp, "update-ref", "refs/remotes/origin/"+tc.Base, tc.Commit); err != nil {
		return err
	}
	_, err = git(ctx, env, tmp, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/"+tc.Base)
	return err
}

func indexPack(ctx context.Context, env []string, repo, pack string) error {
	f, err := os.Open(pack)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	cmd := exec.CommandContext(ctx, "git", "index-pack", "--stdin", "--promisor=try")
	cmd.Dir, cmd.Env, cmd.Stdin = repo, env, f
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("unpacking the commit: %w: %s", err, Redact(lastLines(strings.TrimSpace(string(out)), 5)))
	}
	return nil
}

// mainTryCommit is `intelligence runner try-commit --sha COMMIT_ID --out ABSOLUTE_DIR`.
func mainTryCommit(ctx context.Context, c *Config, sha, out string) error {
	repo := c.checkoutDir()
	if repo == "" {
		return errors.New("this run has no repository")
	}
	_, err := writeTryCommit(ctx, c.gitEnv(), repo, landBranch(ctx, c, repo), sha, out)
	return err
}

// LandEnvironmentEnv carries to `runner land`, from the host, the fingerprint of the environment
// file that passed a try at the commit it lands ("" for none), or landAnyEnvironment.
const LandEnvironmentEnv = "INTELLIGENCE_LAND_ENVIRONMENT"

// landAnyEnvironment lets a land change the environment file untried: a revert of a failed deploy
// puts back a file that was there before.
const landAnyEnvironment = "any"

// untriedEnvironment is why landed, what commit sha is on base, may not land for its environment file:
// it changes the file, and is not the very commit that passed a try with it (tried is the passed
// file's fingerprint). A rebased commit is another one, whatever its file says: what the setup runs
// may have changed under it. "" when it may, as it may when it removes the file.
func untriedEnvironment(ctx context.Context, env []string, repo, base, landed, sha, tried string) (string, error) {
	if tried == landAnyEnvironment {
		return "", nil
	}
	env = asPushed(env)
	entry := func(commit string) (string, error) {
		return git(ctx, env, repo, "ls-tree", "--full-tree", commit, "--", EnvironmentFile)
	}
	was, err := entry(base)
	if err != nil {
		return "", err
	}
	is, err := entry(landed)
	if err != nil || is == "" || is == was {
		return "", err
	}
	const how = ": commit the file as it should land, run `intelligence environment try` until it passes, then land that commit"
	found, err := findEnvironment(ctx, env, repo, landed)
	switch {
	case err != nil && IsEnvironmentFailure(err.Error()):
		return err.Error() + how, nil
	case err != nil:
		return "", err
	case tried == "":
		return fmt.Sprintf("it changes %s, and no passing try of %s is recorded for this run%s", EnvironmentFile, short(sha), how), nil
	case landed != sha:
		return fmt.Sprintf("it changes %s, and the base branch moved: what would land is %s rebased on %s, a commit no try has passed. "+
			"Rebase on the latest base branch (git fetch origin, then git rebase), run `intelligence environment try` on the rebased commit, then land that",
			EnvironmentFile, short(sha), short(base)), nil
	case EnvironmentFingerprint(found.Source) != tried:
		return fmt.Sprintf("%s at %s is not the file that passed its try%s", EnvironmentFile, short(sha), how), nil
	}
	return "", nil
}
