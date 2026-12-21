package runner

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// Archived Codex rollouts (README, Run containers, Agent transcripts). Codex archives a session by
// moving its rollout, under the same name, from ~/.codex/sessions/YYYY/MM/DD to a flat
// ~/.codex/archived_sessions, and unarchives it back to the day its name gives. A worker whose
// session was archived before a checkpoint copy would otherwise leave no transcript. Each regular,
// strictly named archived rollout is copied to the one place the run's copy of that rollout has
// whether live or archived: the run's own sessions folder, in its name's day (or where an earlier
// copy of it already is), so the server keeps one row for it and the host's ingest reads it as it
// reads a live one.

// codexArchivedDir is the way from HOME to Codex's archived rollouts.
var codexArchivedDir = []string{".codex", "archived_sessions"}

// codexRolloutName is a Codex rollout's file name: rollout-<local time>-<lower-case UUID>.jsonl.
var codexRolloutName = regexp.MustCompile(`^rollout-(\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2})-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.jsonl$`)

// codexRolloutDay is the YYYY/MM/DD directory a rollout named name is in under sessions (Codex
// files it by the time in its name), "" for a name that is not a rollout's with a real date and
// clock time.
func codexRolloutDay(name string) string {
	m := codexRolloutName.FindStringSubmatch(name)
	if m == nil {
		return ""
	}
	t, err := time.Parse("2006-01-02T15-04-05", m[1])
	if err != nil {
		return ""
	}
	return t.Format("2006/01/02")
}

// codexRunDir is the run's own Codex sessions folder, relative to the host's transcript directory.
func codexRunDir(runID string) string { return path.Join(".codex/sessions", TranscriptPrefix(runID)) }

// copyCodexArchived copies home's archived Codex rollouts into dest, within lim, and returns what
// it copied, in name order. It follows no symlink in home, copies only regular files with one link,
// and leaves out, saying how many, a rollout a live one (by name, in live) has this copy too, one
// with copies in more than one day already, and one over a limit. Errors never name a session.
func copyCodexArchived(home, dest, runID string, live map[string]bool, lim transcriptLimits) ([]TranscriptFile, error) {
	fd, err := openHomeDir(home, codexArchivedDir)
	if err != nil {
		return nil, fmt.Errorf("opening the archived Codex rollouts: %w", err)
	}
	if fd < 0 {
		return nil, nil
	}
	dir := os.NewFile(uintptr(fd), "archived_sessions")
	defer func() { _ = dir.Close() }()
	var names []string
	for {
		batch, err := dir.Readdirnames(512)
		for _, n := range batch {
			if codexRolloutDay(n) != "" {
				names = append(names, n)
			}
		}
		if errors.Is(err, io.EOF) || (err == nil && len(batch) == 0) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("listing the archived Codex rollouts: %w", err)
		}
	}
	slices.Sort(names)

	var root *os.Root
	defer func() {
		if root != nil {
			_ = root.Close()
		}
	}()
	var out []TranscriptFile
	var errs []error
	var alsoLive, twice, over, notExtended, empty int
	room := lim.copy
	base := codexRunDir(runID)
	for _, name := range names {
		if live[name] {
			alsoLive++
			continue
		}
		// The rollout's copy, wherever an earlier one of it is (a live rollout's day directory is
		// the one its name gives, but the copy follows it even if not), else in its name's day.
		to := path.Join(base, codexRolloutDay(name), name)
		earlier, _ := filepath.Glob(filepath.Join(dest, filepath.FromSlash(base), "*", "*", "*", name))
		if len(earlier) > 1 {
			twice++
			continue
		}
		if len(earlier) == 1 {
			rel, err := filepath.Rel(dest, earlier[0])
			if err != nil {
				errs = append(errs, err)
				continue
			}
			to = filepath.ToSlash(rel)
		}
		in, size, err := openRegularAt(int(dir.Fd()), name)
		if err != nil {
			errs = append(errs, fmt.Errorf("opening an archived Codex rollout: %w", err))
			continue
		}
		if in == nil {
			continue // a symlink, FIFO, directory or hard link: not a rollout Codex archived
		}
		if size == 0 { // no session: never published as one
			_ = in.Close()
			empty++
			continue
		}
		if size > lim.file || size > room {
			_ = in.Close()
			over++
			continue
		}
		if root == nil {
			if root, err = os.OpenRoot(dest); err != nil {
				_ = in.Close()
				return out, errors.Join(append(errs, err)...)
			}
		}
		if len(earlier) == 1 {
			// The earlier copy stays unless this is it, or it grown longer.
			ok, err := extendsCopy(root, to, in, size)
			if err != nil {
				_ = in.Close()
				errs = append(errs, fmt.Errorf("comparing an archived Codex rollout with its earlier copy: %w", err))
				continue
			}
			if !ok {
				_ = in.Close()
				notExtended++
				continue
			}
		}
		n, sha, err := writeInRoot(root, base, to, in, size)
		_ = in.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("copying an archived Codex rollout: %w", err))
			continue
		}
		room -= n
		out = append(out, TranscriptFile{Provider: "codex", SessionID: name[:len(name)-len(".jsonl")], Path: to, Bytes: n, SHA256: sha})
	}
	if alsoLive > 0 {
		errs = append(errs, fmt.Errorf("%d archived Codex rollout(s) left out: a live rollout has the same name", alsoLive))
	}
	if twice > 0 {
		errs = append(errs, fmt.Errorf("%d archived Codex rollout(s) left out: copies of it are already in more than one day", twice))
	}
	if over > 0 {
		errs = append(errs, fmt.Errorf("%d archived Codex rollout(s) left out: over the file or copy limit", over))
	}
	if empty > 0 {
		errs = append(errs, fmt.Errorf("%d archived Codex rollout(s) left out: empty", empty))
	}
	if notExtended > 0 {
		errs = append(errs, fmt.Errorf("%d archived Codex rollout(s) left out: shorter than, or different from, the run's earlier copy, which is kept", notExtended))
	}
	return out, errors.Join(errs...)
}

// extendsCopy says whether in, size bytes from its start, is the earlier copy at name in root or
// that copy grown: every byte of the copy, then perhaps more. An empty, shorter or different file
// does not. The copy is opened without following a symlink at its name (one that is not a regular
// file is not a copy to extend). It reads at most the copy's size of each, and leaves in at its
// start.
func extendsCopy(root *os.Root, name string, in *os.File, size int64) (bool, error) {
	old, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	defer func() { _ = old.Close() }()
	st, err := old.Stat()
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() || st.Size() > size {
		return false, nil
	}
	same, err := sameBytes(old, in, st.Size())
	if err != nil {
		return false, err
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	return same, nil
}

// sameBytes says whether a and b both hold the same n bytes next.
func sameBytes(a, b io.Reader, n int64) (bool, error) {
	var ba, bb [32 << 10]byte
	for n > 0 {
		k := int(min(n, int64(len(ba))))
		if _, err := io.ReadFull(a, ba[:k]); err != nil {
			return false, nil // the copy changed under the read: not one to replace
		}
		if _, err := io.ReadFull(b, bb[:k]); err != nil {
			return false, nil
		}
		if !bytes.Equal(ba[:k], bb[:k]) {
			return false, nil
		}
		n -= int64(k)
	}
	return true, nil
}
