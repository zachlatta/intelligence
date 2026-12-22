package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Removal receipts (README, Run containers, The last transcripts). A host can receive the same
// run_container_remove command again if the stream drops before the server acknowledges its result
// and the host process restarts (losing hostclient.Runner's in-memory finished map). Once removal
// succeeds, the run's directory is gone, so a naive retry would see no container and report empty
// success. We keep a minimal, private, expiring receipt per command in <StateDir>/remove-receipts/
// (outside every run directory and outside all guest mounts). It stores only binding metadata,
// checkpoint/checkout outcome codes, and transcript file metadata (provider, sessionId, path,
// bytes, sha256) — never session contents, diffs, raw errors, bearer material, or run credentials.

const (
	removeReceiptsDirName   = "remove-receipts"
	removeReceiptVersion    = 1
	maxRemoveReceipts       = 256
	defaultRemoveReceiptTTL = 24 * time.Hour
	maxRemoveReceiptBytes   = 2 << 20
	maxReceiptTranscripts   = 4096

	removeStateStarted   = "started"
	removeStateFailed    = "failed"
	removeStateCompleted = "completed"

	cpOutcomeNone              = ""
	cpOutcomeSaved             = "saved"
	cpOutcomeSkippedNotRunning = "skipped_not_running"
	cpOutcomeFailed            = "failed"
)

var receiptSHARegex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// RemoveRequest binds a fleet run_container_remove delivery to its local receipt; when CommandID
// is empty, RemoveCommand falls back to a direct, untracked Remove.
type RemoveRequest struct {
	RunID      string
	Collect    bool
	CommandID  string
	Redelivery bool
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

// removeCheckpointReceipt keeps only the minimal checkpoint outcome metadata, never diffs.
type removeCheckpointReceipt struct {
	CheckpointID string    `json:"checkpointId,omitempty"`
	Head         string    `json:"head"`
	Files        int       `json:"files"`
	Delivery     *Delivery `json:"delivery,omitempty"`
}

// removeRecord is the private host-side receipt for one run_container_remove command.
type removeRecord struct {
	Version           int                      `json:"version"`
	Server            string                   `json:"server"`
	CommandID         string                   `json:"commandId"`
	RunID             string                   `json:"runId"`
	Container         string                   `json:"container,omitempty"`
	Generation        int                      `json:"generation,omitempty"`
	HasGeneration     bool                     `json:"hasGeneration,omitempty"`
	Collect           bool                     `json:"collect"`
	State             string                   `json:"state"`
	CreatedAt         time.Time                `json:"createdAt"`
	ExpiresAt         time.Time                `json:"expiresAt"`
	CheckoutKept      bool                     `json:"checkoutKept,omitempty"`
	CheckpointOutcome string                   `json:"checkpointOutcome,omitempty"`
	Checkpoint        *removeCheckpointReceipt `json:"checkpoint,omitempty"`
	Transcripts       []TranscriptFile         `json:"transcripts,omitempty"`
	Digest            string                   `json:"digest"`
}

func canonicalServer(s string) string {
	return strings.TrimRight(strings.TrimSpace(s), "/")
}

func removeRecordDigest(rec removeRecord) string {
	rec.Digest = ""
	b, _ := json.Marshal(rec)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sanitizeReceiptTranscripts(in []TranscriptFile) []TranscriptFile {
	if len(in) == 0 {
		return nil
	}
	out := make([]TranscriptFile, 0, min(len(in), maxReceiptTranscripts))
	seen := map[string]bool{}
	for _, f := range in {
		if len(out) >= maxReceiptTranscripts {
			break
		}
		p := path.Clean(f.Path)
		if !receiptSHARegex.MatchString(f.SHA256) || f.Bytes < 0 || seen[p] ||
			p != f.Path || p == "." || path.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../") {
			continue
		}
		switch f.Provider {
		case "claude", "codex", "antigravity":
		default:
			continue
		}
		seen[p] = true
		out = append(out, TranscriptFile{
			Provider:  f.Provider,
			SessionID: f.SessionID,
			Path:      p,
			Bytes:     f.Bytes,
			SHA256:    f.SHA256,
		})
	}
	return out
}

func (m *Manager) removeReceiptsDir() string {
	return filepath.Join(m.cfg.StateDir, removeReceiptsDirName)
}

func (m *Manager) removeReceiptTTL() time.Duration {
	if m.cfg.RemoveReceiptTTL > 0 {
		return m.cfg.RemoveReceiptTTL
	}
	return defaultRemoveReceiptTTL
}

func (m *Manager) removeReceiptExpiry(now, cmdExpires time.Time) time.Time {
	ttl := m.removeReceiptTTL()
	exp := now.Add(ttl)
	if !cmdExpires.IsZero() {
		cand := cmdExpires.Add(5 * time.Minute)
		if cand.After(now) && cand.Before(exp) {
			exp = cand
		}
	}
	return exp.UTC()
}

func readRemoveRecord(p string) (removeRecord, error) {
	var rec removeRecord
	f, err := os.Open(p)
	if err != nil {
		return rec, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxRemoveReceiptBytes+1))
	if err != nil {
		return rec, err
	}
	if len(b) > maxRemoveReceiptBytes {
		return rec, errors.New("removal receipt exceeds maximum size")
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return rec, fmt.Errorf("removal receipt is not JSON: %w", err)
	}
	switch {
	case rec.Version != removeReceiptVersion:
		return rec, fmt.Errorf("removal receipt has version %d", rec.Version)
	case rec.State != removeStateStarted && rec.State != removeStateFailed && rec.State != removeStateCompleted:
		return rec, fmt.Errorf("removal receipt has state %q", rec.State)
	case rec.Server == "" || !runIDRE.MatchString(rec.CommandID) || !runIDRE.MatchString(rec.RunID):
		return rec, errors.New("removal receipt is missing required binding")
	case rec.Digest == "" || rec.Digest != removeRecordDigest(rec):
		return rec, errors.New("removal receipt digest mismatch")
	}
	return rec, nil
}

