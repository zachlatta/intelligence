package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"html/template"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/schedule"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// The bot pages (README, Bots): the roster (/bots), a bot's chat and inspector (/bots/{slug}) and
// a living page's permalink (/bots/{slug}/pages/{name}). They read through the account's
// read-only role (bot_status, bot_threads, bot_messages, bot_files, bot_routine_status,
// bot_routine_firings) and change bots only through /api/bots (bots.ts); the chat stays live
// through GET /api/bots/{id}/stream (bots_stream.go).

//go:embed bots.html
var botsHTML string

var botsTmpl = template.Must(template.New("bots").Funcs(localFuncs).Funcs(template.FuncMap{
	"short": short, "ago": ago, "md": localMarkdown, "inboxAt": inboxAt,
	"plural": func(n int64, one, many string) string {
		if n == 1 {
			return one
		}
		return many
	},
	"has": slices.Contains[[]string],
	// dict passes named values to a nested template: dict "Form" .Form "Bot" .Bot
	"dict": func(kv ...any) map[string]any {
		m := make(map[string]any, len(kv)/2)
		for i := 0; i+1 < len(kv); i += 2 {
			if k, ok := kv[i].(string); ok {
				m[k] = kv[i+1]
			}
		}
		return m
	},
	// trusted is HTML the server rendered itself (localMarkdown: raw HTML escaped, unsafe links dropped)
	"trusted": func(s string) template.HTML { return template.HTML(s) }, //nolint:gosec // only ever given localMarkdown output
	"json": func(v any) string {
		b, _ := json.Marshal(v)
		return string(b)
	},
	"goalDur": func(ms int64) string {
		if ms < 1000 {
			return "0s"
		}
		d := time.Duration(ms) * time.Millisecond
		if d < time.Minute {
			return fmt.Sprintf("%ds", int(d.Seconds()))
		}
		if d < time.Hour {
			return fmt.Sprintf("%dm", int(d.Minutes()))
		}
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	},
	"goalTok": func(n int64) string {
		if n < 1000 {
			return fmt.Sprintf("%d", n)
		}
		if n < 1_000_000 {
			return fmt.Sprintf("%.1fk", float64(n)/1000)
		}
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	},
	"goalCreator": func(c string) string {
		switch c {
		case bot.GoalCreatedByOwner:
			return "You"
		case bot.GoalCreatedByBot:
			return "Self-assigned"
		case bot.GoalCreatedByRoutine:
			return "Routine"
		case bot.GoalCreatedByDelegate:
			return "Delegated"
		default:
			return c
		}
	},
	"goalStatusLabel": func(st string) string {
		switch st {
		case bot.GoalActive:
			return "Working"
		case bot.GoalAuditing:
			return "Auditing"
		case bot.GoalNeedsInput:
			return "Needs input"
		case bot.GoalQueued:
			return "Queued"
		case bot.GoalPaused:
			return "Paused"
		case bot.GoalCompleted:
			return "Completed"
		case bot.GoalCanceled:
			return "Canceled"
		default:
			return st
		}
	},
	"isOpenGoal": func(st string) bool {
		return st == bot.GoalQueued || st == bot.GoalActive || st == bot.GoalAuditing || st == bot.GoalNeedsInput || st == bot.GoalPaused
	},
}).Parse(layoutHTML + botsHTML))

var (
	botIDRe       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	botSlugRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	botPageNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)
)

