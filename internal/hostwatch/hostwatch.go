// Package hostwatch notices a host that stopped reporting and tells the account holder: once when it
// has been silent for After (8 minutes), once when it reports again, never a repeat while it stays
// down. A host that keeps reporting while its Paseo daemon has been disconnected for After
// (hosts.disconnected_since) alerts the same way, as a 'daemon' alert. Hosts that go away on purpose
// raise nothing: one that comes and goes (hosts.intermittent: a laptop that sleeps), an archived one
// (hosts.archived_at), an ephemeral or a draining one; nor does an idle host gone for over GoneAfter.
//
// Each notice takes three independent ways. The transaction that opens or closes the alert also
// writes it to the account's notification feed (notification_events), which the phone app streams.
// After that commits it goes to Web Push, once, and to PDW, retried until PDW takes it. PDW often
// runs on a host this package watches, so nothing about the feed may wait for it. The state is in
// Postgres (host_silence_alerts), so every server instance and a restarted server agree on what was
// sent, and the red banner reads it through the SQL API.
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

// alertColumns are what scanAlert reads, of host_silence_alerts a and host_keys k.
const alertColumns = `a.id, coalesce(k.account_id, 0), a.kind, a.host, a.last_seen, a.opened_at, a.active_runs, a.running_runs, a.waiting_runs,
	a.bot_waiting_runs, a.queued_runs, a.oom_kills, a.last_oom_at, a.oom_comms, a.pinned_bots, a.recovered_at, a.alert_sent_at IS NOT NULL`

func scanAlert(r pgx.CollectableRow) (alert, error) {
	var a alert
	err := r.Scan(&a.id, &a.account, &a.kind, &a.host, &a.lastSeen, &a.opened, &a.active, &a.running, &a.waiting,
		&a.botWaiting, &a.queued, &a.oom, &a.lastOOM, &a.comms, &a.bots, &a.recovered, &a.alertSent)
	return a, err
}

// closeAlerts marks recovered the alerts of hosts heard from again and of daemons reconnected. An
// alert PDW has not taken yet waits retryFirst at most from here: long enough for a call still in
// flight to end, so PDW gets the alert or the message covering both, not both.
func (w *Watcher) closeAlerts(ctx context.Context, tx pgx.Tx, now time.Time) ([]alert, error) {
	rows, err := tx.Query(ctx, `UPDATE host_silence_alerts a
		SET recovered_at = CASE a.kind WHEN 'silent' THEN h.last_seen ELSE $1::timestamptz END,
			next_attempt_at = CASE WHEN a.alert_sent_at IS NULL
				THEN least(a.next_attempt_at, $1::timestamptz + make_interval(secs => $2::float8)) END
		FROM hosts h
		LEFT JOIN host_keys k ON k.host = h.name
		WHERE h.name = a.host AND a.recovered_at IS NULL AND CASE a.kind
			WHEN 'silent' THEN h.last_seen > a.last_seen
			ELSE h.connected OR h.disconnected_since IS NULL OR h.disconnected_since > a.last_seen END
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
		-- not the hosts that go away on purpose
		SELECT * FROM hosts WHERE archived_at IS NULL AND NOT intermittent AND NOT ephemeral AND NOT draining
	), due AS (
		SELECT h.name, 'silent' AS kind, h.last_seen AS since FROM watched h
		WHERE greatest(h.last_seen, $4::timestamptz) < $1::timestamptz - make_interval(secs => $2::float8)
		UNION ALL
		SELECT h.name, 'daemon', h.disconnected_since FROM watched h
		WHERE NOT h.connected AND h.runtime <> 'container'
		  AND h.disconnected_since < $1::timestamptz - make_interval(secs => $2::float8)
		  AND greatest(h.last_seen, $4::timestamptz) >= $1::timestamptz - make_interval(secs => $2::float8)
	), a AS (
		INSERT INTO host_silence_alerts (host, kind, last_seen, opened_at, active_runs, running_runs, waiting_runs,
			bot_waiting_runs, queued_runs, oom_kills, last_oom_at, oom_comms, pinned_bots, notify)
		SELECT h.name, h.kind, h.since, $1::timestamptz, r.active, r.running, r.waiting, r.bot_waiting, r.queued, coalesce(o.kills, 0), o.last_at, coalesce(o.comms, ''),
		       coalesce(b.names, ''),
		       EXISTS (SELECT 1 FROM host_keys k JOIN accounts acc ON acc.id = k.account_id WHERE k.host = h.name AND acc.username = $3::text AND $3::text <> '')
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
		  AND NOT EXISTS (SELECT 1 FROM host_silence_alerts a WHERE a.host = h.name AND a.kind = h.kind AND a.recovered_at IS NULL)
		ON CONFLICT DO NOTHING
		RETURNING *
	)
	SELECT `+alertColumns+` FROM a LEFT JOIN host_keys k ON k.host = a.host ORDER BY a.id`,
		now, after.Seconds(), w.Account, w.Started, GoneAfter.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanAlert)
}

