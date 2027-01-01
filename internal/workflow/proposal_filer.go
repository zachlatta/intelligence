package workflow

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/caller"
)

// Who filed, edited and approves a proposal, when an agent token or bot session would approve it. An approval
// needs each of them on the server's own record, and none of the others to be the approver:
//   - an agent is on record when a host's key names the host, and that host has reported the agent
//     (recorded_agents) and every agent that started it. V1 host keys are shared by the agents on a host. An
//     agent of a run's container is not: the record is what its guest said;
//   - a bot is on record by its session: for an approval, by the live turn that uses it, once the server has
//     that turn's agent on record, or, for a container turn, by the run token of the turn's own container.
//
// An agent is its bot's when it ran one of the bot's turns or one of the bot's starts made it, also a start
// that was replaced or came late. While a start of a bot that was sent may have made an agent and names none, an
// agent made on that host about then (partyTx has the window) may be the bot's, and counts as it. Agents are one
// with those that started them, and so with others the same agent started.
//
// The bot whose turn filed a proposal is on it (filed_by_bot_id), from the turn that the request was made for. It
// refuses that bot's approval even when the request named another agent, or none.
//
// What a request says of itself beyond that (proposed_by, the agent header) can refuse an approval, never
// permit one.

type filingBotKey struct{}

// WithFilingBot marks ctx as of a request to propose from a turn of bot botID. Only a route that looked the turn up
// for the calling host sets it, never from what the request says of its filer.
func WithFilingBot(ctx context.Context, botID string) context.Context {
	return context.WithValue(ctx, filingBotKey{}, botID)
}

// filingBotOf is the bot whose turn files with ctx, or "" when none is known to.
func filingBotOf(ctx context.Context) string {
	id, _ := ctx.Value(filingBotKey{}).(string)
	return id
}

type turnCallerKey struct{}

// turnCaller is who used a bot turn's route: what the caller calls itself, and for a container turn the
// container whose run token it showed.
type turnCaller struct{ agent, container string }

// WithTurnContainer marks ctx as of a request that showed the run token of container, bound to its turn.
func WithTurnContainer(ctx context.Context, container string) context.Context {
	c, _ := ctx.Value(turnCallerKey{}).(turnCaller)
	c.container = container
	return context.WithValue(ctx, turnCallerKey{}, c)
}

// FromTurnContainer reports whether ctx is of a request that showed its turn's container's run token.
func FromTurnContainer(ctx context.Context) bool {
	c, _ := ctx.Value(turnCallerKey{}).(turnCaller)
	return c.container != ""
}

type provenTurnKey struct{}

// WithProvenTurn marks ctx as of a request that showed the key of bot turn id (BotTurnKeyHeader).
func WithProvenTurn(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, provenTurnKey{}, id)
}

func provenTurnOf(ctx context.Context) string {
	id, _ := ctx.Value(provenTurnKey{}).(string)
	return id
}

// WithTurnCallerAgent keeps in ctx the agent that a bot turn's request says it is from.
func WithTurnCallerAgent(ctx context.Context, agent string) context.Context {
	c, _ := ctx.Value(turnCallerKey{}).(turnCaller)
	c.agent = caller.Clean(agent)
	return context.WithValue(ctx, turnCallerKey{}, c)
}

// party is an agent, or a bot's session, with all the server knows to be one with it.
type party struct {
	agents   []string // it and the agents that started it, lower case
	bots     []string // the bots that one of agents is of
	maybe    []string // the bots that one of agents may be of: a start of theirs may have made it
	recorded bool     // agents are all on record
}

