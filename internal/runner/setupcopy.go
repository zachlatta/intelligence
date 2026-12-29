package runner

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Saved setups (README, Saved setups): what a repository's setup made, kept on the host so that a new run
// need not make it again. They are the store's second kind of copy (savedcopy.go). A copy is of one
// account, repository, run image, environment file and set of input files, and is two archives
// (setuparchive.go): what the setup left in the checkout, and in the home.
//
//   - The runner reads the environment file and its inputs from the clone, before anything of the
//     repository's runs, and leaves their checksums for the host (foundEnvironment). The host looks for the
//     copy while the runner checks out, and gives the run files of its own from it, only when GitHub took
//     the run's own login to the repository in this very start (giveSetup).
//   - At the setup phase the runner moves them into place and then runs the whole setup and check as
//     ever. If either fails it takes all of that away again and does both from nothing, with new
//     services: a copy can cost a start time and nothing else (runEnvironment).
//   - setupbuild.go makes the copies, in containers of their own.

const (
	// SetupCopyDir is where the host leaves a new container its saved setup, in WorkDir.
	SetupCopyDir = ".saved-setup"
	// EnvSetupCopyName is in IODir once SetupCopyDir has all of one: the runner looks for none without it.
	EnvSetupCopyName = "saved-setup"
	envSetupInputs   = "INTELLIGENCE_RUNNER_SETUP_INPUTS"
	setupInputsName  = "setup-inputs.json"

	setupCopyKind   = "setup"
	checkoutArchive = "checkout.tar"
	homeArchive     = "home.tar"

	noSavedSetup = "no saved setup yet for this file, run image and inputs"
	notANewRun   = "the run is not new"
)

// givenDirs are the directories in WorkDir where the host leaves a start copies of its own.
var givenDirs = []string{RepoCopyDir, SetupCopyDir}

// removeGiven removes what is left of them in the work directory work.
func removeGiven(work string) error {
	var errs []error
	for _, d := range givenDirs {
		errs = append(errs, removeTree(filepath.Join(work, d)))
	}
	return errors.Join(errs...)
}

// lockFiles are the inputs of a file that names none, where the top of the checkout has them.
var lockFiles = []string{"Cargo.lock", "Gemfile.lock", "Pipfile.lock", "bun.lock", "bun.lockb", "composer.lock", "deno.lock", "flake.lock", "go.sum",
	"go.work.sum", "gradle.lockfile", "mix.lock", "npm-shrinkwrap.json", "package-lock.json", "pdm.lock", "pnpm-lock.yaml", "poetry.lock", "pubspec.lock",
	"pylock.toml", "uv.lock", "yarn.lock"}

// setupInput is one input file and the SHA-256 of its content, "" for one that is not there.
type setupInput struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// foundEnvironment is what the runner leaves the host in EnvFoundName.
type foundEnvironment struct {
	PinnedEnvironment
	Inputs []setupInput `json:"inputs,omitempty"`
	// Setup is whether there is anything to set up, .agents/setup included.
	Setup bool `json:"setup,omitempty"`
}

// findSetup is findEnvironment with what a saved setup is known by.
func findSetup(ctx context.Context, env []string, repo, commit string) (foundEnvironment, error) {
	var found foundEnvironment
	var err error
	if found.PinnedEnvironment, err = findEnvironment(ctx, env, repo, commit); err != nil || !found.Found {
		return found, err
	}
	e, err := found.Environment()
	if err != nil || e == nil {
		return found, nil // the host says what is wrong with it
	}
	env = withEnv(env, "GIT_LITERAL_PATHSPECS=1")
	if e.Setup != nil {
		found.Setup = len(e.Setup.Run) > 0
	} else {
		entry, err := git(ctx, env, repo, "ls-tree", "--full-tree", commit, "--", AgentsSetup)
		if err != nil {
			return found, err
		}
		found.Setup = strings.HasPrefix(entry, "100755 ")
	}
	found.Inputs, err = setupInputs(ctx, env, repo, commit, e.Inputs)
	return found, err
}

