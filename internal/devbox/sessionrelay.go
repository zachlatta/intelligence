package devbox

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbox"
)

// How a burst devbox's agent session files reach a permanent host without a PDW key on the box
// (deploy/devbox/README.md, Session uploads; the hosts' sides are internal/hostclient/sessionrelay.go
// and sessioncollect.go). The box sends each file, whole, with its own host key; it is kept here sealed,
// as a run's handover is, until the one permanent host that collects the box's sessions has it on disk
// and says so. A file that has grown is sent again and replaces the shorter one. The box also lists the
// files it has, against which its copies are counted before its wipe (relayed).

const (
	sessionChunk = 1 << 20
	// collectorFresh is how long ago a permanent host may last have asked for session files for boxes to
	// wait for it at their end; past it, the account is as one that no host collects for.
	collectorFresh = 24 * time.Hour
	// collectorGone is how long a box's host may not ask before another permanent host takes the box over:
	// well inside UploadRetryMargin, and longer than a host client's restart.
	collectorGone = 5 * time.Minute
	// sessionUploadAbandoned is how long a copy may take to arrive, and sessionCopyKeep how long one that
	// no host collected is kept after its box is gone.
	sessionUploadAbandoned = time.Hour
	sessionCopyKeep        = 7 * 24 * time.Hour
	// maxCollect is the most copies one answer to a collecting host names.
	maxCollect = 1000
)

// SessionRelay keeps devboxes' session files on their way to a permanent host.
type SessionRelay struct {
	DB  *pgxpool.Pool
	Box *secretbox.Box
	Now func() time.Time
}

// RelayRefusal is why a host may not do what it asked, with the HTTP status that says so.
type RelayRefusal struct {
	Status int
	Msg    string
}

func (r *RelayRefusal) Error() string { return r.Msg }

func refuse(status int, format string, args ...any) error {
	return &RelayRefusal{status, fmt.Sprintf(format, args...)}
}

