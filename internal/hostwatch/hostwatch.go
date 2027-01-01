// Package hostwatch notices a host that stopped reporting and tells the account holder: once when it
// has been silent for After (8 minutes), once when it reports again, never a repeat while it stays
// down. A host that keeps reporting while its Paseo daemon has been disconnected for After
// (hosts.disconnected_since) alerts the same way, as host_engine_down. Hosts that go away on purpose
// raise nothing: one that comes and goes (hosts.intermittent: a laptop that sleeps), an archived one
// (hosts.archived_at), an ephemeral or a draining one; nor does an idle host gone for over GoneAfter.
//
// Each notice takes three independent ways. The transaction that opens or closes the alert also
// writes it to the account's notification feed (notices with a stream_id), which the phone app streams.
// After that commits it goes to Web Push, once, and to PDW, retried until PDW takes it. PDW often
// runs on a host this package watches, so nothing about the feed may wait for it. The state is in
// Postgres (one more notice, of kind host_silent or host_engine_down), so every server instance and a
// restarted server agree on what was sent, and the red banner reads it through the SQL API.
package hostwatch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/webpush"
)

// After is how long a host may be silent, or its Paseo daemon disconnected, before it alerts. The
// check that sees it comes up to Every later and may take checkLimit, and the alert is still out
// before 10 minutes have passed.
const After = 8 * time.Minute

const Every = time.Minute

// checkLimit is how long one check may take.
const checkLimit = 45 * time.Second

// GoneAfter is how long an idle host may have been gone and still count as newly silent. A host
// nobody missed for longer (switched off for good, just unarchived, or gone since before idle hosts
// alerted) raises nothing; one that runs depend on alerts however long it has been gone.
const GoneAfter = 24 * time.Hour

// A notice PDW refused is tried again after retryFirst, then after twice as long each time, up to
// retryMax. retryFirst is longer than Run gives one check, so a call still in flight is over before
// any instance tries that notice again.
const (
	retryFirst = time.Minute
	retryMax   = 30 * time.Minute
)

// giveUpAfter is how long after a recovery PDW is still tried: a day later it is not news.
const giveUpAfter = 24 * time.Hour

const activeStatuses = `('queued','finding_project','starting','running','waiting','parked_signoff','stalled')`

// lockKey serializes Check across server instances (pg_advisory_xact_lock).
const lockKey = 0x686f737477617463 // "hostwatc"

type Notice struct {
	Title, Body string
	ThreadID    string // groups the alerts in Notification Center
	Level       string // interruption level: passive, active, time-sensitive or critical
}

// Notifier delivers a notice to the phone.
type Notifier interface {
	Notify(ctx context.Context, n Notice) error
}

// Watcher checks the hosts. Notify nil records alerts (the banner) but sends nothing.
type Watcher struct {
	DB      *pgxpool.Pool
	Notify  Notifier
	Push    webpush.Sender
	Account string // the username whose hosts' alerts go to the phone; "" none
	// Location is the zone the notices give times in; default UTC.
	Location *time.Location
	// Started is when this server started: a host is not silent for longer than the server has
	// been listening for it, so a server that was down itself does not alert on every host.
	Started time.Time
	After   time.Duration // default After
	Now     func() time.Time
}

