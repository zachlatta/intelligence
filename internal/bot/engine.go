package bot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The execution engine (README, Bots: execution) runs queued turns. Each pass it fires due
// routines (gating those with a gate command), starts the oldest queued turn of every free lane of
// every active bot (lanes.go), follows the host commands it queued, reconciles running turns
// against their agents and transcripts, and settles finished ones (workspace sync, reply notice).

// Engine limits.
const (
	startTTL         = 10 * time.Minute
	collectTTL       = 10 * time.Minute
	gateTTL          = 5 * time.Minute
	defaultSettle    = time.Second      // an agent stays idle this long before its turn is reconciled, so a trailing transcript entry arrives
	doneWaitMax      = 2 * time.Minute  // upper limit settleTurn waits after `bot done` for a still-running agent (Paseo) or container watcher (FinishContainer) to deliver trailing final text, and after a container turn's end for its start's result
	steerGrace       = 10 * time.Second // an agent that got a steered follow-up has this long to pick it up before its turn may end
	steerTTL         = 2 * time.Minute  // a steered follow-up's send_message lives this long
	idlePoll         = time.Second      // how soon a pass looks again at an idle agent whose transcript, or newer status, has not arrived
	agentGoneGrace   = 5 * time.Minute  // a running turn whose agent is missing this long without a break ends (missingFor)
	silentIdleGrace  = 10 * time.Minute // an idle agent that never answered this long ends its turn
	maxSentFileBytes = 12 << 20         // the bot files one bot_turn_start carries
	engineBatch      = 50
	maxHostWhys      = 3 // the hosts whose reasons a turn no host can run gives
)

// ErrNoHost: no host of the account can run the bot's turn now; it stays queued.
var ErrNoHost = &Error{Status: 503, Msg: "no connected host of this account can run the bot's turn"}

// How the errors of a turn that no always-on connected host can run begin, before the fixed model or
// the model group's name; the chat tells them apart by these (web.botStartReason).
const (
	NoHostForModel = "no always-on connected host can run the bot's model "
	NoHostForGroup = NoHostForModel + "group "
)

// ErrContainerV2: the container runtime does not run bots yet.
var ErrContainerV2 = &Error{Status: 501, Msg: "container runtime for bots is wired in V2"}

// Dispatch is the host command a launcher queued.
type Dispatch struct {
	Host      string
	CommandID string
}

// StartSpec starts a turn. ReuseHost is where the bot's warm agent (Args.ReuseAgentID) lives:
// a launcher that places the turn elsewhere clears ReuseAgentID. PickModel, when set, fills
// Args' provider, model, thinking and mode for the host the launcher picked (a model group's
// choice depends on the host); a launcher calls it, in tx, before it queues the start. With fallback
// it settles for the bot's fixed model, if any, when the group (ModelGroup, its name) has none for the
// host; without, it refuses with an *Error, leaving Args as they were, and the launcher rolls back
// what it wrote and may try another host.
type StartSpec struct {
	Account   int64
	Failures  int // the turn's earlier starts that failed: each start of a container has its own
	Bot       Bot
	Now       time.Time
	ReuseHost string
	// Warm: an agent on ReuseHost may go on with the turn. Loaded: it is loaded there, idle or not. AtWork: it is at work there now. GateHost is the host whose
	// gate woke the turn, "" without one. A launcher that chooses among hosts weighs them (placing).
	Warm, Loaded, AtWork bool
	GateHost             string
	Lane                 string // the turn's lane, which runs on one host at a time
	// OnlyHost, when set, is the one host the turn may go to, if it may at all: the lane's last agent goes on there.
	OnlyHost string
	// Placed, when set, completes Args for host, where the turn starts: a launcher calls it once, last before it queues the start.
	Placed func(host string)
	// Session is what a turn in a container goes on with on ReuseHost, when Args.ReuseAgentID has it go on (container_sessions.go).
	Session    *hostclient.BotSessionResume
	Args       *hostclient.BotTurnStartArgs
	ModelGroup string
	PickModel  func(ctx context.Context, tx pgx.Tx, host string, fallback bool) error
	// FirstModels are what to run rather than whatever the group ranks first, best first: each fills Args for
	// host, or refuses with an *Error, leaving them as they were, when that host cannot run it. A
	// launcher tries each on every host it may use before the next, and then PickModel.
	FirstModels []func(ctx context.Context, tx pgx.Tx, host string) error
	// MainFolderBusy: another turn has the bot's main folder. A launcher that cannot give the turn
	// the folder of its own Args.LaneID asks for clears LaneID and, then, refuses it (errFolderBusy).
	MainFolderBusy bool
	// Topic: it is a topic's turn, which has a folder of its own or does not start: in the main one it
	// would hold up the bot's chat.
	Topic bool
	// Before is when it is too late for a host to get the start (a scheduled one-time routine's
	// TooLateAfter; nil: never). One that a host has by then goes on (commands.deliver_by).
	Before *time.Time
}

// pickModel runs s.PickModel for host, if any.
func (s StartSpec) pickModel(ctx context.Context, tx pgx.Tx, host string, fallback bool) error {
	if s.PickModel != nil {
		if err := s.PickModel(ctx, tx, host, fallback); err != nil {
			return err
		}
	}
	if s.Args == nil || s.Args.Provider == "" {
		return nil
	}
	why, err := workflow.FixedModelLimitReason(ctx, tx, s.Account, host, s.Args.Provider, s.Args.Model)
	if err != nil {
		return err
	}
	if why != "" {
		return &Error{Status: 409, Msg: why}
	}
	return nil
}

// firstModel fills s.Args with the first of s.FirstModels that one of hosts can run, and returns that
// host, or "" when there is none.
func (s StartSpec) firstModel(ctx context.Context, tx pgx.Tx, hosts []string) (string, error) {
	for _, fill := range s.FirstModels {
		for _, host := range hosts {
			err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { return fill(ctx, sp, host) }) // a savepoint: a refusal leaves no suggestion
			var refused *Error
			if err == nil {
				return host, nil
			}
			if !errors.As(err, &refused) {
				return "", err
			}
		}
	}
	return "", nil
}

// modelOn fills s.Args with the model of a turn that runs on host whatever it can run.
func (s StartSpec) modelOn(ctx context.Context, tx pgx.Tx, host string) error {
	if found, err := s.firstModel(ctx, tx, []string{host}); err != nil || found != "" {
		return err
	}
	return s.pickModel(ctx, tx, host, true)
}

// ModelSuggester is the model group suggestion engine (workflow.Engine): it chooses a group's
// best eligible provider, model and thinking on a host and records the suggestion in tx.
type ModelSuggester interface {
	SuggestGroupModelTx(ctx context.Context, tx pgx.Tx, account int64, requestedBy string, req workflow.ModelRequest) (workflow.ModelChoice, error)
}

// CollectSpec syncs a finished turn's workspace back, from the host that ran it.
type CollectSpec struct {
	Account int64
	Host    string
	Now     time.Time
	Args    hostclient.BotWorkspaceCollectArgs
}

// GateSpec runs a routine's gate command, preferably on PreferHost: its good host or, before it has one, where the bot's directory is (gatePlace).
type GateSpec struct {
	Account    int64
	Bot        Bot
	Now        time.Time
	PreferHost string
	Stay       bool          // on PreferHost while it is up and allowed, however full (only for bots with keep_host)
	TTL        time.Duration // how long the command waits for the host: gateTTL when 0
	Before     *time.Time    // as StartSpec.Before
	Args       hostclient.BotGateRunArgs
}

// TurnLauncher runs a bot's turns on one runtime: paseo (V1, PaseoLauncher) or container (V2,
// phase 4). Each method queues its work in tx, so it happens only if tx commits.
type TurnLauncher interface {
	StartTurn(ctx context.Context, tx pgx.Tx, s StartSpec) (Dispatch, error)
	CollectWorkspace(ctx context.Context, tx pgx.Tx, s CollectSpec) (Dispatch, error)
	RunGate(ctx context.Context, tx pgx.Tx, s GateSpec) (Dispatch, error)
}

// PaseoLauncher runs turns as Paseo agents on the account's enrolled hosts: bot.host when set, else an always-on
// connected one, and for a turn one that can run the bot's model. Either way only one that may run bots (host_choice.go).
type PaseoLauncher struct {
	Room HostRoom // chooses among the hosts by their room; nil: the bot's last one, then by name
}

// pickHost is the host a bot's work that runs no model goes to, or its own host (pinned) for any.
func (p PaseoLauncher) pickHost(ctx context.Context, tx pgx.Tx, account int64, at placing, now time.Time) (string, error) {
	if pinned := at.bot.Host; pinned != "" {
		var ok, allowed bool
		if err := tx.QueryRow(ctx, `SELECT count(*) > 0, coalesce(bool_and(h.bot_turns_allowed), false) FROM host_keys k JOIN hosts h ON h.name = k.host
			WHERE k.account_id = $1 AND k.host = $2 AND h.archived_at IS NULL`, account, pinned).Scan(&ok, &allowed); err != nil {
			return "", err
		}
		if !ok {
			return "", &Error{Status: 409, Msg: fmt.Sprintf("the bot's host %s is not an enrolled host of this account", pinned)}
		}
		if !allowed {
			return "", noHost(notAllowed(pinned))
		}
		return pinned, nil
	}
	hosts, err := p.hosts(ctx, tx, account, at, now)
	if err != nil {
		return "", err
	}
	return hosts[0], nil
}

// placeTurn picks the host of a turn, and its model there when the bot has a model group: the bot's
// own host, else the first always-on one, best first (hosts), that can run the model to run before asking the group (the
// bot's preferred one, its session's), else the first its group has a model for, else the first that
// has its fixed model.
func (p PaseoLauncher) placeTurn(ctx context.Context, tx pgx.Tx, s StartSpec) (string, error) {
	if s.Bot.Host != "" {
		host, err := p.pickHost(ctx, tx, s.Account, placing{bot: s.Bot}, s.Now)
		if err != nil {
			return "", err
		}
		if s.OnlyHost != "" && host != s.OnlyHost {
			return "", &Error{Status: 409, Msg: "it runs only on " + host}
		}
		return host, s.modelOn(ctx, tx, host)
	}
	at := placing{bot: s.Bot, prefer: s.ReuseHost, warm: s.Warm, agent: s.Warm, loaded: s.Loaded, stay: s.AtWork}
	if s.GateHost != "" && !s.AtWork && !s.Bot.KeepHost {
		there := s.GateHost == s.ReuseHost
		at.prefer, at.warm, at.agent, at.loaded = s.GateHost, true, s.Warm && there, s.Loaded && there
	}
	hosts, err := p.hosts(ctx, tx, s.Account, at, s.Now)
	if err != nil {
		return "", err
	}
	if s.OnlyHost != "" {
		if err := onlyOn(ctx, tx, hosts, s.OnlyHost, s.Now); err != nil {
			return "", err
		}
		hosts = []string{s.OnlyHost}
	}
	if host, err := s.firstModel(ctx, tx, hosts); err != nil || host != "" {
		return host, err
	}
	var whys []string
	if s.PickModel != nil {
		for _, host := range hosts {
			err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { return s.PickModel(ctx, sp, host, false) }) // a savepoint: a host passed over leaves no suggestion
			var refused *Error
			if err == nil {
				return host, nil
			}
			if !errors.As(err, &refused) {
				return "", err
			}
			if len(whys) < maxHostWhys && !slices.Contains(whys, refused.Msg) {
				whys = append(whys, refused.Msg)
			}
		}
	}
	fixed := s.Args.Provider != "" && s.Args.Model != ""
	if fixed {
		capable, err := workflow.HostsWithModel(ctx, tx, hosts, s.Args.Provider, s.Args.Model)
		if err != nil {
			return "", err
		}
		if len(capable) > 0 {
			return capable[0], s.pickModel(ctx, tx, capable[0], true)
		}
	}
	var msg string
	switch model := s.Args.Provider + "/" + s.Args.Model; {
	case s.PickModel == nil:
		msg = NoHostForModel + model + ": choose another model for the bot, or connect a host that has it"
	case fixed:
		msg = NoHostForGroup + fmt.Sprintf("%q or its fixed model %s: %s", s.ModelGroup, model, strings.Join(whys, " "))
	default:
		msg = NoHostForGroup + fmt.Sprintf("%q: %s", s.ModelGroup, strings.Join(whys, " "))
	}
	return "", &Error{Status: 409, Msg: msg}
}

func enqueue(ctx context.Context, tx pgx.Tx, host, kind string, args any, ttl time.Duration, now time.Time) (Dispatch, error) {
	return enqueueBefore(ctx, tx, host, kind, args, ttl, nil, now)
}

// enqueueBefore is enqueue for a command no host is to get from before on (nil: no such time).
func enqueueBefore(ctx context.Context, tx pgx.Tx, host, kind string, args any, ttl time.Duration, before *time.Time, now time.Time) (Dispatch, error) {
	b, err := json.Marshal(args)
	if err != nil {
		return Dispatch{}, err
	}
	c, err := fleet.EnqueueByTx(ctx, tx, host, kind, b, ttl, before, now)
	if err != nil {
		return Dispatch{}, err
	}
	return Dispatch{Host: host, CommandID: c.ID}, nil
}

func (p PaseoLauncher) StartTurn(ctx context.Context, tx pgx.Tx, s StartSpec) (Dispatch, error) {
	host, err := p.placeTurn(ctx, tx, s)
	if err != nil {
		return Dispatch{}, err
	}
	if err := laneFreeFor(ctx, tx, s.Lane, host, s.Now); err != nil {
		return Dispatch{}, err
	}
	if host != s.ReuseHost {
		s.Args.ReuseAgentID = ""
	}
	if s.Args.LaneID != "" {
		lanes, err := hostKeepsLanes(ctx, tx, host)
		if err != nil {
			return Dispatch{}, err
		}
		if !lanes && s.Topic {
			return Dispatch{}, &Error{Status: 409, Msg: "its host cannot run a topic's turn in a folder of its own yet: update Intelligence there"}
		}
		if !lanes { // an older host refuses laneId, and has the bot's main folder only
			s.Args.LaneID = ""
			if s.MainFolderBusy {
				return Dispatch{}, errFolderBusy
			}
		}
	}
	if len(s.Args.KeepFiles) > 0 {
		if ok, err := hostKeepsFiles(ctx, tx, host); err != nil {
			return Dispatch{}, err
		} else if !ok { // an older host refuses the field, and removes no companion file
			s.Args.KeepFiles = nil
		}
	}
	if s.Placed != nil {
		s.Placed(host)
	}
	return enqueueBefore(ctx, tx, host, hostclient.BotTurnStartKind, s.Args, startTTL, s.Before, s.Now)
}

func (PaseoLauncher) CollectWorkspace(ctx context.Context, tx pgx.Tx, s CollectSpec) (Dispatch, error) {
	return enqueue(ctx, tx, s.Host, hostclient.BotWorkspaceCollectKind, s.Args, collectTTL, s.Now)
}

