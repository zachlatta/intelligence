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
func busPostData(to, kind, summary string, artifacts []string, body string) (busData, error) {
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
	wakesGrimm := to == ManagerName || (to == "all" && urgentKind(kind))
	if n := utf8.RuneCountInString(body); wakesGrimm && d.Summary == "" && n > MaxUnsummarizedPost {
		return d, badRequest("this post to grimm is %d characters, over the %d that may go without a summary, and it was not posted. "+
			"Add --summary \"<one line, at most %d characters>\": the manager's wakeup carries the summary and the full body stays on the bus (`%s show #N`). "+
			"Point at files with --artifact PATH[@commit] (repeatable) rather than pasting them.",
			n, MaxUnsummarizedPost, MaxResultSummary, busCmd)
	}
	return d, nil
}

// postRow is a worker's or the manager's bus post, with its summary, artifacts and optional reply_to.
func (s *Service) postRow(ctx context.Context, tx pgx.Tx, sess Session, sender, recipient, kind, body string, d busData, replyTo int64) (int64, error) {
	b, _ := json.Marshal(d)
	var parent *int64
	if replyTo > 0 {
		parent = &replyTo
	}
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body, data, reply_to, created_at)
		VALUES ($1, $2, 'bus', $3, $4, $5, $6, $7, $8, $9) RETURNING id`, sess.ID, sess.Account, sender, recipient, kind, body, b, parent, s.now()).Scan(&id)
	return id, err
}

// wakeDetail is what the manager's wakeup says about bus post #seq: the whole body when it is
// short and has no summary, otherwise the summary, the artifacts and where the full body is.
func wakeDetail(seq int64, sender, kind, body string, d busData, replyTo int64) string {
	return wakeDetailTo(seq, sender, "you", kind, body, d, replyTo)
}

func wakeDetailTo(seq int64, sender, to, kind, body string, d busData, replyTo int64) string {
	var b strings.Builder
	if replyTo > 0 {
		fmt.Fprintf(&b, "Bus #%d (reply to #%d) from **%s** to %s (%s): ", seq, replyTo, sender, to, kind)
	} else {
		fmt.Fprintf(&b, "Bus #%d from **%s** to %s (%s): ", seq, sender, to, kind)
	}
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

// busMessageText is one bus message in full, as bus show, bus read, bus thread and ctl result print it.
func busMessageText(id int64, at time.Time, from, to, kind, body string, d busData, replyTo int64) string {
	var b strings.Builder
	if replyTo > 0 {
		fmt.Fprintf(&b, "#%d %s %s -> %s [%s] (reply to #%d)\n", id, at.UTC().Format(time.RFC3339), from, to, kind, replyTo)
	} else {
		fmt.Fprintf(&b, "#%d %s %s -> %s [%s]\n", id, at.UTC().Format(time.RFC3339), from, to, kind)
	}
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
	var replyTo int64
	err = tx.QueryRow(ctx, `SELECT created_at, sender, recipient, kind, body, data, coalesce(reply_to, 0) FROM grimm_messages
		WHERE session_id = $1 AND channel = 'bus' AND id = $2`, session, id).Scan(&at, &from, &to, &kind, &body, &raw, &replyTo)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", refuse(404, "no bus message #%d in this session", id)
	}
	if err != nil {
		return "", err
	}
	var d busData
	_ = json.Unmarshal(raw, &d)
	return busMessageText(id, at, from, to, kind, body, d, replyTo), nil
}

type busMsgRow struct {
	id      int64
	at      time.Time
	from    string
	to      string
	kind    string
	body    string
	data    busData
	replyTo int64
}

func scanBusRows(rows pgx.Rows) ([]busMsgRow, error) {
	defer rows.Close()
	var list []busMsgRow
	for rows.Next() {
		var m busMsgRow
		var raw []byte
		if err := rows.Scan(&m.id, &m.at, &m.from, &m.to, &m.kind, &m.body, &raw, &m.replyTo); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(raw, &m.data)
		list = append(list, m)
	}
	return list, rows.Err()
}

// busThread returns the entire reply thread containing bus message #arg (walking up to its root
// and collecting all descendants) in chronological order.
func busThread(ctx context.Context, tx pgx.Tx, session, arg string) (string, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(arg), "#"), 10, 64)
	if err != nil || id <= 0 {
		return "", badRequest("bus thread <id>: the id is a bus message number, such as #12")
	}
	rows, err := tx.Query(ctx, `WITH RECURSIVE up(id, reply_to, depth) AS (
			SELECT id, reply_to, 0 FROM grimm_messages
			WHERE session_id = $1 AND channel = 'bus' AND id = $2
			UNION ALL
			SELECT m.id, m.reply_to, up.depth + 1
			FROM grimm_messages m JOIN up ON m.id = up.reply_to
			WHERE m.session_id = $1 AND m.channel = 'bus' AND up.depth < 64
		),
		root AS (
			SELECT id FROM up ORDER BY depth DESC LIMIT 1
		),
		tree(id, depth) AS (
			SELECT id, 0 FROM root
			UNION ALL
			SELECT m.id, tree.depth + 1
			FROM grimm_messages m JOIN tree ON m.reply_to = tree.id
			WHERE m.session_id = $1 AND m.channel = 'bus' AND tree.depth < 64
		)
		SELECT m.id, m.created_at, m.sender, m.recipient, m.kind, m.body, m.data, coalesce(m.reply_to, 0)
		FROM grimm_messages m
		JOIN (SELECT DISTINCT id FROM tree) t ON t.id = m.id
		ORDER BY m.id ASC`, session, id)
	if err != nil {
		return "", err
	}
	list, err := scanBusRows(rows)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "", refuse(404, "no bus message #%d in this session", id)
	}
	var b strings.Builder
	for i, m := range list {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(busMessageText(m.id, m.at, m.from, m.to, m.kind, m.body, m.data, m.replyTo))
	}
	return b.String(), nil
}

// busRead shows unread bus messages first (oldest-first), followed by recent earlier messages up
// to n (unless unreadOnly is true), and advances reader's cursor in grimm_bus_reads to the highest
// message id shown.
func (s *Service) busRead(ctx context.Context, tx pgx.Tx, sess Session, reader, forAgent string, n int, unreadOnly bool) (string, error) {
	n = max(1, min(n, 500))
	var lastID int64
	err := tx.QueryRow(ctx, `SELECT last_id FROM grimm_bus_reads WHERE session_id = $1 AND reader = $2`, sess.ID, reader).Scan(&lastID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var totalUnread int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM grimm_messages
		WHERE session_id = $1 AND channel = 'bus' AND id > $2
		  AND ($3 = '' OR recipient IN ($3, 'all') OR sender = $3)`, sess.ID, lastID, forAgent).Scan(&totalUnread); err != nil {
		return "", err
	}
	uRows, err := tx.Query(ctx, `SELECT id, created_at, sender, recipient, kind, body, data, coalesce(reply_to, 0)
		FROM grimm_messages
		WHERE session_id = $1 AND channel = 'bus' AND id > $2
		  AND ($3 = '' OR recipient IN ($3, 'all') OR sender = $3)
		ORDER BY id ASC LIMIT $4`, sess.ID, lastID, forAgent, n)
	if err != nil {
		return "", err
	}
	unread, err := scanBusRows(uRows)
	if err != nil {
		return "", err
	}
	var earlier []busMsgRow
	if !unreadOnly && len(unread) < n && lastID > 0 {
		rem := n - len(unread)
		eRows, err := tx.Query(ctx, `SELECT * FROM (
			SELECT id, created_at, sender, recipient, kind, body, data, coalesce(reply_to, 0)
			FROM grimm_messages
			WHERE session_id = $1 AND channel = 'bus' AND id <= $2
			  AND ($3 = '' OR recipient IN ($3, 'all') OR sender = $3)
			ORDER BY id DESC LIMIT $4
		) x ORDER BY id ASC`, sess.ID, lastID, forAgent, rem)
		if err != nil {
			return "", err
		}
		earlier, err = scanBusRows(eRows)
		if err != nil {
			return "", err
		}
	}
	if len(unread) == 0 && len(earlier) == 0 {
		if unreadOnly && lastID > 0 {
			return "(no unread messages)", nil
		}
		return "(the bus is empty)", nil
	}
	if len(unread) > 0 {
		maxShown := unread[len(unread)-1].id
		if maxShown > lastID {
			if _, err := tx.Exec(ctx, `INSERT INTO grimm_bus_reads (session_id, account_id, reader, last_id, updated_at)
				VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (session_id, reader) DO UPDATE
				SET last_id = GREATEST(grimm_bus_reads.last_id, EXCLUDED.last_id),
				    updated_at = EXCLUDED.updated_at`, sess.ID, sess.Account, reader, maxShown, s.now()); err != nil {
				return "", err
			}
		}
	}
	var b strings.Builder
	if len(unread) > 0 {
		fmt.Fprintf(&b, "== Unread (%d) ==\n", len(unread))
		for i, m := range unread {
			if i > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(busMessageText(m.id, m.at, m.from, m.to, m.kind, m.body, m.data, m.replyTo))
		}
		if more := totalUnread - len(unread); more > 0 {
			fmt.Fprintf(&b, "\n\n(%d more unread; run `%s read` again)", more, busCmd)
		}
	} else {
		b.WriteString("(no unread messages)")
	}
	if len(earlier) > 0 {
		b.WriteString("\n\n")
		fmt.Fprintf(&b, "== Earlier (%d) ==\n", len(earlier))
		for i, m := range earlier {
			if i > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(busMessageText(m.id, m.at, m.from, m.to, m.kind, m.body, m.data, m.replyTo))
		}
	}
	return b.String(), nil
}

