package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Saved copies of repositories (savedcopy.go): a start gets its repository's data from this host and
// only what is new from GitHub.
//
//   - Before the container exists, the host asks for the run's own login to the repository, as the run
//     would, and has GitHub answer it. Only then does it look for a copy, and puts the copy's files,
//     and nothing else, into the run's work directory (giveCopy). A refused run is told what one is
//     told whose repository has no copy.
//   - The runner makes its own repository around those files and fetches the rest with the run's login
//     (copiedCheckout), so the run starts at the commit GitHub has. If anything is wrong with them it
//     downloads as it always has.
//   - Once the run is ready the host brings the copy up to date from GitHub, on the default branch, with
//     the same login (refreshCopy), in a scratch repository of its own: the copy is only Git's pack
//     files, so it has no settings, hooks, remote or login.

const (
	// RepoCopyDir is where the host leaves a new container the saved copy of its repository, in WorkDir.
	RepoCopyDir = ".saved-copy"
	// EnvSavedCopy is the commit the copy in RepoCopyDir has; the runner looks for none without it.
	EnvSavedCopy = "INTELLIGENCE_RUNNER_SAVED_COPY"

	repoCopyKind = "repository"
	// Longer than either takes on a slow day, and short beside a download of a repository worth it.
	loginCheckTimeout = 20 * time.Second
	giveCopyTimeout   = 3 * time.Minute
	fillCopyTimeout   = 30 * time.Minute
	// A copy of this many files (about 30 refreshes) is made anew rather than added to: one download
	// for a repository without what the default branch no longer has.
	maxRepoCopyFiles = 240
	// useCopyTimeout bounds a start's try with the copy, before it downloads instead.
	useCopyTimeout = 10 * time.Minute
	// noLazyFetch has git fail on an object it lacks: with a copy that is not what it says, it would
	// fetch the repository one object at a time.
	noLazyFetch = "GIT_NO_LAZY_FETCH=1"
)

var githubRepoRE = regexp.MustCompile(`^/([a-z0-9][a-z0-9-]{0,38})/([a-z0-9._-]{1,100}?)(?:\.git)?/?$`)

// repoCopyID is the copy of repo for account: ok false for one that is not on GitHub, or an account the
// server did not name.
func repoCopyID(account int64, repo string) (copyID, bool) {
	u, err := url.Parse(strings.ToLower(repo))
	if err != nil || account <= 0 || u.Scheme != "https" || u.Host != "github.com" || u.User != nil {
		return copyID{}, false
	}
	m := githubRepoRE.FindStringSubmatch(u.Path)
	if m == nil || strings.HasPrefix(m[2], ".") {
		return copyID{}, false
	}
	return copyID{Kind: repoCopyKind, Account: account, Name: "github.com/" + m[1] + "/" + m[2]}, true
}

// startCopy is a start's part in the saved copies: nil for one that has none (a bot's, a run with no
// repository or with its checkout still here, a host with them off).
type startCopy struct {
	// ctx bounds background work that uses this run's credentials. Detaching
	// or removing the run cancels it, including any Git subprocesses.
	ctx    context.Context
	cancel context.CancelFunc
	id     copyID
	login  string // the run's own, once GitHub has taken it
	tip    originTip
	commit string        // the copy's, "" when the container got none
	why    string        // why it got none
	took   time.Duration // on the host
}

func (c *startCopy) stop() {
	if c != nil && c.cancel != nil {
		c.cancel()
	}
}

// originTip is a repository's default branch and its commit.
type originTip struct{ Branch, Commit string }

// notConfirmed is all a start says when GitHub did not take the run's login, whatever is on the host.
const notConfirmed = "no saved copy to use"

// giveCopy puts the saved copy of the run's repository into its work directory, for the runner, if there
// is one and GitHub takes the run's own login to the repository now. It never fails a start.
func (m *Manager) giveCopy(ctx context.Context, r *run, account int64, work string) *startCopy {
	dst := filepath.Join(work, RepoCopyDir)
	// No container of the run is left to put anything there after this.
	cleared := os.RemoveAll(dst)
	if m.saved == nil {
		return nil
	}
	began := time.Now()
	c := &startCopy{why: notConfirmed}
	defer func() { c.took = time.Since(began) }()
	id, ok := repoCopyID(account, r.st.Repo)
	if !ok || cleared != nil {
		return c
	}
	c.id = id
	cctx, cancel := context.WithTimeout(ctx, loginCheckTimeout)
	login, tip, err := m.runLogin(cctx, r, id)
	cancel()
	if err != nil {
		m.cfg.Logf("runner: run %s: its login to %s: %v", r.st.RunID, id.Name, err)
		return c
	}
	c.ctx, c.cancel = context.WithCancel(m.bg)
	c.login, c.tip = login, tip
	gctx, cancel := context.WithTimeout(ctx, giveCopyTimeout)
	defer cancel()
	rec, err := m.saved.give(gctx, id, dst)
	if err != nil {
		c.why = copyRefusal(err)
		return c
	}
	c.commit, c.why = rec.Commit, ""
	return c
}