// Run checks every minute until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	tick := time.NewTicker(Every)
	defer tick.Stop()
	for {
		bounded, cancel := context.WithTimeout(ctx, checkLimit)
		err := w.Check(bounded)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("host watch: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) loc() *time.Location {
	if w.Location != nil {
		return w.Location
	}
	return time.UTC
}

// Check closes the alerts of hosts heard from again and opens one for each newly silent host, with
// their feed rows, then sends to Web Push and PDW. The feed is committed before either is called.
func (w *Watcher) Check(ctx context.Context) error {
	after := w.After
	if after == 0 {
		after = After
	}
	now := w.now()
	var changed []alert
	err := pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		var got bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, int64(lockKey)).Scan(&got); err != nil || !got {
			return err // another instance is checking
		}
		recovered, err := w.closeAlerts(ctx, tx, now)
		if err != nil {
			return err
		}
		opened, err := w.openAlerts(ctx, tx, now, after)
		if err != nil {
			return err
		}
		changed = append(recovered, opened...)
		for _, a := range changed {
			if err := w.recordEvent(ctx, tx, a, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	w.push(ctx, changed, now)
	if w.Notify == nil {
		return nil
	}
	return w.send(ctx)
}

// The kinds of notice that are a host's alert: it stopped reporting, or it reports and its Paseo daemon is disconnected.
const (
	kindSilent = "host_silent"
	kindDaemon = "host_engine_down"
)

const alertKinds = `('` + kindSilent + `', '` + kindDaemon + `')`

// alertColumns are what scanAlert reads, of an alert a.
const alertColumns = `a.id, a.account_id, a.kind, a.host, a.data, a.cleared_at, a.sent_at IS NOT NULL`

func scanAlert(r pgx.CollectableRow) (alert, error) {
	var a alert
	err := r.Scan(&a.id, &a.account, &a.kind, &a.host, &a.found, &a.recovered, &a.alertSent)
	return a, err
}

// closeAlerts marks recovered the alerts of hosts heard from again and of daemons reconnected. An
// alert PDW has not taken yet waits retryFirst at most from here: long enough for a call still in
// flight to end, so PDW gets the alert or the message covering both, not both.
func (w *Watcher) closeAlerts(ctx context.Context, tx pgx.Tx, now time.Time) ([]alert, error) {
	rows, err := tx.Query(ctx, `UPDATE notices a
		SET cleared_at = CASE a.kind WHEN '`+kindSilent+`' THEN h.last_seen ELSE $1::timestamptz END,
			due_at = CASE WHEN a.sent_at IS NULL
				THEN least(a.due_at, $1::timestamptz + make_interval(secs => $2::float8)) END
		FROM hosts h
		WHERE h.name = a.host AND a.kind IN `+alertKinds+` AND a.cleared_at IS NULL AND CASE a.kind
			WHEN '`+kindSilent+`' THEN h.last_seen > (a.data->>'last_seen')::timestamptz
			ELSE h.connected OR h.disconnected_since IS NULL OR h.disconnected_since > (a.data->>'last_seen')::timestamptz END
		RETURNING `+alertColumns, now, retryFirst.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanAlert)
}

// openAlerts opens an alert for each newly silent host, and for each host still reporting whose
// Paseo daemon has been disconnected as long (a silent host's alert covers its daemon too; a
// container-only host has no daemon).
func (w *Watcher) openAlerts(ctx context.Context, tx pgx.Tx, now time.Time, after time.Duration) ([]alert, error) {
	rows, err := tx.Query(ctx, `WITH watched AS (
		-- not the hosts that go away on purpose, nor one of no account: there is nobody to tell
		SELECT h.*, k.account_id FROM hosts h JOIN host_keys k ON k.host = h.name
		WHERE h.archived_at IS NULL AND NOT h.intermittent AND NOT h.ephemeral AND NOT h.draining
	), due AS (
		SELECT h.name, h.account_id, '`+kindSilent+`' AS kind, h.last_seen AS since FROM watched h
		WHERE greatest(h.last_seen, $4::timestamptz) < $1::timestamptz - make_interval(secs => $2::float8)
		UNION ALL
		SELECT h.name, h.account_id, '`+kindDaemon+`', h.disconnected_since FROM watched h
		WHERE NOT h.connected AND h.runtime <> 'container'
		  AND h.disconnected_since < $1::timestamptz - make_interval(secs => $2::float8)
		  AND greatest(h.last_seen, $4::timestamptz) >= $1::timestamptz - make_interval(secs => $2::float8)
	), a AS (
		INSERT INTO notices (account_id, kind, incident_key, host, status, created_at, data)
		SELECT h.account_id, h.kind, h.kind || ':' || h.name, h.name,
		       CASE WHEN EXISTS (SELECT 1 FROM accounts acc WHERE acc.id = h.account_id AND acc.username = $3::text AND $3::text <> '') THEN 'held' ELSE 'suppressed' END, $1::timestamptz,
		       jsonb_build_object('last_seen', h.since, 'active_runs', r.active, 'running_runs', r.running, 'waiting_runs', r.waiting, 'bot_waiting_runs', r.bot_waiting,
		         'queued_runs', r.queued, 'oom_kills', coalesce(o.kills, 0), 'last_oom_at', o.last_at, 'oom_comms', coalesce(o.comms, ''), 'pinned_bots', coalesce(b.names, ''))
		FROM due h
		CROSS JOIN LATERAL (SELECT count(*)::int AS active,
		         count(*) FILTER (WHERE r.status IN ('finding_project','starting','running','stalled'))::int AS running,
		         count(*) FILTER (WHERE r.status IN ('waiting','parked_signoff') AND COALESCE(ws.needs_owner, true))::int AS waiting,
		         count(*) FILTER (WHERE r.status IN ('waiting','parked_signoff') AND NOT COALESCE(ws.needs_owner, true))::int AS bot_waiting,
		         count(*) FILTER (WHERE r.status = 'queued')::int AS queued
		       FROM workflow_runs r
		       LEFT JOIN workflow_run_wait_status ws ON ws.run_id = r.id
		       WHERE r.host = h.name AND r.status IN `+activeStatuses+`) r
		LEFT JOIN LATERAL (SELECT count(*)::int AS kills, max(at) AS last_at,
		         string_agg(DISTINCT nullif(comm, ''), ', ') AS comms
		       FROM oom_kills WHERE host = h.name
		         AND at > (SELECT max(at) FROM oom_kills WHERE host = h.name) - interval '1 hour') o ON true
		LEFT JOIN LATERAL (SELECT string_agg(b.name || CASE b.status WHEN 'paused' THEN ' (paused)' ELSE '' END, '; ' ORDER BY b.name) AS names
		       FROM bots b JOIN host_keys k ON k.host = b.host AND k.account_id = b.account_id
		       WHERE b.host = h.name AND b.deleted_at IS NULL AND b.status <> 'archived') b ON true
		WHERE (r.active > 0 OR h.since > $1::timestamptz - make_interval(secs => $5::float8))
		  AND NOT EXISTS (SELECT 1 FROM notices a WHERE a.host = h.name AND a.kind = h.kind AND a.cleared_at IS NULL)
		ON CONFLICT DO NOTHING
		RETURNING *
	)
	SELECT `+alertColumns+` FROM a ORDER BY a.id`,
		now, after.Seconds(), w.Account, w.Started, GoneAfter.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanAlert)
}

// recordEvent writes a's alert or recovery to its account's notification feed and names the row on
// the alert, in the transaction that opened or closed it: so exactly once.
func (w *Watcher) recordEvent(ctx context.Context, tx pgx.Tx, a alert, now time.Time) error {
	n, kind, key := w.alertNotice(a, now), "host_alert", "event_id"
	if a.recovered != nil {
		n, kind, key = w.recoveryNotice(a), "host_recovered", "recovery_event_id"
	}
	// The bots-only phone app shows only bot kinds and links under /bots and drops everything else
	// (NotificationFilter in android/), so the link must be /bots for the alert to reach that phone.
	id, err := webpush.RecordEvent(ctx, tx, a.account, webpush.NotificationEvent{Kind: kind, ConversationID: a.tag(),
		ConversationTitle: a.host, Title: n.Title, Body: n.Body, URL: "/bots", Tag: a.tag(), CreatedAt: now})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE notices SET data = data || jsonb_build_object($2::text, $3::bigint) WHERE id = $1`, a.id, key, id)
	return err
}

// push sends each opened or closed alert to its account's Web Push devices, once. A phone that
// also streams the feed may show both: a duplicate is better than a missed alert.
func (w *Watcher) push(ctx context.Context, changed []alert, now time.Time) {
	if w.Push == nil {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for _, a := range changed {
		n := w.alertNotice(a, now)
		if a.recovered != nil {
			n = w.recoveryNotice(a)
		}
		if _, _, err := w.Push.SendAccount(bounded, a.account, webpush.Message{Title: n.Title, Body: n.Body, URL: "/resources", Tag: a.tag()}); err != nil && ctx.Err() == nil {
			log.Printf("host watch push: %v", err)
		}
	}
}

type alert struct {
	id, account int64
	kind, host  string
	found
	recovered *time.Time
	alertSent bool // PDW took the alert
}

// found is how the host was when its alert opened (notices.data).
type found struct {
	LastSeen   time.Time  `json:"last_seen"` // for kindDaemon, since when its daemon was disconnected
	Active     int        `json:"active_runs"`
	Running    int        `json:"running_runs"`
	Waiting    int        `json:"waiting_runs"`
	BotWaiting int        `json:"bot_waiting_runs"`
	Queued     int        `json:"queued_runs"`
	OOM        int        `json:"oom_kills"`
	LastOOM    *time.Time `json:"last_oom_at"`
	Comms      string     `json:"oom_comms"`
	Bots       string     `json:"pinned_bots"` // those pinned to the host, "; " between them
}

// send gives PDW each notice due, oldest try first. It holds no transaction while PDW is called:
// claim takes the notice for retryFirst or longer, so no other instance sends it meanwhile, and a
// server that dies before recording the answer only leaves it to be tried again.
func (w *Watcher) send(ctx context.Context) error {
	for {
		now := w.now()
		a, ok, err := w.claim(ctx, now)
		if err != nil || !ok {
			return err
		}
		n := w.alertNotice(a, now)
		switch {
		case a.recovered != nil && a.alertSent:
			n = w.recoveryNotice(a)
		case a.recovered != nil:
			n = w.combinedNotice(a)
		}
		sendErr := w.Notify.Notify(ctx, n)
		if sendErr != nil {
			log.Printf("host watch: notify %s: %v", a.host, sendErr)
		}
		// PDW's answer is recorded even when the check's time ran out waiting for it
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if a.recovered == nil {
			err = answered(rctx, w.DB, a.id, n, now, sendErr, 0)
		} else {
			sent, msg := answer(now, sendErr)
			_, err = w.DB.Exec(rctx, `UPDATE notices SET due_at = CASE WHEN $3::timestamptz IS NULL THEN due_at END,
				data = data || jsonb_build_object('recovery_text', $2::text, 'recovery_sent_at', $3::timestamptz, 'recovery_error', $4::text)
				WHERE id = $1`, a.id, n.Title+"\n"+n.Body, sent, msg)
		}
		cancel()
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// answer is what to record of a send: when PDW took it, or what it said instead.
func answer(now time.Time, sendErr error) (sent *time.Time, msg string) {
	if sendErr != nil {
		return nil, Clip(sendErr.Error(), 500)
	}
	return &now, ""
}

// answered records on notice id what was sent to PDW, and what came of it. Once sent it is due no more, so a
// recovery that comes later is sent at once.
func answered(ctx context.Context, q webpush.Execer, id int64, n Notice, now time.Time, sendErr error, tries int) error {
	sent, msg := answer(now, sendErr)
	_, err := q.Exec(ctx, `UPDATE notices SET title = $2, body = $3, sent_at = $4, status = CASE WHEN $4::timestamptz IS NULL THEN status ELSE 'sent' END,
		due_at = CASE WHEN $4::timestamptz IS NULL THEN due_at END,
		data = data || jsonb_build_object('send_error', $5::text, 'attempts', coalesce((data->>'attempts')::int, 0) + $6::int) WHERE id = $1`,
		id, n.Title, n.Body, sent, msg, tries)
	return err
}

// Tried counts a try to send notice id, and records what was sent and what PDW said. One that it refused stays held.
func Tried(ctx context.Context, q webpush.Execer, id int64, n Notice, now time.Time, sendErr error) error {
	return answered(ctx, q, id, n, now, sendErr, 1)
}

// claim takes one notice that PDW is due, counting the try and putting off the next: the alert of a
// host still away (unless archived since), or the recovery of one back for less than giveUpAfter.
func (w *Watcher) claim(ctx context.Context, now time.Time) (alert, bool, error) {
	rows, err := w.DB.Query(ctx, `WITH due AS MATERIALIZED (
		SELECT d.id, CASE WHEN d.cleared_at IS NULL THEN 'attempts' ELSE 'recovery_attempts' END AS counter FROM notices d JOIN hosts h ON h.name = d.host
		WHERE d.kind IN `+alertKinds+` AND d.status <> 'suppressed' AND coalesce(d.due_at, '-infinity') <= $1::timestamptz
		  AND ((d.cleared_at IS NULL AND d.sent_at IS NULL AND h.archived_at IS NULL)
		    OR (d.cleared_at > $1::timestamptz - make_interval(secs => $4::float8) AND d.data->>'recovery_sent_at' IS NULL))
		ORDER BY d.due_at NULLS FIRST, d.id LIMIT 1 FOR UPDATE OF d SKIP LOCKED
	), a AS (
		UPDATE notices n SET
			data = n.data || jsonb_build_object(due.counter, coalesce((n.data->>due.counter)::int, 0) + 1),
			due_at = $1::timestamptz + make_interval(secs => least($3::float8, $2::float8 * power(2, least(coalesce((n.data->>due.counter)::int, 0), 20))))
		FROM due WHERE n.id = due.id
		RETURNING n.*
	)
	SELECT `+alertColumns+` FROM a`,
		now, retryFirst.Seconds(), retryMax.Seconds(), giveUpAfter.Seconds())
	if err != nil {
		return alert{}, false, err
	}
	a, err := pgx.CollectOneRow(rows, scanAlert)
	if errors.Is(err, pgx.ErrNoRows) {
		return alert{}, false, nil
	}
	return a, err == nil, err
}

func (w *Watcher) clock(t time.Time) string {
	return t.In(w.loc()).Format("15:04 MST")
}

// tag is the alert's Web Push tag: a later push for the same alert replaces the earlier one.
func (a alert) tag() string {
	if a.kind == kindDaemon {
		return "host-daemon-" + a.host
	}
	return "host-silent-" + a.host
}

// affected says what the host's trouble holds up: its active runs by kind, and its pinned bots.
func (a alert) affected() string {
	text := "No active runs."
	if a.Active > 0 {
		var parts []string
		for _, p := range []struct {
			n    int
			what string
		}{{a.Running, "running"}, {a.Waiting, "waiting on you"}, {a.BotWaiting, "waiting on bot"}, {a.Queued, "queued"}} {
			if p.n > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
			}
		}
		text = plural(a.Active, "run", "runs") + " affected: " + strings.Join(parts, ", ") + "."
	}
	return text + a.pinned()
}

func (a alert) pinned() string {
	if a.Bots == "" {
		return ""
	}
	return " Bots pinned to it: " + Clip(a.Bots, 400) + "."
}

func (w *Watcher) alertNotice(a alert, now time.Time) Notice {
	var b strings.Builder
	if a.kind == kindDaemon {
		fmt.Fprintf(&b, "Paseo daemon disconnected %s (since %s), the host still reporting. %s", Span(now.Sub(a.LastSeen)), w.clock(a.LastSeen), a.affected())
		if a.Active > 0 {
			b.WriteString(" Runs not yet started wait for it to reconnect, up to an hour past their retry.")
		}
		return Notice{Title: Clip(a.host+"'s Paseo daemon is disconnected", 60), Body: b.String(), ThreadID: "intelligence-hosts", Level: "time-sensitive"}
	}
	fmt.Fprintf(&b, "Silent %s (last heard %s). %s", Span(now.Sub(a.LastSeen)), w.clock(a.LastSeen), a.affected())
	switch {
	case a.OOM > 0 && a.LastOOM != nil:
		at := w.clock(*a.LastOOM)
		if a.LastSeen.Sub(*a.LastOOM) > time.Hour {
			at = a.LastOOM.In(w.loc()).Format("Jan 2 15:04 MST")
		}
		fmt.Fprintf(&b, " Last recorded: %s up to %s", plural(a.OOM, "OOM kill", "OOM kills"), at)
		if a.Comms != "" {
			b.WriteString(" (" + Clip(a.Comms, 120) + ")")
		}
		b.WriteString(".")
	default:
		b.WriteString(" No OOM kills recorded.")
	}
	return Notice{Title: Clip(a.host+" stopped reporting", 60), Body: b.String(), ThreadID: "intelligence-hosts", Level: "time-sensitive"}
}

func (w *Watcher) recoveryNotice(a alert) Notice {
	title, what := " is reporting again", "silent"
	if a.kind == kindDaemon {
		title, what = "'s Paseo daemon reconnected", "disconnected"
	}
	body := fmt.Sprintf("Back at %s after %s %s.", w.clock(*a.recovered), Span(a.recovered.Sub(a.LastSeen)), what)
	if a.Active > 0 {
		body += " Its runs can move again."
	}
	return Notice{Title: Clip(a.host+title, 60), Body: body + a.pinned(), ThreadID: "intelligence-hosts", Level: "active"}
}

// combinedNotice is the one message PDW gets for a host that was back before PDW took its alert.
func (w *Watcher) combinedNotice(a alert) Notice {
	n := w.recoveryNotice(a)
	what := "It stopped reporting"
	if a.kind == kindDaemon {
		what = "Its Paseo daemon disconnected"
	}
	n.Body = fmt.Sprintf("%s at %s and was back at %s, after %s. This could not be sent sooner. %s",
		what, w.clock(a.LastSeen), w.clock(*a.recovered), Span(a.recovered.Sub(a.LastSeen)), a.affected())
	return n
}

// Span is a duration in whole minutes: "10 min", "3 h 5 min".
func Span(d time.Duration) string {
	m := int(d / time.Minute)
	if m < 60 {
		return fmt.Sprintf("%d min", m)
	}
	if m%60 == 0 {
		return fmt.Sprintf("%d h", m/60)
	}
	return fmt.Sprintf("%d h %d min", m/60, m%60)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// Clip shortens s to at most n runes, ending in an ellipsis when cut.
func Clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
