package workflow

import (
	"fmt"
	"strings"
	"time"
)

// GateWork is a V1 run's work as the CLI reads it where a next, skip, done or review runs: the
// commit checked out there, and the report the command names. A verdict is on exactly one of them.
type GateWork struct {
	Dir         string  `json:"dir,omitempty"`         // the top of the checkout
	Head        string  `json:"head,omitempty"`        // its commit; "" outside a checkout, or when it could not be read
	HeadAt      int64   `json:"headAt,omitempty"`      // when that commit was made (Unix seconds)
	Changes     []int64 `json:"changes,omitempty"`     // when the checkout went to another commit, newest first (its reflog, Unix seconds)
	Ahead       *int    `json:"ahead,omitempty"`       // its commits that origin's branch lacks; nil with no origin to compare with
	Uncommitted int     `json:"uncommitted,omitempty"` // tracked edits and new files Git does not ignore, but for the report
	Report      string  `json:"report,omitempty"`      // the SHA-256 of the report named with --report
	ReportName  string  `json:"reportName,omitempty"`  // as the command named it
	ReportAt    int64   `json:"reportAt,omitempty"`    // when the file was last changed (Unix seconds)
}

// What a verdict is on (gate_attestations.work).
const (
	workCommit = "commit"
	workReport = "report"
)

// MaxWorkChanges bounds the changes of a checkout a move tells of, the newest.
const MaxWorkChanges = 500

// boundWork is the work a verdict is on: a commit, or a report's text.
type boundWork struct {
	kind, sha, report string
	done              time.Time   // when it was last changed
	changes           []time.Time // a commit: each time the checkout is known to have changed, at least when it was made
}

func (w boundWork) on() string { return verdict{work: w.kind, sha: w.sha, report: w.report}.on() }

// bind is the work w stands for, or why it stands for none and what to do about it. The run's own
// commits come first: with some, the work is the commit, whatever report is named.
func (w GateWork) bind() (boundWork, string) {
	switch {
	case w.Dir != "" && w.Head == "":
		return boundWork{}, "Git could not read this checkout's commit and changes, or a commit was made meanwhile. See what git status says there, and run this again."
	case w.Head != "" && w.Uncommitted > 0:
		return boundWork{}, fmt.Sprintf("the worktree has %d uncommitted %s (tracked edits, or new files Git does not ignore), and a verdict is on committed work. "+
			"Commit what belongs to the work, have Git ignore or remove the rest, and run this again.", w.Uncommitted, plural(w.Uncommitted, "change", "changes"))
	case w.Head != "" && (w.Ahead == nil || *w.Ahead > 0):
		b := boundWork{kind: workCommit, sha: w.Head, done: time.Unix(w.HeadAt, 0), changes: []time.Time{time.Unix(w.HeadAt, 0)}}
		for _, at := range w.Changes {
			b.changes = append(b.changes, time.Unix(at, 0))
		}
		return b, ""
	case w.Report != "":
		return boundWork{kind: workReport, sha: w.Report, report: w.ReportName, done: time.Unix(w.ReportAt, 0)}, ""
	}
	return boundWork{}, "this checkout has no commits of the run's own, so the verdict is on the text of the run's report: add --report <file>, the file that says what the run found, did or proposes (write one if there is none)."
}

// workReportName is w's report name, checked as the move's other text is.
func workReportName(w *GateWork) string {
	if w == nil {
		return ""
	}
	return w.ReportName
}

func validGateWork(w *GateWork) error {
	if w == nil {
		return nil
	}
	if (w.Head != "" && !commitRe.MatchString(w.Head)) || (w.Report != "" && !sha256Re.MatchString(w.Report)) || w.Uncommitted < 0 ||
		(w.Ahead != nil && *w.Ahead < 0) || len(w.Changes) > MaxWorkChanges || len(w.ReportName) > 1000 || strings.ContainsAny(w.ReportName, "\r\n") {
		return bad("the work is not as the CLI reads it: run intelligence workflow in the run's worktree.")
	}
	return nil
}