var (
	sessionSumRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	copyIDRE     = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

func checkSessionFile(boxID string, f hostclient.SessionFile) error {
	if _, err := runner.BoxSessionPath(boxID, f.Kind, f.Path); err != nil {
		return refuse(http.StatusBadRequest, "%s", err)
	}
	if f.Bytes <= 0 || !sessionSumRE.MatchString(f.SHA256) {
		return refuse(http.StatusBadRequest, "a session file needs its size and checksum")
	}
	if f.Bytes > runner.MaxBoxSessionFile {
		return refuse(http.StatusRequestEntityTooLarge, "the session file is over the size limit")
	}
	return nil
}

// hostOf is true of a host h (hosts) that is in use and has a key of the account that sql names.
func hostOf(account string) string {
	return "h.archived_at IS NULL AND EXISTS (SELECT 1 FROM host_keys k WHERE k.host = h.name AND k.account_id = " + account + ")"
}

// permanentHost is true of one that may collect: it stays, so what it has is kept.
func permanentHost(account string) string {
	return "NOT h.ephemeral AND NOT h.intermittent AND " + hostOf(account)
}

type rowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// collectsSessions says whether a permanent host of the account collects its boxes' session files.
func collectsSessions(ctx context.Context, q rowQuerier, account int64, now time.Time) (on bool, err error) {
	err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM burst_session_collectors c JOIN hosts h ON h.name = c.host
		WHERE c.account_id = $1 AND c.asked_at > $2 AND `+permanentHost("$1")+`)`, account, now.Add(-collectorFresh)).Scan(&on)
	return on, err
}

// activeBox is the id of the devbox that host is, while it may still send its sessions. In a transaction,
// with lock "FOR SHARE OF d", its teardown goes no further until that ends (loadSaving).
func activeBox(ctx context.Context, q rowQuerier, account int64, host, lock string) (id string, err error) {
	err = q.QueryRow(ctx, `SELECT d.id::text FROM devbox_instances d JOIN hosts h ON h.name = d.host_name AND h.ephemeral
		WHERE d.account_id = $1 AND d.host_name = $2 AND d.state IN ('provisioning', 'bootstrapping', 'verifying', 'ready', 'draining')
			AND `+hostOf("$1")+` ORDER BY d.created_at DESC LIMIT 1 `+lock, account, host).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", refuse(http.StatusForbidden, "only an active burst devbox may send its session files")
	}
	return id, err
}

func lockBoxSessions(ctx context.Context, tx pgx.Tx, boxID string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('devbox sessions ' || $1, 0))", boxID)
	return err
}

type sessionKey struct{ kind, path string }

// boxSessions is what is here of a box's files: for each, its size for the box's limits (its largest
// copy, one under way included), its collected copy and the whole one that waits.
type boxSessions map[sessionKey]*sessionState

type sessionState struct {
	bytes       int64
	saved, held hostclient.SessionFile
}

func loadBoxSessions(ctx context.Context, tx pgx.Tx, boxID string) (boxSessions, error) {
	rows, err := tx.Query(ctx, `SELECT kind, path, bytes, sha256, stored_at IS NOT NULL, collected_at IS NOT NULL
		FROM burst_session_copies WHERE instance_id = $1`, boxID)
	if err != nil {
		return nil, err
	}
	have := boxSessions{}
	var f hostclient.SessionFile
	var stored, collected bool
	_, err = pgx.ForEachRow(rows, []any{&f.Kind, &f.Path, &f.Bytes, &f.SHA256, &stored, &collected}, func() error {
		k := sessionKey{f.Kind, f.Path}
		if have[k] == nil {
			have[k] = &sessionState{}
		}
		e := have[k]
		e.bytes = max(e.bytes, f.Bytes)
		switch {
		case collected:
			e.saved = f
		case stored:
			e.held = f
		}
		return nil
	})
	return have, err
}

// states is what the server says of each of files, offered in this order: how far the copy it has is, or
// whether it wants one, or refuses it as a bad name or over a limit of the box's. A longer copy is as good.
func (h boxSessions) states(boxID string, files []hostclient.SessionFile) []string {
	n, total := len(h), int64(0)
	for _, e := range h {
		total += e.bytes
	}
	out := make([]string, len(files))
	for i, f := range files {
		covers := func(c hostclient.SessionFile) bool { return c.Bytes > f.Bytes || c == f }
		e, more := h[sessionKey{f.Kind, f.Path}], 0
		if e == nil {
			e, more = &sessionState{}, 1
		}
		grow := max(f.Bytes-e.bytes, 0)
		switch {
		case checkSessionFile(boxID, f) != nil:
			out[i] = hostclient.SessionRefused
		case covers(e.held): // the newest there is, so it is what must be collected
			out[i] = hostclient.SessionHeld
		case covers(e.saved):
			out[i] = hostclient.SessionSaved
		case n+more > runner.MaxBoxSessionFiles || total+grow > runner.MaxBoxSessionBytes:
			out[i] = hostclient.SessionRefused
		default:
			out[i] = hostclient.SessionWanted
			n, total = n+more, total+grow
		}
	}
	return out
}

// Offer notes the files that the devbox host has, and says of each whether to send it, or how far the copy
// sent is. On is false when nothing would collect them, and then the box sends none.
func (s *SessionRelay) Offer(ctx context.Context, account int64, host string, l hostclient.SessionList) (o hostclient.SessionOffer, _ error) {
	boxID, err := activeBox(ctx, s.DB, account, host, "")
	if err != nil {
		return o, err
	}
	if o.On, err = collectsSessions(ctx, s.DB, account, s.Now()); err != nil || !o.On {
		return o, err
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		have, err := loadBoxSessions(ctx, tx, boxID)
		if err != nil {
			return err
		}
		files := make([]hostclient.SessionFile, len(l.Files))
		for i, f := range l.Files {
			files[i] = f.SessionFile
		}
		o.States = have.states(boxID, files)
		for i, f := range l.Files { // one that could be read, and is refused all the same
			l.Files[i].Never = f.Never || f.SHA256 != "" && o.States[i] == hostclient.SessionRefused
		}
		if err := listTx(ctx, tx, account, boxID, l, s.Now()); err != nil {
			return err
		}
		for _, e := range have {
			if e.held.Bytes > 0 {
				o.Waiting++
			}
		}
		return nil
	})
	return o, err
}

// listTx keeps l as what boxID had when it looked. A box asks every two seconds at its end: the files are
// written only when they change, and otherwise just that they are still so.
func listTx(ctx context.Context, tx pgx.Tx, account int64, boxID string, l hostclient.SessionList, now time.Time) error {
	named := make([]hostclient.ListedFile, 0, len(l.Files))
	others, counted := max(l.Others, 0), max(l.Counted, 0)
	at := now.Add(-time.Duration(max(l.AgeMS, 0)) * time.Millisecond)
	never := min(max(l.Never, 0), others)
	for _, f := range l.Files {
		if _, err := runner.BoxSessionPath(boxID, f.Kind, f.Path); err != nil {
			others, never = others+1, never+1
			continue
		}
		named = append(named, f)
	}
	files, err := json.Marshal(named)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE burst_session_lists SET listed_at = $2
		WHERE instance_id = $1 AND files = $3 AND others = $4 AND never = $5 AND counted = $6 AND listed_at <= $2`, boxID, at, string(files), others, never, counted)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO burst_session_lists (instance_id, account_id, listed_at, files, others, never, counted)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (instance_id) DO UPDATE SET listed_at = $3, files = $4, others = $5, never = $6, counted = $7
		WHERE burst_session_lists.listed_at <= $3`, boxID, account, at, string(files), others, never, counted)
	return err
}

// Store keeps f, which the devbox host sends as body, sealed, piece by piece in short transactions; it
// counts once all of it is here with the size and sum announced. A file that is here already, or a longer
// one, is left as it is.
func (s *SessionRelay) Store(ctx context.Context, account int64, host string, f hostclient.SessionFile, body io.Reader) error {
	boxID, err := activeBox(ctx, s.DB, account, host, "")
	if err != nil {
		return err
	}
	if err := checkSessionFile(boxID, f); err != nil {
		return err
	}
	if on, err := collectsSessions(ctx, s.DB, account, s.Now()); err != nil {
		return err
	} else if !on {
		return refuse(http.StatusConflict, "no permanent host collects session files")
	}
	var id string
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lockBoxSessions(ctx, tx, boxID); err != nil {
			return err
		}
		have, err := loadBoxSessions(ctx, tx, boxID)
		if err != nil {
			return err
		}
		switch have.states(boxID, []hostclient.SessionFile{f})[0] {
		case hostclient.SessionHeld, hostclient.SessionSaved:
			return nil
		case hostclient.SessionRefused:
			return refuse(http.StatusRequestEntityTooLarge, "the devbox's session files are over the limit of %d files or %d bytes in all", runner.MaxBoxSessionFiles, int64(runner.MaxBoxSessionBytes))
		}
		// An upload of this file that has not ended is replaced, so a box has one under way for each.
		if _, err := tx.Exec(ctx, "DELETE FROM burst_session_copies WHERE instance_id = $1 AND kind = $2 AND path = $3 AND stored_at IS NULL", boxID, f.Kind, f.Path); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO burst_session_copies (account_id, instance_id, kind, path, bytes, sha256, started_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id::text`, account, boxID, f.Kind, f.Path, f.Bytes, f.SHA256, s.Now()).Scan(&id)
	})
	if err != nil || id == "" {
		return err
	}
	stored := false
	defer func() {
		if !stored { // what this misses, sweepSessionCopies deletes
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, _ = s.DB.Exec(ctx, "DELETE FROM burst_session_copies WHERE id = $1 AND stored_at IS NULL", id)
		}
	}()
	w := &sessionChunks{ctx: ctx, s: s, id: id, account: account}
	buf := bufio.NewWriterSize(w, sessionChunk)
	err = hostclient.CopyHandover(buf, body, f.Bytes, f.SHA256)
	if err == nil {
		err = buf.Flush()
	}
	if w.err != nil {
		return w.err
	}
	if err != nil {
		return refuse(http.StatusBadRequest, "the session file did not arrive whole")
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lockBoxSessions(ctx, tx, boxID); err != nil {
			return err
		}
		if now, err := activeBox(ctx, tx, account, host, "FOR SHARE OF d"); err != nil {
			return err // its wipe began while it sent
		} else if now != boxID {
			return refuse(http.StatusForbidden, "the devbox that sent this session file is gone")
		}
		tag, err := tx.Exec(ctx, `UPDATE burst_session_copies c SET stored_at = $2, host = coalesce((SELECT max(o.host) FROM burst_session_copies o
			WHERE o.instance_id = c.instance_id AND o.kind = c.kind AND o.path = c.path AND o.stored_at IS NOT NULL), '') WHERE c.id = $1`, id, s.Now())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse(http.StatusConflict, "a newer copy of the session file took this one's place")
		}
		_, err = tx.Exec(ctx, `DELETE FROM burst_session_copies WHERE instance_id = $1 AND kind = $2 AND path = $3
			AND id <> $4 AND stored_at IS NOT NULL AND collected_at IS NULL`, boxID, f.Kind, f.Path, id)
		return err
	})
	stored = err == nil
	return err
}

