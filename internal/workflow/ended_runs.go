package workflow

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// Runs that ended without finishing and told nobody: a run canceled by anyone, or a bot's failed
// run it did not escalate (recordFailureAlert). Each account hears of them in one notice a day.

// The digest is sent in the owner's morning: from 8 AM until noon where they are. A morning missed
// (the server was down) is made up the next one, never at night.
const (
	endedRunsFrom  = 8
	endedRunsUntil = 12
)

// endedRunsInNotice is how many runs the notice itself names; its page lists them all.
const endedRunsInNotice = 5

// EndedRun is one run of a digest, in plain words.
type EndedRun struct {
	ID, Title string
	Why       string // why it ended, a sentence
	// ReplacedBy is the run that took over from it (a retry, a follow-up, or the one its reason says
	// it was merged into) and that run's title, empty when there is none; Again then says how to run it again.
	ReplacedBy, ReplacedByTitle string
	Again                       string
}

// SendEndedRunDigests tells each account whose owner's morning it is of the runs that ended failed
// or canceled without a notice of their own and that no digest listed yet. It looks once a day an
// account; the day's row (ended_run_digests) is what a second server, or a restarted one, finds.
func (e *Engine) SendEndedRunDigests(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT a.id, coalesce(z.time_zone, '') FROM accounts a LEFT JOIN owner_time_zones z ON z.account_id = a.id ORDER BY a.id`)
	if err != nil {
		return err
	}
	type owner struct {
		account int64
		zone    string
	}
	owners, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (owner, error) {
		var o owner
		return o, row.Scan(&o.account, &o.zone)
	})
	if err != nil {
		return err
	}
	now := e.Now()
	var failures []error
	for _, o := range owners {
		local := now.In(e.ownerZone(o.zone))
		if local.Hour() < endedRunsFrom || local.Hour() >= endedRunsUntil {
			continue
		}
		if err := e.sendEndedRunDigest(ctx, o.account, local.Format(time.DateOnly), now); err != nil {
			failures = append(failures, fmt.Errorf("ended runs of account %d: %w", o.account, err))
		}
	}
	return errors.Join(failures...)
}

// ownerZone is the zone the owner last reported, else the server's own for notices.
func (e *Engine) ownerZone(name string) *time.Location {
	if name != "" {
		loc, err := time.LoadLocation(name)
		if err == nil {
			return loc
		}
		log.Printf("ended runs: time zone %q: %v", name, err)
	}
	if e.HomeZone != nil {
		return e.HomeZone
	}
	return time.UTC
}

func (e *Engine) sendEndedRunDigest(ctx context.Context, account int64, day string, now time.Time) error {
	var push *pendingPush
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		// Another server doing the same holds this until it commits, and then the row is there.
		tag, err := tx.Exec(ctx, `INSERT INTO ended_run_digests (account_id, day, checked_at) VALUES ($1, $2::date, $3) ON CONFLICT DO NOTHING`, account, day, now)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		tag, err = tx.Exec(ctx, `INSERT INTO ended_run_digest_runs (run_id, account_id, day)
			SELECT r.id, r.account_id, $2::date FROM workflow_runs r
			WHERE r.account_id = $1 AND r.status IN ('failed', 'canceled')
			  AND NOT EXISTS (SELECT 1 FROM ended_run_digest_runs d WHERE d.run_id = r.id)
			  AND NOT EXISTS (SELECT 1 FROM notification_events n WHERE n.account_id = r.account_id
			    AND n.kind = 'workflow_failed' AND n.conversation_id = 'workflow-' || r.id::text)
			ON CONFLICT DO NOTHING`, account, day)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		runs, err := EndedRuns(ctx, tx, account, day)
		if err != nil {
			return err
		}
		p := endedRunsPush(account, day, runs)
		// The phone app drops kinds it does not know (NotificationFilter in android/), so this is a
		// workflow_failed notice. Its conversation is no run's: it must not count as one's own notice.
		id, err := webpush.RecordEvent(ctx, tx, account, webpush.NotificationEvent{Kind: "workflow_failed", ConversationID: p.msg.Tag,
			ConversationTitle: "Runs that ended", Title: p.msg.Title, Body: p.msg.Body, URL: p.msg.URL, Tag: p.msg.Tag, CreatedAt: now})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ended_run_digests SET event_id = $3 WHERE account_id = $1 AND day = $2::date`, account, day, id); err != nil {
			return err
		}
		p.msg.SuppressAndroidBrowserIfSSE = true
		push = &p
		return nil
	})
	if err == nil && push != nil {
		e.pushBestEffort(ctx, *push)
	}
	return err
}

func endedRunsPush(account int64, day string, runs []EndedRun) pendingPush {
	var lines []string
	for i, r := range runs {
		if i == endedRunsInNotice {
			lines = append(lines, fmt.Sprintf("And %d more.", len(runs)-i))
			break
		}
		line := clipRunes(r.Title, 60) + ": " + clipRunes(r.Why, 120)
		if r.ReplacedBy != "" {
			line += " Replaced by " + clipRunes(r.ReplacedByTitle, 60) + "."
		}
		lines = append(lines, line)
	}
	return pendingPush{accountID: account, msg: webpush.Message{
		Title: fmt.Sprintf("%d %s ended without finishing", len(runs), plural(len(runs), "run", "runs")),
		Body:  strings.Join(lines, "\n"),
		URL:   "/ended-runs/" + day,
		Tag:   "ended-runs",
	}}
}

