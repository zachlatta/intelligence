// Package web serves Intelligence's HTTP interface.
package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/email"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/gatewaybudget"
	"github.com/zachlatta/intelligence/internal/gatewayhealth"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/hostwatch"
	"github.com/zachlatta/intelligence/internal/lead"
	"github.com/zachlatta/intelligence/internal/pdwtokens"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/schedule"
	"github.com/zachlatta/intelligence/internal/scheduler"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/subbroker"
	"github.com/zachlatta/intelligence/internal/timing"
	"github.com/zachlatta/intelligence/internal/voicememo"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/whatsnew"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Config is what the server needs. All app state is in DB; each account reads it through its own
// role, made with Readonly's settings (db.AccountRoles).
type Config struct {
	// ReleaseNotes are the What's New notes that a new account starts with.
	ReleaseNotes []whatsnew.Entry
	// PDWURL, PDWKey and PDWAccount turn voice memo triggers on for the account named PDWAccount.
	PDWURL, PDWKey, PDWAccount string
	// OutlinerURL is the Outliner's origin (OUTLINER_URL): the one site whose proposal cards a bot's
	// chat frames. "": none.
	OutlinerURL string
	// PDWReviewOrigin is PDW's origin (PDW_REVIEW_ORIGIN) when PDWAccount reviews PDW's requests in
	// PDW's own app in a chat, signed in to PDW in the browser (pdw_review.go). "": off.
	PDWReviewOrigin string
	// HostAlerts, when set, gets one phone notification when a host of PDWAccount's stops
	// reporting for hostwatch.After, and one when it reports again (internal/hostwatch),
	// and one when an answer-expected run of PDWAccount's fails (workflow.Engine.Notify).
	// Every account's silent hosts show as a red banner either way. NotifyLocation is the zone
	// the notifications give times in.
	HostAlerts     hostwatch.Notifier
	NotifyLocation *time.Location
	// WorkflowScheduleInterval is how often due workflow schedules are fired (default
	// schedule.Interval).
	WorkflowScheduleInterval time.Duration
	// VoiceMemoInterval is how often PDW's voice memo feed is read (default voicememo.Interval).
	VoiceMemoInterval time.Duration
	// Context is how long the server answers: its listener for fleet changes stops when it ends. Default: never.
	Context context.Context
	// Lead has one server at a time do the background work (New adds it, with Do) while a deploy has
	// two running, and answers GET /readyz. Its owner runs it. Nil: this server does the work, until
	// Context ends, and is always ready.
	Lead *lead.Lead
	// Work is more background work for whichever server leads.
	Work       []func(context.Context)
	Version    string        // the deployed commit, shown on every page and by /healthz
	DB         *pgxpool.Pool // the app's database, migrated (db.Migrate)
	Readonly   *pgxpool.Pool // the same database as the read-only role (db.EnsureReadonlyRole)
	SQLTimeout time.Duration // per SQL API query; default 5s
	BinDir     string        // host binaries, intelligence-<os>-<arch>, served for self-update; "" = none
	// WorkflowContainerRuntime lets workflows with runtime v2 start runs (WORKFLOW_CONTAINER_RUNTIME):
	// the pool scheduler places each and launches its container, where its agents run. It also
	// runs container bots' turns (bot.ContainerLauncher).
	WorkflowContainerRuntime bool
	// WorkflowHostRuntimeOff (WORKFLOW_HOST_RUNTIME=off) ends V1 for new runs (workflow.Engine.HostRuntimeOff).
	WorkflowHostRuntimeOff bool
	// FixedActionsOff (WORKFLOW_FIXED_ACTIONS=off) starts no more fixed actions (workflow.StartFixedAction).
	FixedActionsOff bool
	// BotReplyWords is the most words of a bot's reply its owner is to see at once: a longer one is sent back
	// to the bot once (bot.Store.ReplyWords; BOT_REPLY_LENGTH_CHECK). 0: none is.
	BotReplyWords int
	// BotAskChecks holds a bot's questions to its owner to a live check of what they are about
	// (bot.Store.CheckAsks; BOT_ASK_CHECK).
	BotAskChecks bool
	// HostMonitoringOrder is the hosts Host monitoring (/resources) lists first, in order
	// (HOST_MONITORING_ORDER); remaining hosts follow in their existing order.
	HostMonitoringOrder []string
	// AssemblyAIKey mints the chat box's dictation tokens; "" turns dictation off.
	AssemblyAIKey      string
	AssemblyAITokenURL string   // default AssemblyAI's own
	DictationKeyterms  []string // DICTATION_KEYTERMS: extra comma-separated terms appended to defaults
	Now                func() time.Time
	// Google (GOOGLE_OAUTH_CLIENT_JSON) and EmailKey (CONNECTIONS_KEY) turn email triggers on: an
	// account connects a Gmail mailbox, read every EmailInterval (default email.Interval).
	Google        *email.Google
	EmailKey      *email.Keyring
	EmailInterval time.Duration
	// EmailQuotaRate is the Gmail quota units each mailbox is charged per second (default
	// email.QuotaRate); tests on a fake Gmail raise it.
	EmailQuotaRate int
	PublicURL      string // PUBLIC_URL: the server's origin for Google's redirect; default the request's
	// QueueLimits are when a host is too busy to start another workflow run, which then queues;
	// default workflow.DefaultLimits. Queued runs are checked every QueueInterval (default
	// workflow.QueueEvery), on every host minute and whenever a run ends.
	QueueLimits   *workflow.Limits
	QueueInterval time.Duration
	// SchedulerInterval is how often V2's pool scheduler places container runs and takes back the
	// runs of lost hosts (default scheduler.Every).
	SchedulerInterval time.Duration
	// StreamPing is how often the server pings each host's stream, and StreamPingTimeout how long
	// it waits for the pong before it drops the stream; defaults streamPing and streamPingTimeout.
	StreamPing        time.Duration
	StreamPingTimeout time.Duration
	// AdmissionLogf overrides the workflow engine's admission decision logger (tests).
	AdmissionLogf func(format string, args ...any)
	// VAPID enables Web Push notifications (VAPID_PUBLIC_KEY, VAPID_PRIVATE_KEY, VAPID_SUBJECT).
	// Unset turns Web Push off cleanly. PushHTTP overrides the HTTP client used to post pushes (tests).
	VAPID    *webpush.VAPID
	PushHTTP *http.Client
	// SecretBox seals the temporary secrets Zach gives workflow runs on their asks
	// (INTELLIGENCE_SECRETS_KEY). Nil: the page says storage is not configured and storing returns 503.
	SecretBox *secretbox.Box
	// BrokerEndpoints are the providers' token endpoints the subscription broker refreshes its
	// logins at (subbroker.DefaultEndpoints); the broker runs when SecretBox is set.
	BrokerEndpoints subbroker.Endpoints
	// Timing records every request's route, status and duration (http_requests). Its owner runs
	// it (timing.Recorder.Run), so it can flush after the server has drained. Default: one the
	// server runs itself until Context ends.
	Timing *timing.Recorder
	// DevboxReconciler and DevboxDetector enable on-demand burst devbox lifecycle management and
	// queue-pressure proposals. Nil disables burst devbox autoscaling cleanly.
	DevboxReconciler *devbox.Reconciler
	DevboxDetector   *devbox.Detector
	// DevboxGitToken, DevboxGitUserName, DevboxGitUserEmail provide RAM-only HTTPS GitHub
	// credentials synced to active ephemeral devboxes through POST /api/broker/leases/sync.
	DevboxGitToken      string
	DevboxGitUserName   string
	DevboxGitUserEmail  string
	DevboxTailnetDomain string
	// DevboxPDW gives each host the broker leases to with PDW access (broker_lease_hosts.pdw)
	// read-only PDW: a key to hostPDW, synced RAM-only through POST /api/broker/leases/sync
	// and revoked at teardown (internal/pdwtokens). Needs SecretBox. Nil: off.
	DevboxPDW *pdwtokens.Config
	// DevboxPDWIngest is the upload-only PDW key each active ephemeral devbox gets RAM-only in its
	// lease sync, for its agent-sessions uploader (pdwtokens.ParseIngest). Nil: off.
	DevboxPDWIngest *devboxsecrets.PDWIngest
	// GatewayDefaultCapTokens is a V2 gateway token's token cap when none is asked for and its
	// workflow has no baseline yet (zero: runcreds.DefaultCapTokens).
	GatewayDefaultCapTokens int64
	// RuntimeImagePublishers are the permanent hosts that may publish V2 runtime images
	// (RUNTIME_IMAGE_PUBLISHERS, POST /api/runtime-images); none: nobody may.
	RuntimeImagePublishers []string
	// RunCheckpoints is the object storage V2 run checkpoints are uploaded to and restored from
	// (RUN_CHECKPOINTS_S3_*), with presigned URLs; nil answers the checkpoint routes 503.
	RunCheckpoints *devbox.ObjectStore
	// GitCredentials is the secret broker's client (BROKER_SOCKET), for V2 containers' git
	// read tokens; nil answers the route 503.
	GitCredentials GitCredentials
	// SecretRequests is the secret broker's client (BROKER_SOCKET) for a V2 run container's
	// admission: the secrets its workflow declares (its PDW access) are requested when the
	// container's run credential is minted; nil requests none, so the broker grants none.
	SecretRequests SecretRequests
	// RepoChecker inspects a repository's GitHub App permissions, branch protection, and
	// .intelligence/{queue.txt,release.json} via the secret broker (POST /v1/github/check-repo).
	// When nil, the server checks whether Releases.Broker, GitCredentials, or SecretRequests
	// implements GitHubRepoChecker (all three are *secretbroker.Client in production).
	RepoChecker GitHubRepoChecker
	// GatewayURL is optionally returned to container merge trains when minting train credentials.
	// Empty lets each host fall back to its own configured gateway URL.
	GatewayURL string
	// GitHubAccess is the secret broker's client (BROKER_SOCKET) for whether the account's GitHub
	// App reaches a repository. Nil: no App is configured.
	GitHubAccess GitHubAccess
	// SeedWorkflows gives each account the workflows Intelligence comes with ("Set up a
	// repository"), as the server starts and once an account has a workflow of its own.
	SeedWorkflows bool
	// EmbedSigningKey (EMBED_SIGNING_KEY) optionally overrides the HMAC-SHA256 key used to sign presigned MCP App
	// embed tokens; when empty, a domain-separated key is derived from the server's database
	// read-only password. EmbedTokenTTL sets how long presigned embed links stay valid (default 24h).
	EmbedSigningKey []byte
	EmbedTokenTTL   time.Duration
	// BotInterval is how often the bot engine runs a pass on its own (bot.Tick when 0); it also
	// runs one as soon as a message is posted or one of its host commands finishes.
	BotInterval time.Duration
	// Releases sets the server up for the merge queue's releases (RELEASE_*); its zero value makes none.
	Releases ReleaseConfig
}