func writeRemoveRecord(p string, rec removeRecord) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	rec.Version = removeReceiptVersion
	rec.Transcripts = sanitizeReceiptTranscripts(rec.Transcripts)
	rec.Digest = removeRecordDigest(rec)
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(filepath.Dir(p)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func pruneRemoveReceipts(dir string, now time.Time, limit int, keepID string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type item struct {
		id        string
		path      string
		createdAt time.Time
	}
	var live []item
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if id == keepID {
			continue
		}
		p := filepath.Join(dir, name)
		rec, err := readRemoveRecord(p)
		if err != nil {
			// Leave unreadable files only if they might belong to an active redelivery; prune if old by mtime.
			if info, serr := e.Info(); serr == nil && now.Sub(info.ModTime()) > defaultRemoveReceiptTTL {
				_ = os.Remove(p)
				_ = os.Remove(filepath.Join(dir, id+".lock"))
			}
			continue
		}
		if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
			_ = os.Remove(p)
			_ = os.Remove(filepath.Join(dir, id+".lock"))
			continue
		}
		live = append(live, item{id: id, path: p, createdAt: rec.CreatedAt})
	}
	maxOther := limit
	if keepID != "" && maxOther > 0 {
		maxOther--
	}
	if len(live) <= maxOther {
		return
	}
	slices.SortFunc(live, func(a, b item) int {
		if c := a.createdAt.Compare(b.createdAt); c != 0 {
			return c
		}
		return strings.Compare(a.id, b.id)
	})
	for _, it := range live[:len(live)-maxOther] {
		_ = os.Remove(it.path)
		_ = os.Remove(filepath.Join(dir, it.id+".lock"))
	}
}

func replayRemoveResult(rec removeRecord) RemoveResult {
	res := RemoveResult{
		Container:   rec.Container,
		Transcripts: slices.Clone(rec.Transcripts),
		Replayed:    true,
	}
	if rec.HasGeneration {
		g := rec.Generation
		res.Generation = &g
	}
	switch rec.CheckpointOutcome {
	case cpOutcomeSaved:
		if rec.Checkpoint != nil {
			res.Checkpoint = &CheckpointResult{
				CheckpointID: rec.Checkpoint.CheckpointID,
				Head:         rec.Checkpoint.Head,
				Files:        rec.Checkpoint.Files,
				Delivery:     rec.Checkpoint.Delivery,
			}
		}
	case cpOutcomeSkippedNotRunning:
		if rec.CheckoutKept {
			res.CheckpointError = "no last checkpoint: the run's container was not running; " + checkoutKept
		}
	case cpOutcomeFailed:
		if rec.CheckoutKept {
			res.CheckpointError = "the last checkpoint failed; " + checkoutKept
		} else {
			res.CheckpointError = "the last checkpoint failed"
		}
	}
	return res
}

func uncertainRemove(why string) (RemoveResult, error) {
	return RemoveResult{
		Uncertain:       true,
		UncertainReason: why,
	}, fmt.Errorf("removal outcome uncertain: %s", why)
}