func (p PaseoLauncher) RunGate(ctx context.Context, tx pgx.Tx, s GateSpec) (Dispatch, error) {
	host, err := p.pickHost(ctx, tx, s.Account, placing{bot: s.Bot, prefer: s.PreferHost, warm: true, stay: s.Stay && s.Bot.KeepHost}, s.Now)
	if err != nil {
		return Dispatch{}, err
	}
	if s.Args.LaneID != "" {
		lanes, err := hostKeepsLanes(ctx, tx, host)
		if err != nil {
			return Dispatch{}, err
		}
		if !lanes {
			s.Args.LaneID, s.Args.Files, s.Args.KeepFiles = "", nil, nil
		} else if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT id::text FROM bot_turns WHERE lane_id = $1 AND host = $2 AND own_folder
			ORDER BY started_at DESC LIMIT 1), '')`, s.Args.LaneID, host).Scan(&s.Args.AfterTurn); err != nil {
			return Dispatch{}, err
		}
	}
	if len(s.Args.KeepFiles) > 0 {
		if ok, err := hostKeepsFiles(ctx, tx, host); err != nil {
			return Dispatch{}, err
		} else if !ok {
			s.Args.KeepFiles = nil
		}
	}
	return enqueueBefore(ctx, tx, host, hostclient.BotGateRunKind, s.Args, cmp.Or(s.TTL, gateTTL), s.Before, s.Now)
}

// unwiredContainer is the container runtime until phase 4 gives one.
type unwiredContainer struct{}

func (unwiredContainer) StartTurn(context.Context, pgx.Tx, StartSpec) (Dispatch, error) {
	return Dispatch{}, ErrContainerV2
}
func (unwiredContainer) CollectWorkspace(context.Context, pgx.Tx, CollectSpec) (Dispatch, error) {
	return Dispatch{}, ErrContainerV2
}
func (unwiredContainer) RunGate(context.Context, pgx.Tx, GateSpec) (Dispatch, error) {
	return Dispatch{}, ErrContainerV2
}

// Engine runs bots' turns. Every write it makes is in one transaction with what announces it, so a
// second server replica racing it changes nothing twice (row locks and the one-turn-per-lane index).
type Engine struct {
	Store       *Store
	Paseo       TurnLauncher   // runtime paseo; NewEngine sets PaseoLauncher
	Container   TurnLauncher   // runtime container (phase 4); nil refuses with ErrContainerV2
	Models      ModelSuggester // chooses a model group's model for a turn; nil runs only fixed models
	Settle      time.Duration  // default 1s (gives a trailing transcript entry time to arrive before finalizing)
	TurnTimeout time.Duration  // of a turn with no limit set for it or its bot; 0: by its kind (time_limit.go)
	Logf        func(format string, a ...any)
	// Changes, when set, wakes Run when a host its turns run on reports (an agent went idle), not
	// only at its tick, and wakes TestGate as its command finishes instead of at its next poll.
	Changes Subscriber
	// GateTestWait is how long TestGate waits for the host (DefaultGateTestWait when 0).
	GateTestWait time.Duration
	// HomeZone is the zone of the owner's home and its guests (NOTIFY_TIME_ZONE), which a turn's
	// prompt gives beside the owner's own when the two differ; nil: it gives the owner's alone.
	HomeZone *time.Location
	// PublicURL is the server's address (PUBLIC_URL), for the full links of the live facts; "": it gives paths.
	PublicURL string

	liveFactsTimeout time.Duration // tests can allow more time for live facts

	kick chan struct{}

	wakeMu sync.Mutex
	wakeAt time.Time // the soonest a pass asked for the next one (Store clock); zero: the tick

	missingMu sync.Mutex
	missing   map[string]missingAgent // by turn id (missingFor)
	reported  map[string]reportsInRow // by turn id (reportedSince)
}

// Subscriber wakes a channel after each change to a topic (fleet.Changes).
type Subscriber interface {
	Subscribe(topic string) (wake <-chan struct{}, stop func())
}

// wakeIn asks for the next pass within d (Run honours the soonest such ask of a pass).
func (e *Engine) wakeIn(d time.Duration) {
	at := e.Store.now().Add(max(d, 0))
	e.wakeMu.Lock()
	defer e.wakeMu.Unlock()
	if e.wakeAt.IsZero() || at.Before(e.wakeAt) {
		e.wakeAt = at
	}
}

// nextWake is how soon the last pass asked for the next one; ok false: not before the tick.
func (e *Engine) nextWake() (time.Duration, bool) {
	e.wakeMu.Lock()
	at := e.wakeAt
	e.wakeMu.Unlock()
	if at.IsZero() {
		return 0, false
	}
	return max(at.Sub(e.Store.now()), 0), true
}

func (e *Engine) resetWake() {
	e.wakeMu.Lock()
	e.wakeAt = time.Time{}
	e.wakeMu.Unlock()
}

// NewEngine is an engine for s, which also becomes the gate of s's routines (FireDue).
func NewEngine(s *Store) *Engine {
	e := &Engine{Store: s, Paseo: PaseoLauncher{}, kick: make(chan struct{}, 1)}
	s.Gate = e.gate
	return e
}

func (e *Engine) logf(format string, a ...any) {
	if e.Logf != nil {
		e.Logf(format, a...)
		return
	}
	log.Printf(format, a...)
}

func (e *Engine) launcher(runtime string) TurnLauncher {
	if runtime == RuntimeContainer {
		if e.Container != nil {
			return e.Container
		}
		return unwiredContainer{}
	}
	if e.Paseo != nil {
		return e.Paseo
	}
	return PaseoLauncher{}
}

func (e *Engine) settle() time.Duration {
	if e.Settle > 0 {
		return e.Settle
	}
	return defaultSettle
}

// pending is a Web Push to send once the change that recorded its notice commits.
type pending struct {
	eventID int64
	account int64
	msg     webpush.Message
}

func (s *Store) sendPushes(ctx context.Context, ps []pending) {
	if s.Push == nil {
		return
	}
	for _, p := range ps {
		if _, _, err := s.Push.SendAccount(context.WithoutCancel(ctx), p.account, p.msg); err != nil {
			log.Printf("bot push: %v", err)
		}
	}
}

// linkCardTx is a no-op when notification policy held the notice back.
func (p *pending) linkCardTx(ctx context.Context, tx pgx.Tx, kind, id, post string) error {
	if p == nil {
		return nil
	}
	key, err := webpush.LinkCard(ctx, tx, p.account, p.eventID, kind, id, post)
	p.msg.CardKey = key
	return err
}

// noticeTitle formats a plain-text notice title with the bot's name first.
func noticeTitle(botName, title string) string {
	botName = webpush.PlainTitle(botName)
	title = webpush.PlainTitle(title)
	if botName == "" {
		return title
	}
	if title == "" || strings.EqualFold(title, botName) {
		return botName
	}
	if len(title) > len(botName) && strings.EqualFold(title[:len(botName)], botName) {
		switch title[len(botName)] {
		case ':', ' ', '-', '\t':
			return title
		}
	}
	return botName + ": " + title
}

// noticeTx records a notice of kind for bot b in tx (a row of notices), unless its
// notify policy or quiet hours hold it back, and returns the push to send after commit. It links
// to thread, or to the bot's page for its main chat.
func noticeTx(ctx context.Context, tx pgx.Tx, b Bot, thread, kind, title, body, urgency string, now time.Time) (*pending, error) {
	return noticeMessageTx(ctx, tx, b, thread, 0, kind, title, body, urgency, now)
}

// noticeMessageTx is noticeTx linking directly to msgID (when > 0) inside thread. The details of what a bot
// wrote (SplitDetails) are for the chat.
func noticeMessageTx(ctx context.Context, tx pgx.Tx, b Bot, thread string, msgID int64, kind, title, body, urgency string, now time.Time) (*pending, error) {
	if noticeHeldBackReason(b.NotifyPolicy, b.QuietHours, urgency, now) != "" {
		return nil, nil
	}
	title = clipText(noticeTitle(b.Name, hidePairing(title)), maxNoticeTitle)
	body = clipText(webpush.PlainText(InView(hidePairing(body))), maxNoticeBodyRune)
	url, err := noticeURLTx(ctx, tx, b, thread, msgID)
	if err != nil {
		return nil, err
	}
	eventUrgency := urgency
	alertLevel := ""
	if urgency == UrgencyEmergency {
		eventUrgency = UrgencyUrgent
		alertLevel = webpush.AlertLevelEmergency
	}
	eventID, err := webpush.RecordEvent(ctx, tx, b.Account, webpush.NotificationEvent{Kind: kind, BotID: b.ID,
		ConversationTitle: b.Name, Title: title, Body: body, URL: url, Tag: "bot-" + b.ID, Urgency: eventUrgency, AlertLevel: alertLevel, CreatedAt: now, MessageID: msgID})
	if err != nil {
		return nil, err
	}
	return &pending{eventID: eventID, account: b.Account, msg: webpush.Message{Title: title, Body: body, URL: url, Tag: "bot-" + b.ID,
		SuppressAndroidBrowserIfSSE: true}}, nil
}

func turnMessageIDTx(ctx context.Context, tx pgx.Tx, turnID string) int64 {
	if turnID == "" {
		return 0
	}
	var id int64
	_ = tx.QueryRow(ctx, `SELECT coalesce(
		(SELECT id FROM bot_messages WHERE turn_id = $1 AND role = 'bot' AND NOT ack ORDER BY id DESC LIMIT 1),
		(SELECT coalesce(trigger_message_id, 0) FROM bot_turns WHERE id = $1),
		0)`, turnID).Scan(&id)
	return id
}

func clipText(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// turnNoticeTx is noticeTx for a notice of turn turnID, which sends at most notifyLimitPerRun: it
// counts this one, or sends nothing once the turn has sent its own. It links to the turn's latest
// bot message (or trigger message if none was posted).
func turnNoticeTx(ctx context.Context, tx pgx.Tx, b Bot, turnID, thread, kind, title, body string, now time.Time) (*pending, error) {
	return turnNoticeMessageTx(ctx, tx, b, turnID, thread, 0, kind, title, body, now)
}

func turnNoticeMessageTx(ctx context.Context, tx pgx.Tx, b Bot, turnID, thread string, msgID int64, kind, title, body string, now time.Time) (*pending, error) {
	var sent int
	if err := tx.QueryRow(ctx, `SELECT notify_count FROM bot_turns WHERE id = $1`, turnID).Scan(&sent); err != nil {
		return nil, err
	}
	if sent >= notifyLimitPerRun {
		return nil, nil
	}
	if msgID == 0 {
		msgID = turnMessageIDTx(ctx, tx, turnID)
	}
	p, err := noticeMessageTx(ctx, tx, b, thread, msgID, kind, title, body, UrgencyNormal, now)
	if err != nil || p == nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE bot_turns SET notify_count = notify_count + 1 WHERE id = $1`, turnID)
	return p, err
}

