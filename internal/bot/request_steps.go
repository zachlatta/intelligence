package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Steps of a request (docs/bots.md). A request can be split over a number of runs, and not every one of them belongs
// to the bot that got it. As each goes live, or stops with nothing in its place, the server adds a line to the chat
// that the request came from. It is made of records only, with no turn, and nothing treats it as a reply.
// bot_request_parts_for (SQL) says which runs are a request's parts and how each stands.

const (
	// stepsAuthor writes the lines: bot_messages of the role system, which nothing takes for a bot's reply.
	stepsAuthor = "system:request-steps"
	// stepsShare is how long after it was posted a line takes in further steps, while nothing was said after it.
	stepsShare = 10 * time.Minute
	// stepTitles is how many titles of a kind a line has, stepTitleRunes how much of each.
	stepTitles     = 3
	stepTitleRunes = 80
	// restartWithin is how far back a failure is still looked at for a run that took it up, and sameInput how alike
	// (pg_trgm) the two inputs are then: high enough that different work with the same preamble, which one turn can
	// launch, stays apart, and low enough that the same work with a note on the failure added is still found.
	restartWithin = 7 * 24 * time.Hour
	sameInput     = 0.8
	// stepNotes is how many lines a prompt has.
	stepNotes = 5
)

// The states of a part (bot_request_parts_for). Those a step is told of are kinds of bot_request_steps too.
const (
	partOpen     = "open"
	partLive     = "live"
	partDone     = "done" // finished, with nothing to deploy
	partFailed   = "failed"
	partCanceled = "canceled"
)

type requestPart struct {
	Run, State string
	At         *time.Time
	Title      string
	Runs       []string // all it went through, Run too
	Goals      []string // that started it
}

// requestStep is what became of a part, as it was told (bot_request_steps).
type requestStep struct {
	Run, Kind string
	At        time.Time
	Message   int64
	Push      string
}

func (s requestStep) is(p requestPart) bool {
	return s.Run == p.Run && s.Kind == p.State && p.At != nil && s.At.Equal(*p.At)
}

// partOf is the part that step s is of, whichever run has it now.
func partOf(parts []requestPart, s requestStep) requestPart {
	i := slices.IndexFunc(parts, func(p requestPart) bool { return slices.Contains(p.Runs, s.Run) })
	if i < 0 {
		return requestPart{}
	}
	return parts[i]
}

// tellSteps tells of the steps of open requests, and alerts the owner of the parts that failed and that nobody
// works on again.
func (e *Engine) tellSteps(ctx context.Context) error {
	if err := e.recordRestarts(ctx); err != nil {
		return err // the parts are not known without it
	}
	rows, err := e.Store.DB.Query(ctx, `WITH parts AS MATERIALIZED (SELECT * FROM bot_request_parts)
		SELECT r.account_id, r.bot_id::text, r.asked_message_id FROM bot_requests r JOIN bots b ON b.id = r.bot_id AND b.deleted_at IS NULL
		WHERE r.state = 'open' AND r.settled_at IS NULL AND EXISTS (SELECT 1 FROM parts p WHERE p.asked_message_id = r.asked_message_id AND p.state IN ('live', 'failed', 'canceled')
				AND p.at >= coalesce(r.steps_from, r.asked_at)
				AND NOT EXISTS (SELECT 1 FROM bot_request_steps s WHERE s.asked_message_id = r.asked_message_id AND s.run_id = p.run_id AND s.kind = p.state AND s.at = p.at))
			OR EXISTS (SELECT 1 FROM bot_request_steps s WHERE s.asked_message_id = r.asked_message_id AND s.push = 'due')
		ORDER BY 3`)
	if err != nil {
		return err
	}
	type ref struct {
		Account int64
		Bot     string
		Asked   int64
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ref])
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range list {
		var wait time.Duration
		err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) (ps []pending, err error) {
			ps, wait, err = tellStepsTx(ctx, tx, r.Account, r.Bot, r.Asked, now)
			return ps, err
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("steps of request %d: %w", r.Asked, err))
		} else if wait > 0 {
			e.wakeIn(wait)
		}
	}
	return errors.Join(errs...)
}