func renderBots(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := botsTmpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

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

// pdwCapabilityChoices are the PDW capabilities the forms offer: every one of the secret broker's
// (secretbroker.PDWCapabilities; a test holds them equal), the read-only default first and
// skills_write, which no default includes, last.
var pdwCapabilityChoices = []struct{ Key, Label string }{
	{secretbroker.CapPDWRead, "Read PDW data (search, SQL, Intelligence's read tools)"},
	{secretbroker.CapSkillsRead, "Read shared skills"},
	{secretbroker.CapPDWProposeMutation, "Propose PDW changes (each goes through PDW's review)"},
	{secretbroker.CapPDWNotify, "Send notifications"},
	{secretbroker.CapPDWFeedPush, "Push to feeds"},
	{secretbroker.CapZRLBotEmail, "Read and reply in the agents' mailbox"},
	{secretbroker.CapSkillsWrite, "Write shared skills (opt-in: changes every agent's skills)"},
}

// botRow is one bot as bot_status shows it.
type botRow struct {
	ID, Slug, Name, Emoji, Role, Template, Status                   string
	Provider, Model, Thinking, BGProvider, BGModel, BGThinking      string
	ModelGroupID, ModelGroup, BGModelGroupID, BGModelGroup          string
	Runtime, Host, Repo, RepoURL, NotifyPolicy, CreatedBy           string
	ActiveTurnID, ActiveTurnStatus, ActiveTurnHost, ActiveTurnAgent string
	LastMessageRole, LastMessagePreview                             string
	ActiveGoalID, ActiveGoalTitle, ActiveGoalStatus                 string
	ActiveGoalRound, ActiveGoalMaxRounds                            int
	Primary                                                         bool
	PDWCapabilities                                                 []string
	Quiet                                                           bot.QuietHours
	Files, Pages, Threads, QueuedTurns, ActiveRoutines, UnreadCount int64
	OpenGoals                                                       int64
	CreatedAt, UpdatedAt                                            time.Time
	DeletedAt, LastMessageAt                                        *time.Time
}

const botRowColumns = `id::text, slug, name, emoji, role, template, status, provider, model, thinking, bg_provider, bg_model, bg_thinking,
	runtime, host, repo, repo_url, notify_policy, created_by, coalesce(active_turn_id::text, ''), coalesce(active_turn_status, ''),
	coalesce(active_turn_host, ''), coalesce(active_turn_agent_id, ''), coalesce(last_message_role, ''), coalesce(last_message_preview, ''),
	is_primary, pdw_capabilities, quiet_hours, files, pages, threads, queued_turns, active_routines,
	created_at, updated_at, deleted_at, last_message_at, coalesce(model_group_id::text, ''), coalesce(model_group, ''),
	coalesce(bg_model_group_id::text, ''), coalesce(bg_model_group, ''), unread_count,
	coalesce(active_goal_id::text, ''), coalesce(active_goal_title, ''), coalesce(active_goal_status, ''),
	coalesce(active_goal_round, 0), coalesce(active_goal_max_rounds, 0), open_goals`

func scanBotRow(r pgx.CollectableRow) (botRow, error) {
	var b botRow
	var caps, quiet []byte
	err := r.Scan(&b.ID, &b.Slug, &b.Name, &b.Emoji, &b.Role, &b.Template, &b.Status, &b.Provider, &b.Model, &b.Thinking, &b.BGProvider,
		&b.BGModel, &b.BGThinking, &b.Runtime, &b.Host, &b.Repo, &b.RepoURL, &b.NotifyPolicy, &b.CreatedBy, &b.ActiveTurnID,
		&b.ActiveTurnStatus, &b.ActiveTurnHost, &b.ActiveTurnAgent, &b.LastMessageRole, &b.LastMessagePreview, &b.Primary, &caps, &quiet,
		&b.Files, &b.Pages, &b.Threads, &b.QueuedTurns, &b.ActiveRoutines, &b.CreatedAt, &b.UpdatedAt, &b.DeletedAt,
		&b.LastMessageAt, &b.ModelGroupID, &b.ModelGroup, &b.BGModelGroupID, &b.BGModelGroup, &b.UnreadCount,
		&b.ActiveGoalID, &b.ActiveGoalTitle, &b.ActiveGoalStatus, &b.ActiveGoalRound, &b.ActiveGoalMaxRounds, &b.OpenGoals)
	if err != nil {
		return b, err
	}
	_ = json.Unmarshal(caps, &b.PDWCapabilities)
	_ = json.Unmarshal(quiet, &b.Quiet)
	return b, nil
}

// Label is what it is doing, in a word (botTurnLabel).
func (b botRow) Label() string { return botTurnLabel(b.Status, b.ActiveTurnStatus, b.QueuedTurns) }

// Avatar is its emoji, or its name's first letter.
func (b botRow) Avatar() string {
	if b.Emoji != "" {
		return b.Emoji
	}
	for _, r := range b.Name {
		return strings.ToUpper(string(r))
	}
	return "?"
}

// botTones is how many avatar colours the roster has (bots.html's .tone-0 to .tone-7).
const botTones = 8

// Tone is its avatar's colour, one of botTones, the same every time from its slug.
func (b botRow) Tone() int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(b.Slug))
	return int(h.Sum32() % botTones)
}