// routineFailedTx counts a failed turn (or gate) of routine id; at its limit the routine pauses
// itself (auto_paused) and the owner hears of it once, unless turnID (empty for a gate) already
// sent a notice. pausedNow is true only when this call transitioned the routine to auto_paused.
func routineFailedTx(ctx context.Context, tx pgx.Tx, id, turnID string, firing int64, now time.Time) (pausedNow bool, p *pending, err error) {
	var before, after, name, botID string
	var account int64
	var failures int
	err = tx.QueryRow(ctx, `WITH old AS (SELECT status FROM bot_routines WHERE id = $1 FOR UPDATE)
		UPDATE bot_routines r SET consecutive_failures = r.consecutive_failures + 1,
			status = CASE WHEN r.status = 'active' AND r.max_consecutive_failures > 0 AND r.consecutive_failures + 1 >= r.max_consecutive_failures
				THEN 'auto_paused' ELSE r.status END,
			status_reason = CASE WHEN r.status = 'active' AND r.max_consecutive_failures > 0 AND r.consecutive_failures + 1 >= r.max_consecutive_failures
				THEN 'paused after ' || (r.consecutive_failures + 1) || ' failed turns in a row' ELSE r.status_reason END,
			next_at = CASE WHEN r.status = 'active' AND r.max_consecutive_failures > 0 AND r.consecutive_failures + 1 >= r.max_consecutive_failures
				THEN NULL ELSE r.next_at END,
			pause_alerted_at = CASE WHEN r.status = 'active' AND r.max_consecutive_failures > 0 AND r.consecutive_failures + 1 >= r.max_consecutive_failures
				THEN NULL ELSE r.pause_alerted_at END,
			updated_at = $2
		FROM old WHERE r.id = $1
		RETURNING old.status, r.status, r.name, r.bot_id::text, r.account_id, r.consecutive_failures`, id, now).
		Scan(&before, &after, &name, &botID, &account, &failures)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil || before == after || after != RoutineAutoPaused {
		return false, nil, err
	}
	if err := auditRoutineMove(ctx, tx, id, before, false, now); err != nil {
		return true, nil, err
	}
	if err := routineNoticeSource(ctx, tx, id, turnID, firing); err != nil {
		return true, nil, err
	}
	if turnID != "" {
		var sent int
		if err := tx.QueryRow(ctx, `SELECT notify_count FROM bot_turns WHERE id = $1`, turnID).Scan(&sent); err != nil {
			return true, nil, err
		}
		if sent > 0 {
			if err := recordRoutineNotice(ctx, tx, id, "pause", "covered", nil, now); err != nil {
				return true, nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_routines SET pause_alerted_at = $2 WHERE id = $1`, id, now); err != nil {
				return true, nil, err
			}
			return true, nil, nil
		}
	}
	p, err = tryRoutinePausedAlertTx(ctx, tx, account, id, botID, name, failures, UrgencyNormal, now)
	if err != nil || p == nil {
		return true, p, err
	}
	if turnID != "" {
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET notify_count = notify_count + 1 WHERE id = $1`, turnID); err != nil {
			return true, nil, err
		}
	}
	return true, p, nil
}

// failTurnTx ends turn id as failed with why, counting it against its routine.
func failTurnTx(ctx context.Context, tx pgx.Tx, account int64, id, why string, now time.Time) (*pending, error) {
	var botID string
	err := tx.QueryRow(ctx, `UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = $2, finished_at = $3
		WHERE id = $1 AND status IN ('queued', 'starting', 'running') RETURNING bot_id::text`,
		id, clipText(why, maxSummaryBytes/4), now).Scan(&botID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := publish(ctx, tx, account, botID); err != nil {
		return nil, err
	}
	t, err := lockTurn(ctx, tx, account, id)
	if err != nil {
		return nil, err
	}
	return finishFailedRetryNoticeTx(ctx, tx, account, t, why, false, now)
}

// inTx runs fn in a transaction and sends the pushes it recorded once it commits.
func (e *Engine) inTx(ctx context.Context, fn func(tx pgx.Tx, now time.Time) ([]pending, error)) error {
	var out []pending
	err := pgx.BeginFunc(ctx, e.Store.DB, func(tx pgx.Tx) error {
		var err error
		out, err = fn(tx, e.Store.now())
		return err
	})
	// A skipped request lock is not a successful delivery. BeginFunc
	// has rolled back the settlement or command so the next pass tries
	// it again. Do not publish any pushes collected by that attempt.
	if errors.Is(err, errRecoveryBusy) {
		return nil
	}
	if err == nil {
		e.Store.sendPushes(ctx, out)
	}
	return err
}

func addPending(ps []pending, p *pending) []pending {
	if p != nil {
		ps = append(ps, *p)
	}
	return ps
}

// sentFileOrder is the order a turn's files are sent in, up to a sendRoom: what the bot is and keeps
// (its files at the top, each SKILL.md, state) first, and companion skill files last.
const sentFileOrder = `CASE WHEN path !~ '/' OR path LIKE 'state/%' OR path ~ '^` + hostclient.BotSkillsDir + `/[^/]+/SKILL[.]md$' THEN 0
	WHEN path LIKE '` + hostclient.BotSkillsDir + `/%' THEN 2 ELSE 1 END, path`

// sendRoom is how many more bot files, and bytes of them, a command to a host takes.
type sendRoom struct{ files, bytes int }

// take reports whether content still fits, and if so counts it.
func (r *sendRoom) take(content string) bool {
	if r.files < 1 || len(content) > r.bytes {
		return false
	}
	r.files--
	r.bytes -= len(content)
	return true
}

// hostKeepsFiles reports whether host takes keepFiles (bot_keep_files of hosts.features).
func hostKeepsFiles(ctx context.Context, tx pgx.Tx, host string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT 'bot_keep_files' = ANY (features) FROM hosts WHERE name = $1), false)`, host).Scan(&ok)
	return ok, err
}

// sentFile is one of a bot's files, with its SHA-256, as a turn's start may send it.
type sentFile struct {
	hostclient.BotFile
	sum string
}

// startTurnWith is startTurn with the live facts read for the turn (live_facts.go): nil asks for them, with
// errWantsLiveFacts, when the turn starts now and needs them.
func (e *Engine) startTurnWith(ctx context.Context, account int64, id string, facts *liveFacts) error {
	return e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		var botID, lane, gateSum string
		var gateData []byte
		var scheduled bool
		if err := tx.QueryRow(ctx, `SELECT bot_id::text, lane_id::text, gate_summary, gate_data, created_by = 'scheduler' FROM bot_turns WHERE id = $1`, id).
			Scan(&botID, &lane, &gateSum, &gateData, &scheduled); err != nil {
			return nil, err
		}
		b, err := loadBot(ctx, tx, account, botID, true) // serializes starts of one bot: the checks below hold until this commits
		if err != nil {
			return nil, err
		}
		t, err := lockTurn(ctx, tx, account, id)
		if err != nil || t.Status != TurnQueued || b.Status != StatusActive || t.StartRetryAt != nil && t.StartRetryAt.After(now) {
			return nil, err
		}
		if t.Kind == "routine" && t.RoutineID == nil {
			// removed since it was first started, and it is to be tried again: nothing says what to do
			if err := cancelRemovedTx(ctx, tx, `id = $1`, t.ID, routineGone, now); err != nil {
				return nil, err
			}
			return nil, publish(ctx, tx, account, b.ID)
		}
		var before *time.Time // when it is too late to start it
		decision, err := decisionWakeTx(ctx, tx, t)
		if err != nil {
			return nil, err
		}
		if decision {
			before, err = decisionDeadlineTx(ctx, tx, t, now)
			if err != nil {
				return nil, err
			}
			if before == nil {
				if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status='canceled',outcome='canceled',finished_at=$2,canceled_by='system' WHERE id=$1`, id, now); err != nil {
					return nil, err
				}
				return nil, publish(ctx, tx, account, b.ID)
			}
		}
		if scheduled && t.RoutineID != nil {
			// Read with no lock: what fires a routine locks it before its bot, which is locked here. Only one that
			// is to expire is locked, and read again: it may have changed since.
			read := `SELECT ` + routineColumns + ` FROM bot_routines WHERE id = $1`
			r, err := scanRoutine(tx.QueryRow(ctx, read, *t.RoutineID))
			if err == nil && r.tooLateAt(now) {
				r, err = scanRoutine(tx.QueryRow(ctx, read+` FOR UPDATE`, *t.RoutineID))
			}
			if err != nil {
				return nil, err
			}
			if r.tooLateAt(now) { // since FireDue looked
				x, err := expireRoutineTx(ctx, tx, account, r, t.ID, now)
				if err != nil {
					return nil, err
				}
				return nil, wakeForExpiredTx(ctx, tx, account, b.ID, []expired{x}, now)
			}
			before = r.deadline()
		}
		var topic *TopicPrompt
		if t.Kind == KindComms {
			var dropped bool
			if topic, dropped, err = topicForTurnTx(ctx, tx, account, b, t, now); err != nil || dropped {
				return nil, err
			}
		}
		away, err := awayHost(ctx, tx, b, t)
		if err != nil {
			return nil, err
		}
		wait, mainBusy, err := e.mustWait(ctx, tx, b, t, lane, away != "", now)
		if err != nil || wait {
			return nil, err
		}
		if away != "" {
			if ok, err := mayRunBots(ctx, tx, away); err != nil {
				return nil, err
			} else if !ok {
				return nil, waitsForHostTx(ctx, tx, account, t, notAllowed(away), now)
			}
			var refused *Error
			if err := checkRoutineHost(ctx, tx, b, away); errors.As(err, &refused) {
				p, ferr := startFailedTx(ctx, tx, account, t.ID, startFailure{why: refused.Msg, certain: true}, now)
				return addPending(nil, p), ferr
			} else if err != nil {
				return nil, err
			}
			if off, err := hostOff(ctx, tx, away, now); err != nil {
				return nil, err
			} else if off != "" {
				return nil, waitsForHostTx(ctx, tx, account, t, off, now)
			}
		}
		// a topic's turn, or an away one, runs beside the bot's own work, so it always has a folder of its own
		ownFolder := b.ownFolder(lane) || t.Kind == KindComms && b.Runtime == RuntimePaseo || away != ""
		if !ownFolder && b.Runtime == RuntimePaseo && mainBusy {
			return nil, waitsItsTurnTx(ctx, tx, t.ID, now)
		}
		if topic != nil {
			if err := joinTopicTurnsTx(ctx, tx, t, now); err != nil {
				return nil, err
			}
			if topic.Direct, err = directMessagesTx(ctx, tx, b, t.ID); err != nil {
				return nil, err
			}
		}
		in := PromptInput{Bot: b, Turn: t, Topic: topic, Files: map[string]string{}, GateSum: gateSum, GateData: gateData, Scheduled: scheduled, Now: now, HomeZone: e.HomeZone, AwayHost: away}
		if in.OwnerZone, err = ownerZone(ctx, tx, account); err != nil {
			return nil, err
		}
		if in.Others, err = otherTurns(ctx, tx, b.ID, t.ID); err != nil {
			return nil, err
		}
		if b.Primary {
			rrows, err := tx.Query(ctx, `SELECT slug, name, role, status, is_primary, coalesce(active_turn_status, ''), active_routines
				FROM bot_status WHERE account_id = $1 AND deleted_at IS NULL ORDER BY is_primary DESC, lower(name), slug`, account)
			if err != nil {
				return nil, err
			}
			in.Roster, err = pgx.CollectRows(rrows, func(r pgx.CollectableRow) (RosterEntry, error) {
				var e RosterEntry
				return e, r.Scan(&e.Slug, &e.Name, &e.Role, &e.Status, &e.Primary, &e.ActiveTurnStatus, &e.ActiveRoutines)
			})
			if err != nil {
				return nil, err
			}
		}
		args := hostclient.BotTurnStartArgs{BotID: b.ID, TurnID: t.ID, Title: "Bot " + b.Name,
			Labels: map[string]string{"intelligence.bot-slug": b.Slug, hostclient.BotTurnKindLabel: t.Kind}}
		rows, err := tx.Query(ctx, `SELECT path, content, sha256 FROM bot_files WHERE bot_id = $1 ORDER BY `+sentFileOrder, b.ID)
		if err != nil {
			return nil, err
		}
		var files []sentFile
		for rows.Next() {
			var f sentFile
			if err := rows.Scan(&f.Path, &f.Content, &f.sum); err != nil {
				rows.Close()
				return nil, err
			}
			in.Files[f.Path] = f.Content
			files = append(files, f)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if t.Kind == "message" || t.Kind == "goal" {
			mrows, err := tx.Query(ctx, `SELECT id, origin_class, author, `+inputBodySQL+`, created_at, coalesce(answer_to_message_id, 0), coalesce(copy_of_message_id, 0),
					coalesce((SELECT p.title FROM bot_owner_posts p WHERE p.answer_message_id IN (m.id, m.copy_of_message_id) ORDER BY p.created_at DESC LIMIT 1), '')
				FROM bot_messages m WHERE turn_id = $1 AND role = 'user' AND `+messageInputSQL+` ORDER BY id`, t.ID)
			if err != nil {
				return nil, err
			}
			in.Messages, err = pgx.CollectRows(mrows, func(r pgx.CollectableRow) (Message, error) {
				var m Message
				return m, r.Scan(&m.ID, &m.Origin, &m.Author, &m.Body, &m.CreatedAt, &m.answerTo, &m.copyOf, &m.passedOn)
			})
			if err != nil {
				return nil, err
			}
			if t.Kind == "message" {
				if len(in.Messages) == 0 {
					// Cancel only when the filter removed all input. A turn
					// without any message rows has no withdrawn instruction.
					tag, err := tx.Exec(ctx, `UPDATE bot_turns SET status='canceled',outcome='canceled',finished_at=$2,
						canceled_by='system',start_retry_at=NULL WHERE id=$1 AND EXISTS (
							SELECT 1 FROM bot_messages WHERE turn_id=$1 AND role='user')`, t.ID, now)
					if err != nil {
						return nil, err
					}
					if tag.RowsAffected() != 0 {
						return nil, publish(ctx, tx, account, b.ID)
					}
				}
				// A withdrawal can land after queueing but before dispatch.
				if (t.FromOwner || hasOwnerMessage(in.Messages)) && !slices.ContainsFunc(in.Messages, func(m Message) bool {
					return m.Origin == OriginOwner && m.ID == t.AskedMessageID || m.copyOf != 0 && m.copyOf == t.AskedMessageID
				}) {
					if err := refreshQuestionTx(ctx, tx, &t); err != nil {
						return nil, err
					}
					in.Turn = t
				}
			}
			// A new agent knows nothing of the thread: its prompt carries the thread's recent
			// conversation (a warm agent gets the turn prompt alone, and has it already).
			if in.History, err = threadHistory(ctx, tx, b, t); err != nil {
				return nil, err
			}
			if t.Kind == "message" && hasOwnerMessage(in.Messages) {
				if in.FirstOwnerTurn, err = firstOwnerTurnTx(ctx, tx, b.ID, t.ID); err != nil {
					return nil, err
				}
			}
		}
		if wants, err := wantsLiveFactsTx(ctx, tx, b, t, in.Messages); err != nil {
			return nil, err
		} else if wants && facts == nil {
			return nil, errWantsLiveFacts
		} else if wants {
			in.LiveFacts = facts.text(in.OwnerZone)
		}
		ownerStop := len(in.Messages) == 1 && in.Messages[0].Origin == OriginSystem && in.Messages[0].Author == ownerCancelAuthor
		if !decision && !ownerStop && t.Kind != KindReflect {
			if in.OpenRequests, err = openRequestsTx(ctx, tx, b, t); err != nil {
				return nil, err
			}
		}
		if t.Kind == KindReflect {
			args.IsolatedSession = true // it takes no session, and leaves none to go on with
			if in.Reflect, err = loadReflectDigest(ctx, tx, b); err != nil {
				return nil, err
			}
		} else {
			// Prevent duplicate self-created goals. Reflections cannot create goals
			// and should only see progress in their quoted, time-scoped digest.
			ogRows, err := tx.Query(ctx, `SELECT `+goalColumns+` FROM bot_goals
				WHERE account_id = $1 AND bot_id = $2::uuid AND status IN ('active', 'auditing', 'needs_input', 'queued', 'paused')
				ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'auditing' THEN 1 WHEN 'needs_input' THEN 2 WHEN 'queued' THEN 3 ELSE 4 END, created_at
				LIMIT 10`, account, b.ID)
			if err != nil {
				return nil, err
			}
			for ogRows.Next() {
				g, err := scanGoal(ogRows)
				if err != nil {
					ogRows.Close()
					return nil, err
				}
				in.OpenGoals = append(in.OpenGoals, g)
			}
			ogRows.Close()
			if err := ogRows.Err(); err != nil {
				return nil, err
			}
		}
		if t.GoalID != nil {
			g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE id = $1::uuid`, *t.GoalID))
			if err == nil {
				if g.Status != GoalActive && g.Status != GoalAuditing {
					if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', outcome = 'canceled', finished_at = $2 WHERE id = $1`, t.ID, now); err != nil {
						return nil, err
					}
					return nil, publish(ctx, tx, account, b.ID)
				}
				in.Goal = &g
				in.GoalEvents, err = loadGoalEventsTx(ctx, tx, g.ID, 12)
				if err != nil {
					return nil, err
				}
			} else if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
		}
		if t.RetryOfTurnID != nil {
			var prevErr string
			var prevReplied bool
			if err := tx.QueryRow(ctx, `SELECT error, replied OR kind = 'comms' AND EXISTS (SELECT 1 FROM comms_messages c WHERE c.turn_id = t.id AND c.sender_type = 'bot') FROM bot_turns t WHERE id = $1::uuid`, *t.RetryOfTurnID).Scan(&prevErr, &prevReplied); err == nil {
				in.RetryOf = &RetryContext{TurnID: *t.RetryOfTurnID, Error: prevErr, Replied: prevReplied}
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		}
		if t.RoutineID != nil {
			r, err := scanRoutine(tx.QueryRow(ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE id = $1`, *t.RoutineID))
			if err == nil {
				in.Routine = &r
				args.IsolatedSession = r.IsolatedSession
			} else if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
		}
		if in.Conflicts, err = tellConflicts(ctx, tx, b.ID, t.ID); err != nil {
			return nil, err
		}
		if in.Unsaved, err = tellUnsaved(ctx, tx, b.ID, t.ID); err != nil {
			return nil, err
		}
		if !decision && !ownerStop && t.Kind != KindReflect && !args.IsolatedSession { // whose session does not last
			if in.GiverNotices, err = giverNoticesTx(ctx, tx, b); err != nil {
				return nil, err
			}
		}
		if !decision { // which has a deadline
			if in.IdleTopics, err = idleTopicsTx(ctx, tx, account, b, t, cmp.Or(in.OwnerZone, e.HomeZone, time.UTC), now); err != nil {
				return nil, err
			}
		}
		fixed, group, groupName, prefer := turnModel{b.Provider, b.Model, b.Thinking}, b.ModelGroupID, b.ModelGroup, b.PreferModel
		if t.ModelClass == "background" {
			group, groupName, prefer = b.BGModelGroupID, b.BGModelGroup, b.BGPreferModel
			if b.BGProvider != "" && b.BGModel != "" || group != "" {
				fixed = turnModel{b.BGProvider, b.BGModel, b.BGThinking}
			}
		}
		fixed.fill(&args)
		// The warm agent a turn continues: a chat turn, its thread's last chat turn's (so a routine,
		// on another model or not, never takes a thread's agent away from it); a routine that is not
		// isolated, its own last turn's. No lane takes another's: both may be at work at once.
		var prevTurn, prevAgent, prevHost, prevProvider, prevModel, prevRulesHash, prevOwnerRulesHash, prevAgentStatus string
		var prevBeganAt, prevLastAt time.Time
		var prevSeen *int64
		var prevStopped bool // its last turn ended by stopping it (finished.go): the stop could reach the next turn's work
		var prevBaseJSON, prevWroteJSON, prevEndJSON []byte
		warm := `SELECT t.id::text, t.agent_id, t.host, t.provider, t.model, t.prompt_rules_hash, t.owner_rules_hash, t.base_files, t.written_files,
				coalesce(t.end_files, 'null'::jsonb), coalesce(a.status, ''), coalesce(t.finished_at, t.created_at), coalesce(t.started_at, t.created_at),
				coalesce(t.note_from_id, t.main_seen_id), EXISTS (SELECT 1 FROM commands c WHERE c.host = t.host AND c.kind = 'cancel_agent'
					AND c.args->>'agentId' = t.agent_id AND c.created_at = t.finished_at)
			FROM bot_turns t LEFT JOIN agents a ON a.host = t.host AND a.id = t.agent_id
			WHERE t.id = (SELECT p.id FROM bot_turns p WHERE p.bot_id = $1 AND ` + b.warmFrom(lane) + ` AND p.agent_id <> '' AND p.status = 'succeeded'
				AND NOT p.isolated_session AND p.runtime = $2 ORDER BY p.finished_at DESC LIMIT 1)`
		err = tx.QueryRow(ctx, warm, b.ID, b.Runtime).Scan(&prevTurn, &prevAgent, &prevHost, &prevProvider, &prevModel, &prevRulesHash, &prevOwnerRulesHash, &prevBaseJSON, &prevWroteJSON, &prevEndJSON, &prevAgentStatus, &prevLastAt, &prevBeganAt, &prevSeen, &prevStopped)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		rulesHash := SharedRulesHash(b)
		// Require a recorded matching rules hash so pre-migration sessions without one start
		// fresh once with a handoff instead of continuing on unknown older rules.
		rulesMatch := prevRulesHash != "" && prevRulesHash == rulesHash
		// Non-isolated routines keep their prior behavior: an idle-closed routine agent starts a
		// fresh session instead of growing one endless session.
		routineClosed := t.Kind != "message" && t.Kind != "goal" && prevAgentStatus == "closed"
		// Whether the turn may continue prevAgent, if its host, provider and model stay the same.
		mayContinue := !args.IsolatedSession && t.RetryOfTurnID == nil && prevAgent != "" && rulesMatch && !routineClosed && !prevStopped
		// A warm agent whose context has grown large is left here, between turns (rotate.go). The new
		// session is told what it did, whatever the turn's kind, and does not keep to its model.
		var tooLarge, replaced, replacedHost string
		if mayContinue && b.Runtime == RuntimePaseo {
			if tooLarge, err = contextBreakTx(ctx, tx, prevHost, prevAgent, now); err != nil {
				return nil, err
			}
		}
		var kept *hostclient.BotSessionResume
		var keptBreak string // why a turn in a container goes on with none, though its lane has had one
		if b.Runtime == RuntimeContainer {
			if kept, keptBreak, err = keptSessionTx(ctx, tx, b, lane, prevTurn, t, now); err != nil {
				return nil, err
			}
			mayContinue = mayContinue && kept != nil
		}
		var hadPriorSession bool
		chat := (t.Kind == "message" || t.Kind == "goal") && !args.IsolatedSession
		if chat {
			if in.Missed, err = missedMessages(ctx, tx, t.ThreadID, prevAgent, in.History); err != nil {
				return nil, err
			}
		}
		// What a routine's last session did, and the host that is on: it is told that only on another (spec.Placed),
		// or when it leaves that session for its size.
		var routineHandoff, sessionHost string
		largeContainer := !args.IsolatedSession && (keptBreak == breakHighContextIdle || keptBreak == breakHighContextSustained)
		if routine := t.Kind == "routine" && !args.IsolatedSession; chat || routine || tooLarge != "" || largeContainer {
			// Build the new-session handoff from the lane's most recent session that did useful
			// work, skipping newer failed attempts that did none (and noting them in the handoff).
			handoff, on, of, err := loadLaneHandoff(ctx, tx, b, lane)
			if err != nil {
				return nil, err
			}
			if routine {
				routineHandoff, sessionHost = handoff, on
			}
			if tooLarge != "" {
				ready := handoff != "" && of == prevAgent && on == prevHost
				if ready {
					if ready, err = lastTurnHeardTx(ctx, tx, prevHost, prevAgent); err != nil {
						return nil, err
					}
				}
				if ready {
					mayContinue, replaced, replacedHost = false, prevAgent, prevHost
				} else { // it would leave what the session knows behind: go on with it, and look again next time
					tooLarge = ""
				}
			}
			if chat || tooLarge != "" || largeContainer {
				in.Handoff, hadPriorSession = handoff, on != ""
			}
		}
		about, err := ownerRulesOf(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		curOwnerRulesHash := ownerRulesHash(about.Content)
		in.OwnerRules = about.Content
		if b.Primary {
			if in.ProfileNotes, in.ProfileNotesMore, err = pendingProfileNotesTx(ctx, tx, account); err != nil {
				return nil, err
			}
		} else if steward, err := hasStewardTx(ctx, tx, account); err != nil {
			return nil, err
		} else {
			in.NoSteward = !steward
		}
		in.Provider = args.Provider
		if t.Kind != KindReflect { // which works for neither side, and has the owner's words in its digest
			if in.Other, err = loadOtherSide(ctx, tx, b, t, lane, false, nil, now, now, now); err != nil {
				return nil, err
			}
			if in.Steps, err = stepNotesTx(ctx, tx, b, t, false, now); err != nil {
				return nil, err
			}
		}
		prompt := BuildPrompt
		if decision {
			prompt = decisionPrompt
		}
		system, turn := prompt(in)
		args.Prompt, args.TurnPrompt = system+"\n"+turn, turn
		if ownFolder {
			args.LaneID = lane
		}
		// The files the turn attaches go to the host in the same frame, base64: the bot files
		// sent make room for them (a reference that is not the account's is the queue's to refuse).
		attached, err := attachmentBytes(ctx, tx, account, attachmentIDs(turn))
		if be := (*Error)(nil); errors.As(err, &be) {
			attached = 0
		} else if err != nil {
			return nil, err
		}
		base := map[string]string{}
		curAll := map[string]string{}
		room := sendRoom{hostclient.BotMaxFiles, maxSentFileBytes - (attached+2)/3*4}
		for _, f := range files {
			if hostclient.BotFilePath(f.Path) != nil {
				continue
			}
			// Track every valid bot file in curAll even if omitted from args.Files for budget,
			// so a file left out because of a large attachment is never reported as "deleted".
			curAll[f.Path] = f.sum
			if !room.take(f.Content) {
				if hostclient.BotSkillCompanion(f.Path) && b.Runtime == RuntimePaseo {
					args.KeepFiles = append(args.KeepFiles, f.Path)
				}
				continue
			}
			args.Files = append(args.Files, f.BotFile)
			base[f.Path] = f.sum
		}
		// Build the continuing session's TurnPrompt: tell it how long it was away (>1h), which
		// bot files changed since its last turn (never calling an unsynced or budget-omitted file
		// deleted), and its current OpenGoals and Roster.
		if prevAgent != "" {
			prevFiles := prevTurnFiles(prevBaseJSON, prevWroteJSON, prevEndJSON)
			warmIn := in
			warmIn.Continuing = true
			warmIn.AwayFor = now.Sub(prevLastAt)
			warmIn.ChangedFiles = diffBotFiles(prevFiles, curAll)
			warmIn.OwnerRulesChanged = prevOwnerRulesHash != curOwnerRulesHash
			if warmIn.Other, err = loadOtherSide(ctx, tx, b, t, lane, true, prevSeen, prevBeganAt, prevLastAt, now); err != nil {
				return nil, err
			}
			if t.Kind != KindReflect {
				if warmIn.Steps, err = stepNotesTx(ctx, tx, b, t, true, prevBeganAt); err != nil {
					return nil, err
				}
			}
			_, args.TurnPrompt = prompt(warmIn)
		}
		// Only the files written into the directory are the agent's to load: the whole prompt
		// carries one that was left out.
		in.InDirectory = map[string]bool{}
		for p := range base {
			in.InDirectory[p] = true
		}
		system, _ = BuildPrompt(in)
		args.Prompt = system + "\n" + turn
		if mayContinue && prevProvider == args.Provider && prevModel == args.Model {
			args.ReuseAgentID = prevAgent
		}
		if prevHost == "" { // a lane's first turn goes where the bot's folder is
			if prevHost, err = gateHost(ctx, tx, b.ID, ""); err != nil {
				return nil, err
			}
		}
		placed := b
		placed.Host = cmp.Or(away, b.Host)
		spec := StartSpec{Account: account, Failures: t.StartFailures, Bot: placed, Now: now, ReuseHost: prevHost, Args: &args, MainFolderBusy: mainBusy, Topic: t.Kind == KindComms, Before: before,
			Lane: lane, Session: kept, Warm: args.ReuseAgentID != "" || mayContinue && group != ""}
		spec.AtWork = spec.Warm && prevAgentStatus == "running"
		spec.Loaded = spec.Warm && prevAgentStatus != "" && prevAgentStatus != "closed" && prevAgentStatus != "error"
		if spec.GateHost, err = gateRanOn(ctx, tx, t.ID); err != nil {
			return nil, err
		}
		if sessionHost != "" {
			spec.Placed = func(host string) {
				if host == sessionHost {
					return
				}
				in.Handoff, hadPriorSession = routineHandoff, true
				system, _ := BuildPrompt(in)
				args.Prompt = system + "\n" + turn
			}
		}
		var groupRef, suggestionRef any
		var backupFor string
		if group != "" {
			// chosen composes the start for the model now in args, on host.
			chosen := func(host string) {
				// The whole prompt leaves out what the chosen provider's agent loads by itself.
				in.Provider = args.Provider
				system, _ := BuildPrompt(in)
				args.Prompt = system + "\n" + turn
				// The warm agent carries over only on the same model and rules, and never on a provider-error retry.
				args.ReuseAgentID = ""
				if mayContinue && host == prevHost && prevProvider == args.Provider && prevModel == args.Model {
					args.ReuseAgentID = prevAgent
				}
			}
			spec.ModelGroup = groupName
			first, err := e.firstModels(ctx, tx, b, t, lane, fixed, group, groupName, prefer, args.IsolatedSession || tooLarge != "" || largeContainer)
			if err != nil {
				return nil, err
			}
			for _, m := range first {
				spec.FirstModels = append(spec.FirstModels, func(ctx context.Context, tx pgx.Tx, host string) error {
					why, err := workflow.ModelCannotRun(ctx, tx, account, host, m.Provider, m.Model, m.ofGroup)
					if err != nil {
						return err
					}
					if why != "" {
						return &Error{Status: 409, Msg: why}
					}
					m.fill(&args)
					backupFor, suggestionRef, groupRef = m.backupFor, nil, nil
					if m.ofGroup {
						groupRef = group
					}
					chosen(host)
					return nil
				})
			}
			fromGroup := func(ctx context.Context, tx pgx.Tx, host, exclude string, fallback bool) error {
				id, picked, err := e.pickGroupModel(ctx, tx, account, b, group, host, exclude, fallback, &args)
				if err != nil {
					return err
				}
				backupFor, groupRef = "", group
				if id != "" {
					suggestionRef = id
				}
				switch same := args.Provider == fixed.Provider && args.Model == fixed.Model; {
				case prefer && same:
					fixed.fill(&args) // the preferred model after all, with its own thinking
				case prefer:
					backupFor = fixed.route()
				case !picked:
					backupFor = groupName
				}
				chosen(host)
				return nil
			}
			if t.ExcludeModel != "" { // a retry: any other model of the group, on any host, before the one that failed
				spec.FirstModels = append(spec.FirstModels, func(ctx context.Context, tx pgx.Tx, host string) error {
					return fromGroup(ctx, tx, host, t.ExcludeModel, false)
				})
			}
			spec.PickModel = func(ctx context.Context, tx pgx.Tx, host string, fallback bool) error {
				return fromGroup(ctx, tx, host, "", fallback)
			}
		}
		var d Dispatch
		start := func() error {
			return pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // a savepoint: a refusal leaves tx usable to fail the turn
				var err error
				d, err = e.launcher(b.Runtime).StartTurn(ctx, sp, spec)
				return err
			})
		}
		asked := args
		err = start()
		var be *Error
		var busy errAtWorkElsewhere
		if errors.As(err, &busy) {
			over, werr := agentWaitOverTx(ctx, tx, t.ID, now)
			if werr != nil {
				return nil, werr
			}
			if over { // it goes to where that agent is, if to anywhere: laneFreeFor looks again that no other host has one
				agents, why := busy.agents, ""
				if spec.OnlyHost = oneHost(agents); spec.OnlyHost != "" {
					args, backupFor, groupRef, suggestionRef = asked, "", nil, nil // as if never tried
					err = start()
					if errors.As(err, &busy) {
						agents = append(agents, busy.agents...)
					} else if errors.As(err, &be) && !errors.Is(err, errFolderBusy) {
						why = be.Msg
					}
				}
				if errors.As(err, &busy) || why != "" {
					p, ferr := startFailedTx(ctx, tx, account, t.ID, startFailure{why: stuckAgents(agents, spec.OnlyHost, why), certain: true, permanent: true}, now)
					return addPending(nil, p), ferr
				}
			}
		}
		switch {
		case errors.Is(err, errFolderBusy):
			return nil, waitsItsTurnTx(ctx, tx, t.ID, now)
		case errors.As(err, &busy):
			return nil, waitsForAgentsTx(ctx, tx, account, t, busy.agents, now)
		case errors.Is(err, ErrNoHost):
			return nil, noHostTx(ctx, tx, account, t, err.Error(), now) // stays queued until a host that may run it is up
		case errors.As(err, &be):
			// Nothing was queued. What this server lacks (501) no retry brings.
			p, ferr := startFailedTx(ctx, tx, account, t.ID, startFailure{why: be.Msg, certain: true, permanent: be.Status == 501}, now)
			return addPending(nil, p), ferr
		case err != nil:
			var bad *fleet.BadCommandError
			if errors.As(err, &bad) {
				p, ferr := startFailedTx(ctx, tx, account, t.ID, startFailure{why: bad.Error(), certain: true, permanent: true}, now)
				return addPending(nil, p), ferr
			}
			return nil, err
		}
		breakReason := ""
		if args.ReuseAgentID == "" && !args.Container.Resumes() {
			switch {
			case args.IsolatedSession:
				breakReason = "isolated_session"
			case t.RetryOfTurnID != nil:
				breakReason = "provider_error_retry"
			case prevAgent == "" && b.Runtime == RuntimeContainer:
				if breakReason, err = noSessionReasonTx(ctx, tx, b, lane, t.ID); err != nil {
					return nil, err
				}
			case prevAgent == "":
				if hadPriorSession {
					breakReason = "prev_turn_failed"
				} else {
					breakReason = "no_prior_session"
				}
			case routineClosed:
				breakReason = "agent_closed"
			case prevStopped:
				breakReason = "agent_stopped"
			case prevRulesHash == "":
				breakReason = "rules_untracked"
			case !rulesMatch:
				breakReason = "rules_changed"
			case tooLarge != "":
				breakReason = tooLarge
			case keptBreak != "":
				breakReason = keptBreak
			case prevHost != "" && d.Host != prevHost:
				breakReason = "host_moved"
			case prevProvider != args.Provider || prevModel != args.Model:
				breakReason = "model_changed"
			case b.Runtime == RuntimeContainer: // its host keeps none any more
				breakReason = breakSessionNotKept
			default:
				breakReason = "new_session"
			}
		}
		seq := -1
		if args.ReuseAgentID != "" {
			if err := tx.QueryRow(ctx, `SELECT coalesce(max(seq_end), -1) FROM transcript_entries WHERE host = $1 AND agent_id = $2`,
				d.Host, args.ReuseAgentID).Scan(&seq); err != nil {
				return nil, err
			}
		}
		var mainSeen any
		if b.OwnerMain && t.Kind != KindReflect { // tellRunning leaves a turn without it alone
			if mainSeen, err = newestMainTx(ctx, tx, b); err != nil {
				return nil, err
			}
		}
		baseJSON, _ := json.Marshal(base)
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'starting', host = $2, runtime = $3, provider = $4, model = $5, thinking = $6,
				isolated_session = $7, start_command_id = $8, base_files = $9, transcript_seq = $10, started_at = $11,
				model_group_id = $12, model_suggestion_id = $13, own_folder = $14, backup_for = $15, start_retry_at = NULL, agent_wait_since = NULL,
				prompt_rules_hash = $16, session_break_reason = $17, handoff_included = $18, main_seen_id = $19, owner_rules_hash = $20, away = $21, idle_topic_ids = $22::uuid[],
				replaced_agent_id = $23, replaced_agent_host = $24
			WHERE id = $1`, t.ID, d.Host, b.Runtime, args.Provider, args.Model, args.Thinking, args.IsolatedSession, d.CommandID, baseJSON, seq, now,
			groupRef, suggestionRef, args.LaneID != "", backupFor, rulesHash, breakReason, in.Handoff != "", mainSeen, curOwnerRulesHash, away != "", in.IdleTopics.ids(), replaced, replacedHost); err != nil {
			return nil, err
		}
		if err := heardAtStartTx(ctx, tx, t.ID, now); err != nil {
			return nil, err
		}
		if err := giverNoticesToldTx(ctx, tx, t.ID, in.GiverNotices); err != nil {
			return nil, err
		}
		return nil, publish(ctx, tx, account, b.ID)
	})
}