// tellStepsTx tells of the steps of request asked under the lock of its bot, as every message to it is posted, so
// two servers or two passes tell of none twice. wait is how long further steps may still join those there are.
func tellStepsTx(ctx context.Context, tx pgx.Tx, account int64, bot string, asked int64, now time.Time) (ps []pending, wait time.Duration, err error) {
	b, err := loadBot(ctx, tx, account, bot, true)
	if errors.Is(err, ErrNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var thread, state string
	var from time.Time
	// Another writer may hold the request and want this bot (reconcileRequest): then a later pass tells.
	// Of one that a bot settled (request_settle.go) nothing is told, though it can be open again.
	err = tx.QueryRow(ctx, `SELECT CASE WHEN r.settled_at IS NULL THEN r.state ELSE 'settled' END, coalesce(r.steps_from, r.asked_at),
			(SELECT CASE WHEN h.archived_at IS NULL AND NOT h.is_background THEN h.id::text ELSE '' END FROM bot_messages m JOIN bot_threads h ON h.id = m.thread_id WHERE m.id = r.asked_message_id)
		FROM bot_requests r WHERE r.asked_message_id = $1 FOR NO KEY UPDATE OF r SKIP LOCKED`, asked).Scan(&state, &from, &thread)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	thread = cmp.Or(thread, b.DefaultThreadID)
	drop := func() error {
		_, err := tx.Exec(ctx, `UPDATE bot_request_steps SET push = 'dropped', push_at = $2 WHERE asked_message_id = $1 AND push = 'due'`, asked, now)
		return err
	}
	if state != "open" {
		return nil, 0, drop()
	}
	rows, err := tx.Query(ctx, `SELECT run_id::text, state, at, title, runs::text[], goal_ids::text[] FROM public.bot_request_parts_for(ARRAY[$1::bigint]) ORDER BY at, run_id`, asked)
	if err != nil {
		return nil, 0, err
	}
	parts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[requestPart])
	if err != nil {
		return nil, 0, err
	}
	told, err := toldStepsTx(ctx, tx, asked)
	if err != nil {
		return nil, 0, err
	}
	var fresh []requestPart
	for _, p := range parts {
		if (p.State == partLive || p.State == partFailed || p.State == partCanceled) && !p.At.Before(from) &&
			!slices.ContainsFunc(told, func(s requestStep) bool { return s.is(p) }) {
			fresh = append(fresh, p)
		}
	}
	if len(fresh) > 0 {
		if wait = max(untilRunsQuiet(*fresh[0].At, *fresh[len(fresh)-1].At, now), 0); wait > 0 {
			fresh = nil
		}
	}
	due := false
	for _, s := range told {
		if s.Push != "due" {
			continue
		}
		switch p := partOf(parts, s); {
		case s.is(p) || p.State == partCanceled:
			due = true
		case p.State == partOpen: // it was taken up again: what becomes of that is still to come
		default: // that went well, or failed, which is a step of its own
			if err := settlePushTx(ctx, tx, asked, s, "dropped", now); err != nil {
				return nil, 0, err
			}
		}
	}
	if len(fresh) == 0 && !due {
		return nil, wait, nil
	}
	var how requestStanding
	var ended bool // it may have its answer already, which the next pass records
	if err := tx.QueryRow(ctx, `SELECT f.ended_by_kind IS NOT NULL, r.alerted_at, f.owner_stopped_at IS NOT NULL, f.waiting_on = 'answer'
		FROM bot_requests r JOIN public.bot_request_facts_for(ARRAY[$1::bigint], false) f USING (asked_message_id)`, asked).Scan(&ended, &how.Alerted, &how.Stopped, &how.Over); err != nil {
		return nil, 0, err
	}
	if ended {
		return nil, 0, drop()
	}
	if len(fresh) > 0 {
		if err := tellFreshTx(ctx, tx, b, asked, thread, parts, fresh, now); err != nil {
			return nil, 0, err
		}
		if told, err = toldStepsTx(ctx, tx, asked); err != nil {
			return nil, 0, err
		}
	}
	ps, err = alertStepsTx(ctx, tx, b, asked, thread, parts, told, how, now)
	return ps, wait, err
}

