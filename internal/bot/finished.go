package bot

import (
	"context"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

// A turn whose agent finished, but never went idle. An agent whose command never ends can go on without it, do the
// rest, record what it did and say its last word, while Paseo has it running for that one command. Its lane, and a goal's
// next round, would wait for the turn's limit. So once nothing new has come for finishedQuiet, with its host reporting
// all the while, the turn ends as if the agent were idle (finalize), and the agent is stopped. Anything that leaves a doubt
// leaves the turn to its limit (time_limit.go): ending a turn at work loses more than a slow one costs.
const (
	finishedQuiet = 5 * time.Minute
	finishedFresh = time.Minute     // how old its host's last report may be, and how far apart two of them that count as in a row
	finishedLag   = 2 * time.Second // an agent's status this much newer than its transcript tells of more that is still to come
)

// notDone finds words of an agent that does not mean to stop yet: it waits, left work running, or says what it does next.
// It takes more texts than it should, which only leaves their turns to their limit.
var notDone = regexp.MustCompile(`(?i)\b(wait(s|ing)?|background|still|until|once|when (it|they|the|that|this)|as soon as|in progress|shortly|let me|i'll|i’ll|i will|i'm going|i’m going|going to|come back|check back|report back|stand(ing)? by|hold on|monitor(s|ing)?|in a (moment|minute|bit))\b|^\W*\w+ing\b|(:|…|\.\.\.)\s*$`)

// leftRunning is the condition on a tool call e that it left something running that the agent may come back to.
const leftRunning = `(e.tool IN ('Monitor', 'ScheduleWakeup', 'CronCreate', 'Workflow')
	OR e.item->'detail'->>'output' ~* '^\W*(command running in (the )?background|process running with session id|async agent launched)')`

// finishedEntry is what looksFinished reads of a transcript entry.
type finishedEntry struct {
	start, end         int
	kind, status, text string
	left               bool
}

// reader reads the turn's rows, in a transaction or out of one.
type reader interface {
	querier
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// reportsInRow are a host's reports of a turn's agent, one soon after the other, as this engine has seen them.
type reportsInRow struct{ first, last time.Time }

// reportedSince is since when x's host has reported x's agent without a break, by what this engine has seen; ok is false when
// it does not now. The count is kept in memory, as missingFor's is: an engine that starts counts from its own first look.
func (e *Engine) reportedSince(x running, now time.Time) (since time.Time, ok bool) {
	e.missingMu.Lock()
	defer e.missingMu.Unlock()
	if !x.agentKnown || x.hostAwaySince != nil || x.reportedAt == nil || now.Sub(*x.reportedAt) > finishedFresh {
		delete(e.reported, x.id)
		return time.Time{}, false
	}
	r, seen := e.reported[x.id]
	if !seen || x.reportedAt.Sub(r.last) > finishedFresh {
		r.first = *x.reportedAt
	}
	r.last = latest(r.last, x.reportedAt)
	if e.reported == nil {
		e.reported = map[string]reportsInRow{}
	}
	e.reported[x.id] = r
	return r.first, true
}

// looksFinished reports whether x's agent, still running, has finished its turn as far as can be told, and for how long its
// host has gone on reporting nothing new of it: 0 while the host does not report.
func (e *Engine) looksFinished(ctx context.Context, q reader, x running, now time.Time) (quiet time.Duration, ok bool, err error) {
	since, reporting := e.reportedSince(x, now) // first: every pass must see every turn, or a break would go unseen
	if x.runtime != RuntimePaseo || !x.agentKnown || x.agentStatus != "running" || x.steerPending || !x.heard ||
		x.updatedAt == nil || x.lastAt == nil || x.receivedAt == nil || x.updatedAt.After(latest(*x.lastAt, x.receivedAt).Add(finishedLag)) {
		return 0, false, nil
	}
	if !x.round() && x.outcome == "" && !x.replied {
		return 0, false, nil
	}
	// Cheap first: nearly every agent at work ends on something else than a text.
	var recorded bool
	var seq int
	var last string
	if err := q.QueryRow(ctx, `SELECT t.reply_held_at IS NULL AND ($2 = false OR EXISTS (SELECT 1 FROM bot_goal_events g WHERE g.turn_id = t.id AND g.kind = 'checkpoint')), t.transcript_seq,
			coalesce((SELECT e.kind FROM transcript_entries e WHERE e.host = t.host AND e.agent_id = t.agent_id AND e.seq_start > t.transcript_seq ORDER BY e.seq_start DESC LIMIT 1), '')
		FROM bot_turns t WHERE t.id = $1`, x.id, x.round()).Scan(&recorded, &seq, &last); err != nil || !recorded || last != "assistant_message" {
		return 0, false, err
	}
	rows, err := q.Query(ctx, `SELECT e.seq_start, e.seq_end, e.kind, e.status, CASE WHEN e.kind = 'assistant_message' THEN e.text ELSE '' END,
			coalesce(e.kind = 'tool_call' AND `+leftRunning+`, false)
		FROM transcript_entries e WHERE e.host = $1 AND e.agent_id = $2 AND e.seq_start > $3 ORDER BY e.seq_start`, x.host, x.agentID, seq)
	if err != nil {
		return 0, false, err
	}
	entries, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (y finishedEntry, err error) {
		return y, r.Scan(&y.start, &y.end, &y.kind, &y.status, &y.text, &y.left)
	})
	if err != nil || !saidLast(entries, max(seq, 0)) {
		return 0, false, err
	}
	if _, bad := DetectProviderError("", entries[len(entries)-1].text); bad {
		return 0, false, nil
	}
	if !reporting {
		return 0, true, nil
	}
	return x.reportedAt.Sub(latest(since, &x.since, x.steeredAt, x.receivedAt)), true, nil
}

// saidLast reports whether entries, a turn's own after seq, in order and none missing, end on a last word of the agent, with no
// work that it may still wait for. A tool call that is open does not count when the agent went on without it: it thought or
// spoke after that call, and then did other work to its end. Calls made at once with it show nothing.
func saidLast(entries []finishedEntry, seq int) bool {
	if len(entries) == 0 {
		return false
	}
	end := entries[len(entries)-1]
	if end.kind != "assistant_message" || notDone.MatchString(end.text) {
		return false
	}
	open, wentOn := false, false // wentOn: it had another step since the last open call
	for _, x := range entries {
		if x.start > 0 {
			if x.start > seq+1 {
				return false // a part of the transcript has not come
			}
			seq = max(seq, x.end)
		}
		switch {
		case x.left:
			return false
		case x.kind == "tool_call":
			switch x.status {
			case "completed":
				if wentOn {
					open = false
				}
			case "failed", "canceled", "cancelled":
			default:
				open, wentOn = true, false
			}
		case x.kind == "assistant_message" || x.kind == "reasoning":
			wentOn = true
		}
	}
	return !open
}

// finishedNow: x's agent has looked finished for finishedQuiet.
func (e *Engine) finishedNow(ctx context.Context, q reader, x running, now time.Time) (bool, error) {
	quiet, ok, err := e.looksFinished(ctx, q, x, now)
	wait := finishedQuiet
	if e.ordinary(x) && x.toldFor() >= wrapUpFirmAfter {
		// A recorded outcome and a final answer after the firm steer still
		// have to pass every transcript and continuous-report check above.
		wait = time.Minute
	}
	return ok && quiet >= wait, err
}
