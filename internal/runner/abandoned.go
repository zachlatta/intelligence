package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

const (
	recoveredDirName     = "recovered"
	recoveredWorkSubdir  = "work"
	recoveryMetaName     = "recovery.json"
	maxRecoveredDirs     = 64
	defaultRecoveredTTL  = 14 * 24 * time.Hour
	maxGitRefReadBytes   = 4 << 10
	maxPackedRefsReadLim = 4 << 20
)

type recoveryMeta struct {
	RunID       string    `json:"runId"`
	ContainerID string    `json:"containerId"`
	Generation  int       `json:"generation"`
	Repo        string    `json:"repo,omitempty"`
	Checkout    string    `json:"checkout,omitempty"`
	Entries     []string  `json:"entries,omitempty"`
	Head        string    `json:"head,omitempty"`
	Uncommitted bool      `json:"uncommitted,omitempty"`
	RecoveredAt time.Time `json:"recoveredAt"`
}

type recoveryInfo struct {
	kept        bool
	dir         string
	head        string
	uncommitted bool
	detail      string
}

func (m *Manager) recoveredRootDir() string {
	return filepath.Join(m.cfg.StateDir, recoveredDirName)
}

func (m *Manager) recoveredTTL() time.Duration {
	if m.cfg.RecoveredTTL > 0 {
		return m.cfg.RecoveredTTL
	}
	return defaultRecoveredTTL
}

// recordStrict loads the run's live or on-disk record, distinguishing a missing run.json
// (nil, os.ErrNotExist) from a damaged or mismatched one (nil, err).
func (m *Manager) recordStrict(runID string) (*run, error) {
	m.mu.Lock()
	r := m.runs[runID]
	m.mu.Unlock()
	if r != nil {
		return r, nil
	}
	return m.load(runID)
}

func (m *Manager) removeContainerScoped(ctx context.Context, container string) error {
	cr, ok := m.cfg.Engine.(ContainerRemover)
	if !ok {
		return errNoContainerRemover
	}
	return cr.RemoveContainer(ctx, container)
}

var errNoContainerRemover = errors.New("container engine does not support container-scoped removal")

