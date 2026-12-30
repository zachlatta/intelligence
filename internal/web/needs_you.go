package web

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/needshistory"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The Needs you list (README, Bots: Needs you), at the top of the Bots page: each row of the needs_you
// view, which is the one definition of what waits on the owner, in plain words. It comes with the page
// and stays live on the roster's stream.

// needsYouEvery is how often the roster's stream looks for a change of the list. Most asks and
// decisions wake it, but some come from elsewhere (a run, an agent's request, the clock), and it must
// show within 5 seconds.
const needsYouEvery = 3 * time.Second

// needsYouMost bounds the list; the view and the total have the rest.
const needsYouMost = 200

// needsYouRunes is how much of what is asked, and as much again of why, a row carries.
const needsYouRunes = 260

// needsYouTopicRunes is how much of a topic's questions: whole, as the row is where they are read.
const needsYouTopicRunes = 20_000

// needsYouPostRunes is how much of a bot's own words about it: the row shows two lines, and all of it opened.
const needsYouPostRunes = 600

// needsYouBotChange is one server-described changed setting in a bot_update proposal or group.
type needsYouBotChange struct {
	Key       string `json:"key"`
	Label     string `json:"label"`
	Effect    string `json:"effect"`
	Old       string `json:"old"`
	New       string `json:"new"`
	OwnerOnly bool   `json:"ownerOnly"`
}

// botChangeLong is how long a value may be before a card shows the lines that change instead of
// both values (ts/lib/botchange.ts has the same rule for the list and the chat card).
const botChangeLong = 120

// Long says whether the change is a file or long text, which only its changed lines make readable.
func (c needsYouBotChange) Long() bool {
	return strings.HasPrefix(c.Key, "file:") || strings.Contains(c.Old+c.New, "\n") ||
		utf8.RuneCountInString(c.Old) > botChangeLong || utf8.RuneCountInString(c.New) > botChangeLong
}

// Lines are the lines that change, whole, each with two unchanged ones around it. A gap is one
// "skipped" line.
func (c needsYouBotChange) Lines() []proposalDiffLine {
	split := func(s string) []string {
		if strings.HasPrefix(c.Key, "file:") && s == "(not present)" {
			return nil
		}
		return strings.Split(s, "\n")
	}
	all := workflow.ProposalTokenDiff(split(c.Old), split(c.New))
	var out []proposalDiffLine
	last := -1
	for i, l := range all {
		if !slices.ContainsFunc(all[max(0, i-2):min(len(all), i+3)], func(n proposalDiffLine) bool { return n.Kind != "same" }) {
			continue
		}
		if i > last+1 {
			out = append(out, proposalDiffLine{Kind: "skipped", Text: "…"})
		}
		out, last = append(out, l), i
	}
	if last >= 0 && last < len(all)-1 {
		out = append(out, proposalDiffLine{Kind: "skipped", Text: "…"})
	}
	return out
}

// needsYouBotMember is one pending bot_update proposal inside a single or grouped bot_update card.
type needsYouBotMember struct {
	ProposalID      string    `json:"proposalId"`
	Revision        int       `json:"revision"`
	BotID           string    `json:"botId"`
	BotSlug         string    `json:"botSlug"`
	BotName         string    `json:"botName"`
	Avatar          string    `json:"avatar"`
	Tone            int       `json:"tone"`
	Summary         string    `json:"summary"`
	Reason          string    `json:"reason"`
	CreatedAt       time.Time `json:"createdAt" tstype:"string"`
	AdviceBotName   string    `json:"adviceBotName"`
	AdviceVerdict   string    `json:"adviceVerdict"`
	AdviceReason    string    `json:"adviceReason"`
	AdviceAboutSelf bool      `json:"adviceAboutSelf"`
	FromPrimaryBot  bool      `json:"fromPrimaryBot"`
}

// needsYouBotUpdate carries the server-authored setting effects and exact member list for a
// pending bot_update proposal (single or grouped).
type needsYouBotUpdate struct {
	OwnerOnly bool                `json:"ownerOnly"`
	Changes   []needsYouBotChange `json:"changes"`
	Members   []needsYouBotMember `json:"members"`
}

