package web

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// botStreamTail is how many of a thread's newest messages a fresh bot stream starts from.
const botStreamTail = 100

// botStreamPage is how many older or newer messages ?before_event_id= and ?newer_than= answer with.
const botStreamPage = 50

// botStreamAround is how many messages before and after ?around_event_id= a window includes.
const botStreamAround = 25

// botStreamCatchUp is how many messages at most are sent after a given one.
const botStreamCatchUp = 1000

// botStreamGoal is one of the bot's active, auditing or needs_input goals, carried in botStreamState
// so the chat's Goal Strips update live over SSE.
type botStreamGoal struct {
	ID            string `json:"id"`
	ThreadID      string `json:"threadId"` // the thread its rounds run in
	Title         string `json:"title"`
	Status        string `json:"status"`
	RoundCount    int    `json:"roundCount"`
	MaxRounds     int    `json:"maxRounds"`
	ElapsedMs     int64  `json:"elapsedMs"`
	TokensUsed    int64  `json:"tokensUsed"`
	LastProgress  string `json:"lastProgress"`
	BlockedReason string `json:"blockedReason"`
	Question      string `json:"question"`         // of a goal that waits for the owner: what it asks, as plain text
	Posted        bool   `json:"posted,omitempty"` // its question is brought to them as a post in the main chat (botStreamPost)
}

// botStreamPost is what the bot's background work brought to the owner in its main chat, and why
// (bot_owner_posts; README, Bots: The main chat).
type botStreamPost struct {
	ID        string         `json:"id"`
	MessageID int64          `json:"messageId"` // the post itself, in the main chat
	Reason    string         `json:"reason"`    // decision, asked or urgent
	Status    string         `json:"status"`    // posted (open), answered, dismissed or withdrawn
	Title     string         `json:"title"`
	About     []botStreamRef `json:"about"`              // the background messages it is about
	Topic     string         `json:"topic,omitempty"`    // the page of the topic in Channels it comes from
	Asked     *botStreamRef  `json:"asked,omitempty"`    // the owner's message it is the outcome of; its text is the title of the post they answered with it, if any
	AnswerID  int64          `json:"answerId,omitempty"` // the owner's answer, in the main chat
	// Request is what a decision is about, when that waits for the owner by itself: its row of Needs you, with
	// its own buttons, settles it.
	Request *botStreamPostRequest `json:"request,omitempty"`
}

// botStreamPostRequest is a proposal, a permission request or a run at its sign-off.
type botStreamPostRequest struct {
	Kind string `json:"kind"` // proposal, permission or run
	ID   string `json:"id"`
	// Outcome is what became of it, when that closed the post (withdrawn): approved, not_now, answered,
	// withdrawn, expired, stale or canceled.
	Outcome string `json:"outcome,omitempty"`
}

// botStreamRef is a message of the bot's that another links to, in its thread.
type botStreamRef struct {
	ID       int64  `json:"id"`
	ThreadID string `json:"threadId"`
	Text     string `json:"text"` // how it begins, as plain text
}

// botStreamBackground is what a bot with bots.owner_main does outside its main chat.
type botStreamBackground struct {
	ThreadID string `json:"threadId"`
	Working  int    `json:"working"` // turns at work
	Queued   int    `json:"queued"`
	Doing    string `json:"doing"` // the goal or routine at work, by name; empty for messages
}

// botStreamState is "bot": what the bot is doing in the stream's thread, first and whenever it
// changes: its active turn there (a chat or goal turn, else a routine's that posts there), which Stop
// cancels, and the turns that wait. Label says it in a word: Idle, Queued or Running (Paused while
// the bot is paused and idle). WorkingThreads are all the bot's threads with a turn at work.
type botStreamState struct {
	BotID            string          `json:"botId"`
	Slug             string          `json:"slug"`
	ThreadID         string          `json:"threadId"`
	Status           string          `json:"status"` // the bot's: active, paused or archived
	Label            string          `json:"label"`
	QueuedTurns      int             `json:"queuedTurns"`
	ActiveTurnID     string          `json:"activeTurnId"`
	ActiveTurnStatus string          `json:"activeTurnStatus"`
	Host             string          `json:"host"`        // the active turn's host
	AgentID          string          `json:"agentId"`     // the active turn's agent, once known
	AgentStatus      string          `json:"agentStatus"` // that agent's Paseo status (running: it is working)
	AgentURL         string          `json:"agentUrl"`    // its live transcript page
	ActiveGoal       *botStreamGoal  `json:"activeGoal,omitempty"`
	Goals            []botStreamGoal `json:"goals,omitempty"` // every live goal, each with its thread, those that wait for the owner first; activeGoal is the first of this thread, or in the main chat of all
	OpenGoals        int             `json:"openGoals"`
	WorkingThreads   []string        `json:"workingThreads"`
	// NotNow is why the reply under way here cannot take a message that waits, in words for the owner; empty
	// when it can, and while none waits.
	NotNow string `json:"notNow,omitempty"`
	// HeardTo is the newest message of the main chat that the bot's other work was told of: one that waits up to
	// it cannot be changed or removed. 0 while none waits.
	HeardTo int64 `json:"heardTo,omitempty"`
	// With bots.owner_main its main chat is only the owner and the bot: Background is the rest of its work.
	OwnerMain  bool                 `json:"ownerMain,omitempty"`
	Background *botStreamBackground `json:"background,omitempty"`
	Posts      []botStreamPost      `json:"posts,omitempty"` // of the main chat: the open decision first, then the newest: a post changes after it was sent
}

// botStreamMessage is "message": one of the thread's messages, oldest first, with its Markdown
// rendered (raw HTML shown as text). Its event id resumes the stream after it.
type botStreamMessage struct {
	ID          int64  `json:"id"`
	ThreadID    string `json:"threadId"`
	Role        string `json:"role"` // user, bot or system
	OriginClass string `json:"originClass"`
	Author      string `json:"author"`
	FromOwner   bool   `json:"fromOwner"` // the owner's own words
	Sender      string `json:"sender"`    // else who wrote it, by name
	Body        string `json:"body"`
	HTML        string `json:"html"`
	TurnID      string `json:"turnId"`
	// Ack is a bot's word of what it is checking, before its answer: its turn works on (bot_messages.ack).
	Ack bool `json:"ack,omitempty"`
	// BackupModel is the provider/model that wrote a reply in place of BackupFor, the bot's own model
	// (or model group), which could not run (bot_turns.backup_for); both empty otherwise.
	BackupModel string `json:"backupModel,omitempty"`
	BackupFor   string `json:"backupFor,omitempty"`
	// ClientMessageID is the sending client's own id for it, so a page matches the message it sent.
	ClientMessageID string `json:"clientMessageId,omitempty"`
	// BetweenBots is talk that is not the owner's: another bot's or an agent's message, or a reply to
	// these alone, that nothing marks as for the owner (bot_unread_messages has the same rule). The
	// chat folds it. About is what such a message is about, in a line.
	BetweenBots bool `json:"betweenBots,omitempty"`
	// drops names the dropped requests that this answer is the first to report, each with its reason.
	drops  []string
	toBots bool   // between bots, folded or not: a reply's details then stay as they were written
	About  string `json:"about,omitempty"`
	// Post is why a message from the bot's background work is in the main chat. CopyOf is the message
	// there that this one, in the thread that asked, is a copy of: the owner's answer to such a post.
	Post   *botStreamPost `json:"post,omitempty"`
	GoalID string         `json:"goalId,omitempty"` // of a bot's message: the goal whose round wrote it
	CopyOf *botStreamRef  `json:"copyOf,omitempty"`
	// WaitedUntil is when a message to the bot stopped waiting: its turn (the first that tried it)
	// started, or ended without a start. Null while it waits. What the bot posted before then came first.
	WaitedUntil *time.Time      `json:"waitedUntil,omitempty" tstype:"string | null"`
	Cards       []botStreamCard `json:"cards,omitempty"`
	// Choices are the answers that a bot's question offers (botChoices), which the chat shows as buttons while
	// it is the last word there. Never those of a message with a card of its own or a request, which have buttons of their own.
	Choices   []string  `json:"choices,omitempty"`
	CreatedAt time.Time `json:"createdAt" tstype:"string"`
	// Rev stands for all of the above: a page that kept the message says it back (?have=), and is sent the
	// message again when it says anything else by now.
	Rev string `json:"rev,omitempty"`
}

