package web

import (
	"context"
	"errors"
	"hash/fnv"
	"html/template"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/bot"
)

// What the Bots app's pages and streams (bots_next.go, bots_stream.go) read of a bot, through the
// account's read-only role: bot_status rows, and the presets of the New bot form.

var (
	botIDRe       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	botSlugRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	botPageNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)
)

// botPreset is a starting point the New bot form offers: a stored template, and the emoji and
// role it fills in.
type botPreset struct{ Key, Label, Template, Emoji, Role string }

var botPresets = []botPreset{
	{"blank", "Blank", bot.TemplateBlank, "🤖", ""},
	{"chief-of-staff", "Chief of staff", bot.TemplateChiefOfStaff, "🧭",
		"Keeps track of what matters across my week, follows up without being asked, and tells me only what needs me."},
	{"engineering-manager", "Personal Engineering Manager", bot.TemplateChiefOfStaff, "🧑‍💻",
		"Tracks my code work across repositories: open runs, proposals and reviews. Nudges me on what is stuck and keeps a weekly plan page."},
	{"home-monitor", "Home Monitor", bot.TemplateMonitor, "🏠",
		"Watches my home's sensors and devices and tells me only when something needs attention."},
	{"ops-assistant", "Host / Ops Assistant", bot.TemplateMonitor, "🖥️",
		"Watches my hosts (disk, load, failed services, pending updates), fixes what is safe to fix and reports the rest."},
}

// botRow is what the app shows of one bot, from bot_status.
type botRow struct {
	ID, Slug, Name, Emoji, Role, Status string
	Provider, Model, ModelGroup, Host   string
	ActiveTurnStatus                    string
	LastMessageRole, LastMessagePreview string
	LastMessageSender                   string
	ActiveGoalTitle, ActiveGoalStatus   string
	RunningGoals                        []string // the titles of its active and auditing goals, the oldest first
	WaitingGoalID, WaitingGoalTitle     string
	WaitingGoalThread, WaitingQuestion  string
	Primary, LastMessageFromOwner       bool
	PreferModel                         bool
	QueuedTurns, UnreadCount, OpenGoals int64
	WaitingGoals                        int64
	AvatarShape, AvatarColor            string // as chosen; Look has the rest
	DeletedAt, LastMessageAt            *time.Time
}

// With owner_main it is about the main chat: what goes on in the background is on the bot's own page, and a
// goal's question there is a post (bot_owner_posts), the last message.
const botRowColumns = `id::text, slug, name, emoji, role, status, provider, model, coalesce(model_group, ''), host,
	coalesce(CASE WHEN owner_main THEN main_turn_status ELSE active_turn_status END, ''), coalesce(last_message_role, ''), coalesce(last_message_preview, ''),
	CASE WHEN owner_main THEN '' ELSE coalesce(active_goal_title, '') END, CASE WHEN owner_main THEN '' ELSE coalesce(active_goal_status, '') END,
	is_primary, CASE WHEN owner_main THEN main_queued_turns ELSE queued_turns END, unread_count, open_goals,
	deleted_at, last_message_at, coalesce(last_message_from_owner, false), coalesce(last_message_sender, ''), waiting_goals,
	CASE WHEN EXISTS (SELECT 1 FROM bot_owner_posts p WHERE p.goal_id = waiting_goal_id AND p.status IN ('waiting', 'posted', 'dismissed')) THEN ''
		ELSE coalesce(waiting_goal_id::text, '') END, coalesce(waiting_goal_title, ''), coalesce(waiting_goal_thread_id::text, ''), coalesce(waiting_goal_question, ''), prefer_model, avatar_shape, avatar_color,
	ARRAY(SELECT g.title FROM bot_goals g WHERE g.bot_id = bot_status.id AND NOT owner_main AND g.status IN ('active', 'auditing') ORDER BY g.created_at, g.id)`

func scanBotRow(r pgx.CollectableRow) (botRow, error) {
	var b botRow
	err := r.Scan(&b.ID, &b.Slug, &b.Name, &b.Emoji, &b.Role, &b.Status, &b.Provider, &b.Model, &b.ModelGroup, &b.Host,
		&b.ActiveTurnStatus, &b.LastMessageRole, &b.LastMessagePreview,
		&b.ActiveGoalTitle, &b.ActiveGoalStatus, &b.Primary, &b.QueuedTurns, &b.UnreadCount, &b.OpenGoals,
		&b.DeletedAt, &b.LastMessageAt, &b.LastMessageFromOwner, &b.LastMessageSender, &b.WaitingGoals,
		&b.WaitingGoalID, &b.WaitingGoalTitle, &b.WaitingGoalThread, &b.WaitingQuestion, &b.PreferModel, &b.AvatarShape, &b.AvatarColor, &b.RunningGoals)
	return b, err
}