// copyRefusal is why a start got no copy, in words that say nothing of the host's files.
func copyRefusal(err error) string {
	for _, known := range []error{errNoSavedCopy, errSavedCopyDamaged, errSavedCopyTooBig, errSavedCopyUnmade} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "the saved copy could not be read"
}

// runLogin gets the run's own login to id's repository, as its git-credential does, and has GitHub
// answer it, with the default branch's tip.
func (m *Manager) runLogin(ctx context.Context, r *run, id copyID) (string, originTip, error) {
	var t struct {
		Token string `json:"token"`
	}
	host, path, _ := strings.Cut(id.Name, "/")
	if err := m.api.postSetup(ctx, r, "/api/v2/run-credentials/git-credential",
		map[string]string{"container_id": r.st.Container, "host": host, "path": path}, &t); err != nil {
		return "", originTip{}, err
	}
	if t.Token == "" || strings.ContainsAny(t.Token, "\r\n\x00") {
		return "", originTip{}, errors.New("the server gave no login")
	}
	dir, err := os.MkdirTemp("", "saved-copy-*")
	if err != nil {
		return "", originTip{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	g := hostGit{dir: dir, home: dir, login: t.Token, config: m.cfg.gitConfig}
	out, err := g.run(ctx, "", "ls-remote", "--symref", "--", id.url(), "HEAD")
	if err != nil {
		return "", originTip{}, err
	}
	tip, err := parseTip(out)
	return t.Token, tip, err
}

func (id copyID) url() string { return "https://" + id.Name + ".git" }

// parseTip reads `git ls-remote --symref <url> HEAD`.
func parseTip(out string) (originTip, error) {
	var t originTip
	for line := range strings.SplitSeq(out, "\n") {
		v, name, _ := strings.Cut(line, "\t")
		if name != "HEAD" {
			continue
		}
		if ref, ok := strings.CutPrefix(v, "ref: refs/heads/"); ok {
			t.Branch = ref
		} else {
			t.Commit = v
		}
	}
	if !ValidBranch(t.Branch) || !shaRE.MatchString(t.Commit) {
		return originTip{}, errors.New("origin has no default branch with a usable name")
	}
	return t, nil
}

// hostGit runs git for the store in dir: with no configuration but what is given here, no hooks, no
// prompt, no redirect, and the login only in the environment of the process that sends it.
type hostGit struct {
	dir    string
	home   string // an empty directory of the host's own
	login  string
	config [][2]string
	lock   *os.File // stays locked until every process git started is gone
}

func (g hostGit) run(ctx context.Context, stdin string, args ...string) (string, error) {
	out, said, err := g.output(ctx, stdin, args...)
	if err != nil {
		if g.login != "" {
			said = strings.ReplaceAll(said, g.login, "…")
		}
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args[:min(1, len(args))], ""), err, exitTail(Redact(said), 4, 500))
	}
	return strings.TrimSpace(out), nil
}