func sessionAAD(id string, seq int) string { return fmt.Sprintf("devbox-session:%s:%d", id, seq) }

// sessionChunks compresses, seals and stores each write, a piece of up to sessionChunk. err is a failure to
// store one, as opposed to one to read it from the box.
type sessionChunks struct {
	ctx     context.Context
	s       *SessionRelay
	id      string
	account int64
	seq     int
	err     error
}

func (c *sessionChunks) Write(p []byte) (int, error) {
	var z bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&z, gzip.BestSpeed) // the level is a valid one
	_, err := zw.Write(p)
	if err = errors.Join(err, zw.Close()); err == nil {
		var sealed []byte
		if sealed, err = c.s.Box.Seal(z.Bytes(), sessionAAD(c.id, c.seq)); err == nil {
			// Nothing is inserted for a copy that a newer one replaced meanwhile.
			tag, xerr := c.s.DB.Exec(c.ctx, `INSERT INTO burst_session_chunks (copy_id, seq, account_id, sealed)
				SELECT id, $2, $3, $4 FROM burst_session_copies WHERE id = $1 FOR KEY SHARE`, c.id, c.seq, c.account, sealed)
			if err = xerr; err == nil && tag.RowsAffected() == 0 {
				err = refuse(http.StatusConflict, "a newer copy of the session file took this one's place")
			}
		}
	}
	if err != nil {
		c.err = err
		return 0, err
	}
	c.seq++
	return len(p), nil
}

