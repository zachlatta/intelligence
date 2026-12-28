package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Making a saved setup (setupcopy.go). Once a run that found none is ready, the host makes one beside it:
//
//   - From the repository's saved copy (repocopy.go), which the host itself fetched from GitHub, at the
//     default branch's commit. Nothing is taken from a run's container, checkout or branch.
//   - In a try's container (environment_try.go, makeTry): empty, isolated for its whole life, with no
//     login, secret, PDW, agent socket or run credential, and a gateway token of its own that opens
//     tunnels and nothing else.
//   - Between the setup and the check, when no process of the setup's is left, the host packs what it made
//     and looks for that token in it. The store gets the archives only once the check has passed.
//
// The server books its memory and ends it as soon as a run needs that (stop), and there is one at a time
// on a host. It is not part of the run that caused it: its directory (setupBuildDirName) and its record
// are the host's own, and the next host client removes what one that stopped left (resumeSetupBuild).

const (
	setupBuildDirName  = "setup-build" // in the state directory; the try's own directory is in it
	setupBuildLockName = "build.lock"
	setupBuildBranch   = "intelligence-setup" // the checkout's branch, as a run has one of its own
	// setupBuildShares is the container's CPU weight, a sixteenth of a run's.
	setupBuildShares = 64
	setupBuildEnd    = 3 * time.Minute // for removing one and saying how it ended
)

// How the making of one ended, as the server records it.
const (
	SetupSaved       = "saved"
	SetupFailed      = "failed"      // the setup or check failed, or what it made cannot be kept
	SetupError       = "error"       // Intelligence could not make it
	SetupInterrupted = "interrupted" // the host client stopped
	SetupYielded     = "yielded"     // a run needed the room
)

var errSetupYield = errors.New("a run needs the room")

func (m *Manager) setupBuildDir() string { return filepath.Join(m.cfg.StateDir, setupBuildDirName) }

// lockSetupBuild is the host's one place to make a saved setup, nil when it is taken, by a host client that
// is being replaced too.
func (m *Manager) lockSetupBuild() (*os.File, error) {
	if err := os.MkdirAll(m.setupBuildDir(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(m.setupBuildDir(), setupBuildLockName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return f, nil
	}
	_ = f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, nil
	}
	return nil, err
}

// resumeSetupBuild removes what a host client that stopped left of one, and tells the server.
func (m *Manager) resumeSetupBuild(ctx context.Context) {
	if !exists(m.setupBuildDir()) {
		return
	}
	m.endSetupBuild(ctx)
	if m.setupBuildLeft() {
		m.background(m.retrySetupBuild)
	}
}

func (m *Manager) setupBuildLeft() bool { return exists(filepath.Join(m.setupBuildDir(), tryDirName)) }

func (m *Manager) endSetupBuild(ctx context.Context) {
	lock, err := m.lockSetupBuild()
	if err != nil || lock == nil {
		return
	}
	defer func() { _ = lock.Close() }()
	id := readTryRecord(m.setupBuildDir()).ID
	if err := m.clearSetupBuild(ctx); err != nil {
		m.cfg.Logf("runner: %v", err)
		return
	}
	if id != "" {
		if err := m.api.finishSetupBuild(ctx, id, setupOutcome{Result: SetupInterrupted, Error: "the host client restarted", Removed: true}); err != nil {
			m.cfg.Logf("runner: recording the end of a saved setup's making: %v", err)
		}
	}
}

// retrySetupBuild tries again, each heartbeat until ctx ends, to remove what is left of one. While another has
// the lock that is not left, and is its to remove.
func (m *Manager) retrySetupBuild(ctx context.Context) {
	for m.setupBuildLeft() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(m.cfg.Heartbeat):
			m.endSetupBuild(ctx)
		}
	}
}

// clearSetupBuild removes the container, services, network and files of the last one. The caller holds
// its lock.
func (m *Manager) clearSetupBuild(ctx context.Context) error {
	if err := m.dropTryNow(ctx, m.setupBuildDir()); err != nil {
		return fmt.Errorf("the last saved setup's container: %w", err)
	}
	return removeRunDir(filepath.Join(m.setupBuildDir(), "source"))
}