func setupInputs(ctx context.Context, env []string, repo, commit string, inputs []string) ([]setupInput, error) {
	var out []setupInput
	names, given := slices.Clone(inputs), len(inputs) > 0
	if !given {
		names = lockFiles
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		sum, err := inputSum(ctx, env, repo, commit, name)
		if err != nil {
			return nil, err
		}
		if given || sum != "" {
			out = append(out, setupInput{Path: name, SHA256: sum})
		}
	}
	return out, nil
}

// A new clone after a placement refusal uses the original pin and the inputs of
// the commit actually checked out. No second pin or resource booking is needed.
func (m *Manager) givePinnedSetup(ctx context.Context, r *run) {
	b, err := readIO(r, setupInputsName)
	var inputs []setupInput
	if err == nil && json.Unmarshal([]byte(b), &inputs) == nil && r.st.Environment != nil {
		m.giveSetup(ctx, r, foundEnvironment{PinnedEnvironment: *r.st.Environment, Setup: true, Inputs: inputs})
	}
}

// inputSum is the SHA-256 of the file name at commit, "" when there is none. A directory's is that of its
// listing, which has each file's name, mode and object id; a link's and a submodule's are of its entry.
func inputSum(ctx context.Context, env []string, repo, commit, name string) (string, error) {
	entry, err := git(ctx, env, repo, "ls-tree", "--full-tree", commit, "--", name)
	if err != nil || entry == "" {
		return "", err
	}
	meta := strings.Fields(entry)
	if len(meta) < 3 {
		return "", errors.New("git ls-tree answered with no entry")
	}
	of := []byte(entry)
	switch {
	case meta[1] == "tree":
		of, err = gitBytes(ctx, env, repo, "ls-tree", "--full-tree", "-r", "-z", commit, "--", name)
	case strings.HasPrefix(meta[0], "100"):
		of, err = gitBytes(ctx, env, repo, "cat-file", "blob", meta[2])
	}
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(of)
	return hex.EncodeToString(sum[:]), nil
}

// setupCopyID is the saved setup of repo, itself a repository's copy, for the run image image and what was
// found: any change of one of them is another copy.
func setupCopyID(repo copyID, image string, found foundEnvironment) copyID {
	_, digest, _ := strings.Cut(image, "@")
	b, _ := json.Marshal(struct {
		Image, Environment string
		Inputs             []setupInput
	}{digest, EnvironmentFingerprint(found.Source), found.Inputs})
	sum := sha256.Sum256(b)
	return copyID{Kind: setupCopyKind, Account: repo.Account, Name: repo.Name + "@" + hex.EncodeToString(sum[:])}
}

// ofRepo reports a saved setup of the repository repo.
func (id copyID) ofRepo(repo copyID) bool {
	return id.Kind == setupCopyKind && id.Account == repo.Account && strings.HasPrefix(id.Name, repo.Name+"@")
}

// startSetup is a start's part in the saved setups: nil for one that has none (a run with no environment
// or nothing to set up, a host with them off).
type startSetup struct {
	id     copyID
	cancel context.CancelFunc
	done   chan struct{} // closed once the host has given what it gives; nil when it never looked

	// Written before done closes.
	copy savedCopyRecord
	why  string // why the run got none, "" when it did

	// again is why the start went on from nothing after it got one, "" when it did not.
	again string
	begun bool // its first phase came: a services phase after that is the start going again
}

