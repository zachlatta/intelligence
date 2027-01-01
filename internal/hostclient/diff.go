package hostclient

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// Diffs. Each git workspace's diff (against its base, with uncommitted and untracked changes, as
// the daemon parses it) goes up the stream when it changed, one workspace per frame. Reading a
// diff runs git, so a workspace's is read again only when its diff stat, branch or directory
// moved, or while an agent in it works (and once after, for its last edits).

// WorkspaceDiff is one workspace's diff. With Error the daemon could not read it (Files is empty);
// with TooLarge the daemon gave up on it whole. A file too big to send keeps its counts but loses
// its hunks (status too_large).
type WorkspaceDiff struct {
	WorkspaceID string           `json:"workspaceId"`
	Directory   string           `json:"directory"`
	CollectedAt time.Time        `json:"collectedAt"`
	Error       string           `json:"error,omitempty"`
	TooLarge    bool             `json:"tooLarge,omitempty"`
	Additions   int              `json:"additions"`
	Deletions   int              `json:"deletions"`
	Files       []paseo.DiffFile `json:"files"`
}

const (
	maxDiffBytes = 2 << 20 // a workspace's files, as JSON; the biggest lose their hunks past this
	maxDiffLine  = 4 << 10 // a line is cut after this many bytes
	cutMark      = "\n[cut]"
)

// DiffSync sends each git workspace's diff when it changes.
type DiffSync struct {
	Read func(ctx context.Context, cwd string) (paseo.CheckoutDiff, error)
	Send func(ctx context.Context, d WorkspaceDiff) error
	Now  func() time.Time

	mu      sync.Mutex
	sent    map[string][32]byte // what the server has: each workspace's diff, hashed
	stat    map[string]string   // each workspace's diff stat when its diff was last read
	working map[string]bool     // an agent worked in it when its diff was last read
}

// Reset forgets what the server has (a new stream), so the next Sync sends every diff.
func (s *DiffSync) Reset() {
	s.mu.Lock()
	s.sent, s.stat, s.working = nil, nil, nil
	s.mu.Unlock()
}

// Sync reads the diffs of snap's git workspaces that may have changed, every one an agent works in
// among them, and sends those that did: the fallback that catches what the daemon's diff stat
// missed. A read that fails for want of the daemon is returned, and that workspace is read again
// next time.
func (s *DiffSync) Sync(ctx context.Context, snap PaseoStatus) error {
	return s.sync(ctx, snap, func(string) bool { return true })
}

// SyncChanged is Sync for what a report or an edit shows: it reads a workspace an agent works in
// only when the agent's transcript showed it editing (edited, by agent id). The rest are read as
// Sync reads them: when their diff stat, branch or directory moved, and once after their agent
// stops. A host stores a report about once a second while agents work, and a diff runs git in the
// daemon: reading every busy workspace after each report kept the daemon busy with diffs.
func (s *DiffSync) SyncChanged(ctx context.Context, snap PaseoStatus, edited map[string]bool) error {
	editing := map[string]bool{}
	for _, a := range snap.Agents {
		if edited[a.ID] {
			editing[a.WorkspaceID] = true
		}
	}
	return s.sync(ctx, snap, func(workspaceID string) bool { return editing[workspaceID] })
}