// mayCollect refuses a host that is not, or no longer, a permanent one of the account. In a transaction,
// with lock "FOR SHARE OF h", it stays one until that ends.
func mayCollect(ctx context.Context, q rowQuerier, account int64, host, lock string) error {
	var name string
	err := q.QueryRow(ctx, "SELECT h.name FROM hosts h WHERE h.name = $2 AND "+permanentHost("$1")+" "+lock, account, host).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse(http.StatusForbidden, "only a permanent host may collect devboxes' session files")
	}
	return err
}

// Collect notes that host, a permanent one, collects session files, takes on the boxes that have some
// and no host that does, and names the copies that wait for it, oldest first. A session that another host
// has fetched is not among them: that host may have it on disk, and both would upload it. Only one that a
// host fetched and never confirmed, and that may collect no more, is let go.
func (s *SessionRelay) Collect(ctx context.Context, account int64, host string) ([]hostclient.SessionCopy, error) {
	now := s.Now()
	if err := mayCollect(ctx, s.DB, account, host, ""); err != nil {
		return nil, err
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO burst_session_collectors AS c (host, account_id, asked_at) VALUES ($1, $2, $3)
		ON CONFLICT (host) DO UPDATE SET account_id = $2, asked_at = $3 WHERE c.asked_at < $4 OR c.account_id <> $2`,
		host, account, now, now.Add(-30*time.Second)); err != nil {
		return nil, err
	}
	if _, err := s.DB.Exec(ctx, `UPDATE burst_session_copies c SET host = ''
		WHERE c.account_id = $1 AND c.stored_at IS NOT NULL AND c.collected_at IS NULL AND c.host <> ''
			AND NOT EXISTS (SELECT 1 FROM hosts h WHERE h.name = c.host AND `+permanentHost("$1")+`)
			AND NOT EXISTS (SELECT 1 FROM burst_session_copies o WHERE o.instance_id = c.instance_id AND o.kind = c.kind AND o.path = c.path
				AND o.collected_at IS NOT NULL)`, account); err != nil {
		return nil, err
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO burst_session_homes AS b (instance_id, account_id, host, since)
		SELECT DISTINCT instance_id, account_id, $2, $3::timestamptz FROM burst_session_copies
			WHERE account_id = $1 AND stored_at IS NOT NULL AND collected_at IS NULL ORDER BY instance_id
		ON CONFLICT (instance_id) DO UPDATE SET host = $2, since = $3 WHERE b.host <> $2 AND NOT EXISTS (
			SELECT 1 FROM burst_session_collectors c JOIN hosts h ON h.name = c.host
			WHERE c.host = b.host AND c.account_id = $1 AND c.asked_at > $4 AND `+permanentHost("$1")+`)`,
		account, host, now, now.Add(-collectorGone)); err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `SELECT c.id::text, c.instance_id::text, coalesce(d.host_name, ''), c.kind, c.path, c.bytes, c.sha256
		FROM burst_session_copies c
		JOIN burst_session_homes b ON b.instance_id = c.instance_id
		LEFT JOIN devbox_instances d ON d.id = c.instance_id
		WHERE coalesce(nullif(c.host, ''), b.host) = $2 AND c.account_id = $1 AND c.stored_at IS NOT NULL AND c.collected_at IS NULL ORDER BY c.stored_at, c.id LIMIT $3`, account, host, maxCollect)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (c hostclient.SessionCopy, err error) {
		return c, row.Scan(&c.ID, &c.BoxID, &c.HostName, &c.Kind, &c.Path, &c.Bytes, &c.SHA256)
	})
}