// botReason is one reason given for a change, and the bots it was given for.
type botReason struct{ Bots, Reason string }

// groupReasons are the reasons of a group whose proposals do not all give the same one, in the
// order of its bots; none when they do.
func groupReasons(members []needsYouBotMember) []botReason {
	out := make([]botReason, 0, len(members))
	for _, m := range members {
		if i := slices.IndexFunc(out, func(r botReason) bool { return r.Reason == m.Reason }); i >= 0 {
			out[i].Bots += ", " + m.BotName
		} else {
			out = append(out, botReason{m.BotName, m.Reason})
		}
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

// needsYouRow is one thing that waits on the owner.
type needsYouRow struct {
	ExposureRevision int64 `json:"exposureRevision,omitempty"`
	// PassReason is why a bot handed the request to the owner. Text and Reason have it too.
	PassReason      string             `json:"passReason,omitempty"`
	Card            *botStreamCard     `json:"card,omitempty" tstype:"BotStreamCard | undefined"`
	Kind            string             `json:"kind"` // goal, decision, proposal, permission, schedule, devbox, standing_input, run_access, run, failed or topic
	ID              string             `json:"id"`   // the goal, post, proposal, token, schedule, run, turn or topic
	BotID           string             `json:"botId"`
	ThreadID        string             `json:"threadId"`
	Asker           string             `json:"asker"`
	AskerKind       string             `json:"askerKind"`     // bot, run, agent, claimed, or unknown
	AskerVerified   bool               `json:"askerVerified"` // false for claimed or unknown
	AskerRunID      string             `json:"askerRunId"`    // the run that asks, or that a claimed asker names
	AskerHost       string             `json:"askerHost"`
	AskerClaimed    string             `json:"askerClaimed"`
	Reason          string             `json:"reason"` // "" too when a group's differ: each member has its own
	Operation       string             `json:"operation"`
	GroupKey        string             `json:"groupKey"`
	GroupCount      int                `json:"groupCount"`
	BotUpdate       *needsYouBotUpdate `json:"botUpdate"`
	Text            string             `json:"text"`   // what is asked, as plain text on one line
	Action          string             `json:"action"` // answer, answer_post, decide, preview, review or retry (needs_you.action)
	Revision        int                `json:"revision"`
	AskedAt         time.Time          `json:"askedAt" tstype:"string"`
	Older           bool               `json:"older"` // for over 7 days: folded
	AdviceBotName   string             `json:"adviceBotName"`
	AdviceVerdict   string             `json:"adviceVerdict"` // approve, not_now, look_first
	AdviceReason    string             `json:"adviceReason"`
	AdviceAboutSelf bool               `json:"adviceAboutSelf"`
	FromPrimaryBot  bool               `json:"fromPrimaryBot"`
	Waiting         int                `json:"waiting"` // more decisions of the bot that wait for this one
	Link            string             `json:"link"`    // where a topic is read; "" for the rest
	// The newest decision a bot posted about this request, or one of its group: why it asks, in its words. Empty when none.
	PostID      string `json:"postId"`
	PostBotName string `json:"postBotName"`
	PostText    string `json:"postText"` // as plain text on one line
	// PostRequestID is the request it is about: ID, or another of the group's (BotUpdate.Members). "" when it links
	// to several of the group.
	PostRequestID string `json:"postRequestId"`
}

// botGroupResult keeps a recent decision together without counting it as waiting.
type botGroupResult struct {
	Members []string        `json:"members"`
	Cards   []botStreamCard `json:"cards"`
}

// needsYou is "needs": what waits on the owner, newest first, first and whenever it changes.
type needsYou struct {
	GroupResults []botGroupResult `json:"groupResults,omitempty"`
	Items        []needsYouRow    `json:"items"`
	Total        int              `json:"total"` // more than items has when there are over needsYouMost
	// Recent is how many of all are not older: the menu's count (NEEDS_YOU_QUERY in lib/navbadges.ts).
	Recent int `json:"recent"`
}

// needsYouQuery reads the list. It has no parameter, the limit neither: Postgres then plans it once for each
// connection, where one with a parameter it plans anew at first, and maybe always. The view is large, and
// planning it takes longer than running it.
var needsYouQuery = `WITH waiting AS (SELECT kind, id::text AS id, coalesce(bot_id::text, '') AS bot_id, coalesce(thread_id::text, '') AS thread_id, asker, left(title, 1000) AS title, left(detail, CASE kind WHEN 'topic' THEN ` + strconv.Itoa(needsYouTopicRunes) + ` ELSE 2000 END) AS detail, action, revision,
		asked_at, older, advice_bot_name, advice_verdict, advice_reason, advice_about_self, from_primary_bot, more_waiting, link,
		coalesce(post_id::text, '') AS post_id, post_bot_name, post_title, left(post_body, 4000) AS post_body,
		CASE WHEN (SELECT count(*) FROM unnest(group_ids) g WHERE position('/workflow-proposals/' || g IN lower(post_title || ' ' || post_body)) > 0) > 1 THEN ''
			ELSE coalesce(post_request_id::text, '') END AS post_request_id,
		asker_kind, asker_verified, coalesce(asker_run_id::text, '') AS asker_run_id, asker_host, asker_claimed, reason, operation, group_key, group_count,
		coalesce((SELECT d.pass_reason FROM workflow_proposal_routes d WHERE n.kind='proposal'
          AND d.proposal_id=n.id AND d.revision=n.revision),'') AS pass_reason,
		` + needshistory.RevisionSQL + ` AS exposure_revision
 FROM needs_you n
 UNION ALL
 SELECT 'schedule',id::text,'','',created_by,name,'','review',revision,
   updated_at, updated_at < now()-interval '7 days','','','',false,false,0,'',
   '','','','','','',false,'','','','','','',1,'',revision::bigint
 FROM workflow_schedules WHERE status='pending_approval' OR (status='paused' AND approved_at IS NULL) OR pending_model IS NOT NULL OR pending_host IS NOT NULL
 UNION ALL
 SELECT kind,id::text,'','',source,title,'','review',1,
   asked_at, asked_at < now()-interval '7 days','','','',false,false,0,link,
   '','','','','','',false,'','','','','','',1,'',1::bigint
 FROM pending_review_requests)
 SELECT waiting.*, count(*) OVER ()::int, count(*) FILTER (WHERE NOT older) OVER ()::int FROM waiting ORDER BY older, asked_at DESC, id LIMIT ` + strconv.Itoa(needsYouMost)

func readNeedsYou(ctx context.Context, p *pgxpool.Pool) (needsYou, error) {
	rows, err := p.Query(ctx, needsYouQuery)
	if err != nil {
		return needsYou{}, err
	}
	out := needsYou{Items: []needsYouRow{}}
	var r needsYouRow
	var title, detail, postTitle, postBody string
	var groupKeys []string
	groupIdx := map[string][]int{}
	_, err = pgx.ForEachRow(rows, []any{&r.Kind, &r.ID, &r.BotID, &r.ThreadID, &r.Asker, &title, &detail, &r.Action, &r.Revision, &r.AskedAt, &r.Older,
		&r.AdviceBotName, &r.AdviceVerdict, &r.AdviceReason, &r.AdviceAboutSelf, &r.FromPrimaryBot, &r.Waiting, &r.Link,
		&r.PostID, &r.PostBotName, &postTitle, &postBody, &r.PostRequestID,
		&r.AskerKind, &r.AskerVerified, &r.AskerRunID, &r.AskerHost, &r.AskerClaimed, &r.Reason, &r.Operation, &r.GroupKey, &r.GroupCount,
		&r.PassReason, &r.ExposureRevision, &out.Total, &out.Recent}, func() error {
		r.AskedAt = r.AskedAt.UTC()
		r.Text = needsYouText(r.Kind, title, detail)
		if r.PassReason != "" {
			note := "Passed to you: " + strings.Join(strings.Fields(r.PassReason), " ")
			r.Text += " · " + note
			r.Reason = strings.TrimSpace(r.Reason + " " + note)
		}
		r.PostText = needsYouPost(postTitle, postBody)
		if r.Action == "decide" && !(needsYouShows(title) && needsYouShows(detail)) {
			r.Action = "preview"
		}
		if r.Kind == "proposal" && r.Operation == "bot_update" && r.GroupKey != "" {
			if _, seen := groupIdx[r.GroupKey]; !seen {
				groupKeys = append(groupKeys, r.GroupKey)
			}
			groupIdx[r.GroupKey] = append(groupIdx[r.GroupKey], len(out.Items))
		}
		out.Items = append(out.Items, r)
		return nil
	})
	if err != nil || len(groupKeys) == 0 {
		return out, err
	}
	groups, err := readBotUpdateGroupsByKey(ctx, p, groupKeys)
	if err != nil {
		return out, err
	}
	for k, idxs := range groupIdx {
		if g, ok := groups[k]; ok {
			for _, idx := range idxs {
				out.Items[idx].BotUpdate = g
				out.Items[idx].GroupCount = len(g.Members)
			}
		}
	}
	return out, nil
}

func readBotUpdateGroupsByKey(ctx context.Context, p *pgxpool.Pool, keys []string) (map[string]*needsYouBotUpdate, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	rows, err := p.Query(ctx, `SELECT group_key, proposal_id::text, revision, coalesce(bot_id::text, ''), bot_slug, bot_name, bot_emoji,
		summary, reason, created_at, bot_effects, owner_only,
		advice_bot_name, advice_verdict, advice_reason, advice_about_self, from_primary_bot
		FROM bot_update_proposal_groups
		WHERE group_key = ANY($1)
		ORDER BY group_key, lower(bot_name), created_at DESC, proposal_id`, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]*needsYouBotUpdate, len(keys))
	for rows.Next() {
		var gk, emoji string
		var m needsYouBotMember
		var effectsJSON []byte
		var ownerOnly bool
		if err := rows.Scan(&gk, &m.ProposalID, &m.Revision, &m.BotID, &m.BotSlug, &m.BotName, &emoji,
			&m.Summary, &m.Reason, &m.CreatedAt, &effectsJSON, &ownerOnly,
			&m.AdviceBotName, &m.AdviceVerdict, &m.AdviceReason, &m.AdviceAboutSelf, &m.FromPrimaryBot); err != nil {
			return nil, err
		}
		m.CreatedAt = m.CreatedAt.UTC()
		if m.BotName == "" {
			m.BotName = m.BotSlug
		}
		br := botRow{Slug: m.BotSlug, Name: m.BotName, Emoji: emoji}
		m.Avatar = br.Avatar()
		m.Tone = br.Tone()
		g := out[gk]
		if g == nil {
			var changes []needsYouBotChange
			if len(effectsJSON) > 0 {
				if err := json.Unmarshal(effectsJSON, &changes); err != nil {
					return nil, err
				}
			}
			g = &needsYouBotUpdate{OwnerOnly: ownerOnly, Changes: changes}
			out[gk] = g
		}
		if ownerOnly {
			g.OwnerOnly = true
		}
		g.Members = append(g.Members, m)
	}
	return out, rows.Err()
}

// needsYouText says in one line what a row of kind asks: of a topic, all of it.
func needsYouText(kind, title, detail string) string {
	title = needsYouPlain(title)
	if kind == "goal" || kind == "decision" { // a bot's words to the owner: their details are in the chat
		detail = bot.InView(detail)
	}
	switch kind {
	case "goal":
		return clipTo(strings.ReplaceAll(botQuestionText(detail), "\n", " "), needsYouRunes)
	case "topic":
		if detail = plainLine(detail, needsYouTopicRunes); detail != "" {
			return "“" + title + "”: " + detail
		}
		return "“" + title + "”"
	case "failed":
		return "Could not answer you: “" + title + "”"
	case "proposal":
		if detail = needsYouPlain(detail); detail != "" {
			if last, _ := utf8.DecodeLastRuneInString(title); !strings.ContainsRune("?.!:…", last) {
				title += "."
			}
			return title + " Prompt: “" + detail + "”"
		}
	case "run", "permission", "decision":
		detail = askFormRe.ReplaceAllString(detail, "$1")
		if detail = needsYouPlain(detail); detail != "" {
			return joinTitleDetail(title, detail)
		}
	}
	return title
}

// joinTitleDetail puts a row's title and detail on one line. When title was shortened with "…"
// and detail already begins with that sentence, detail alone is shown so the reader gets the whole
// sentence without reading its start twice.
func joinTitleDetail(title, detail string) string {
	if title == "" {
		return detail
	}
	if detail == "" {
		return title
	}
	if prefix, cut := strings.CutSuffix(title, "…"); cut && prefix != "" && strings.HasPrefix(detail, prefix) {
		return detail
	}
	if last, _ := utf8.DecodeLastRuneInString(title); !strings.ContainsRune("?.!:…", last) {
		title += ":"
	}
	return title + " " + detail
}

// needsYouPost is a bot's post about a request in one line, without the link to it: the row opens that.
func needsYouPost(title, body string) string {
	title = needsYouPlain(title)
	body = lastRequestLinkRe.ReplaceAllString(body, "$1")
	body = plainLine(requestURLRe.ReplaceAllString(body, "$1"), needsYouPostRunes)
	return strings.TrimSpace(joinTitleDetail(title, body))
}

// lastRequestLinkRe is a link to a request that stands by itself at the end of a post, after a whole
// sentence ($1): "The proposal", which says nothing on the row.
var lastRequestLinkRe = regexp.MustCompile(`(?i)(^\s*|[.?!:]\s+|\n\s*)\[[^\[\]\n]*\]\(<?https?://[^\s()<>]*/(?:workflow-proposals|workflow-runs|agent-tokens)[/#?][^\s()<>]*>?\)[.\s]*$`)

// requestURLRe is a bare link to a request, with the bracket or space before it ($1); one with words of its
// own reads as those.
var requestURLRe = regexp.MustCompile(`(?i)(^|[^(\[])<?https?://[^\s()<>\[\]]*/(?:workflow-proposals|workflow-runs|agent-tokens)[/#?][^\s()<>\[\]]*>?`)

// askFormRe is the "Blocked by" line that a run's ask may start with (BlockedByLine in
// internal/workflow): the form's words, down to the reason in it. $1 is the whole of an ask that has
// no more than what its category means.
var askFormRe = regexp.MustCompile(`(?i)^\s*\*\*blocked by:\*\*\s*[a-z-]+\s*(?:\(([^()\n]*)\)\s*$|\([^()\n]*\)\s*|:\s*)`)

// needsYouShows says whether a row's one line has every word and mark of s: none cut, and no
// formatting or link target left out.
func needsYouShows(s string) bool {
	return needsYouPlain(s) == strings.Join(strings.Fields(s), " ")
}

// needsYouPlain is Markdown s as plain text on one line, clipped to needsYouRunes.
func needsYouPlain(s string) string { return plainLine(s, needsYouRunes) }

func plainLine(s string, most int) string {
	var out []string
	for line := range strings.Lines(s) {
		if t := botPlainText(line); t != "" {
			out = append(out, t)
		}
	}
	return clipTo(strings.Join(out, " "), most)
}

// readBotsHome reads what the Bots page shows first, both at once.
func readBotsHome(ctx context.Context, p *pgxpool.Pool) (botRoster, needsYou, error) {
	type answer struct {
		needs needsYou
		err   error
	}
	needs := make(chan answer, 1)
	go func() {
		n, err := readNeedsYou(ctx, p)
		needs <- answer{n, err}
	}()
	roster, err := readBotRoster(ctx, p)
	n := <-needs
	if err == nil {
		err = n.err
	}
	return roster, n.needs, err
}