// removeAbandonedLocked stops and retires one abandoned guest strictly bound to req.ContainerID
// and *req.Generation, which RemoveCommand has checked name the same container. It never calls
// unscoped RemoveRun, never executes git or any guest-chosen command on the host, never reports
// live phase/sessions or uploads to the run's active checkpoint history, never touches a newer
// replacement generation, fails closed on ambiguous local state, copies final transcripts, and
// preserves all non-credential work under work/ in a separate bounded recovery directory outside
// the run's active directory.
func (m *Manager) removeAbandonedLocked(ctx context.Context, req RemoveRequest) (removeOutcome, error) {
	targetGen, targetContainer := *req.Generation, req.ContainerID
	res := RemoveResult{Container: targetContainer, Generation: &targetGen}

	cur, loadErr := m.recordStrict(req.RunID)
	if loadErr != nil && !errors.Is(loadErr, os.ErrNotExist) {
		res.FailureKind = RemoveFailureAmbiguous
		return removeOutcome{res: res}, fmt.Errorf("ambiguous local state for run %s: %w", req.RunID, loadErr)
	}

	// Case 1: A newer generation already replaced the target on this host. Never touch cur, its
	// directory, its network, its credentials, or its transcripts; only ensure targetContainer
	// itself is not still running.
	if cur != nil && cur.st.Generation > targetGen {
		running, rerr := m.cfg.Engine.Running(ctx, targetContainer)
		if rerr != nil {
			res.FailureKind = RemoveFailureTransient
			return removeOutcome{res: res}, fmt.Errorf("checking replaced container %s: %w", targetContainer, rerr)
		}
		var errs []error
		if running {
			if err := m.cfg.Engine.Stop(ctx, targetContainer, m.cfg.StopGrace); err != nil {
				errs = append(errs, fmt.Errorf("stopping %s: %w", targetContainer, err))
			}
			if err := m.removeContainerScoped(ctx, targetContainer); err != nil {
				if errors.Is(err, errNoContainerRemover) {
					res.FailureKind = RemoveFailureAmbiguous
				}
				errs = append(errs, fmt.Errorf("removing %s: %w", targetContainer, err))
			}
		} else {
			_ = m.removeContainerScoped(ctx, targetContainer)
		}
		if err := m.removeServices(ctx, req.RunID, targetGen); err != nil {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			if res.FailureKind == RemoveFailureNone {
				res.FailureKind = RemoveFailureTransient
			}
			return removeOutcome{res: res, stopped: false}, errors.Join(errs...)
		}
		res.AlreadyReplaced = true
		return removeOutcome{res: res, stopped: true}, nil
	}

	// Case 2: Ambiguous local record (older generation or mismatched container id). Fail closed.
	if cur != nil && (cur.st.Generation < targetGen || cur.st.Container != targetContainer) {
		res.FailureKind = RemoveFailureAmbiguous
		return removeOutcome{res: res}, fmt.Errorf("ambiguous local state: host has container %s (generation %d), cleanup targeted %s (generation %d)",
			cur.st.Container, cur.st.Generation, targetContainer, targetGen)
	}

	// Case 3: No run.json on disk for this run (already cleaned up, crashed after removing
	// run.json, or orphaned container). Always check for previously preserved recovery work.
	if cur == nil {
		running, rerr := m.cfg.Engine.Running(ctx, targetContainer)
		if rerr != nil {
			res.FailureKind = RemoveFailureTransient
			return removeOutcome{res: res}, fmt.Errorf("checking container %s: %w", targetContainer, rerr)
		}
		// Before anything else can end this removal: its services never outlive the run container.
		if err := m.removeServices(ctx, req.RunID, targetGen); err != nil {
			res.FailureKind = RemoveFailureTransient
			return removeOutcome{res: res}, err
		}
		if req.Redelivery && !running {
			why := "redelivered abandoned cleanup has no local receipt and the target container is absent"
			res.Uncertain = true
			res.UncertainReason = why
			res.FailureKind = RemoveFailureTransient
			return removeOutcome{res: res}, fmt.Errorf("removal outcome uncertain: %s", why)
		}
		var errs []error
		stopped := !running
		if running {
			if err := m.cfg.Engine.Stop(ctx, targetContainer, m.cfg.StopGrace); err != nil {
				errs = append(errs, fmt.Errorf("stopping %s: %w", targetContainer, err))
			} else {
				stopped = true
			}
		}
		if err := m.removeContainerScoped(ctx, targetContainer); err != nil {
			if errors.Is(err, errNoContainerRemover) {
				res.FailureKind = RemoveFailureAmbiguous
			}
			errs = append(errs, fmt.Errorf("removing %s: %w", targetContainer, err))
		} else {
			stopped = true
		}
		m.noteRemovedExact(req.RunID, targetGen)
		if _, replaced := m.newerStarted(req.RunID, targetGen); !replaced {
			if err := m.cfg.Network.Remove(ctx, req.RunID); err != nil {
				errs = append(errs, fmt.Errorf("removing its network: %w", err))
			}
			dir, derr := m.runDir(req.RunID)
			dirExists := derr == nil
			if dirExists {
				if err := m.dropTry(ctx, dir); err != nil {
					errs = append(errs, err)
				}
			}
			if dirExists {
				if _, serr := os.Stat(dir); serr != nil {
					dirExists = false
				}
			}
			if dirExists {
				res.Transcripts = m.copyTranscripts(req.RunID, dir, true)
				if len(errs) == 0 {
					recInfo, perr := m.preserveAbandonedWork(dir, "", "", req.RunID, targetContainer, targetGen)
					if perr != nil {
						errs = append(errs, fmt.Errorf("preserving uncheckpointed work: %w", perr))
					} else {
						applyRecoveryInfo(&res, recInfo)
						if rerr := removeRunDir(dir); rerr != nil {
							errs = append(errs, fmt.Errorf("removing its directory: %w", rerr))
						}
					}
				}
			} else if len(errs) == 0 {
				// Run directory is already gone (e.g. retry under a new command after an earlier
				// attempt preserved work and removed runDir): still surface existing recovery.
				if recInfo, lerr := m.lookupOrRepairRecovered(req.RunID, targetContainer, targetGen, "", ""); lerr == nil {
					applyRecoveryInfo(&res, recInfo)
				}
			}
		}
		if len(errs) > 0 && res.FailureKind == RemoveFailureNone {
			res.FailureKind = RemoveFailureTransient
		}
		return removeOutcome{res: res, stopped: stopped}, errors.Join(errs...)
	}

	// Case 4: Exact match (cur.st.Container == targetContainer && cur.st.Generation == targetGen).
	m.noteRemovedExact(req.RunID, targetGen)
	cur.removed.Store(true)
	m.detachRun(cur)

	cur.mu.Lock()
	defer cur.mu.Unlock()

	_, replaced := m.superseded(cur)
	// Copy transcripts before stopping in case stopping interrupts or truncates a file.
	m.collectTranscripts(cur)

	var errs []error
	stopped := true
	if err := m.cfg.Engine.Stop(ctx, targetContainer, m.cfg.StopGrace); err != nil {
		stopped = false
		errs = append(errs, fmt.Errorf("stopping %s: %w", targetContainer, err))
	}
	if err := m.removeContainerScoped(ctx, targetContainer); err != nil {
		if errors.Is(err, errNoContainerRemover) {
			res.FailureKind = RemoveFailureAmbiguous
		}
		errs = append(errs, fmt.Errorf("removing %s: %w", targetContainer, err))
	} else {
		stopped = true
	}
	if err := m.removeServices(ctx, req.RunID, targetGen); err != nil {
		errs = append(errs, err)
	}
	if cur.st.Root != "" {
		if err := m.api.revoke(ctx, cur.st.Root, cur.st.Container, "container_exit"); err != nil {
			var ae *APIError
			// Already revoked (host_lost) or expired is the desired outcome.
			if !errors.As(err, &ae) || (ae.Status != http.StatusUnauthorized && ae.Status != http.StatusConflict) {
				errs = append(errs, fmt.Errorf("revoking its run credential: %w", err))
			}
		}
	}
	if !replaced {
		if err := m.cfg.Network.Remove(ctx, req.RunID); err != nil {
			errs = append(errs, fmt.Errorf("removing its network: %w", err))
		}
		if err := m.dropTry(ctx, cur.dir); err != nil {
			errs = append(errs, err)
		}
	}
	if stopped {
		m.collectTranscripts(cur)
	}
	m.saveReceipts(cur)
	res.Transcripts = slices.Clone(cur.st.Transcripts)

	if !replaced && len(errs) == 0 {
		_, repoName, _ := CloneURL(cur.st.Repo)
		recInfo, perr := m.preserveAbandonedWork(cur.dir, cur.st.Repo, repoName, req.RunID, targetContainer, targetGen)
		if perr != nil {
			errs = append(errs, fmt.Errorf("preserving uncheckpointed work: %w", perr))
		} else {
			applyRecoveryInfo(&res, recInfo)
			if rerr := removeRunDir(cur.dir); rerr != nil {
				errs = append(errs, fmt.Errorf("removing its directory: %w", rerr))
			}
		}
	}
	if len(errs) > 0 {
		if res.FailureKind == RemoveFailureNone {
			res.FailureKind = RemoveFailureTransient
		}
		m.saveReceipts(cur)
	}
	return removeOutcome{res: res, stopped: stopped}, errors.Join(errs...)
}

