package grimm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// MaxArtifacts bounds the --artifact flags on one post, and maxArtifactPath one artifact's path.
const (
	MaxArtifacts    = 20
	maxArtifactPath = 500
)

// Artifact is a file a bus post points at: a path in the session worktree (or a repository),
// optionally at a commit.
type Artifact struct {
	Path   string `json:"path"`
	Commit string `json:"commit,omitempty"`
}

func (a Artifact) String() string {
	if a.Commit == "" {
		return a.Path
	}
	return a.Path + "@" + a.Commit
}

// busData is what a bus row keeps in grimm_messages.data beside its full body.
type busData struct {
	Summary   string     `json:"summary,omitempty"`
	Artifacts []Artifact `json:"artifacts,omitempty"`
}

func (d busData) empty() bool { return d.Summary == "" && len(d.Artifacts) == 0 }

var commitRe = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)

// parseArtifact reads PATH[@commit]. The text after the last @ is a commit only when it looks
// like one, so a path such as node_modules/@scope/x stays whole.
func parseArtifact(s string) (Artifact, error) {
	s = strings.TrimSpace(s)
	a := Artifact{Path: s}
	if i := strings.LastIndex(s, "@"); i > 0 && commitRe.MatchString(s[i+1:]) {
		a = Artifact{Path: s[:i], Commit: strings.ToLower(s[i+1:])}
	}
	switch {
	case a.Path == "":
		return a, badRequest("--artifact is empty: pass a file path, as --artifact PATH[@commit]")
	case strings.ContainsAny(a.Path, "\r\n\t"):
		return a, badRequest("--artifact %q has a line break or tab: pass one file path per --artifact", a.Path)
	case len(a.Path) > maxArtifactPath:
		return a, badRequest("--artifact is longer than %d bytes", maxArtifactPath)
	}
	return a, nil
}

// busPostData checks a post's summary and artifacts. A post that wakes the manager carries its
// summary in place of the body, so one over MaxUnsummarizedPost characters needs a summary: it is
// refused with a hint rather than cut.
func busPostData(wakesManager bool, summary string, artifacts []string, body string) (busData, error) {
	var d busData
	d.Summary = strings.TrimSpace(summary)
	if strings.ContainsAny(d.Summary, "\r\n") {
		return d, badRequest("--summary is one line; put the detail in the message body")
	}
	if n := utf8.RuneCountInString(d.Summary); n > MaxResultSummary {
		return d, badRequest("--summary is %d characters; keep it to %d and put the detail in the message body or an --artifact file", n, MaxResultSummary)
	}
	if len(artifacts) > MaxArtifacts {
		return d, badRequest("at most %d --artifact flags on one post; list the rest in the body", MaxArtifacts)
	}
	for _, s := range artifacts {
		a, err := parseArtifact(s)
		if err != nil {
			return d, err
		}
		d.Artifacts = append(d.Artifacts, a)
	}
	if n := utf8.RuneCountInString(body); wakesManager && d.Summary == "" && n > MaxUnsummarizedPost {
		return d, badRequest("this post to grimm is %d characters, over the %d that may go without a summary, and it was not posted. "+
			"Add --summary \"<one line, at most %d characters>\": the manager's wakeup carries the summary and the full body stays on the bus (`%s show #N`). "+
			"Point at files with --artifact PATH[@commit] (repeatable) rather than pasting them.",
			n, MaxUnsummarizedPost, MaxResultSummary, busCmd)
	}
	return d, nil
}

// postRow is a worker's or the manager's bus post, with its summary and artifacts.
func (s *Service) postRow(ctx context.Context, tx pgx.Tx, sess Session, sender, recipient, kind, body string, d busData) (int64, error) {
	b, _ := json.Marshal(d)
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body, data, created_at)
		VALUES ($1, $2, 'bus', $3, $4, $5, $6, $7, $8) RETURNING id`, sess.ID, sess.Account, sender, recipient, kind, body, b, s.now()).Scan(&id)
	return id, err
}

// wakeDetail is what the manager's wakeup says about bus post #seq: the whole body when it is
// short and has no summary, otherwise the summary, the artifacts and where the full body is.
func wakeDetail(seq int64, sender, to, kind, body string, d busData) string {
	var b strings.Builder
	dest := "you"
	if to != "" && to != ManagerName {
		dest = to
	}
	fmt.Fprintf(&b, "Bus #%d from **%s** to %s (%s): ", seq, sender, dest, kind)
	if d.Summary == "" {
		b.WriteString(body)
	} else {
		b.WriteString(d.Summary)
	}
	if len(d.Artifacts) > 0 {
		b.WriteString("\n  Artifacts:")
		for _, a := range d.Artifacts {
			b.WriteString(" `" + a.String() + "`")
		}
	}
	if d.Summary != "" {
		fmt.Fprintf(&b, "\n  Full (%d characters): `%s show #%d`", utf8.RuneCountInString(body), busCmd, seq)
	}
	return b.String()
}