// pickGroupModel fills args with model group group's best eligible provider, model and thinking
// on host other than exclude (a route, or ""), asked of the suggestion engine for bot b, and returns
// the suggestion's id and picked. When nothing in the group is eligible (or the group is gone) it
// keeps b's fixed model in args (picked is false), if it has one and fallback is set, and otherwise
// refuses with why, for the caller to roll back.
func (e *Engine) pickGroupModel(ctx context.Context, tx pgx.Tx, account int64, b Bot, group, host, exclude string, fallback bool, args *hostclient.BotTurnStartArgs) (id string, picked bool, err error) {
	fallback = fallback && args.Provider != "" && args.Model != ""
	if e.Models == nil {
		if fallback {
			return "", false, nil
		}
		return "", false, &Error{Status: 503, Msg: "this server has no model group suggestions, and the bot's model is a model group with no fixed model to fall back on"}
	}
	req := workflow.ModelRequest{Group: group, Host: host}
	if exclude != "" {
		req.Exclude = []string{exclude}
	}
	var choice workflow.ModelChoice
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // a savepoint: a refused group leaves tx usable for the fallback
		var err error
		choice, err = e.Models.SuggestGroupModelTx(ctx, sp, account, "bot:"+b.ID, req)
		return err
	})
	var refused *workflow.Refusal
	if errors.As(err, &refused) {
		choice = workflow.ModelChoice{Message: refused.Msg}
	} else if err != nil {
		return "", false, err
	}
	if choice.Eligible && choice.Provider != "" && choice.Model != "" {
		turnModel{choice.Provider, choice.Model, choice.Thinking}.fill(args)
		return choice.SuggestionID, true, nil
	}
	if fallback {
		e.logf("bot %s: model group %s: %s; running its fixed model %s/%s", b.Slug, group, choice.Message, args.Provider, args.Model)
		return choice.SuggestionID, false, nil
	}
	// The suggestion goes with the refused start, so why does not name it.
	return "", false, &Error{Status: 409, Msg: strings.TrimSuffix(choice.Message, " Suggestion "+choice.SuggestionID+".")}
}