type app struct {
	displays         boxHub
	cfg              Config
	started          time.Time // a deploy that failed before it is no news
	routes           *http.ServeMux
	store            *accounts.Store
	reg              *fleet.Registry // as the owner: for the host streams and for writes
	changes          *fleet.Changes
	wf               *workflow.Engine  // as the owner: workflows and their runs
	schedules        *schedule.Service // workflow schedules: fires them and changes them
	mail             *email.Service    // reads connected mailboxes; nil when email triggers are off
	broker           *subbroker.Broker
	sessions         *devbox.SessionRelay // devboxes' session files on their way to a permanent host; nil: off
	pdwTokens        *pdwtokens.Issuer    // nil: hosts get no PDW access
	runCreds         *runcreds.Store      // V2 run credentials (irt_) and gateway tokens (igt_)
	secretAdmin      *secretbroker.Admin  // V2 secret broker policy: catalog, grants, approval decisions
	devboxRec        *devbox.Reconciler
	devboxDet        *devbox.Detector
	sched            *scheduler.Scheduler
	push             *webpush.Store // nil when VAPID is unset
	sseKeepalive     time.Duration  // override for tests; default defaultSSEInterval
	sseTerminalGrace time.Duration  // override for tests; default defaultSSETerminalGrace
	queueKicks       chan struct{}  // pending background queue pass (kickQueue); nil: passes run inline
	botsSignKey      []byte
	panelProofKey    []byte // signs the browser proof cookie of Bots panels
	panelActions     panelActions
	embedSignKey     []byte      // 32-byte HMAC-SHA256 key for presigned /embed/* tokens
	bots             *bot.Store  // bots: their definitions, files, threads, turns and routines
	botEngine        *bot.Engine // runs bots' turns and routines (internal/bot/engine.go)
	refusals         *audit.RefusalLimiter
	waits            *pageWaits // what browsers waiting for a page wait for (page_loads)

	releases       map[releaseKey]*workflow.ReleaseSettings // what the engine is bound to, keyed by (account, repo); empty: this server makes no releases
	releaseStreams releaseStreams                           // the streams here that release commands are signed on

	needsLooks func(every time.Duration) <-chan time.Time // the Needs you list's clock in tests; nil: a time.Ticker
}

//go:embed index.html
var indexHTML string

var indexTmpl = template.Must(template.Must(template.New("index").Funcs(localFuncs).Funcs(template.FuncMap{
	"ago":            ago,
	"agents":         agentSummary,
	"short":          short,
	"shortID":        func(id string) string { return id[:min(7, len(id))] }, // the prefix the paseo CLI accepts
	"plural":         plural,
	"allAgents":      allAgents,
	"idleWorkspaces": idleWorkspaces,
	"foldWorkspaces": foldWorkspaces,
	"workspaceRows": func(host string, list []fleet.WorkspaceAgents, res *fleet.HostNow, now time.Time) workspaceRows {
		return workspaceRows{Host: host, Workspaces: list, Mem: res, Now: now}
	},
	"openWorkspace": openWorkspace,
	"agentRows": func(host string, agents []fleet.AgentView, res *fleet.HostNow, now time.Time) agentRows {
		return agentRows{Host: host, Agents: agents, Mem: res, Now: now}
	},
	"running":      runningAgents,
	"working":      working,
	"losesChanges": losesChanges,
	"optInt": func(v *int) string {
		if v == nil {
			return ""
		}
		return strconv.Itoa(*v)
	},
	"optFloat": func(v *float64) string {
		if v == nil {
			return ""
		}
		return strconv.FormatFloat(*v, 'f', -1, 64)
	},
	"optGiB": func(v *int64) string {
		if v == nil {
			return ""
		}
		return strconv.FormatFloat(float64(*v)/(1<<30), 'f', -1, 64)
	},
	"gibVal": func(v int64) string {
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(v)/(1<<30)), ".0")
	},
}).Funcs(usageFuncs).Funcs(hostFuncs).Parse(indexHTML)).Parse(planHTML + layoutHTML))

// New returns the app's HTTP handler.
func New(cfg Config) http.Handler {
	return newHandler(cfg, true)
}

// NewServer is New, and what waits for the work of releases once its lifetime has ended. Call that after
// the hosts' streams have ended too: a host's last message can start more of it.
func NewServer(cfg Config) (http.Handler, func(context.Context) error) {
	h, a := newHandlerApp(cfg, true)
	return h, a.wf.WaitReleases
}

// newHandler can leave workers to a synchronous test driver. New always starts them.
func newHandler(cfg Config, workers bool) http.Handler {
	h, _ := newHandlerApp(cfg, workers)
	return h
}