// dropSetups throws the saved setups away: the host's setting is off.
func (m *Manager) dropSetups(ctx context.Context) {
	if !exists(m.saved.dir) {
		return
	}
	fill, err := m.saved.lockFill(ctx)
	if err == nil {
		err = errors.Join(m.saved.drop(ctx, "", func(id copyID) bool { return id.Kind == setupCopyKind }), fill.Close())
	}
	if err != nil && ctx.Err() == nil {
		m.cfg.Logf("runner: throwing away the saved setups: %v", err)
	}
}

// saveSetup makes the saved setup that r's start did not find, or that did not serve it. It runs beside
// the manager's commands, after the repository's copy was refreshed with r's login.
func (m *Manager) saveSetup(ctx context.Context, r *run) {
	s := r.setup
	if s == nil || s.done == nil || (s.why == "" && s.again == "") || ctx.Err() != nil {
		return
	}
	if s.again != "" {
		// It did not serve a start whose environment then worked without it.
		if err := m.saved.discardDamaged(ctx, s.id, s.copy); err != nil {
			m.cfg.Logf("runner: throwing away the saved setup of %s: %v", r.copy.id.Name, err)
			return
		}
	}
	lock, err := m.lockSetupBuild()
	if err == nil && lock == nil {
		err = errors.New("another is being made")
	}
	if err != nil {
		m.cfg.Logf("runner: run %s: not saving the setup of %s now: %v", r.st.RunID, r.copy.id.Name, err)
		return
	}
	defer func() { _ = lock.Close() }()
	b := &setupBuild{m: m, r: r, repo: r.copy.id}
	if err := b.make(ctx); err != nil {
		m.cfg.Logf("runner: saving the setup of %s: %v", b.repo.Name, err)
	}
}

type setupBuild struct {
	m    *Manager
	r    *run // whose start asked for it: its image and login to the server, and nothing of its own
	repo copyID

	source  string // a directory of the build's own with the repository's copy and the packed commit
	branch  string
	commit  string
	found   foundEnvironment
	id      copyID
	tracked map[string]bool // the commit's files, and the directories they are in
	modules map[string]bool // its submodules
	booked  setupBooking
	packed  bool
}

func (b *setupBuild) make(ctx context.Context) error {
	m := b.m
	if err := m.clearSetupBuild(ctx); err != nil {
		return err
	}
	b.source = filepath.Join(m.setupBuildDir(), "source")
	defer func() { _ = removeRunDir(b.source) }()
	if err := b.readSource(ctx); err != nil || !b.found.Setup {
		return err
	}
	b.id = setupCopyID(b.repo, b.r.st.Image, b.found)
	if have, err := m.saved.fresh(b.id); err == nil && (have.Unmade == "" || have.Commit == b.commit) {
		return nil // another start's, or it cannot be made from this commit
	}
	if err := m.saved.room(0); err != nil {
		return err
	}
	err := b.packSource(ctx)
	if err != nil {
		return err
	}
	if b.booked, err = m.api.startSetupBuild(ctx, b.r, b.commit, b.found.Source); err != nil {
		return err
	}
	if b.booked.NoRoom != "" {
		m.cfg.Logf("runner: not saving the setup of %s now: %s", b.repo.Name, b.booked.NoRoom)
		return nil
	}
	m.cfg.Logf("runner: saving the setup of %s at %s", b.repo.Name, short(b.commit))
	out := b.run(ctx)
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), setupBuildEnd)
	defer cancel()
	err = m.dropTryNow(cctx, m.setupBuildDir())
	if out.Removed = err == nil; err != nil {
		m.background(m.retrySetupBuild)
	}
	return errors.Join(err, m.api.finishSetupBuild(cctx, b.booked.ID, out))
}