// firstOwnerTurnTx reports whether turn is the bot's first to start with a message of the owner's: no
// other that did has succeeded or is at work. One that failed or was canceled does not count, nor does one
// of another bot's or agent's that the owner's message only joined on the way (steerTx), which was
// told nothing of a first turn. The bot's row lock has two that start at once see each other.
func firstOwnerTurnTx(ctx context.Context, tx pgx.Tx, botID, turn string) (bool, error) {
	var first bool
	err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM bot_turns p JOIN bot_messages m ON m.turn_id = p.id
		WHERE p.bot_id = $1 AND p.id <> $2 AND p.kind = 'message' AND p.status IN ('starting', 'running', 'succeeded')
			AND m.role = 'user' AND m.steer_command_id IS NULL AND (m.origin_class = 'owner' OR m.copy_of_message_id IS NOT NULL))`, botID, turn).Scan(&first)
	return first, err
}

// Ordinary question/answer pairs belong in conversation history. Never
// bring a withdrawn, replaced or explicitly closed instruction back as
// history, a missed message or context from the other side of the chat.
const messageHistorySQL = `NOT ` + closedWakeSQL + ` AND NOT EXISTS (SELECT 1 FROM bot_requests q
 WHERE q.asked_message_id=coalesce(m.copy_of_message_id,m.id)
 AND q.ended_by_kind IN ('owner','bot','replaced','archive'))`

// threadHistory is the thread's messages other than turn's new ones, oldest first: at most
// historyMessages of them, within historyBudget (clipHistory). A turn that waited to start has
// later ones there too. Each user message whose turn did not answer it says what became of that
// turn. With OwnerMain, the main chat's leaves out what its bot and others said to each other there before,
// and the background's goes on from what the main chat was until the thread was made.
func threadHistory(ctx context.Context, tx pgx.Tx, b Bot, turn Turn) ([]Message, error) {
	where := `m.thread_id = $1`
	switch {
	case b.OwnerMain && turn.ThreadID == b.DefaultThreadID:
		where += ` AND NOT EXISTS (SELECT 1 FROM bot_message_search s WHERE s.id = m.id AND s.between_bots)`
	case b.OwnerMain && turn.ThreadID == b.BackgroundThreadID:
		where = `(m.thread_id = $1 OR m.thread_id = '` + b.DefaultThreadID + `'::uuid AND m.created_at < (SELECT created_at FROM bot_threads WHERE id = $1))`
	}
	rows, err := tx.Query(ctx, `SELECT * FROM (SELECT m.id, m.role, m.origin_class, m.author, m.body, m.created_at,
				CASE WHEN m.role = 'user' AND NOT t.replied AND t.status IN ('failed', 'canceled', 'queued') THEN t.status ELSE '' END, coalesce(t.agent_id, ''), coalesce(m.copy_of_message_id, 0)
			FROM bot_messages m LEFT JOIN bot_turns t ON t.id = m.turn_id
			WHERE `+where+` AND m.turn_id IS DISTINCT FROM $2::uuid AND `+messageHistorySQL+`
			ORDER BY m.id DESC LIMIT $3) m ORDER BY id`, turn.ThreadID, turn.ID, historyMessages)
	if err != nil {
		return nil, err
	}
	hist, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Message, error) {
		var m Message
		return m, r.Scan(&m.ID, &m.Role, &m.Origin, &m.Author, &m.Body, &m.CreatedAt, &m.turnStatus, &m.turnAgent, &m.copyOf)
	})
	if err != nil {
		return nil, err
	}
	return clipHistory(hist), nil
}

// missedMessages are those of history whose turn failed without answering them since the thread's
// last succeeded turn, but for the ones agent (the thread's warm agent) had itself: a warm agent
// gets the turn prompt alone, so it names them there.
func missedMessages(ctx context.Context, tx pgx.Tx, thread, agent string, history []Message) ([]Message, error) {
	var last int64
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT max(id) FROM bot_messages WHERE turn_id = (SELECT id FROM bot_turns
		WHERE thread_id = $1 AND kind IN ('message', 'goal') AND status = 'succeeded' ORDER BY finished_at DESC LIMIT 1)), 0)`, thread).Scan(&last); err != nil {
		return nil, err
	}
	var out []Message
	for _, m := range history {
		if m.ID > last && m.turnStatus == TurnFailed && (m.turnAgent == "" || m.turnAgent != agent) {
			out = append(out, m)
		}
	}
	return out, nil
}

// commandRow is what the engine reads of a host command.
type commandRow struct {
	kind, status, errText string
	result                hostclient.CommandResult
}

// CommandUpdated follows a host command of the engine's (bot_turn_start, bot_workspace_collect,
// bot_gate_run) once it finished or expired; any other command is no concern of it. A nil
// engine (a server built without one) follows none.
func (e *Engine) CommandUpdated(ctx context.Context, commandID string) error {
	if e == nil || !uuidRe.MatchString(commandID) {
		return nil
	}
	// One that no host got in time ends here, in a step of its own: a host that is claiming it has it, or not.
	if err := fleet.New(e.Store.DB).ExpireUndelivered(ctx, commandID, e.Store.now()); err != nil {
		return err
	}
	var c commandRow
	var result []byte
	var expires time.Time
	err := e.Store.DB.QueryRow(ctx, `SELECT kind, status, coalesce(result, 'null'::jsonb), error, expires_at FROM commands WHERE id = $1`, commandID).
		Scan(&c.kind, &c.status, &result, &c.errText, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch c.kind {
	case hostclient.BotTurnStartKind, hostclient.BotWorkspaceCollectKind, hostclient.BotGateRunKind, hostclient.SendMessageKind:
	default:
		return nil
	}
	switch c.status {
	case hostclient.CommandSucceeded, hostclient.CommandFailed, hostclient.CommandExpired:
	default:
		if expires.After(e.Store.now()) {
			return nil
		}
		c.status, c.errText = hostclient.CommandExpired, "expired with no result from the host"
	}
	if c.status == hostclient.CommandExpired && c.errText == "" {
		c.errText = "expired with no result from the host"
	}
	_ = json.Unmarshal(result, &c.result)
	if c.kind == hostclient.SendMessageKind {
		return e.steered(ctx, commandID, c)
	}
	defer e.Kick()
	switch c.kind {
	case hostclient.BotTurnStartKind:
		err = e.turnStarted(ctx, commandID, c)
	case hostclient.BotWorkspaceCollectKind:
		return e.collected(ctx, commandID, c)
	default:
		err = e.gated(ctx, commandID, c) // scheduler.go
	}
	// last, and apart: what came of the command stands when its files cannot be dropped
	_, dropErr := e.dropFiles(ctx, commandID)
	return errors.Join(err, dropErr)
}

// steered follows the send_message that steered a follow-up into its running turn (Store.PostMessage):
// delivered to a turn still running, the message is the turn's (steered_at); not delivered, or
// delivered once the turn had ended, it is queued for a turn as any message is. A send_message
// that steered no message is no concern of the engine.
//
// A container's host holds the turn's end back until its agent had what was delivered, and names that in it
// (FinishContainer), so one delivered to a turn whose end is still to come is left to that end.
func (e *Engine) steered(ctx context.Context, commandID string, c commandRow) error {
	if err := errors.Join(e.noted(ctx, commandID, c), e.toldToWrapUp(ctx, commandID, c)); err != nil {
		return err
	}
	var queued bool
	err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		queued = false
		var id int64
		var account int64
		var botID, thread string
		var delivered, ending bool
		if _, err := tx.Exec(ctx, `SELECT 1 FROM bots WHERE id IN
			(SELECT bot_id FROM bot_messages WHERE steer_command_id=$1 AND steered_at IS NULL) FOR NO KEY UPDATE`, commandID); err != nil {
			return nil, err
		}
		err := tx.QueryRow(ctx, `SELECT m.id, m.account_id, m.bot_id::text, m.thread_id::text,
				t.status='running' AND (t.runtime='container' OR NOT (c.args ? 'afterCommand') OR
					((c.args->>'afterCommand') IS NOT DISTINCT FROM t.start_command_id::text AND NOT t.replied AND t.reply_held_at IS NULL AND t.outcome='')),
				`+containerTakesMore+` AND t.status='succeeded' AND t.settled_at IS NULL
			FROM bot_turns t JOIN bot_messages m ON t.id = m.turn_id JOIN commands c ON c.id=m.steer_command_id
			WHERE m.steer_command_id = $1 AND m.steered_at IS NULL ORDER BY m.id LIMIT 1 FOR UPDATE OF t,m`, commandID).
			Scan(&id, &account, &botID, &thread, &delivered, &ending)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if c.status == hostclient.CommandSucceeded && ending { // it ended itself (`bot done`); sweep comes back to it
			return nil, nil
		}
		if c.status == hostclient.CommandSucceeded && delivered {
			if _, err := tx.Exec(ctx, `UPDATE bot_messages SET steered_at = $2 WHERE steer_command_id = $1 AND steered_at IS NULL`, commandID, now); err != nil {
				return nil, err
			}
			// the agent's idle time before the follow-up is no reason to end the turn
			if _, err := tx.Exec(ctx, `UPDATE bot_turns SET idle_since = NULL WHERE runtime = 'paseo' AND id = (SELECT turn_id FROM bot_messages WHERE id = $1)`, id); err != nil {
				return nil, err
			}
			return nil, publish(ctx, tx, account, botID)
		}
		queued, err = queueFollowUpsTx(ctx, tx, account, botID, thread, commandID, now)
		if err != nil || !queued {
			return nil, err
		}
		e.logf("bot %s: follow-ups for command %s not steered into their turn (%s %s): queued", botID, commandID, c.status, c.errText)
		return nil, publish(ctx, tx, account, botID)
	})
	if err == nil && queued {
		e.Kick()
	}
	return err
}

// turnStarted moves the turn bot_turn_start commandID started to running, with its agent, or has
// its start tried again or failed (startFailedTx).
func (e *Engine) turnStarted(ctx context.Context, commandID string, c commandRow) error {
	return e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		// Match the post/dispatch lock order. A fallback can join a queued prompt
		// only while no other pass is taking that prompt to start it.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM bots WHERE id=(SELECT bot_id FROM bot_turns WHERE start_command_id=$1) FOR NO KEY UPDATE`, commandID); err != nil {
			return nil, err
		}
		t, err := scanTurn(tx.QueryRow(ctx, `SELECT `+turnColumns+` FROM bot_turns WHERE start_command_id = $1 FOR UPDATE`, commandID))
		if errors.Is(err, ErrNotFound) {
			return nil, e.strayStartTx(ctx, tx, commandID, c, now)
		}
		if err != nil {
			return nil, err
		}
		started := c.status == hostclient.CommandSucceeded && c.result.AgentID != ""
		agent := ""
		if started {
			agent = caller.Clean(c.result.AgentID)
		}
		if err := startingSteersTx(ctx, tx, t, commandID, agent, now); err != nil {
			return nil, err
		}
		if started {
			if ended, err := endedStartTx(ctx, tx, t, c, now); err != nil {
				return nil, err
			} else if ended {
				return nil, publish(ctx, tx, t.Account, t.BotID)
			}
		}
		switch {
		case t.Status == TurnFailed && started:
			if err := e.lateStartTx(ctx, tx, t, c, now); err != nil {
				return nil, err
			}
		case t.Status == TurnCanceled && started:
			return nil, stopLateAgent(ctx, tx, t.ID, caller.Clean(c.result.AgentID), now)
		case t.Status != TurnStarting && t.Status != TurnRunning:
			return nil, nil
		case started:
			if err := turnRunsTx(ctx, tx, t.ID, c, now); err != nil {
				return nil, err
			}
		default:
			f, err := startFailureOf(ctx, tx, commandID, c, now)
			if err != nil {
				return nil, err
			}
			p, err := startFailedTx(ctx, tx, t.Account, t.ID, f, now)
			return addPending(nil, p), err
		}
		return nil, publish(ctx, tx, t.Account, t.BotID)
	})
}

// stopLateAgent stops the agent a host started for turn id after it was canceled.
func stopLateAgent(ctx context.Context, tx pgx.Tx, id, agent string, now time.Time) error {
	var host string
	if err := tx.QueryRow(ctx, `UPDATE bot_turns SET agent_id = $2 WHERE id = $1 AND runtime = 'paseo' AND agent_id = '' RETURNING host`, id, agent).Scan(&host); err != nil {
		if errors.Is(err, pgx.ErrNoRows) { // a container's, or stopped already
			return nil
		}
		return err
	}
	return stopAgentTx(ctx, tx, host, agent, now)
}

