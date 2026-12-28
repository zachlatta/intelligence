package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A plain reply that asks the owner for what is settled (README, Bots: Check before asking, *In a plain reply*). A reply has no
// field that says what it asks, and no model is asked. So only a line that asks for a decision and names its target counts,
// and only when that target, read as the reply is about to go out, needs none any more. Such a reply is sent back once. Whatever
// else happens it is posted: what is read here can hold a reply up once, and never lose it.

// The rules that find what a reply asks about (bot_reply_asks.rule).
const (
	ruleLink    = "link"    // a link to a proposal, a permission request or a run
	ruleID      = "id"      // the whole id of one, or its first 8 characters when they fit exactly one
	ruleTitle   = "title"   // the exact title of one, when it is of exactly one
	ruleQueue   = "queue"   // the merge queue's page, with the wish that it land
	ruleWording = "wording" // it only sounds like an ask
)

// What became of the reply (bot_reply_asks.verdict).
const (
	replySentBack = "sent_back"
	replyMissed   = "missed" // posted with it
	replyUnread   = "unread" // posted: what it names could not be read, or not told apart
	replySounds   = "looks_like_an_ask"
)

// Where a reply goes out (bot_reply_asks.path).
const (
	pathReply = "reply"
	pathFinal = "final"
	pathHeld  = "held" // one that was sent back, posted as no second try came in time
)

const (
	urgentWithin    = 400 // characters: what is urgent is said first
	minTitle        = 10  // characters of a title that a reply can name a request by
	maxReplyTargets = 20
	replyReads      = 2 * time.Second // for all that is read of one reply
)

const decideWords = `(?:approve|sign off|sign-off|signoff|grant|accept|activate|turn on|switch on|enable|(?:tap|click|press|choose|use) \W*(?:approve|sign|accept|allow|land|yes))`

var (
	// decisionRe are the forms in which a line asks the owner to decide something.
	decisionRe = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`(?:^|[.:;!?]\s+)(?:\W*(?:if|when|once)\b[^.,;:]*,\s+)?\W*(?:(?:please|just|then|now|and|so)\s+)*` + decideWords + `\b`,
		`\b(?:is|are|please|(?:can|could|will|would) you|you (?:can|could|should|need to|have to|must)|(?:want|need|like|asks?|for) you to)\s+(?:(?:now|just|still|also|please|to)\s+)*` + decideWords + `\b`,
		`\byour (?:approval|decision|sign-off|signoff|ok|okay|yes|go-ahead) (?:is |are )?(?:needed|required)\b`,
		`\b(?:needs?|requires?|awaits?|awaiting|wait(?:s|ing)? (?:for|on))\s+(?:only |just )?(?:you\b|your\s+(?:\w+\s+)?(?:approval|decision|sign-off|signoff|ok|okay|yes|tap|answer|reply|go-ahead|input|activation)\b)`,
		`\b(?:say|reply|write|answer)\s+["“'*]*(?:yes|approve|approved|ok|go)\b`,
	}, `|`))
	// otherwayRe are the words of a line about something to do with what is settled, which asks for no approval of it.
	otherwayRe = regexp.MustCompile(`(?i)\b(?:undo|cancel|revoke|reopen|resume|restart|delete|retry|relaunch|rerun|run (?:it |this )?again)\b`)
	// needsYouRe is the name of the owner's list, as opposed to what it says of a thing.
	needsYouRe = regexp.MustCompile(`(?i)(?:\b(?:in|into|off|of|from|to|on|the|your)|['’]s)\s+["“]?needs you\b|["“]needs you["”]|\bneeds you (?:list|cards?|page|row|now has|shows|is empty)\b`)
	// laterRe are the words of an ask that is yet to come. A run asks more than once: what its last ask got says nothing of the next.
	laterRe = regexp.MustCompile(`(?i)\b(?:again|will|would|later|if|unless|until|before|once|when|after)\b`)
	// declinedRe are the words of a line that says that nothing is asked.
	declinedRe = regexp.MustCompile(`(?i)\b(?:nothing|none|no one|nobody|no longer|not|never|(?:do|does|did|is|are|was|were|wo|need)n['’]t|don['’]t|without)\s+(?:[\w'’-]+\s+){0,4}?(?:needs?|requires?|awaits?|awaiting|wait(?:s|ing)?(?: for| on)?|` + strings.TrimPrefix(decideWords, "(?:") + `\b(?:\s+your?\b)?`)
	// soundsRe is wide on purpose: it only counts.
	soundsRe = regexp.MustCompile(`(?i)\b(?:can|may|should|shall) (?:i|we)\b.*\?|\b(?:do|would|did|will|could|can|are|have) you\b.*\?|\bwant me to\b|\b(?:ok|okay|good|fine) (?:to|with you)\b.*\?|` +
		`\b(?:only you can|up to you|your call|your decision|tell me if|let me know if)\b`)
	urgentRe = regexp.MustCompile(`(?i)\b(?:emergency[.!:]|(?:is|an?|real) emergency (?:in|at|with|now)|(?:is|real) (?:an )?emergency|on fire|smoke|flood(?:ed|ing)?|gas leak|leaking|burst|break-?in|intruder|locked out|in danger|unsafe|freezing|call 911|call 112)`)
	landRe   = regexp.MustCompile(`(?i)\b(?:lands?|live|activat\w*|turn(?:ing)? (?:it |the queue |the merge queue )?on|switch(?:ing)? (?:it |the queue )?on|enabl\w*)\b`)
	// queueOtherRe are the other things to do on the queue's page: a sentence with one asks for no mode.
	queueOtherRe = regexp.MustCompile(`(?i)\b(?:clear|stopped|stuck|leases?|start (?:it|the queue)|restart)\b`)
	urlRe        = regexp.MustCompile(`https?://[^\s)>\]]+`)
	wholeIDRe    = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	shortIDRe    = regexp.MustCompile(`(?i)(?:^|[^\w-])([0-9a-f]{8})(?:$|[^\w-])`)
	listItemRe   = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+`)
	markupCutRe  = strings.NewReplacer("*", "", "`", "", "~~", "")
)