// readSource makes a repository of the saved copy's, and reads what the default branch's commit has to
// set up.
func (b *setupBuild) readSource(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, tryPrepare)
	defer cancel()
	if err := os.Mkdir(b.source, 0o700); err != nil {
		return err
	}
	repo := b.repoDir()
	g := hostGit{dir: b.source, home: b.source}
	if _, err := g.run(ctx, "", "init", "--quiet", "--bare", repo); err != nil {
		return err
	}
	packs := filepath.Join(repo, "objects", "pack")
	if err := os.RemoveAll(packs); err != nil {
		return err
	}
	rec, err := b.m.saved.give(ctx, b.repo, packs)
	if err != nil {
		return fmt.Errorf("its repository's copy: %w", err)
	}
	b.branch, b.commit = rec.Branch, rec.Commit
	g.dir = repo
	for _, kv := range promisorConfig(b.repo.url()) {
		if _, err := g.run(ctx, "", "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	b.found, err = findSetup(ctx, g.env(), repo, b.commit)
	return err
}

func (b *setupBuild) repoDir() string { return filepath.Join(b.source, "repo.git") }

// packSource packs the commit for the container, and notes its files.
func (b *setupBuild) packSource(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, tryPrepare)
	defer cancel()
	repo := b.repoDir()
	g := hostGit{dir: repo, home: b.source}
	files, err := gitBytes(ctx, g.env(), repo, "ls-tree", "--full-tree", "-r", "-z", b.commit)
	if err != nil {
		return err
	}
	b.tracked, b.modules = map[string]bool{}, map[string]bool{}
	for entry := range strings.SplitSeq(string(files), "\x00") {
		meta, name, _ := strings.Cut(entry, "\t")
		if strings.HasPrefix(meta, "160000 ") {
			b.modules[name] = true
		}
		for p := name; p != "" && p != "." && !b.tracked[p]; p = filepath.Dir(p) {
			b.tracked[p] = true
		}
	}
	_, err = writeTryCommit(ctx, g.env(), repo, b.branch, b.commit, "", filepath.Join(b.source, TryCommitDir))
	return err
}

// run makes the container, follows it to its passed check and puts what its setup made in the store.
func (b *setupBuild) run(ctx context.Context) setupOutcome {
	lctx, cancel := context.WithTimeout(ctx, b.booked.limit())
	defer cancel()
	lctx, stop := context.WithCancelCause(lctx)
	defer stop(nil)
	watched := make(chan struct{})
	go func() { defer close(watched); b.watch(lctx, stop) }()
	t := newEnvTry(b.commit, cancel)
	t.source = b.found.Source
	n, err := b.follow(lctx, t)
	cause := context.Cause(lctx)
	stop(nil)
	<-watched
	t.began("", b.m.now())
	out := setupOutcome{Result: SetupSaved, Phases: t.phases, Bytes: n}
	keep := "" // why it cannot be made from this commit, for the starts after this one
	switch {
	case err == nil:
	case errors.Is(cause, errSetupYield):
		out.Result, out.Error = SetupYielded, cause.Error()
	case ctx.Err() != nil:
		out.Result, out.Error = SetupInterrupted, "the host client stopped"
	case errors.Is(err, errSavedCopyTooBig), errors.Is(err, errTokenInCopy):
		out.Result, out.Error = SetupFailed, err.Error()
		keep = out.Error
	case IsEnvironmentFailure(err.Error()):
		out.Result, out.Error = SetupFailed, failureText(err)
		if !strings.Contains(out.Error, stoppedAtLimit) { // a busy host's fault as well as its own
			keep = "its setup or check failed"
		}
	case lctx.Err() != nil:
		out.Result, out.Error = SetupFailed, "it "+stoppedAtLimit+seconds(b.booked.LimitSeconds)+" in all"
	default:
		out.Result, out.Error = SetupError, redactOutput(err.Error())
	}
	if keep != "" {
		now := b.m.saved.now().UTC()
		rec := savedCopyRecord{copyID: b.id, Branch: b.branch, Commit: b.commit, FilledAt: now, RefreshedAt: now, Unmade: keep}
		rec.TooBig = errors.Is(err, errSavedCopyTooBig)
		if _, err := b.m.saved.put(ctx, rec, ""); err != nil {
			b.m.cfg.Logf("runner: recording that the setup of %s cannot be saved: %v", b.repo.Name, err)
		}
	}
	b.m.cfg.Logf("runner: the setup of %s at %s: %s %s", b.repo.Name, short(b.commit), out.Result, out.Error)
	return out
}