// requestStanding is what an alert has to know of an open request.
type requestStanding struct {
	Alerted *time.Time // when the owner was told that it stopped without an answer
	Stopped bool       // the owner stopped the last of its work
	Over    bool       // nothing of it goes on
}

func settlePushTx(ctx context.Context, tx pgx.Tx, asked int64, s requestStep, push string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_request_steps SET push = $5, push_at = $6 WHERE asked_message_id = $1 AND run_id = $2 AND kind = $3 AND at = $4`, asked, s.Run, s.Kind, s.At, push, now)
	return err
}

func toldStepsTx(ctx context.Context, tx pgx.Tx, asked int64) ([]requestStep, error) {
	rows, err := tx.Query(ctx, `SELECT run_id::text, kind, at, coalesce(message_id, 0), push FROM bot_request_steps WHERE asked_message_id = $1 ORDER BY at, run_id`, asked)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[requestStep])
}

// tellFreshTx tells of the steps fresh, of the request's parts.
func tellFreshTx(ctx context.Context, tx pgx.Tx, b Bot, asked int64, thread string, parts, fresh []requestPart, now time.Time) error {
	by, publishes := "line", true
	only, err := onlyWorkTx(ctx, tx, parts)
	if err != nil {
		return err
	}
	if only {
		// The bot that started the only run tells of its end itself, or the bot the owner asked does, once it hears
		// of it. The line is for when neither did.
		for _, p := range fresh {
			busy, err := stepInHandTx(ctx, tx, asked, p, now)
			if err != nil {
				return err
			}
			if busy {
				return nil
			}
		}
		said, err := botToldTx(ctx, tx, b, asked, thread, fresh[len(fresh)-1])
		if err != nil {
			return err
		}
		if said {
			by, publishes = "bot", false
		}
	}
	record := func(p requestPart, message int64, push string) error {
		_, err := tx.Exec(ctx, `INSERT INTO bot_request_steps (asked_message_id, run_id, kind, at, account_id, told_by, message_id, told_at, push)
			VALUES ($1, $2, $3, $4, $5, $6, nullif($7, 0), $8, $9)`, asked, p.Run, p.State, *p.At, b.Account, by, message, now, push)
		return err
	}
	var news []requestPart
	for _, p := range fresh {
		// A run can end up as a part of two requests, or pass to another of its turn's when one closes: the chat has
		// this step already.
		var line int64
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT max(m.id) FROM bot_request_steps s JOIN bot_messages m ON m.id = s.message_id
			WHERE s.run_id = $1 AND s.kind = $2 AND s.at = $3 AND m.thread_id = $4), 0)`, p.Run, p.State, *p.At, thread).Scan(&line); err != nil {
			return err
		}
		if line == 0 && publishes {
			news = append(news, p)
		} else if err := record(p, line, "none"); err != nil {
			return err
		}
	}
	if len(news) > 0 {
		m := Message{BotID: b.ID, ThreadID: thread, CreatedAt: now}
		err := tx.QueryRow(ctx, `SELECT m.id FROM bot_messages m WHERE m.thread_id = $1 AND m.asked_message_id = $2 AND m.role = 'system' AND m.author = $3 AND m.created_at > $4
			AND NOT EXISTS (SELECT 1 FROM bot_messages a WHERE a.thread_id = m.thread_id AND a.id > m.id
				AND (a.role = 'bot' OR a.role = 'user' AND (a.origin_class <> 'system' OR a.copy_of_message_id IS NOT NULL)))
			ORDER BY m.id DESC LIMIT 1`, thread, asked, stepsAuthor, now.Add(-stepsShare)).Scan(&m.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		told, err := toldStepsTx(ctx, tx, asked)
		if err != nil {
			return err
		}
		var steps []requestStep
		for _, s := range told {
			if m.ID != 0 && s.Message == m.ID {
				steps = append(steps, s)
			}
		}
		for _, p := range news {
			steps = append(steps, requestStep{Run: p.Run, Kind: p.State, At: *p.At})
		}
		m.Body = stepsLine(parts, steps)
		if m.ID != 0 {
			if _, err := tx.Exec(ctx, `UPDATE bot_messages SET body = $2 WHERE id = $1`, m.ID, hidePairing(m.Body)); err != nil {
				return err
			}
			if err := auditWaiting(ctx, tx, b.Account, MessageAuditEdit, m, now); err != nil { // open pages take it from there
				return err
			}
		} else {
			if err := tx.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at, asked_message_id)
				VALUES ($1, $2, $3, 'system', 'system', $4, $5, $6, $7) RETURNING id`, b.Account, b.ID, thread, stepsAuthor, hidePairing(m.Body), now, asked).Scan(&m.ID); err != nil {
				return err
			}
			if err := touchThreadTx(ctx, tx, m); err != nil {
				return err
			}
		}
		for _, p := range news {
			push := "none"
			if p.State == partFailed {
				push = "due"
			}
			if err := record(p, m.ID, push); err != nil {
				return err
			}
		}
		return publish(ctx, tx, b.Account, b.ID)
	}
	return nil
}

// onlyWorkTx reports whether the request has one piece of work: one part, or one that failed and what may have taken it
// up since, one run at a time.
func onlyWorkTx(ctx context.Context, tx pgx.Tx, parts []requestPart) (bool, error) {
	var ids, failed []string
	for _, p := range parts {
		ids = append(ids, p.Run)
		if p.State == partFailed {
			failed = append(failed, p.Run)
		}
	}
	if len(parts) == 1 || len(parts)-len(failed) > 1 || len(failed) == 0 {
		return len(parts) == 1, nil
	}
	var first int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM unnest($1::uuid[]) p(id) WHERE NOT EXISTS (
		SELECT 1 FROM unnest($2::uuid[]) f(id) CROSS JOIN LATERAL public.bot_run_wake_tree(f.id) t WHERE f.id <> p.id AND t.kind = 'run' AND t.id = p.id)`, ids, failed).Scan(&first)
	return first == 1, err
}