// output is run with all that git wrote, also on failure: its answer, and what it said beside it.
func (g hostGit) output(ctx context.Context, stdin string, args ...string) (out, said string, err error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env, cmd.Stdin = g.dir, g.env(), strings.NewReader(stdin)
	var outb, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outb, &errb
	if g.lock != nil {
		cmd.ExtraFiles = []*os.File{g.lock}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if err = cmd.Run(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
	}
	return outb.String(), errb.String(), err
}

func (g hostGit) env() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "SSH_ASKPASS") {
			env = append(env, kv)
		}
	}
	config := append([][2]string{
		{"core.hooksPath", os.DevNull}, {"core.askPass", ""}, {"credential.helper", ""}, {"http.followRedirects", "false"},
		{"gc.auto", "0"}, {"maintenance.auto", "false"}, {"init.defaultBranch", "main"}, {"init.templateDir", ""},
		{"fetch.unpackLimit", "1"}, {"transfer.unpackLimit", "1"}, // packs, never loose objects
	}, g.config...)
	if g.login != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + g.login))
		// Sent with the first request, not after a refusal: GitHub judges it for a public repository too.
		config = append(config, [2]string{"http.extraHeader", "Authorization: Basic " + basic})
	}
	set := []string{"HOME=" + g.home, "XDG_CONFIG_HOME=" + g.home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CEILING_DIRECTORIES=" + filepath.Dir(g.dir), // no repository above dir is this one
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", noLazyFetch, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(config))}
	for i, kv := range config {
		set = append(set, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return withEnv(env, set...)
}

// refreshCopyLater brings c's copy up to date once the run is ready, beside it, and then has the setup saved
// if the run found none (saveSetup).
// A copy that did not serve the start, though its files are as they were saved, is made anew.
func (m *Manager) refreshCopyLater(r *run, c *startCopy, done *Checkout) {
	if m.saved == nil || c == nil || c.login == "" {
		return
	}
	m.background(func(_ context.Context) {
		ctx, cancel := context.WithTimeout(c.ctx, fillCopyTimeout)
		defer cancel()
		began := time.Now()
		unfit := ""
		if c.commit != "" && done != nil && !done.Copied {
			unfit = c.commit
		}
		err := m.saved.refreshRepo(ctx, c.id, c.login, c.tip, unfit, m.cfg.gitConfig)
		c.login = "" // no retry may keep the login from this start
		if err != nil {
			if errors.Is(err, errDiskLow) && r.setup != nil && r.setup.done != nil && !r.setup.given() {
				m.deferSetupForDisk(c.ctx, r)
			}
			m.cfg.Logf("runner: run %s: refreshing the saved copy of %s: %v", r.st.RunID, c.id.Name, err)
			return
		}
		m.cfg.Logf("runner: the saved copy of %s is at %s (%.1fs)", c.id.Name, short(c.tip.Commit), time.Since(began).Seconds())
		cancel()
		m.saveSetup(c.ctx, r)
	})
}

// refreshRepo makes id's copy hold the default branch as GitHub has it, tip or newer. It adds nothing to a
// copy at the commit unfit ("" for none).
func (s *savedCopies) refreshRepo(ctx context.Context, id copyID, login string, tip originTip, unfit string, config [][2]string) error {
	fill, err := s.lockFill(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = fill.Close() }()
	if err := s.prune(ctx, id.key()); err != nil {
		s.logf("runner: cleaning up the saved copies: %v", err)
	}
	if _, _, floor, free, err := s.limits(); err != nil {
		return err
	} else if free < floor {
		return errDiskLow
	}
	c, err := s.fresh(id)
	switch {
	case err == nil && c.TooBig:
		return nil
	case err == nil && c.Commit == unfit:
	case err == nil && c.Branch == tip.Branch && c.Commit == tip.Commit:
		// Another start's refresh was first, or nothing is new.
		c.RefreshedAt = s.now().UTC()
		return s.save(s.path(id), c)
	case err == nil && c.Branch == tip.Branch && len(c.Files) <= maxRepoCopyFiles:
		done, err := s.addToRepo(ctx, fill, c, login, config)
		if done || ctx.Err() != nil {
			return errors.Join(err, s.prune(ctx, id.key()))
		}
		s.logf("runner: making the saved copy of %s anew: %v", id.Name, err)
	}
	return errors.Join(s.newRepo(ctx, fill, id, login, tip.Branch, config), s.prune(ctx, id.key()))
}

// addToRepo adds to the copy c what its branch has gained. done false means the copy has to be made
// anew, and err why; it is as it was until then.
func (s *savedCopies) addToRepo(ctx context.Context, fill *os.File, c savedCopyRecord, login string, config [][2]string) (done bool, err error) {
	if err := s.dropUnlisted(c); err != nil {
		return false, err
	}
	dir := s.path(c.copyID)
	commit, err := s.fetchRepo(ctx, fill, filepath.Join(dir, savedCopyData), c.copyID, login, c.Branch, c.Commit, config)
	if errors.Is(err, errSavedCopyTooBig) || errors.Is(err, errDiskLow) || errors.Is(err, errDiskUnread) {
		return true, errors.Join(err, s.dropUnlisted(c)) // the copy stays as it was
	}
	if err != nil {
		return false, err
	}
	files, err := s.list(dir, c.Files)
	if err != nil {
		return false, err
	}
	c.Commit, c.Files, c.RefreshedAt = commit, files, s.now().UTC()
	return true, s.save(dir, c)
}

// newRepo makes id's copy from nothing and puts it in the place of the one there is.
func (s *savedCopies) newRepo(ctx context.Context, fill *os.File, id copyID, login, branch string, config [][2]string) error {
	dir, err := s.newDir()
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	data := filepath.Join(dir, savedCopyData)
	if err := os.Mkdir(data, 0o700); err != nil {
		return err
	}
	now := s.now().UTC()
	c := savedCopyRecord{copyID: id, Branch: branch, FilledAt: now, RefreshedAt: now}
	c.Commit, err = s.fetchRepo(ctx, fill, data, id, login, branch, "", config)
	if errors.Is(err, errSavedCopyTooBig) {
		s.logf("runner: %s is %v, and is downloaded each time", id.Name, err)
		if err := os.RemoveAll(data); err != nil {
			return err
		}
		c.TooBig = true
	} else if err != nil {
		return err
	} else if c.Files, err = s.list(dir, nil); err != nil {
		return err
	}
	if err := s.save(dir, c); err != nil {
		return err
	}
	return s.place(ctx, id, dir)
}

// fetchRepo fetches branch from GitHub into packs, a directory of pack files that has the branch at the
// commit have ("" for an empty one): every commit and tree, as a run's own clone has them
// (--filter=blob:none), and the files of the newest. It works in a scratch repository, which is all of
// Git's settings and refs there is. It returns the newest commit; have not being in its history is an
// error, for the copy would keep what was taken out of the branch.
func (s *savedCopies) fetchRepo(ctx context.Context, fill *os.File, packs string, id copyID, login, branch, have string, config [][2]string) (string, error) {
	scratch, err := s.newDir()
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	ctx, stop := s.watchSpace(ctx, packs)
	defer stop()
	repo := filepath.Join(scratch, "repo.git")
	g := hostGit{dir: scratch, home: scratch, login: login, config: config, lock: fill}
	if _, err := g.run(ctx, "", "init", "--quiet", "--bare", repo); err != nil {
		return "", err
	}
	// Git writes its packs where the copy has them.
	pack := filepath.Join(repo, "objects", "pack")
	if err := os.RemoveAll(pack); err != nil {
		return "", err
	}
	if err := os.Symlink(packs, pack); err != nil {
		return "", err
	}
	g.dir = repo
	for _, kv := range promisorConfig(id.url()) {
		if _, err := g.run(ctx, "", "config", kv[0], kv[1]); err != nil {
			return "", err
		}
	}
	ref := "refs/heads/" + branch
	if have != "" {
		if _, err := g.run(ctx, "", "update-ref", ref, have); err != nil {
			return "", err
		}
	}
	fetch := []string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", "--filter=blob:none"}
	if _, err := g.run(ctx, "", append(fetch, "origin", "+"+ref+":"+ref)...); err != nil {
		return "", err
	}
	commit, err := g.run(ctx, "", "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	if have != "" {
		if _, err := g.run(ctx, "", "merge-base", "--is-ancestor", have, commit); err != nil {
			return "", fmt.Errorf("%s no longer has the commit the copy was at: %w", branch, err)
		}
	}
	objects, err := g.run(ctx, "", "rev-list", "--objects", "--missing=print", commit+"^{tree}")
	if err != nil {
		return "", err
	}
	var missing strings.Builder
	for line := range strings.SplitSeq(objects, "\n") {
		if oid, ok := strings.CutPrefix(line, "?"); ok {
			missing.WriteString(oid + "\n")
		}
	}
	if missing.Len() > 0 {
		// What a checkout does for the files it lacks.
		if _, err := g.run(ctx, missing.String(), append(append([]string{"-c", "fetch.negotiationAlgorithm=noop"}, fetch...), "--stdin", "origin")...); err != nil {
			return "", err
		}
	}
	if err := s.space(packs); err != nil {
		return "", err
	}
	return commit, nil
}

// promisorConfig is what `git clone --filter=blob:none <url>` writes of its origin.
func promisorConfig(url string) [][2]string {
	return [][2]string{{"core.repositoryformatversion", "1"}, {"remote.origin.url", url},
		{"remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"},
		{"remote.origin.promisor", "true"}, {"remote.origin.partialclonefilter", "blob:none"}}
}

// watchSpace ends the context it returns when what is being fetched into dir takes too much, or the
// disk becomes low.
func (s *savedCopies) watchSpace(ctx context.Context, dir string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := s.space(dir); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	return ctx, func() { cancel(nil) }
}

func (s *savedCopies) space(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var sum int64
	for _, e := range entries {
		if fi, err := e.Info(); err == nil {
			sum += fi.Size()
		}
	}
	one, _, floor, free, err := s.limits()
	switch {
	case err != nil:
		return err
	case sum > one:
		return errSavedCopyTooBig
	case free < floor:
		return errDiskLow
	}
	return nil
}

// The runner's side.

// Checkout is how a new checkout was made, in the runner's Status.
type Checkout struct {
	Copied  bool    `json:"copied"` // from the host's saved copy
	Seconds float64 `json:"seconds"`
	// Fallback is why a copy the host gave was not used.
	Fallback string `json:"fallback,omitempty"`
}

// checkoutDetail is what a start's phases say of its checkout, for people and SQL alike (README, Saved
// copies of repositories): the source, the seconds it took with the host's part, and why it was
// downloaded.
func (c *startCopy) checkoutDetail(done *Checkout) string {
	if c == nil || done == nil {
		return ""
	}
	s := fmt.Sprintf(" in %.1f s", c.took.Seconds()+done.Seconds)
	if done.Copied {
		return "checkout from the saved copy" + s
	}
	why := c.why
	if c.commit != "" {
		why = "the saved copy did not serve"
		if done.Fallback != "" {
			why += ": " + exitTail(Redact(done.Fallback), 2, 300)
		}
	}
	return "checkout downloaded" + s + ": " + why
}

// cloningDetail is what the start says as it begins.
func (c *startCopy) cloningDetail() string {
	switch {
	case c == nil:
		return ""
	case c.commit != "":
		return "from the saved copy"
	}
	return "downloading: " + c.why
}

// copiedCheckout makes repo what `git clone --filter=blob:none --no-checkout` would have made it, from the
// files in the copy's directory and a fetch of what they lack. env is cleanGitEnv's.
func (c *Config) copiedCheckout(ctx context.Context, env []string, cloneURL, repo string) error {
	env = withEnv(env, noLazyFetch)
	if _, err := git(ctx, env, c.Work, "init", "--quiet", "--", repo); err != nil {
		return err
	}
	from := filepath.Join(c.Work, RepoCopyDir)
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, e := range entries {
		// The same directory tree, so a rename: the files are the run's own already.
		if err := os.Rename(filepath.Join(from, e.Name()), filepath.Join(repo, ".git", "objects", "pack", e.Name())); err != nil {
			return err
		}
	}
	const saved = "refs/intelligence/saved-copy" // what the fetch says it has; gone after it
	steps := [][]string{}
	for _, kv := range promisorConfig(cloneURL) {
		steps = append(steps, []string{"config", kv[0], kv[1]})
	}
	steps = append(steps, []string{"update-ref", saved, c.SavedCopy},
		[]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "fetch", "--quiet", "--tags", "--no-write-fetch-head", "--recurse-submodules=no", "origin"},
		[]string{"update-ref", "-d", saved})
	for _, args := range steps {
		if _, err := git(ctx, env, repo, args...); err != nil {
			return err
		}
	}
	const originHead = "refs/remotes/origin/HEAD"
	if _, err := git(ctx, env, repo, "rev-parse", "--verify", "--quiet", originHead); err != nil {
		// Git before 2.48 does not learn it from a fetch.
		if _, err := git(ctx, env, repo, "remote", "set-head", "origin", "--auto"); err != nil {
			return err
		}
	}
	ref, err := git(ctx, env, repo, "symbolic-ref", "--short", originHead)
	if err != nil {
		return err
	}
	branch := strings.TrimPrefix(ref, "origin/")
	for _, args := range [][]string{
		{"symbolic-ref", "HEAD", "refs/heads/" + branch},
		{"update-ref", "refs/heads/" + branch, "refs/remotes/origin/" + branch},
		{"config", "branch." + branch + ".remote", "origin"},
		{"config", "branch." + branch + ".merge", "refs/heads/" + branch},
	} {
		if _, err := git(ctx, env, repo, args...); err != nil {
			return err
		}
	}
	return nil
}