// copyFor finds copy id for host: only the host that fetched its file, or that its box's new ones go to, may
// have it.
func copyFor(ctx context.Context, q rowQuerier, account int64, host, id string) (c hostclient.SessionCopy, collected bool, _ error) {
	if !copyIDRE.MatchString(id) {
		return c, false, refuse(http.StatusNotFound, "no such session file waits")
	}
	var home string
	err := q.QueryRow(ctx, `SELECT c.id::text, c.instance_id::text, coalesce(d.host_name, ''), c.kind, c.path, c.bytes, c.sha256, c.collected_at IS NOT NULL, coalesce(nullif(c.host, ''), b.host, '')
		FROM burst_session_copies c
		LEFT JOIN burst_session_homes b ON b.instance_id = c.instance_id
		LEFT JOIN devbox_instances d ON d.id = c.instance_id
		WHERE c.id = $1 AND c.account_id = $2 AND c.stored_at IS NOT NULL`, id, account).
		Scan(&c.ID, &c.BoxID, &c.HostName, &c.Kind, &c.Path, &c.Bytes, &c.SHA256, &collected, &home)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, false, refuse(http.StatusNotFound, "no such session file waits")
	}
	if err == nil && home != host {
		return c, false, refuse(http.StatusForbidden, "another host collects this devbox's session files")
	}
	return c, collected, err
}

