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

// Check before either a chat post or a phone notice is written. A direct
// notice can bypass postRequestTx, and an explicit id can accompany other links.
func proposalNoticeHeldTx(ctx context.Context, tx pgx.Tx, account int64, named, text string) (bool, error) {
	ids := proposalNoticeIDs(named, text)
	if len(ids) == 0 {
		return false, nil
	}
	var held bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_proposal_bot_waits
 WHERE account_id=$1 AND proposal_id=ANY($2::uuid[]))`, account, ids).Scan(&held)
	return held, err
}

func proposalNoticeIDs(named, text string) []string {
	var ids []string
	if id := strings.ToLower(strings.TrimSpace(named)); uuidRe.MatchString(id) {
		ids = append(ids, id)
	}
	for _, m := range requestLinkRe.FindAllStringSubmatch(text, -1) {
		ids = append(ids, m[1])
	}
	return ids
}

// requestsSQL is account $1's requests with ids $2, and what became of each, empty while it waits for the owner.
const requestsSQL = `SELECT x.kind, x.id::text, x.ask, owner_request_outcome(x.kind, x.id, x.ask) FROM (
		SELECT 'proposal' AS kind, p.id, 0::bigint AS ask FROM workflow_proposals p WHERE p.account_id = $1 AND p.id = ANY($2::uuid[])
		UNION ALL SELECT 'permission', t.id, 0 FROM agent_approval_tokens t WHERE t.account_id = $1 AND t.id = ANY($2::uuid[])
		UNION ALL SELECT 'run', r.id, coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id), 0)
			FROM workflow_runs r WHERE r.account_id = $1 AND r.id = ANY($2::uuid[])) x`

// postRequestTx is the request a decision with text is about: named, which must be one that waits for the
// owner, or, with none named, the one that text links to, if exactly one of those does. Several of one group of
// bot changes are one request, and the first of them that text links to stands for it.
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
	if len(open) > 1 {
		var one bool
		of := make([]string, 0, len(open))
		for _, o := range open {
			of = append(of, o.ID)
		}
		// Of an asker that is known only by its post the others would not be: they stay together as they are.
		if err := tx.QueryRow(ctx, `SELECT count(*) = cardinality($2::uuid[]) AND count(DISTINCT group_key) = 1 AND bool_and(asker_verified)
			FROM bot_update_proposal_groups WHERE account_id = $1 AND proposal_id = ANY($2::uuid[])`, account, of).Scan(&one); err != nil {
			return postRequest{}, err
		}
		if one {
			first := slices.IndexFunc(ids, func(id string) bool { return slices.Contains(of, id) })
			return postRequest{Kind: "proposal", ID: ids[first]}, nil
		}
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

// openGroupPostTx is b's open decision about the group of bot changes that q is one of, which turn t asks about,
// nil when it has none: the owner has it before them already. A goal's turn joins it (bot_owner_posts.goal_turn_id),
// unless it is the question of another goal that is not over: a post answers one goal, so this one asks in its own,
// which waits behind that one and closes with the decision as well.
func openGroupPostTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, q postRequest) (*ownerPost, error) {
	if q.Kind != "proposal" {
		return nil, nil
	}
	p, err := scanPost(tx.QueryRow(ctx, `SELECT `+postColumns+` FROM bot_owner_posts p
		WHERE bot_id = $1 AND reason = 'decision' AND status IN ('waiting', 'posted') AND request_kind = 'proposal'
		  AND request_id IN (SELECT m.proposal_id FROM bot_update_proposal_groups l JOIN bot_update_proposal_groups m ON m.account_id = l.account_id AND m.group_key = l.group_key
			WHERE l.account_id = $2 AND l.proposal_id = $3::uuid AND l.group_count > 1)
		  AND ($4::uuid IS NULL OR NOT EXISTS (SELECT 1 FROM bot_goals g WHERE g.id <> $4 AND g.status NOT IN ('completed', 'canceled')
			AND (g.id = p.goal_id OR g.id IN (SELECT o.goal_id FROM bot_turns o WHERE o.id IN (p.turn_id, p.goal_turn_id)))))
		ORDER BY status = 'posted' DESC, created_at, id LIMIT 1`, b.ID, b.Account, q.ID, t.GoalID))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil || t.GoalID == nil {
		return &p, err
	}
	_, err = tx.Exec(ctx, `UPDATE bot_owner_posts SET goal_turn_id = $2 WHERE id = $1`, p.ID, t.ID)
	return &p, err
}

// moveGroupPostsTx has b's decisions about a proposal that ended without the owner (it expired, or went out of
// date) be about another that they link to, of the same group of bot changes, if one still waits: they ask about both.
func moveGroupPostsTx(ctx context.Context, tx pgx.Tx, b Bot) error {
	_, err := tx.Exec(ctx, `UPDATE bot_owner_posts p SET request_id = n.id
		FROM bot_owner_posts o
		CROSS JOIN LATERAL (SELECT m.proposal_id AS id FROM bot_update_proposal_groups m
			WHERE m.account_id = o.account_id AND m.group_key = bot_update_group_key(o.request_id)
			  AND position('/workflow-proposals/' || m.proposal_id IN lower(o.title || ' ' || o.body)) > 0
			ORDER BY m.proposal_id LIMIT 1) n
		WHERE p.id = o.id AND o.bot_id = $1 AND o.request_kind = 'proposal' AND o.status IN ('waiting', 'posted')
		  AND owner_request_outcome(o.request_kind, o.request_id, o.request_ask_id) IN ('expired', 'stale')`, b.ID)
	return err
}

// settledWords says what became of the request of a post that closed with it (ownerPost.Outcome).
func (p ownerPost) settledWords() string {
	return p.Request.settledWords(p.Outcome)
}

func (q postRequest) settledWords(outcome string) string {
	did := map[string]string{
		"approved":  "was approved",
		"not_now":   "was not approved: not now",
		"answered":  "was answered, and not approved",
		"withdrawn": "was withdrawn",
		"expired":   "expired before the owner decided",
		"stale":     "is out of date: what it would change has changed since",
		"canceled":  "ended: the run was canceled",
	}[outcome]
	return q.words() + " " + did
}

// toldByRequest is how long a goal waits to hear of its request from what settled it (workflow's TellAskers,
// at once and each minute), with the words of whoever did, before it is told here.
const toldByRequest = "90 seconds"

// settledGoals picks the decisions p, closed with their request, whose goal has not gone on and still waits,
// with nothing left to answer: the request expired, was not the bot's own, or was a run's sign-off. A later
// question of the goal keeps it waiting only while that is open: a post it joined can be older than one answered since.
const settledGoals = `p.reason = 'decision' AND p.request_outcome <> '' AND p.closed_at > now() - interval '7 days'
	AND EXISTS (SELECT 1 FROM bot_goals w WHERE w.id = p.goal_id AND w.status = 'needs_input')
	AND (p.request_kind = 'run' OR p.request_outcome NOT IN ('approved', 'not_now') OR p.closed_at <= now() - interval '` + toldByRequest + `')
	AND NOT EXISTS (SELECT 1 FROM bot_owner_posts l WHERE l.goal_id = p.goal_id AND l.reason = 'decision' AND l.status IN ('waiting', 'posted') AND l.created_at > p.created_at)
	AND NOT EXISTS (SELECT 1 FROM bot_turns n WHERE n.goal_id = p.goal_id AND n.created_at > p.closed_at)`

// settlePostsTx closes b's decisions whose request is settled and which no trigger closed (it expired, or
// went out of date), and has the goals that waited for one go on.
func (s *Store) settlePostsTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, now time.Time) error {
	if err := moveGroupPostsTx(ctx, tx, b); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts p SET status = 'withdrawn', closed_at = now(), request_outcome = owner_request_outcome(p.request_kind, p.request_id, p.request_ask_id)
		WHERE p.bot_id = $1 AND p.request_id IS NOT NULL AND p.status IN ('waiting', 'posted')
		  AND owner_request_outcome(p.request_kind, p.request_id, p.request_ask_id) <> ''`, b.ID); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT `+postColumns+` FROM bot_owner_posts p WHERE p.bot_id = $1 AND `+settledGoals+` ORDER BY p.created_at DESC, p.id`, b.ID)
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
		if p.Joined {
			text = fmt.Sprintf("Your question to the owner was about a group of bot changes that was before them already, in the post %q. That is closed: %s. They need not answer you as well.\n\n"+
				"Another of the group can still wait, or be decided otherwise: read what became of each you asked about (`workflow_proposal_status`). "+
				"Go on with what that lets you do, and do nothing that was not approved. This message is from Intelligence.", oneLiner(p.Title, 200), p.settledWords())
		}
		if err := s.answerWithDecisionTx(ctx, tx, account, b, g, text, now); err != nil {
			return err
		}
	}
	return nil
}