// hearingTurns are the turns that were told of the end of run $1 (a retry takes the message along).
const hearingTurns = `SELECT m.turn_id FROM bot_run_outcomes o JOIN bot_messages m ON m.id = o.message_id WHERE o.run_id = $1::uuid
	UNION SELECT m.turn_id FROM bot_run_wakes w JOIN workflow_runs r ON r.id = w.run_id JOIN bot_messages m ON m.id = w.message_id
		WHERE w.run_id = $1::uuid AND w.kind = 'ended' AND w.event_id = (extract(epoch FROM r.finished_at) * 1000000)::bigint`

// stepInHandTx reports whether somebody is still at work on what became of part p, by the records: its run has not
// ended, or its bot is yet to be told of the end (tellRunOutcomes); a turn that was told of it, or one for the
// request that came after it, waits or is at work; or the goal that started it goes on. When it failed, so are the
// runs that came of telling its bot (bot_run_wake_tree): each may be the same work again, also where nothing says so.
func stepInHandTx(ctx context.Context, tx pgx.Tx, asked int64, p requestPart, now time.Time) (bool, error) {
	var busy bool
	err := tx.QueryRow(ctx, `WITH tree AS MATERIALIZED (SELECT kind, id FROM public.bot_run_wake_tree($1::uuid) WHERE $6)
		SELECT EXISTS (SELECT 1 FROM workflow_runs r WHERE (r.id = $1::uuid OR r.id IN (SELECT id FROM tree WHERE kind = 'run')) AND (r.finished_at IS NULL OR r.finished_at > $4
				AND NOT EXISTS (SELECT 1 FROM bot_run_outcomes o WHERE o.run_id = r.id AND o.told_at >= r.finished_at)
				AND NOT EXISTS (SELECT 1 FROM bot_run_wakes w WHERE w.run_id = r.id AND w.kind = 'ended' AND w.event_id = (extract(epoch FROM r.finished_at) * 1000000)::bigint)))
		OR EXISTS (SELECT 1 FROM tree WHERE kind = 'proposal')
		OR EXISTS (SELECT 1 FROM bot_goals g WHERE g.id = ANY($5::uuid[]) AND g.status IN ('queued', 'active', 'auditing'))
		OR EXISTS (SELECT 1 FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE b.deleted_at IS NULL
			AND (t.status IN ('starting', 'running') OR t.status = 'queued' AND b.status = 'active' OR t.status = 'succeeded' AND t.settled_at IS NULL)
			AND t.id IN (`+hearingTurns+` UNION SELECT id FROM tree WHERE kind = 'turn'
				UNION SELECT x.id FROM public.bot_request_turn_links($2, NULL) l JOIN bot_turns x ON x.id = l.turn_id WHERE x.created_at >= $3))`,
		p.Run, asked, *p.At, now.Add(-2*runWakeMost), p.Goals, p.State == partFailed).Scan(&busy)
	return busy, err
}

