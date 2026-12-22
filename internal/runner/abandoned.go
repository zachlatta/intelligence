package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

const (
	recoveredDirName    = "recovered"
	recoveryMetaName    = "recovery.json"
	maxRecoveredDirs    = 64
	defaultRecoveredTTL = 14 * 24 * time.Hour
)

type recoveryMeta struct {
	RunID       string    `json:"runId"`
	ContainerID string    `json:"containerId"`
	Generation  int       `json:"generation"`
	Repo        string    `json:"repo,omitempty"`
	Checkout    string    `json:"checkout"`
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
		return errors.New("container engine does not support container-scoped removal")
	}
	return cr.RemoveContainer(ctx, container)
}

// removeAbandonedLocked stops and retires one abandoned guest strictly bound to req.ContainerID
// and *req.Generation. It never calls unscoped RemoveRun, never reports live phase/sessions or
// uploads to the run's active checkpoint history, never touches a newer replacement generation,
// fails closed on ambiguous local state, copies final transcripts, and preserves uncheckpointed
// checkout work in a separate bounded recovery directory outside the run's active directory.
func (m *Manager) removeAbandonedLocked(ctx context.Context, req RemoveRequest) (removeOutcome, error) {
	if req.ContainerID == "" || req.Generation == nil || *req.Generation < 0 {
		return removeOutcome{}, errors.New("abandoned cleanup requires containerId and generation")
	}
	targetGen := *req.Generation
	wantContainer, err := ContainerName(req.RunID, targetGen)
	if err != nil || req.ContainerID != wantContainer {
		return removeOutcome{}, errors.New("abandoned cleanup containerId does not match runId and generation")
	}
	targetContainer := req.ContainerID
	genCopy := targetGen
	res := RemoveResult{Container: targetContainer, Generation: &genCopy}

	cur, loadErr := m.recordStrict(req.RunID)
	if loadErr != nil && !errors.Is(loadErr, os.ErrNotExist) {
		return removeOutcome{res: res}, fmt.Errorf("ambiguous local state for run %s: %w", req.RunID, loadErr)
	}

	// Case 1: A newer generation already replaced the target on this host. Never touch cur, its
	// directory, its network, its credentials, or its transcripts; only ensure targetContainer
	// itself is not still running.
	if cur != nil && cur.st.Generation > targetGen {
		running, rerr := m.cfg.Engine.Running(ctx, targetContainer)
		if rerr != nil {
			return removeOutcome{res: res}, fmt.Errorf("ambiguous state checking replaced container %s: %w", targetContainer, rerr)
		}
		var errs []error
		if running {
			if err := m.cfg.Engine.Stop(ctx, targetContainer, m.cfg.StopGrace); err != nil {
				errs = append(errs, fmt.Errorf("stopping %s: %w", targetContainer, err))
			}
			if err := m.removeContainerScoped(ctx, targetContainer); err != nil {
				errs = append(errs, fmt.Errorf("removing %s: %w", targetContainer, err))
			}
		} else {
			_ = m.removeContainerScoped(ctx, targetContainer)
		}
		if len(errs) > 0 {
			return removeOutcome{res: res, stopped: false}, errors.Join(errs...)
		}
		res.AlreadyReplaced = true
		return removeOutcome{res: res, stopped: true}, nil
	}

	// Case 2: Ambiguous local record (older generation or mismatched container id). Fail closed.
	if cur != nil && (cur.st.Generation < targetGen || cur.st.Container != targetContainer) {
		return removeOutcome{res: res}, fmt.Errorf("ambiguous local state: host has container %s (generation %d), cleanup targeted %s (generation %d)",
			cur.st.Container, cur.st.Generation, targetContainer, targetGen)
	}

	// Case 3: No run.json on disk for this run.
	if cur == nil {
		running, rerr := m.cfg.Engine.Running(ctx, targetContainer)
		if rerr != nil {
			return removeOutcome{res: res}, fmt.Errorf("ambiguous state checking container %s: %w", targetContainer, rerr)
		}
		if req.Redelivery && !running {
			why := "redelivered abandoned cleanup has no local receipt and the target container is absent"
			res.Uncertain = true
			res.UncertainReason = why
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
			errs = append(errs, fmt.Errorf("removing %s: %w", targetContainer, err))
		} else {
			stopped = true
		}
		m.noteRemovedExact(req.RunID, targetGen)
		if _, replaced := m.newerStarted(req.RunID, targetGen); !replaced {
			if err := m.cfg.Network.Remove(ctx, req.RunID); err != nil {
				errs = append(errs, fmt.Errorf("removing its network: %w", err))
			}
			if dir, derr := m.runDir(req.RunID); derr == nil {
				if _, serr := os.Stat(dir); serr == nil {
					res.Transcripts = m.copyTranscripts(req.RunID, dir, true)
					if len(errs) == 0 {
						recInfo, perr := m.preserveAbandonedCheckout(dir, "", "", req.RunID, targetContainer, targetGen)
						if perr != nil {
							errs = append(errs, fmt.Errorf("preserving uncheckpointed work: %w", perr))
						} else {
							applyRecoveryInfo(&res, recInfo)
							if rerr := removeRunDir(dir); rerr != nil {
								errs = append(errs, fmt.Errorf("removing its directory: %w", rerr))
							}
						}
					}
				}
			}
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
		errs = append(errs, fmt.Errorf("removing %s: %w", targetContainer, err))
	} else {
		stopped = true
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
	}
	if stopped {
		m.collectTranscripts(cur)
	}
	m.saveReceipts(cur)
	res.Transcripts = slices.Clone(cur.st.Transcripts)

	if !replaced && len(errs) == 0 {
		_, repoName, _ := CloneURL(cur.st.Repo)
		recInfo, perr := m.preserveAbandonedCheckout(cur.dir, cur.st.Repo, repoName, req.RunID, targetContainer, targetGen)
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

// preserveAbandonedCheckout moves any surviving checkout out of runDir/work into a separate,
// bounded recovery directory (<StateDir>/recovered/<run12>-g<gen>/) with no credentials or
// active run state, so uncheckpointed work is preserved separately from the run's live state.
func (m *Manager) preserveAbandonedCheckout(runDir, repoURL, repoName, runID, containerID string, gen int) (recoveryInfo, error) {
	workDir := filepath.Join(runDir, "work")
	checkoutName := repoName
	if checkoutName != "" {
		if !isCheckout(filepath.Join(workDir, checkoutName)) {
			checkoutName = ""
		}
	} else {
		if entries, err := os.ReadDir(workDir); err == nil {
			for _, e := range entries {
				if e.IsDir() && isCheckout(filepath.Join(workDir, e.Name())) {
					checkoutName = e.Name()
					break
				}
			}
		}
	}
	n, err := netfw.NamesFor(runID)
	if err != nil {
		return recoveryInfo{}, err
	}
	entryName := fmt.Sprintf("%s-g%d", n.Short, gen)
	relDir := filepath.ToSlash(filepath.Join(recoveredDirName, entryName))
	dstRoot := filepath.Join(m.recoveredRootDir(), entryName)

	// If a prior partial attempt already moved the checkout into dstRoot, reuse it.
	if checkoutName == "" {
		if b, rerr := os.ReadFile(filepath.Join(dstRoot, recoveryMetaName)); rerr == nil {
			var meta recoveryMeta
			if json.Unmarshal(b, &meta) == nil && meta.RunID == runID && meta.Generation == gen && meta.Checkout != "" &&
				isCheckout(filepath.Join(dstRoot, meta.Checkout)) {
				return recoveryInfo{
					kept:        true,
					dir:         relDir,
					head:        meta.Head,
					uncommitted: meta.Uncommitted,
					detail:      formatRecoveryDetail(relDir, meta.Head, meta.Uncommitted),
				}, nil
			}
		}
		return recoveryInfo{}, nil
	}

	if err := os.MkdirAll(dstRoot, 0o700); err != nil {
		return recoveryInfo{}, err
	}
	srcCheckout := filepath.Join(workDir, checkoutName)
	dstCheckout := filepath.Join(dstRoot, checkoutName)
	if !isCheckout(dstCheckout) {
		_ = os.RemoveAll(dstCheckout)
		if err := os.Rename(srcCheckout, dstCheckout); err != nil {
			return recoveryInfo{}, err
		}
	}

	head, uncommitted := inspectCheckoutState(dstCheckout)
	now := m.now().UTC()
	meta := recoveryMeta{
		RunID:       runID,
		ContainerID: containerID,
		Generation:  gen,
		Repo:        repoURL,
		Checkout:    checkoutName,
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
	pruneRecoveredDirs(m.recoveredRootDir(), now, m.recoveredTTL(), maxRecoveredDirs, entryName)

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
		parts = append(parts, "with uncommitted changes")
	}
	return strings.Join(parts, ", ")
}

func inspectCheckoutState(checkoutDir string) (head string, uncommitted bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "git", "-C", checkoutDir, "rev-parse", "HEAD").Output(); err == nil {
		s := strings.TrimSpace(string(out))
		if shaRE.MatchString(s) {
			head = s
		}
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", checkoutDir, "status", "--porcelain").Output(); err == nil {
		uncommitted = len(strings.TrimSpace(string(out))) > 0
	}
	return head, uncommitted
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