// replyLines are the lines of text that are the bot's own words: no quotes and no blocks of code.
func replyLines(text string) []string {
	var out []string
	fence := ""
	for line := range strings.Lines(text) {
		marks := fenceMarks(line)
		switch {
		case fence != "":
			if len(marks) >= len(fence) && marks[0] == fence[0] && strings.TrimSpace(line) == marks {
				fence = ""
			}
		case marks != "":
			fence = marks
		case !strings.HasPrefix(strings.TrimSpace(line), ">"):
			out = append(out, strings.TrimRight(line, "\r\n"))
		}
	}
	return out
}

// sentenceRe is where one sentence of a line ends.
var sentenceRe = regexp.MustCompile(`[.!?]["”')*_]*\s+`)

func sentences(line string) []string {
	var out []string
	from := 0
	for _, at := range sentenceRe.FindAllStringIndex(line, -1) {
		out, from = append(out, line[from:at[1]]), at[1]
	}
	return append(out, line[from:])
}

// decisions are the sentences of text that ask the owner to decide something. One that ends in a colon asks for the
// lines of the list, or the one line, that follows it.
func decisions(text string) []string {
	var out []string
	const (
		none = iota
		begins
		inList
	)
	under := none
	for _, line := range replyLines(text) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		item := listItemRe.MatchString(line)
		asked, colon := false, false
		for _, sentence := range sentences(line) {
			plain := listItemRe.ReplaceAllString(markupCutRe.Replace(urlRe.ReplaceAllString(sentence, "")), "")
			plain = declinedRe.ReplaceAllString(needsYouRe.ReplaceAllString(plain, " "), " ")
			if colon = false; !decisionRe.MatchString(plain) {
				continue
			}
			asked, colon = true, strings.HasSuffix(strings.TrimSpace(plain), ":")
			if !otherwayRe.MatchString(plain) {
				out = append(out, sentence)
			}
		}
		switch {
		case colon:
			under = begins
		case asked:
			if under != inList || !item {
				under = none
			}
		case under == begins, under == inList && item:
			if plain := markupCutRe.Replace(line); !declinedRe.MatchString(plain) && !otherwayRe.MatchString(plain) {
				out = append(out, line)
			}
			if under = none; item {
				under = inList
			}
		default:
			under = none
		}
	}
	return out
}