// RemoveCommand executes a fleet run_container_remove command with durable local receipt recovery.
// On redelivery after a host process restart, a valid completed receipt replays the recorded
// outcome without duplicate cleanup or affecting any replacement container; an actual cleanup
// failure retries cleanup; and an unrecoverable or mismatched redelivery reports uncertainty
// instead of empty success.
func (m *Manager) RemoveCommand(ctx context.Context, req RemoveRequest) (RemoveResult, error) {
	if !runIDRE.MatchString(req.RunID) {
		return RemoveResult{}, errors.New("a run container needs the run's id")
	}
	if req.CommandID == "" {
		return m.Remove(ctx, req.RunID, req.Collect)
	}
	if !runIDRE.MatchString(req.CommandID) {
		return RemoveResult{}, errors.New("run_container_remove needs a valid command id")
	}
	defer m.lockRun(req.RunID)()

	dir := m.removeReceiptsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return RemoveResult{}, fmt.Errorf("creating removal receipts directory: %w", err)
	}
	unlock, err := lockFile(ctx, filepath.Join(dir, req.CommandID+".lock"))
	if err != nil {
		return RemoveResult{}, err
	}
	defer unlock()

	now := m.now().UTC()
	server := canonicalServer(m.cfg.Server)
	recPath := filepath.Join(dir, req.CommandID+".json")

	rec, rerr := readRemoveRecord(recPath)
	switch {
	case rerr == nil:
		if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
			_ = os.Remove(recPath)
			if req.Redelivery {
				return uncertainRemove("local removal receipt expired")
			}
			// First delivery with a stale file of the same id: proceed below.
		} else if rec.Server != server || rec.CommandID != req.CommandID || rec.RunID != req.RunID || rec.Collect != req.Collect {
			return uncertainRemove("local removal receipt does not match this command's server, run, or scope")
		} else {
			switch rec.State {
			case removeStateCompleted:
				return replayRemoveResult(rec), nil
			case removeStateFailed:
				// Attempt 1 failed cleanup: verify no replacement generation took over before retrying.
				if cur := m.record(req.RunID); cur != nil && rec.HasGeneration && cur.st.Generation != rec.Generation {
					return uncertainRemove("a newer container generation replaced the one this removal targeted")
				}
			case removeStateStarted:
				cur := m.record(req.RunID)
				if cur == nil {
					return uncertainRemove("previous removal attempt did not finish recording its receipt and the container is absent")
				}
				if rec.HasGeneration && cur.st.Generation != rec.Generation {
					return uncertainRemove("a newer container generation replaced the one this removal targeted")
				}
			}
		}
	case !errors.Is(rerr, os.ErrNotExist):
		return uncertainRemove("local removal receipt is damaged or unreadable")
	default:
		// No receipt on disk.
		if req.Redelivery {
			cur := m.record(req.RunID)
			if cur == nil {
				return uncertainRemove("redelivered removal has no local receipt and the container is absent")
			}
			if !cur.st.CreatedAt.IsZero() && !req.CreatedAt.IsZero() && cur.st.CreatedAt.After(req.CreatedAt) {
				return uncertainRemove("redelivered removal has no local receipt and a newer container is present")
			}
		}
	}

	cur := m.record(req.RunID)
	base := removeRecord{
		Version:   removeReceiptVersion,
		Server:    server,
		CommandID: req.CommandID,
		RunID:     req.RunID,
		Collect:   req.Collect,
		State:     removeStateStarted,
		CreatedAt: now,
		ExpiresAt: m.removeReceiptExpiry(now, req.ExpiresAt),
	}
	if cur != nil {
		base.Container = cur.st.Container
		base.Generation = cur.st.Generation
		base.HasGeneration = true
	}
	if err := writeRemoveRecord(recPath, base); err != nil {
		m.cfg.Logf("runner: run %s: writing started removal receipt: %v", req.RunID, err)
	}

	res, kept, cpOutcome, err := m.removeLocked(ctx, req.RunID, req.Collect)
	if err != nil {
		base.State = removeStateFailed
		if werr := writeRemoveRecord(recPath, base); werr != nil {
			m.cfg.Logf("runner: run %s: writing failed removal receipt: %v", req.RunID, werr)
		}
		pruneRemoveReceipts(dir, now, maxRemoveReceipts, req.CommandID)
		return res, err
	}

	base.State = removeStateCompleted
	base.Container = res.Container
	if res.Generation != nil {
		base.Generation = *res.Generation
		base.HasGeneration = true
	}
	base.CheckoutKept = kept
	base.CheckpointOutcome = cpOutcome
	if cpOutcome == cpOutcomeSaved && res.Checkpoint != nil {
		base.Checkpoint = &removeCheckpointReceipt{
			CheckpointID: res.Checkpoint.CheckpointID,
			Head:         res.Checkpoint.Head,
			Files:        res.Checkpoint.Files,
			Delivery:     res.Checkpoint.Delivery,
		}
	}
	base.Transcripts = res.Transcripts
	if werr := writeRemoveRecord(recPath, base); werr != nil {
		m.cfg.Logf("runner: run %s: writing completed removal receipt: %v", req.RunID, werr)
	}
	pruneRemoveReceipts(dir, now, maxRemoveReceipts, req.CommandID)
	return res, nil
}