// urgentThreadNotice formats a worker's question or blocker as an un-folded inline notice in the
// human's thread, showing the kind, worker, bus id, summary/body and any artifacts.
func urgentThreadNotice(seq int64, sender, kind, body string, d busData) string {
	label := "Question"
	if kind == "blocker" {
		label = "Blocker"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**%s** from **%s** (bus #%d): ", label, sender, seq)
	if d.Summary == "" {
		b.WriteString(body)
	} else {
		b.WriteString(d.Summary)
	}
	if len(d.Artifacts) > 0 {
		b.WriteString("\nArtifacts:")
		for _, a := range d.Artifacts {
			b.WriteString(" `" + a.String() + "`")
		}
	}
	if d.Summary != "" {
		fmt.Fprintf(&b, "\nFull (%d characters): `%s show #%d`", utf8.RuneCountInString(body), busCmd, seq)
	}
	return b.String()
}

func urgentNoticeData(seq int64, sender, kind string) map[string]any {
	data := map[string]any{"busId": seq, "kind": kind, "worker": sender}
	if kind == "blocker" {
		data["level"] = "error"
	}
	return data
}

// busMessageText is one bus message in full, as bus show and ctl result print it.
func busMessageText(id int64, at time.Time, from, to, kind, body string, d busData) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %s %s -> %s [%s]\n", id, at.UTC().Format(time.RFC3339), from, to, kind)
	b.WriteString(withData(body, d))
	return b.String()
}

// withData is a body with its summary and artifacts above it.
func withData(body string, d busData) string {
	var b strings.Builder
	if d.Summary != "" {
		fmt.Fprintf(&b, "summary: %s\n", d.Summary)
	}
	if len(d.Artifacts) > 0 {
		b.WriteString("artifacts:\n")
		for _, a := range d.Artifacts {
			fmt.Fprintf(&b, "- %s\n", a)
		}
	}
	if !d.empty() {
		b.WriteString("\n")
	}
	b.WriteString(body)
	return b.String()
}

// busShow is one bus message of the session, in full.
func busShow(ctx context.Context, tx pgx.Tx, session, arg string) (string, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(arg), "#"), 10, 64)
	if err != nil || id <= 0 {
		return "", badRequest("bus show <id>: the id is a bus message number, such as #12")
	}
	var at time.Time
	var from, to, kind, body string
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT created_at, sender, recipient, kind, body, data FROM grimm_messages
		WHERE session_id = $1 AND channel = 'bus' AND id = $2`, session, id).Scan(&at, &from, &to, &kind, &body, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", refuse(404, "no bus message #%d in this session", id)
	}
	if err != nil {
		return "", err
	}
	var d busData
	_ = json.Unmarshal(raw, &d)
	return busMessageText(id, at, from, to, kind, body, d), nil
}

// workerResult is what `ctl result` prints: the worker's newest bus result, with its summary,
// artifacts and full body, or its final reply when it has posted none. A bus result from before
// the worker's current task is shown with a note, beside the final reply.
func workerResult(ctx context.Context, tx pgx.Tx, session string, w Worker) (string, error) {
	var id int64
	var at time.Time
	var turnAt *time.Time
	var to, body string
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT m.id, m.created_at, m.recipient, m.body, m.data, w.turn_at FROM grimm_messages m
		JOIN grimm_workers w ON w.session_id = m.session_id AND w.name = m.sender
		WHERE m.session_id = $1 AND m.channel = 'bus' AND m.kind = 'result' AND m.sender = $2
		ORDER BY m.id DESC LIMIT 1`, session, w.Name).Scan(&id, &at, &to, &body, &raw, &turnAt)
	if errors.Is(err, pgx.ErrNoRows) {
		if w.LastResponse == "" {
			return "(" + w.Name + " has no result or reply yet; it is " + w.Status + ")", nil
		}
		return w.LastResponse, nil
	}
	if err != nil {
		return "", err
	}
	var d busData
	_ = json.Unmarshal(raw, &d)
	out := busMessageText(id, at, w.Name, to, "result", body, d)
	if turnAt != nil && at.Before(*turnAt) {
		note := fmt.Sprintf("(bus result #%d is from before its current task; it has posted none since.", id)
		if w.LastResponse != "" {
			return note + " Its latest reply:)\n\n" + w.LastResponse + "\n\n(The earlier result:)\n\n" + out, nil
		}
		return note + ")\n\n" + out, nil
	}
	return out, nil
}