// partyTx reads agent of host, with everything the checks need of it in one statement: they must not see its
// records change between them.
func partyTx(ctx context.Context, tx pgx.Tx, account int64, host, agent string) (party, error) {
	var p party
	if agent = strings.TrimSpace(agent); agent == "" {
		return p, nil
	}
	rows, err := tx.Query(ctx, `WITH RECURSIVE up AS (
			SELECT $1::text AS id
			UNION
			SELECT r.parent_id FROM up CROSS JOIN LATERAL ( -- OFFSET 0: by index, one agent at a time
				SELECT parent_id FROM recorded_agents WHERE host = $2 AND id = up.id OFFSET 0) r WHERE coalesce(r.parent_id, '') <> ''
		), family AS MATERIALIZED (
			SELECT up.id, r.id IS NOT NULL AND NOT EXISTS ( -- a guest's own word for its agents puts none on record
				SELECT 1 FROM workflow_run_agents g WHERE g.host = $2 AND g.agent_id = up.id AND g.container_id <> ''
					AND NOT EXISTS (SELECT 1 FROM agents a WHERE a.host = $2 AND a.id = up.id)) AS recorded, coalesce(r.created_at, now()) AS made
			FROM up LEFT JOIN LATERAL (SELECT id, created_at FROM recorded_agents WHERE host = $2 AND id = up.id LIMIT 1) r ON true
		), ofbot AS (
			SELECT f.id, t.bot_id::text AS bot, true AS known FROM family f JOIN bot_turns t ON t.host = $2 AND t.agent_id = f.id AND t.account_id = $3
			UNION
			-- a start's own agent, or one made while it could still make one
			SELECT f.id, c.args->>'botId', coalesce(c.result->>'agentId', '') = f.id FROM family f
			JOIN commands c ON c.host = $2 AND c.kind = 'bot_turn_start' AND c.created_at BETWEEN f.made - interval '2 hours' AND f.made + interval '10 minutes'
			WHERE c.result->>'agentId' = f.id OR coalesce(c.result->>'agentId', '') = '' AND c.sent_at IS NOT NULL
				AND f.made <= c.expires_at + interval '1 hour' AND coalesce(c.args->'container', 'null') = 'null'
				AND NOT (c.status = 'failed' AND (coalesce(c.result->>'neverGiven', '') = 'true'
					OR c.attempts <= 1 AND coalesce(c.result->>'notStarted', '') = 'true'))
		)
		SELECT f.id, f.recorded, coalesce(o.bot, ''), coalesce(o.known, false) FROM family f LEFT JOIN ofbot o ON o.id = f.id`, agent, host, account)
	if err != nil {
		return p, err
	}
	p.recorded = host != "" && !caller.IsSession(agent)
	maybe := map[string][]string{}
	known := map[string]bool{}
	var id, bot string
	var recorded, sure bool
	if _, err := pgx.ForEachRow(rows, []any{&id, &recorded, &bot, &sure}, func() error {
		p.recorded = p.recorded && recorded
		p.agents = append(p.agents, strings.ToLower(id))
		switch {
		case bot == "":
		case sure:
			known[id], p.bots = true, append(p.bots, bot)
		default:
			maybe[id] = append(maybe[id], bot)
		}
		return nil
	}); err != nil {
		return party{}, err
	}
	for id, bots := range maybe {
		if !known[id] {
			p.maybe = append(p.maybe, bots...)
		}
	}
	return p, nil
}

func overlap(a, b []string) bool {
	return slices.ContainsFunc(a, func(s string) bool { return slices.Contains(b, s) })
}

// is reports whether p and q are, or may be, one: an agent of both, or a bot of both.
func (p party) is(q party) bool {
	return overlap(p.agents, q.agents) || overlap(p.bots, q.bots) || overlap(p.bots, q.maybe) || overlap(p.maybe, q.bots) || overlap(p.maybe, q.maybe)
}

func (p party) with(q party) party {
	return party{slices.Concat(p.agents, q.agents), slices.Concat(p.bots, q.bots), slices.Concat(p.maybe, q.maybe), p.recorded}
}

// approver is who an agent approval token acts as.
type approver struct {
	party
	tokenID string
	names   []string // its bots' ids, slugs and names, lower case
	unknown error    // why the server does not know it, or nil
}