// lockCopyTx is copyFor in a transaction in which neither the copy nor host's right to it changes.
func lockCopyTx(ctx context.Context, tx pgx.Tx, account int64, host, id string) (c hostclient.SessionCopy, collected bool, err error) {
	if err := mayCollect(ctx, tx, account, host, "FOR SHARE OF h"); err != nil {
		return c, false, err
	}
	if c, _, err = copyFor(ctx, tx, account, host, id); err != nil {
		return c, false, err
	}
	if err := lockBoxSessions(ctx, tx, c.BoxID); err != nil {
		return c, false, err
	}
	return copyFor(ctx, tx, account, host, id) // a newer copy may have replaced it
}

// Copy is copy id, for host to read with WriteCopy. Its file is host's from here on.
func (s *SessionRelay) Copy(ctx context.Context, account int64, host, id string) (c hostclient.SessionCopy, _ error) {
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) (err error) {
		var collected bool
		if c, collected, err = lockCopyTx(ctx, tx, account, host, id); err != nil {
			return err
		}
		if collected {
			return refuse(http.StatusConflict, "this session file was collected")
		}
		_, err = tx.Exec(ctx, "UPDATE burst_session_copies SET host = $2 WHERE id = $1 AND host <> $2", id, host)
		return err
	})
	return c, err
}

// WriteCopy writes c's contents to out for host, piece by piece, for as long as host may collect.
func (s *SessionRelay) WriteCopy(ctx context.Context, account int64, host string, c hostclient.SessionCopy, out io.Writer) error {
	for seq, sent := 0, int64(0); sent < c.Bytes; seq++ {
		var sealed []byte
		if err := s.DB.QueryRow(ctx, `SELECT sealed FROM burst_session_chunks WHERE copy_id = $2 AND seq = $3
			AND EXISTS (SELECT 1 FROM hosts h WHERE h.name = $4 AND `+permanentHost("$1")+`)`, account, c.ID, seq, host).Scan(&sealed); err != nil {
			return err
		}
		plain, err := s.Box.Open(sealed, sessionAAD(c.ID, seq))
		if err != nil {
			return err
		}
		zr, err := gzip.NewReader(bytes.NewReader(plain))
		if err != nil {
			return err
		}
		n, err := io.Copy(out, io.LimitReader(zr, sessionChunk))
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("a piece of the session file is empty")
		}
		sent += n
	}
	return nil
}

// Collected records that host has copy id, of bytes and sum, on disk, and deletes its contents here. Said
// again, it changes nothing.
func (s *SessionRelay) Collected(ctx context.Context, account int64, host, id string, bytes int64, sum string) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		c, collected, err := lockCopyTx(ctx, tx, account, host, id)
		if err != nil || collected {
			return err
		}
		if c.Bytes != bytes || c.SHA256 != sum {
			return refuse(http.StatusConflict, "that is not the session file that waits")
		}
		if _, err := tx.Exec(ctx, `DELETE FROM burst_session_copies WHERE instance_id = $1 AND kind = $2 AND path = $3 AND id <> $4 AND collected_at IS NOT NULL`,
			c.BoxID, c.Kind, c.Path, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM burst_session_chunks WHERE copy_id = $1", id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE burst_session_copies SET collected_at = $2, host = $3 WHERE id = $1", id, s.Now(), host)
		return err
	})
}

