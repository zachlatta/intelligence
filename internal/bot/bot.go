// Package bot is Bots: persistent, specialized AI teammates an account owns (README, Bots).
//
// Each bot has its identity, role, explicit foreground and background models, runtime, optional
// repository and notification policy (bots); its own files, kept in Postgres
// and siloed per bot, with an append-only revision history (bot_files, bot_file_revisions); chat
// threads and messages (bot_threads, bot_messages); serialized execution turns (bot_turns); and
// routines that fire on a cadence (bot_routines, bot_routine_firings).
//
// Everything here writes as the server's owner role, always filtered by account; reads for pages
// and clients are SQL. Every change announces the bot's topics (fleet.BotTopic, fleet.BotsTopic)
// in its own transaction, so a live stream or the execution engine wakes after it commits.
package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Runtimes, statuses, templates, origin classes and notify policies, as the schema checks them.
const (
	RuntimePaseo     = "paseo"
	RuntimeContainer = "container"

	StatusActive   = "active"
	StatusPaused   = "paused"
	StatusArchived = "archived"

	TemplateBlank        = "blank"
	TemplateChiefOfStaff = "chief-of-staff"
	TemplateMonitor      = "monitor"

	OriginOwner             = "owner"
	OriginBot               = "bot"
	OriginRoutine           = "routine"
	OriginExternalUntrusted = "external_untrusted"
	OriginSystem            = "system"
	OriginReflect           = "reflect" // a file a reflection wrote; never a message's

	NotifyAll        = "all"
	NotifyImportant  = "important"
	NotifyUrgentOnly = "urgent_only"
	NotifyNone       = "none"
)

// Templates are the starter presets a bot can be made from.
var Templates = []string{TemplateBlank, TemplateChiefOfStaff, TemplateMonitor}

const (
	maxNameRunes      = 200
	maxEmojiRunes     = 16
	maxRoleRunes      = 2000
	maxTitleRunes     = 200
	maxMessageBytes   = 256 << 10
	maxInitialFiles   = 32
	maxModelFieldLen  = 200
	maxRepoLen        = 1000
	maxHostLen        = 200
	notifyLimitPerRun = 1
)

var (
	slugRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	uuidRe     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	providerRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	clockRe    = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
)

// Error is a refusal with the HTTP status it answers.
type Error struct {
	Status int
	Msg    string
	Reason audit.Words // Msg without what whoever asked wrote (audit.Reason)
	noHost bool        // it is an ErrNoHost that says why (host_choice.go)
}

func (e *Error) Error() string { return e.Msg }

// AuditReason is why, as audit keeps it.
func (e *Error) AuditReason() audit.Words { return e.Reason }

// Refuse is a refusal that answers status and says what format and a do.
func Refuse(status int, format string, a ...any) *Error {
	return &Error{Status: status, Msg: fmt.Sprintf(format, a...), Reason: audit.Reason(format, a...)}
}

// ErrNotFound: no such bot, thread, file, routine or turn in the account (or, for a host, none
// it may act for). Another account's is never told apart from none.
var ErrNotFound = &Error{Status: 404, Msg: "not found"}

// ErrTokenInvalid: the agent approval token is unknown, revoked, expired or never claimed.
var ErrTokenInvalid = &Error{Status: 401, Msg: "bad, expired or revoked agent approval token"}

func bad(format string, a ...any) error       { return Refuse(400, format, a...) }
func forbidden(format string, a ...any) error { return Refuse(403, format, a...) }
func conflict(format string, a ...any) error  { return Refuse(409, format, a...) }

// Status is the HTTP status err answers: its own for an *Error, else 500.
func Status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	var hb *AlertHeldBackError
	if errors.As(err, &hb) {
		return 409
	}
	return 500
}

// Pusher sends a Web Push notification to every device of an account (webpush.Store).
type Pusher interface {
	SendAccount(ctx context.Context, accountID int64, msg webpush.Message) (sent, expired int, err error)
}

// Store writes as the owner role, so every method filters by the account it is given.
type Store struct {
	DB   *pgxpool.Pool
	Now  func() time.Time
	Push Pusher // nil: notices are recorded but not pushed
	// Gate, when set (NewEngine), queues a routine's gate command before a scheduled slot wakes an
	// agent; nil fires gated routines straight away.
	Gate GateFunc
	// ReplyWords is the most words of a reply the owner is to see at once: a longer one is sent back to the
	// bot once (tooLongTx). 0: none is.
	ReplyWords int
	// CheckAsks holds every structured question to the owner to a check that its turn made (gateAskTx). Off, none
	// is sent back, refused or closed for it; checks can still be made.
	CheckAsks bool
	// Schedules reads what a schedule_update that a bot is about to file would change.
	Schedules workflow.ScheduleProposalHandler
}

// ScheduleProposalHandler is Schedules, for the check of what a bot files (workflow.ReadFiling).
func (s *Store) ScheduleProposalHandler() workflow.ScheduleProposalHandler { return s.Schedules }

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Actor is who makes a change: the account in a browser, an agent through an agent approval
// token, a turn on its host, or the server itself.
type Actor struct {
	Name    string // account:<username>, agent-token:<id>, turn:<id>, scheduler
	Origin  string // the provenance its content gets (origin_class)
	TokenID string // the agent approval token, for an agent
	AgentID string // the agent's PASEO_AGENT_ID, when it sent one
	TurnID  string // the turn, for a bot's own writes

	// Where an agent with a token says it sends from (askingTurnTx): the host whose key came with the token
	// ("": none), and the turn it says it runs there.
	Host, SendingTurn string
}

// Owner's content is the account's own words (origin owner).
func Owner(username string) Actor {
	return Actor{Name: ownerActorPrefix + username, Origin: OriginOwner}
}

// ownerActorPrefix begins the name of the owner's actor, and so the author of each message they wrote.
const ownerActorPrefix = "account:"

// Token is an agent acting through an agent approval token on the owner's behalf: what it writes
// is never the owner's own words, so it is external_untrusted.
func Token(tokenID, agentID string) Actor {
	return Actor{Name: "agent-token:" + tokenID, Origin: OriginExternalUntrusted, TokenID: tokenID, AgentID: agentID}
}