// collected writes the files a turn's agent changed in its workspace into bot_files, as the turn.
// A file someone else changed in the meantime is merged, or kept as a conflict (merge.go).
func (e *Engine) collected(ctx context.Context, commandID string, c commandRow) error {
	return e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		t, err := scanTurn(tx.QueryRow(ctx, `SELECT `+turnColumns+` FROM bot_turns
			WHERE (collect_command_id = $1 OR lane_collect_command_id = $1) AND collected_at IS NULL FOR UPDATE`, commandID))
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var endFilesJSON any
		if t.Status == TurnCanceled {
			// a canceled turn's container was removed unread (removeCanceledContainer)
		} else if c.status == hostclient.CommandSucceeded && c.result.BotFiles != nil {
			if err := lockBot(ctx, tx, t.BotID); err != nil {
				return nil, err
			}
			var baseJSON, wroteJSON []byte
			if err := tx.QueryRow(ctx, `SELECT base_files, written_files FROM bot_turns WHERE id = $1`, t.ID).Scan(&baseJSON, &wroteJSON); err != nil {
				return nil, err
			}
			base, wrote := map[string]string{}, map[string]string{} // wrote: with intelligence bot file
			_ = json.Unmarshal(baseJSON, &base)
			_ = json.Unmarshal(wroteJSON, &wrote)
			endFiles := prevTurnFiles(baseJSON, wroteJSON, nil)
			changed := false
			for _, f := range c.result.BotFiles.Changed {
				p, err := CleanPath(f.Path)
				if err != nil || checkContent(f.Content) != nil {
					e.logf("bot %s turn %s: workspace file %q refused", t.BotID, t.ID, f.Path)
					continue
				}
				saved, err := e.syncTurnEdit(ctx, tx, t, p, f.Content, base[p], wrote, now)
				if err != nil {
					return nil, err
				}
				if f.SHA256 != "" {
					endFiles[p] = f.SHA256
				}
				changed = changed || saved
			}
			for _, p := range c.result.BotFiles.Deleted {
				knew := base[p]
				if sum, ok := wrote[p]; ok {
					knew = sum
				}
				gone, err := e.syncDelete(ctx, tx, t, p, knew, now)
				if err != nil {
					return nil, err
				}
				delete(endFiles, p)
				changed = changed || gone
			}
			if err := recordUnsaved(ctx, tx, t, c.result.BotFiles.Unsaved, now); err != nil {
				return nil, err
			}
			if b, err := json.Marshal(endFiles); err == nil {
				endFilesJSON = b
			}
			if changed {
				if err := publish(ctx, tx, t.Account, t.BotID); err != nil {
					return nil, err
				}
			}
		} else {
			e.logf("bot %s turn %s: workspace sync %s: %s", t.BotID, t.ID, c.status, c.errText)
		}
		if err := sessionCollectedTx(ctx, tx, t, c, now); err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET collected_at = $2, end_files = coalesce($3, end_files) WHERE id = $1`, t.ID, now, endFilesJSON)
		return nil, err
	})
}

// reconcile ends running turns whose agents finished (idle, after answering: turn_end.go), errored
// or went missing, and those running past their limit, and warns those that near it (time_limit.go).
func (e *Engine) reconcile(ctx context.Context) error {
	list, err := runningTurns(ctx, e.Store.DB, "")
	if err != nil {
		return err
	}
	e.forgetEnded(list)
	now := e.Store.now()
	var errs []error
	for _, x := range list {
		if err := e.reconcileOne(ctx, x, now); err != nil {
			errs = append(errs, fmt.Errorf("reconcile bot turn %s: %w", x.id, err))
		}
		if err := e.wrapUp(ctx, x, now); err != nil {
			errs = append(errs, fmt.Errorf("tell bot turn %s to wrap up: %w", x.id, err))
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) reconcileOne(ctx context.Context, x running, now time.Time) error {
	fail := func(why string) error {
		return e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			_, y, ok, err := lockRunning(ctx, tx, x.account, x.id)
			if err != nil || !ok || !y.sameAgent(x) {
				return nil, err // it moved since it was read: the next pass sees how
			}
			late := e.late(y, now)
			if !late && strings.HasPrefix(why, timedOutPrefix) {
				return nil, nil // it was given longer in between, or ended by itself
			}
			if late {
				why = timedOutAfter(e.limit(y))
				if _, err := tx.Exec(ctx, `UPDATE bot_turns SET timed_out = true WHERE id = $1`, x.id); err != nil {
					return nil, err
				}
			}
			if !y.agentKnown && !late && e.missingFor(y, now) < agentGoneGrace {
				return nil, nil // it was back in between
			}
			why, err := diedAwayTx(ctx, tx, x.id, why, now)
			if err != nil {
				return nil, err
			}
			p, err := failTurnTx(ctx, tx, x.account, x.id, why, now)
			if err == nil && x.agentID != "" && x.agentKnown {
				// stop what it is doing; a failure here leaves the turn failed all the same
				_ = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
					_, err := enqueue(ctx, sp, x.host, hostclient.CancelAgentKind, hostclient.AgentArgs{AgentID: x.agentID}, startTTL, now)
					return err
				})
			}
			return addPending(nil, p), err
		})
	}
	missing := e.missingFor(x, now)
	if over, err := e.finishedNow(ctx, e.Store.DB, x, now); err != nil {
		return err
	} else if over { // also at its limit: what it did is whole
		return e.finalize(ctx, x.account, x.id)
	}
	if handled, err := e.checkStall(ctx, x, now); err != nil || handled {
		return err
	}
	switch {
	case e.late(x, now):
		return fail(timedOutAfter(e.limit(x)))
	case x.runtime == RuntimeContainer:
		// The host watches the guest daemon. Only its finish reports the outcome,
		// even when we already have the entire transcript.
		return nil
	case x.agentID == "":
		return nil
	case !x.agentKnown:
		if missing < agentGoneGrace {
			return nil // its host may only be away for a moment: its reports then have no agents at all
		}
		if x.evidence() {
			return e.finalize(ctx, x.account, x.id)
		}
		return fail("its agent is gone")
	case x.stale():
		// no news: a report from before what the turn has since had, still to be followed by a newer one
		e.wakeIn(idlePoll)
		return e.notIdle(ctx, x)
	case x.agentStatus == "error":
		return e.failAgentError(ctx, x.account, x.id)
	case x.agentStatus == "closed":
		// A freshly reopened idle-closed session may still read as "closed" in agents until the
		// host's next report arrives. Give it steerGrace before treating it as closed mid-turn.
		if now.Sub(x.since) < steerGrace {
			e.wakeIn(steerGrace - now.Sub(x.since))
			return nil
		}
		return fail("its agent " + x.agentStatus)
	case x.agentStatus != "idle":
		return e.notIdle(ctx, x)
	case x.steerPending:
		// a follow-up is on its way to the agent: the turn is not over until it has had it
		return nil
	case x.steeredAt != nil && now.Sub(*x.steeredAt) < steerGrace:
		// it has a follow-up it may not have picked up yet (the host's report lags)
		e.wakeIn(steerGrace - now.Sub(*x.steeredAt))
		return nil
	case !x.evidence():
		if now.Sub(x.since) > silentIdleGrace {
			return fail("its agent stopped without answering")
		}
		e.wakeIn(idlePoll) // its answer may be in a transcript still on its way
		return nil
	}
	// Wait after the agent goes idle (even if it already replied or went quiet) so the end of its
	// transcript — including a provider error — has time to arrive before finalizing.
	if x.idleSince == nil {
		x.idleSince = &now
		if _, err := e.Store.DB.Exec(ctx, `UPDATE bot_turns SET idle_since = $2 WHERE id = $1 AND status = 'running'`, x.id, now); err != nil {
			return err
		}
	}
	if left := x.settleLeft(e.settle(), now); left > 0 {
		e.wakeIn(min(left, idlePoll))
		return nil
	}
	return e.finalize(ctx, x.account, x.id)
}

// notIdle forgets when x's agent went idle, if it had: it works, or is not known to have finished.
func (e *Engine) notIdle(ctx context.Context, x running) error {
	if x.idleSince == nil {
		return nil
	}
	_, err := e.Store.DB.Exec(ctx, `UPDATE bot_turns SET idle_since = NULL WHERE id = $1`, x.id)
	return err
}

// failAgentError ends a running turn whose agent transitioned to Paseo's "error" status: when its
// transcript ends in a provider/API error, it records that real error and runs the one-time retry
// path as soon as the transcript is whole (or lateGrace is over: the error itself may come in parts);
// otherwise it waits Settle more before falling back to hostclient.BotAgentErrored.
func (e *Engine) failAgentError(ctx context.Context, account int64, id string) error {
	var kick, settled bool
	err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		kick, settled = false, false
		t, x, ok, err := lockRunning(ctx, tx, account, id)
		if err != nil || !ok || x.agentStatus != "error" || x.stale() {
			return nil, err // it moved since it was read: the next pass sees how
		}
		if _, again, err := secondFinalTx(ctx, tx, t); err != nil {
			return nil, err
		} else if again && t.Held { // its answer was there, and is posted now: nothing is tried again
			settled = true
			if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', outcome = 'done', finished_at = $2 WHERE id = $1`, t.ID, now); err != nil {
				return nil, err
			}
			if err := turnSucceededTx(ctx, tx, t, now); err != nil {
				return nil, err
			}
			return nil, publish(ctx, tx, account, t.BotID)
		}
		var msg string
		var isErr bool
		if t.AgentID != "" {
			text, err := lastTurnAssistantMessage(ctx, tx, t)
			if err != nil {
				return nil, err
			}
			msg, isErr = DetectProviderError(t.Provider, text)
		}
		wait := e.settle()
		switch {
		case !x.whole():
			wait = lateGrace
		case isErr:
			wait = 0
		}
		if wait > 0 {
			if x.idleSince == nil {
				e.wakeIn(min(wait, idlePoll))
				_, err := tx.Exec(ctx, `UPDATE bot_turns SET idle_since = $2 WHERE id = $1 AND status = 'running'`, t.ID, now)
				return nil, err
			}
			if left := wait - now.Sub(*x.idleSince); left > 0 {
				e.wakeIn(min(left, idlePoll))
				return nil, nil
			}
		}
		settled = true
		if isErr {
			retried, p, err := providerErrorFailedTx(ctx, tx, account, t, msg, now)
			kick = retried
			return addPending(nil, p), err
		}
		p, err := failTurnTx(ctx, tx, account, t.ID, hostclient.BotAgentErrored, now)
		return addPending(nil, p), err
	})
	if err != nil || !settled {
		return err
	}
	if kick {
		e.Kick()
	}
	return e.settleTurn(ctx, account, id)
}

// finalize ends a running turn whose agent finished: its final text (after the turn's last
// `bot reply`, if any) is posted to its thread unless already posted or quiet (HEARTBEAT_OK /
// NO_REPLY), and the turn succeeds — unless its last assistant message is a provider/API error
// (even if the bot replied earlier in the turn), in which case the turn fails and is retried once.
func (e *Engine) finalize(ctx context.Context, account int64, id string) error {
	var kick, held bool
	err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		kick, held = false, false
		t, x, ok, err := lockRunning(ctx, tx, account, id)
		if err != nil || !ok {
			return nil, err
		}
		missing := e.missingFor(x, now)
		left, err := e.finishedNow(ctx, tx, x, now) // its agent still runs, and is stopped
		if err != nil {
			return nil, err
		}
		if x.agentKnown && !left && !x.over(e.settle(), now) || !x.agentKnown && missing < agentGoneGrace {
			return nil, nil // it moved since it was read: the next pass sees how
		}
		_, again, err := secondFinalTx(ctx, tx, t)
		if err != nil {
			return nil, err
		}
		if t.AgentID != "" && !again { // one that fails as it writes its answer again has written it once
			text, err := lastTurnAssistantMessage(ctx, tx, t)
			if err != nil {
				return nil, err
			}
			if provErr, ok := DetectProviderError(t.Provider, text); ok {
				retried, p, err := providerErrorFailedTx(ctx, tx, account, t, provErr, now)
				kick = retried
				return addPending(nil, p), err
			}
		}
		if back, err := e.sendFinalBackTx(ctx, tx, t, x, now); err != nil {
			return nil, err
		} else if back {
			if err := recordAnsweredSteersTx(ctx, tx, t, now); err != nil {
				return nil, err
			}
			held = true
			return nil, publish(ctx, tx, account, t.BotID)
		}
		outcome := t.Outcome
		if needsFinalCheck(t) {
			o, provErr, err := takeFinalAnswer(ctx, tx, account, t, x.whole() || left, now)
			if err != nil {
				return nil, err
			}
			if provErr != "" {
				retried, p, err := providerErrorFailedTx(ctx, tx, account, t, provErr, now)
				kick = retried
				return addPending(nil, p), err
			}
			outcome = cmp.Or(o, outcome)
			if o == "replied" {
				e.Store.lookAtPostedTx(ctx, tx, t, now)
			}
		}
		if outcome == "" {
			outcome = "done"
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', outcome = $2, finished_at = $3 WHERE id = $1`, t.ID, outcome, now); err != nil {
			return nil, err
		}
		if left {
			if err := stopAgent(ctx, tx, t, now); err != nil {
				return nil, err
			}
		}
		if err := turnSucceededTx(ctx, tx, t, now); err != nil {
			return nil, err
		}
		return nil, publish(ctx, tx, account, t.BotID)
	})
	if err != nil || held {
		return err
	}
	if kick {
		e.Kick()
	}
	return e.settleTurnChecked(ctx, account, id, true)
}

// lastTurnAssistantMessage reads the last non-empty assistant_message or error entry written by
// t's agent after the turn began (transcript_seq).
func lastTurnAssistantMessage(ctx context.Context, tx pgx.Tx, t Turn) (string, error) {
	var seq int
	if err := tx.QueryRow(ctx, `SELECT transcript_seq FROM bot_turns WHERE id = $1`, t.ID).Scan(&seq); err != nil {
		return "", err
	}
	var text string
	err := tx.QueryRow(ctx, `SELECT text FROM transcript_entries WHERE host = $1 AND agent_id = $2 AND seq_start > $3
		AND kind IN ('assistant_message', 'error') AND text <> '' ORDER BY seq_start DESC LIMIT 1`, t.Host, t.AgentID, seq).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return strings.TrimSpace(text), err
}

// needsFinalCheck reports whether turn t should have its final transcript text checked: every
// non-quiet turn with an agent (except a topic turn that has already taken its final answer, which
// posts its final answer once via finalAnswerInTopicTx).
func needsFinalCheck(t Turn) bool {
	return t.AgentID != "" && mayAnswer(t)
}

// mayAnswer is needsFinalCheck for a turn known to have had an agent: a container's may end before the server knows which.
func mayAnswer(t Turn) bool {
	if t.Outcome == "no_change" {
		return false
	}
	if t.Kind == KindComms {
		return !t.Replied
	}
	return true
}

// clipReply is an agent's final text as a reply: trimmed, and cut to what a message holds.
func clipReply(s string) string {
	s = hidePairing(strings.TrimSpace(s))
	if len(s) > maxMessageBytes {
		return strings.ToValidUTF8(s[:maxMessageBytes-len("\n[cut]")], "") + "\n[cut]"
	}
	return s
}