// giveSetup looks for the saved setup of what the runner found and copies it into the run's work
// directory, beside the start. It never fails one.
func (m *Manager) giveSetup(ctx context.Context, r *run, found foundEnvironment) {
	if m.saved == nil || !m.cfg.SavedSetups || !found.Found || !found.Setup {
		return
	}
	s := &startSetup{why: notConfirmed}
	r.setup = s
	if r.copy == nil || r.copy.login == "" {
		return // GitHub did not take the run's login: it hears nothing of what is here
	}
	s.id = setupCopyID(r.copy.id, r.st.Image, found)
	ctx, s.cancel = context.WithTimeout(ctx, giveCopyTimeout)
	s.done = make(chan struct{})
	dst := filepath.Join(r.dir, "work", SetupCopyDir)
	go func() {
		defer close(s.done)
		_, name, err := CloneURL(r.st.Repo)
		var rec savedCopyRecord
		if err == nil {
			rec, err = m.saved.giveAs(ctx, s.id, dst, func(ctx context.Context, src, dst string, want File) error {
				return unpackChecked(ctx, src, dst, name, want, m.saved.entries)
			})
		}
		switch {
		case errors.Is(err, errNoSavedCopy):
			s.why = noSavedSetup
		case err != nil:
			s.why = copyRefusal(err)
		default:
			s.copy, s.why = rec, ""
		}
	}()
}

// unpackChecked unpacks the store's archive src, which must be want, into the new directory dst, of a run whose
// checkout is name. The start hears of it only when all of it was as it was saved.
func unpackChecked(ctx context.Context, src, dst, name string, want File, most int) error {
	at := WorkDir + "/home"
	if filepath.Base(src) == checkoutArchive {
		at = WorkDir + "/" + name
	}
	in, err := openSaved(src, want)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	sum := sha256.New()
	all := io.TeeReader(in, sum)
	err = unpackTree(ctx, bufio.NewReaderSize(all, archiveBuffer), dst, at, setupRoots(WorkDir, name), most)
	if err == nil {
		_, err = io.Copy(io.Discard, all) // the archive's padding
	}
	if errors.Is(err, errBadArchive) || (err == nil && hex.EncodeToString(sum.Sum(nil)) != want.SHA256) {
		return fmt.Errorf("%w: %s is not what was saved (%v)", errSavedCopyDamaged, filepath.Base(src), err)
	}
	return err
}

// wait waits until the host has given what it gives.
func (s *startSetup) wait() {
	if s != nil && s.done != nil {
		<-s.done
	}
}

// stop ends the giving, for a start that is over.
func (s *startSetup) stop() {
	if s != nil && s.cancel != nil {
		s.cancel()
		s.wait()
	}
}

func (s *startSetup) given() bool { return s != nil && s.done != nil && s.why == "" }

// detail is what a start's setup phase says of it, for people and SQL alike (README, Saved setups).
func (s *startSetup) detail() string {
	s.wait()
	switch {
	case s == nil:
		return ""
	case s.again != "":
		return "setup from nothing: the saved setup did not serve: " + s.again
	case s.given():
		return fmt.Sprintf("setup from the saved copy: %d MB, made at %s from %s", s.copy.bytes()>>20,
			s.copy.FilledAt.UTC().Format(time.RFC3339), short(s.copy.Commit))
	}
	return "setup from nothing: " + s.why
}

// setupAgain readies a start whose saved setup did not serve for another go from nothing: its services,
// which the first go may have written to, go. It reports whether this services phase is that.
func (m *Manager) setupAgain(ctx context.Context, r *run, why string) (bool, error) {
	s := r.setup
	if s == nil || !s.begun || s.again != "" || !s.given() {
		return false, nil
	}
	s.again = cmp.Or(exitTail(redactOutput(why), 2, 300), "no reason given")
	if err := m.noteStep(r, func(st *startRecord) { st.Again = s.again }); err != nil {
		return false, err
	}
	m.cfg.Logf("runner: run %s: its saved setup did not serve, setting up from nothing: %s", r.st.RunID, s.again)
	return true, m.removeServices(ctx, r.st.RunID, r.st.Generation)
}

// The runner's side.

// errSetupCopy is a saved setup whose files could not be moved into place.
var errSetupCopy = errors.New("putting the saved setup in place")