// sweepSessionCopies deletes uploads that never ended, and copies that no host collected in sessionCopyKeep
// after their box was gone, which it says in the box's history.
func (r *Reconciler) sweepSessionCopies(ctx context.Context, now time.Time) {
	_, err := r.DB.Exec(ctx, "DELETE FROM burst_session_copies WHERE stored_at IS NULL AND started_at < $1", now.Add(-sessionUploadAbandoned))
	if err == nil {
		_, err = r.DB.Exec(ctx, `WITH expired AS (
				DELETE FROM burst_session_copies c USING devbox_instances d
				WHERE d.id = c.instance_id AND d.state IN ('deleted', 'failed') AND c.stored_at <= $2
					AND coalesce(d.deleted_at, (SELECT min(e.at) FROM devbox_instance_events e WHERE e.instance_id = d.id AND e.state = d.state)) <= $2 AND c.collected_at IS NULL RETURNING c.instance_id)
			INSERT INTO devbox_instance_events (instance_id, account_id, at, state, detail)
			SELECT d.id, d.account_id, $1, d.state, 'session files deleted, as no permanent host collected them in 7 days: ' || e.n
			FROM (SELECT instance_id, count(*) AS n FROM expired GROUP BY instance_id) e JOIN devbox_instances d ON d.id = e.instance_id`, now, now.Add(-sessionCopyKeep))
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("devbox session copies: %v", err)
	}
}

// savesSessionsTx says whether the account's boxes send their sessions anywhere before their wipe: to PDW
// themselves, or through this server to a permanent host that collects them.
func (r *Reconciler) savesSessionsTx(ctx context.Context, tx pgx.Tx, account int64, now time.Time) (bool, error) {
	if r.SessionUploads || !r.SessionRelay {
		return r.SessionUploads, nil
	}
	return collectsSessions(ctx, tx, account, now)
}

// relayed is what is known of a box's session files where they go through this server: each that it last
// listed or that a copy is here of, counted once, by its latest version.
type relayed struct {
	on      bool // they do
	saved   int  // on a permanent host
	sealed  int  // here, until a permanent host collects it
	earlier int  // only an earlier version is on a permanent host or here
	lost    int  // none is
	waiting int  // copies here, of whichever version
	open    int  // of those not saved, how many another try may save
	host    string
	// listedAt is when the box last said what it has, nil if it never did.
	listedAt *time.Time
}

// listedSince says that the box has listed its files since a try was asked for: without that, the server
// does not know what there is to save.
func (c relayed) listedSince(asked time.Time) bool {
	return c.listedAt != nil && !c.listedAt.Before(asked)
}

// all says that each file known of the box is on a permanent host.
func (c relayed) all() bool {
	return c.saved > 0 && c.sealed+c.earlier+c.lost == 0
}

// unconfirmed is why the box's sessions are not known to be saved after the try asked for at asked, "" when
// each is. A box that says it is empty need not have listed that: a client that relays nothing says it too.
func (c relayed) unconfirmed(asked time.Time, empty bool) string {
	switch {
	case !c.on:
		return ""
	case !empty && !c.listedSince(asked):
		return hostclient.SessionsFailed + " (the box has not said which session files it has)"
	case c.waiting > 0:
		return hostclient.SessionsFailed + " (session files wait in Intelligence for a permanent host)"
	case c.sealed+c.earlier+c.lost > 0:
		return hostclient.SessionsFailed + " (some session files are on no permanent host yet)"
	}
	return ""
}