// replyTarget is what a line names, and by which rule.
type replyTarget struct {
	rule string
	kind string // proposal, permission, run or queue
	id   string // of a queue its repository
}

func (t replyTarget) String() string { return t.kind + ":" + t.id }

// replyFacts is what the rules read. A name that fits several is all of them.
type replyFacts interface {
	// byID are the account's requests whose ids are, or begin with, one of ids.
	byID(ctx context.Context, ids []string) ([]replyTarget, error)
	// byTitle are the requests whose title is in lines, by title, in lower case and without markup.
	byTitle(ctx context.Context, lines string) (map[string][]replyTarget, error)
	// queues are the repositories that have a merge queue.
	queues(ctx context.Context) ([]string, error)
	// read is how t stands now.
	read(ctx context.Context, t replyTarget) (workflow.LiveState, error)
}

// replyHit is a target that a reply asks about though it is settled.
type replyHit struct {
	replyTarget
	state string
}

type replyAsk struct {
	hits   []replyHit
	unread []replyTarget // what could not be read, or not told apart
	sounds bool
}

// askInReply finds what text asks the owner to decide that needs no decision any more.
func askInReply(ctx context.Context, facts replyFacts, text string) (replyAsk, error) {
	var out replyAsk
	asks := decisions(text)
	out.sounds = len(asks) > 0 || slices.ContainsFunc(replyLines(text), soundsRe.MatchString)
	if len(asks) == 0 {
		return out, nil
	}
	var targets []replyTarget
	add := func(ask string, t replyTarget) {
		if t.kind == "run" && laterRe.MatchString(ask) {
			return
		}
		if len(targets) < maxReplyTargets && !slices.ContainsFunc(targets, func(o replyTarget) bool { return o.kind == t.kind && o.id == t.id }) {
			targets = append(targets, t)
		}
	}
	names, plain := make([]map[string]string, len(asks)), make([]string, len(asks))
	var all []string
	queue := false
	for i, ask := range asks {
		words := urlRe.ReplaceAllString(ask, " ")
		names[i], plain[i] = idsIn(ask, words), plainLine(words)
		all = slices.AppendSeq(all, maps.Keys(names[i]))
		queue = queue || queuePageRe.MatchString(ask) && landRe.MatchString(words) && !queueOtherRe.MatchString(words)
	}
	if len(all) > 0 {
		found, err := facts.byID(ctx, all)
		if err != nil {
			return out, err
		}
		for i, ask := range asks {
			// links and whole ids first, as they say it best
			for _, name := range slices.SortedFunc(maps.Keys(names[i]), func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) }) {
				fits := slices.DeleteFunc(slices.Clone(found), func(t replyTarget) bool { return !strings.HasPrefix(t.id, name) })
				if len(fits) == 1 {
					fits[0].rule = names[i][name]
					add(ask, fits[0])
				}
			}
		}
	}
	titled, err := facts.byTitle(ctx, strings.Join(plain, "\n"))
	if err != nil {
		return out, err
	}
	for i, ask := range asks {
		for _, t := range oneTitled(plain[i], titled) {
			add(ask, t)
		}
	}
	if queue {
		repos, err := facts.queues(ctx)
		if err != nil {
			return out, err
		}
		if named := slices.DeleteFunc(slices.Clone(repos), func(r string) bool {
			_, name, _ := strings.Cut(r, "/")
			return !strings.Contains(strings.ToLower(text), name)
		}); len(named) > 0 {
			repos = named
		}
		if len(repos) == 1 {
			add("", replyTarget{rule: ruleQueue, kind: "queue", id: repos[0]})
		} else if len(repos) > 1 {
			out.unread = append(out.unread, replyTarget{rule: ruleQueue, kind: "queue"})
		}
	}
	for _, t := range targets {
		l, err := facts.read(ctx, t)
		if err != nil {
			return out, err
		}
		switch {
		case l.Outcome == workflow.LiveUnreadable:
			out.unread = append(out.unread, t)
		case l.Outcome == workflow.LiveDone, l.Outcome == workflow.LiveRefused,
			l.Outcome == workflow.LiveOver && t.kind != "run": // a run that ended is what a new question can be about
			out.hits = append(out.hits, replyHit{t, l.State})
		}
	}
	return out, nil
}