// inboxTime is how a messaging inbox says when t was: "Just now", "2m", "3h", "Yesterday" or a
// weekday within the week; "" when it was longer ago (inboxAt shows the date). Days are now's.
func inboxTime(now, t time.Time) string {
	t = t.In(now.Location())
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "Just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	y, m, dd := now.Date()
	today := time.Date(y, m, dd, 0, 0, 0, 0, now.Location())
	switch {
	case !t.Before(today):
		return fmt.Sprintf("%dh", int(d.Hours()))
	case !t.Before(today.AddDate(0, 0, -1)):
		return "Yesterday"
	case !t.Before(today.AddDate(0, 0, -6)):
		return t.Weekday().String()
	}
	return ""
}

// inboxAt is inboxTime as a <time> the browser says again in its own days (bots/logic.ts
// inboxTime); older than a week, the date, as localTime's "day" (Jan 2) in the browser's zone.
func inboxAt(now, t time.Time) template.HTML {
	label := inboxTime(now, t)
	if label == "" {
		return template.HTML(strings.Replace(string(localTime(t, "day")), "<time ", "<time data-inbox-time ", 1)) //nolint:gosec // localTime's own markup
	}
	iso := t.UTC().Format(time.RFC3339)
	return template.HTML(`<time datetime="` + iso + `" data-inbox-time title="` + iso + `">` + //nolint:gosec // an RFC 3339 instant and inboxTime's words
		template.HTMLEscapeString(label) + `</time>`)
}

// ModelLabel is how the pages name its foreground model: its model group, or provider/model.
func (b botRow) ModelLabel() string { return modelLabel(b.ModelGroup, b.Provider, b.Model) }

func modelLabel(group, provider, model string) string {
	if group != "" {
		return group
	}
	return provider + "/" + model
}

// FixedModel is its fixed foreground provider/model, or "" when it has none (a group alone).
func (b botRow) FixedModel() string { return fixedModel(b.Provider, b.Model) }

// BGFixedModel is the settings form's background fixed model: empty for a group alone.
func (b botRow) BGFixedModel() string { return fixedModel(b.BGProvider, b.BGModel) }

func fixedModel(provider, model string) string {
	if provider == "" && model == "" {
		return ""
	}
	return provider + "/" + model
}

// Archived: deleted, kept for its history.
func (b botRow) Archived() bool { return b.DeletedAt != nil }

func readBotRows(ctx context.Context, p *pgxpool.Pool, where string, args ...any) ([]botRow, error) {
	rows, err := p.Query(ctx, `SELECT `+botRowColumns+` FROM bot_status `+where, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanBotRow)
}

// modelChoice is a model the hosts report, as provider/model.
type modelChoice struct{ Value, Label string }

// groupChoice is one of the account's model groups.
type groupChoice struct{ ID, Name, Token string }

// botModelGroups are the account's live model groups, Frontier Models first (the default for a
// new bot), then by name.
func botModelGroups(ctx context.Context, p *pgxpool.Pool) ([]groupChoice, error) {
	rows, err := p.Query(ctx, `SELECT id::text, name, token FROM model_groups WHERE deleted_at IS NULL
		ORDER BY token = 'frontier_models_model' DESC, lower(name), token`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (groupChoice, error) {
		var g groupChoice
		return g, r.Scan(&g.ID, &g.Name, &g.Token)
	})
}

// botChoices are what the bot forms offer: the account's hosts and the models they report.
func botChoices(ctx context.Context, p *pgxpool.Pool) (hosts []string, models []modelChoice, err error) {
	rows, err := p.Query(ctx, "SELECT name FROM host_status WHERE NOT archived ORDER BY name")
	if err != nil {
		return nil, nil, err
	}
	if hosts, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return nil, nil, err
	}
	rows, err = p.Query(ctx, `SELECT DISTINCT ON (p.provider, p.id) p.provider, p.id, coalesce(nullif(p.label, ''), p.id)
		FROM provider_models p
		WHERE NOT EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider = p.provider AND NOT ps.enabled)
		ORDER BY p.provider, p.id, p.position`)
	if err != nil {
		return nil, nil, err
	}
	models, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (modelChoice, error) {
		var provider, id, label string
		if err := r.Scan(&provider, &id, &label); err != nil {
			return modelChoice{}, err
		}
		return modelChoice{Value: provider + "/" + id, Label: provider + " · " + label}, nil
	})
	return hosts, models, err
}