// Bot is a live bots row with its default thread; DefaultThreadID is where messages without a thread go.
type Bot struct {
	ID      string `json:"id"`
	Account int64  `json:"-"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Emoji   string `json:"emoji"`
	// AvatarShape and AvatarColor are its character as chosen, "" for what comes from its slug (Look).
	AvatarShape string `json:"avatarShape"`
	AvatarColor string `json:"avatarColor"`
	Role        string `json:"role"`
	Primary     bool   `json:"primary"`
	Template    string `json:"template"`
	Status      string `json:"status"`
	Provider    string `json:"provider"`
	Model       string `json:"model"`
	Thinking    string `json:"thinking"`
	BGProvider  string `json:"bgProvider"`
	BGModel     string `json:"bgModel"`
	BGThinking  string `json:"bgThinking"`
	// ModelGroupID is the model group (model_groups) its foreground turns take their model from,
	// chosen as a session starts and kept while it can run; "" for the fixed Provider/Model, which is
	// otherwise the fallback.
	ModelGroupID string `json:"modelGroupId"`
	ModelGroup   string `json:"modelGroup"` // the group's name
	// BGModelGroupID is ModelGroupID for background (routine) turns.
	BGModelGroupID string `json:"bgModelGroupId"`
	BGModelGroup   string `json:"bgModelGroup"`
	// PreferModel, with both a model group and a fixed Provider/Model, runs the fixed one whenever it
	// can and the group only as its backup; false asks the group first. BGPreferModel is the same for
	// background turns.
	PreferModel   bool   `json:"preferModel"`
	BGPreferModel bool   `json:"bgPreferModel"`
	Runtime       string `json:"runtime"`
	Host          string `json:"host"`
	Repo          string `json:"repo"`
	RepoURL       string `json:"repoUrl"`
	NotifyPolicy  string `json:"notifyPolicy"`
	// MaxGoals is how many of its goals run at once (bots.max_goals); 0 for DefaultMaxGoals.
	MaxGoals int `json:"maxGoals"`
	// MaxTurns is how many of its turns run at once, one place always chat's; 0 for
	// DefaultMaxTurns. 1 is one turn at a time, each in the bot's main folder.
	MaxTurns int `json:"maxTurns"`
	// TurnLimitMinutes is how long one of its chat, routine or topic turns may run before it is stopped;
	// 0 for the default (time_limit.go).
	TurnLimitMinutes int `json:"turnLimitMinutes"`
	// OwnerMain: its main chat is only the owner and the bot (sides.go). BackgroundThreadID is where the
	// rest goes: "" until it was first turned on, and an ordinary thread while it is off.
	OwnerMain             bool   `json:"ownerMain"`
	AllowEmergencyNotices bool   `json:"allowEmergencyNotices"`
	BackgroundThreadID    string `json:"backgroundThreadId,omitempty"`
	// CommsWakesEnabled lets topics wake it and it use Channels (comms.go): on for a new bot. Off leaves
	// its prompt as it was before Channels.
	CommsWakesEnabled bool `json:"commsWakesEnabled"`
	// KeepHost: its turns are not moved to a host with more room (host_choice.go). Host, when set, says where they run in any case.
	KeepHost bool `json:"keepHost"`
	// ReflectEnabled: it reflects by itself (reflect.go), at most once in ReflectEveryHours. LastReflectedAt is
	// when its last reflection that succeeded began.
	ReflectEnabled        bool            `json:"reflectEnabled"`
	ReflectEveryHours     int             `json:"reflectEveryHours"`
	LastReflectedAt       *time.Time      `json:"lastReflectedAt,omitempty" tstype:"string"`
	QuietHours            json.RawMessage `json:"quietHours"`
	CreatedBy             string          `json:"createdBy"`
	CreatedByAgentTokenID *string         `json:"createdByAgentTokenId,omitempty"`
	CreatedAt             time.Time       `json:"createdAt" tstype:"string"`
	UpdatedAt             time.Time       `json:"updatedAt" tstype:"string"`
	DefaultThreadID       string          `json:"defaultThreadId"`
}

const botColumns = `b.id::text, b.account_id, b.slug, b.name, b.role, b.is_primary, b.template, b.status, b.provider, b.model,
	b.thinking, b.bg_provider, b.bg_model, b.bg_thinking, b.runtime, b.host, b.repo, b.repo_url,
	b.notify_policy, b.quiet_hours, b.created_by, b.created_by_agent_token_id::text, b.created_at, b.updated_at,
	coalesce((SELECT th.id::text FROM bot_threads th WHERE th.bot_id = b.id AND th.is_default), ''), b.emoji,
	coalesce(b.model_group_id::text, ''), coalesce((SELECT g.name FROM model_groups g WHERE g.id = b.model_group_id), ''),
	coalesce(b.bg_model_group_id::text, ''), coalesce((SELECT g.name FROM model_groups g WHERE g.id = b.bg_model_group_id), ''),
	coalesce(b.max_turns, 0), b.prefer_model, b.bg_prefer_model, b.owner_main,
	coalesce((SELECT th.id::text FROM bot_threads th WHERE th.bot_id = b.id AND th.is_background), ''), b.comms_wakes_enabled, b.allow_emergency_notices,
	b.reflect_enabled, b.reflect_every_hours, b.last_reflected_at, b.avatar_shape, b.avatar_color, b.keep_host, coalesce(b.turn_limit_minutes, 0), coalesce(b.max_goals, 0)`

func scanBot(row pgx.Row) (Bot, error) {
	var b Bot
	var quiet []byte
	err := row.Scan(&b.ID, &b.Account, &b.Slug, &b.Name, &b.Role, &b.Primary, &b.Template, &b.Status, &b.Provider, &b.Model,
		&b.Thinking, &b.BGProvider, &b.BGModel, &b.BGThinking, &b.Runtime, &b.Host, &b.Repo, &b.RepoURL,
		&b.NotifyPolicy, &quiet, &b.CreatedBy, &b.CreatedByAgentTokenID, &b.CreatedAt, &b.UpdatedAt, &b.DefaultThreadID, &b.Emoji,
		&b.ModelGroupID, &b.ModelGroup, &b.BGModelGroupID, &b.BGModelGroup, &b.MaxTurns, &b.PreferModel, &b.BGPreferModel, &b.OwnerMain, &b.BackgroundThreadID, &b.CommsWakesEnabled, &b.AllowEmergencyNotices,
		&b.ReflectEnabled, &b.ReflectEveryHours, &b.LastReflectedAt, &b.AvatarShape, &b.AvatarColor, &b.KeepHost, &b.TurnLimitMinutes, &b.MaxGoals)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrNotFound
	}
	if err != nil {
		return b, err
	}
	b.QuietHours = quiet
	return b, nil
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// loadBot is the account's live bot ref names: its id or its slug. lock takes its row lock.
func loadBot(ctx context.Context, q querier, account int64, ref string, lock bool) (Bot, error) {
	ref = strings.TrimSpace(ref)
	var cond string
	switch {
	case uuidRe.MatchString(ref):
		cond = "b.id = $2::uuid"
		ref = strings.ToLower(ref)
	case slugRe.MatchString(ref):
		cond = "b.slug = $2"
	default:
		return Bot{}, ErrNotFound
	}
	sql := `SELECT ` + botColumns + ` FROM bots b WHERE b.account_id = $1 AND b.deleted_at IS NULL AND ` + cond
	if lock {
		sql += ` FOR NO KEY UPDATE OF b`
	}
	return scanBot(q.QueryRow(ctx, sql, account, ref))
}

// loadBotShared is loadBot under the share of its row that a record naming the bot takes too: it is not archived or
// saved until tx ends, while other work of the bot's goes on.
func loadBotShared(ctx context.Context, tx pgx.Tx, account int64, ref string) (Bot, error) {
	b, err := loadBot(ctx, tx, account, ref, false)
	if err != nil {
		return b, err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM bots WHERE id = $1 FOR KEY SHARE`, b.ID); err != nil {
		return b, err
	}
	return loadBot(ctx, tx, account, b.ID, false) // as it is now that nothing changes it
}

// Get is the account's live bot ref names (its id or slug), or ErrNotFound.
func (s *Store) Get(ctx context.Context, account int64, ref string) (Bot, error) {
	return loadBot(ctx, s.DB, account, ref, false)
}

// publish announces bot's change on its topics, in tx: the wake comes after the change commits.
func publish(ctx context.Context, tx pgx.Tx, account int64, botID string) error {
	if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.BotTopic(botID)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, fleet.NotifySQL, fleet.BotsTopic(account))
	return err
}

// PublishEvent announces that bot botID of account changed, so its live streams and the
// execution engine wake at once (fleet.BotTopic, fleet.BotsTopic). Run it in the transaction
// that makes the change.
func PublishEvent(ctx context.Context, tx pgx.Tx, account int64, botID string) error {
	return publish(ctx, tx, account, botID)
}

// Spec is a new bot (POST /api/bots).
type Spec struct {
	Slug  string `json:"slug"`
	Name  string `json:"name"`
	Emoji string `json:"emoji"`
	// AvatarShape and AvatarColor are its character, of AvatarShapes and AvatarColors; "" is picked from its slug.
	AvatarShape string `json:"avatarShape,omitempty"`
	AvatarColor string `json:"avatarColor,omitempty"`
	Role        string `json:"role"`
	Primary     bool   `json:"primary"`
	Template    string `json:"template"`
	Provider    string `json:"provider"`
	Model       string `json:"model"`
	Thinking    string `json:"thinking"`
	BGProvider  string `json:"bgProvider"`
	BGModel     string `json:"bgModel"`
	BGThinking  string `json:"bgThinking"`
	// ModelGroup is a model group (its token, name or id) the foreground turns take their model
	// from; Provider/Model may then be empty, or stay as the fallback. With PreferModel it is the
	// other way round: Provider/Model run whenever they can, and the group is the backup.
	// BGModelGroup and BGPreferModel are the same for background turns. A background with neither a
	// group nor a model follows the foreground.
	ModelGroup            string      `json:"modelGroup"`
	BGModelGroup          string      `json:"bgModelGroup"`
	PreferModel           bool        `json:"preferModel"`
	BGPreferModel         bool        `json:"bgPreferModel"`
	LegacyPrompt          noOldPrompt `json:"legacyPrompt,omitzero" tstype:"-"` // gone (old_prompt.go)
	Runtime               string      `json:"runtime"`
	Host                  string      `json:"host"`
	Repo                  string      `json:"repo"`
	RepoURL               string      `json:"repoUrl"`
	NotifyPolicy          string      `json:"notifyPolicy"`
	OwnerMain             *bool       `json:"ownerMain,omitempty"` // its main chat is only the owner and the bot, from the start; nil: on unless its turns share one checkout
	AllowEmergencyNotices bool        `json:"allowEmergencyNotices"`
	MaxGoals              int         `json:"maxGoals,omitempty"`         // 0 for the default (2)
	MaxTurns              int         `json:"maxTurns,omitempty"`         // 0 defaults to NewBotDefaultMaxTurns (2) for new bots; 1 for one turn at a time
	TurnLimitMinutes      int         `json:"turnLimitMinutes,omitempty"` // 15 to 240; 0 for the default (20)
	QuietHours            *QuietHours `json:"quietHours"`
	// CommsWakesEnabled lets it into Channels from the start: on, but for the signed-in owner who says false.
	// No agent token and no proposal gives it (errCommsWakesOwnerOnly).
	CommsWakesEnabled *bool `json:"commsWakesEnabled,omitempty"`
	// ReflectEnabled is true and ReflectEveryHours 24 unless given (reflect.go).
	ReflectEnabled    *bool             `json:"reflectEnabled,omitempty"`
	ReflectEveryHours *int              `json:"reflectEveryHours,omitempty"`
	Files             map[string]string `json:"files" tstype:"Record<string, string>"` // initial files by path; they replace a template's
}