func newHandlerApp(cfg Config, workers bool) (http.Handler, *app) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.SQLTimeout == 0 {
		cfg.SQLTimeout = 5 * time.Second
	}
	if cfg.StreamPing == 0 {
		cfg.StreamPing = streamPing
	}
	if cfg.StreamPingTimeout == 0 {
		cfg.StreamPingTimeout = streamPingTimeout
	}
	if cfg.Context == nil {
		cfg.Context = context.Background()
	}
	if cfg.AssemblyAITokenURL == "" {
		cfg.AssemblyAITokenURL = assemblyAITokenURL
	}
	if cfg.Timing == nil {
		cfg.Timing = timing.New(cfg.DB, timing.QueueSize)
		if workers {
			go cfg.Timing.Run(cfg.Context, timing.FlushEvery)
		}
	}
	reg := fleet.New(cfg.DB)
	changes := fleet.NewChanges(cfg.DB)
	if workers {
		go changes.Run(cfg.Context)
	}
	roles := db.NewAccountRoles(cfg.DB, cfg.Readonly)
	context.AfterFunc(cfg.Context, roles.Close)
	store := accounts.New(cfg.DB, roles)
	store.Now = cfg.Now
	store.SignInKey = deriveServerKey(cfg, "intelligence-sign-in-backoff:v1")
	store.Joined = func(ctx context.Context, tx pgx.Tx, account int64) error {
		return whatsnew.Give(ctx, tx, account, cfg.ReleaseNotes)
	}
	a := &app{cfg: cfg, started: time.Now(), routes: http.NewServeMux(), store: store, reg: reg, changes: changes, wf: workflow.NewEngine(cfg.DB, cfg.Now), embedSignKey: deriveEmbedSignKey(cfg), botsSignKey: deriveServerKey(cfg, "intelligence-bots-panel:v1"), panelProofKey: deriveServerKey(cfg, "intelligence-bots-panel-cookie:v1"), refusals: audit.DefaultRefusalLimiter(cfg.Now), waits: newPageWaits(time.Now)}
	a.wf.ContainerRuntime = cfg.WorkflowContainerRuntime
	a.wf.HostRuntimeOff = cfg.WorkflowHostRuntimeOff
	a.wf.RepositoryAccess = a.requireRepositoryAccess
	a.wf.FixedActionsOff = cfg.FixedActionsOff
	a.wf.Version = cfg.Version
	a.wf.HomeZone = cfg.NotifyLocation
	a.wf.Changes = changes
	if cfg.VAPID != nil {
		a.push = &webpush.Store{
			DB:     cfg.DB,
			Client: &webpush.Client{VAPID: cfg.VAPID, HTTP: cfg.PushHTTP, Now: cfg.Now},
			Now:    cfg.Now,
		}
		a.wf.Push = a.push
	}
	a.bots = &bot.Store{DB: cfg.DB, Now: cfg.Now, ReplyWords: cfg.BotReplyWords, CheckAsks: cfg.BotAskChecks}
	a.wf.BotProposals, a.wf.PostProposals = a.bots, a.bots
	if a.push != nil {
		a.bots.Push = a.push
	}
	a.botEngine = bot.NewEngine(a.bots)
	a.wf.Posted = a.botEngine.Kick
	a.botEngine.HomeZone = cfg.NotifyLocation
	a.botEngine.PublicURL = cfg.PublicURL
	a.botEngine.Paseo = bot.PaseoLauncher{Room: a.wf} // a turn goes where a run with no host of its own would: the most room
	a.botEngine.Models = a.wf                         // a bot on a model group gets its model from the group's suggestions
	a.botEngine.Changes = changes                     // a turn's agent going idle ends it at once, not at the next tick; a gate test wakes as its command finishes
	if cfg.WorkflowContainerRuntime {
		// Container bots run on the V2 runtime only while the server has it on; off, their turns
		// fail with ErrContainerV2 as before.
		a.botEngine.Container = bot.ContainerLauncher{Version: cfg.Version}
	}
	a.wf.Notify = cfg.HostAlerts
	a.wf.NotifyAccount = cfg.PDWAccount
	a.wf.SecretBox = cfg.SecretBox
	if cfg.RunCheckpoints != nil {
		a.wf.Bundles = cfg.RunCheckpoints // signed changes for the merge queue go where checkpoints go
	}
	a.wf.Logf = cfg.AdmissionLogf
	a.runCreds = &runcreds.Store{DB: cfg.DB, Now: cfg.Now, DefaultCapTokens: cfg.GatewayDefaultCapTokens}
	a.wf.RunCreds = a.runCreds
	a.wf.GatewayURL = cfg.GatewayURL
	if checker := repoChecker(cfg); cfg.WorkflowContainerRuntime && cfg.SecretBox != nil && cfg.RunCheckpoints != nil && checker != nil {
		a.wf.ContainerReleases = true
		a.wf.ReadBranch = func(ctx context.Context, account int64, repo, branch string) (secretbroker.GitHubRepoCheck, error) {
			return checker.GitHubCheckRepo(ctx, secretbroker.GitHubCheckRepoRequest{AccountID: account, Repo: repo, Branch: branch, History: true})
		}
		a.wf.CheckRepo = func(ctx context.Context, account int64, repo, branch string) (secretbroker.GitHubRepoCheck, error) {
			return checker.GitHubCheckRepo(ctx, secretbroker.GitHubCheckRepoRequest{
				AccountID: account,
				Repo:      repo,
				Branch:    branch,
			})
		}
	}
	a.bindReleases(cfg) // before any request or background work
	observeReleases := func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := a.wf.RefreshReleaseStatuses(ctx); err != nil && ctx.Err() != context.Canceled {
			log.Printf("initial merge queue release status: %v", err)
		}
	}
	if cfg.DB != nil && cfg.Lead == nil {
		observeReleases(cfg.Context)
	}
	a.schedules = &schedule.Service{DB: cfg.DB, Engine: a.wf, Now: cfg.Now, Started: a.kickQueue}
	a.wf.ScheduleProposals, a.bots.Schedules = a.schedules, a.schedules
	a.broker = &subbroker.Broker{DB: cfg.DB, Box: cfg.SecretBox, Endpoints: cfg.BrokerEndpoints, Now: cfg.Now}
	a.secretAdmin = &secretbroker.Admin{DB: cfg.DB, Now: cfg.Now}
	if a.pdwTokens = pdwtokens.NewIssuer(cfg.DevboxPDW, cfg.DB, cfg.SecretBox); a.pdwTokens != nil {
		a.pdwTokens.Now = cfg.Now
	}
	a.sessions = sessionRelay(cfg)
	a.devboxRec = cfg.DevboxReconciler
	a.devboxDet = cfg.DevboxDetector
	if a.devboxRec != nil {
		a.devboxRec.SessionRelay = a.sessions != nil
		if a.devboxRec.DB == nil {
			a.devboxRec.DB = cfg.DB
		}
		if a.devboxRec.Runs == nil {
			a.devboxRec.Runs = a.wf
		}
		if a.devboxRec.Push == nil && a.push != nil {
			a.devboxRec.Push = a.push
		}
		if a.devboxRec.RunCreds == nil {
			a.devboxRec.RunCreds = a.runCreds
		}
		if a.devboxRec.Now == nil {
			a.devboxRec.Now = cfg.Now
		}
		if a.devboxRec.Images != nil && a.devboxRec.Images.DB == nil {
			a.devboxRec.Images.DB = cfg.DB
		}
	}
	if a.devboxDet != nil {
		if a.devboxDet.DB == nil {
			a.devboxDet.DB = cfg.DB
		}
		if a.devboxDet.Reconciler == nil {
			a.devboxDet.Reconciler = a.devboxRec
		}
		if a.devboxDet.Push == nil && a.push != nil {
			a.devboxDet.Push = a.push
		}
		if a.devboxDet.Now == nil {
			a.devboxDet.Now = cfg.Now
		}
	}
	if cfg.QueueLimits != nil {
		a.wf.Limits = *cfg.QueueLimits
	}
	if cfg.QueueInterval == 0 {
		cfg.QueueInterval = workflow.QueueEvery
	}
	a.sched = &scheduler.Scheduler{DB: cfg.DB, Now: cfg.Now, Changes: changes, QueueFailure: a.wf.ContainerQueueFailure}
	if cfg.WorkflowContainerRuntime {
		a.sched.Launch = a.wf.LaunchContainer
	}
	// the background work of whichever server leads: each ends with its context
	work := slices.Clone(cfg.Work)
	do := func(w func(context.Context)) { work = append(work, w) }
	if cfg.DB != nil && cfg.Lead != nil {
		do(observeReleases) // not before: the hosts' streams are on the server that leads, so another sees none
	}
	if workers {
		// requests leave their queue passes and follow-up work to the background, so they answer
		// as soon as their own change commits
		a.queueKicks = make(chan struct{}, 1)
		go a.runQueueKicks(cfg.Context, a.startQueued)
		a.wf.Deferred = a.background
		do(func(ctx context.Context) { a.wf.RunQueue(ctx, cfg.QueueInterval) })
		// V2 container runs: placed on their pool's hosts, and again when a host is lost. V1 runs
		// and paseo hosts are the queue's.
		do(func(ctx context.Context) { a.sched.Run(ctx, cfg.SchedulerInterval) })
		do(func(ctx context.Context) { a.schedules.Run(ctx, cfg.WorkflowScheduleInterval) }) // workflow schedules: fires their due slots
		do(func(ctx context.Context) { a.botEngine.Run(ctx, cfg.BotInterval) })              // bots: routines, turns and their reconciliation
		do(a.sweepBoxes)
		do(a.wf.RunStartRetries)
		do(a.wf.RunLandingPlaces)
		do(a.wf.RunStallWatchdog)
		do(a.wf.RunInterruptionRecovery)
		do(a.wf.RunModelQuotaWatcher)
		do(a.wf.RunSecretPurge)
		if cfg.SecretBox != nil {
			do(func(ctx context.Context) { a.broker.Run(ctx, time.Minute) }) // the only refresher of the broker's logins
		}
		do(func(ctx context.Context) { a.runCreds.Run(ctx, time.Minute, log.Printf) }) // revokes idle and hard-expired run credentials
		// one push for each scope the gateway refused for being over its token cap
		budgets := &gatewaybudget.Notifier{DB: cfg.DB, Now: cfg.Now}
		if a.push != nil {
			budgets.Push = a.push
		}
		do(func(ctx context.Context) { budgets.Run(ctx, time.Minute) })
		// one alert per dependent account when the gateway's heartbeat goes stale, one when it is back
		gwHealth := &gatewayhealth.Watcher{DB: cfg.DB, Now: cfg.Now}
		if a.push != nil {
			gwHealth.Push = a.push
		}
		do(func(ctx context.Context) { gwHealth.Run(ctx, time.Minute) })
		if a.pdwTokens != nil {
			do(func(ctx context.Context) { a.pdwTokens.Run(ctx, time.Minute) }) // expires and revokes hosts' PDW tokens
		}
		if a.devboxRec != nil {
			do(func(ctx context.Context) {
				a.devboxRec.Run(ctx)
				// the next server resumes these boxes at once, not when their leases run out
				if !a.devboxRec.Drain(5 * time.Second) {
					log.Print("devbox: some provisioning did not hand over in time; the next server resumes it once its lease runs out")
				}
			})
		}
		if a.devboxDet != nil {
			do(a.devboxDet.Run)
		}
		do(func(ctx context.Context) {
			watch := &hostwatch.Watcher{DB: cfg.DB, Notify: cfg.HostAlerts, Push: a.wf.Push, Account: cfg.PDWAccount, Location: cfg.NotifyLocation,
				Started: cfg.Now(), Now: cfg.Now} // hosts come to a server as it starts to lead
			watch.Run(ctx)
		})
	}
	if cfg.PDWURL != "" && cfg.PDWKey != "" && cfg.PDWAccount != "" {
		voice := &voicememo.Service{DB: cfg.DB, Engine: a.wf, URL: cfg.PDWURL, Key: cfg.PDWKey, Username: cfg.PDWAccount, Interval: cfg.VoiceMemoInterval}
		if workers {
			do(voice.Run)
		}
	}
	if cfg.Google != nil && cfg.EmailKey != nil {
		a.mail = &email.Service{DB: cfg.DB, Engine: a.wf, Google: cfg.Google, Key: cfg.EmailKey, Now: cfg.Now, QuotaRate: cfg.EmailQuotaRate}
		interval := cfg.EmailInterval
		if interval == 0 {
			interval = email.Interval
		}
		if workers {
			do(func(ctx context.Context) { a.mail.Run(ctx, interval) })
		}
	}
	if workers {
		for _, w := range work {
			if cfg.Lead != nil {
				cfg.Lead.Do(w)
			} else {
				go w(cfg.Context)
			}
		}
	}
	if cfg.SeedWorkflows {
		a.wf.SeedRepositorySetupLogged(cfg.Context)
	}
	mux := a.routes
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if cfg.Lead != nil {
			if st := cfg.Lead.State(); st == lead.Aside || st == lead.Left {
				writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"status": st.String(), "version": cfg.Version})
				return
			}
		}
		if err := cfg.DB.Ping(ctx); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "database unreachable", "version": cfg.Version})
			return
		}
		writeJSON(w, map[string]string{"status": "ok", "version": cfg.Version, "database": "ok"})
	})
	mux.HandleFunc("POST /api/accounts", a.signUp)
	mux.HandleFunc("POST /api/session", a.signIn)
	mux.HandleFunc("DELETE /api/session", a.signOut)
	mux.HandleFunc("DELETE /api/sessions/{id}", a.write(a.revokeSession))
	mux.HandleFunc("PUT /api/account/password", a.write(a.changePassword))
	mux.HandleFunc("POST /api/mcp-tokens", a.write(a.createMCPToken))
	mux.HandleFunc("DELETE /api/mcp-tokens/{id}", a.write(a.revokeMCPToken))
	mux.HandleFunc("/mcp", a.mcp)
	mux.HandleFunc("/mcp/{$}", a.mcp)
	mux.HandleFunc("GET /login", loginPage(cfg))
	mux.HandleFunc("GET "+pdwSigninPath, pdwSignin(cfg))
	mux.HandleFunc("GET /pdw_signin.js", pdwSigninScript)
	mux.HandleFunc("GET /manifest.webmanifest", manifestAsset)
	mux.HandleFunc("GET /sw.js", serviceWorkerScript)
	mux.HandleFunc("GET /pwa.js", pwaScript)
	mux.HandleFunc("GET /bots-shell", botsShell(cfg))
	mux.HandleFunc("GET /bots_saved.js", botsSavedScript)
	mux.HandleFunc("GET /icon.svg", iconSVGAsset)
	mux.HandleFunc("GET /icon-192.png", icon192Asset)
	mux.HandleFunc("GET /icon-512.png", icon512Asset)
	mux.HandleFunc("GET /icon-maskable-192.png", iconMaskable192Asset)
	mux.HandleFunc("GET /icon-maskable-512.png", iconMaskable512Asset)
	mux.HandleFunc("GET /apple-touch-icon.png", appleTouchIconAsset)
	mux.HandleFunc("GET /notification-badge.png", notificationBadgeAsset)
	mux.HandleFunc("POST /api/push-subscriptions", a.write(a.savePushSubscription))
	mux.HandleFunc("DELETE /api/push-subscriptions", a.write(a.deletePushSubscriptionByEndpoint))
	mux.HandleFunc("DELETE /api/push-subscriptions/{id}", a.write(a.deletePushSubscriptionByID))
	mux.HandleFunc("POST /api/push-subscriptions/card-close", a.write(a.confirmCardClose))
	mux.HandleFunc("POST /api/push-subscriptions/test", a.write(a.testPushNotification))
	mux.HandleFunc("GET /api/notifications/stream", a.read(a.notificationStream))
	mux.HandleFunc("GET /ui.css", stylesheet)
	mux.HandleFunc("GET /dictation.js", dictationScript)
	mux.HandleFunc("GET /dictation_tap.js", dictationTap)
	mux.HandleFunc("GET /attachments.js", attachmentsScript)
	mux.HandleFunc("POST /api/attachments", a.write(a.uploadAttachment))
	mux.HandleFunc("GET /submitkeys.js", submitKeysScript)
	mux.HandleFunc("GET /nav.js", navScript)
	pageScriptRoutes(mux)
	// What's New: the release notes (whatsnew), and which of them the account has seen
	mux.HandleFunc("GET /whatsnew.js", whatsNewScript)
	mux.HandleFunc("GET /localtime.js", localTimeScript)
	mux.HandleFunc("GET /pageload.js", pageLoadScript)
	mux.HandleFunc(pageProbePath, pageProbe)
	mux.HandleFunc("POST /api/page-loads", a.write(a.recordPageLoad))
	mux.HandleFunc("POST /api/bot-chat-openings", a.write(a.recordBotChatOpening))
	mux.HandleFunc("POST /api/page-errors", a.write(a.recordPageError))
	mux.HandleFunc("GET /whats-new/media/{name}", whatsNewMedia())
	mux.HandleFunc("GET /whats-new", a.page(func(v viewer) http.HandlerFunc { return whatsNewPage(cfg, v) }))
	mux.HandleFunc("POST /api/whats-new/seen", a.write(a.markWhatsNewSeen))
	mux.HandleFunc("GET /audit", a.page(func(v viewer) http.HandlerFunc { return auditPage(cfg, v) }))
	mux.HandleFunc("GET /account", a.page(func(v viewer) http.HandlerFunc { return accountPage(cfg, v) }))
	// hosts: joining an account, and their streams
	mux.HandleFunc("POST /api/host-enrollments", a.enroll)
	mux.HandleFunc("POST /api/host-enrollments/{id}/key", a.collectKey)
	mux.HandleFunc("POST /api/host-enrollments/claim", a.write(a.claimHost))
	mux.HandleFunc("DELETE /api/hosts/{host}", a.write(a.removeHost))
	mux.HandleFunc("POST /api/hosts/{host}/intermittent", a.setIntermittentRoute())
	mux.HandleFunc("POST /api/hosts/{host}/bot-turns", a.setBotTurnsRoute())
	mux.HandleFunc("POST /api/hosts/{host}/archived", a.setArchivedRoute)
	mux.HandleFunc("POST /api/hosts/{host}/runtime", a.write(a.setRuntimeRoute))
	mux.HandleFunc("PUT /api/hosts/{host}/admission", a.setAdmissionOverrideRoute)
	mux.HandleFunc("DELETE /api/hosts/{host}/admission", a.clearAdmissionOverrideRoute)
	mux.HandleFunc("GET "+hostclient.StreamPath("{host}"), stream(a))
	mux.Handle("GET /api/host/binary/{os}/{arch}", binaries(cfg.BinDir))
	mux.HandleFunc("GET /install-host", installHostHandler(cfg))
	// before dev boxes were called hosts: a client of then updates itself from here, and old
	// links to its pages still land
	mux.Handle("GET /api/devbox/binary/{os}/{arch}", binaries(cfg.BinDir))
	mux.HandleFunc("GET /devboxes/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		u := *r.URL
		u.Path, u.RawPath = "/hosts/"+r.PathValue("rest"), ""
		http.Redirect(w, r, u.RequestURI(), http.StatusMovedPermanently)
	})
	// what a signed-in account reads: its own hosts, through its own role
	mux.HandleFunc("GET /api/hosts", a.read(func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			list, err := v.reg.List(r.Context())
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, list)
		}
	}))
	mux.HandleFunc("POST /api/hosts/{host}/commands", a.write(func(v viewer) http.HandlerFunc { return enqueueCommand(a, v) }))
	mux.HandleFunc("GET /api/hosts/{host}/commands/{id}", a.read(func(v viewer) http.HandlerFunc { return showCommand(a, v) }))
	mux.HandleFunc("POST "+dictationTokenPath, a.write(func(viewer) http.HandlerFunc { return dictationToken(cfg) }))
	mux.HandleFunc("GET /api/sql", a.readSQL(func(v viewer) http.HandlerFunc { return sqlHandler(cfg, v.pool) }))
	mux.HandleFunc("POST /api/sql", a.readSQL(func(v viewer) http.HandlerFunc { return sqlHandler(cfg, v.pool) }))
	mux.HandleFunc("POST /api/sql-tokens", a.write(a.createSQLToken))
	mux.HandleFunc("POST /api/sql-tokens/{id}/revoke", a.write(a.revokeSQLToken))
	mux.HandleFunc("GET /api/hosts/resources", a.read(func(v viewer) http.HandlerFunc { return hostResourcesAPI(v.reg) }))
	mux.HandleFunc("GET /api/usage", a.read(func(v viewer) http.HandlerFunc { return usageAPI(v.reg) }))
	mux.HandleFunc("GET /hosts/{host}/workspaces/new", a.page(func(v viewer) http.HandlerFunc { return newWorkspacePage(cfg, v.reg) }))
	mux.HandleFunc("GET /hosts/{host}/workspaces/{ws}/agents/new", a.page(func(v viewer) http.HandlerFunc { return newAgentPage(cfg, v.reg) }))
	mux.HandleFunc("GET /hosts/{host}/workspaces/{ws}/agents", a.read(func(v viewer) http.HandlerFunc { return workspaceAgentsList(cfg, v.reg) }))
	mux.HandleFunc("GET /hosts/{host}/older-workspaces", a.read(func(v viewer) http.HandlerFunc { return olderWorkspacesList(v.reg) }))
	mux.HandleFunc("GET /hosts/{host}/idle-workspaces", a.read(func(v viewer) http.HandlerFunc { return idleWorkspacesList(v.reg) }))
	mux.HandleFunc("GET /hosts/{host}/agents/{agent}", a.page(func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { transcriptPage(cfg, v.reg, w, r) }
	}))
	mux.HandleFunc("GET /hosts/{host}/agents/{agent}/blocks", a.read(func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { transcriptBlocks(cfg, v.reg, w, r) }
	}))
	mux.HandleFunc("GET /hosts/{host}/agents/{agent}/resources", a.read(func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { transcriptResources(cfg, v.reg, w, r) }
	}))
	mux.HandleFunc("GET /hosts/{host}/agents/{agent}/entries/{seq}", a.page(func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { transcriptEntry(cfg, v.reg, w, r) }
	}))
	mux.HandleFunc("GET /schedules", a.page(func(v viewer) http.HandlerFunc { return schedulesPage(cfg, v) }))
	mux.HandleFunc("GET /schedules/new", a.page(func(v viewer) http.HandlerFunc { return newWorkflowSchedulePage(cfg, v) }))
	mux.HandleFunc("GET /schedules/{id}", a.page(func(v viewer) http.HandlerFunc { return workflowSchedulePage(cfg, v) }))
	a.routeWorkflowSchedules(mux)
	// workflows: written through the API, read through the account's role; a host's agents move runs with its key
	mux.HandleFunc("POST /api/workflow-proposals", a.hostWrite(a.proposeWorkflow))
	mux.HandleFunc("POST /api/workflow-proposals/{id}/comments", a.write(a.reviewerComment))
	mux.HandleFunc("POST /api/workflow-proposals/{id}/comments/agent", a.hostWrite(a.agentComment))
	mux.HandleFunc("POST /api/workflow-proposals/{id}/questions/{question}/retry", a.write(a.retryProposalAnswer))
	mux.HandleFunc("POST /api/workflow-proposals/{id}/withdraw", a.hostWrite(a.withdrawProposal))
	mux.HandleFunc("POST /api/workflow-proposals/approve-batch", a.write(a.approveProposalsBatch))
	mux.HandleFunc("POST /api/workflow-proposals/reject-batch", a.write(a.rejectProposalsBatch))
	mux.HandleFunc("POST /api/workflow-proposals/{id}/edit", a.write(a.editProposal))
	mux.HandleFunc("POST /api/workflow-prefills/{id}/dismiss", a.write(a.dismissPrefill))
	for _, action := range []string{"approve", "reject", "undo", "reopen"} {
		mux.HandleFunc("POST /api/workflow-proposals/{id}/"+action, a.write(a.decideProposal(action)))
	}
	mux.HandleFunc("GET /workflow-proposals", a.page(proposalsPage))
	mux.HandleFunc("GET /workflow-proposals/{id}", a.page(func(v viewer) http.HandlerFunc { return proposalPage(cfg, v) }))
	a.mcpEmbedRoutes(mux)
	mux.HandleFunc("GET /workflows/{id}/versions/{version}", a.page(workflowVersionPage))
	mux.HandleFunc("POST /api/workflows", a.write(a.createWorkflow))
	mux.HandleFunc("POST /api/model-groups", a.write(a.saveModelGroup))
	mux.HandleFunc("PUT /api/model-groups/{id}", a.write(a.saveModelGroup))
	mux.HandleFunc("DELETE /api/model-groups/{id}", a.write(a.deleteModelGroup))
	mux.HandleFunc("POST /api/workflow-runs/{id}/suggestions", a.suggestModel)
	mux.HandleFunc("POST /api/model-suggestions", a.suggestGroupModel)
	mux.HandleFunc("GET /model-groups.js", modelGroupsScript)
	mux.HandleFunc("PUT /api/workflows/{id}", a.write(a.updateWorkflow))
	mux.HandleFunc("PUT /api/workflows/{id}/default", a.write(a.setDefaultWorkflow))
	mux.HandleFunc("DELETE /api/workflows/{id}", a.write(a.deleteWorkflow))
	mux.HandleFunc("POST /api/workflows/{id}/api-keys", a.write(a.createWorkflowAPIKey))
	mux.HandleFunc("DELETE /api/workflows/{id}/api-keys/{keyId}", a.write(a.revokeWorkflowAPIKey))
	// scoped workflow API-key routes (never accept browser cookies, host keys or MCP tokens)
	mux.HandleFunc("GET /api/workflow-api/workflow", a.workflowAPI(a.apiGetWorkflow))
	mux.HandleFunc("POST /api/workflow-api/runs", a.workflowAPIWrite(a.apiTriggerRun))
	mux.HandleFunc("GET /api/workflow-api/runs", a.workflowAPI(a.apiListRuns))
	mux.HandleFunc("GET /api/workflow-api/runs/{id}", a.workflowAPI(a.apiGetRun))
	mux.HandleFunc("GET /api/workflow-api/runs/{id}/transcripts", a.workflowAPI(a.apiListRunTranscripts))
	mux.HandleFunc("GET /api/workflow-api/runs/{id}/transcripts/{agentId}", a.workflowAPI(a.apiGetRunTranscript))
	mux.HandleFunc("GET /api/workflow-api/runs/{id}/stream", a.workflowAPI(a.apiStreamRun))
	mux.HandleFunc("POST /api/workflow-api/runs/{id}/cancel", a.workflowAPIWrite(a.apiCancelRun))
	mux.HandleFunc("POST /api/workflow-api/runs/{id}/reply", a.workflowAPIWrite(a.apiReplyToRun))
	mux.HandleFunc("POST /api/workflow-api/runs/{id}/input", a.workflowAPIWrite(a.apiAddRunInput))
	mux.HandleFunc("POST /api/workflow-api/runs/{id}/retry", a.workflowAPIWrite(a.apiRetryRun))
	mux.HandleFunc("POST /api/workflow-api/runs/{id}/resume", a.workflowAPIWrite(a.apiResumeRun))
	mux.HandleFunc("POST /api/workflow-api/runs/{id}/start", a.workflowAPIWrite(a.apiStartQueuedRun))
	mux.HandleFunc("POST /api/workflow-runs", a.write(a.startRun))
	mux.HandleFunc("GET /api/workflow-runs/{id}/stream", a.read(a.runPageStream))
	mux.HandleFunc("GET /api/workflow-map/stream", a.read(a.workflowMapStream))
	mux.HandleFunc("POST /api/workflow-runs/{id}/reply", a.write(a.replyToRun))
	mux.HandleFunc("POST /api/workflow-runs/replies", a.write(a.bulkReplyToRuns))
	mux.HandleFunc("POST /api/workflow-runs/{id}/secrets", a.write(a.submitRunSecrets))
	mux.HandleFunc("POST /api/workflow-runs/{id}/secrets/fetch", a.fetchRunSecret)
	a.runCredentialRoutes(mux)
	a.shellRoutes(mux)
	a.boxRoutes(mux)
	a.shellPageRoutes(mux)
	a.runContainerRoutes(mux)
	a.secretBrokerRoutes(mux)
	a.settingsRoutes(mux)
	a.mergeQueueRoutes(mux)
	a.releaseRoutes(mux)
	a.trainRoutes(mux)
	a.pdwSettingsRoutes(mux)
	a.proxySecretRoutes(mux)
	mux.HandleFunc("GET /api/repository-access", a.read(a.repositoryAccessRoute))
	a.sshAccessRoutes(mux)
	a.agentTokenRoutes(mux)
	a.botRoutes(mux)
	a.botContainerRoutes(mux)
	mux.HandleFunc("PUT /api/usage/limit", a.browserWrite(a.savePlanLimit))
	mux.HandleFunc("PUT /api/usage/fees", a.browserWrite(a.savePlanFees))
	mux.HandleFunc("POST /api/broker/logins", a.hostWrite(a.enrollBrokerLogin))
	mux.HandleFunc("POST /api/broker/leases/sync", a.syncBrokerLeases)
	mux.HandleFunc("GET /api/host-pdw/api/tools", a.hostPDW)
	mux.HandleFunc("POST /api/host-pdw/api/tools/{tool}", a.hostPDW)
	mux.HandleFunc("POST /api/broker/leases", a.write(a.issueBrokerLeases))
	mux.HandleFunc("POST /api/broker/leases/revoke", a.write(a.revokeBrokerLeases))
	mux.HandleFunc("POST /api/broker/enroll/file", a.write(a.enrollBrokerFile))
	mux.HandleFunc("POST /api/broker/enroll/start", a.write(a.startBrokerEnroll))
	mux.HandleFunc("POST /api/broker/enroll/finish", a.write(a.finishBrokerEnroll))
	mux.HandleFunc("POST /api/broker/logins/{id}/refresh", a.write(a.refreshBrokerLogin))
	mux.HandleFunc("POST /api/broker/logins/{id}/enabled", a.write(a.setBrokerLoginEnabled))
	mux.HandleFunc("DELETE /api/broker/logins/{id}", a.write(a.removeBrokerLogin))
	mux.HandleFunc("POST /api/broker/leases/{id}/revoke", a.write(a.revokeBrokerLease))
	mux.HandleFunc("POST /api/broker/hosts", a.write(a.setBrokerLeaseHost))
	mux.HandleFunc("DELETE /api/broker/hosts/{host}", a.write(a.removeBrokerLeaseHost))
	// Plans includes the broker's logins and leases. Keep old bookmarks working.
	mux.HandleFunc("GET /credentials.js", credentialsScript)
	mux.HandleFunc("GET /credentials", a.page(func(viewer) http.HandlerFunc { return credentialsRedirect }))
	// the SSH targets page (linked from Account): V2 SSH targets, reviewed and registered through /api/ssh-targets
	mux.HandleFunc("GET /ssh_targets.js", sshTargetsScript)
	mux.HandleFunc("GET /ssh-targets", a.page(func(v viewer) http.HandlerFunc { return sshTargetsPage(cfg, v) }))
	mux.HandleFunc("PUT /api/workflow-runs/{id}/handover", a.storeHandover)
	mux.HandleFunc("GET /api/workflow-runs/{id}/handover", a.loadHandover)
	mux.HandleFunc("POST /api/devbox-sessions/offer", a.offerSessions())
	mux.HandleFunc("PUT /api/devbox-sessions", a.recordRefused(a.storeSession))
	mux.HandleFunc("POST /api/devbox-sessions/collect", a.collectSessions())
	mux.HandleFunc("GET /api/devbox-sessions/{id}", a.recordRefused(a.loadSession))
	mux.HandleFunc("POST /api/devbox-sessions/{id}/collected", a.sessionCollected())
	mux.HandleFunc("POST /api/workflow-runs/{id}/secrets/{secret}/delete", a.write(a.deleteRunSecret))
	mux.HandleFunc("POST /api/workflow-runs/{id}/input", a.runInput)
	mux.HandleFunc("POST /api/workflow-standing-inputs", a.createStandingInput)
	mux.HandleFunc("POST /api/workflow-standing-inputs/{id}/approve", a.write(a.approveStandingInput))
	mux.HandleFunc("POST /api/workflow-standing-inputs/{id}/withdraw", a.write(a.withdrawStandingInput))
	mux.HandleFunc("POST /api/workflow-runs/{id}/follow-up", a.write(a.followUpRun))
	mux.HandleFunc("POST /api/workflow-runs/{id}/cancel", a.write(a.cancelRun))
	mux.HandleFunc("POST /api/workflow-runs/{id}/start", a.write(a.startQueuedRun))
	mux.HandleFunc("POST /api/workflow-runs/{id}/host", a.write(a.moveRunHost))
	mux.HandleFunc("POST /api/workflow-runs/{id}/start-anyway", a.write(a.startAnywayRun))
	mux.HandleFunc("POST /api/workflow-runs/{id}/dependencies", a.write(a.addRunDependencies))
	mux.HandleFunc("POST /api/workflow-runs/{id}/resume", a.write(a.resumeRun))
	mux.HandleFunc("POST /api/workflow-runs/{id}/retry", a.write(a.retryRun))
	mux.HandleFunc("POST /api/workflow-runs/{id}/moves", a.moveRun)
	mux.HandleFunc("POST /api/workflow-runs/{id}/answers", a.recordRunAnswer)
	mux.HandleFunc("POST /api/workflow-runs/{id}/answer-resolution", a.recordRunAnswerResolution)
	mux.HandleFunc("POST /api/workflow-runs/{id}/live-checks", a.recordLiveCheck)
	mux.HandleFunc("POST /api/workflow-runs/{id}/test-attempts", a.hostWrite(a.testAttempt))
	mux.HandleFunc("POST /api/live-checks/{id}/close", a.closeLiveCheck)
	mux.HandleFunc("POST /api/workflow-runs/{id}/answer-dismissal", a.write(a.dismissRunAnswer))
	mux.HandleFunc("GET /workflows", a.page(func(v viewer) http.HandlerFunc { return workflowsPage(cfg, v) }))
	mux.HandleFunc("GET /bots", a.page(a.botsNextPage))
	mux.HandleFunc("GET /bots/{slug}", a.page(a.botsNextPage))
	mux.HandleFunc("GET /bots/{slug}/pages/{name}", a.page(a.botsNextPage))
	mux.HandleFunc("GET /bots/channels", a.page(a.commsPage))
	mux.HandleFunc("GET /bots/channels/{channel}", a.page(a.commsPage))
	mux.HandleFunc("GET /bots/{slug}/{channel}/{topic}", a.page(a.commsPage)) // only /bots/channels/...: a pattern of its own would clash with pages'
	moved := a.page(func(viewer) http.HandlerFunc { return botsNextMoved })
	mux.HandleFunc("GET /bots-next", moved)
	mux.HandleFunc("GET /bots-next/{rest...}", moved)
	mux.HandleFunc("GET /bots_next.js", botsNextScript)
	mux.HandleFunc("GET /bots_next.css", botsNextStyle)
	mux.HandleFunc("GET /api/bots/stream", a.panelStream(a.botRosterStream))
	mux.HandleFunc("GET /api/bots/{id}/stream", a.panelStream(a.botPageStream))
	mux.HandleFunc("GET /api/bots/mcp/resource", a.read(a.botMCPResource))
	mux.HandleFunc("POST /api/bots/mcp/tools/call", a.write(a.botMCPToolsCall))
	// email triggers: the account's Gmail mailbox, connected through Google's sign-in
	mux.HandleFunc("POST /api/gmail/sign-in", a.write(a.gmailSignIn))
	mux.HandleFunc("POST /api/gmail/connect", a.write(a.gmailConnect))
	mux.HandleFunc("PUT /api/gmail/owners", a.write(a.gmailOwners))
	mux.HandleFunc("DELETE /api/gmail", a.write(a.gmailDisconnect))
	mux.HandleFunc("GET /gmail/callback", gmailCallback)
	mux.HandleFunc("GET /workflows/voice-memos", a.page(func(v viewer) http.HandlerFunc { return voiceMemosPage(cfg, v) }))
	mux.HandleFunc("GET /workflows/email", a.page(func(v viewer) http.HandlerFunc { return emailPage(cfg, a, v) }))
	mux.HandleFunc("GET /workflows/{id}", a.page(func(v viewer) http.HandlerFunc { return workflowPage(cfg, a, v) }))
	mux.HandleFunc("GET /ended-runs/{day}", a.page(func(v viewer) http.HandlerFunc { return endedRunsPage(cfg, v) }))
	mux.HandleFunc("GET /workflow-runs/{id}", a.page(func(v viewer) http.HandlerFunc { return runPage(cfg, v) }))
	mux.HandleFunc("POST /api/login-incidents/{id}/resolve", a.write(a.resolveLoginIncident))
	mux.HandleFunc("GET /logins.js", loginsScript)
	mux.HandleFunc("GET /hostalerts.js", hostAlertsScript)
	workflowDagRoutes(mux)
	mux.HandleFunc("GET /usage", a.page(func(v viewer) http.HandlerFunc { return usagePage(cfg, v) }))
	mux.HandleFunc("GET /resources", a.page(func(v viewer) http.HandlerFunc { return hostResourcesPage(cfg, v.reg) }))
	hosts := a.page(func(v viewer) http.HandlerFunc { return homePage(cfg, v) })
	mux.HandleFunc("GET /hosts", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("hours") { // host monitoring's link from when it was /hosts
			u := *r.URL
			u.Path, u.RawPath = "/resources", ""
			http.Redirect(w, r, u.RequestURI(), http.StatusMovedPermanently)
			return
		}
		hosts(w, r)
	})
	a.devboxRoutes(mux)
	a.runtimeImageRoutes(mux)
	// The home page is the workflows list.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/workflows", http.StatusFound)
	})
	// text responses are compressed, and every request is timed (http_requests), that included
	strict := strictPolicy(cfg)
	served := timed(cfg.Timing, a.waits, time.Now, compressed(mux))
	// every response names the server's version, so a host sees on any call that it should update
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(hostclient.VersionHeader, cfg.Version)
		// and says that it is the app's own, a redirect and a 404 for an unknown address included: sw.js and
		// the Android app (RestartPolicy) take a 404 or 5xx without this for a proxy's, while the server is away
		w.Header().Set("X-Intelligence-App", "1")
		if strict != "" {
			w.Header().Set("X-Content-Type-Options", "nosniff") // so that only what is served as a script can be one
			w.Header().Set("Content-Security-Policy", strict)   // of every answer, errors too; the few with a policy of their own replace it
		}
		// the proxy asks a few times a second: not timed, and without the database
		if r.URL.Path == "/readyz" {
			readyz(cfg, w)
			return
		}
		served.ServeHTTP(w, r)
	}), a
}