type botFormData struct {
	Hosts        []string
	Models       []modelChoice
	Groups       []groupChoice
	Presets      []botPreset
	Capabilities []struct{ Key, Label string }
}

func newBotFormData(ctx context.Context, p *pgxpool.Pool) (botFormData, error) {
	hosts, models, err := botChoices(ctx, p)
	if err != nil {
		return botFormData{}, err
	}
	groups, err := botModelGroups(ctx, p)
	return botFormData{Hosts: hosts, Models: models, Groups: groups, Presets: botPresets, Capabilities: pdwCapabilityChoices}, err
}

// loadBotRoster splits the account's bots (read through its own role) into active, paused and
// archived groups, primary first within active.
func loadBotRoster(ctx context.Context, p *pgxpool.Pool) (active, paused, archived []botRow, hasPrimary bool, err error) {
	all, err := readBotRows(ctx, p, `ORDER BY deleted_at IS NOT NULL, is_primary DESC, coalesce(last_message_at, created_at) DESC, lower(name), slug`)
	if err != nil {
		return nil, nil, nil, false, err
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
		if b.Primary && !b.Archived() {
			hasPrimary = true
		}
	}
	return active, paused, archived, hasPrimary, nil
}

// botsPage is GET /bots: the roster, and the New bot modal.
func botsPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		active, paused, archived, hasPrimary, err := loadBotRoster(ctx, v.pool)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		form, err := newBotFormData(ctx, v.pool)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		renderBots(w, "bots", map[string]any{
			"Version":    cfg.Version,
			"Now":        cfg.Now(),
			"Active":     active,
			"Paused":     paused,
			"Archived":   archived,
			"HasPrimary": hasPrimary,
			"OpenNew":    r.URL.Query().Get("new") == "1",
			"Form":       form,
			"Dictation":  dictationPath(cfg),
		})
	}
}

// botThreadRow is one of a bot's threads, for the thread switcher.
type botThreadRow struct {
	ID, Title     string
	Default       bool
	CreatedAt     time.Time
	LastMessageAt *time.Time
}

// Name is its title, "Main" for an untitled default thread, else "Thread" and its id's first
// characters (a date would need the reader's zone, which an <option> cannot localize).
func (t botThreadRow) Name() string {
	switch {
	case t.Title != "":
		return t.Title
	case t.Default:
		return "Main"
	}
	return "Thread " + t.ID[:min(8, len(t.ID))]
}

// botFileRow is one of a bot's files, as the inspector lists it; Content only for living pages.
type botFileRow struct {
	Path, Origin, UpdatedBy, Content string
	Size, Revision                   int
	UpdatedAt                        time.Time
}

// PageName is a living page's name (pages/<name>.md), else "".
func (f botFileRow) PageName() string { return botPageName(f.Path) }

func botPageName(path string) string {
	name, ok := strings.CutPrefix(path, "pages/")
	if !ok {
		return ""
	}
	name, ok = strings.CutSuffix(name, ".md")
	if !ok || !botPageNameRe.MatchString(name) {
		return ""
	}
	return name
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
	case bot.OriginExternalUntrusted:
		return "external agent (untrusted)"
	case bot.OriginSystem:
		return "template"
	}
	return origin
}

// botRoutineRow is one routine as bot_routine_status shows it, with its newest firings.
type botRoutineRow struct {
	ID, Name, Instructions, Cron, TZ, GateCommand, OverlapPolicy, ModelClass string
	Status, StatusReason, CreatedBy, LastFiringStatus, LastTurnStatus        string
	EverySeconds                                                             *int
	RunAt, NextAt, LastFiredAt                                               *time.Time
	IsolatedSession                                                          bool
	MaxConsecutiveFailures, ConsecutiveFailures                              int
	Fired, Skipped                                                           int64
	Firings                                                                  []botFiringRow
}

// Cadence is when it runs, in words.
func (r botRoutineRow) Cadence() string { return schedule.CadenceText(r.Cron, r.EverySeconds, r.RunAt) }