// Patch changes a bot (PUT /api/bots/{id}): each field given replaces the bot's.
type Patch struct {
	Name                  *string     `json:"name"`
	Emoji                 *string     `json:"emoji"`
	AvatarShape           *string     `json:"avatarShape"` // its character; "" for the one from its slug
	AvatarColor           *string     `json:"avatarColor"`
	Role                  *string     `json:"role"`
	Primary               *bool       `json:"primary"`
	Status                *string     `json:"status"`
	Provider              *string     `json:"provider"`
	Model                 *string     `json:"model"`
	Thinking              *string     `json:"thinking"`
	BGProvider            *string     `json:"bgProvider"`
	BGModel               *string     `json:"bgModel"`
	BGThinking            *string     `json:"bgThinking"`
	ModelGroup            *string     `json:"modelGroup"`   // a group's token, name or id; "" for the fixed model
	BGModelGroup          *string     `json:"bgModelGroup"` // the same for background turns
	PreferModel           *bool       `json:"preferModel"`  // the fixed model first, the group its backup; without a group, false
	BGPreferModel         *bool       `json:"bgPreferModel"`
	LegacyPrompt          noOldPrompt `json:"legacyPrompt,omitzero" tstype:"-"` // gone (old_prompt.go)
	Runtime               *string     `json:"runtime"`
	Host                  *string     `json:"host"`
	Repo                  *string     `json:"repo"`
	RepoURL               *string     `json:"repoUrl"`
	NotifyPolicy          *string     `json:"notifyPolicy"`
	MaxGoals              *int        `json:"maxGoals"`              // 1 to 5; 0 for the default
	MaxTurns              *int        `json:"maxTurns"`              // 0 for the default
	TurnLimitMinutes      *int        `json:"turnLimitMinutes"`      // 15 to 240; 0 for the default (20)
	OwnerMain             *bool       `json:"ownerMain"`             // its main chat is only the owner and the bot
	AllowEmergencyNotices *bool       `json:"allowEmergencyNotices"` // owner-only: allows --urgency emergency
	QuietHours            *QuietHours `json:"quietHours"`
	// CommsWakesEnabled is the owner's alone to change: no agent token does, and no proposal.
	CommsWakesEnabled *bool `json:"commsWakesEnabled,omitempty"`
	// KeepHost has it stay on its host however full that is; no proposal changes it.
	KeepHost *bool `json:"keepHost,omitempty"`

	ReflectEnabled    *bool `json:"reflectEnabled"`    // it reflects in the background by itself (reflect.go)
	ReflectEveryHours *int  `json:"reflectEveryHours"` // at most once in this many hours, 1 to 168
}

// reflect applies what is given of enabled and every to b.
func (b *Bot) reflect(enabled *bool, every *int) {
	if enabled != nil {
		b.ReflectEnabled = *enabled
	}
	if every != nil {
		b.ReflectEveryHours = *every
	}
}

// prefer applies p's PreferModel and BGPreferModel to b, whose groups are already set: a bot that
// loses its group has nothing to back its fixed model up, so its preference goes too.
func (p Patch) prefer(b *Bot) {
	if p.PreferModel != nil {
		b.PreferModel = *p.PreferModel
	} else if b.ModelGroupID == "" {
		b.PreferModel = false
	}
	if p.BGPreferModel != nil {
		b.BGPreferModel = *p.BGPreferModel
	} else if b.BGModelGroupID == "" {
		b.BGPreferModel = false
	}
}

// QuietHours hold back normal notices between Start and End (HH:MM, wrapping midnight when End
// is earlier) in TZ. The zero value is none.
type QuietHours struct {
	Start string `json:"start,omitempty"`
	End   string `json:"end,omitempty"`
	TZ    string `json:"tz,omitempty"`
}

func (q QuietHours) check() error {
	if q == (QuietHours{}) {
		return nil
	}
	if !clockRe.MatchString(q.Start) || !clockRe.MatchString(q.End) || q.Start == q.End {
		return bad("quiet hours need start and end as different HH:MM times (22:00 to 07:00)")
	}
	if q.TZ != "" {
		if _, err := time.LoadLocation(q.TZ); err != nil {
			return bad("quiet hours time zone %q: %v", q.TZ, err)
		}
	}
	return nil
}

// quiet compares minutes of the day in q's zone, so a window that wraps midnight works.
func (q QuietHours) quiet(t time.Time) bool {
	if q == (QuietHours{}) {
		return false
	}
	loc := time.UTC
	if q.TZ != "" {
		if l, err := time.LoadLocation(q.TZ); err == nil {
			loc = l
		}
	}
	h, m, _ := t.In(loc).Clock()
	now, start, end := h*60+m, minutes(q.Start), minutes(q.End)
	if start < end {
		return now >= start && now < end
	}
	return now >= start || now < end
}

// minutes is the minute of the day an HH:MM clockRe accepted names.
func minutes(hhmm string) int {
	h, m := int(hhmm[0]-'0')*10+int(hhmm[1]-'0'), int(hhmm[3]-'0')*10+int(hhmm[4]-'0')
	return h*60 + m
}

func oneLine(what, v string, maxRunes int, required bool) (string, error) {
	v = strings.TrimSpace(v)
	if required && v == "" {
		return "", bad("%s is required", what)
	}
	if utf8.RuneCountInString(v) > maxRunes {
		return "", bad("%s is longer than %d characters", what, maxRunes)
	}
	if strings.ContainsAny(v, "\x00\r\n") {
		return "", bad("%s must be one line", what)
	}
	return hidePairing(v), nil
}

// checkModel checks a fixed provider/model/thinking; with a model group (grouped) it may be
// left out entirely.
func checkModel(what, provider, model, thinking string, grouped bool) error {
	if grouped && provider == "" && model == "" {
		if thinking != "" {
			return bad("%sthinking needs a %smodel: a model group's members carry their own thinking", what, what)
		}
		return nil
	}
	if !grouped && provider == "" && model == "" {
		return bad("%smodel: give a model group or a provider/model", what)
	}
	if !providerRe.MatchString(provider) {
		return bad("%sprovider is required: a provider name such as claude or codex, not %q", what, provider)
	}
	if model == "" || len(model) > maxModelFieldLen || strings.ContainsAny(model, " \t\r\n\x00") {
		return bad("%smodel is required: the model id, one word", what)
	}
	if len(thinking) > maxModelFieldLen || strings.ContainsAny(thinking, " \t\r\n\x00") {
		return bad("%sthinking must be one word", what)
	}
	return nil
}

// resolveModelGroup is the id and name of the account's live model group ref names: its token, or
// one it had before (with or without {{ }}), its name (ignoring case) or its id. An empty ref is no group.
func resolveModelGroup(ctx context.Context, q querier, account int64, ref string) (id, name string, err error) {
	ref = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(ref), "{{"), "}}"))
	if ref == "" {
		return "", "", nil
	}
	err = q.QueryRow(ctx, `SELECT id::text, name FROM model_groups
		WHERE account_id = $1 AND deleted_at IS NULL AND (token = $2 OR $2 = ANY(token_aliases) OR lower(name) = lower($2) OR id::text = lower($2))
		ORDER BY (token = $2 OR $2 = ANY(token_aliases)) DESC, (id::text = lower($2)) DESC LIMIT 1`, account, ref).Scan(&id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", bad("no model group %q in this account: give a group's token, name or id (read model_groups)", ref)
	}
	return id, name, err
}

// normalize checks b's fields in place, as Create and Update store them.
func normalize(b *Bot, quiet QuietHours) error {
	var err error
	if b.Name, err = oneLine("name", b.Name, maxNameRunes, true); err != nil {
		return err
	}
	if b.Emoji, err = oneLine("emoji", b.Emoji, maxEmojiRunes, false); err != nil {
		return err
	}
	if strings.ContainsFunc(b.Emoji, unicode.IsControl) {
		return bad("emoji must be one line")
	}
	if err := checkLook(b); err != nil {
		return err
	}
	b.Role = strings.TrimSpace(b.Role)
	if utf8.RuneCountInString(b.Role) > maxRoleRunes || strings.ContainsRune(b.Role, 0) {
		return bad("role is longer than %d characters", maxRoleRunes)
	}
	for _, f := range []*string{&b.Provider, &b.Model, &b.Thinking, &b.BGProvider, &b.BGModel, &b.BGThinking, &b.Host, &b.Repo, &b.RepoURL} {
		*f = strings.TrimSpace(*f)
	}
	// A background with neither a group nor a model follows the foreground.
	if b.BGModelGroupID == "" && b.BGProvider == "" && b.BGModel == "" {
		b.BGModelGroupID, b.BGModelGroup, b.BGProvider, b.BGModel, b.BGPreferModel = b.ModelGroupID, b.ModelGroup, b.Provider, b.Model, b.PreferModel
		if b.BGThinking == "" {
			b.BGThinking = b.Thinking
		}
	}
	if err := checkModel("", b.Provider, b.Model, b.Thinking, b.ModelGroupID != ""); err != nil {
		return err
	}
	if err := checkModel("background ", b.BGProvider, b.BGModel, b.BGThinking, b.BGModelGroupID != ""); err != nil {
		return err
	}
	if b.PreferModel && (b.ModelGroupID == "" || b.Provider == "") {
		return bad("preferModel needs both a provider/model and the model group that is its backup")
	}
	if b.BGPreferModel && (b.BGModelGroupID == "" || b.BGProvider == "") {
		return bad("bgPreferModel needs both a background provider/model and the background model group that is its backup")
	}
	switch b.Runtime {
	case RuntimePaseo, RuntimeContainer:
	default:
		return bad("runtime is paseo or container, not %q", b.Runtime)
	}
	switch b.Status {
	case StatusActive, StatusPaused:
	default:
		return bad("status is active or paused, not %q", b.Status)
	}
	switch b.NotifyPolicy {
	case NotifyAll, NotifyImportant, NotifyUrgentOnly, NotifyNone:
	default:
		return bad("notify policy is all, important, urgent_only or none, not %q", b.NotifyPolicy)
	}
	if b.MaxTurns < 0 || b.MaxTurns > maxMaxTurns {
		return bad("maxTurns is 1 to %d turns at once, or 0 for the default (%d for new bots; %d for existing)", maxMaxTurns, NewBotDefaultMaxTurns, DefaultMaxTurns)
	}
	if err := checkTurnLimit("turnLimitMinutes", b.TurnLimitMinutes); err != nil {
		return err
	}
	if b.MaxGoals < 0 || b.MaxGoals > maxMaxGoals {
		return bad("maxGoals is 1 to %d goals at once, or 0 for the default (%d)", maxMaxGoals, DefaultMaxGoals)
	}
	if b.ReflectEveryHours < 1 || b.ReflectEveryHours > maxReflectEveryHours {
		return bad("reflectEveryHours is 1 to %d hours, not %d; to stop it reflecting, set reflectEnabled to false", maxReflectEveryHours, b.ReflectEveryHours)
	}
	if b.OwnerMain && b.sharesCheckout() {
		return bad("its main chat cannot be only you and the bot while its turns share one checkout: two would edit it at once. Take its repository off first")
	}
	if _, err := oneLine("host", b.Host, maxHostLen, false); err != nil {
		return err
	}
	if _, err := oneLine("repo", b.Repo, maxRepoLen, false); err != nil {
		return err
	}
	if b.Repo != "" && !strings.HasPrefix(b.Repo, "/") {
		return bad("repo is the absolute path of a checkout (/srv/app); name a remote with repoUrl")
	}
	if _, err := oneLine("repoUrl", b.RepoURL, maxRepoLen, false); err != nil {
		return err
	}
	if err := quiet.check(); err != nil {
		return err
	}
	b.QuietHours, _ = json.Marshal(quiet)
	return nil
}