func (m botStreamMessage) withRev() (botStreamMessage, error) {
	m.Rev = ""
	b, err := json.Marshal(m)
	if err != nil {
		return m, err
	}
	sum := sha256.Sum256(b)
	m.Rev = base64.RawURLEncoding.EncodeToString(sum[:9])
	return m, nil
}

// botStreamKept is "kept", before the messages of a stream asked for with ?have=: which of those the page has
// are the thread's newest ones and as they were. It is sent the others of the newest, and keeps no more than these.
type botStreamKept struct {
	IDs []int64 `json:"ids"`
}

// parseHave reads ?have=: the messages a page kept, each "<id>.<rev>", with commas between. What it cannot
// read, the page is taken not to have.
func parseHave(raw string) map[int64]string {
	have := map[int64]string{}
	for one := range strings.SplitSeq(raw, ",") {
		id, rev, _ := strings.Cut(one, ".")
		if n, err := strconv.ParseInt(id, 10, 64); err == nil && rev != "" {
			have[n] = rev
		}
	}
	return have
}

// botStreamHistory is "history": where the thread's messages begin and end, so a page knows
// whether there are older or newer ones than it has, the first the owner has not read (0: none),
// and the bot's newest message id.
type botStreamHistory struct {
	FirstID  int64 `json:"firstId"`
	LastID   int64 `json:"lastId"`
	UnreadID int64 `json:"unreadId"`
	LatestID int64 `json:"latestId,omitempty"`
}

// botStreamTurn is one of the thread's turns, as "turns" lists them.
type botStreamTurn struct {
	ID          string     `json:"id"`
	Kind        string     `json:"kind"` // message, routine or heartbeat
	Status      string     `json:"status"`
	Outcome     string     `json:"outcome"`
	Error       string     `json:"error"`
	Failure     string     `json:"failure"`    // failed after it started: why, in a plain sentence
	CanRetry    bool       `json:"canRetry"`   // so failed without a reply: POST /api/bots/{id}/turns/{tid}/retry answers its messages again
	MessageIDs  []int64    `json:"messageIds"` // the messages it answers, of the thread's newest
	Summary     string     `json:"summary"`
	RoutineName string     `json:"routineName"`
	Host        string     `json:"host"`
	AgentID     string     `json:"agentId"`
	AgentURL    string     `json:"agentUrl"`
	CreatedAt   time.Time  `json:"createdAt" tstype:"string"`
	StartedAt   *time.Time `json:"startedAt" tstype:"string | null"`
	FinishedAt  *time.Time `json:"finishedAt" tstype:"string | null"`
	// Work is what it came to in numbers, once it replied or ended: the line its steps fold to. Nil when it
	// did nothing but answer.
	Work *botStreamWork `json:"work,omitempty"`
}

// botStreamTurns is "turns": the thread's newest turns, newest first, whenever they change.
type botStreamTurns struct {
	Turns []botStreamTurn `json:"turns"`
}

// botStreamActivity is "activity": what the running turn's agent is doing, for the chat's live
// reply. Text is the reply it is writing: its newest assistant_message since the turn began, unless
// it is a short word on the way to its next step. HTML is that rendered (raw HTML shown as text).
// Doing says what it is doing in plain words, and Steps are the last of those lines so far, oldest first
// (Earlier: there are more before them, which ?work= has). Sent when it changes; once the turn ends, an
// empty one (TurnID "") clears the live reply.
type botStreamActivity struct {
	TurnID  string          `json:"turnId"`
	AgentID string          `json:"agentId"`
	Text    string          `json:"text"`
	HTML    string          `json:"html"`
	Doing   string          `json:"doing"`
	Steps   []botStreamStep `json:"steps"`
	Earlier bool            `json:"earlier,omitempty"`
}

// botStreamStep is one line of what a turn did, for a reader: no command, prompt or id, and of a thought
// only how it begins. What was run, what that answered and the whole thought are in transcript_entries, from
// Seq to End, which the app reads through /api/sql when the line is opened.
type botStreamStep struct {
	Seq      int    `json:"seq"`
	End      int    `json:"end,omitempty"` // the last of the N calls, the same by name, that the line stands for
	N        int    `json:"n,omitempty"`
	Text     string `json:"text"`
	Said     bool   `json:"said,omitempty"`     // the agent's own words, not a step's name
	Thinking bool   `json:"thinking,omitempty"` // a thought: its first words, or none
	Status   string `json:"status,omitempty"`   // a step's: running, completed, failed, ...; a thought's while it is the newest: running
}

// botStreamWork counts what a turn did, as its folded line says it.
type botStreamWork struct {
	Files    int `json:"files,omitempty"` // changed or written, each once
	Commands int `json:"commands,omitempty"`
	Reads    int `json:"reads,omitempty"`
	Searches int `json:"searches,omitempty"`
	Pages    int `json:"pages,omitempty"` // of the web
	Other    int `json:"other,omitempty"` // any other tool
	Thoughts int `json:"thoughts,omitempty"`
}

// botStreamDid is "work", the answer to ?work=<turn id>: the lines of all a turn did, oldest first, as many
// as botWorkSteps.
type botStreamDid struct {
	TurnID  string          `json:"turnId"`
	Steps   []botStreamStep `json:"steps"`
	Earlier bool            `json:"earlier,omitempty"`
}

// Live activity limits.
const (
	botActivitySteps = 12       // lines an activity lists
	botActivityText  = 32 << 10 // bytes of the reply being written it sends
	botActivityScan  = 200      // newest transcript entries it reads
	botWorkSteps     = 500      // lines ?work= lists
	botWorkScan      = 3000     // newest transcript entries of a turn it reads, and that are counted
	botThoughtRunes  = 90       // of how a thought begins
	botRemarkRunes   = 280      // a longer text, or one of several paragraphs, is a reply, not a remark
)

// botRemark reports whether text is a short word on the way, not a reply.
func botRemark(text string) bool {
	text = strings.TrimSpace(text)
	return utf8.RuneCountInString(text) <= botRemarkRunes && !strings.Contains(text, "\n\n")
}

// botEntriesSQL reads one transcript's entries as scanBotSteps wants them, newest first: of a tool call only
// what names it, as its output can be large, and of a thought how it begins.
const botEntriesSQL = `SELECT seq_start, kind, CASE kind WHEN 'assistant_message' THEN text WHEN 'reasoning' THEN left(text, 1000) ELSE '' END,
		CASE WHEN kind = 'tool_call' THEN jsonb_build_object('name', item->'name', 'status', item->'status', 'detail',
			jsonb_build_object('type', item->'detail'->'type', 'command', left(item->'detail'->>'command', 4000), 'filePath', item->'detail'->'filePath')) END
	FROM transcript_entries
	WHERE host = $1 AND agent_id = $2 AND seq_start >= $3 AND seq_start <= $4 AND kind IN ('assistant_message', 'tool_call', 'reasoning')
	ORDER BY seq_start DESC LIMIT $5`

// botSteps is what scanBotSteps makes of a turn's entries.
type botSteps struct {
	Lines []botStreamStep // newest first
	Text  string          // the reply being written, or written
	Since bool            // a step came after it
	Words string          // the newest words on the way
	Step  string          // the newest step's name
}