// EveryText is its interval as the form takes it (90m), or "".
func (r botRoutineRow) EveryText() string {
	if r.EverySeconds == nil {
		return ""
	}
	return (time.Duration(*r.EverySeconds) * time.Second).String()
}

// RunAtISO is its one time, RFC 3339 in UTC, for the form.
func (r botRoutineRow) RunAtISO() string {
	if r.RunAt == nil {
		return ""
	}
	return r.RunAt.UTC().Format(time.RFC3339)
}

// botFiringRow is one row of a routine's firing log.
type botFiringRow struct {
	Kind, Status, Reason, GateSummary, TurnID, TurnStatus, TurnOutcome, FiredBy string
	Slot                                                                        *time.Time
	At                                                                          time.Time
}

// Label tells a firing's kinds apart: a gate that found nothing to do (no model ran), a turn
// started, one that failed, a slot skipped, a gate that failed or is running.
func (f botFiringRow) Label() (string, string) {
	switch f.Status {
	case "gate_skipped":
		return "gate skipped · no model run", "green"
	case "gate_failed":
		return "gate failed", "red"
	case "gating":
		return "gate running", "blue"
	case "skipped":
		return "skipped", "orange"
	}
	switch f.TurnStatus {
	case "failed":
		return "started · turn failed", "red"
	case "canceled":
		return "started · canceled", "orange"
	case "succeeded":
		return "started · done", "green"
	}
	return "started", "blue"
}

// LabelText and LabelColor split Label for the template.
func (f botFiringRow) LabelText() string  { s, _ := f.Label(); return s }
func (f botFiringRow) LabelColor() string { _, c := f.Label(); return c }

// botPageData is what /bots/{slug} shows: the selected bot's chat, its slide-over workspace
// drawer, and the account's live roster for the desktop sidebar.
type botPageData struct {
	Version       string
	Now           time.Time
	Bot           botRow
	Active        []botRow
	Paused        []botRow
	Archived      []botRow
	HasPrimary    bool
	Thread        botThreadRow
	Threads       []botThreadRow
	Messages      []botStreamMessage
	AfterID       int64
	Pages         []botFileRow
	Memory        []botFileRow
	Skills        []botFileRow
	Soul          []botFileRow
	Other         []botFileRow
	Routines      []botRoutineRow
	Goals         []bot.Goal
	ActiveGoal    *botStreamGoal
	OpenGoalCount int
	Form          botFormData
	Dictation     string
}

// loadBotRow is the account's bot ref names: a live bot's slug, or any bot's id.
func loadBotRow(ctx context.Context, p *pgxpool.Pool, ref string) (botRow, bool, error) {
	var where string
	switch {
	case botIDRe.MatchString(ref):
		where = `WHERE id = $1::uuid`
	case botSlugRe.MatchString(ref):
		where = `WHERE slug = $1 AND deleted_at IS NULL`
	default:
		return botRow{}, false, nil
	}
	rows, err := readBotRows(ctx, p, where+` LIMIT 1`, ref)
	if err != nil || len(rows) == 0 {
		return botRow{}, false, err
	}
	return rows[0], true, nil
}

func readBotThreads(ctx context.Context, p *pgxpool.Pool, botID string) ([]botThreadRow, error) {
	rows, err := p.Query(ctx, `SELECT id::text, title, is_default, created_at, last_message_at FROM bot_threads
		WHERE bot_id = $1 AND archived_at IS NULL ORDER BY is_default DESC, coalesce(last_message_at, created_at) DESC LIMIT 100`, botID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (botThreadRow, error) {
		var t botThreadRow
		return t, r.Scan(&t.ID, &t.Title, &t.Default, &t.CreatedAt, &t.LastMessageAt)
	})
}

func readBotFiles(ctx context.Context, p *pgxpool.Pool, botID string) ([]botFileRow, error) {
	rows, err := p.Query(ctx, `SELECT path, origin_class, updated_by, CASE WHEN path LIKE 'pages/%.md' THEN content ELSE '' END,
			size_bytes, revision, updated_at
		FROM bot_files WHERE bot_id = $1 ORDER BY path LIMIT 2000`, botID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (botFileRow, error) {
		var f botFileRow
		return f, r.Scan(&f.Path, &f.Origin, &f.UpdatedBy, &f.Content, &f.Size, &f.Revision, &f.UpdatedAt)
	})
}