// idsIn are the ids of requests in ask, whole or their first 8 characters, each with its rule. words is ask without its links.
func idsIn(ask, words string) map[string]string {
	ids := map[string]string{}
	for _, m := range requestLinkRe.FindAllStringSubmatch(ask, maxReplyTargets) {
		ids[strings.ToLower(m[1])] = ruleLink
	}
	for _, id := range wholeIDRe.FindAllString(words, maxReplyTargets) {
		if id = strings.ToLower(id); ids[id] == "" {
			ids[id] = ruleID
		}
	}
	for rest := words; ; { // one at a time, as the end of one can be what the next begins with
		m := shortIDRe.FindStringSubmatchIndex(rest)
		if m == nil {
			return ids
		}
		if id := strings.ToLower(rest[m[2]:m[3]]); ids[id] == "" {
			ids[id] = ruleID
		}
		rest = rest[m[3]:]
	}
}

// plainLine is line as titles are compared with it.
func plainLine(line string) string {
	return strings.ToLower(strings.Join(strings.Fields(markupCutRe.Replace(line)), " "))
}

// oneTitled are the requests that line names by a title of exactly one. A title inside a longer one that is there too
// names nothing by itself.
func oneTitled(line string, titled map[string][]replyTarget) []replyTarget {
	var out []replyTarget
	titles := make([]string, 0, len(titled))
	for title := range titled {
		if standsAlone(line, title) {
			titles = append(titles, title)
		}
	}
	slices.Sort(titles)
	for _, title := range titles {
		if len(titled[title]) != 1 || slices.ContainsFunc(titles, func(o string) bool { return o != title && strings.Contains(o, title) }) {
			continue
		}
		t := titled[title][0]
		t.rule = ruleTitle
		out = append(out, t)
	}
	return out
}

// standsAlone reports whether title is in line as words of its own.
func standsAlone(line, title string) bool {
	for from := 0; ; {
		i := strings.Index(line[from:], title)
		if i < 0 {
			return false
		}
		i += from
		before, _ := utf8.DecodeLastRuneInString(line[:i])
		after, _ := utf8.DecodeRuneInString(line[i+len(title):])
		word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
		if !word(before) && !word(after) {
			return true
		}
		from = i + len(title)
	}
}

// liveReplyFacts reads in tx, for bot b, as of now.
type liveReplyFacts struct {
	tx  pgx.Tx
	b   Bot
	now time.Time
	by  time.Time // the machine's clock: when to stop reading
}

func (f liveReplyFacts) late() error {
	if time.Now().After(f.by) {
		return errors.New("what the reply names takes too long to read")
	}
	return nil
}

func (f liveReplyFacts) byID(ctx context.Context, ids []string) ([]replyTarget, error) {
	if err := f.late(); err != nil {
		return nil, err
	}
	rows, err := f.tx.Query(ctx, `SELECT '', x.kind, x.id::text FROM (SELECT 'proposal' AS kind, id FROM workflow_proposals WHERE account_id = $1
			UNION ALL SELECT 'permission', id FROM agent_approval_tokens WHERE account_id = $1
			UNION ALL SELECT 'run', id FROM workflow_runs WHERE account_id = $1) x
		WHERE x.id::text = ANY($2) OR left(x.id::text, 8) = ANY($2) LIMIT 200`, f.b.Account, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanReplyTarget)
}

func scanReplyTarget(r pgx.CollectableRow) (replyTarget, error) {
	var t replyTarget
	return t, r.Scan(&t.rule, &t.kind, &t.id)
}