// scanBotSteps reads botEntriesSQL's rows. A thought is a line of its own, and never the reply, its words or a
// step's name.
func scanBotSteps(rows pgx.Rows) (botSteps, error) {
	defer rows.Close()
	var out botSteps
	latest, newest := true, true // of all entries, and of the texts
	for rows.Next() {
		var seq int
		var kind, text string
		var item []byte
		if err := rows.Scan(&seq, &kind, &text, &item); err != nil {
			return out, err
		}
		if kind == "tool_call" {
			tv := parseTool(fleet.Entry{TranscriptEntry: hostclient.TranscriptEntry{Item: item}})
			var it struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(item, &it)
			if tv.Type == "plain_text" || it.Name == "ToolSearch" { // the harness's own
				continue
			}
			latest = false
			line := botStepName(tv, it.Name)
			out.Step = cmp.Or(out.Step, line)
			out.Lines = joinBotStep(out.Lines, botStreamStep{Seq: seq, Text: line, Status: tv.Status})
			continue
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		isLatest := latest
		latest = false
		if kind == "reasoning" {
			thought := botStreamStep{Seq: seq, Text: botClip(botWords(text), botThoughtRunes), Thinking: true}
			if isLatest {
				thought.Status = "running"
			}
			out.Lines = append(out.Lines, thought)
			continue
		}
		said := botWords(text)
		writing := newest && said != "" && (out.Step == "" || !botRemark(text))
		if newest {
			newest, out.Since = false, out.Step != ""
		}
		if writing {
			out.Text = text
			continue
		}
		if said != "" {
			out.Words = cmp.Or(out.Words, said)
			out.Lines = append(out.Lines, botStreamStep{Seq: seq, Text: said, Said: true})
		}
	}
	return out, rows.Err()
}

// joinBotStep adds a tool call to lines, newest first. The same again is one line, that keeps its first seq as
// more come.
func joinBotStep(lines []botStreamStep, s botStreamStep) []botStreamStep {
	if len(lines) == 0 {
		return append(lines, s)
	}
	last := &lines[len(lines)-1]
	if last.Said || last.Thinking || last.Text != s.Text {
		return append(lines, s)
	}
	last.End, last.N = cmp.Or(last.End, last.Seq), max(last.N, 1)+1
	last.Seq = s.Seq
	return lines
}

// lastBotSteps is the last n of lines (newest first), oldest first, and whether there are more before them.
func lastBotSteps(lines []botStreamStep, n int) (steps []botStreamStep, earlier bool) {
	steps = append([]botStreamStep{}, lines[:min(len(lines), n)]...)
	slices.Reverse(steps)
	return steps, len(lines) > n
}

// readBotActivity is what agent on host has done since seq floor (the turn's first entry), for turn; toBots:
// that turn answers other bots, not the owner.
func readBotActivity(ctx context.Context, v viewer, host, agent string, floor int, turn string, toBots bool) (botStreamActivity, error) {
	act := botStreamActivity{TurnID: turn, AgentID: agent, Steps: []botStreamStep{}}
	rows, err := v.pool.Query(ctx, botEntriesSQL, host, agent, floor, math.MaxInt32, botActivityScan)
	if err != nil {
		return act, err
	}
	did, err := scanBotSteps(rows)
	if err != nil {
		return act, err
	}
	act.Text = did.Text
	switch {
	case act.Text != "" && did.Since:
		act.Doing = did.Step
	case act.Text != "":
		act.Doing = "Writing its reply"
	default:
		act.Doing = cmp.Or(did.Words, did.Step)
	}
	act.Steps, act.Earlier = lastBotSteps(did.Lines, botActivitySteps)
	if len(act.Text) > botActivityText {
		act.Text = strings.ToValidUTF8(act.Text[len(act.Text)-botActivityText:], "") // the end is what is new
	}
	if act.Text != "" {
		act.HTML = string(localMarkdown(act.Text))
		if !toBots {
			act.HTML = botReplyHTML(act.Text, func(s string) string { return string(localMarkdown(s)) })
		}
	}
	return act, nil
}

// botTurnEndSQL is the last entry of turn t's agent that is t's: the next turn it ran began after that, or at
// the same entry when t was stopped before it did anything.
const botTurnEndSQL = `coalesce((SELECT min(n.transcript_seq) FROM bot_turns n WHERE n.host = t.host AND n.agent_id = t.agent_id AND n.agent_id <> ''
	AND n.transcript_seq >= t.transcript_seq AND n.started_at > t.started_at), 2147483647)`

// readBotDid is all that turn of ref's thread did; ok is false when it is none of that thread's.
func readBotDid(ctx context.Context, v viewer, ref botRef, turn string) (did botStreamDid, ok bool, err error) {
	did = botStreamDid{TurnID: turn, Steps: []botStreamStep{}}
	var host, agent string
	var after, end int
	err = v.pool.QueryRow(ctx, `SELECT t.host, t.agent_id, t.transcript_seq, `+botTurnEndSQL+` FROM bot_turns t WHERE t.id = $1::uuid AND t.thread_id = $2::uuid`,
		turn, ref.Thread).Scan(&host, &agent, &after, &end)
	if errors.Is(err, pgx.ErrNoRows) {
		return did, false, nil
	}
	if err != nil || agent == "" {
		return did, err == nil, err
	}
	rows, err := v.pool.Query(ctx, botEntriesSQL, host, agent, max(after+1, 0), end, botWorkScan)
	if err != nil {
		return did, false, err
	}
	steps, err := scanBotSteps(rows)
	if err != nil {
		return did, false, err
	}
	did.Steps, did.Earlier = lastBotSteps(steps.Lines, botWorkSteps)
	return did, true, nil
}

// readBotWork counts what each of turns that replied or ended did, by turn. What a call is comes from its
// tool's name where that says it: the rest of an entry can be large, and is read only for the others and for
// which file was changed.
func readBotWork(ctx context.Context, v viewer, turns []string) (map[string]*botStreamWork, error) {
	out := map[string]*botStreamWork{}
	rows, err := v.pool.Query(ctx, `SELECT t.id::text,
			count(DISTINCT coalesce(nullif(x.path, ''), x.seq::text)) FILTER (WHERE x.type IN ('edit', 'write')), count(*) FILTER (WHERE x.type = 'shell'),
			count(*) FILTER (WHERE x.type = 'read'), count(*) FILTER (WHERE x.type = 'search'), count(*) FILTER (WHERE x.type = 'fetch'),
			count(*) FILTER (WHERE x.type NOT IN ('edit', 'write', 'shell', 'read', 'search', 'fetch', 'plain_text', 'plan', 'thought')), count(*) FILTER (WHERE x.type = 'thought')
		FROM (SELECT t.*, `+botTurnEndSQL+` AS last_seq FROM bot_turns t
			WHERE t.id = ANY($1::uuid[]) AND t.agent_id <> '' AND (t.replied OR t.finished_at IS NOT NULL)) t
		CROSS JOIN LATERAL (SELECT c.seq_start AS seq, c.type, CASE WHEN c.type IN ('edit', 'write') THEN c.item->'detail'->>'filePath' END AS path
			FROM (SELECT e.seq_start, e.item, CASE WHEN e.kind = 'reasoning' THEN 'thought' WHEN e.tool IN ('Bash', 'bash', 'shell', 'exec_command', 'run_command') THEN 'shell'
					WHEN e.tool IN ('Read', 'read', 'read_file', 'view_file') THEN 'read' ELSE coalesce(e.item->'detail'->>'type', '') END AS type
				FROM transcript_entries e
				WHERE e.host = t.host AND e.agent_id = t.agent_id AND e.seq_start > t.transcript_seq AND e.seq_start <= t.last_seq
					AND (e.kind = 'tool_call' AND e.tool NOT IN ('ToolSearch', 'TodoWrite', 'update_plan', 'update_steps') OR e.kind = 'reasoning' AND btrim(e.text, E' \n\t') <> '')
				ORDER BY e.seq_start DESC LIMIT $2) c) x
		GROUP BY t.id`, turns, botWorkScan)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var w botStreamWork
		if err := rows.Scan(&id, &w.Files, &w.Commands, &w.Reads, &w.Searches, &w.Pages, &w.Other, &w.Thoughts); err != nil {
			return nil, err
		}
		if w != (botStreamWork{}) {
			out[id] = &w
		}
	}
	return out, rows.Err()
}

// botRef is the bot (and thread) a bot stream follows.
type botRef struct{ ID, Slug, Thread string }

// resolveBotThread finds, through the account's role, the bot ref names (a live bot's slug, or
// any of its bots' id) and its thread (thread, or the default one); ok is false when either is
// not the account's.
func resolveBotThread(ctx context.Context, v viewer, ref, thread string) (botRef, bool, error) {
	var b botRef
	cond := "b.slug = $1 AND b.deleted_at IS NULL"
	if botIDRe.MatchString(ref) {
		cond = "b.id = $1::uuid"
	} else if !botSlugRe.MatchString(ref) {
		return b, false, nil
	}
	if thread != "" && !botIDRe.MatchString(thread) {
		return b, false, nil
	}
	err := v.pool.QueryRow(ctx, `SELECT b.id::text, b.slug, coalesce(th.id::text, '') FROM bots b
		LEFT JOIN bot_threads th ON th.bot_id = b.id AND CASE WHEN $2 = '' THEN th.is_default ELSE th.id::text = $2 END
		WHERE `+cond+` ORDER BY b.deleted_at NULLS FIRST LIMIT 1`, ref, strings.ToLower(thread)).Scan(&b.ID, &b.Slug, &b.Thread)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && b.Thread == "" {
		return b, false, nil
	}
	return b, err == nil, err
}