// Querier is what EndedRuns reads with: a transaction, or an account's read-only pool.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// EndedRuns are the runs account's digest of day listed, the latest ended first, as they stand now.
func EndedRuns(ctx context.Context, q Querier, account int64, day string) ([]EndedRun, error) {
	rows, err := q.Query(ctx, `SELECT r.id::text, r.title, r.task_summary, r.status, r.error, r.orchestrator_id = '' AND r.project_agent_id = '',
			w.deleted_at IS NOT NULL, coalesce(next.id::text, ''), coalesce(next.title, ''),
			coalesce(c.text, ''), c.step IS NOT NULL, coalesce(c.caller->>'kind', ''), coalesce(k.name, ''), c.agent_token_id IS NOT NULL, coalesce(b.name, ''), coalesce(c.actor_agent_id, ''),
			coalesce((SELECT a.title FROM recorded_agents a WHERE a.host = t.requested_host AND a.id = nullif(c.actor_agent_id, '') LIMIT 1), '')
		FROM ended_run_digest_runs d
		JOIN workflow_runs r ON r.id = d.run_id
		JOIN workflows w ON w.id = r.workflow_id
		LEFT JOIN LATERAL (SELECT n.id, coalesce(nullif(n.task_summary, ''), n.title) AS title FROM workflow_runs n
			WHERE n.account_id = r.account_id AND n.id <> r.id AND (n.retried_from_run_id = r.id OR n.continued_run_id = r.id
				-- a follow-up that started fresh says so in its events only
				OR n.id IN (SELECT f.run_id FROM workflow_run_events f WHERE f.continued_run_id = r.id)) ORDER BY n.created_at DESC LIMIT 1) next ON true
		LEFT JOIN LATERAL (SELECT * FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'cancel' ORDER BY e.id DESC LIMIT 1) c ON true
		LEFT JOIN workflow_api_keys k ON k.id = c.api_key_id
		LEFT JOIN agent_approval_tokens t ON t.id = c.agent_token_id
		LEFT JOIN bots b ON b.id = t.bot_id
		WHERE d.account_id = $1 AND d.day = $2::date
		ORDER BY r.finished_at DESC NULLS LAST, r.id`, account, day)
	if err != nil {
		return nil, err
	}
	type ended struct {
		EndedRun
		status, errText     string
		nothingRan, deleted bool
		c                   canceledBy
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ended, error) {
		var r ended
		var title, summary string
		err := row.Scan(&r.ID, &title, &summary, &r.status, &r.errText, &r.nothingRan, &r.deleted, &r.ReplacedBy, &r.ReplacedByTitle,
			&r.c.text, &r.c.byOrchestrator, &r.c.caller, &r.c.apiKey, &r.c.agentToken, &r.c.bot, &r.c.agent, &r.c.agentTitle)
		r.Title = runPushLabel(summary, title)
		return r, err
	})
	if err != nil {
		return nil, err
	}
	var texts []string
	for _, r := range found {
		texts = append(texts, r.c.text, r.errText)
	}
	named, err := runsNamed(ctx, q, account, texts)
	if err != nil {
		return nil, err
	}
	runs := make([]EndedRun, 0, len(found))
	for _, r := range found {
		if r.Title = plainRunTitle(r.Title); r.Title == "" {
			r.Title = "Workflow run"
		}
		var next runNamed
		switch {
		case r.status == Canceled:
			r.c.text, next = withoutRunIDs(r.c.text, r.ID, named)
			r.Why = r.c.why()
			r.Again = "To go on with it, open it and send a follow-up."
		default:
			r.errText, next = withoutRunIDs(r.errText, r.ID, named)
			r.Why = plainFailureError(r.errText)
			if r.nothingRan {
				r.Why = nothingRanText(r.errText)
			}
			r.Why = webpush.PlainTitle(upperFirst(r.Why))
			r.Again = "To run it again, open it and tap Retry."
		}
		if r.deleted {
			r.Again = "Its workflow was deleted, so it cannot be run again."
		}
		if r.ReplacedBy == "" {
			r.ReplacedBy, r.ReplacedByTitle = next.id, next.title
		}
		if r.ReplacedBy != "" {
			r.Again = ""
			if r.ReplacedByTitle = plainRunTitle(r.ReplacedByTitle); r.ReplacedByTitle == "" {
				r.ReplacedByTitle = "a new run"
			}
		}
		runs = append(runs, r.EndedRun)
	}
	return runs, nil
}

// canceledBy is who canceled a run, from its cancel event, and the reason they gave.
type canceledBy struct {
	text, caller, apiKey, bot  string
	agent, agentTitle          string // who used the agent token: the name it gave (internal/caller), and that agent's title
	agentToken, byOrchestrator bool
}

func (c canceledBy) why() string {
	who := "Canceled; who did it was not recorded"
	switch {
	case c.apiKey != "": // the event's text says only this
		return "Canceled with the API key " + c.apiKey + "."
	case c.bot != "":
		who = "The bot " + c.bot + " canceled it"
	case c.agentToken:
		switch title := webpush.PlainTitle(c.agentTitle); {
		case title != "":
			who = clipRunes(title, 60) + " canceled it"
		case c.agent != "":
			who = caller.Words(c.agent) + " canceled it"
		default:
			who = "An agent whose name was not recorded canceled it"
		}
	case c.byOrchestrator:
		who = "Its own agent canceled it"
	case c.caller == "browser":
		who = "You canceled it in a browser"
	case c.caller == "server":
		who = "Intelligence canceled it"
	}
	if reason := webpush.PlainTitle(c.text); reason != "" {
		return who + ": " + clipRunes(reason, 260)
	}
	return who + "."
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	return strings.ToUpper(string(r[:1])) + string(r[1:])
}