// watch tells the server what memory the making uses, and ends it once the server says that a run needs the
// room, or that it is over.
func (b *setupBuild) watch(ctx context.Context, stop context.CancelCauseFunc) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(b.m.cfg.BuildPoll):
		}
		if over, err := b.m.api.setupBuildOver(ctx, b.booked.ID, b.memory(ctx)); err == nil && over {
			stop(errSetupYield)
			return
		}
	}
}

// memory is what the making's container and services use, nil when that cannot be read.
func (b *setupBuild) memory(ctx context.Context) *int64 {
	mr, ok := b.m.cfg.Engine.(MemoryReader)
	if !ok {
		return nil
	}
	n, err := mr.Memory(ctx, b.booked.ID)
	if err != nil {
		if ctx.Err() == nil {
			b.m.cfg.Logf("runner: reading the memory of a saved setup's making: %v", err)
		}
		return nil
	}
	return &n
}

// follow is the making itself. It returns the size of what the store got.
func (b *setupBuild) follow(ctx context.Context, t *envTry) (int64, error) {
	m := b.m
	out := filepath.Join(m.setupBuildDir(), tryDirName, "archives")
	var tr *run
	pack := func(ctx context.Context) error {
		if b.packed {
			return nil
		}
		b.packed = true
		return b.pack(ctx, tr, out)
	}
	t.beforeCheck = pack
	tr, err := m.makeTry(ctx, trySpec{dir: m.setupBuildDir(), image: b.r.st.Image, repo: b.r.st.Repo, branch: setupBuildBranch, base: b.branch,
		cpuShares: setupBuildShares,
		copyIn:    func(name, to string) error { return copyNew(filepath.Join(b.source, TryCommitDir, name), to) },
		giveToken: func(_ context.Context, tr *run) error { return writeGateway(tr, b.booked.token()) }}, t, b.booked.tryBooking)
	if err != nil {
		return 0, err
	}
	if _, err := m.waitReady(ctx, tr); err != nil {
		return 0, err
	}
	if err := pack(ctx); err != nil { // a file with no check
		return 0, err
	}
	now := m.saved.now().UTC()
	return m.saved.put(ctx, savedCopyRecord{copyID: b.id, Branch: b.branch, Commit: b.commit, FilledAt: now, RefreshedAt: now}, out)
}

func copyNew(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, in)
	return errors.Join(err, f.Close())
}

// notSaved are what a home has that no copy takes: Git's configuration and other logins, and the agents' own
// instructions and settings, which are the run's to write. No login gets into the container that makes a copy, so
// for logins this is a second fence.
var notSaved = map[string]bool{".gitconfig": true, ".git-credentials": true, ".netrc": true, ".ssh": true, ".gnupg": true, ".docker": true, ".aws": true, ".kube": true,
	".npmrc": true, ".pypirc": true, ".config/gcloud": true, ".cargo/credentials": true, ".cargo/credentials.toml": true,
	".claude": true, ".claude.json": true, ".codex": true, ".gemini": true, ".paseo": true, ".config/git": true, ".config/gh": true}

// pack makes the two archives of what the setup in tr's container left.
func (b *setupBuild) pack(ctx context.Context, tr *run, out string) error {
	if err := os.Mkdir(out, 0o700); err != nil {
		return err
	}
	_, name, err := CloneURL(tr.st.Repo)
	if err != nil {
		return err
	}
	var before int64
	p := packing{roots: setupRoots(WorkDir, name), secrets: tokenForms(b.booked.Token), entries: b.m.saved.entries, space: func(n int64) error { return b.m.saved.room(before + n) }}
	p.from, p.to, p.at = filepath.Join(tr.dir, "work", name), filepath.Join(out, checkoutArchive), WorkDir+"/"+name
	checkout := p
	// What the commit has, the run's own checkout has, changed or not.
	checkout.known = func(n string) bool { return b.tracked[n] }
	checkout.skip = func(n string) bool {
		if b.modules[n] || !b.tracked[n] {
			return b.modules[n]
		}
		fi, err := os.Lstat(filepath.Join(p.from, filepath.FromSlash(n)))
		return err != nil || !fi.IsDir()
	}
	if err := packTree(ctx, checkout); err != nil {
		return fmt.Errorf("packing the checkout: %w", err)
	}
	fi, err := os.Stat(checkout.to)
	if err != nil {
		return err
	}
	before = fi.Size()
	p.from, p.to, p.at = filepath.Join(tr.dir, "work", "home"), filepath.Join(out, homeArchive), WorkDir+"/home"
	p.skip = func(n string) bool { return notSaved[n] }
	if err := packTree(ctx, p); err != nil {
		return fmt.Errorf("packing the home: %w", err)
	}
	return nil
}