// readBotStreamState reads what the bot is doing in ref's thread (botStreamState).
func readBotStreamState(ctx context.Context, v viewer, ref botRef) (botStreamState, error) {
	st := botStreamState{BotID: ref.ID, Slug: ref.Slug, ThreadID: ref.Thread}
	var queued, openGoals int64
	var mainChat bool
	// its chat or goal turn first (lane_id is the thread's), else the oldest routine that posts here; a
	// reflection shows in no chat
	err := v.pool.QueryRow(ctx, `SELECT b.status, (SELECT count(*) FROM bot_turns q WHERE q.bot_id = b.id AND q.thread_id = $2::uuid AND q.kind <> 'reflect' AND q.status = 'queued'),
			coalesce(t.id::text, ''), coalesce(t.status, ''), coalesce(t.host, ''), coalesce(t.agent_id, ''),
			coalesce((SELECT a.status FROM agents a WHERE a.host = t.host AND a.id = t.agent_id), ''),
			(SELECT count(*) FROM bot_goals g WHERE g.bot_id = b.id AND g.status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')),
			ARRAY(SELECT DISTINCT w.thread_id::text FROM bot_turns w WHERE w.bot_id = b.id AND w.kind <> 'reflect' AND w.status IN ('starting', 'running') ORDER BY 1),
			EXISTS (SELECT 1 FROM bot_threads th WHERE th.id = $2::uuid AND th.is_default), b.owner_main
		FROM bots b LEFT JOIN LATERAL (
			SELECT x.id, x.status, x.host, x.agent_id FROM bot_turns x WHERE x.bot_id = b.id AND x.thread_id = $2::uuid AND x.kind <> 'reflect' AND x.status IN ('starting', 'running')
			ORDER BY x.lane_id = x.thread_id DESC, x.created_at, x.id LIMIT 1) t ON true
		WHERE b.id = $1`, ref.ID, ref.Thread).Scan(&st.Status, &queued, &st.ActiveTurnID, &st.ActiveTurnStatus, &st.Host, &st.AgentID, &st.AgentStatus, &openGoals,
		&st.WorkingThreads, &mainChat, &st.OwnerMain)
	if err != nil {
		return st, err
	}
	st.QueuedTurns = int(queued)
	st.OpenGoals = int(openGoals)
	if queued > 0 && st.ActiveTurnID != "" {
		if st.NotNow, err = bot.WhyNotNow(ctx, v.pool, ref.Thread); err != nil {
			return st, err
		}
	}
	if queued > 0 && mainChat {
		if err := v.pool.QueryRow(ctx, `SELECT coalesce(max(t.main_seen_id), 0) FROM (SELECT x.*, $2::uuid AS main_lane FROM bot_turns x WHERE x.bot_id = $1::uuid) t
			WHERE `+bot.HeardOfMain, ref.ID, ref.Thread).Scan(&st.HeardTo); err != nil {
			return st, err
		}
	}
	st.Label = botTurnLabel(st.Status, st.ActiveTurnStatus, queued)
	if st.Host != "" && st.AgentID != "" {
		st.AgentURL = "/hosts/" + st.Host + "/agents/" + st.AgentID
	}
	if st.OwnerMain {
		if st.Background, err = readBotBackground(ctx, v, ref.ID); err != nil {
			return st, err
		}
	}
	if mainChat {
		if st.Posts, err = readBotPosts(ctx, v, `p.bot_id = $1::uuid AND p.status NOT IN ('waiting', 'released') AND p.message_id IS NOT NULL
			ORDER BY p.reason = 'decision' AND p.status = 'posted' DESC, p.posted_at DESC, p.id LIMIT 30`, ref.ID); err != nil {
			return st, err
		}
	}
	rows, err := v.pool.Query(ctx, `SELECT id::text, thread_id::text, title, status, round_count, max_rounds, elapsed_ms, tokens_used, last_progress, blocked_reason,
			status = 'needs_input' AND EXISTS (SELECT 1 FROM bot_owner_posts p WHERE p.goal_id = bot_goals.id AND p.status IN ('waiting', 'posted', 'dismissed'))
		FROM bot_goals WHERE bot_id = $1::uuid AND status IN ('active', 'auditing', 'needs_input')
		ORDER BY CASE WHEN status = 'needs_input' THEN 0 ELSE 1 END, CASE WHEN status = 'needs_input' THEN updated_at END DESC, created_at, id LIMIT 50`, ref.ID)
	if err != nil {
		return st, err
	}
	st.Goals, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (botStreamGoal, error) {
		var g botStreamGoal
		if err := r.Scan(&g.ID, &g.ThreadID, &g.Title, &g.Status, &g.RoundCount, &g.MaxRounds, &g.ElapsedMs, &g.TokensUsed, &g.LastProgress, &g.BlockedReason, &g.Posted); err != nil {
			return g, err
		}
		if g.Status == bot.GoalNeedsInput {
			g.Question = botQuestionText(g.BlockedReason)
		}
		return g, nil
	})
	if err != nil {
		return st, err
	}
	for i := range st.Goals {
		if mainChat && !st.OwnerMain || st.Goals[i].ThreadID == ref.Thread {
			st.ActiveGoal = &st.Goals[i]
			break
		}
	}
	return st, nil
}

// readBotBackground is what bot id, with bots.owner_main, does outside its main chat; nil before it has
// a background thread.
func readBotBackground(ctx context.Context, v viewer, id string) (*botStreamBackground, error) {
	var bg botStreamBackground
	err := v.pool.QueryRow(ctx, `SELECT h.id::text, count(t.id) FILTER (WHERE t.status <> 'queued'), count(t.id) FILTER (WHERE t.status = 'queued'),
			coalesce((array_agg(coalesce(g.title, r.name, '') ORDER BY t.created_at, t.id) FILTER (WHERE t.status <> 'queued'))[1], '')
		FROM bot_threads h JOIN bot_threads m ON m.bot_id = h.bot_id AND m.is_default
		LEFT JOIN bot_turns t ON t.bot_id = h.bot_id AND t.status IN ('queued', 'starting', 'running') AND t.lane_id <> m.id AND t.kind NOT IN ('comms', 'reflect')
		LEFT JOIN bot_goals g ON g.id = t.goal_id LEFT JOIN bot_routines r ON r.id = t.routine_id
		WHERE h.bot_id = $1::uuid AND h.is_background GROUP BY h.id`, id).Scan(&bg.ThreadID, &bg.Working, &bg.Queued, &bg.Doing)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &bg, err
}