func isUnique(err error, constraint string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && (constraint == "" || pg.ConstraintName == constraint)
}

// Create makes a bot, its default thread and its starter files (the template's, replaced by any
// spec.Files gives), each file with its first revision. An agent's token must carry create; it
// cannot make a primary bot.
func (s *Store) Create(ctx context.Context, account int64, actor Actor, spec Spec) (Bot, error) {
	if spec.CommsWakesEnabled != nil && (actor.Origin != OriginOwner || actor.TokenID != "") {
		return Bot{}, errCommsWakesOwnerOnly
	}
	slug := strings.TrimSpace(spec.Slug)
	if !slugRe.MatchString(slug) {
		return Bot{}, bad("slug %q: 1 to 48 lower-case letters, digits and -, starting with a letter or digit", slug)
	}
	if err := takenByChannels(slug); err != nil {
		return Bot{}, err
	}
	tmpl := strings.TrimSpace(spec.Template)
	if tmpl == "" {
		tmpl = TemplateBlank
	}
	if !slices.Contains(Templates, tmpl) {
		return Bot{}, bad("template is %s, not %q", strings.Join(Templates, ", "), tmpl)
	}
	b := Bot{Account: account, Slug: slug, Name: spec.Name, Emoji: spec.Emoji, AvatarShape: spec.AvatarShape, AvatarColor: spec.AvatarColor, Role: spec.Role, Primary: spec.Primary, Template: tmpl, Status: StatusActive,
		Provider: spec.Provider, Model: spec.Model, Thinking: spec.Thinking, BGProvider: spec.BGProvider, BGModel: spec.BGModel,
		BGThinking: spec.BGThinking, Runtime: strings.TrimSpace(spec.Runtime), Host: spec.Host, Repo: strings.TrimSpace(spec.Repo), RepoURL: strings.TrimSpace(spec.RepoURL),
		NotifyPolicy: strings.TrimSpace(spec.NotifyPolicy), MaxTurns: spec.MaxTurns, TurnLimitMinutes: spec.TurnLimitMinutes, MaxGoals: spec.MaxGoals, PreferModel: spec.PreferModel, BGPreferModel: spec.BGPreferModel,
		CommsWakesEnabled: spec.CommsWakesEnabled == nil || *spec.CommsWakesEnabled, ReflectEnabled: true, ReflectEveryHours: DefaultReflectEveryHours}
	b.reflect(spec.ReflectEnabled, spec.ReflectEveryHours)
	if b.MaxTurns == 0 {
		b.MaxTurns = NewBotDefaultMaxTurns
	}
	if b.Runtime == "" {
		b.Runtime = RuntimePaseo
	}
	if b.NotifyPolicy == "" {
		b.NotifyPolicy = NotifyImportant
	}
	if spec.OwnerMain != nil {
		b.OwnerMain = *spec.OwnerMain
	} else {
		b.OwnerMain = !b.sharesCheckout()
	}
	var err error
	if b.ModelGroupID, b.ModelGroup, err = resolveModelGroup(ctx, s.DB, account, spec.ModelGroup); err != nil {
		return Bot{}, err
	}
	if b.BGModelGroupID, b.BGModelGroup, err = resolveModelGroup(ctx, s.DB, account, spec.BGModelGroup); err != nil {
		return Bot{}, err
	}
	var quiet QuietHours
	if spec.QuietHours != nil {
		quiet = *spec.QuietHours
	}
	if err := normalize(&b, quiet); err != nil {
		return Bot{}, err
	}
	if len(spec.Files) > maxInitialFiles {
		return Bot{}, bad("at most %d initial files", maxInitialFiles)
	}
	type seed struct{ path, content, origin, actor string }
	var seeds []seed
	for _, f := range templateFiles(tmpl, b.Name, b.Role) {
		if _, given := spec.Files[f.Path]; !given {
			seeds = append(seeds, seed{f.Path, f.Content, OriginSystem, "template:" + tmpl})
		}
	}
	paths := make([]string, 0, len(spec.Files))
	for p := range spec.Files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		clean, err := CleanPath(p)
		if err != nil {
			return Bot{}, err
		}
		if err := checkContent(spec.Files[p]); err != nil {
			return Bot{}, err
		}
		seeds = append(seeds, seed{clean, spec.Files[p], actor.Origin, actor.Name})
	}
	now := s.now()
	var out Bot
	err = s.changeSettings(ctx, account, actor, "", func(tx pgx.Tx) error {
		var tokenRef any
		if actor.TokenID != "" {
			tokenRef = actor.TokenID
		}
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, role, is_primary, template, status, provider, model, thinking,
				bg_provider, bg_model, bg_thinking, runtime, host, repo, repo_url, notify_policy, quiet_hours,
				created_by, created_by_agent_token_id, created_at, updated_at, emoji, model_group_id, bg_model_group_id, prefer_model, bg_prefer_model,
				allow_emergency_notices, max_turns, reflect_enabled, reflect_every_hours, avatar_shape, avatar_color, owner_main, turn_limit_minutes, max_goals, comms_wakes_enabled)
			VALUES ($1, $2, $3, $4, $5, $6, 'active', $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $21, $22,
				nullif($23, '')::uuid, nullif($24, '')::uuid, $25, $26, $27, nullif($28, 0), $29, $30, $31, $32, $33, nullif($34, 0), nullif($35, 0), $36)
			RETURNING id::text`,
			account, b.Slug, b.Name, b.Role, b.Primary, b.Template, b.Provider, b.Model, b.Thinking, b.BGProvider, b.BGModel,
			b.BGThinking, b.Runtime, b.Host, b.Repo, b.RepoURL, b.NotifyPolicy, b.QuietHours, actor.Name, tokenRef, now, b.Emoji,
			b.ModelGroupID, b.BGModelGroupID, b.PreferModel, b.BGPreferModel, spec.AllowEmergencyNotices, b.MaxTurns, b.ReflectEnabled, b.ReflectEveryHours, b.AvatarShape, b.AvatarColor, b.OwnerMain, b.TurnLimitMinutes, b.MaxGoals, b.CommsWakesEnabled).Scan(&id)
		switch {
		case isUnique(err, "bots_account_slug"):
			return conflict("this account already has a bot named %s", b.Slug)
		case isUnique(err, "bots_account_primary"):
			return conflict("this account already has a primary bot; make it not primary first")
		case err != nil:
			return err
		}
		actions, err := s.checkToken(ctx, tx, account, actor, ActionBotCreate, id)
		if err != nil {
			return err
		}
		if actor.TokenID != "" && spec.AllowEmergencyNotices {
			return forbidden("only the owner (in settings or by approving a proposal) can grant emergency notice permission")
		}
		if actor.TokenID != "" && !slices.Contains(actions, "bot_edit") {
			if b.Primary {
				return forbidden("only the owner or a token with bot_edit can make a primary bot; leave primary out")
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by, created_at)
			VALUES ($1, $2, 'Main', true, $3, $4)`, account, id, actor.Name, now); err != nil {
			return err
		}
		if err := switchSidesTx(ctx, tx, id, false, b.OwnerMain, now); err != nil {
			return err
		}
		for _, f := range seeds {
			a := actor
			a.Origin, a.Name = f.origin, f.actor
			if _, err := writeFile(ctx, tx, account, id, a, f.path, f.content, "", now); err != nil {
				return err
			}
		}
		if err := publish(ctx, tx, account, id); err != nil {
			return err
		}
		out, err = loadBot(ctx, tx, account, id, false)
		if err != nil {
			return err
		}
		if err := auditBot(ctx, tx, "bot.create", nil, out, now); err != nil {
			return err
		}
		given := map[string]string{}
		for _, f := range seeds {
			if f.origin == actor.Origin {
				given[f.path] = f.content
			}
		}
		return s.recordDirect(ctx, tx, account, actor, actions, ActionBotCreate, ActionBotCreate, "Make the bot "+out.Name, nil, snapshotFromBot(out, false, given))
	})
	return out, err
}