// loadSaving is loadSavingBox, with whether b's sessions go anywhere, and how many did. Until tx ends no
// more of them comes (Store), so what is counted here is what its wipe finds.
func (r *Reconciler) loadSaving(ctx context.Context, tx pgx.Tx, id string, now time.Time) (savingBox, error) {
	relay := r.SessionRelay && !r.SessionUploads
	if relay {
		if _, err := tx.Exec(ctx, "SELECT 1 FROM devbox_instances WHERE id = $1 FOR NO KEY UPDATE", id); err != nil {
			return savingBox{}, err
		}
	}
	b, err := loadSavingBox(ctx, tx, id)
	if err != nil {
		return b, err
	}
	if b.uploads, err = r.savesSessionsTx(ctx, tx, b.account, now); err != nil || !relay {
		return b, err
	}
	b.relay.on = true
	// The box counts its files every minute, in the same way as when it listed them: more than then are ones
	// that the list lacks. The two are compared whichever came last. A count from before some were deleted
	// is put right within a minute, and until then costs one more try at most.
	err = tx.QueryRow(ctx, `WITH listed AS (
			SELECT f.* FROM burst_session_lists l, jsonb_to_recordset(l.files) AS f(kind text, path text, bytes bigint, sha256 text, never boolean) WHERE l.instance_id = $1
		), copies AS (
			SELECT DISTINCT ON (kind, path) kind, path, bytes, sha256, collected_at IS NULL AS waits, host
			FROM burst_session_copies WHERE instance_id = $1 AND stored_at IS NOT NULL ORDER BY kind, path, collected_at IS NULL DESC, stored_at DESC
		), files AS (
			SELECT c.kind IS NOT NULL AS here, c.waits, c.host,
				l.kind IS NULL OR c.bytes > l.bytes OR (c.bytes = l.bytes AND c.sha256 = l.sha256) AS latest, coalesce(l.never, false) AS never
			FROM listed l FULL JOIN copies c ON c.kind = l.kind AND c.path = l.path
		), counts AS (
			SELECT count(*) FILTER (WHERE here AND latest AND NOT waits) AS saved, count(*) FILTER (WHERE here AND latest AND waits) AS sealed,
				count(*) FILTER (WHERE here AND NOT latest) AS earlier, count(*) FILTER (WHERE NOT here) AS missing,
				count(*) FILTER (WHERE waits) AS waiting, count(*) FILTER (WHERE NOT never AND (here AND latest AND NOT waits) IS NOT TRUE) AS open, coalesce(string_agg(DISTINCT host, ' and ') FILTER (WHERE here AND latest AND NOT waits), '') AS host
			FROM files
		), unlisted AS (
			SELECT l.listed_at, coalesce(l.others, 0) AS others, coalesce(l.never, 0) AS never,
				CASE WHEN l.listed_at IS NULL THEN greatest(coalesce(d.session_files, 0) - (SELECT count(*) FROM copies), 0)
					ELSE greatest(coalesce(d.session_files, 0) - l.counted, 0) END AS since
			FROM devbox_instances d LEFT JOIN burst_session_lists l ON l.instance_id = d.id WHERE d.id = $1
		)
		SELECT saved, sealed, earlier, missing + others + since, waiting, open + others - never + since, listed_at, host FROM counts, unlisted`, id).
		Scan(&b.relay.saved, &b.relay.sealed, &b.relay.earlier, &b.relay.lost, &b.relay.waiting, &b.relay.open, &b.relay.listedAt, &b.relay.host)
	return b, err
}

// where is where b's sessions are saved, in words.
func (b savingBox) where() string {
	if b.relay.on && b.uploads {
		return "on a permanent host"
	}
	return "in PDW"
}

// counts says how many of b's session files are safe and how many go with its disk; "" where they do
// not go through this server, which then does not know.
func (b savingBox) counts() string {
	c := b.relay
	total := c.saved + c.sealed + c.earlier + c.lost
	if total == 0 {
		return ""
	}
	s := fmt.Sprintf("%d of %d session files saved", c.saved, total)
	if c.saved > 0 {
		s += " on " + c.host
	}
	if c.sealed > 0 {
		s += fmt.Sprintf(", %d more kept sealed in Intelligence until a permanent host collects them", c.sealed)
	}
	if c.earlier > 0 {
		s += fmt.Sprintf(", %d only in an earlier version", c.earlier)
	}
	if c.lost > 0 {
		s += fmt.Sprintf(", %d never sent", c.lost)
	}
	return s
}

// withCounts is outcome with b's counts, for its history.
func (b savingBox) withCounts(outcome string) string {
	if counts := b.counts(); counts != "" {
		return outcome + "; " + counts
	}
	return outcome
}