func (f liveReplyFacts) byTitle(ctx context.Context, lines string) (map[string][]replyTarget, error) {
	if err := f.late(); err != nil {
		return nil, err
	}
	rows, err := f.tx.Query(ctx, `SELECT DISTINCT n.title, x.kind, x.id::text FROM (
			SELECT 'proposal' AS kind, id, ARRAY[summary] AS titles FROM workflow_proposals WHERE account_id = $1
			UNION ALL SELECT 'run', id, ARRAY[title, task_summary] FROM workflow_runs WHERE account_id = $1) x
		CROSS JOIN LATERAL (SELECT btrim(lower(regexp_replace(replace(replace(replace(t, '*', ''), '`+"`"+`', ''), '~~', ''), '\s+', ' ', 'g'))) AS title FROM unnest(x.titles) t WHERE length(t) BETWEEN $3 AND 300) n
		WHERE length(n.title) >= $3 AND position(' ' IN n.title) > 0 AND position(n.title IN $2) > 0 LIMIT 200`, f.b.Account, lines, minTitle)
	if err != nil {
		return nil, err
	}
	out := map[string][]replyTarget{}
	var title string
	var t replyTarget
	_, err = pgx.ForEachRow(rows, []any{&title, &t.kind, &t.id}, func() error { out[title] = append(out[title], t); return nil })
	return out, err
}

func (f liveReplyFacts) queues(ctx context.Context) ([]string, error) {
	rows, err := f.tx.Query(ctx, `SELECT repo FROM repo_queue_settings WHERE account_id = $1 AND file_mode NOT IN ('', 'none') ORDER BY repo LIMIT 50`, f.b.Account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (f liveReplyFacts) read(ctx context.Context, t replyTarget) (workflow.LiveState, error) {
	if err := f.late(); err != nil {
		return workflow.LiveState{}, err
	}
	x := target{kind: checkRequest, id: t.id}
	if t.kind == "queue" {
		var stopped bool
		if err := f.tx.QueryRow(ctx, `SELECT coalesce((SELECT stopped FROM repo_queue_settings WHERE account_id = $1 AND repo = $2), false)`, f.b.Account, t.id).Scan(&stopped); err != nil {
			return workflow.LiveState{}, err
		}
		if stopped { // it can be meant that it start again
			return workflow.LiveState{Outcome: workflow.LiveUnreadable}, nil
		}
		x = target{kind: checkQueue, queue: &QueueWanted{Repo: t.id, Mode: "land"}}
	}
	item, err := readTargetTx(ctx, f.tx, f.b, x, f.now)
	return workflow.LiveState{Outcome: item.Outcome, State: item.State, Revision: item.Revision}, err
}

// forOwner reports whether what turn t says goes to the owner: in a chat of theirs, not in a topic, nor between bots.
func forOwner(b Bot, t Turn) bool {
	return t.Kind != KindComms && t.Kind != KindReflect && (t.FromOwner || !b.OwnerMain || t.ThreadID == b.DefaultThreadID)
}

// replyAskTx reads what text, about to go out from turn t, asks of the owner. No failure of it is the reply's: tx is then as it
// was, and the answer says that it was not read.
func (s *Store) replyAskTx(ctx context.Context, tx pgx.Tx, t Turn, text string, now time.Time) (b Bot, a replyAsk, ok bool) {
	if !s.CheckAsks {
		return b, a, false
	}
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // a savepoint
		var err error
		if b, err = loadBotAny(ctx, sp, t.Account, t.BotID); err != nil || !forOwner(b, t) {
			return err
		}
		ok = true
		var before string
		if err := sp.QueryRow(ctx, `SELECT current_setting('statement_timeout')`).Scan(&before); err != nil {
			return err
		}
		if _, err := sp.Exec(ctx, `SELECT set_config('statement_timeout', $1, true)`, fmt.Sprint(replyReads.Milliseconds())); err != nil {
			return err
		}
		if a, err = askInReply(ctx, liveReplyFacts{sp, b, now, time.Now().Add(replyReads)}, text); err != nil {
			return err
		}
		_, err = sp.Exec(ctx, `SELECT set_config('statement_timeout', $1, true)`, before)
		return err
	})
	if err != nil {
		log.Printf("bot %s turn %s: what its reply asks was not read: %v", t.BotID, t.ID, err)
		a = replyAsk{unread: []replyTarget{{rule: ruleWording}}}
	}
	return b, a, ok
}