// saveSettings writes b's settings (not its slug, template or files) in tx. A change to the
// foreground or background model settings is marked, so sessions choose their model again.
// Clearing a pinned host (non-empty to empty) also clears keep_host so turns balance across hosts.
func saveSettings(ctx context.Context, tx pgx.Tx, b Bot, now time.Time) error {
	var was bool
	var wasHost string
	if err := tx.QueryRow(ctx, `SELECT owner_main, host FROM bots WHERE id = $1`, b.ID).Scan(&was, &wasHost); err != nil {
		return err
	}
	if err := checkRoutineHostsTx(ctx, tx, b); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bots SET name = $2, role = $3, is_primary = $4, status = $5, provider = $6, model = $7,
			thinking = $8, bg_provider = $9, bg_model = $10, bg_thinking = $11, runtime = $12, host = $13, repo = $14,
			repo_url = $15, notify_policy = $16, quiet_hours = $17, updated_at = $18, emoji = $19,
			model_group_id = nullif($20, '')::uuid, bg_model_group_id = nullif($21, '')::uuid, max_turns = nullif($22, 0),
			prefer_model = $23, bg_prefer_model = $24, owner_main = $25, allow_emergency_notices = $26, reflect_enabled = $27, reflect_every_hours = $28, avatar_shape = $29, avatar_color = $30,
			turn_limit_minutes = nullif($31, 0), max_goals = nullif($32, 0),
			keep_host = CASE WHEN $33 <> '' AND $13 = '' THEN false ELSE keep_host END,
			model_changed_at = CASE WHEN (provider, model, thinking, coalesce(model_group_id::text, ''), prefer_model)
				IS DISTINCT FROM ($6, $7, $8, $20, $23) THEN $18 ELSE model_changed_at END,
			bg_model_changed_at = CASE WHEN (bg_provider, bg_model, bg_thinking, coalesce(bg_model_group_id::text, ''), bg_prefer_model)
				IS DISTINCT FROM ($9, $10, $11, $21, $24) THEN $18 ELSE bg_model_changed_at END
		WHERE id = $1`,
		b.ID, b.Name, b.Role, b.Primary, b.Status, b.Provider, b.Model, b.Thinking, b.BGProvider, b.BGModel, b.BGThinking,
		b.Runtime, b.Host, b.Repo, b.RepoURL, b.NotifyPolicy, b.QuietHours, now, b.Emoji, b.ModelGroupID, b.BGModelGroupID, b.MaxTurns,
		b.PreferModel, b.BGPreferModel, b.OwnerMain, b.AllowEmergencyNotices, b.ReflectEnabled, b.ReflectEveryHours, b.AvatarShape, b.AvatarColor, b.TurnLimitMinutes, b.MaxGoals, wasHost)
	if err != nil {
		return err
	}
	if !b.ReflectEnabled {
		if err := dropQueuedReflectionTx(ctx, tx, b.ID, now); err != nil {
			return err
		}
	}
	return switchSidesTx(ctx, tx, b.ID, was, b.OwnerMain, now)
}

// Update applies p to the account's bot ref names (owner only: a browser).
func (s *Store) Update(ctx context.Context, account int64, actor Actor, ref string, p Patch) (Bot, error) {
	var out Bot
	err := s.changeSettings(ctx, account, actor, "", func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, true)
		if err != nil {
			return err
		}
		before := b
		var demoted string
		var quiet QuietHours
		_ = json.Unmarshal(b.QuietHours, &quiet)
		set := func(dst *string, v *string) {
			if v != nil {
				*dst = strings.TrimSpace(*v)
			}
		}
		set(&b.Name, p.Name)
		set(&b.Emoji, p.Emoji)
		set(&b.AvatarShape, p.AvatarShape)
		set(&b.AvatarColor, p.AvatarColor)
		set(&b.Role, p.Role)
		set(&b.Status, p.Status)
		set(&b.Provider, p.Provider)
		set(&b.Model, p.Model)
		set(&b.Thinking, p.Thinking)
		set(&b.BGProvider, p.BGProvider)
		set(&b.BGModel, p.BGModel)
		set(&b.BGThinking, p.BGThinking)
		set(&b.Runtime, p.Runtime)
		set(&b.Host, p.Host)
		if p.KeepHost != nil && !*p.KeepHost && p.Host == nil {
			b.Host = ""
		}
		set(&b.Repo, p.Repo)
		set(&b.RepoURL, p.RepoURL)
		set(&b.NotifyPolicy, p.NotifyPolicy)
		if p.Primary != nil {
			b.Primary = *p.Primary
		}
		if p.MaxTurns != nil {
			b.MaxTurns = *p.MaxTurns
		}
		if p.TurnLimitMinutes != nil {
			b.TurnLimitMinutes = *p.TurnLimitMinutes
		}
		if p.MaxGoals != nil {
			b.MaxGoals = *p.MaxGoals
		}
		if p.QuietHours != nil {
			quiet = *p.QuietHours
		}
		if p.ModelGroup != nil {
			if b.ModelGroupID, b.ModelGroup, err = resolveModelGroup(ctx, tx, account, *p.ModelGroup); err != nil {
				return err
			}
		}
		if p.BGModelGroup != nil {
			if b.BGModelGroupID, b.BGModelGroup, err = resolveModelGroup(ctx, tx, account, *p.BGModelGroup); err != nil {
				return err
			}
		}
		if p.OwnerMain != nil {
			b.OwnerMain = *p.OwnerMain
		}
		if p.AllowEmergencyNotices != nil {
			if actor.TokenID != "" && *p.AllowEmergencyNotices {
				return forbidden("only the owner (in settings or by approving a proposal) can grant emergency notice permission")
			}
			b.AllowEmergencyNotices = *p.AllowEmergencyNotices
		}
		b.reflect(p.ReflectEnabled, p.ReflectEveryHours)
		p.prefer(&b)
		if err := normalize(&b, quiet); err != nil {
			return err
		}
		if p.CommsWakesEnabled != nil {
			if err := setCommsWakesTx(ctx, tx, actor, b, *p.CommsWakesEnabled); err != nil {
				return err
			}
		}
		if b.Primary {
			// Promoting this bot to primary cleanly demotes any previous primary bot in one transaction.
			if demoted, err = demoteOtherPrimary(ctx, tx, account, b.ID, s.now()); err != nil {
				return err
			}
		}
		err = saveSettings(ctx, tx, b, s.now())
		if isUnique(err, "bots_account_primary") {
			return conflict("this account already has a primary bot; make it not primary first")
		}
		if err != nil {
			return err
		}
		if p.KeepHost != nil {
			if _, err := tx.Exec(ctx, `UPDATE bots SET keep_host = $2 WHERE id = $1`, b.ID, *p.KeepHost); err != nil {
				return err
			}
		}
		actions, err := s.checkToken(ctx, tx, account, actor, ActionBotUpdate, b.ID)
		if err != nil {
			return err
		}
		if err := publish(ctx, tx, account, b.ID); err != nil {
			return err
		}
		out, err = loadBot(ctx, tx, account, b.ID, false)
		if err != nil {
			return err
		}
		if err := auditBot(ctx, tx, "bot.update", &before, out, s.now()); err != nil {
			return err
		}
		was, is := snapshotFromBot(before, false, nil), snapshotFromBot(out, false, nil)
		is.PreviousPrimaryBotID = demoted
		return s.recordDirect(ctx, tx, account, actor, actions, ActionBotUpdate, ActionBotUpdate, "Change the bot "+out.Name, &was, is)
	})
	return out, err
}

// Delete archives the account's bot ref names: it takes no more turns, its queued and active
// turns are canceled and its routines end; its files, threads and history stay readable, and
// Unarchive brings it back.
func (s *Store) Delete(ctx context.Context, account int64, actor Actor, ref string) error {
	return s.changeSettings(ctx, account, actor, strings.TrimSpace(ref), func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, true)
		if err != nil {
			return err
		}
		actions, err := s.checkToken(ctx, tx, account, actor, ActionBotDelete, b.ID)
		if err != nil {
			return err
		}
		now := s.now()
		ended, err := archiveBot(ctx, tx, account, b.ID, actor.Name, now)
		if err != nil {
			return err
		}
		was, at := snapshotFromBot(b, false, nil), now.UTC()
		is := was
		is.Deleted, is.Status, is.Primary, is.UpdatedAt, is.EndedRoutines = true, StatusArchived, false, &at, ended
		return s.recordDirect(ctx, tx, account, actor, actions, ActionBotDelete, ActionBotDelete, "Archive the bot "+b.Name, &was, is)
	})
}

// auditBot records action on after, with what changed since before (nil: a new bot). Its role,
// files and instructions are named, never copied.
func auditBot(ctx context.Context, tx pgx.Tx, action string, before *Bot, after Bot, now time.Time) error {
	state := func(b Bot) map[string]any {
		return map[string]any{"name": b.Name, "status": b.Status, "runtime": b.Runtime, "host": b.Host, "primary": b.Primary, "model": b.Model,
			"comms_wakes_enabled": b.CommsWakesEnabled, "keep_host": b.KeepHost}
	}
	summary := map[string]any{"slug": after.Slug, "name": after.Name, "after": state(after)}
	if before != nil {
		summary["before"] = state(*before)
		summary["changed_fields"] = audit.ChangedFields(*before, after, "updatedAt")
	}
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(after.Account), Action: action, ObjectType: "bot", ObjectID: after.ID, Summary: summary,
	})
}

// demoteOtherPrimary makes the account's live primary bot other than keepID not primary, in tx,
// and publishes the change; it answers that bot's id, or "" when there was none.
func demoteOtherPrimary(ctx context.Context, tx pgx.Tx, account int64, keepID string, now time.Time) (string, error) {
	var prevID string
	err := tx.QueryRow(ctx, `UPDATE bots SET is_primary = false, updated_at = $2
		WHERE account_id = $1 AND is_primary AND id <> $3 AND deleted_at IS NULL RETURNING id::text`,
		account, now, keepID).Scan(&prevID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	demoted, err := loadBot(ctx, tx, account, prevID, false)
	if err != nil {
		return "", err
	}
	was := demoted
	was.Primary = true
	if err := auditBot(ctx, tx, "bot.update", &was, demoted, now); err != nil {
		return "", err
	}
	return prevID, publish(ctx, tx, account, prevID)
}

// Thread belongs to one bot; a message names it to stay out of the default thread.
type Thread struct {
	ID        string    `json:"id"`
	BotID     string    `json:"botId"`
	Title     string    `json:"title"`
	Default   bool      `json:"default"`
	CreatedAt time.Time `json:"createdAt" tstype:"string"`
}

// CreateThread starts a new thread with the account's bot ref names.
func (s *Store) CreateThread(ctx context.Context, account int64, actor Actor, ref, title string) (Thread, error) {
	title, err := oneLine("title", title, maxTitleRunes, false)
	if err != nil {
		return Thread{}, err
	}
	var out Thread
	err = s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, true)
		if err != nil {
			return err
		}
		out = Thread{BotID: b.ID, Title: title, CreatedAt: s.now()}
		if err := tx.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, created_by, created_at) VALUES ($1, $2, $3, $4, $5) RETURNING id::text`,
			account, b.ID, title, actor.Name, out.CreatedAt).Scan(&out.ID); err != nil {
			return err
		}
		if err := s.useToken(ctx, tx, account, actor, ActionBotThread, b.ID); err != nil {
			return err
		}
		return publish(ctx, tx, account, b.ID)
	})
	return out, err
}