func readBotRoutines(ctx context.Context, p *pgxpool.Pool, botID string) ([]botRoutineRow, error) {
	rows, err := p.Query(ctx, `SELECT id::text, name, instructions, coalesce(cron, ''), tz, gate_command, overlap_policy, model_class, status,
			status_reason, created_by, coalesce(last_firing_status, ''), coalesce(last_turn_status, ''), every_seconds, run_at, next_at,
			last_fired_at, isolated_session, max_consecutive_failures, consecutive_failures, fired, skipped
		FROM bot_routine_status WHERE bot_id = $1
		ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'auto_paused' THEN 1 WHEN 'paused' THEN 2 ELSE 3 END, created_at`, botID)
	if err != nil {
		return nil, err
	}
	routines, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (botRoutineRow, error) {
		var x botRoutineRow
		return x, r.Scan(&x.ID, &x.Name, &x.Instructions, &x.Cron, &x.TZ, &x.GateCommand, &x.OverlapPolicy, &x.ModelClass, &x.Status,
			&x.StatusReason, &x.CreatedBy, &x.LastFiringStatus, &x.LastTurnStatus, &x.EverySeconds, &x.RunAt, &x.NextAt, &x.LastFiredAt,
			&x.IsolatedSession, &x.MaxConsecutiveFailures, &x.ConsecutiveFailures, &x.Fired, &x.Skipped)
	})
	if err != nil || len(routines) == 0 {
		return routines, err
	}
	byRoutine := map[string][]botFiringRow{}
	rows, err = p.Query(ctx, `SELECT routine_id::text, kind, status, reason, gate_summary, turn_id, turn_status, turn_outcome, fired_by, slot, at FROM (
			SELECT f.routine_id, f.kind, f.status, f.reason, f.gate_summary, coalesce(f.turn_id::text, '') AS turn_id,
				coalesce(t.status, '') AS turn_status, coalesce(t.outcome, '') AS turn_outcome, f.fired_by, f.slot, f.at,
				row_number() OVER (PARTITION BY f.routine_id ORDER BY f.at DESC, f.id DESC) AS n
			FROM bot_routine_firings f LEFT JOIN bot_turns t ON t.id = f.turn_id
			WHERE f.bot_id = $1) x
		WHERE n <= 20 ORDER BY at DESC`, botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var f botFiringRow
		if err := rows.Scan(&id, &f.Kind, &f.Status, &f.Reason, &f.GateSummary, &f.TurnID, &f.TurnStatus, &f.TurnOutcome, &f.FiredBy, &f.Slot, &f.At); err != nil {
			return nil, err
		}
		byRoutine[id] = append(byRoutine[id], f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range routines {
		routines[i].Firings = byRoutine[routines[i].ID]
	}
	return routines, nil
}

func readBotGoals(ctx context.Context, p *pgxpool.Pool, botID string, limit int) ([]bot.Goal, error) {
	rows, err := p.Query(ctx, `SELECT id::text, account_id, bot_id::text, thread_id::text, title, objective, criteria, status,
			created_by, created_by_bot_id::text, source_turn_id::text, source_routine_id::text,
			round_count, max_rounds, stall_count, stall_limit, audit_done, tokens_used, elapsed_ms,
			last_progress, blocked_reason, pause_reason, audit_summary, next_round_after,
			created_at, updated_at, completed_at
		FROM bot_goals WHERE bot_id = $1::uuid
		ORDER BY CASE status
			WHEN 'active' THEN 0
			WHEN 'auditing' THEN 1
			WHEN 'needs_input' THEN 2
			WHEN 'queued' THEN 3
			WHEN 'paused' THEN 4
			ELSE 5
		END,
		CASE WHEN status = 'queued' THEN extract(epoch FROM created_at) ELSE -extract(epoch FROM updated_at) END
		LIMIT $2`, botID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []bot.Goal{}
	for rows.Next() {
		var g bot.Goal
		if err := rows.Scan(
			&g.ID, &g.Account, &g.BotID, &g.ThreadID, &g.Title, &g.Objective, &g.Criteria, &g.Status,
			&g.CreatedBy, &g.CreatedByBotID, &g.SourceTurnID, &g.SourceRoutineID,
			&g.RoundCount, &g.MaxRounds, &g.StallCount, &g.StallLimit, &g.AuditDone, &g.TokensUsed, &g.ElapsedMs,
			&g.LastProgress, &g.BlockedReason, &g.PauseReason, &g.AuditSummary, &g.NextRoundAfter,
			&g.CreatedAt, &g.UpdatedAt, &g.CompletedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// botPage is GET /bots/{slug} (?thread=): the bot's chat beside its inspector.
func (a *app) botPage(v viewer) http.HandlerFunc {
	cfg := a.cfg
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		b, ok, err := loadBotRow(ctx, v.pool, r.PathValue("slug"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		threads, err := readBotThreads(ctx, v.pool, b.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		want := r.URL.Query().Get("thread")
		i := slices.IndexFunc(threads, func(t botThreadRow) bool {
			if want == "" {
				return t.Default
			}
			return strings.EqualFold(t.ID, want)
		})
		if i < 0 {
			http.NotFound(w, r)
			return
		}
		data := botPageData{Version: cfg.Version, Now: cfg.Now(), Bot: b, Thread: threads[i], Threads: threads, Dictation: dictationPath(cfg)}
		if data.Active, data.Paused, data.Archived, data.HasPrimary, err = loadBotRoster(ctx, v.pool); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if data.Messages, err = a.readBotMessages(ctx, r, v, data.Thread.ID, 0, botStreamTail); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if n := len(data.Messages); n > 0 {
			data.AfterID = data.Messages[n-1].ID
		}
		files, err := readBotFiles(ctx, v.pool, b.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, f := range files {
			switch {
			case f.PageName() != "":
				data.Pages = append(data.Pages, f)
			case f.Path == "SOUL.md" || f.Path == "AGENTS.md":
				data.Soul = append(data.Soul, f)
			case f.Path == "MEMORY.md" || f.Path == "USER.md" || strings.HasPrefix(f.Path, "memory/"):
				data.Memory = append(data.Memory, f)
			case strings.HasPrefix(f.Path, hostclient.BotSkillsDir+"/"):
				data.Skills = append(data.Skills, f)
			default:
				data.Other = append(data.Other, f)
			}
		}
		if data.Routines, err = readBotRoutines(ctx, v.pool, b.ID); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if data.Goals, err = readBotGoals(ctx, v.pool, b.ID, 50); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, g := range data.Goals {
			switch g.Status {
			case bot.GoalQueued, bot.GoalActive, bot.GoalAuditing, bot.GoalNeedsInput, bot.GoalPaused:
				data.OpenGoalCount++
			}
			if data.ActiveGoal == nil && (g.Status == bot.GoalActive || g.Status == bot.GoalAuditing || g.Status == bot.GoalNeedsInput) {
				sg := botStreamGoal{
					ID: g.ID, Title: g.Title, Status: g.Status,
					RoundCount: g.RoundCount, MaxRounds: g.MaxRounds,
					ElapsedMs: g.ElapsedMs, TokensUsed: g.TokensUsed,
					LastProgress: g.LastProgress, BlockedReason: g.BlockedReason,
				}
				data.ActiveGoal = &sg
			}
		}
		if data.Form, err = newBotFormData(ctx, v.pool); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		renderBots(w, "bot", data)
	}
}

// botLivingPage is GET /bots/{slug}/pages/{name}: one living page, on its own.
func botLivingPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		name := r.PathValue("name")
		if !botPageNameRe.MatchString(name) {
			http.NotFound(w, r)
			return
		}
		b, ok, err := loadBotRow(ctx, v.pool, r.PathValue("slug"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		var f botFileRow
		err = v.pool.QueryRow(ctx, `SELECT path, origin_class, updated_by, content, size_bytes, revision, updated_at FROM bot_files
			WHERE bot_id = $1 AND path = $2`, b.ID, "pages/"+name+".md").Scan(&f.Path, &f.Origin, &f.UpdatedBy, &f.Content, &f.Size, &f.Revision, &f.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		renderBots(w, "botlivingpage", map[string]any{"Version": cfg.Version, "Now": cfg.Now(), "Bot": b, "File": f, "Name": name})
	}
}
