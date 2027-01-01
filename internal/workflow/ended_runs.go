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
	ID, Title                              string
	Dropped, FinishedIn, Mentioned, Legacy bool
	Why                                    string // why it ended, a sentence
	// A link from prose alone is marked Mentioned. Only recorded links count
	// toward the morning decision, which is saved even if the work later resumes.
	ReplacedBy, ReplacedByTitle string
	Again                       string
}

// SendEndedRunDigests lists newly ended runs without their own notice and sends
// one morning notice per account if any work was dropped.
func (e *Engine) SendEndedRunDigests(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT a.id, coalesce(z.value->>'time_zone', '') FROM accounts a
		LEFT JOIN settings z ON z.account_id = a.id AND z.scope = 'owner' AND z.key = 'time_zone' ORDER BY a.id`)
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
		// Another server doing the same holds this until it commits, and then the row is there. It is moot until there is a drop to tell of.
		var list int64
		err := tx.QueryRow(ctx, `INSERT INTO notices (account_id, kind, dedupe_key, status, created_at)
			VALUES ($1, 'runs.ended', 'runs.ended:' || $2::date, 'moot', $3) ON CONFLICT (account_id, dedupe_key) DO NOTHING RETURNING id`, account, day, now).Scan(&list)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		drops, err := morningDrops(ctx, tx, account, day)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE notices SET data = data || jsonb_build_object('dropped_run_ids', $2::text[]) WHERE id = $1`, list, drops); err != nil || len(drops) == 0 {
			return err
		}
		runs, err := EndedRuns(ctx, tx, account, day)
		if err != nil {
			return err
		}
		dropped, _ := SplitEndedRuns(runs)
		if len(dropped) != len(drops) {
			return errors.New("could not load every dropped run")
		}
		p := endedRunsPush(account, day, dropped)
		// The phone app drops kinds it does not know (NotificationFilter in android/), so this is a
		// workflow_failed notice. Its conversation is no run's: it must not count as one's own notice.
		event, err := webpush.RecordEvent(ctx, tx, account, webpush.NotificationEvent{Kind: "workflow_failed", ConversationID: p.msg.Tag,
			ConversationTitle: "Dropped runs", Title: p.msg.Title, Body: p.msg.Body, URL: p.msg.URL, Tag: p.msg.Tag, CreatedAt: now})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE notices SET status = 'sent', sent_at = $2, data = data || jsonb_build_object('event_id', $3::bigint) WHERE id = $1`, list, now, event); err != nil {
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
		lines = append(lines, line)
	}
	return pendingPush{accountID: account, msg: webpush.Message{
		Title: fmt.Sprintf("%d dropped %s", len(runs), plural(len(runs), "run", "runs")),
		Body:  strings.Join(lines, "\n"),
		URL:   "/ended-runs/" + day,
		Tag:   "ended-runs",
	}}
}

// SplitEndedRuns separates the notice from the rest of the day's page.
func SplitEndedRuns(runs []EndedRun) (dropped, other []EndedRun) {
	i := 0
	for i < len(runs) && runs[i].Dropped {
		i++
	}
	return runs[:i], runs[i:]
}

// Querier is what EndedRuns reads with: a transaction, or an account's read-only pool.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// EndedRuns returns the morning's drops first, then its other runs, newest first in each group.
func EndedRuns(ctx context.Context, q Querier, account int64, day string) ([]EndedRun, error) {
	handoffs, err := runHandoffs(ctx, q, account, day, listedRuns)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT r.id::text, r.title, r.task_summary, r.status, r.error,
			r.orchestrator_id = '' AND r.project_agent_id = '' AND r.fixed_action = '' AND NOT EXISTS (SELECT 1 FROM workflow_direct_runs dr WHERE dr.run_id = r.id AND dr.builder_agent_id <> ''),
			r.fixed_action <> '',
			w.deleted_at IS NOT NULL,
			coalesce(d.data->'dropped_run_ids' ? r.id::text,false) AS dropped, d.data->'dropped_run_ids' IS NULL,
			coalesce(c.dropped_because,c.text, ''), c.step IS NOT NULL, coalesce(c.caller->>'kind', ''), coalesce(k.name, ''), c.agent_token_id IS NOT NULL, coalesce(b.name, ''), coalesce(c.actor_agent_id, ''),
			coalesce((SELECT a.title FROM recorded_agents a WHERE a.host = t.requested_host AND a.id = nullif(c.actor_agent_id, '') LIMIT 1), '')
		FROM (`+listedRuns+`) listed
		JOIN notices d ON d.account_id=$1 AND d.dedupe_key='runs.ended:' || $2::date
		JOIN workflow_runs r ON r.id = listed.run_id AND r.account_id=d.account_id
		JOIN workflows w ON w.id = r.workflow_id
		LEFT JOIN LATERAL (SELECT * FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'cancel' ORDER BY e.id DESC LIMIT 1) c ON true
		LEFT JOIN workflow_api_keys k ON k.id = c.api_key_id
		LEFT JOIN agent_approval_tokens t ON t.id = c.agent_token_id
		LEFT JOIN bots b ON b.id = t.bot_id
		ORDER BY dropped DESC, r.finished_at DESC NULLS LAST, r.id`, account, day)
	if err != nil {
		return nil, err
	}
	type ended struct {
		EndedRun
		status, errText     string
		nothingRan, deleted bool
		fixed               bool // a fixed action, which is not retried
		c                   canceledBy
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ended, error) {
		var r ended
		var title, summary string
		err := row.Scan(&r.ID, &title, &summary, &r.status, &r.errText, &r.nothingRan, &r.fixed, &r.deleted,
			&r.Dropped, &r.Legacy, &r.c.text, &r.c.byOrchestrator, &r.c.caller, &r.c.apiKey, &r.c.agentToken, &r.c.bot, &r.c.agent, &r.c.agentTitle)
		h := handoffs[r.ID].next
		r.ReplacedBy, r.ReplacedByTitle, r.FinishedIn = h.id, h.title, h.finishedIn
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
		if r.fixed {
			r.Again = ""
		} else if r.deleted {
			r.Again = "Its workflow was deleted, so it cannot be run again."
		}
		if !r.Dropped && (!r.Legacy || r.ReplacedBy != "") {
			r.Again = ""
		}
		if r.ReplacedBy == "" {
			r.ReplacedBy, r.ReplacedByTitle = next.id, next.title
			r.Mentioned = next.id != ""
		}
		if r.ReplacedBy != "" {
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
	case c.apiKey != "":
		who = "Canceled with the API key " + c.apiKey
		if strings.HasPrefix(c.text, "Canceled by API key ") {
			return who + "."
		}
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