// Message is user (to the bot) or bot (its reply); TurnID is the turn it queued or that posted it.
type Message struct {
	ID        int64     `json:"id"`
	BotID     string    `json:"botId"`
	ThreadID  string    `json:"threadId"`
	Role      string    `json:"role"`
	Origin    string    `json:"originClass"`
	Author    string    `json:"author"`
	Body      string    `json:"body"`
	TurnID    string    `json:"turnId,omitempty"`
	ClientID  string    `json:"clientMessageId,omitempty"` // the sending client's own id for it (Post)
	CreatedAt time.Time `json:"createdAt" tstype:"string"`
	// AnswerNote tells an agent that sent it with a token, and wants an answer, why none will come back (Post),
	// and a bot that it joined the turn its post in a topic woke (joinTopicWakeTx), or until when its promise is kept (promiseTx).
	AnswerNote string `json:"answerNote,omitempty"`

	// How it is bound to others (bot_messages has each, and its comments say what it is; 0, "" and false
	// for none). reports: it has a turn of its own, whose answer goes on to the owner (bot_turns.reports).
	askedID, answerTo, copyOf int64
	fromTurn                  string
	noAnswer, urgent, reports bool
	untold                    bool
	aside                     bool   // it waits its turn: it joins no turn at work, and has none that waits tried sooner or longer (too_late.go)
	passedOn                  string // the title of the post it answers, whose thread has a copy of it

	// turnStatus is why a recalled message has no answer (threadHistory): its turn failed, was
	// canceled or is still queued; "" otherwise. turnAgent is the agent that turn had, if any.
	turnStatus, turnAgent string
}

// These turns have their own notice and retry rules. Do not give them
// fresh input, whether they are still queued or already running.
const acceptsNewInput = `created_by NOT IN ('` + ownerCancelAuthor + `','` + requestRetryAuthor + `')`

// queueMessageTurn is the queued message turn of thread that message msg (by author, attaching
// ids) joins: the thread's queued one while its files stay within the shared limits, else a new one. One
// that reports has a turn to itself.
func queueMessageTurn(ctx context.Context, tx pgx.Tx, account int64, botID, thread string, msg int64, author string, ids []string, reports, aside bool, now time.Time) (string, error) {
	var turn string
	err := tx.QueryRow(ctx, `SELECT id::text FROM bot_turns WHERE thread_id = $1 AND kind = 'message' AND status = 'queued' AND NOT reports AND NOT $2
		AND `+acceptsNewInput+`
		AND NOT EXISTS (SELECT 1 FROM workflow_proposal_routes d WHERE d.wake_message_id=bot_turns.trigger_message_id)
		ORDER BY created_at LIMIT 1`, thread, reports).Scan(&turn)
	if err == nil {
		// Its files go to the host with the queued turn's: past the limits, it gets a turn of its own.
		join, jerr := joinsQueuedTurn(ctx, tx, account, turn, ids)
		if jerr != nil {
			return "", jerr
		}
		if join {
			if aside {
				return turn, nil
			}
			// The owner is here now: a turn whose start failed is tried again at once, for a while more.
			_, err := tx.Exec(ctx, `UPDATE bot_turns SET start_retry_at = NULL, start_retry_until = greatest(start_retry_until, $2)
				WHERE id = $1 AND start_failures > 0`, turn, now.Add(startRetryFor))
			return turn, err
		}
		err = pgx.ErrNoRows
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	err = tx.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, trigger_message_id, created_by, created_at, reports)
		VALUES ($1, $2, $3, 'message', 'foreground', $4, $5, $6, $7) RETURNING id::text`, account, botID, thread, msg, author, now, reports).Scan(&turn)
	return turn, err
}

// containerTakesMore is the condition that the agent of container turn t, whose status its host does not report, is still
// at work: only FinishContainer says that it is done. Its host refuses what comes too late (hostclient, bot_steer.go).
const containerTakesMore = `t.runtime = 'container' AND t.idle_since IS NULL`

// steerInto is what steers text into agent, at work on turn, which runs on runtime.
func steerInto(runtime, turn, agent, text string) hostclient.AgentArgs {
	a := hostclient.AgentArgs{AgentID: agent, Text: text, Behavior: hostclient.Steer}
	if runtime == RuntimeContainer {
		a.BotTurnID = turn
	}
	return a
}

// steerTx returns the chat turn that takes m and the command to track.
// During startup this is the start command, which startingSteersTx replaces
// with a send_message once the agent is known. A running agent gets the send
// immediately. Empty IDs leave m for the queue. SendWaitingNow (ahead) skips
// the queue but needs a running agent and an unlocked turn or gets errNoReplyTakes.
func steerTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, thread string, m Message, ids []string, ahead bool, now time.Time) (turn, command string, err error) {
	if len(ids) > 0 || m.reports || m.aside {
		return "", "", nil
	}
	lock := ` FOR UPDATE OF t`
	if ahead { // the bot is locked, and what has the turn may need it next: a message that waits can go on waiting
		lock += ` SKIP LOCKED`
	}
	var host, agent, start string
	err = tx.QueryRow(ctx, `SELECT t.id::text, t.host, t.agent_id,
		CASE WHEN t.status = 'starting' THEN t.start_command_id::text ELSE '' END FROM bot_turns t
		WHERE t.thread_id = $1 AND t.kind = 'message'
		  AND (NOT $2 AND t.status = 'starting' AND t.start_command_id IS NOT NULL
		    OR t.status = 'running' AND t.agent_id <> '' AND (`+containerTakesMore+`
			OR t.runtime = 'paseo' AND EXISTS (SELECT 1 FROM agents a WHERE a.host=t.host AND a.id=t.agent_id AND a.status='running')))
		  AND NOT t.replied AND t.reply_held_at IS NULL AND t.outcome = '' AND NOT t.reports
		  AND t.`+acceptsNewInput+`
		  AND NOT EXISTS (SELECT 1 FROM workflow_proposal_routes d WHERE d.wake_message_id=t.trigger_message_id)
		  AND ($2 OR NOT EXISTS (SELECT 1 FROM bot_turns q WHERE q.thread_id = t.thread_id AND q.kind = 'message' AND q.status = 'queued'))
		ORDER BY t.created_at DESC LIMIT 1`+lock, thread, ahead).Scan(&turn, &host, &agent, &start)
	if errors.Is(err, pgx.ErrNoRows) {
		if ahead {
			return "", "", errNoReplyTakes
		}
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if start != "" {
		// Follow this exact attempt until turnStarted replaces it with the send.
		return turn, start, nil
	}
	return sendFollowUpTx(ctx, tx, b, thread, []Message{m}, turn, host, agent, nil, now)
}

func sendFollowUpTx(ctx context.Context, tx pgx.Tx, b Bot, thread string, messages []Message, turn, host, agent string, after *string, now time.Time) (string, string, error) {
	var seen *int64
	var noting bool
	var err error
	var body strings.Builder
	var newestOwner int64
	var runtime string
	if err := tx.QueryRow(ctx, `SELECT runtime FROM bot_turns WHERE id=$1`, turn).Scan(&runtime); err != nil {
		return "", "", err
	}
	for i, m := range messages {
		if i != 0 {
			body.WriteString("\n\n")
		}
		fmt.Fprintf(&body, "[%s, %s]\n%s", saidBy(m), m.CreatedAt.UTC().Format(time.RFC3339), m.Body)
		if m.Origin == OriginOwner {
			newestOwner = m.ID
		}
	}
	if b.OwnerMain && thread == b.DefaultThreadID && newestOwner != 0 {
		err = tx.QueryRow(ctx, `SELECT main_seen_id, note_command_id IS NOT NULL FROM bot_turns WHERE id=$1`, turn).Scan(&seen, &noting)
		if err != nil {
			return "", "", err
		}
	}
	text := fmt.Sprintf("--- Follow-up in turn %s (bot %s) ---\n\n%s\n\n"+
		"This came in while you were working on this turn. Answer it together with the earlier messages, in one final "+
		"answer (posted to the thread for you). If you already posted your answer with `intelligence bot reply` (an `--ack` is not one), reply again for this.\n",
		turn, b.Slug, body.String())
	if seen != nil { // what came into the chat after the turn began, which the owner may be speaking of
		var o otherSide
		if o.Posts, o.PostsMore, err = unseenPostsTx(ctx, tx, b, *seen, turn); err != nil {
			return "", "", err
		}
		if o.Decisions, err = openDecisionsTx(ctx, tx, b); err != nil {
			return "", "", err
		}
		var also strings.Builder
		o.writeWords(&also, b, alsoHere)
		o.writeOpenDecision(&also)
		text += also.String()
	}
	for _, m := range messages {
		if m.askedID != 0 {
			text += "\n" + askedNote(m.askedID)
		}
	}
	var d Dispatch
	args := steerInto(runtime, turn, agent, text)
	args.AfterCommand = after
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // a savepoint: a refused command queues a turn instead
		var err error
		d, err = enqueue(ctx, sp, host, hostclient.SendMessageKind, args, steerTTL, now)
		return err
	})
	if err != nil {
		log.Printf("bot %s: follow-up not steered into turn %s: %v", b.ID, turn, err)
		return "", "", nil
	}
	if seen != nil && !noting { // as tellRunning: undelivered, the next turn is told (Engine.noted)
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET note_command_id = $2, note_from_id = main_seen_id, main_seen_id = greatest(main_seen_id, $3) WHERE id = $1`, turn, d.CommandID, newestOwner)
	}
	return turn, d.CommandID, err
}