func applyRecoveryInfo(res *RemoveResult, info recoveryInfo) {
	res.RecoveryKept = info.kept
	res.RecoveryDir = info.dir
	res.RecoveryHead = info.head
	res.RecoveryUncommitted = info.uncommitted
	res.RecoveryDetail = info.detail
}

// isRuntimeWorkSkip reports entries under work/ that are agent runtime or clone-staging temp
// directories, or a saved copy the host gave a start (givenDirs), rather than user/agent work to
// preserve. Of names ending in ".clone", only "<repoName>.clone" that is not a git checkout
// (Prepare's incomplete clone) is skipped.
func isRuntimeWorkSkip(workDir, name, repoName string) bool {
	if name == "home" || name == GoTmpDir || slices.Contains(givenDirs, name) {
		return true
	}
	if repoName != "" && name == repoName+".clone" && !isCheckout(filepath.Join(workDir, name)) {
		return true
	}
	return false
}

// preserveAbandonedWork moves ALL non-credential work entries under runDir/work/ (primary
// checkout, second clones, linked worktrees, loose files including *.tmp or guest recovery.json),
// without their attachments, into <StateDir>/recovered/<run12>-g<gen>/work/, keeping cleanup metadata separately in
// <StateDir>/recovered/<run12>-g<gen>/recovery.json so no guest filename can collide with or be
// overwritten by cleanup metadata.
func (m *Manager) preserveAbandonedWork(runDir, repoURL, repoName, runID, containerID string, gen int) (recoveryInfo, error) {
	n, err := netfw.NamesFor(runID)
	if err != nil {
		return recoveryInfo{}, err
	}
	entryName := fmt.Sprintf("%s-g%d", n.Short, gen)
	dstRoot := filepath.Join(m.recoveredRootDir(), entryName)
	dstWork := filepath.Join(dstRoot, recoveredWorkSubdir)

	workDir := filepath.Join(runDir, "work")
	if err := dropAttachments(workDir); err != nil { // the work matters more: it is kept with what is left of them
		m.cfg.Logf("runner: run %s: removing its attachments: %v", runID, err)
	}
	entries, err := os.ReadDir(workDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return recoveryInfo{}, err
	}
	var toMove []string
	for _, e := range entries {
		if isRuntimeWorkSkip(workDir, e.Name(), repoName) {
			continue
		}
		toMove = append(toMove, e.Name())
	}

	if len(toMove) > 0 {
		if err := os.MkdirAll(dstWork, 0o700); err != nil {
			return recoveryInfo{}, err
		}
		for _, name := range toMove {
			src := filepath.Join(workDir, name)
			dst := filepath.Join(dstWork, name)
			if _, serr := os.Stat(dst); serr == nil {
				// Already preserved by an earlier partial attempt; do not overwrite.
				continue
			}
			if err := os.Rename(src, dst); err != nil {
				return recoveryInfo{}, err
			}
		}
	}

	info, err := m.lookupOrRepairRecovered(runID, containerID, gen, repoURL, repoName)
	if err != nil {
		return recoveryInfo{}, err
	}
	if info.kept {
		pruneRecoveredDirs(m.recoveredRootDir(), m.now().UTC(), m.recoveredTTL(), maxRecoveredDirs, entryName)
	}
	return info, nil
}