// readBotPosts is the posts p that where names, with the messages they link to.
func readBotPosts(ctx context.Context, v viewer, where string, args ...any) ([]botStreamPost, error) {
	rows, err := v.pool.Query(ctx, `SELECT p.id::text, coalesce(p.message_id, 0), p.reason, p.status, p.title, coalesce(p.answer_message_id, 0),
			coalesce(a.id, 0), coalesce(a.thread_id::text, ''), CASE WHEN a.id IS NULL THEN '' ELSE left(`+bot.PostAskedWords+`, 1000) END,
			coalesce((SELECT jsonb_agg(jsonb_build_object('id', m.id, 'threadId', m.thread_id, 'text', left(m.body, 1000)) ORDER BY m.id)
				FROM bot_messages m WHERE m.id = ANY(p.about_message_ids)), '[]'),
			coalesce((SELECT '/bots/channels/' || c.slug || '/' || o.id FROM comms_topics o JOIN comms_channels c ON c.id = o.channel_id
				WHERE o.id = coalesce(p.topic_id, (SELECT h.topic_id FROM bot_threads h WHERE h.id = p.thread_id))), ''),
			p.request_kind, coalesce(p.request_id::text, ''), p.request_outcome
		FROM bot_owner_posts p LEFT JOIN bot_messages a ON a.id = p.asked_message_id AND a.bot_id = p.bot_id
		WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (botStreamPost, error) {
		var p botStreamPost
		var asked botStreamRef
		var request botStreamPostRequest
		var about []byte
		if err := r.Scan(&p.ID, &p.MessageID, &p.Reason, &p.Status, &p.Title, &p.AnswerID, &asked.ID, &asked.ThreadID, &asked.Text, &about, &p.Topic,
			&request.Kind, &request.ID, &request.Outcome); err != nil {
			return p, err
		}
		if err := json.Unmarshal(about, &p.About); err != nil {
			return p, err
		}
		for i := range p.About {
			p.About[i].Text = botAbout(p.About[i].Text)
		}
		if asked.ID != 0 {
			asked.Text = botAbout(asked.Text)
			p.Asked = &asked
		}
		if request.Kind != "" {
			p.Request = &request
		}
		return p, nil
	})
}

// botTurnLabel is what a bot is doing, in a word: Running (a turn is starting or running), Queued
// (one waits), Paused (paused and idle), Archived, or Idle.
func botTurnLabel(status, activeTurn string, queued int64) string {
	switch {
	case activeTurn != "":
		return "Running"
	case queued > 0:
		return "Queued"
	case status == bot.StatusPaused:
		return "Paused"
	case status == bot.StatusArchived:
		return "Archived"
	}
	return "Idle"
}

// readBotHistory is where the thread's messages begin and end, where its unread ones begin, and
// the bot's newest message: this thread's with bots.owner_main, as what is read there says nothing of
// the main chat, or the other way round.
func readBotHistory(ctx context.Context, v viewer, ref botRef) (h botStreamHistory, err error) {
	err = v.pool.QueryRow(ctx, `SELECT coalesce((SELECT id FROM bot_messages WHERE thread_id = $2::uuid ORDER BY id LIMIT 1), 0),
		coalesce((SELECT id FROM bot_messages WHERE thread_id = $2::uuid ORDER BY id DESC LIMIT 1), 0),
		coalesce((SELECT min(message_id) FROM bot_unread_messages WHERE bot_id = $1::uuid AND thread_id = $2::uuid), 0),
		coalesce((SELECT max(m.id) FROM bot_messages m JOIN bots b ON b.id = m.bot_id
			WHERE m.bot_id = $1::uuid AND (NOT b.owner_main OR m.thread_id = $2::uuid)), 0)`, ref.ID, ref.Thread).Scan(&h.FirstID, &h.LastID, &h.UnreadID, &h.LatestID)
	return h, err
}

// readBotMessages is the thread's newest limit messages after id after and before id before (0: no
// such bound), oldest first, with their attachments rendered and their cards hydrated.
func (a *app) readBotMessages(ctx context.Context, r *http.Request, v viewer, thread string, after, before int64, limit int) ([]botStreamMessage, error) {
	return a.readBotMessagesOrdered(ctx, r, v, thread, after, before, limit, true)
}

// readBotMessagesOrdered is readBotMessages with newest choosing whether to take the newest limit
// messages (ORDER BY id DESC LIMIT) or the oldest limit messages (ORDER BY id ASC LIMIT), always
// returned oldest first.
func (a *app) readBotMessagesOrdered(ctx context.Context, r *http.Request, v viewer, thread string, after, before int64, limit int, newest bool) ([]botStreamMessage, error) {
	order := "DESC"
	if !newest {
		order = "ASC"
	}
	rows, err := v.pool.Query(ctx, `SELECT m.id, m.thread_id::text, m.role, m.origin_class, m.author, m.body, coalesce(m.turn_id::text, ''), coalesce(m.client_message_id, ''), m.created_at, m.ack,
			s.from_owner, s.sender, CASE WHEN m.role = 'bot' AND t.backup_for <> '' THEN t.provider || '/' || t.model ELSE '' END, CASE WHEN m.role = 'bot' THEN coalesce(t.backup_for, '') ELSE '' END,
			bs.between_bots, bs.between_bots AND NOT h.is_background, -- there it is all there is, so nothing is folded
			coalesce(o.id, 0), coalesce(o.thread_id::text, ''),
			CASE WHEN m.role = 'bot' THEN coalesce(t.goal_id::text, '') ELSE '' END,
			CASE WHEN m.role <> 'user' THEN NULL WHEN t.id IS NULL THEN m.created_at WHEN t.retry_of_turn_id IS NULL THEN coalesce(t.started_at, t.finished_at)
				ELSE (WITH RECURSIVE tries AS (SELECT x.id, x.retry_of_turn_id, x.started_at FROM bot_turns x WHERE x.id = t.retry_of_turn_id
					UNION SELECT x.id, x.retry_of_turn_id, x.started_at FROM bot_turns x JOIN tries y ON x.id = y.retry_of_turn_id)
					SELECT min(started_at) FROM tries) END,
			ARRAY(SELECT 'Dropped request #' || d.asked_message_id || ' (' || left(q.body, 80) || ') — ' || d.why
			      FROM bot_requests d JOIN bot_messages q ON q.id = d.asked_message_id
			      WHERE d.shown_message_id = m.id ORDER BY d.asked_message_id)
		FROM (SELECT * FROM bot_messages WHERE thread_id = $1 AND id > $2 AND ($3::bigint = 0 OR id < $3) ORDER BY id `+order+` LIMIT $4) m
		JOIN bot_message_senders s ON s.message_id = m.id
		JOIN bot_message_search bs ON bs.id = m.id
		JOIN bot_threads h ON h.id = m.thread_id
		LEFT JOIN bot_messages o ON o.id = m.copy_of_message_id
		LEFT JOIN bot_turns t ON t.id = m.turn_id ORDER BY m.id`, thread, after, before, limit)
	if err != nil {
		return nil, err
	}
	msgs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (botStreamMessage, error) {
		var m botStreamMessage
		var of botStreamRef
		if err := r.Scan(&m.ID, &m.ThreadID, &m.Role, &m.OriginClass, &m.Author, &m.Body, &m.TurnID, &m.ClientMessageID, &m.CreatedAt, &m.Ack, &m.FromOwner, &m.Sender, &m.BackupModel, &m.BackupFor, &m.toBots, &m.BetweenBots, &of.ID, &of.ThreadID, &m.GoalID, &m.WaitedUntil, &m.drops); err != nil {
			return m, err
		}
		if of.ID != 0 { // the owner's own words, passed on
			m.CopyOf, m.FromOwner, m.Sender, m.BetweenBots = &of, true, "", false
		}
		if m.Role == "bot" {
			m.BetweenBots = replyBetweenBots(v, m.BetweenBots, m.Body)
		}
		if m.BetweenBots && m.Role == "user" {
			m.About = botAbout(m.Body)
		}
		if m.WaitedUntil != nil {
			at := m.WaitedUntil.UTC()
			m.WaitedUntil = &at
		}
		m.CreatedAt = m.CreatedAt.UTC()
		return m, nil
	})
	if err != nil {
		return nil, err
	}
	var ids []string
	msgIDs := make([]int64, 0, len(msgs))
	for _, m := range msgs {
		msgIDs = append(msgIDs, m.ID)
		for _, ref := range attachment.Reference.FindAllStringSubmatch(m.Body, -1) {
			ids = append(ids, ref[1])
		}
	}
	files, err := readBotAttachments(ctx, v, ids)
	if err != nil {
		return nil, err
	}
	cardsByMsg, failed, err := a.hydrateBotMessageCards(ctx, r, v, msgIDs)
	if err != nil {
		return nil, err
	}
	for _, err := range failed {
		return nil, err // without its card the message would say that its request is gone
	}
	posts, err := readBotPosts(ctx, v, `p.message_id = ANY($1) AND p.status <> 'released'`, msgIDs)
	if err != nil {
		return nil, err
	}
	postOf := map[int64]*botStreamPost{}
	for i := range posts {
		postOf[posts[i].MessageID] = &posts[i]
	}
	for i := range msgs {
		msgs[i].Post = postOf[msgs[i].ID]
		render := func(s string) string { return botMessageHTML(s, files) }
		if msgs[i].Role == "system" { // the server's own words, with titles that others wrote: plain text
			msgs[i].HTML = "<p>" + html.EscapeString(msgs[i].Body) + "</p>"
		} else if msgs[i].Role == "bot" && !msgs[i].toBots {
			msgs[i].HTML = botReplyHTML(msgs[i].Body, render)
		} else {
			msgs[i].HTML = render(msgs[i].Body)
		}
		for _, drop := range msgs[i].drops {
			msgs[i].HTML += "<p><strong>" + html.EscapeString(drop) + "</strong></p>"
		}
		if cards := cardsByMsg[msgs[i].ID]; len(cards) > 0 {
			msgs[i].Cards = cards
		}
		if m := &msgs[i]; m.Role == "bot" && !m.toBots && !m.Ack && !ownCards(m.Cards) && (m.Post == nil || m.Post.Request == nil && m.Post.Status == "posted") {
			m.Choices = botChoices(m.Body)
		}
	}
	return msgs, nil
}

// replyBetweenBots is whether a bot's message is talk between bots: marked is what bot_message_search says, and one
// that speaks to the owner is theirs all the same.
func replyBetweenBots(v viewer, marked bool, body string) bool {
	return marked && !botSpeaksTo(body, v.acct.Username, botOwnerName)
}

// tagOrAttachment matches an HTML tag or an attachment reference in text.
var tagOrAttachment = regexp.MustCompile(`<[^>]*>|` + attachment.Reference.String())

// botAttachment is a file a message attaches, as its chat shows it.
type botAttachment struct{ Name, MediaType string }

// readBotAttachments is the names and media types of the account's attachments ids, by id.
func readBotAttachments(ctx context.Context, v viewer, ids []string) (map[string]botAttachment, error) {
	out := map[string]botAttachment{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := v.pool.Query(ctx, `SELECT id::text, name, media_type FROM attachments WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var a botAttachment
		if err := rows.Scan(&id, &a.Name, &a.MediaType); err != nil {
			return nil, err
		}
		out[id] = a
	}
	return out, rows.Err()
}