// unansweredBusQuestions returns one-line reminders for open bus questions from live workers
// addressed to grimm or all that have no reply yet and are not already in the current wakeup batch.
func unansweredBusQuestions(ctx context.Context, tx pgx.Tx, session string, currentDetails []string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT m.id, m.sender, m.body, m.data
		FROM grimm_messages m
		LEFT JOIN grimm_workers w ON w.session_id = m.session_id AND w.name = m.sender
		WHERE m.session_id = $1 AND m.channel = 'bus' AND m.kind = 'question'
		  AND m.sender <> $2 AND m.recipient IN ($2, 'all')
		  AND coalesce(w.status, '') <> 'archived'
		  AND NOT EXISTS (
			SELECT 1 FROM grimm_messages r
			WHERE r.session_id = m.session_id AND r.channel = 'bus' AND r.reply_to = m.id
		  )
		ORDER BY m.id ASC LIMIT 10`, session, ManagerName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	joined := strings.Join(currentDetails, "\n")
	var out []string
	for rows.Next() {
		var id int64
		var sender, body string
		var raw []byte
		if err := rows.Scan(&id, &sender, &body, &raw); err != nil {
			return nil, err
		}
		if strings.Contains(joined, fmt.Sprintf("Bus #%d ", id)) {
			continue
		}
		var d busData
		_ = json.Unmarshal(raw, &d)
		line := d.Summary
		if line == "" {
			line = cut(oneLine(body), 160)
		}
		out = append(out, fmt.Sprintf("#%d from %s: %s (`%s thread #%d`)", id, sender, line, busCmd, id))
	}
	return out, rows.Err()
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
	var replyTo int64
	err := tx.QueryRow(ctx, `SELECT m.id, m.created_at, m.recipient, m.body, m.data, coalesce(m.reply_to, 0), w.turn_at FROM grimm_messages m
		JOIN grimm_workers w ON w.session_id = m.session_id AND w.name = m.sender
		WHERE m.session_id = $1 AND m.channel = 'bus' AND m.kind = 'result' AND m.sender = $2
		ORDER BY m.id DESC LIMIT 1`, session, w.Name).Scan(&id, &at, &to, &body, &raw, &replyTo, &turnAt)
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
	out := busMessageText(id, at, w.Name, to, "result", body, d, replyTo)
	if turnAt != nil && at.Before(*turnAt) {
		note := fmt.Sprintf("(bus result #%d is from before its current task; it has posted none since.", id)
		if w.LastResponse != "" {
			return note + " Its latest reply:)\n\n" + w.LastResponse + "\n\n(The earlier result:)\n\n" + out, nil
		}
		return note + ")\n\n" + out, nil
	}
	return out, nil
}