// lookupOrRepairRecovered reads existing recovery metadata for (runID, gen), or reconstructs and
// atomically persists recovery.json if work was moved into <StateDir>/recovered/<run12>-g<gen>/
// before a crash.
func (m *Manager) lookupOrRepairRecovered(runID, containerID string, gen int, repoURL, repoName string) (recoveryInfo, error) {
	n, err := netfw.NamesFor(runID)
	if err != nil {
		return recoveryInfo{}, err
	}
	entryName := fmt.Sprintf("%s-g%d", n.Short, gen)
	relDir := filepath.ToSlash(filepath.Join(recoveredDirName, entryName))
	dstRoot := filepath.Join(m.recoveredRootDir(), entryName)
	dstWork := filepath.Join(dstRoot, recoveredWorkSubdir)

	if _, err := os.Stat(dstRoot); errors.Is(err, os.ErrNotExist) {
		return recoveryInfo{}, nil
	} else if err != nil {
		return recoveryInfo{}, err
	}

	// Preserved guest work under <dstRoot>/work/: count EVERY entry (including *.tmp and guest
	// recovery.json) without filtering.
	var preserved []string
	if workEntries, err := os.ReadDir(dstWork); err == nil {
		for _, e := range workEntries {
			preserved = append(preserved, e.Name())
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return recoveryInfo{}, err
	}
	if len(preserved) == 0 {
		return recoveryInfo{}, nil
	}
	slices.Sort(preserved)

	// Determine the primary git checkout inside dstWork (refusing symlinks on the checkout
	// directory or .git) and read HEAD in pure Go without executing git or blocking on FIFOs.
	checkoutName := ""
	if repoName != "" && isSafeLocalCheckout(dstWork, repoName) {
		checkoutName = repoName
	}
	if checkoutName == "" {
		for _, name := range preserved {
			if isSafeLocalCheckout(dstWork, name) {
				checkoutName = name
				break
			}
		}
	}

	var head string
	if checkoutName != "" {
		head = readGitHeadSafe(dstWork, checkoutName)
	}
	// Report uncommitted conservatively without executing git status against guest config.
	uncommitted := true

	now := m.now().UTC()
	var existing recoveryMeta
	if b, rerr := os.ReadFile(filepath.Join(dstRoot, recoveryMetaName)); rerr == nil && json.Unmarshal(b, &existing) == nil && !existing.RecoveredAt.IsZero() {
		now = existing.RecoveredAt
		if repoURL == "" {
			repoURL = existing.Repo
		}
	}
	meta := recoveryMeta{
		RunID:       runID,
		ContainerID: containerID,
		Generation:  gen,
		Repo:        repoURL,
		Checkout:    checkoutName,
		Entries:     preserved,
		Head:        head,
		Uncommitted: uncommitted,
		RecoveredAt: now,
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return recoveryInfo{}, err
	}
	if err := writeFileAtomic(filepath.Join(dstRoot, recoveryMetaName), b, 0o600); err != nil {
		return recoveryInfo{}, err
	}
	return recoveryInfo{
		kept:        true,
		dir:         relDir,
		head:        head,
		uncommitted: uncommitted,
		detail:      formatRecoveryDetail(relDir, head, uncommitted),
	}, nil
}

func formatRecoveryDetail(relDir, head string, uncommitted bool) string {
	var parts []string
	parts = append(parts, "preserved separately in "+relDir)
	if len(head) >= 12 {
		parts = append(parts, "head "+head[:12])
	}
	if uncommitted {
		parts = append(parts, "with uncheckpointed work")
	}
	return strings.Join(parts, ", ")
}

// isSafeLocalCheckout reports whether name under workBase is a real (non-symlink) directory
// containing a real (non-symlink) .git directory.
func isSafeLocalCheckout(workBase, name string) bool {
	if name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
		return false
	}
	root, err := os.OpenRoot(workBase)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	fi, err := root.Lstat(name)
	if err != nil || !fi.IsDir() {
		return false
	}
	gi, err := root.Lstat(name + "/.git")
	if err != nil {
		return false
	}
	return gi.IsDir()
}