// botMessageHTML is a message's body rendered (localMarkdown), with each [attachment:<id>]
// reference shown as the file it names: the app puts an image's preview there and lets a file be
// downloaded, reading its bytes through /api/sql.
func botMessageHTML(body string, files map[string]botAttachment) string {
	return tagOrAttachment.ReplaceAllStringFunc(string(localMarkdown(body)), func(ref string) string {
		m := attachment.Reference.FindStringSubmatch(ref)
		if strings.HasPrefix(ref, "<") || m == nil {
			return ref // a tag: a reference in a link's address stays as it is
		}
		id := m[1]
		a, ok := files[id]
		if !ok {
			return `<span class="bot-attachment missing" title="This file is not available">file unavailable</span>`
		}
		name := cmp.Or(attachment.SafeDisplayName(a.Name), "file")
		return `<span class="bot-attachment" data-attachment-id="` + id + `" data-media-type="` + html.EscapeString(a.MediaType) +
			`" data-name="` + html.EscapeString(name) + `">` + html.EscapeString(name) + `</span>`
	})
}

// botReplyHTML is what a bot says to its owner, rendered. Its details (bot.SplitDetails) are one block at the
// end that starts with the line "Details": the app folds that block, and one that does not know it shows it
// all. Raw HTML is escaped, so no message has such a block of its own making.
func botReplyHTML(body string, render func(string) string) string {
	view, details := bot.SplitDetails(body)
	if details == "" {
		return render(body)
	}
	return render(view) + "<div data-details><p>Details</p>\n" + render(details) + "</div>"
}

// readBotTurns is the thread's newest turns, newest first, but for reflections.
func readBotTurns(ctx context.Context, v viewer, thread string, limit int) ([]botStreamTurn, error) {
	rows, err := v.pool.Query(ctx, `SELECT t.id::text, t.kind, t.status, t.outcome, t.error, t.summary, coalesce(r.name, ''), t.host, t.agent_id,
			t.created_at, t.started_at, t.finished_at, t.status = 'failed' AND NOT t.start_failed,
			t.status = 'failed' AND NOT t.start_failed AND t.kind = 'message' AND NOT t.replied
				AND NOT EXISTS (SELECT 1 FROM bot_turns x WHERE x.retry_of_turn_id = t.id),
			ARRAY(SELECT m.id FROM (SELECT id, role, turn_id FROM bot_messages WHERE thread_id = $1 ORDER BY id DESC LIMIT 200) m
				WHERE m.turn_id = t.id AND m.role = 'user' ORDER BY m.id)
		FROM bot_turns t LEFT JOIN bot_routines r ON r.id = t.routine_id
		WHERE t.thread_id = $1 AND t.kind <> 'reflect' ORDER BY t.created_at DESC, t.id LIMIT $2`, thread, limit)
	if err != nil {
		return nil, err
	}
	turns, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (botStreamTurn, error) {
		var t botStreamTurn
		var ran bool
		if err := r.Scan(&t.ID, &t.Kind, &t.Status, &t.Outcome, &t.Error, &t.Summary, &t.RoutineName, &t.Host, &t.AgentID, &t.CreatedAt, &t.StartedAt, &t.FinishedAt, &ran, &t.CanRetry, &t.MessageIDs); err != nil {
			return t, err
		}
		t.CreatedAt = t.CreatedAt.UTC()
		if ran {
			t.Failure = botFailure(t.Error)
		}
		if t.StartedAt != nil {
			at := t.StartedAt.UTC()
			t.StartedAt = &at
		}
		if t.FinishedAt != nil {
			at := t.FinishedAt.UTC()
			t.FinishedAt = &at
		}
		if t.Host != "" && t.AgentID != "" {
			t.AgentURL = "/hosts/" + t.Host + "/agents/" + t.AgentID
		}
		return t, nil
	})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(turns))
	for _, t := range turns {
		ids = append(ids, t.ID)
	}
	work, err := readBotWork(ctx, v, ids)
	if err != nil {
		return nil, err
	}
	for i := range turns {
		turns[i].Work = work[turns[i].ID]
	}
	return turns, nil
}