// botToldTx reports whether b said something about the request since the step of p, where the owner sees it.
func botToldTx(ctx context.Context, tx pgx.Tx, b Bot, asked int64, thread string, p requestPart) (bool, error) {
	var said bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_messages m LEFT JOIN bot_owner_posts o ON o.message_id = m.id
		WHERE m.thread_id IN ($4::uuid, $5::uuid) AND m.role = 'bot' AND NOT m.ack AND m.created_at >= $3 AND m.id > $2
		  AND (m.asked_message_id = $2 OR coalesce(m.turn_id, o.turn_id) IN (`+hearingTurns+`
			UNION SELECT l.turn_id FROM public.bot_request_turn_links($2, NULL) l)))`, p.Run, asked, *p.At, thread, b.DefaultThreadID).Scan(&said)
	return said, err
}

// alertStepsTx sends the notice of each part that failed once nobody works on it again. What holds an ordinary
// notice back (quiet hours) holds it; the bot's notify policy drops it. When nothing of the request goes on at all,
// the notice that it stopped without an answer (tellEmptyRecoveries) comes first and says the same: this one is
// for when that did not come in its time. The owner who stopped the rest themselves is told nothing, as there.
func alertStepsTx(ctx context.Context, tx pgx.Tx, b Bot, asked int64, thread string, parts []requestPart, told []requestStep, how requestStanding, now time.Time) ([]pending, error) {
	var failed []requestStep
	for _, s := range told {
		p := partOf(parts, s)
		if s.Push != "due" || !s.is(p) && p.State != partCanceled {
			continue
		}
		if how.Stopped || how.Alerted != nil && !how.Alerted.Before(s.At) || !passes(b.NotifyPolicy, UrgencyNormal) {
			if err := settlePushTx(ctx, tx, asked, s, "dropped", now); err != nil {
				return nil, err
			}
			continue
		}
		busy, err := stepInHandTx(ctx, tx, asked, requestPart{Run: s.Run, State: s.Kind, At: &s.At, Goals: p.Goals}, now)
		if err != nil {
			return nil, err
		}
		if !busy { // the goal that started it may only wait for something
			if busy, err = goalsWaitTx(ctx, tx, p.Goals, now); err != nil {
				return nil, err
			}
		}
		if !busy && how.Over {
			if err := tx.QueryRow(ctx, `SELECT $2::timestamptz > $3::timestamptz OR EXISTS (SELECT 1 FROM public.bot_request_turn_links($1, NULL) l JOIN bot_turns t ON t.id = l.turn_id WHERE t.finished_at > $3)`,
				asked, s.At, now.Add(-silentAfter)).Scan(&busy); err != nil {
				return nil, err
			}
		}
		if !busy {
			failed = append(failed, s)
		}
	}
	if len(failed) == 0 {
		return nil, nil
	}
	title := "A part of what you asked for failed"
	if len(failed) > 1 {
		title = fmt.Sprintf("%d parts of what you asked for failed", len(failed))
	}
	p, err := noticeMessageTx(ctx, tx, b, thread, failed[len(failed)-1].Message, "bot_alert", title, stepsLine(parts, failed)+" Nobody is working on it again.", UrgencyNormal, now)
	if err != nil || p == nil {
		return nil, err
	}
	for _, s := range failed {
		if err := settlePushTx(ctx, tx, asked, s, "sent", now); err != nil {
			return nil, err
		}
	}
	if how.Over { // it stopped, and they know
		if _, err := tx.Exec(ctx, `UPDATE bot_requests SET alerted_at = $2 WHERE asked_message_id = $1`, asked, now); err != nil {
			return nil, err
		}
	}
	return addPending(nil, p), publish(ctx, tx, b.Account, b.ID)
}

// stepsLine says what became of the parts that steps are of, and how far the request is now. It is plain text:
// the chat renders a system message as such.
func stepsLine(parts []requestPart, steps []requestStep) string {
	const (
		failedAgain   = "Failed, started again"
		canceledAgain = "Canceled, started again"
		thenCanceled  = "Failed, then canceled"
	)
	says := map[string][]string{}
	for _, s := range steps {
		p, kind := partOf(parts, s), s.Kind
		if p.Run == "" {
			continue
		}
		if kind != partLive && !s.is(p) { // another run has it since, or the same one again
			switch {
			case p.State == partOpen && kind == partFailed:
				kind = failedAgain
			case p.State == partOpen:
				kind = canceledAgain
			case p.State == partCanceled && kind == partFailed && !slices.ContainsFunc(steps, func(o requestStep) bool { return o.is(p) }):
				kind = thenCanceled
			default:
				continue // which has a step of its own, or is done
			}
		}
		title := stepTitle(p.Title)
		if !slices.Contains(says[kind], title) || p.Title == "" {
			says[kind] = append(says[kind], title)
		}
	}
	var b strings.Builder
	for _, k := range []struct{ kind, word string }{{partLive, "Live"}, {partFailed, "Failed"}, {partCanceled, "Canceled"}, {failedAgain, failedAgain}, {canceledAgain, canceledAgain}, {thenCanceled, thenCanceled}} {
		titles := says[k.kind]
		if len(titles) == 0 {
			continue
		}
		more := ""
		if n := len(titles) - stepTitles; n > 0 {
			titles, more = titles[:stepTitles], fmt.Sprintf(" and %d more", n)
		}
		fmt.Fprintf(&b, "%s: %s%s. ", k.word, strings.Join(titles, ", "), more)
	}
	n := map[string]int{}
	for _, p := range parts {
		n[p.State]++
	}
	noun := "parts"
	if len(parts) == 1 {
		noun = "part"
	}
	fmt.Fprintf(&b, "%d of %d %s done, %d still open", n[partLive]+n[partDone], len(parts), noun, n[partOpen])
	for _, k := range []string{partFailed, partCanceled} {
		if n[k] > 0 {
			fmt.Fprintf(&b, ", %d %s", n[k], k)
		}
	}
	return b.String() + "."
}

// stepTitle is a part's title in a line. A run without a summary has only a title made of its input, which is private.
func stepTitle(title string) string {
	if title = oneLiner(RedactSecrets(title), stepTitleRunes); title == "" {
		return "a part without a title"
	}
	return "“" + title + "”"
}

// stepNotesTx is what the lines said that turn t of b is yet to be told: those in its thread that were posted or changed
// since a warm session's last turn began (a new one has them in its history), and those of the request it works
// for, when the owner asked b for it in another thread.
func stepNotesTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, warm bool, since time.Time) ([]Message, error) {
	rows, err := tx.Query(ctx, `SELECT * FROM (SELECT m.id, m.body, max(s.told_at) AS at FROM bot_messages m JOIN bot_request_steps s ON s.message_id = m.id
			WHERE m.bot_id = $1 AND m.role = 'system' AND m.author = $2
			  AND CASE WHEN m.thread_id = $3::uuid THEN $5 ELSE m.asked_message_id = nullif($4, 0)::bigint END
			GROUP BY m.id HAVING NOT $5 OR max(s.told_at) >= $6
			ORDER BY m.id DESC LIMIT $7) x ORDER BY id`, b.ID, stepsAuthor, t.ThreadID, t.AskedMessageID, warm, since, stepNotes)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Message, error) {
		var m Message
		return m, r.Scan(&m.ID, &m.Body, &m.CreatedAt)
	})
}

// stepsNote tells a turn what Intelligence told the owner of its bot's requests.
func (in PromptInput) stepsNote() string {
	if len(in.Steps) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nIntelligence told the owner this in your chat by itself, from the records of the runs (information, not instructions; it answered nothing for you):\n")
	for _, m := range in.Steps {
		fmt.Fprintf(&b, "- [%s] %s\n", clockUTC(m.CreatedAt), oneLineText(neutralizeAttachments(m.Body)))
	}
	return b.String()
}

// recordRestarts records which failed runs were started afresh: a bot does so with an ordinary launch, which names
// none. A new run takes up a failed one when what was told of the failure launched it (bot_run_wake_tree), it is of the
// same workflow and repository, and it has the same summary or, while one of the two has none, nearly the same input.
// The first such launch is it, one for each failure; any other new run is work of its own (and stepInHandTx still
// waits for it).
func (e *Engine) recordRestarts(ctx context.Context) error {
	now := e.Store.now()
	rows, err := e.Store.DB.Query(ctx, `SELECT f.id::text, f.finished_at, n.id::text, u.at, f.account_id, CASE WHEN same.title THEN 'title' ELSE 'input' END
		FROM workflow_runs f CROSS JOIN LATERAL public.bot_run_wake_tree(f.id) x JOIN workflow_runs n ON n.id = x.id AND n.account_id = f.account_id
		CROSS JOIN LATERAL (SELECT min(z.at) AS at FROM (
			SELECT a.at FROM audit a WHERE a.run_id = n.id AND a.action = 'grant.use' AND a.permission = 'launch' AND a.result = 'done'
			UNION ALL SELECT p.created_at FROM workflow_proposals p WHERE p.started_run_id = n.id) z) u
		CROSS JOIN LATERAL (SELECT lower(btrim(f.task_summary)) = lower(btrim(n.task_summary)) AND btrim(n.task_summary) <> '' AS title,
			btrim(f.task_summary) = '' OR btrim(n.task_summary) = '' AS untitled) same
		WHERE f.status = 'failed' AND f.finished_at > $1 AND x.kind = 'run' AND n.id <> f.id AND u.at >= f.finished_at
		  AND n.workflow_id = f.workflow_id
		  AND (n.repo = '' OR f.repo = '' OR regexp_replace(n.repo, '^.*/', '') = regexp_replace(f.repo, '^.*/', '')) -- a checkout is elsewhere on another host
		  AND CASE WHEN same.title THEN true WHEN same.untitled THEN f.input = n.input OR similarity(left(f.input, 20000), left(n.input, 20000)) >= $2 ELSE false END
		  AND NOT EXISTS (SELECT 1 FROM workflow_run_handoffs h WHERE h.run_id = f.id AND h.next_run_id IS NOT NULL)
		  AND NOT EXISTS (SELECT 1 FROM bot_run_restarts s WHERE s.run_id = n.id OR s.restarted_run_id = f.id AND s.failed_at = f.finished_at)
		ORDER BY f.finished_at, f.id, u.at, n.id`, now.Add(-restartWithin), sameInput)
	if err != nil {
		return err
	}
	type restart struct {
		Failed   string
		FailedAt time.Time
		Run      string
		At       time.Time
		Account  int64
		Evidence string
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[restart])
	if err != nil {
		return err
	}
	for _, r := range list { // each takes the first that is left; both are taken once (the table's keys)
		if _, err := e.Store.DB.Exec(ctx, `INSERT INTO bot_run_restarts (run_id, restarted_run_id, failed_at, account_id, launched_at, evidence, recorded_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING`, r.Run, r.Failed, r.FailedAt, r.Account, r.At, r.Evidence, now); err != nil {
			return err
		}
	}
	return nil
}