// checkBody is text as a message holds it (hidePairing), or why it cannot be one.
func checkBody(text string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", bad("the message is empty")
	}
	if len(text) > maxMessageBytes {
		return "", bad("the message is longer than %d bytes", maxMessageBytes)
	}
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return "", bad("the message must be UTF-8 text without NUL characters")
	}
	return hidePairing(text), nil
}

// PostMessage posts text to a thread of the account's bot ref names (its default thread when
// threadID is empty) and queues a turn to answer it. A thread that already has a message turn
// waiting to start gets no second one: that turn reads every new message, unless the files its
// messages attach would then pass the shared limits (attachments.go). A follow-up to the thread's
// running turn, while its agent still works on it, is steered into that agent instead (steerTx).
func (s *Store) PostMessage(ctx context.Context, account int64, actor Actor, ref, threadID, text string) (Message, error) {
	m, _, err := s.Post(ctx, account, actor, ref, NewMessage{ThreadID: threadID, Text: text})
	return m, err
}

// NewMessage is a message to a bot. ClientID and GoalID may be empty.
type NewMessage struct {
	ThreadID, Text string
	ClientID       string // the sending client's own id for it (Post)
	GoalID         string // the goal of its thread whose question it answers
	PostID         string // the post in the main chat it answers (owner_posts.go)
	NotAnswer      bool   // it answers none, though one waits there
	NoAnswer       bool   // an agent's: it wants no answer sent back
	Urgent         bool   // an agent's: it cannot wait behind the bot's other background work
	TimeZone       string // the IANA zone the owner sent it from, when their page says
}

// Post is PostMessage for a client that may try again, or that answers a goal. When the bot already
// has a message with the client's id, it answers with that one (created is false) and posts, queues
// and steers nothing; the same id with other words or in another thread is a conflict. An answer goes
// to the goal it names while that waits for one, and is an ordinary message once it does not. One that
// names none goes to the goal of its thread that asked last, unless it is NotAnswer. One that names a post
// goes to what asked it (answerPostTx). One in the main chat that names none is an ordinary message, though a
// decision is open there: the turn that has it knows of that, and may pass it on (PassAnswerOn).
func (s *Store) Post(ctx context.Context, account int64, actor Actor, ref string, in NewMessage) (out Message, created bool, err error) {
	threadID, clientID := in.ThreadID, in.ClientID
	text, err := checkBody(in.Text)
	if err != nil {
		return Message{}, false, err
	}
	if clientID != "" && !clientMessageIDRe.MatchString(clientID) {
		return Message{}, false, bad("clientMessageId is 1 to 64 letters, digits, - or _")
	}
	err = s.change(ctx, account, actor, func(tx pgx.Tx) error {
		if in.PostID != "" && actor.Origin == OriginOwner {
			if err := lockPostTopicTx(ctx, tx, account, in.PostID); err != nil {
				return err
			}
		}
		b, err := loadBot(ctx, tx, account, ref, true)
		if err != nil {
			return err
		}
		thread := b.threadFor(actor.Origin)
		if strings.TrimSpace(threadID) != "" {
			if !uuidRe.MatchString(strings.TrimSpace(threadID)) {
				return ErrNotFound
			}
			if err := tx.QueryRow(ctx, `SELECT id::text FROM bot_threads WHERE id = $1::uuid AND bot_id = $2 AND account_id = $3 AND archived_at IS NULL`,
				strings.TrimSpace(threadID), b.ID, account).Scan(&thread); errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			} else if err != nil {
				return err
			}
		}
		// The bot's row is locked, so another try with this id has either landed or not begun.
		if clientID != "" {
			sent, err := clientMessage(ctx, tx, b.ID, clientID)
			switch {
			case err == nil && (hidePairing(sent.Body) != text || sent.ThreadID != thread):
				if edited, err := editedTx(ctx, tx, account, sent.ID); err != nil {
					return err
				} else if !edited || sent.ThreadID != thread {
					return conflict("another message was already sent with this clientMessageId")
				}
				out = sent // sent before, and edited since (EditWaiting)
				return s.useToken(ctx, tx, account, actor, ActionBotMessage, b.ID)
			case err == nil:
				out = sent
				return s.useToken(ctx, tx, account, actor, ActionBotMessage, b.ID)
			case !errors.Is(err, ErrNotFound):
				return err
			}
			if gone, err := removedClientTx(ctx, tx, account, b.ID, clientID); err != nil {
				return err
			} else if gone { // a try whose answer was lost: it does not come back
				return conflict("this message was sent, and then removed before the bot started on it")
			}
		}
		goalID := strings.TrimSpace(in.GoalID)
		if in.PostID != "" && (goalID != "" || in.NotAnswer || actor.Origin != OriginOwner) {
			return bad("postId is for the owner's answer to that post alone")
		}
		if goalID != "" && in.NotAnswer {
			return bad("give goalId or notAnswer, not both")
		}
		if goalID != "" {
			if !uuidRe.MatchString(goalID) {
				return ErrNotFound
			}
			var found bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_goals WHERE id = $1::uuid AND bot_id = $2::uuid AND thread_id = $3::uuid)`,
				goalID, b.ID, thread).Scan(&found); err != nil {
				return err
			}
			if !found {
				return ErrNotFound
			}
		}
		created = true
		ids, err := checkAttachments(ctx, tx, account, actor, text)
		if err != nil {
			return err
		}
		if actor.Origin == OriginOwner {
			if err := reportZone(ctx, tx, account, in.TimeZone, s.now()); err != nil {
				return err
			}
			if msg, handled, err := s.handleGoalSlashCommand(ctx, tx, account, b, thread, actor, text, s.now()); handled {
				out = msg
				if err != nil {
					return err
				}
				return nameClientMessage(ctx, tx, &out, clientID)
			}
		}
		m := Message{ThreadID: thread, Origin: actor.Origin, Author: actor.Name, Body: text}
		var answers *ownerPost
		var lost string
		if actor.Origin == OriginOwner {
			if in.PostID != "" {
				if answers, err = answeredPostTx(ctx, tx, b, thread, in.PostID); err != nil {
					return err
				}
			}
		} else {
			m.noAnswer, m.urgent = in.NoAnswer, in.Urgent
			if m.fromTurn, m.askedID, lost, err = askingTurnTx(ctx, tx, account, actor, b.ID); err != nil {
				return err
			}
		}
		if answers != nil {
			out, err = answerPostTx(ctx, tx, account, b, *answers, m, ids, s.now())
		} else {
			out, err = postUserMessage(ctx, tx, account, b, m, goalID, in.NotAnswer || in.PostID != "", ids, s.now())
		}
		if err != nil {
			return err
		}
		if lost != "" && !in.NoAnswer {
			out.AnswerNote = strings.TrimSpace(out.AnswerNote + "\n" + lostAnswerNote(out.ID, lost))
		}
		if err := nameClientMessage(ctx, tx, &out, clientID); err != nil {
			return err
		}
		if err := s.useToken(ctx, tx, account, actor, ActionBotMessage, b.ID); err != nil {
			return err
		}
		return publish(ctx, tx, account, b.ID)
	})
	if err != nil {
		return Message{}, false, err
	}
	return out, created, nil
}

var clientMessageIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// clientMessage is the bot's message its sender named clientID, or ErrNotFound.
func clientMessage(ctx context.Context, tx pgx.Tx, botID, clientID string) (Message, error) {
	m := Message{BotID: botID, ClientID: clientID}
	err := tx.QueryRow(ctx, `SELECT id, thread_id::text, role, origin_class, author, body, coalesce(turn_id::text, ''), created_at
		FROM bot_messages WHERE bot_id = $1 AND client_message_id = $2`, botID, clientID).
		Scan(&m.ID, &m.ThreadID, &m.Role, &m.Origin, &m.Author, &m.Body, &m.TurnID, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// nameClientMessage records clientID, when there is one, as the sender's id for m.
func nameClientMessage(ctx context.Context, tx pgx.Tx, m *Message, clientID string) error {
	if clientID == "" {
		return nil
	}
	m.ClientID = clientID
	_, err := tx.Exec(ctx, `UPDATE bot_messages SET client_message_id = $2 WHERE id = $1`, m.ID, clientID)
	return err
}

// insertUserMessageTx records m, said to a bot, in its thread, and gives it its id.
func insertUserMessageTx(ctx context.Context, tx pgx.Tx, account int64, m *Message) error {
	if err := insertUserRowTx(ctx, tx, account, m); err != nil {
		return err
	}
	return touchThreadTx(ctx, tx, *m)
}

func insertUserRowTx(ctx context.Context, tx pgx.Tx, account int64, m *Message) error {
	m.Body = hidePairing(m.Body) // what steers a running agent is this too
	return tx.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at,
			asked_message_id, answer_to_message_id, copy_of_message_id, from_turn_id, no_answer, urgent, untold)
		VALUES ($1, $2, $3, 'user', $4, $5, $6, $7, nullif($8, 0), nullif($9, 0), nullif($10, 0), nullif($11, '')::uuid, $12, $13, $14) RETURNING id`,
		account, m.BotID, m.ThreadID, m.Origin, m.Author, hidePairing(m.Body), m.CreatedAt, m.askedID, m.answerTo, m.copyOf, m.fromTurn, m.noAnswer, m.urgent, m.untold).Scan(&m.ID)
}