// readGitHeadSafe reads HEAD's commit SHA from <workBase>/<checkoutName>/.git in pure Go using
// os.OpenRoot at workBase, never running git or any guest-configured hook/fsmonitor/filter on the
// host. The checkout directory, .git and the files read must not be symlinks themselves, and no
// symlink on the way to a ref can lead outside workBase (os.Root follows those that stay inside).
// O_NONBLOCK + IsRegular keep guest-created FIFOs from blocking cleanup.
func readGitHeadSafe(workBase, checkoutName string) string {
	if !isSafeLocalCheckout(workBase, checkoutName) {
		return ""
	}
	root, err := os.OpenRoot(workBase)
	if err != nil {
		return ""
	}
	defer func() { _ = root.Close() }()

	gitPrefix := checkoutName + "/.git/"
	headRaw, err := readRootRegularBounded(root, gitPrefix+"HEAD", maxGitRefReadBytes)
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(headRaw)
	if shaRE.MatchString(head) {
		return head
	}
	if !strings.HasPrefix(head, "ref:") {
		return ""
	}
	ref := strings.TrimSpace(strings.TrimPrefix(head, "ref:"))
	if !isSafeGitRef(ref) {
		return ""
	}
	if refRaw, err := readRootRegularBounded(root, gitPrefix+ref, maxGitRefReadBytes); err == nil {
		sha := strings.TrimSpace(refRaw)
		if shaRE.MatchString(sha) {
			return sha
		}
	}
	// Fall back to .git/packed-refs (regular file only, O_NONBLOCK, bounded).
	f, err := openRootRegular(root, gitPrefix+"packed-refs")
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(io.LimitReader(f, maxPackedRefsReadLim))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
			continue
		}
		sha, name, ok := strings.Cut(line, " ")
		if ok && strings.TrimSpace(name) == ref && shaRE.MatchString(sha) {
			return sha
		}
	}
	return ""
}