// recordReplyTx keeps what became of a reply that asks, by ids alone: never its words. A failure of it is not the reply's.
func recordReplyTx(ctx context.Context, tx pgx.Tx, t Turn, path string, message int64, a replyAsk, sentBack bool, now time.Time) {
	type row struct {
		verdict string
		target  replyTarget
	}
	var rows []row
	for _, h := range a.hits {
		rows = append(rows, row{map[bool]string{true: replySentBack, false: replyMissed}[sentBack], h.replyTarget})
	}
	if !sentBack {
		for _, u := range a.unread {
			rows = append(rows, row{replyUnread, u})
		}
		if len(rows) == 0 && a.sounds {
			rows = append(rows, row{replySounds, replyTarget{rule: ruleWording}})
		}
	}
	if len(rows) == 0 {
		return
	}
	if err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		for _, r := range rows {
			if _, err := sp.Exec(ctx, `INSERT INTO bot_reply_asks (account_id, bot_id, turn_id, message_id, path, rule, verdict, target_kind, target_id, at)
				VALUES ($1, $2, $3, nullif($4, 0), $5, $6, $7, $8, $9, $10)`, t.Account, t.BotID, t.ID, message, path, r.target.rule, r.verdict, r.target.kind, r.target.id, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		log.Printf("bot %s turn %s: what became of its reply was not kept: %v", t.BotID, t.ID, err)
	}
}

// maySendBack reports whether a reply of t with a may be held up: once a turn, for whatever reason, and never one that has
// to reach the owner now, nor one of a bot that was told of none of this.
func maySendBackTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, a replyAsk, text string) bool {
	if len(a.hits) == 0 || t.Held || t.Replied || b.LegacyPrompt || urgentRe.MatchString(clipText(text, urgentWithin)) {
		return false
	}
	var free bool
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		return sp.QueryRow(ctx, `SELECT NOT (urgent_notified OR emergency_notified) AND reply_held_at IS NULL FROM bot_turns WHERE id = $1`, t.ID).Scan(&free)
	})
	return err == nil && free
}

// hitWords tell the bot what its reply asks for that needs no answer.
func (a replyAsk) hitWords() string {
	var b strings.Builder
	for _, h := range a.hits {
		fmt.Fprintf(&b, "- %s: %s\n", h.replyTarget, h.state)
	}
	return b.String()
}