// botPageStream is GET /api/bots/{id}/stream (?thread=): Server-Sent Events that keep a bot's
// chat live, read through the signed-in account's read-only role. {id} is the bot's id or slug;
// the thread is its default one unless ?thread= names another of its threads. It sends:
//
//   - bot: what the bot does in the thread (botStreamState), first and whenever it changes;
//   - starts: the thread's turns that could not start, being retried or given up on
//     (botStreamStarts), first and whenever they change;
//   - turns: its newest turns (botStreamTurns), first and whenever they change;
//   - stops: its turns that the owner stopped (botStreamStops), first and whenever they change;
//   - history: where the thread's messages begin and end, and its unread ones begin
//     (botStreamHistory), before the messages and whenever it changes;
//   - message: each of the thread's messages (botStreamMessage), oldest first: its newest
//     botStreamTail, or those after ?after_event_id= or Last-Event-ID;
//   - kept, before them, for a page that shows a copy it saved and says which messages are in it
//     (?have=, parseHave): those of the newest that are still what it has, which are not sent again
//     (botStreamKept). So what it then shows is as whole and as new as if it had none, and arrives sooner;
//   - edited, removed: a message sent before that the owner changed (botStreamMessage) or removed
//     (botStreamRemoved) while it waited; to a stream that resumes, also those of while it was away;
//   - activity: the running turn's live reply and what its agent is doing, in plain words
//     (botStreamActivity), whenever they change, and an empty one when the turn ends. The agent's
//     transcript, prompt and commands included, is on its own page (agentUrl), never here;
//   - cards: a message's MCP App cards captured after it was sent (botStreamMessageCards); with
//     ?cards=all, also those of recent messages it does not resend, for a page that was away;
//   - ready, once the above have been sent; then the same events as things change.
//
// Every event that moves the stream on carries an id; a client that reconnects with it as
// Last-Event-ID is sent only what came after.
//
// ?before_event_id=<message id> is the way back instead: history, then the botStreamPage messages
// before that one (with ?after_event_id=, all those after it, at most botStreamCatchUp), then ready,
// and the stream ends. ?around_event_id=<message id> answers the same way with that message and up to
// botStreamAround on each side of it, and ?newer_than=<message id> with the botStreamPage messages
// after that one.
//
// ?work=<turn id> answers with work: the lines of all that one of the thread's turns did (botStreamDid),
// then ready, and the stream ends.
func (a *app) botPageStream(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cursor, err := parseStreamCursor(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		ctx := r.Context()
		ref, found, err := resolveBotThread(ctx, v, r.PathValue("id"), r.URL.Query().Get("thread"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !found {
			http.NotFound(w, r)
			return
		}
		if raw := r.URL.Query().Get("before_event_id"); raw != "" {
			before, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || before <= 0 {
				http.Error(w, "before_event_id must be a positive integer", http.StatusBadRequest)
				return
			}
			a.botOlderMessages(w, r, flusher, v, ref, cursor.eventID, before)
			return
		}
		if raw := r.URL.Query().Get("around_event_id"); raw != "" {
			around, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || around <= 0 {
				http.Error(w, "around_event_id must be a positive integer", http.StatusBadRequest)
				return
			}
			a.botAroundMessages(w, r, flusher, v, ref, around)
			return
		}
		if raw := r.URL.Query().Get("newer_than"); raw != "" {
			after, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || after <= 0 {
				http.Error(w, "newer_than must be a positive integer", http.StatusBadRequest)
				return
			}
			a.botNewerMessages(w, r, flusher, v, ref, after)
			return
		}
		if turn := r.URL.Query().Get("work"); turn != "" {
			a.botTurnWork(w, r, flusher, v, ref, turn)
			return
		}
		// Subscribe before the first reads, so no change between a read and the wait is missed.
		botWake, stopBot := a.changes.Subscribe(fleet.BotTopic(ref.ID))
		defer stopBot()

		// The page waits for the whole burst through ready. Compress large bursts
		// on the wire. The same writer flushes ready and each live event below.
		if cw, ok := w.(*compressWriter); ok {
			cw.stream = true
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		s := &botPageStreamer{a: a, v: v, r: r, w: w, flusher: flusher, ctx: ctx, ref: ref, cursor: cursor, wake: make(chan struct{}, 1), cardKeys: map[int64]string{}, mended: map[int64]bool{},
			allCards: r.URL.Query().Get("cards") == "all", have: r.URL.Query().Get("have")}
		defer s.unfollow()
		s.burst = true
		if err := s.refresh(true); err != nil {
			s.fail(err)
			return
		}
		s.burst = false
		if err := s.send("ready", "", s.state); err != nil {
			return
		}
		interval := a.sseKeepalive
		if interval <= 0 {
			interval = defaultSSEInterval
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// a missed wake costs at most an interval
				if err := s.refresh(false); err != nil {
					s.fail(err)
					return
				}
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				flusher.Flush()
			case <-botWake:
				if err := s.refresh(false); err != nil {
					s.fail(err)
					return
				}
			case <-s.agentsWake():
				if err := s.sendState(); err != nil {
					s.fail(err)
					return
				}
			case <-s.wake:
				if err := s.sendActivity(); err != nil {
					s.fail(err)
					return
				}
			}
		}
	}
}

// botOlderMessages answers botPageStream's ?before_event_id=.
func (a *app) botOlderMessages(w http.ResponseWriter, r *http.Request, flusher http.Flusher, v viewer, ref botRef, after, before int64) {
	limit := botStreamPage
	if after > 0 {
		limit = botStreamCatchUp
	}
	msgs, err := a.readBotMessages(r.Context(), r, v, ref.Thread, after, before, limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	a.writeBotMessagePage(w, r, flusher, v, ref, msgs)
}

// botAroundMessages answers botPageStream's ?around_event_id=<id>: up to botStreamAround messages
// before id, id itself, and up to botStreamAround messages after id, oldest first.
func (a *app) botAroundMessages(w http.ResponseWriter, r *http.Request, flusher http.Flusher, v viewer, ref botRef, around int64) {
	before, err := a.readBotMessagesOrdered(r.Context(), r, v, ref.Thread, 0, around, botStreamAround, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	from, err := a.readBotMessagesOrdered(r.Context(), r, v, ref.Thread, around-1, 0, botStreamAround+1, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	a.writeBotMessagePage(w, r, flusher, v, ref, append(before, from...))
}

// botNewerMessages answers botPageStream's ?newer_than=<id>: the oldest botStreamPage messages
// after id, oldest first.
func (a *app) botNewerMessages(w http.ResponseWriter, r *http.Request, flusher http.Flusher, v viewer, ref botRef, after int64) {
	msgs, err := a.readBotMessagesOrdered(r.Context(), r, v, ref.Thread, after, 0, botStreamPage, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	a.writeBotMessagePage(w, r, flusher, v, ref, msgs)
}

// botTurnWork answers botPageStream's ?work=.
func (a *app) botTurnWork(w http.ResponseWriter, r *http.Request, flusher http.Flusher, v viewer, ref botRef, turn string) {
	if !botIDRe.MatchString(turn) {
		http.Error(w, "work must be a turn's id", http.StatusBadRequest)
		return
	}
	did, ok, err := readBotDid(r.Context(), v, ref, turn)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if writeSSE(w, flusher, "work", "", did) != nil {
		return
	}
	_ = writeSSE(w, flusher, "ready", "", botStreamBeat{At: a.cfg.Now().UnixMilli()})
}

func (a *app) writeBotMessagePage(w http.ResponseWriter, r *http.Request, flusher http.Flusher, v viewer, ref botRef, msgs []botStreamMessage) {
	hist, err := readBotHistory(r.Context(), v, ref)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if writeSSE(w, flusher, "history", "", hist) != nil {
		return
	}
	for _, m := range msgs {
		if writeSSE(w, flusher, "message", "", m) != nil {
			return
		}
	}
	_ = writeSSE(w, flusher, "ready", "", botStreamBeat{At: a.cfg.Now().UnixMilli()}) // the client sees a cut answer by its absence
}

// botPageStreamer is one open bot stream: what it has sent, and the running agent it follows.
type botPageStreamer struct {
	a       *app
	v       viewer
	r       *http.Request
	w       http.ResponseWriter
	flusher http.Flusher
	ctx     context.Context
	ref     botRef
	cursor  *streamCursor // eventID: the last message sent

	state    botStreamState
	sent     bool // state was sent
	turns    []botStreamTurn
	history  botStreamHistory
	starts   string           // the starts last sent, as JSON
	stops    []botStreamStop  // the stops last sent
	changed  int64            // the last change to a message that it knows of (sendChanges)
	cardKeys map[int64]string // messageID -> fingerprint of card IDs already sent
	mended   map[int64]bool   // the messages put right after they were posted that were sent as they are now
	allCards bool             // ?cards=all: the first refresh sends the recent cards too
	have     string           // ?have=: what the page kept, for the first refresh of a stream from the start
	burst    bool             // the first refresh: what it sends goes out together, at its end

	// the running turn's agent it follows: its host's agents topic, and its transcript
	host, agent string
	turn        string
	floor       int
	toBots      bool               // that turn answers other bots
	activity    *botStreamActivity // the last activity sent; nil: none (or an empty one)
	agents      <-chan struct{}
	stopFollow  func()
	mu          sync.Mutex
	wake        chan struct{}
}

func (s *botPageStreamer) send(event, id string, payload any) error {
	flusher := s.flusher
	if s.burst {
		flusher = noFlush{}
	}
	return writeSSE(s.w, flusher, event, id, payload)
}

// noFlush leaves what was written to go out with what follows it.
type noFlush struct{}

func (noFlush) Flush() {}

func (s *botPageStreamer) fail(err error) {
	if !errors.Is(err, context.Canceled) {
		log.Printf("bot stream %s: %v", s.ref.ID, err)
	}
}

func (s *botPageStreamer) agentsWake() <-chan struct{} { return s.agents }

// refresh sends what changed: the bot's state, its thread's starts and turns, its new messages, and the
// running agent's transcript (following a new one). first sends the state and turns regardless.
func (s *botPageStreamer) refresh(first bool) error {
	if err := s.sendState(); err != nil {
		return err
	}
	// before the turns: a chat says of a failed turn that it failed, unless it knows it could not start
	starts, err := readBotStarts(s.ctx, s.v, s.ref.Thread)
	if err != nil {
		return err
	}
	b, err := json.Marshal(starts)
	if err != nil {
		return err
	}
	if first || string(b) != s.starts {
		s.starts = string(b)
		if err := s.send("starts", "", botStreamStarts{Starts: starts}); err != nil {
			return err
		}
	}
	stops, err := readBotStops(s)
	if err != nil {
		return err
	}
	if first || !slices.Equal(stops, s.stops) {
		s.stops = stops
		if err := s.send("stops", "", botStreamStops{Stops: stops}); err != nil {
			return err
		}
	}
	if err := s.sendChanges(first); err != nil {
		return err
	}
	turns, err := readBotTurns(s.ctx, s.v, s.ref.Thread, 10)
	if err != nil {
		return err
	}
	if first || !slices.EqualFunc(turns, s.turns, sameBotTurn) {
		s.turns = turns
		if err := s.send("turns", "", botStreamTurns{Turns: turns}); err != nil {
			return err
		}
	}
	limit := botStreamTail
	if s.cursor.eventID > 0 {
		limit = botStreamCatchUp
	}
	msgs, err := s.a.readBotMessages(s.ctx, s.r, s.v, s.ref.Thread, s.cursor.eventID, 0, limit)
	if err != nil {
		return err
	}
	// after the messages were read, so an unread one among them is known, but sent before them
	hist, err := readBotHistory(s.ctx, s.v, s.ref)
	if err != nil {
		return err
	}
	if first || hist != s.history {
		s.history = hist
		if err := s.send("history", "", hist); err != nil {
			return err
		}
	}
	if err := s.sendMended(); err != nil {
		return err
	}
	for i := range msgs {
		if msgs[i], err = msgs[i].withRev(); err != nil {
			return err
		}
	}
	kept := map[int64]string{}
	if first && s.have != "" && limit == botStreamTail {
		have, ids := parseHave(s.have), []int64{}
		for _, m := range msgs {
			if have[m.ID] == m.Rev {
				kept[m.ID] = m.Rev
				ids = append(ids, m.ID)
			}
		}
		if err := s.send("kept", "", botStreamKept{IDs: ids}); err != nil {
			return err
		}
	}
	for _, m := range msgs {
		s.cursor.eventID = m.ID
		s.cardKeys[m.ID] = cardFingerprint(m.Cards)
		if m.Role == "bot" && m.ClientMessageID != "" {
			s.mended[m.ID] = true
		}
		if kept[m.ID] != "" {
			continue
		}
		if err := s.send("message", s.cursor.encode(), m); err != nil {
			return err
		}
	}
	// A fresh tail already carries the cards (including in the revision of
	// each kept message). The subscription predates that read, so a late
	// capture wakes the next refresh. Resumes can also need older cards.
	if !first || limit != botStreamTail || s.allCards {
		if err := s.refreshCards(first); err != nil {
			return err
		}
	}
	if err := s.follow(); err != nil {
		return err
	}
	return s.sendActivity()
}

func cardFingerprint(cards []botStreamCard) string {
	if len(cards) == 0 {
		return ""
	}
	var b strings.Builder
	for _, c := range cards {
		b.WriteString(c.ID)
		b.WriteByte(':')
		b.WriteString(c.ResourceURI)
		// The path distinguishes a single request from a group. Only the
		// group's version changes with its members. Ignore token rotation.
		if address := c.Meta["intelligence/review"]["embedURL"]; address != "" {
			if u, err := url.Parse(address); err == nil {
				b.WriteByte(':')
				b.WriteString(u.Path)
				b.WriteByte(':')
				b.WriteString(u.Query().Get("version"))
			}
		}
		b.WriteByte(';')
	}
	return b.String()
}

// sendMended sends again the thread's newest messages that the client has and that were put right since (an answer
// posted cut off: a bot's message has a client_message_id only then). It moves no cursor.
func (s *botPageStreamer) sendMended() error {
	if s.cursor.eventID == 0 {
		return nil
	}
	rows, err := s.v.pool.Query(s.ctx, `SELECT id FROM (SELECT id, role, client_message_id FROM bot_messages WHERE thread_id = $1 AND id <= $2 ORDER BY id DESC LIMIT 20) m
		WHERE role = 'bot' AND client_message_id IS NOT NULL ORDER BY id`, s.ref.Thread, s.cursor.eventID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if s.mended[id] {
			continue
		}
		msgs, err := s.a.readBotMessages(s.ctx, s.r, s.v, s.ref.Thread, id-1, id+1, 1)
		if err != nil {
			return err
		}
		for _, m := range msgs {
			if m, err = m.withRev(); err != nil {
				return err
			}
			s.cardKeys[m.ID] = cardFingerprint(m.Cards)
			if err := s.send("message", "", m); err != nil {
				return err
			}
		}
		s.mended[id] = true
	}
	return nil
}

// refreshCards checks recent messages in this thread for MCP App invocations captured after the
// message was streamed (for example when trailing transcript entries settle at turn end).
func (s *botPageStreamer) refreshCards(first bool) error {
	rows, err := s.v.pool.Query(s.ctx, `SELECT DISTINCT message_id FROM bot_mcp_app_invocations
		WHERE thread_id = $1 AND message_id IS NOT NULL AND message_id <= $2
		ORDER BY message_id DESC LIMIT 20`, s.ref.Thread, s.cursor.eventID)
	if err != nil {
		return err
	}
	msgIDs, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(msgIDs) == 0 {
		return err
	}
	cardsByMsg, failed, err := s.a.hydrateBotMessageCards(s.ctx, s.r, s.v, msgIDs)
	if err != nil {
		return err
	}
	for _, id := range msgIDs {
		if err := failed[id]; err != nil {
			log.Printf("bot stream: cards of message %d: %v", id, err)
			continue // the cards sent before stay, and the next refresh reads again
		}
		cards := cardsByMsg[id]
		fp := cardFingerprint(cards)
		if s.cardKeys[id] == fp {
			continue
		}
		s.cardKeys[id] = fp
		if first && !s.allCards {
			continue // initial load already rendered these cards on the page
		}
		if cards == nil {
			cards = []botStreamCard{}
		}
		if err := s.send("cards", "", botStreamMessageCards{MessageID: id, Cards: cards}); err != nil {
			return err
		}
	}
	return nil
}

func sameBotTurn(a, b botStreamTurn) bool {
	return a.ID == b.ID && a.Status == b.Status && a.Outcome == b.Outcome && a.Error == b.Error && a.AgentID == b.AgentID &&
		a.Summary == b.Summary && (a.FinishedAt == nil) == (b.FinishedAt == nil) && (a.StartedAt == nil) == (b.StartedAt == nil) &&
		a.CanRetry == b.CanRetry && slices.Equal(a.MessageIDs, b.MessageIDs) && reflect.DeepEqual(a.Work, b.Work)
}

func sameBotStreamState(a, b botStreamState) bool {
	if a.BotID != b.BotID || a.Slug != b.Slug || a.ThreadID != b.ThreadID || a.Status != b.Status ||
		a.Label != b.Label || a.QueuedTurns != b.QueuedTurns || a.ActiveTurnID != b.ActiveTurnID ||
		a.ActiveTurnStatus != b.ActiveTurnStatus || a.Host != b.Host || a.AgentID != b.AgentID ||
		a.AgentStatus != b.AgentStatus || a.AgentURL != b.AgentURL || a.OpenGoals != b.OpenGoals || a.NotNow != b.NotNow || a.HeardTo != b.HeardTo ||
		!slices.Equal(a.WorkingThreads, b.WorkingThreads) || a.OwnerMain != b.OwnerMain || !reflect.DeepEqual(a.Background, b.Background) || !reflect.DeepEqual(a.Posts, b.Posts) {
		return false
	}
	return slices.Equal(a.Goals, b.Goals) // activeGoal is one of them, by the thread
}

// sendState sends the bot's state when it changed (or was never sent).
func (s *botPageStreamer) sendState() error {
	st, err := readBotStreamState(s.ctx, s.v, s.ref)
	if err != nil {
		return err
	}
	if s.sent && sameBotStreamState(st, s.state) {
		return nil
	}
	s.state, s.sent = st, true
	return s.send("bot", "", st)
}

// follow follows the running turn's agent (its host's agents and its transcript), and stops
// following one that no longer runs a turn.
func (s *botPageStreamer) follow() error {
	host, agent, turn := s.state.Host, s.state.AgentID, s.state.ActiveTurnID
	if host == s.host && agent == s.agent && turn == s.turn {
		return nil
	}
	s.unfollow()
	s.host, s.agent, s.turn = host, agent, turn
	if host == "" || agent == "" {
		return s.clearActivity()
	}
	var seq int
	if err := s.v.pool.QueryRow(s.ctx, `SELECT transcript_seq, kind = 'message' AND NOT from_owner FROM bot_turns WHERE id = $1`, s.state.ActiveTurnID).Scan(&seq, &s.toBots); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	s.floor = max(seq+1, 0)
	agentsCh, stopAgents := s.a.changes.Subscribe(fleet.AgentsTopic(host))
	trCh, stopTr := s.a.changes.Subscribe(fleet.TranscriptTopic(host, agent))
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-s.ctx.Done():
				return
			case <-trCh:
				select {
				case s.wake <- struct{}{}:
				default:
				}
			}
		}
	}()
	s.agents = agentsCh
	s.mu.Lock()
	s.stopFollow = func() { close(done); stopTr(); stopAgents() }
	s.mu.Unlock()
	return nil
}

func (s *botPageStreamer) unfollow() {
	s.mu.Lock()
	stop := s.stopFollow
	s.stopFollow = nil
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	s.agents = nil
}

// clearActivity sends an empty activity once the turn whose activity was sent is over.
func (s *botPageStreamer) clearActivity() error {
	if s.activity == nil {
		return nil
	}
	s.activity = nil
	return s.send("activity", "", botStreamActivity{Steps: []botStreamStep{}})
}

// sendActivity sends the followed agent's activity when it changed.
func (s *botPageStreamer) sendActivity() error {
	if s.agent == "" {
		return nil
	}
	act, err := readBotActivity(s.ctx, s.v, s.host, s.agent, s.floor, s.turn, s.toBots)
	if err != nil {
		return err
	}
	if act.Text == "" && len(act.Steps) == 0 {
		return s.clearActivity()
	}
	if s.activity != nil && s.activity.TurnID == act.TurnID && s.activity.Text == act.Text && s.activity.Doing == act.Doing && s.activity.Earlier == act.Earlier && slices.Equal(s.activity.Steps, act.Steps) {
		return nil
	}
	s.activity = &act
	return s.send("activity", "", act)
}