func isSafeGitRef(ref string) bool {
	if !strings.HasPrefix(ref, "refs/") || strings.ContainsAny(ref, "\x00\r\n\t ") {
		return false
	}
	cleaned := path.Clean(ref)
	return cleaned == ref && !strings.HasPrefix(cleaned, "/") && !strings.Contains(cleaned, "..")
}

// openRootRegular opens the regular file rel in root, and nothing else: no link anywhere on the way,
// not one that stays in root either (os.Root follows those, whatever flags it is given), and no FIFO
// or device, which it does not wait for.
func openRootRegular(root *os.Root, rel string) (*os.File, error) {
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		if fi, err := root.Lstat(dir); err != nil {
			return nil, err
		} else if !fi.IsDir() {
			return nil, errors.New("not in a directory")
		}
	}
	// A file its writer replaced (a rename) between the two looks is looked at again.
	for range 5 {
		was, err := root.Lstat(rel)
		if err != nil {
			return nil, err
		}
		if !was.Mode().IsRegular() {
			return nil, errNotRegular
		}
		f, err := root.OpenFile(rel, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		is, err := f.Stat()
		if err == nil && is.Mode().IsRegular() && os.SameFile(was, is) {
			return f, nil
		}
		_ = f.Close()
	}
	return nil, errNotRegular
}

var errNotRegular = errors.New("not a regular file")

func readRootRegularBounded(root *os.Root, rel string, limit int64) (string, error) {
	f, err := openRootRegular(root, rel)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// pruneRecoveredDirs enforces bounded retention (by TTL and count) on <StateDir>/recovered/.
func pruneRecoveredDirs(dir string, now time.Time, ttl time.Duration, limit int, keepName string) {
	if ttl <= 0 {
		ttl = defaultRecoveredTTL
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type item struct {
		name string
		path string
		at   time.Time
	}
	var live []item
	for _, e := range entries {
		if !e.IsDir() || e.Name() == keepName {
			continue
		}
		p := filepath.Join(dir, e.Name())
		var at time.Time
		if b, rerr := os.ReadFile(filepath.Join(p, recoveryMetaName)); rerr == nil {
			var meta recoveryMeta
			if json.Unmarshal(b, &meta) == nil && !meta.RecoveredAt.IsZero() {
				at = meta.RecoveredAt
			}
		}
		if at.IsZero() {
			if info, serr := e.Info(); serr == nil {
				at = info.ModTime()
			}
		}
		if !at.IsZero() && !now.Before(at.Add(ttl)) {
			_ = removeRunDir(p)
			continue
		}
		live = append(live, item{name: e.Name(), path: p, at: at})
	}
	maxOther := limit
	if keepName != "" && maxOther > 0 {
		maxOther--
	}
	if len(live) > maxOther {
		slices.SortFunc(live, func(a, b item) int {
			if c := a.at.Compare(b.at); c != 0 {
				return c
			}
			return strings.Compare(a.name, b.name)
		})
		for _, it := range live[:len(live)-maxOther] {
			_ = removeRunDir(it.path)
		}
	}
}
