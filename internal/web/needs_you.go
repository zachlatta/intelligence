package web

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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

// needsYouPostRunes is how much of a bot's own words about it: the row shows two lines, and all of it opened.
const needsYouPostRunes = 600

// needsYouRow is one thing that waits on the owner.
type needsYouRow struct {
	Kind            string    `json:"kind"` // goal, decision, proposal, permission, run, failed or topic
	ID              string    `json:"id"`   // the goal, post, proposal, token, run, turn or topic
	BotID           string    `json:"botId"`
	ThreadID        string    `json:"threadId"`
	Asker           string    `json:"asker"`
	Text            string    `json:"text"`   // what is asked, as plain text on one line
	Action          string    `json:"action"` // answer, answer_post, decide, preview, review or retry (needs_you.action)
	Revision        int       `json:"revision"`
	AskedAt         time.Time `json:"askedAt" tstype:"string"`
	Older           bool      `json:"older"` // for over 7 days: folded
	AdviceBotName   string    `json:"adviceBotName"`
	AdviceVerdict   string    `json:"adviceVerdict"` // approve, not_now, look_first
	AdviceReason    string    `json:"adviceReason"`
	AdviceAboutSelf bool      `json:"adviceAboutSelf"`
	FromPrimaryBot  bool      `json:"fromPrimaryBot"`
	Waiting         int       `json:"waiting"` // more decisions of the bot that wait for this one
	Link            string    `json:"link"`    // where a topic is read; "" for the rest
	// The newest decision a bot posted about this request: why it asks, in its words. Empty when none.
	PostID      string `json:"postId"`
	PostBotName string `json:"postBotName"`
	PostText    string `json:"postText"` // as plain text on one line
}

// needsYou is "needs": what waits on the owner, newest first, first and whenever it changes.
type needsYou struct {
	Items []needsYouRow `json:"items"`
	Total int           `json:"total"` // more than items has when there are over needsYouMost
	// Recent is how many of all are not older: the menu's count (NEEDS_YOU_QUERY in lib/navbadges.ts).
	Recent int `json:"recent"`
}

func readNeedsYou(ctx context.Context, p *pgxpool.Pool) (needsYou, error) {
	rows, err := p.Query(ctx, `SELECT kind, id::text, coalesce(bot_id::text, ''), coalesce(thread_id::text, ''), asker, left(title, 1000), left(detail, 2000), action, revision,
		asked_at, older, advice_bot_name, advice_verdict, advice_reason, advice_about_self, from_primary_bot, more_waiting, link,
		coalesce(post_id::text, ''), post_bot_name, post_title, left(post_body, 4000),
		count(*) OVER ()::int, count(*) FILTER (WHERE NOT older) OVER ()::int FROM needs_you ORDER BY older, asked_at DESC, id LIMIT $1`, needsYouMost)
	if err != nil {
		return needsYou{}, err
	}
	out := needsYou{Items: []needsYouRow{}}
	var r needsYouRow
	var title, detail, postTitle, postBody string
	_, err = pgx.ForEachRow(rows, []any{&r.Kind, &r.ID, &r.BotID, &r.ThreadID, &r.Asker, &title, &detail, &r.Action, &r.Revision, &r.AskedAt, &r.Older,
		&r.AdviceBotName, &r.AdviceVerdict, &r.AdviceReason, &r.AdviceAboutSelf, &r.FromPrimaryBot, &r.Waiting, &r.Link,
		&r.PostID, &r.PostBotName, &postTitle, &postBody, &out.Total, &out.Recent}, func() error {
		r.AskedAt = r.AskedAt.UTC()
		r.Text = needsYouText(r.Kind, title, detail)
		r.PostText = needsYouPost(postTitle, postBody)
		if r.Action == "decide" && !(needsYouShows(title) && needsYouShows(detail)) {
			r.Action = "preview"
		}
		out.Items = append(out.Items, r)
		return nil
	})
	return out, err
}

// needsYouText says in one line what a row of kind asks.
func needsYouText(kind, title, detail string) string {
	title = needsYouPlain(title)
	switch kind {
	case "goal":
		return clipTo(strings.ReplaceAll(botQuestionText(detail), "\n", " "), needsYouRunes)
	case "topic":
		if detail = needsYouPlain(detail); detail != "" {
			return clipTo("“"+title+"”: "+detail, needsYouRunes)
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
			if last, _ := utf8.DecodeLastRuneInString(title); !strings.ContainsRune("?.!:…", last) {
				title += ":"
			}
			return title + " " + detail
		}
	}
	return title
}

// needsYouPost is a bot's post about a request in one line, without the link to it: the row opens that.
func needsYouPost(title, body string) string {
	title = needsYouPlain(title)
	body = lastRequestLinkRe.ReplaceAllString(body, "$1")
	body = plainLine(requestURLRe.ReplaceAllString(body, "$1"), needsYouPostRunes)
	if last, _ := utf8.DecodeLastRuneInString(title); title != "" && body != "" && !strings.ContainsRune("?.!:…", last) {
		title += ":"
	}
	return strings.TrimSpace(title + " " + body)
}

// lastRequestLinkRe is a link to a request that stands by itself at the end of a post, after a whole
// sentence ($1): "The proposal", which says nothing on the row.
var lastRequestLinkRe = regexp.MustCompile(`(?i)(^\s*|[.?!:]\s+|\n\s*)\[[^\[\]\n]*\]\(<?https?://[^\s()<>]*/(?:workflow-proposals|workflow-runs|agent-tokens)[/#?][^\s()<>]*>?\)[.\s]*$`)

// requestURLRe is a bare link to a request, with the bracket or space before it ($1); one with words of its
// own reads as those.
var requestURLRe = regexp.MustCompile(`(?i)(^|[^(\[])<?https?://[^\s()<>\[\]]*/(?:workflow-proposals|workflow-runs|agent-tokens)[/#?][^\s()<>\[\]]*>?`)

// askFormRe is the "Blocked by" line that a run's ask may start with (blockedByLine in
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