// Label is what it is doing, in a word (botTurnLabel).
func (b botRow) Label() string { return botTurnLabel(b.Status, b.ActiveTurnStatus, b.QueuedTurns) }

// Look is its character: the shape and colour the pages draw (bot.Look).
func (b botRow) Look() (shape, color string) {
	return bot.Look(b.AvatarShape, b.AvatarColor, b.Slug, b.Primary)
}

// Avatar is its emoji, or its name's first letter: for what draws no character.
func (b botRow) Avatar() string {
	if b.Emoji != "" {
		return b.Emoji
	}
	for _, r := range b.Name {
		return strings.ToUpper(string(r))
	}
	return "?"
}

// botTones is how many avatar colours the roster has (ts/bots_next/ui.tsx has their classes).
const botTones = 8

// Tone is its avatar's colour, one of botTones, the same every time from its slug.
func (b botRow) Tone() int {
	return botToneForSlug(b.Slug)
}

func botToneForSlug(slug string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(slug))
	return int(h.Sum32() % botTones)
}

// ModelLabel is how the pages name its foreground model: the model group it asks first, or
// provider/model.
func (b botRow) ModelLabel() string {
	if b.GroupFirst() {
		return b.ModelGroup
	}
	return b.Provider + "/" + b.Model
}

// GroupFirst: its chat asks a model group first, not only as the backup of its fixed model.
func (b botRow) GroupFirst() bool { return b.ModelGroup != "" && !b.PreferModel }

// Archived: deleted, kept for its history.
func (b botRow) Archived() bool { return b.DeletedAt != nil }

// loadBotRoster splits the account's bots (read through its own role) into active, paused and
// archived groups, primary first within active.
func loadBotRoster(ctx context.Context, p *pgxpool.Pool) (active, paused, archived []botRow, err error) {
	rows, err := p.Query(ctx, `SELECT `+botRowColumns+` FROM bot_status
		ORDER BY deleted_at IS NOT NULL, is_primary DESC, coalesce(last_message_at, created_at) DESC, lower(name), slug`)
	if err != nil {
		return nil, nil, nil, err
	}
	all, err := pgx.CollectRows(rows, scanBotRow)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, b := range all {
		switch {
		case b.Archived():
			archived = append(archived, b)
		case b.Status == bot.StatusPaused:
			paused = append(paused, b)
		default:
			active = append(active, b)
		}
	}
	return active, paused, archived, nil
}

// botFileRow is a living page, one of a bot's files.
type botFileRow struct {
	Path, Origin, UpdatedBy, Content string
	Revision                         int
	UpdatedAt                        time.Time
}

// HTML is a living page's content, rendered.
func (f botFileRow) HTML() template.HTML { return localMarkdown(f.Content) }

// OriginLabel says where its content came from.
func (f botFileRow) OriginLabel() string { return originLabel(f.Origin) }

func originLabel(origin string) string {
	switch origin {
	case bot.OriginOwner:
		return "owner"
	case bot.OriginBot:
		return "bot"
	case bot.OriginRoutine:
		return "routine"
	case bot.OriginReflect:
		return "reflection"
	case bot.OriginExternalUntrusted:
		return "external agent (untrusted)"
	case bot.OriginSystem:
		return "template"
	}
	return origin
}

// findBot is the id and name of the account's bot ref names: a live bot's slug, or any bot's id.
func findBot(ctx context.Context, p *pgxpool.Pool, ref string) (id, name string, ok bool, err error) {
	where := `slug = $1 AND deleted_at IS NULL`
	if botIDRe.MatchString(ref) {
		where = `id = $1::uuid`
	} else if !botSlugRe.MatchString(ref) {
		return "", "", false, nil
	}
	err = p.QueryRow(ctx, `SELECT id::text, name FROM bots WHERE `+where, ref).Scan(&id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	return id, name, err == nil, err
}