func touchThreadTx(ctx context.Context, tx pgx.Tx, m Message) error {
	_, err := tx.Exec(ctx, `UPDATE bot_threads SET last_message_at = greatest(last_message_at, $2) WHERE id = $1`, m.ThreadID, m.CreatedAt)
	return err
}

// postUserMessage writes user message m to its thread of the bot and binds it to a turn: a follow-up
// to a turn still working on the thread joins it (steerTx); else it joins the thread's queued
// turn, or queues one. The owner's answer to a goal that waits for one there (goalID, or with none
// given the goal that asked last) goes to that goal instead, unless it is notAnswer. PostMessage and Delegate share it.
func postUserMessage(ctx context.Context, tx pgx.Tx, account int64, b Bot, out Message, goalID string, notAnswer bool, ids []string, now time.Time) (Message, error) {
	out.BotID, out.Role, out.CreatedAt = b.ID, "user", now
	thread := out.ThreadID
	// A reply locks its turn before updating the thread. Take the same order
	// here: steerTx can wait for that reply while holding the new message.
	if err := insertUserRowTx(ctx, tx, account, &out); err != nil {
		return Message{}, err
	}
	if out.Origin == OriginOwner && !notAnswer {
		g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals
			WHERE account_id = $1 AND bot_id = $2::uuid AND thread_id = $3::uuid AND status = 'needs_input' AND ($4 = '' OR id::text = lower($4))
			ORDER BY updated_at DESC, id LIMIT 1 FOR UPDATE`, account, b.ID, thread, goalID))
		if err == nil {
			if err := answerGoalTx(ctx, tx, account, b, g, &out, now); err != nil {
				return out, err
			}
			return out, touchThreadTx(ctx, tx, out)
		}
		if !errors.Is(err, ErrNotFound) {
			return Message{}, err
		}
	}
	var turn, steer string
	var err error
	if goalID == "" && len(ids) == 0 {
		if turn, out.AnswerNote, err = joinTopicWakeTx(ctx, tx, b, out, now); err != nil {
			return Message{}, err
		}
	}
	if turn == "" {
		if turn, steer, err = steerTx(ctx, tx, account, b, thread, out, ids, false, now); err != nil {
			return Message{}, err
		}
	}
	if turn == "" {
		if turn, err = queueMessageTurn(ctx, tx, account, b.ID, thread, out.ID, out.Author, ids, out.reports, out.aside, now); err != nil {
			return Message{}, err
		}
	}
	out.TurnID = turn
	if steer != "" {
		if _, err := tx.Exec(ctx, `UPDATE bot_messages SET steer_command_id = $2 WHERE id = $1`, out.ID, steer); err != nil {
			return Message{}, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_messages SET turn_id = $2 WHERE id = $1`, out.ID, out.TurnID); err != nil {
		return Message{}, err
	}
	return out, touchThreadTx(ctx, tx, out)
}

// MarkRead moves the account's read cursor on its bot ref (bot_reads) to the bot's newest message,
// never back, and announces it on the bot's topics when it moved. It answers the cursor.
func (s *Store) MarkRead(ctx context.Context, account int64, ref string) (int64, error) {
	return s.MarkReadUpTo(ctx, account, ref, 0)
}

// MarkReadUpTo moves the account's read cursor on its bot ref to at most upTo (or the bot's newest
// message when upTo is 0), clamped to the bot's newest message and never back. With OwnerMain the cursor
// is the main chat's: a client that read another thread's message (one from before that) moves nothing.
func (s *Store) MarkReadUpTo(ctx context.Context, account int64, ref string, upTo int64) (int64, error) {
	if upTo < 0 {
		return 0, bad("lastReadMessageId must not be negative")
	}
	var cursor int64
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, false)
		if err != nil {
			return err
		}
		if b.OwnerMain && upTo > 0 {
			var beside bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_messages WHERE id = $1 AND bot_id = $2 AND thread_id <> $3::uuid)`,
				upTo, b.ID, b.DefaultThreadID).Scan(&beside); err != nil {
				return err
			}
			if beside {
				return tx.QueryRow(ctx, `SELECT coalesce((SELECT last_read_message_id FROM bot_reads WHERE account_id = $1 AND bot_id = $2), 0)`,
					account, b.ID).Scan(&cursor)
			}
		}
		var moved bool
		if err := tx.QueryRow(ctx, `WITH newest AS (SELECT coalesce(max(id), 0) AS id FROM bot_messages WHERE bot_id = $2),
				target AS (SELECT CASE WHEN $4 > 0 THEN least($4, newest.id) ELSE newest.id END AS id FROM newest),
				old AS (SELECT last_read_message_id FROM bot_reads WHERE account_id = $1 AND bot_id = $2 FOR UPDATE)
			INSERT INTO bot_reads AS r (account_id, bot_id, last_read_message_id, updated_at)
			SELECT $1, $2, target.id, $3 FROM target
			ON CONFLICT (account_id, bot_id) DO UPDATE SET last_read_message_id = greatest(r.last_read_message_id, EXCLUDED.last_read_message_id),
				updated_at = CASE WHEN EXCLUDED.last_read_message_id > r.last_read_message_id THEN EXCLUDED.updated_at ELSE r.updated_at END
			RETURNING r.last_read_message_id, r.last_read_message_id > coalesce((SELECT last_read_message_id FROM old), -1)`,
			account, b.ID, s.now(), upTo).Scan(&cursor, &moved); err != nil {
			return err
		}
		if !moved {
			return nil
		}
		if err := webpush.SettleReads(ctx, tx, account, b.ID, s.now(), false); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.NotificationsTopic(account)); err != nil {
			return err
		}
		return publish(ctx, tx, account, b.ID)
	})
	return cursor, err
}