// approverTx is who token t, used by the agent that calls itself agentID, acts as. A token that one of a bot's
// agents asked for acts as that bot, as the bot's own session does.
func approverTx(ctx context.Context, tx pgx.Tx, t AgentToken, agentID string) (approver, error) {
	a := approver{tokenID: strings.ToLower(t.ID)}
	host, says := t.RequestedHost, agentID
	var err error
	if t.BotID == "" {
		if a.party, err = partyTx(ctx, tx, t.Account, host, t.RequestedAgentID); err != nil {
			return a, err
		}
		switch {
		case caller.IsSession(agentID):
			a.unknown = forbidden("Intelligence has no record of whose coding session this is, so Zach must approve this proposal in Intelligence. Only a Paseo agent on record, or a bot's session, approves proposals")
		case !a.recorded:
			a.unknown = forbidden("Intelligence has no record of the agent that asked for this approval token, so Zach must approve this proposal in Intelligence. Ask for the token with the intelligence CLI in the agent's own session")
		}
	} else {
		if host, a.party, a.unknown, err = turnPartyTx(ctx, tx, t); err != nil {
			return a, err
		}
		a.bots = append(a.bots, t.BotID)
		c, _ := ctx.Value(turnCallerKey{}).(turnCaller)
		says = c.agent
	}
	said, err := partyTx(ctx, tx, t.Account, host, says)
	if err != nil {
		return a, err
	}
	a.party = a.with(said)
	return a.withNamesTx(ctx, tx, t.Account)
}

func (a approver) withNamesTx(ctx context.Context, tx pgx.Tx, account int64) (approver, error) {
	rows, err := tx.Query(ctx, `SELECT n FROM bots b, unnest(ARRAY[b.id::text, lower(b.slug), lower(btrim(b.name))]) n
		WHERE b.account_id = $1 AND b.id = ANY($2::uuid[]) AND n <> ''`, account, slices.Concat(a.bots, a.maybe))
	if err != nil {
		return a, err
	}
	a.names, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return a, err
}

// turnPartyTx is the agent of the bot turn that uses bot session t now, and its host. unknown says why the
// server does not know who that is.
func turnPartyTx(ctx context.Context, tx pgx.Tx, t AgentToken) (host string, p party, unknown, err error) {
	var status, runtime, agent, container string
	err = tx.QueryRow(ctx, `SELECT status, host, runtime, agent_id, container_id FROM bot_turns WHERE id = $1 AND bot_id = $2 AND account_id = $3`,
		botTurnOf(ctx), t.BotID, t.Account).Scan(&status, &host, &runtime, &agent, &container)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", p, forbidden("a bot's session approves a proposal only from one of the bot's turns: Zach must approve it in Intelligence"), nil
	}
	if err != nil {
		return "", p, nil, err
	}
	if status != "starting" && status != "running" {
		return host, p, conflict("the bot's turn is %s, so its session approves nothing", audit.Words(status)), nil
	}
	if p, err = partyTx(ctx, tx, t.Account, host, agent); err != nil {
		return host, p, nil, err
	}
	c, _ := ctx.Value(turnCallerKey{}).(turnCaller)
	switch {
	case runtime == "container" && (container == "" || c.container != container):
		unknown = forbidden("a container turn approves a proposal only with its own container's run token: Zach must approve it in Intelligence")
	case runtime != "container" && !p.recorded:
		unknown = forbidden("Intelligence does not have this turn's agent on record yet, so it cannot approve this proposal now. A turn's first minute can be too early: try again in a minute or two, and if this stays, leave the proposal to Zach in Intelligence")
	}
	return host, p, unknown, nil
}

// filingHost is the host whose key filed a proposal of proposer's, or "" when none did.
func filingHost(proposer string) string {
	host, ok := strings.CutPrefix(proposer, "host:")
	if !ok {
		return ""
	}
	return host
}

var (
	// botClaimRe is a bot as filers write it: bot:<slug>, bot/<slug>, and either with more after it, such
	// as (turn <uuid>) or :turn:<uuid>.
	botClaimRe  = regexp.MustCompile(`^bot\s*[:/]\s*([a-z0-9][a-z0-9_-]*)`)
	turnClaimRe = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
)

// namedBy reports whether s, who a proposal says or shows it is from, is a.
func (a approver) namedBy(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return false
	}
	if s == "agent-token:"+a.tokenID || slices.Contains(a.agents, s) || slices.Contains(a.agents, strings.TrimPrefix(s, "agent:")) {
		return true
	}
	if m := botClaimRe.FindStringSubmatch(s); m != nil {
		return slices.Contains(a.names, m[1])
	}
	name, _, _ := strings.Cut(s, " (turn ")
	return slices.Contains(a.names, strings.TrimSpace(name))
}