// runEnvironment readies e in st's checkout, from the saved setup if the host gave one. When that does not
// end in a passed check, everything it brought and the setup made of it goes, and e is readied from
// nothing: only that decides whether the environment works. Not after errNotConfined, though: something of the
// first go may still run in this container, and would run on beside the run's logins.
func (c *Config) runEnvironment(ctx context.Context, st *Status, e *Environment) error {
	defer func() { _ = removeTree(filepath.Join(c.Work, SetupCopyDir)) }()
	err := c.readyOnce(ctx, st, e)
	if err == nil || !c.setupCopied || ctx.Err() != nil || errors.Is(err, errNotConfined) || !(errors.Is(err, errSetupCopy) || IsEnvironmentFailure(err.Error())) {
		return err
	}
	c.logf("the saved setup did not serve, setting up from nothing: %v", err)
	st.SetupAgain = Redact(err.Error())
	if err := c.clearSetup(ctx, st); err != nil {
		return fmt.Errorf("clearing away the saved setup: %w", err)
	}
	for _, p := range []string{PhaseServices, PhaseSetup, PhaseCheck} {
		if err := os.Remove(filepath.Join(c.IO, envGoName(p))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := c.envPhase(ctx, st, PhaseServices); err != nil {
		return err
	}
	return c.readyOnce(ctx, st, e)
}

// useSetupCopy moves the saved setup the host left into place, if it left one.
func (c *Config) useSetupCopy(st *Status) error {
	if st.SetupAgain != "" || !exists(filepath.Join(c.IO, EnvSetupCopyName)) {
		return nil
	}
	c.setupCopied = true
	from := filepath.Join(c.Work, SetupCopyDir)
	// The same directory tree, so renames: the files are the run's own already.
	if err := errors.Join(moveTree(filepath.Join(from, checkoutArchive), st.Repo), moveTree(filepath.Join(from, homeArchive), c.home())); err != nil {
		return fmt.Errorf("%w: %w", errSetupCopy, err)
	}
	return nil
}

// clearSetup makes the checkout and the home of a new run what they were before its setup.
func (c *Config) clearSetup(ctx context.Context, st *Status) error {
	if err := removeRunDir(c.home()); err != nil {
		return err
	}
	if err := os.MkdirAll(c.home(), 0o700); err != nil {
		return err
	}
	if err := errors.Join(c.configureGit(ctx), c.writeStartup()); err != nil {
		return err
	}
	clean, err := os.MkdirTemp("", "clean-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(clean) }()
	env, err := c.cleanGitEnv(clean)
	if err != nil {
		return err
	}
	// Not git clean: it leaves what is in a read-only directory, as a Go module cache has them.
	quiet := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}
	made, err := confinedGit(ctx, env, st.Repo, append(slices.Clone(quiet), "ls-files", "--others", "--directory", "-z")...)
	if err != nil {
		return err
	}
	for name := range strings.SplitSeq(string(made), "\x00") {
		if name == "" {
			continue
		}
		p := filepath.Join(st.Repo, name)
		if strings.HasSuffix(name, "/") {
			err = removeRunDir(p)
		} else {
			err = os.Remove(p)
		}
		if err != nil {
			return err
		}
	}
	_, err = confinedGit(ctx, env, st.Repo, append(quiet, "reset", "--hard", "--quiet", st.Head)...)
	return err
}

// clearLimit is for one Git command of clearSetup.
const clearLimit = 10 * time.Minute

// confinedGit runs git in dir, a checkout whose configuration a setup could write, and returns its output. What that
// has Git run (a filter, say) is the setup's doing, so it is held as the setup is (confine): nothing of it is
// left once this returns, and it is an error if that cannot be made sure of.
func confinedGit(ctx context.Context, env []string, dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, clearLimit)
	defer cancel()
	words := []string{"exec", "git"}
	for _, a := range args {
		words = append(words, "'"+strings.ReplaceAll(a, "'", `'\''`)+"'")
	}
	var out bytes.Buffer
	errb := &tailBuffer{max: maxGateOutput}
	cmd := confined(ctx, env, dir, strings.Join(words, " "))
	cmd.Stdout, cmd.Stderr = &out, errb
	if err := runConfined(cmd); err != nil {
		return nil, fmt.Errorf("git in the setup's checkout: %w: %s", err, redactOutput(outputTail(errb.String())))
	}
	return out.Bytes(), nil
}
