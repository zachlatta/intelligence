package bot

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// A decision can be about a request that waits for the owner by itself: a proposal, a permission (a request
// for an agent approval token) or a run at its sign-off (bot_owner_posts.request_*; README, Bots: Needs you).
// The owner then has one row for both, the request's own, and the post closes as the request is settled,
// by triggers on the requests' tables. A post never settles its request.

// postRequest is the request a decision is about. Kind "" is none.
type postRequest struct {
	Kind string // proposal, permission or run (bot_owner_posts.request_kind)
	ID   string
	Ask  int64 // of a run: its newest event as the post was made
}

// words name the request: "the proposal <id>".
func (q postRequest) words() string {
	return map[string]string{"proposal": "the proposal", "permission": "the request for a permission", "run": "the sign-off of run"}[q.Kind] + " " + q.ID
}

// maxRequestLinks is how many links to requests a post is looked through for.
const maxRequestLinks = 50

// requestLinkRe is a link to a request's page, or to it on the page that lists its kind.
var requestLinkRe = regexp.MustCompile(`(?i)/(?:workflow-proposals/|workflow-runs/|agent-tokens(?:/|/?#token-))([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\b`)

// requestsSQL is account $1's requests with ids $2, and what became of each, empty while it waits for the owner.
const requestsSQL = `SELECT x.kind, x.id::text, x.ask, owner_request_outcome(x.kind, x.id, x.ask) FROM (
		SELECT 'proposal' AS kind, p.id, 0::bigint AS ask FROM workflow_proposals p WHERE p.account_id = $1 AND p.id = ANY($2::uuid[])
		UNION ALL SELECT 'permission', t.id, 0 FROM agent_approval_tokens t WHERE t.account_id = $1 AND t.id = ANY($2::uuid[])
		UNION ALL SELECT 'run', r.id, coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id), 0)
			FROM workflow_runs r WHERE r.account_id = $1 AND r.id = ANY($2::uuid[])) x`

// postRequestTx is the request a decision with text is about: named, which must be one that waits for the
// owner, or, with none named, the one that text links to, if exactly one of those does.
func postRequestTx(ctx context.Context, tx pgx.Tx, account int64, named, text string) (postRequest, error) {
	var ids []string
	if named = strings.ToLower(strings.TrimSpace(named)); named != "" {
		if !uuidRe.MatchString(named) {
			return postRequest{}, bad("--request names a proposal, a permission request or a run by its whole id")
		}
		ids = []string{named}
	} else {
		for _, m := range requestLinkRe.FindAllStringSubmatch(text, maxRequestLinks) {
			if id := strings.ToLower(m[1]); !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return postRequest{}, nil
	}
	rows, err := tx.Query(ctx, requestsSQL, account, ids)
	if err != nil {
		return postRequest{}, err
	}
	var open []postRequest
	var q postRequest
	var outcome string
	known := 0
	if _, err := pgx.ForEachRow(rows, []any{&q.Kind, &q.ID, &q.Ask, &outcome}, func() error {
		known++
		if outcome == "" {
			open = append(open, q)
		}
		return nil
	}); err != nil {
		return postRequest{}, err
	}
	switch {
	case len(open) == 1:
		return open[0], nil
	case named == "":
		return postRequest{}, nil
	case known == 0:
		return postRequest{}, &Error{Status: 404, Msg: "no proposal, permission request or run " + named}
	default:
		return postRequest{}, conflict("%s does not wait for the owner now: it was settled, or is a run that is not at a sign-off", named)
	}
}

// settledWords says what became of the request of a post that closed with it (ownerPost.Outcome).
func (p ownerPost) settledWords() string {
	did := map[string]string{
		"approved":  "was approved",
		"not_now":   "was not approved: not now",
		"answered":  "was answered, and not approved",
		"withdrawn": "was withdrawn",
		"expired":   "expired before the owner decided",
		"stale":     "is out of date: what it would change has changed since",
		"canceled":  "ended: the run was canceled",
	}[p.Outcome]
	return p.Request.words() + " " + did
}

// toldByRequest is how long a goal waits to hear of its request from what settled it (workflow's TellAskers,
// at once and each minute), with the words of whoever did, before it is told here.
const toldByRequest = "90 seconds"

// settledGoals picks the decisions p, closed with their request, whose goal has not gone on and still waits,
// with nothing left to answer: the request expired, was not the bot's own, or was a run's sign-off.
const settledGoals = `p.reason = 'decision' AND p.request_outcome <> '' AND p.closed_at > now() - interval '7 days'
	AND EXISTS (SELECT 1 FROM bot_goals w WHERE w.id = p.goal_id AND w.status = 'needs_input')
	AND (p.request_kind = 'run' OR p.request_outcome NOT IN ('approved', 'not_now') OR p.closed_at <= now() - interval '` + toldByRequest + `')
	AND NOT EXISTS (SELECT 1 FROM bot_owner_posts l WHERE l.goal_id = p.goal_id AND l.reason = 'decision' AND l.created_at > p.created_at)
	AND NOT EXISTS (SELECT 1 FROM bot_turns n WHERE n.goal_id = p.goal_id AND n.created_at > p.closed_at)`

// settlePostsTx closes b's decisions whose request is settled and which no trigger closed (it expired, or
// went out of date), and has the goals that waited for one go on.
func (s *Store) settlePostsTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts p SET status = 'withdrawn', closed_at = now(), request_outcome = owner_request_outcome(p.request_kind, p.request_id, p.request_ask_id)
		WHERE p.bot_id = $1 AND p.request_id IS NOT NULL AND p.status IN ('waiting', 'posted')
		  AND owner_request_outcome(p.request_kind, p.request_id, p.request_ask_id) <> ''`, b.ID); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT `+postColumns+` FROM bot_owner_posts p WHERE p.bot_id = $1 AND `+settledGoals, b.ID)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ownerPost, error) { return scanPost(r) })
	if err != nil {
		return err
	}
	for _, p := range list {
		g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE id = $1::uuid AND status = 'needs_input' FOR UPDATE`, p.GoalID))
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		text := fmt.Sprintf("Your question to the owner, %q, is closed: %s. They need not answer it as well.\n\n"+
			"Go on with what that lets you do, and do nothing that was not approved. This message is from Intelligence.", oneLiner(p.Title, 200), p.settledWords())
		if err := s.answerWithDecisionTx(ctx, tx, account, b, g, text, now); err != nil {
			return err
		}
	}
	return nil
}