// sync reads each git workspace whose diff may have changed: one never sent, one whose stat moved,
// one whose agent just stopped, and one an agent works in when reread says so.
func (s *DiffSync) sync(ctx context.Context, snap PaseoStatus, reread func(workspaceID string) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !snap.Connected {
		return nil
	}
	if s.sent == nil {
		s.sent, s.stat, s.working = map[string][32]byte{}, map[string]string{}, map[string]bool{}
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	busy := map[string]bool{}
	for _, a := range snap.Agents {
		if working(a.Status) {
			busy[a.WorkspaceID] = true
		}
	}
	present := map[string]bool{}
	var errs []error
	for _, w := range snap.Workspaces {
		if err := ctx.Err(); err != nil {
			// the pass is out of time: the rest wait for the next one (and what is gone is not
			// forgotten from a pass that did not see every workspace)
			return errors.Join(append(errs, err)...)
		}
		if w.Branch == "" || w.Directory == "" {
			continue // not a git checkout
		}
		present[w.ID] = true
		stat := fmt.Sprint(w.Directory, "\x00", w.Branch, "\x00", w.Dirty, w.Additions, w.Deletions)
		stopped := s.working[w.ID] && !busy[w.ID] // one more read catches the agent's last edits
		if _, ok := s.sent[w.ID]; ok && s.stat[w.ID] == stat && !stopped && !(busy[w.ID] && reread(w.ID)) {
			if busy[w.ID] {
				s.working[w.ID] = true // so it is read once after its agent stops
			}
			continue
		}
		d, err := s.Read(ctx, w.Directory)
		var refused *paseo.CheckoutError
		if err != nil && !errors.As(err, &refused) {
			errs = append(errs, fmt.Errorf("%s: %w", w.ID, err))
			continue
		}
		wd := WorkspaceDiff{WorkspaceID: w.ID, Directory: w.Directory, CollectedAt: now(), TooLarge: d.TooLarge,
			Files: fitDiff(d.Files)}
		if refused != nil {
			wd.Error = refused.Message
		}
		for _, f := range wd.Files {
			wd.Additions += f.Additions
			wd.Deletions += f.Deletions
		}
		key := wd
		key.CollectedAt = time.Time{}
		b, _ := json.Marshal(key)
		sum := sha256.Sum256(b)
		if old, ok := s.sent[w.ID]; !ok || old != sum {
			if err := s.Send(ctx, wd); err != nil {
				return err
			}
			s.sent[w.ID] = sum
		}
		s.stat[w.ID], s.working[w.ID] = stat, busy[w.ID]
	}
	for id := range s.sent {
		if !present[id] {
			delete(s.sent, id)
			delete(s.stat, id)
			delete(s.working, id)
		}
	}
	return errors.Join(errs...)
}

func working(status string) bool { return status == "running" || status == "initializing" }

// fitDiff is files with long lines cut and, while they are over maxDiffBytes as JSON, the
// biggest files' hunks dropped. It never returns nil.
func fitDiff(files []paseo.DiffFile) []paseo.DiffFile {
	out := make([]paseo.DiffFile, len(files))
	size := make([]int, len(files))
	total := 0
	for i, f := range files {
		hunks := make([]paseo.DiffHunk, len(f.Hunks))
		for j, h := range f.Hunks {
			h.Lines = slices.Clone(h.Lines)
			for k := range h.Lines {
				h.Lines[k].Content = cutAt(h.Lines[k].Content, maxDiffLine)
			}
			hunks[j] = h
		}
		f.Hunks = hunks
		out[i] = f
		b, _ := json.Marshal(f)
		size[i] = len(b)
		total += len(b)
	}
	order := make([]int, len(out))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(size[b], size[a]) })
	for _, i := range order {
		if total <= maxDiffBytes {
			break
		}
		if len(out[i].Hunks) == 0 {
			continue
		}
		out[i].Hunks, out[i].Status = []paseo.DiffHunk{}, "too_large"
		b, _ := json.Marshal(out[i])
		total -= size[i] - len(b)
	}
	return out
}

// CheckoutDiff reads the diff of the checkout at cwd on the current connection.
func (w *Watcher) CheckoutDiff(ctx context.Context, cwd string) (paseo.CheckoutDiff, error) {
	c := w.current()
	if c == nil {
		return paseo.CheckoutDiff{}, errNoDaemon
	}
	return c.CheckoutDiff(ctx, cwd)
}

// cutAt is s cut after n bytes (at a character boundary), marked as cut.
func cutAt(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := n
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i] + cutMark
}