// recordEvent writes a's alert or recovery to its account's notification feed and names the row on
// the alert, in the transaction that opened or closed it: so exactly once.
func (w *Watcher) recordEvent(ctx context.Context, tx pgx.Tx, a alert, now time.Time) error {
	if a.account == 0 {
		return nil
	}
	n, kind, column := w.alertNotice(a, now), "host_alert", "alert_event_id"
	if a.recovered != nil {
		n, kind, column = w.recoveryNotice(a), "host_recovered", "recovery_event_id"
	}
	// The bots-only phone app shows only bot kinds and links under /bots and drops everything else
	// (NotificationFilter in android/), so the link must be /bots for the alert to reach that phone.
	id, err := webpush.RecordEvent(ctx, tx, a.account, webpush.NotificationEvent{Kind: kind, ConversationID: a.tag(),
		ConversationTitle: a.host, Title: n.Title, Body: n.Body, URL: "/bots", Tag: a.tag(), CreatedAt: now})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE host_silence_alerts SET `+column+` = $2 WHERE id = $1`, a.id, id)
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
		if a.account == 0 {
			continue
		}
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
	id, account                                       int64
	kind                                              string // silent, or daemon: still reporting, its Paseo daemon disconnected since lastSeen
	host                                              string
	lastSeen, opened                                  time.Time
	active, running, waiting, botWaiting, queued, oom int
	lastOOM                                           *time.Time
	comms                                             string
	bots                                              string // those pinned to the host, "; " between them
	recovered                                         *time.Time
	alertSent                                         bool // PDW took the alert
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
		msg, sent := "", any(now)
		if sendErr != nil {
			msg, sent = Clip(sendErr.Error(), 500), nil
			log.Printf("host watch: notify %s: %v", a.host, sendErr)
		}
		// next_attempt_at goes once sent, so a recovery that comes later is sent at once
		q := `UPDATE host_silence_alerts SET alert_text = $2, alert_sent_at = $3, alert_error = $4,
			next_attempt_at = CASE WHEN $3::timestamptz IS NULL THEN next_attempt_at END WHERE id = $1`
		if a.recovered != nil {
			q = `UPDATE host_silence_alerts SET recovery_text = $2, recovery_sent_at = $3, recovery_error = $4,
				next_attempt_at = CASE WHEN $3::timestamptz IS NULL THEN next_attempt_at END WHERE id = $1`
		}
		// PDW's answer is recorded even when the check's time ran out waiting for it
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_, err = w.DB.Exec(rctx, q, a.id, n.Title+"\n"+n.Body, sent, msg)
		cancel()
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// claim takes one notice that PDW is due, counting the try and putting off the next: the alert of a
// host still away (unless archived since), or the recovery of one back for less than giveUpAfter.
func (w *Watcher) claim(ctx context.Context, now time.Time) (alert, bool, error) {
	rows, err := w.DB.Query(ctx, `WITH a AS (
		UPDATE host_silence_alerts SET
			alert_attempts = alert_attempts + (recovered_at IS NULL)::int,
			recovery_attempts = recovery_attempts + (recovered_at IS NOT NULL)::int,
			next_attempt_at = $1::timestamptz + make_interval(secs => least($3::float8,
				$2::float8 * power(2, least(CASE WHEN recovered_at IS NULL THEN alert_attempts ELSE recovery_attempts END, 20))))
		WHERE id = (SELECT d.id FROM host_silence_alerts d JOIN hosts h ON h.name = d.host
			WHERE d.notify AND coalesce(d.next_attempt_at, '-infinity') <= $1::timestamptz
			  AND ((d.recovered_at IS NULL AND d.alert_sent_at IS NULL AND h.archived_at IS NULL)
			    OR (d.recovered_at > $1::timestamptz - make_interval(secs => $4::float8) AND d.recovery_sent_at IS NULL))
			ORDER BY d.next_attempt_at NULLS FIRST, d.id LIMIT 1 FOR UPDATE OF d SKIP LOCKED)
		RETURNING *
	)
	SELECT `+alertColumns+` FROM a LEFT JOIN host_keys k ON k.host = a.host`,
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
	if a.kind == "daemon" {
		return "host-daemon-" + a.host
	}
	return "host-silent-" + a.host
}

// affected says what the host's trouble holds up: its active runs by kind, and its pinned bots.
func (a alert) affected() string {
	text := "No active runs."
	if a.active > 0 {
		var parts []string
		for _, p := range []struct {
			n    int
			what string
		}{{a.running, "running"}, {a.waiting, "waiting on you"}, {a.botWaiting, "waiting on bot"}, {a.queued, "queued"}} {
			if p.n > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
			}
		}
		text = plural(a.active, "run", "runs") + " affected: " + strings.Join(parts, ", ") + "."
	}
	return text + a.pinned()
}

func (a alert) pinned() string {
	if a.bots == "" {
		return ""
	}
	return " Bots pinned to it: " + Clip(a.bots, 400) + "."
}

func (w *Watcher) alertNotice(a alert, now time.Time) Notice {
	var b strings.Builder
	if a.kind == "daemon" {
		fmt.Fprintf(&b, "Paseo daemon disconnected %s (since %s), the host still reporting. %s", Span(now.Sub(a.lastSeen)), w.clock(a.lastSeen), a.affected())
		if a.active > 0 {
			b.WriteString(" Runs not yet started wait for it to reconnect, up to an hour past their retry.")
		}
		return Notice{Title: Clip(a.host+"'s Paseo daemon is disconnected", 60), Body: b.String(), ThreadID: "intelligence-hosts", Level: "time-sensitive"}
	}
	fmt.Fprintf(&b, "Silent %s (last heard %s). %s", Span(now.Sub(a.lastSeen)), w.clock(a.lastSeen), a.affected())
	switch {
	case a.oom > 0 && a.lastOOM != nil:
		at := w.clock(*a.lastOOM)
		if a.lastSeen.Sub(*a.lastOOM) > time.Hour {
			at = a.lastOOM.In(w.loc()).Format("Jan 2 15:04 MST")
		}
		fmt.Fprintf(&b, " Last recorded: %s up to %s", plural(a.oom, "OOM kill", "OOM kills"), at)
		if a.comms != "" {
			b.WriteString(" (" + Clip(a.comms, 120) + ")")
		}
		b.WriteString(".")
	default:
		b.WriteString(" No OOM kills recorded.")
	}
	return Notice{Title: Clip(a.host+" stopped reporting", 60), Body: b.String(), ThreadID: "intelligence-hosts", Level: "time-sensitive"}
}

func (w *Watcher) recoveryNotice(a alert) Notice {
	title, what := " is reporting again", "silent"
	if a.kind == "daemon" {
		title, what = "'s Paseo daemon reconnected", "disconnected"
	}
	body := fmt.Sprintf("Back at %s after %s %s.", w.clock(*a.recovered), Span(a.recovered.Sub(a.lastSeen)), what)
	if a.active > 0 {
		body += " Its runs can move again."
	}
	return Notice{Title: Clip(a.host+title, 60), Body: body + a.pinned(), ThreadID: "intelligence-hosts", Level: "active"}
}

// combinedNotice is the one message PDW gets for a host that was back before PDW took its alert.
func (w *Watcher) combinedNotice(a alert) Notice {
	n := w.recoveryNotice(a)
	what := "It stopped reporting"
	if a.kind == "daemon" {
		what = "Its Paseo daemon disconnected"
	}
	n.Body = fmt.Sprintf("%s at %s and was back at %s, after %s. This could not be sent sooner. %s",
		what, w.clock(a.lastSeen), w.clock(*a.recovered), Span(a.recovered.Sub(a.lastSeen)), a.affected())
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
