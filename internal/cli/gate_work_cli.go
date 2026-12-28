package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// The CLI's side of V1 gate verdicts (workflow/gate_work.go): what it reads of a run's work.

// maxReport bounds a report a verdict is on.
const maxReport = 32 << 20

// readGateWork reads the work in dir and the named report ("" for none). What it cannot read of the
// checkout it leaves out, and the server says what to do if the run needs it. release is the commit a gate
// passed on that work is evidence of to a release (workflow/release_evidence.go): the very one the work
// was read at, nil when anything is uncommitted, the report included, or dir is in no checkout.
func readGateWork(ctx context.Context, dir, report string) (w *workflow.GateWork, release *workflow.SignoffChange, err error) {
	w = &workflow.GateWork{}
	git := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", w.Dir}, args...)...).Output()
		return string(out), err
	}
	reportPath := ""
	if report != "" {
		reportPath = report
		if !filepath.IsAbs(reportPath) {
			reportPath = filepath.Join(dir, reportPath)
		}
		sum, at, err := hashReport(reportPath)
		if err != nil {
			return nil, nil, fmt.Errorf("--report %s: %w", report, err)
		}
		w.Report, w.ReportName, w.ReportAt = sum, report, at.Unix()
	}
	if w.Dir = gitTop(ctx, dir); w.Dir == "" {
		return w, nil, nil
	}
	head, err := git("log", "-1", "--format=%H %ct")
	if err != nil {
		return w, nil, nil
	}
	sha, at, _ := strings.Cut(strings.TrimSpace(head), " ")
	status, err := git("status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return w, nil, nil
	}
	if w.HeadAt, err = strconv.ParseInt(at, 10, 64); err != nil {
		return w, nil, nil
	}
	if log, err := git("log", "-g", "-n", strconv.Itoa(workflow.MaxWorkChanges), "--date=unix", "--format=%H %gd", "HEAD"); err == nil {
		w.Changes = reflogChanges(log)
	}
	w.Uncommitted = countChanges(status, w.Dir, reportPath)
	if n, err := git("rev-list", "--count", "refs/remotes/origin/"+cmp.Or(originDefault(ctx, w.Dir), "main")+"..HEAD"); err == nil {
		if ahead, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			w.Ahead = &ahead
		}
	}
	// All of the above is of one commit only when it is still checked out.
	if again, err := git("rev-parse", "--verify", "HEAD"); err == nil && strings.TrimSpace(again) == sha {
		w.Head = sha
		if status == "" && commitRe.MatchString(sha) {
			release = &workflow.SignoffChange{Head: sha}
		}
	}
	return w, release, nil
}

// reflogChanges are the times in a reflog, listed as "<commit> HEAD@{<Unix seconds>}" newest first, at
// which HEAD went to another commit. It keeps the commits a later amend or rebase replaced.
func reflogChanges(log string) []int64 {
	var out []int64
	lines := strings.Split(strings.TrimSpace(log), "\n")
	for i, l := range lines {
		sha, ref, _ := strings.Cut(l, " ")
		if i+1 < len(lines) && strings.HasPrefix(lines[i+1], sha+" ") {
			continue // a stash or a checkout of the same commit
		}
		_, at, _ := strings.Cut(strings.TrimSuffix(ref, "}"), "@{")
		if t, err := strconv.ParseInt(at, 10, 64); err == nil {
			out = append(out, t)
		}
	}
	return out
}

// countChanges counts the entries of git status --porcelain -z output for the checkout at top, but
// for the report itself, which a verdict on it covers.
func countChanges(status, top, report string) int {
	skip := ""
	if report != "" {
		if p, err := filepath.EvalSymlinks(report); err == nil {
			report = p
		}
		if rel, err := filepath.Rel(top, report); err == nil {
			skip = filepath.ToSlash(rel)
		}
	}
	n := 0
	entries := strings.Split(status, "\x00")
	for i := 0; i < len(entries); i++ {
		s := entries[i]
		if len(s) < 4 {
			continue
		}
		if s[0] == 'R' || s[0] == 'C' {
			i++ // a rename's old path is an entry of its own
		}
		if s[3:] != skip {
			n++
		}
	}
	return n
}

// hashReport is the SHA-256 of the report at path and when it was last changed.
func hashReport(path string) (string, time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", time.Time{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", time.Time{}, err
	}
	if !info.Mode().IsRegular() {
		return "", time.Time{}, errors.New("is not a file")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxReport+1))
	switch {
	case err != nil:
		return "", time.Time{}, err
	case n == 0:
		return "", time.Time{}, errors.New("is empty")
	case n > maxReport:
		return "", time.Time{}, fmt.Errorf("is over %d MiB", maxReport>>20)
	}
	return hex.EncodeToString(h.Sum(nil)), info.ModTime(), nil
}