// room is why a copy may not take n bytes: errSavedCopyTooBig, or a disk that is low or cannot be read.
func (s *savedCopies) room(n int64) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	one, _, floor, free, err := s.limits()
	switch {
	case err != nil:
		return err
	case n > one:
		return errSavedCopyTooBig
	case free < floor:
		return errDiskLow
	}
	return nil
}

// put makes c a copy of the files in from, which it takes away ("" for a record that only says why there is
// none), in the place of the one there is and of those of the repository's earlier files, images and
// inputs. It returns the copy's size.
func (s *savedCopies) put(ctx context.Context, c savedCopyRecord, from string) (int64, error) {
	fill, err := s.lockFill(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = fill.Close() }()
	dir, err := s.newDir()
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if from != "" {
		if err := os.Rename(from, filepath.Join(dir, savedCopyData)); err != nil {
			return 0, err
		}
		if c.Files, err = s.list(dir, nil); err != nil {
			return 0, err
		}
	}
	if err := errors.Join(s.room(c.bytes()), s.save(dir, c)); err != nil {
		return 0, err
	}
	if err := s.place(ctx, c.copyID, dir); err != nil {
		return 0, err
	}
	repo, _, _ := strings.Cut(c.Name, "@")
	of := copyID{Kind: repoCopyKind, Account: c.Account, Name: repo}
	return c.bytes(), errors.Join(s.drop(ctx, c.key(), func(id copyID) bool { return id.ofRepo(of) }), s.prune(ctx, c.key()))
}

// The server's part.

// setupBooking is the server's answer to the making of one it lets start.
type setupBooking struct {
	tryBooking
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (b setupBooking) token() GatewayToken {
	return GatewayToken{Token: b.Token, ExpiresAt: b.ExpiresAt}
}

// setupOutcome is what the host tells the server of a making that is over, for saved_setup_builds.
type setupOutcome struct {
	Result string     `json:"result"`
	Error  string     `json:"error"`
	Bytes  int64      `json:"bytes"`
	Phases []TryPhase `json:"phases"`
	// Removed is whether its container and services are gone.
	Removed bool `json:"removed"`
}

// startSetupBuild records the making of a saved setup of commit, asked for by r, books its memory and gets
// its gateway token.
func (a api) startSetupBuild(ctx context.Context, r *run, commit, source string) (setupBooking, error) {
	var out setupBooking
	err := a.post(ctx, r.st.owner()+"/environment/setup-builds", r.currentRoot(), map[string]any{"container_id": r.st.Container,
		"commit": commit, "source": source}, &out)
	if err == nil && out.NoRoom == "" && (!runIDRE.MatchString(out.ID) || out.LimitSeconds <= 0 || !strings.HasPrefix(out.Token, "igt_")) {
		err = errors.New("the server booked no making of a saved setup")
	}
	return out, err
}

// setupBuildOver says what memory the making id uses, unless it is nil, and asks whether it is to stop.
func (a api) setupBuildOver(ctx context.Context, id string, memory *int64) (bool, error) {
	var out struct {
		Over bool `json:"over"`
	}
	in := map[string]any{}
	if memory != nil {
		in["memory_bytes"] = *memory
	}
	err := a.post(ctx, "/api/v2/setup-builds/"+id+"/alive", "", in, &out)
	return out.Over, err
}

func (a api) finishSetupBuild(ctx context.Context, id string, o setupOutcome) error {
	o.Error, o.Phases = reportable(o.Error, o.Phases)
	return a.post(ctx, "/api/v2/setup-builds/"+id+"/finish", "", o, nil)
}