// normalizeReplyText collapses all Unicode whitespace runs (spaces, tabs, line breaks) into single
// spaces so dedup ignores spacing and line-break differences.
func normalizeReplyText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// alreadyPostedInTurnTx reports whether candidate is empty or is the same as, or part of, any bot
// reply already posted in turnID (ignoring spaces and line breaks).
func alreadyPostedInTurnTx(ctx context.Context, tx pgx.Tx, turnID, candidate string) (bool, error) {
	norm := normalizeReplyText(candidate)
	if norm == "" {
		return true, nil
	}
	rows, err := tx.Query(ctx, `SELECT body FROM bot_messages
		WHERE turn_id = $1 AND role = 'bot' AND author <> 'goal-engine'`, turnID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return false, err
		}
		if strings.Contains(normalizeReplyText(body), norm) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// turnPostedReplyIDsTx returns the set of bot reply message IDs already recorded for turnID. An ack is no reply.
func turnPostedReplyIDsTx(ctx context.Context, tx pgx.Tx, turnID string) (map[int64]bool, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM bot_messages
		WHERE turn_id = $1 AND role = 'bot' AND NOT ack AND author <> 'goal-engine'`, turnID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// finalTranscriptTextTx is the last text t's agent wrote since the turn began (transcript_seq); once t has
// replied, only if it was written after all of its replies (hostclient.AnswerAfterReplies), else "".
func finalTranscriptTextTx(ctx context.Context, tx pgx.Tx, t Turn) (string, error) {
	said, err := turnTranscriptTx(ctx, tx, t)
	if err != nil {
		return "", err
	}
	return countedAnswerTx(ctx, tx, t, said)
}

// countedAnswerTx is answerAfterRepliesTx, but for a turn whose agent said only a quiet word (isQuiet) once it had
// woken by itself, as when a command that it had left running ended. That it then had nothing to add takes nothing back:
// the last text of its own turn before that one is still the answer (said.Earlier), unless that is a quiet word or a
// provider's error itself, is from before a reply, or was posted in the turn's topic. A reflection posts nothing, so its last word stands.
func countedAnswerTx(ctx context.Context, tx pgx.Tx, t Turn, said hostclient.BotContainerFinish) (string, error) {
	last, err := answerAfterRepliesTx(ctx, tx, t, said)
	if err != nil || t.Kind == KindReflect || !isQuiet(last) {
		return last, err
	}
	for _, before := range said.Earlier {
		if isQuiet(before.Answer) {
			continue // it woke more than once
		}
		said.Answer, said.RepliesBefore = before.Answer, before.RepliesBefore
		text, err := answerAfterRepliesTx(ctx, tx, t, said)
		if err != nil || text == "" {
			return last, err
		}
		if _, bad := DetectProviderError(t.Provider, text); bad {
			return last, nil
		}
		if t.Kind == KindComms {
			if posted, err := postedInTopicTx(ctx, tx, t, text); err != nil || posted {
				return last, err
			}
		}
		return text, nil
	}
	return last, nil
}

// ownEntry limits transcript entries e to those of turn t: what its agent wrote once a later turn had it is that one's.
const ownEntry = `e.host = t.host AND e.agent_id = t.agent_id AND e.seq_start > t.transcript_seq
	AND e.seq_start <= coalesce((SELECT min(n.transcript_seq) FROM bot_turns n WHERE n.host = t.host AND n.agent_id = t.agent_id
		AND n.started_at > t.started_at AND n.transcript_seq >= t.transcript_seq), 2147483647)`

// turnTranscriptTx is what t's agent wrote since the turn began, and where t's replies stand in it.
func turnTranscriptTx(ctx context.Context, tx pgx.Tx, t Turn) (hostclient.BotContainerFinish, error) {
	rows, err := tx.Query(ctx, `SELECT e.turn_id, e.item FROM bot_turns t JOIN transcript_entries e ON `+ownEntry+`
		WHERE t.id = $1 AND e.kind IN ('assistant_message', 'tool_call', 'user_message', 'error') ORDER BY e.seq_start`, t.ID)
	if err != nil {
		return hostclient.BotContainerFinish{}, err
	}
	entries, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (e paseo.TimelineEntry, err error) {
		err = r.Scan(&e.TurnID, &e.Item)
		return e, err
	})
	if err != nil {
		return hostclient.BotContainerFinish{}, err
	}
	return hostclient.SummarizeSyncedTurn(entries, t.ID), nil
}

// answerAfterRepliesTx is the final answer in what t's agent said; once t has replied, only if it was written
// after all of its replies, else "". After a reply that was sent back (Held) it is the second try, and what
// was sent back is posted when there is none.
func answerAfterRepliesTx(ctx context.Context, tx pgx.Tx, t Turn, said hostclient.BotContainerFinish) (string, error) {
	switch {
	case t.Held:
		if text, is, err := secondFinalTx(ctx, tx, t); is || err != nil {
			return text, err
		}
		return hostclient.AnswerAfterReplies(said, map[int64]bool{hostclient.SentBackID: true}), nil
	case !t.Replied:
		return said.Answer, nil
	}
	recorded, err := turnPostedReplyIDsTx(ctx, tx, t.ID)
	if err != nil {
		return "", err
	}
	return hostclient.AnswerAfterReplies(said, recorded), nil
}

type doneAgentState struct {
	known, endsOnText bool
	status            string
	updatedAt, lastAt *time.Time
	receivedAt        *time.Time
	wholeAt           *time.Time // transcripts.whole_at
}

func (st doneAgentState) whole() bool {
	return isWhole(st.status, st.wholeAt, st.updatedAt, st.lastAt)
}

// beganLast reports whether the turn's last entry is a text that began just before the idle (idleGap): with no word
// that it is whole, it may be the first piece of a longer one.
func (st doneAgentState) beganLast() bool {
	if !st.endsOnText || st.updatedAt == nil || st.lastAt == nil {
		return false
	}
	gap := st.updatedAt.Sub(*st.lastAt)
	return gap >= 0 && gap <= idleGap
}

func doneAgentStateTx(ctx context.Context, tx pgx.Tx, turnID string) (doneAgentState, error) {
	var st doneAgentState
	err := tx.QueryRow(ctx, `SELECT a.id IS NOT NULL, coalesce(a.status, ''), a.updated_at,
			x.at, x.received_at, tr.whole_at, coalesce(x.kind IN ('assistant_message', 'error'), false)
		FROM bot_turns t
		LEFT JOIN agents a ON a.host = t.host AND a.id = t.agent_id
		LEFT JOIN transcripts tr ON tr.host = t.host AND tr.agent_id = t.agent_id
		LEFT JOIN LATERAL (
			SELECT max(e.at) AS at, max(e.received_at) AS received_at,
			       (array_agg(e.kind ORDER BY e.seq_start DESC))[1] AS kind
			FROM transcript_entries e
			WHERE e.host = t.host AND e.agent_id = t.agent_id AND e.seq_start > t.transcript_seq
		) x ON true
		WHERE t.id = $1`, turnID).Scan(
		&st.known, &st.status, &st.updatedAt, &st.lastAt, &st.receivedAt, &st.wholeAt, &st.endsOnText)
	return st, err
}

// takeFinalAnswer reads the last assistant_message t's agent wrote after the turn's last
// `intelligence bot reply` (in transcript order): a provider/API error returns ("", errMsg, nil)
// without posting; when t has not replied yet, a routine's HEARTBEAT_OK or NO_REPLY is outcome
// no_change and posts nothing; when t already replied, empty text, NO_REPLY/HEARTBEAT_OK, or text
// already posted (or part of a posted reply, ignoring spaces and line breaks) posts nothing extra;
// a quiet word of an agent that woke by itself leaves its answer before that one (countedAnswerTx);
// a reflection's text is its summary and is not posted either; any other final text is posted to t's
// thread as the bot's reply (outcome replied). Unless the transcript is whole, a text that may be the
// beginning of a quiet word or an error is not posted either. For that one, and one that posts nothing after a reply, the
// turn's summary says so (cutOff), and mendCut posts what it turns out to be.
func takeFinalAnswer(ctx context.Context, tx pgx.Tx, account int64, t Turn, whole bool, now time.Time) (outcome, providerErr string, err error) {
	text, err := finalTranscriptTextTx(ctx, tx, t)
	if err != nil {
		return "", "", err
	}
	if msg, ok := DetectProviderError(t.Provider, text); ok {
		return "", msg, nil
	}
	if !whole && beginsUnposted(text) {
		return "", "", holdBackTx(ctx, tx, t)
	}
	if t.Kind == KindReflect {
		outcome, err := keepReflectionTx(ctx, tx, t, text)
		return outcome, "", err
	}
	if t.Replied || t.Held {
		if text == "" {
			return "", "", nil
		}
		text = clipReply(text)
		nothing := isQuiet(text)
		if !nothing {
			if nothing, err = alreadyPostedInTurnTx(ctx, tx, t.ID, text); err != nil {
				return "", "", err
			}
		}
		if nothing {
			if !whole {
				err = holdBackTx(ctx, tx, t)
			}
			return "", "", err
		}
	} else {
		quiet, err := keepsQuietTx(ctx, tx, t, text)
		if err != nil {
			return "", "", err
		}
		switch {
		case quiet && t.Kind == KindComms && t.Outcome == "replied": // it has said it in its topic
			if !whole {
				if err := holdBackTx(ctx, tx, t); err != nil {
					return "", "", err
				}
			}
			_, err := tx.Exec(ctx, `UPDATE bot_turns SET replied = true WHERE id = $1`, t.ID)
			return "replied", "", err
		case quiet:
			return "no_change", "", nil
		case text == "":
			return "", "", nil
		}
		text = clipReply(text)
		if t.Kind == KindComms {
			if !whole {
				if said, err := saidAlreadyTx(ctx, tx, t, text); err != nil {
					return "", "", err
				} else if said {
					if err := holdBackTx(ctx, tx, t); err != nil {
						return "", "", err
					}
				}
			}
			return "replied", "", finalAnswerInTopicTx(ctx, tx, account, t, text, now)
		}
	}
	a := turnActor(t)
	var msgID int64
	if err := tx.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id, created_at)
		VALUES ($1, $2, $3, 'bot', $4, $5, $6, $7, $8) RETURNING id`, account, t.BotID, t.ThreadID, a.Origin, a.Name, hidePairing(text), t.ID, now).Scan(&msgID); err != nil {
		return "", "", err
	}
	if _, err := captureTurnMCPAppsTx(ctx, tx, account, t, msgID, now); err != nil {
		return "", "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_threads SET last_message_at = $2 WHERE id = $1`, t.ThreadID, now); err != nil {
		return "", "", err
	}
	if err := recordAnsweredSteersTx(ctx, tx, t, now); err != nil {
		return "", "", err
	}
	_, err = tx.Exec(ctx, `UPDATE bot_turns SET replied = true WHERE id = $1`, t.ID)
	return "replied", "", err
}

// keepsQuietTx reports whether text, turn t's final answer, posts nothing (isQuiet). With OwnerMain a message
// turn may keep quiet too, unless the owner's own message waits for an answer, and what it says beside that is kept as why (summary).
func keepsQuietTx(ctx context.Context, tx pgx.Tx, t Turn, text string) (bool, error) {
	if !isQuiet(text) {
		return false, nil
	}
	var on bool
	if err := tx.QueryRow(ctx, `SELECT owner_main FROM bots WHERE id = $1`, t.BotID).Scan(&on); err != nil {
		return false, err
	}
	if !on || t.Kind == "message" && t.FromOwner {
		return t.Kind != "message", nil
	}
	why := quietWhy(text)
	if why == "" {
		return true, nil
	}
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET summary = $2 WHERE id = $1`, t.ID, clipText(hidePairing(why), maxSummaryBytes/4))
	return true, err
}

// settleFinished settles every recently finished turn not yet settled (one a host ended with
// done or fail, too).
func (e *Engine) settleFinished(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, `SELECT id::text, account_id FROM bot_turns
		WHERE settled_at IS NULL AND finished_at > $1::timestamptz - interval '1 day'
		  AND (status IN ('succeeded', 'failed') OR status = 'canceled' AND runtime = 'container' AND host <> '')
		  OR `+uncollectedLane("", "$1")+` AND lane_collect_command_id IS NULL
		ORDER BY finished_at LIMIT $2`, e.Store.now(), engineBatch)
	if err != nil {
		return err
	}
	type ref struct {
		id      string
		account int64
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ref, error) {
		var x ref
		return x, r.Scan(&x.id, &x.account)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, x := range list {
		errs = append(errs, e.settleTurn(ctx, x.account, x.id))
	}
	return errors.Join(errs...)
}

// turnHasOwnerMessageTx reports whether turnID (or its retry/original counterpart when a
// provider-error retry took over user messages) has a message from the owner.
func turnHasOwnerMessageTx(ctx context.Context, tx pgx.Tx, turnID string) (bool, error) {
	var hasOwner bool
	err := tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM bot_messages WHERE turn_id = $1::uuid AND role = 'user' AND origin_class = 'owner')
		OR EXISTS (SELECT 1 FROM bot_messages u JOIN bot_turns t ON t.trigger_message_id = u.id
			WHERE t.id = $1::uuid AND u.role = 'user' AND u.origin_class = 'owner')
		OR EXISTS (SELECT 1 FROM bot_turns t JOIN bot_turns p ON p.id = t.retry_of_turn_id
			JOIN bot_messages u ON u.id = p.trigger_message_id
			WHERE t.id = $1::uuid AND u.role = 'user' AND u.origin_class = 'owner')
		OR EXISTS (SELECT 1 FROM bot_turns r JOIN bot_messages u ON u.turn_id = r.id
			WHERE r.retry_of_turn_id = $1::uuid AND u.role = 'user' AND u.origin_class = 'owner')`, turnID).Scan(&hasOwner)
	return hasOwner, err
}

// hasUnansweredOwnerMessageTx reports whether turn t (including any owner message that joined a
// retry after the first try replied) has an owner message newer than the latest bot reply on t or
// its first try. An ack is no reply.
func hasUnansweredOwnerMessageTx(ctx context.Context, tx pgx.Tx, t Turn) (bool, error) {
	var prevID *string
	if t.RetryOfTurnID != nil && *t.RetryOfTurnID != "" {
		prevID = t.RetryOfTurnID
	}
	var lastReplyID int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM bot_messages
		WHERE role = 'bot' AND NOT ack AND (turn_id = $1::uuid OR ($2::uuid IS NOT NULL AND turn_id = $2::uuid))`,
		t.ID, prevID).Scan(&lastReplyID); err != nil {
		return false, err
	}
	var unanswered bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM bot_messages u
		WHERE u.id > $3
		  AND u.role = 'user'
		  AND u.origin_class = 'owner'
		  AND (u.turn_id = $1::uuid
		       OR ($2::uuid IS NOT NULL AND u.turn_id = $2::uuid)
		       OR EXISTS (SELECT 1 FROM bot_turns bt WHERE bt.id = $1::uuid AND bt.trigger_message_id = u.id)
		       OR ($2::uuid IS NOT NULL AND EXISTS (SELECT 1 FROM bot_turns bt WHERE bt.id = $2::uuid AND bt.trigger_message_id = u.id)))
	)`, t.ID, prevID, lastReplyID).Scan(&unanswered)
	return unanswered, err
}

// settleTurn queues the sync of a finished turn's workspace back into bot_files and tells the
// owner of its reply when they had a message in the turn (bot_reply for a chat turn, bot_alert for
// another) and it sent no notice yet, as the bot's notify policy and quiet hours allow.
func (e *Engine) settleTurn(ctx context.Context, account int64, id string) error {
	return e.settleTurnChecked(ctx, account, id, false)
}