// readyz answers 200 from the server that requests go to: the one that leads (Config.Lead).
func readyz(cfg Config, w http.ResponseWriter) {
	st, status := lead.Leading, http.StatusOK
	if cfg.Lead != nil {
		st = cfg.Lead.State()
	}
	if st != lead.Leading {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSONStatus(w, status, map[string]string{"status": st.String(), "version": cfg.Version})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// homePage is Hosts (/hosts): the tree of the account's hosts > workspaces > agents, and its plans.
func homePage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		all, err := v.reg.ListWithoutEntryCounts(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// archived hosts are put away: Host monitoring lists them, with Unarchive
		var list []fleet.Host
		var archived []string
		for _, b := range all {
			if b.Archived {
				archived = append(archived, b.Report.Name)
				continue
			}
			list = append(list, b)
		}
		plans, err := v.reg.Plans(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		res, err := v.reg.HostResources(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		limits := workflow.DefaultLimits()
		if cfg.QueueLimits != nil {
			limits = *cfg.QueueLimits
		}
		devboxWork, err := readDevboxWork(r.Context(), v.pool)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		lowDisk := map[string]string{}
		for _, b := range list {
			host := b.Report.Name
			var rootAvail *int64
			var rootAt time.Time
			if rn := res[host]; rn != nil {
				for _, f := range rn.Filesystems {
					if f.Mount == "/" && f.Total > 0 {
						avail := f.Available
						rootAvail, rootAt = &avail, f.Minute
						break
					}
				}
			}
			var capAt time.Time
			if b.CapacityAt != nil {
				capAt = *b.CapacityAt
			}
			free := workflow.FreshestDiskFree(rootAvail, rootAt, b.CapacityDiskFree, capAt)
			if reason := workflow.DiskFreeReason(host, limits, b.AdmissionOverride, free); reason != "" {
				lowDisk[host] = reason
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = indexTmpl.Execute(w, map[string]any{
			"Version":    cfg.Version,
			"Short":      short(cfg.Version),
			"Devboxes":   cfg.DevboxReconciler != nil,
			"DevboxWork": devboxWork,
			"Hosts":      list,
			"Archived":   archived,
			"Plans":      plans,
			"Resources":  res,
			"LowDisk":    lowDisk,
			"Limits":     limits,
			"Now":        cfg.Now(),
			"Username":   v.acct.Username,
		})
	}
}

// agentRows is what index.html's "agentList" shows: agents of one workspace on Host.
type agentRows struct {
	Host   string
	Agents []fleet.AgentView
	Mem    *fleet.HostNow // for each agent's memory
	Now    time.Time
}

// workspaceAgentsList sends the list of one workspace's agents, as HTML: the Hosts page leaves it
// out of a closed workspace and loads it when the workspace is opened.
func workspaceAgentsList(cfg Config, reg *fleet.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.PathValue("host")
		ws, err := reg.Workspace(r.Context(), host, r.PathValue("ws"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if ws == nil {
			http.NotFound(w, r)
			return
		}
		mem, err := reg.AgentMemory(r.Context(), host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		hostsFragment(w, "agentList", agentRows{Host: host, Agents: ws.Agents, Mem: &fleet.HostNow{AgentMem: mem}, Now: cfg.Now()})
	}
}

// idleWorkspacesList sends the list of a host's workspaces without agents, as HTML, for the Hosts
// page to load when their count is opened.
func idleWorkspacesList(reg *fleet.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, err := reg.Host(r.Context(), r.PathValue("host"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if host == nil {
			http.NotFound(w, r)
			return
		}
		hostsFragment(w, "idleList", map[string]any{"Host": host.Report.Name, "Workspaces": idleWorkspaces(*host)})
	}
}

// workspaceRows is what index.html's "workspaceList" shows: workspaces of Host with agents.
type workspaceRows struct {
	Host       string
	Workspaces []fleet.WorkspaceAgents
	Mem        *fleet.HostNow // for the agents of the open ones
	Now        time.Time
	More       int // how many the next page has
}

// olderPage is how many of a host's older closed workspaces the Hosts page loads at a time.
const olderPage = 100

// olderWorkspacesList sends a host's older closed workspaces (foldWorkspaces), as HTML, for the Hosts
// page to load when their count is opened: limit (olderPage) of them from offset on, and more when
// they are to reach the workspace that through names.
func olderWorkspacesList(reg *fleet.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, err := reg.Host(r.Context(), r.PathValue("host"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if host == nil {
			http.NotFound(w, r)
			return
		}
		older := foldWorkspaces(*host).Older
		q := r.URL.Query()
		from, _ := strconv.Atoi(q.Get("offset"))
		from = min(max(from, 0), len(older))
		older = older[from:]
		n, _ := strconv.Atoi(q.Get("limit"))
		if n <= 0 {
			n = olderPage
		}
		if id := q.Get("through"); id != "" {
			if i := slices.IndexFunc(older, func(ws fleet.WorkspaceAgents) bool { return ws.ID == id }); i >= n {
				n = (i/olderPage + 1) * olderPage
			}
		}
		n = min(n, len(older))
		hostsFragment(w, "workspaceList", workspaceRows{Host: host.Report.Name, Workspaces: older[:n], More: min(olderPage, len(older)-n)})
	}
}

func hostsFragment(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = indexTmpl.ExecuteTemplate(w, name, data)
}

// short is a commit id cut to 12 characters for display; anything shorter is kept whole.
func short(v string) string {
	if len(v) > 12 {
		return v[:12]
	}
	return v
}

func humanDuration(d time.Duration) string {
	d = max(0, d).Truncate(time.Second)
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%ds", int(d.Seconds()))
}

func ago(now, t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", max(0, int(d.Seconds())))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// agentSummary counts agents by status, as "2 running, 8 idle": running first, then the rest by name.
func agentSummary(agents []fleet.AgentView) string {
	if len(agents) == 0 {
		return "no agents"
	}
	counts := map[string]int{}
	for _, a := range agents {
		counts[a.Status]++
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if (a == "running") != (b == "running") {
			if a == "running" {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%d %s", counts[k], k)
	}
	return strings.Join(parts, ", ")
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	if stem, ok := strings.CutSuffix(word, "y"); ok {
		return fmt.Sprintf("%d %sies", n, stem)
	}
	for _, end := range []string{"ch", "sh", "s", "x"} {
		if strings.HasSuffix(word, end) {
			return fmt.Sprintf("%d %ses", n, word)
		}
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func allAgents(b fleet.Host) []fleet.AgentView {
	var out []fleet.AgentView
	for _, w := range b.Workspaces {
		out = append(out, w.Agents...)
	}
	return out
}

// closedShown is how many of its newest closed workspaces a host shows on the Hosts page.
const closedShown = 20

// folds is a host's workspaces with agents: those the Hosts page shows, and those behind a count.
type folds struct{ Shown, Older []fleet.WorkspaceAgents }

// foldWorkspaces puts the open workspaces first, then the closed ones by their agents' latest
// activity. Of these, the ones after the closedShown newest are older, but for any that archiving
// would take work from (an agent on a turn, or uncommitted changes): those are always shown.
func foldWorkspaces(b fleet.Host) folds {
	var out folds
	var closed []fleet.WorkspaceAgents
	for _, w := range b.Workspaces {
		switch {
		case len(w.Agents) == 0:
		case openWorkspace(w):
			out.Shown = append(out.Shown, w)
		default:
			closed = append(closed, w)
		}
	}
	slices.SortStableFunc(closed, func(a, b fleet.WorkspaceAgents) int { return lastActivity(b).Compare(lastActivity(a)) })
	n := 0
	for _, w := range closed {
		always := losesChanges(w) || runningAgents(w.Agents) > 0
		if !always {
			n++
		}
		if always || n <= closedShown {
			out.Shown = append(out.Shown, w)
		} else {
			out.Older = append(out.Older, w)
		}
	}
	return out
}

// lastActivity is when an agent of w was last updated, or made when its host does not say.
func lastActivity(w fleet.WorkspaceAgents) time.Time {
	var last time.Time
	for _, a := range w.Agents {
		at := a.UpdatedAt
		if at.IsZero() {
			at = a.CreatedAt
		}
		if at.After(last) {
			last = at
		}
	}
	return last
}

func idleWorkspaces(b fleet.Host) []fleet.WorkspaceAgents {
	var out []fleet.WorkspaceAgents
	for _, w := range b.Workspaces {
		if len(w.Agents) == 0 {
			out = append(out, w)
		}
	}
	return out
}

// runningAgents counts the agents working on a turn, which archiving would stop.
func runningAgents(agents []fleet.AgentView) int {
	n := 0
	for _, a := range agents {
		if working(a.Status) {
			n++
		}
	}
	return n
}

// losesChanges: archiving the workspace would remove a worktree holding uncommitted changes.
func losesChanges(w fleet.WorkspaceAgents) bool { return w.Kind == "worktree" && w.Dirty }

// openWorkspace says whether w starts open on the home page: it has an agent running or needing attention.
func openWorkspace(w fleet.WorkspaceAgents) bool {
	for _, a := range w.Agents {
		if a.Status == "running" || a.RequiresAttention {
			return true
		}
	}
	return false
}