// checkNotOwnTx is why a may not approve a proposal that is its own: by the server's record of who filed and
// edited it, or by the proposal's own words.
func (a approver) checkNotOwnTx(ctx context.Context, tx pgx.Tx, by proposalBy) error {
	own := a.is(by.filer) || a.namedBy(by.proposer) || a.namedBy(by.claims) || a.namedBy(by.filedBy)
	if turns := turnClaimRe.FindAllString(strings.ToLower(by.claims), -1); !own && len(turns) > 0 {
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns WHERE id = ANY($1::uuid[]) AND bot_id = ANY($2::uuid[]))`,
			turns, slices.Concat(a.bots, a.maybe)).Scan(&own); err != nil {
			return err
		}
	}
	if own {
		return forbidden("an agent approval token or bot session cannot approve a proposal its own agent or bot filed, or may have filed: Zach must approve it in Intelligence")
	}
	for _, e := range by.edits {
		if e.token != "" && e.token == a.tokenID || a.is(e.party) || a.namedBy(e.says) {
			return forbidden("an agent approval token or bot session cannot approve a proposal it edited itself, or may have edited: Zach must approve it in Intelligence")
		}
	}
	return nil
}

// checkKnown is why the server cannot tell a from who filed or edited the proposal: one of them is not on
// record. A proposal through an MCP token has no filer on record: its callers share the token, and an agent it
// names is only what one of them wrote.
func (a approver) checkKnown(by proposalBy) error {
	if a.unknown != nil {
		return a.unknown
	}
	if slices.ContainsFunc(by.edits, func(e proposalEdit) bool { return !e.known }) {
		return forbidden("Intelligence has no record of an agent that edited this proposal, so Zach must approve it in Intelligence")
	}
	if !by.filer.recorded {
		return forbidden("Intelligence has no record of which agent filed this proposal, so Zach must approve it in Intelligence. To have the filer recorded, file it with the intelligence CLI in the agent's own session on an enrolled host, not through MCP or PDW")
	}
	return nil
}

// proposalBy is who filed and edited a proposal.
type proposalBy struct {
	proposer, claims, filedBy string // workflow_proposals.proposer, proposed_by and filed_by_agent_id
	filer                     party
	edits                     []proposalEdit
}

// proposalEdit is an edit by an agent: with a token, or by the owner, whose party is empty and known.
type proposalEdit struct {
	party
	token string
	says  string // what the editor called itself
	known bool
}

// proposalByTx reads who filed and edited the proposal, once for both checks.
func proposalByTx(ctx context.Context, tx pgx.Tx, account int64, proposalID, proposer, claims, filedBy, filingBot string) (proposalBy, error) {
	by := proposalBy{proposer: proposer, claims: claims, filedBy: filedBy}
	var err error
	if by.filer, err = partyTx(ctx, tx, account, filingHost(proposer), filedBy); err != nil {
		return by, err
	}
	if filingBot != "" {
		by.filer.bots = append(by.filer.bots, filingBot)
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT lower(coalesce(x.agent_token_id::text, '')), coalesce(coalesce(x.bot_id, t.bot_id)::text, ''), x.actor_agent_id,
			coalesce(t.requested_host, ''), coalesce(t.requested_agent_id, '')
		FROM (SELECT agent_token_id, bot_id, actor_agent_id FROM workflow_proposal_revisions WHERE proposal_id = $1
			UNION ALL
			SELECT grant_id, bot_id, agent_id FROM audit WHERE account_id = $2 AND object_kind = 'workflow_proposal' AND object_id = $1::uuid::text AND action = 'request.edited') x
		LEFT JOIN agent_approval_tokens t ON t.id = x.agent_token_id`, proposalID, account)
	if err != nil {
		return by, err
	}
	type edit struct{ Token, Bot, Says, Host, Asked string }
	edits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[edit])
	if err != nil {
		return by, err
	}
	for _, e := range edits {
		out := proposalEdit{token: e.Token, says: e.Says, known: true}
		switch {
		case e.Token == "": // the filer's first version, or the owner's edit
		case e.Bot != "":
			out.bots = []string{e.Bot}
		default:
			if out.party, err = partyTx(ctx, tx, account, e.Host, e.Asked); err != nil {
				return by, err
			}
			out.known = out.recorded && !caller.IsSession(e.Says)
			said, err := partyTx(ctx, tx, account, e.Host, e.Says)
			if err != nil {
				return by, err
			}
			out.party = out.with(said)
		}
		by.edits = append(by.edits, out)
	}
	return by, nil
}