func (e *Engine) settleTurnChecked(ctx context.Context, account int64, id string, answerChecked bool) error {
	var kick bool // once committed, so the pass it asks for sees the turn queued here
	err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		kick = false
		t, err := lockTurn(ctx, tx, account, id)
		if err != nil {
			return nil, err
		}
		goals := t.GoalID != nil
		if !goals { // a chat or routine that checkpointed a goal it made
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_goal_events WHERE turn_id = $1::uuid AND kind = 'checkpoint')`, t.ID).Scan(&goals); err != nil {
				return nil, err
			}
		}
		if goals { // before anything that names the bot: two turns that work on its goals may end at once
			if err := lockBot(ctx, tx, t.BotID); err != nil {
				return nil, err
			}
		}
		var runtime, collect, lane string
		var ownFolder, atWork bool
		var settled, idleSince *time.Time
		var baseJSON []byte
		if err := tx.QueryRow(ctx, `SELECT runtime, coalesce(collect_command_id::text, lane_collect_command_id::text, ''), lane_id::text, own_folder, running_at IS NOT NULL, settled_at, idle_since, base_files
			FROM bot_turns WHERE id = $1`, t.ID).Scan(&runtime, &collect, &lane, &ownFolder, &atWork, &settled, &idleSince, &baseJSON); err != nil {
			return nil, err
		}
		if !ownFolder {
			lane = ""
		}
		if settled != nil {
			if ownFolder && collect == "" && (t.Status == TurnSucceeded || t.Status == TurnFailed) {
				// an older server settled it, and could not sync its folder
				return nil, e.queueCollect(ctx, tx, t, runtime, lane, baseJSON, now)
			}
			return nil, nil
		}
		if t.Status == TurnCanceled && runtime == RuntimeContainer && t.Host != "" {
			return nil, e.removeCanceledContainer(ctx, tx, account, t, collect, now)
		}
		if t.Status != TurnSucceeded && t.Status != TurnFailed {
			return nil, nil
		}
		// A container turn that was at work and ended before its start command's result came had an agent all the same.
		ran := t.AgentID != "" || runtime == RuntimeContainer && atWork
		if ran && t.AgentID == "" && t.FinishedAt != nil && now.Sub(*t.FinishedAt) < doneWaitMax {
			// Its result says which agent the lane goes on with (endedStartTx): wait for it, but not for one that is lost.
			if starting, err := startUnderWay(ctx, tx, t.ID, now); err != nil || starting {
				e.wakeIn(min(doneWaitMax-now.Sub(*t.FinishedAt), idlePoll))
				return nil, err
			}
		}
		if runtime == RuntimeContainer && t.FinishedAt != nil && now.Sub(*t.FinishedAt) < doneWaitMax {
			// What its host refused as it ended waits for a turn of its own, and must not go with this one's answer.
			var pending bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_messages WHERE turn_id = $1 AND steer_command_id IS NOT NULL AND steered_at IS NULL)`, t.ID).Scan(&pending); err != nil {
				return nil, err
			} else if pending {
				e.wakeIn(min(doneWaitMax-now.Sub(*t.FinishedAt), idlePoll))
				return nil, nil
			}
		}
		var out []pending
		postedFinal := false
		saysMore := t.Kind != KindReflect // a reflection that ended itself has no more to say
		if t.Status == TurnSucceeded && runtime == RuntimeContainer && t.Outcome != "no_change" && saysMore && idleSince == nil {
			// A container turn ended itself (`intelligence bot done`) before its watcher called
			// FinishContainer: wait until FinishContainer arrives (which stamps idle_since and
			// kicks the engine) up to doneWaitMax, so trailing final text is not lost and the
			// container is not collected while the agent is still writing.
			if t.FinishedAt != nil && now.Sub(*t.FinishedAt) < doneWaitMax {
				e.wakeIn(min(doneWaitMax-now.Sub(*t.FinishedAt), idlePoll))
				return nil, nil
			}
		}
		if !answerChecked && runtime == RuntimePaseo && t.Status == TurnSucceeded && needsFinalCheck(t) && saysMore {
			// It ended itself (`intelligence bot done`), or settled after a restart: wait until its
			// agent is idle and its transcript has caught up (up to doneWaitMax) before reading
			// final text, notifying, or collecting.
			overLimit := t.FinishedAt != nil && now.Sub(*t.FinishedAt) >= doneWaitMax
			st, err := doneAgentStateTx(ctx, tx, t.ID)
			if err != nil {
				return nil, err
			}
			if !overLimit {
				switch {
				case !st.known || st.status == "error" || st.status == "closed":
					wait := e.settle()
					if !st.whole() { // what it says may be cut; with nothing to post there is nothing to cut
						text, err := finalTranscriptTextTx(ctx, tx, t)
						if err != nil {
							return nil, err
						}
						if text != "" {
							wait = lateGrace
						}
					}
					if t.FinishedAt != nil && now.Sub(*t.FinishedAt) < wait {
						e.wakeIn(min(wait-now.Sub(*t.FinishedAt), idlePoll))
						return nil, nil
					}
				case st.status != "idle":
					if idleSince != nil {
						if _, err := tx.Exec(ctx, `UPDATE bot_turns SET idle_since = NULL WHERE id = $1`, t.ID); err != nil {
							return nil, err
						}
					}
					wait := idlePoll
					if t.FinishedAt != nil {
						wait = min(wait, t.FinishedAt.Add(doneWaitMax).Sub(now))
					}
					e.wakeIn(max(wait, time.Millisecond))
					return nil, nil
				default:
					// Agent reports idle: ensure the idle is not stale relative to the turn's newest
					// transcript entry, then wait for the transcript to be whole: settle once it is, else doneGrace,
					// or lateGrace when its last text may be a first piece.
					base := now
					if t.FinishedAt != nil {
						base = *t.FinishedAt
					}
					staleIdle := st.lastAt != nil && (st.updatedAt == nil || st.updatedAt.Before(*st.lastAt)) &&
						now.Sub(latest(base, st.receivedAt)) < lateGrace
					if staleIdle {
						if idleSince != nil {
							if _, err := tx.Exec(ctx, `UPDATE bot_turns SET idle_since = NULL WHERE id = $1`, t.ID); err != nil {
								return nil, err
							}
						}
						e.wakeIn(idlePoll)
						return nil, nil
					}
					if idleSince == nil {
						idleSince = &now
						if _, err := tx.Exec(ctx, `UPDATE bot_turns SET idle_since = $2 WHERE id = $1`, t.ID, now); err != nil {
							return nil, err
						}
					}
					left := latest(*idleSince, st.receivedAt).Add(doneGrace).Sub(now)
					if st.whole() {
						left = min(left, latest(base, st.receivedAt).Add(e.settle()).Sub(now))
					} else if st.beganLast() {
						left = max(left, idleSince.Add(lateGrace).Sub(now))
					}
					if t.FinishedAt != nil {
						left = min(left, t.FinishedAt.Add(doneWaitMax).Sub(now))
					}
					if left > 0 {
						e.wakeIn(min(left, idlePoll))
						return nil, nil
					}
				}
			}
			lastMsg, err := lastTurnAssistantMessage(ctx, tx, t)
			if err != nil {
				return nil, err
			}
			var o string
			provErr, failed := DetectProviderError(t.Provider, lastMsg)
			if failed { // but as it wrote its answer again
				_, again, err := secondFinalTx(ctx, tx, t)
				if err != nil {
					return nil, err
				}
				failed = !again
			}
			if !failed {
				if o, provErr, err = takeFinalAnswer(ctx, tx, account, t, st.whole(), now); err != nil {
					return nil, err
				}
				failed = provErr != ""
			}
			if failed {
				retried, p, err := providerErrorFailedTx(ctx, tx, account, t, provErr, now)
				if err != nil {
					return nil, err
				}
				kick = retried
				out = addPending(out, p)
				t.Status, t.Outcome, t.Replied = TurnFailed, "failed", false
			} else if o != "" {
				if _, err := tx.Exec(ctx, `UPDATE bot_turns SET outcome = $2 WHERE id = $1`, t.ID, o); err != nil {
					return nil, err
				}
				t.Outcome, t.Replied = o, o == "replied"
				postedFinal = o == "replied"
				if postedFinal {
					e.Store.lookAtPostedTx(ctx, tx, t, now)
				}
				if err := publish(ctx, tx, account, t.BotID); err != nil {
					return nil, err
				}
			}
		}
		if !postedFinal && t.Status == TurnSucceeded && t.Kind != KindComms && t.Replied && t.Host != "" && t.AgentID != "" {
			msgID, err := latestTurnBotMessageID(ctx, tx, t.ID)
			if err != nil {
				return nil, err
			}
			if msgID != nil {
				added, err := captureTurnMCPAppsTx(ctx, tx, account, t, *msgID, now)
				if err != nil {
					return nil, err
				}
				if added {
					if err := publish(ctx, tx, account, t.BotID); err != nil {
						return nil, err
					}
				}
			}
		}
		if t.Kind == KindComms {
			if _, err := captureTurnMCPAppsTx(ctx, tx, account, t, 0, now); err != nil {
				return nil, err
			}
			if err := topicTurnSettledTx(ctx, tx, account, t, now); err != nil {
				return nil, err
			}
		}
		b, err := loadBotAny(ctx, tx, account, t.BotID)
		if err != nil {
			return nil, err
		}
		if collect == "" && t.Host != "" && ran {
			if err := e.queueCollect(ctx, tx, t, runtime, lane, baseJSON, now); err != nil {
				return nil, err
			}
		}
		goalNotified, goalPushes, goalKick, err := e.settleGoalTurnTx(ctx, tx, account, b, t, now)
		if err != nil {
			return nil, err
		}
		out = append(out, goalPushes...)
		kick = kick || goalKick
		apart, err := unheardJoinedTx(ctx, tx, t, now) // before its answer goes to those who wrote to it
		if err != nil {
			return nil, err
		}
		returned, err := returnAnswersTx(ctx, tx, b, t, now)
		if err != nil {
			return nil, err
		}
		post, passed, err := reportTx(ctx, tx, b, t, now)
		if err != nil {
			return nil, err
		}
		out = addPending(out, post)
		kick = kick || returned || passed || apart
		if post != nil {
			goalNotified = true
		}
		if !goalNotified {
			p, err := replyNoticeTx(ctx, tx, b, t, now)
			if err != nil {
				return nil, err
			}
			out = addPending(out, p)
		}
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET settled_at = $2 WHERE id = $1`, t.ID, now)
		return out, err
	})
	if err == nil && kick {
		e.Kick()
	}
	return err
}

// replyNoticeTx tells the owner of the reply of succeeded turn t (or of the try before it) when they had a
// message in it and it sent no notice of its own.
func replyNoticeTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, now time.Time) (*pending, error) {
	if t.NotifyCount > 0 || t.Status != TurnSucceeded {
		return nil, nil
	}
	replyTurnID := ""
	if t.Replied {
		replyTurnID = t.ID
	}
	prevNotified := false
	if t.RetryOfTurnID != nil {
		var prevReplied bool
		var prevCount int
		if err := tx.QueryRow(ctx, `SELECT replied, notify_count FROM bot_turns WHERE id = $1::uuid`, *t.RetryOfTurnID).Scan(&prevReplied, &prevCount); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		prevNotified = prevCount > 0
		if replyTurnID == "" && prevReplied {
			replyTurnID = *t.RetryOfTurnID
		}
	}
	if replyTurnID != "" && !prevNotified {
		hasOwner, err := turnHasOwnerMessageTx(ctx, tx, t.ID)
		if err != nil {
			return nil, err
		}
		if hasOwner {
			var replyMsgID int64
			var body string
			err := tx.QueryRow(ctx, `SELECT id, body FROM bot_messages WHERE turn_id = $1 AND role = 'bot' AND NOT ack ORDER BY id DESC LIMIT 1`, replyTurnID).Scan(&replyMsgID, &body)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
			kind, title := "bot_reply", b.Name
			if t.Kind != "message" {
				kind = "bot_alert"
				var name string
				if t.RoutineID != nil {
					_ = tx.QueryRow(ctx, `SELECT name FROM bot_routines WHERE id = $1`, *t.RoutineID).Scan(&name)
				}
				if name != "" {
					title = b.Name + ": " + name
				}
			}
			return turnNoticeMessageTx(ctx, tx, b, t.ID, t.ThreadID, replyMsgID, kind, title, body, now)
		}
	}
	return nil, nil
}

// queueCollect queues the sync of finished turn t's workspace: its lane's own folder, or with no
// lane the bot's main one (or its container). One that cannot be queued is given up.
func (e *Engine) queueCollect(ctx context.Context, tx pgx.Tx, t Turn, runtime, lane string, baseJSON []byte, now time.Time) error {
	base := map[string]string{}
	_ = json.Unmarshal(baseJSON, &base)
	var keep *hostclient.BotSessionKeep
	if runtime == RuntimeContainer {
		var err error
		if keep, err = sessionToKeepTx(ctx, tx, t); err != nil {
			return err
		}
	}
	var d Dispatch
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		var err error
		d, err = e.launcher(runtime).CollectWorkspace(ctx, sp, CollectSpec{Account: t.Account, Host: t.Host, Now: now,
			Args: hostclient.BotWorkspaceCollectArgs{BotID: t.BotID, TurnID: t.ID, LaneID: lane, Base: base, KeepSession: keep}})
		return err
	})
	switch {
	case err != nil:
		e.logf("bot %s turn %s: workspace sync not queued: %v", t.BotID, t.ID, err)
		if lane != "" { // it holds its lane until collected
			_, err = tx.Exec(ctx, `UPDATE bot_turns SET collected_at = $2 WHERE id = $1`, t.ID, now)
			return err
		}
		return nil
	case lane != "":
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET lane_collect_command_id = $2 WHERE id = $1`, t.ID, d.CommandID)
	default:
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET collect_command_id = $2 WHERE id = $1`, t.ID, d.CommandID)
	}
	return err
}

// removeCanceledContainer settles a canceled container turn that a host took: it queues the
// removal of the turn's container (bot_workspace_collect with discard, so nothing its agent left is
// synced) once the turn's start command has finished, so the removal never overtakes the
// container's creation; a start still under way leaves the turn for a later pass.
func (e *Engine) removeCanceledContainer(ctx context.Context, tx pgx.Tx, account int64, t Turn, collect string, now time.Time) error {
	if collect == "" {
		if starting, err := startUnderWay(ctx, tx, t.ID, now); err != nil || starting {
			return err
		}
		var d Dispatch
		err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
			var err error
			d, err = e.launcher(RuntimeContainer).CollectWorkspace(ctx, sp, CollectSpec{Account: account, Host: t.Host, Now: now,
				Args: hostclient.BotWorkspaceCollectArgs{BotID: t.BotID, TurnID: t.ID, Discard: true}})
			return err
		})
		if err != nil {
			e.logf("bot %s turn %s: its container's removal not queued: %v", t.BotID, t.ID, err)
		} else if _, err := tx.Exec(ctx, `UPDATE bot_turns SET collect_command_id = $2 WHERE id = $1`, t.ID, d.CommandID); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET settled_at = $2 WHERE id = $1`, t.ID, now)
	return err
}

// startUnderWay reports whether turn id's start command has yet to end, as of now.
func startUnderWay(ctx context.Context, tx pgx.Tx, id string, now time.Time) (starting bool, err error) {
	err = tx.QueryRow(ctx, `SELECT coalesce((SELECT c.status NOT IN ('succeeded', 'failed', 'expired') AND c.expires_at > $2
			FROM commands c WHERE c.id = t.start_command_id), false)
		FROM bot_turns t WHERE t.id = $1`, id, now).Scan(&starting)
	return starting, err
}

// loadBotAny is the account's bot id, deleted or not.
func loadBotAny(ctx context.Context, q querier, account int64, id string) (Bot, error) {
	return scanBot(q.QueryRow(ctx, `SELECT `+botColumns+` FROM bots b WHERE b.account_id = $1 AND b.id = $2::uuid`, account, id))
}

// sweep follows the engine's commands whose results it may have missed (a server restart) or
// that expired without one.
func (e *Engine) sweep(ctx context.Context) error {
	if err := e.recoverSteers(ctx); err != nil {
		return err
	}
	rows, err := e.Store.DB.Query(ctx, `SELECT c.id::text FROM commands c WHERE c.id IN (
			SELECT start_command_id FROM bot_turns WHERE (status = 'starting' OR agent_id = '' AND (status = 'running'
				OR runtime = 'container' AND settled_at IS NULL AND status IN ('succeeded', 'failed', 'canceled') AND finished_at > $1::timestamptz - interval '1 day')) AND start_command_id IS NOT NULL
			UNION ALL SELECT collect_command_id FROM bot_turns WHERE collect_command_id IS NOT NULL AND collected_at IS NULL
			UNION ALL SELECT lane_collect_command_id FROM bot_turns WHERE lane_collect_command_id IS NOT NULL AND collected_at IS NULL
			UNION ALL SELECT gate_command_id FROM bot_routine_firings WHERE status = 'gating' AND gate_command_id IS NOT NULL
			UNION ALL SELECT note_command_id FROM bot_turns WHERE note_command_id IS NOT NULL
			UNION ALL SELECT wrap_up_command_id FROM bot_turns WHERE wrap_up_command_id IS NOT NULL
			UNION ALL SELECT steer_command_id FROM bot_messages WHERE steer_command_id IS NOT NULL AND steered_at IS NULL)
		AND (c.status IN ('succeeded', 'failed', 'expired') OR c.expires_at <= $1 OR c.status = 'queued' AND c.deliver_by <= $1)
		UNION ALL SELECT c.id::text FROM bot_turn_replaced_starts r JOIN commands c ON c.id = r.command_id
			WHERE r.settled_at IS NULL AND c.status = 'succeeded' LIMIT 500`, e.Store.now())
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		errs = append(errs, e.CommandUpdated(ctx, id))
	}
	return errors.Join(errs...)
}