// askSettledTx sends text, turn t's reply, back when it asks the owner for what is settled, after a send-back for its
// length, if any: the two are one. It is kept as that one is (held_reply), and so is posted if no second try comes.
func (s *Store) askSettledTx(ctx context.Context, tx pgx.Tx, t Turn, text string, a replyAsk, b Bot, long error, now time.Time) (refusal, err error) {
	if long == nil && !maySendBackTx(ctx, tx, b, t, a, text) || long != nil && len(a.hits) == 0 {
		return long, nil
	}
	if long == nil {
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET held_reply = $2, reply_held_at = $3 WHERE id = $1`, t.ID, text, now); err != nil {
			return nil, err
		}
	}
	recordReplyTx(ctx, tx, t, pathReply, 0, a, true, now)
	msg := hostclient.ReplySentBack + " a request that needs no answer from them any more. This is how it stands now:\n" + a.hitWords() +
		"Send the whole reply again now with `intelligence bot reply`, without asking for that; keep all the rest. The next one is posted as it is. If you send none, this one is posted"
	if long != nil {
		msg = long.Error() + ".\nIt also asks for what needs no answer any more; leave that out:\n" + a.hitWords()
	}
	return &Error{Status: 422, Msg: msg}, nil
}

// sendFinalBackTx has turn t's agent write its final text again when that asks the owner for what is settled. The turn goes on for it,
// and text is kept meanwhile. False: it is to be posted as it is.
func (e *Engine) sendFinalBackTx(ctx context.Context, tx pgx.Tx, t Turn, x running, now time.Time) (bool, error) {
	if !e.Store.CheckAsks || x.runtime != RuntimePaseo || x.agentStatus != "idle" || !x.whole() || t.Held || t.Replied || !needsFinalCheck(t) ||
		e.limit(x)-now.Sub(x.since) < replyHeldFor+steerTTL {
		return false, nil
	}
	text, err := finalTranscriptTextTx(ctx, tx, t)
	if err != nil {
		return false, err
	}
	if text = clipReply(text); text == "" || isQuiet(text) {
		return false, nil
	}
	if posted, err := alreadyPostedInTurnTx(ctx, tx, t.ID, text); err != nil || posted {
		return false, err
	}
	b, a, ok := e.Store.replyAskTx(ctx, tx, t, text, now)
	if !ok || !maySendBackTx(ctx, tx, b, t, a, text) {
		return false, nil
	}
	note := fmt.Sprintf("--- For your turn %s (bot %s) ---\n\nYour last message is not posted yet. It asks the owner for what needs no answer from them any more. This is how it stands now:\n%s\n"+
		"Write your whole final answer again, without asking for that, and keep all the rest: only your last message is posted. If you write none, the first is posted as it is.\n", t.ID, b.Slug, a.hitWords())
	var d Dispatch
	if err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // a savepoint: a refused command leaves the text to be posted now
		var err error
		d, err = enqueue(ctx, sp, t.Host, hostclient.SendMessageKind, hostclient.AgentArgs{AgentID: t.AgentID, Text: note, Behavior: hostclient.Steer}, steerTTL, now)
		if err != nil {
			return err
		}
		_, err = sp.Exec(ctx, `UPDATE bot_turns SET held_reply = $2, reply_held_at = $3, held_command_id = $4::uuid, note_command_id = $4::uuid, note_from_id = NULL, idle_since = NULL WHERE id = $1`, t.ID, text, now, d.CommandID)
		return err
	}); err != nil {
		e.logf("bot %s: turn %s was not asked to write its answer again: %v", b.ID, t.ID, err)
		return false, nil
	}
	recordReplyTx(ctx, tx, t, pathFinal, 0, a, true, now)
	return true, nil
}

// secondFinalTx is what t's agent wrote after its final text was sent back (sendFinalBackTx): the text last written after that
// message reached it, "" for none. ok is false when it was no final text that was sent back.
func secondFinalTx(ctx context.Context, tx pgx.Tx, t Turn) (text string, ok bool, err error) {
	var command string
	if err := tx.QueryRow(ctx, `SELECT coalesce(held_command_id::text, '') FROM bot_turns WHERE id = $1`, t.ID).Scan(&command); err != nil || command == "" {
		return "", false, err
	}
	err = tx.QueryRow(ctx, `SELECT e.text FROM bot_turns t JOIN transcript_entries e ON `+ownEntry+`
		WHERE t.id = $1 AND e.kind = 'assistant_message' AND btrim(e.text) <> '' AND e.seq_start > (SELECT min(u.seq_start) FROM transcript_entries u
			WHERE u.host = t.host AND u.agent_id = t.agent_id AND u.kind = 'user_message' AND u.item->>'clientMessageId' = $2)
		ORDER BY e.seq_start DESC LIMIT 1`, t.ID, command).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", true, nil
	}
	if _, failed := DetectProviderError(t.Provider, text); failed { // no answer: the first is posted
		text = ""
	}
	return strings.TrimSpace(text), true, err
}

// lookAtPostedTx records what the final text that turn t posted just now, at now, asks of the owner. A failure of it is not the text's.
func (s *Store) lookAtPostedTx(ctx context.Context, tx pgx.Tx, t Turn, now time.Time) {
	if !s.CheckAsks {
		return
	}
	var id int64
	var text string
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		return sp.QueryRow(ctx, `SELECT id, body FROM bot_messages WHERE turn_id = $1 AND role = 'bot' AND NOT ack AND created_at = $2 ORDER BY id DESC LIMIT 1`, t.ID, now).Scan(&id, &text)
	})
	if err != nil { // none: it went to a topic
		return
	}
	if _, a, ok := s.replyAskTx(ctx, tx, t, text, now); ok {
		recordReplyTx(ctx, tx, t, pathFinal, id, a, false, now)
	}
}
