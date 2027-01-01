package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/signoff"
)

// Network makes and removes a run's fenced network (netfw.Manager).
type Network interface {
	Create(ctx context.Context, runID string, p netfw.Policy) (netfw.Network, error)
	Remove(ctx context.Context, runID string) error
}

// HostConfig is a host's run-container setup (HOST_RUNNER_*).
type HostConfig struct {
	StateDir string                 // per-run directories: <StateDir>/<run12>/{run.json,io,work}
	Server   string                 // the Intelligence server's base URL
	Key      func() (string, error) // the host key, read when needed
	Client   *http.Client           // to the server and object storage; default a 2-minute timeout
	Engine   Engine                 // default Docker{}
	Network  Network                // the run networks; required
	Policy   netfw.Policy           // what run networks may reach: the gateway
	// Binary is the host's intelligence binary, mounted read-only at /usr/local/bin/intelligence:
	// the container runs the host's version, as the server expects, as its entrypoint (RunnerBinary).
	// "" mounts none (the image must have one there).
	Binary string
	// ToolsDir is a host directory of tools the image does not bake (pdw, in its bin/), mounted
	// read-only at ToolsDir, so a new pdw needs no image rebuild. "" mounts none.
	ToolsDir     string
	GatewayURL   string // INTELLIGENCE_GATEWAY_URL in the container
	GatewayProxy string // INTELLIGENCE_GATEWAY_PROXY in the container
	// Hosts are /etc/hosts entries (name:addr) every run container gets: the gateway's names at its
	// address, since a run network resolves no names but its own containers' (netfw, DNS).
	Hosts              []string
	User               string // uid:gid the container runs as; default this process's, so the io and work directories are its
	GitName            string
	GitEmail           string
	ReadyTimeout       time.Duration // clone, restore and Paseo start; default 30 minutes
	Heartbeat          time.Duration // the run credential's heartbeat and renewal check; default a minute
	RenewBefore        time.Duration // renew a credential or gateway token this long before it ends; default an hour
	TryStop            time.Duration // how long a run's end waits for its environment try to remove itself, before it removes the try; default a minute
	ShellPoll          time.Duration // how often an open shell looks for the owner's decision on its PDW; default 5 seconds
	StopGrace          time.Duration // SIGTERM to SIGKILL at removal; default 30 seconds
	SessionSyncTimeout time.Duration // pre-transition session metadata sync cap; default 3 seconds
	// BeforeRemove, when set, is called just before a run's container stops: at its removal, after the last
	// checkpoint, or as the run's next container replaces it. It is the last look at the agents' timelines
	// (hostclient.Watcher.LastRunTranscripts). command is the removal's fleet command, "" for none. It bounds its
	// own time, and the run goes on whatever comes of it.
	BeforeRemove func(ctx context.Context, run RunContainerRef, command string)
	// TranscriptDir is where the agents' session files are copied out of each run's container (at
	// each checkpoint and at removal), for the host's agent session ingest: the host user's
	// home, so they land among its own ~/.claude/projects and ~/.codex/sessions. "" copies none.
	TranscriptDir string
	// RemoveReceiptTTL bounds how long completed removal receipts stay on disk; default 24 hours.
	RemoveReceiptTTL time.Duration
	// RecoveredTTL bounds how long separately preserved abandoned checkouts stay on disk; default 14 days.
	RecoveredTTL time.Duration
	PullWaits    []time.Duration // between tries of a service image's pull; nil: defaultPullWaits
	// SavedCopies has the host keep a copy of each repository its workflow runs use and start them from
	// it (repocopy.go). Off, every start downloads its repository, and what copies there are go.
	SavedCopies bool
	// SavedSetups has it also keep what each repository's setup made (setupcopy.go). It needs SavedCopies.
	SavedSetups bool
	// BuildPoll is how often the making of one asks the server whether a run needs its room; default 5s.
	BuildPoll time.Duration
	// SetupRetryAfter supplies the next retry tick for a deferred saved setup. Default five minutes.
	SetupRetryAfter func() <-chan time.Time
	gitConfig       [][2]string                 // tests: more configuration for the git the host itself runs
	landWait        func(try int) time.Duration // tests: landBackoff
	shellID         func() string               // tests: newShellID
	// landPush, for tests of what is around it, stands in for checking and pushing what a runner offers.
	landPush func(ctx context.Context, q LandRequest, offer LandResult) (LandResult, bool, error)
	// AttemptPoll is how often tracked gate/land/verify attempts poll for completion; default 100ms.
	AttemptPoll time.Duration
	// AttemptLiveness is how often tracked gate/land/verify attempts probe container liveness; default 10s.
	AttemptLiveness time.Duration
	// AttemptStopGrace is the SIGTERM-to-SIGKILL grace when stopping a prior attempt; default 5s.
	AttemptStopGrace time.Duration
	// AttemptOrphanTTL bounds how long completed attempt dirs stay on startup before pruning; default 24h.
	AttemptOrphanTTL time.Duration
	Logf             func(format string, args ...any)
	Now              func() time.Time
}

// CreateSpec is one run container to create (the run_container_create command).
type CreateSpec struct {
	RunID      string
	Generation int
	Image      string // image@sha256:<digest>
	Repo       string // https://github.com/<owner>/<repo>
	Branch     string
	Base       string
	CPUs       float64
	MemoryMB   int
	PidsLimit  int
	Providers  []string // the gateway token's providers
	Routes     []string // and its secret-injection routes
	CapTokens  int64
	NoPaseo    bool          // an exec-only container: no Paseo daemon
	NoRestore  bool          // start from the base even if the run has a checkpoint
	TTL        time.Duration // the intelligence.expires_at label; default 48 hours
	// BotID makes this a container bot's turn (README, Bots: V2 container turns): RunID is the
	// turn's id, the server's owner of the credential is the turn (/api/v2/bot-turns/<id>), the
	// bot's files live in /work/bot (BotDir), and the agent socket serves only the turn's routes.
	BotID      string
	BotSession bool // a session lane can seed one idle container
	ResumeBot  bool // only a follow-up can claim it
	// ClaudeModels are Claude models the container's Paseo offers beside its own (ClaudeModelsName).
	ClaudeModels []paseo.ModelConfig
}

// BotWorkDir is a container bot's own directory in its turn's container: its files, apart from
// any checkout in /work/<repo>.
const BotWorkDir = WorkDir + "/bot"

// Bot environment in a container bot's turn, as `intelligence bot` reads it.
const (
	EnvBotID     = "INTELLIGENCE_BOT_ID"
	EnvBotTurnID = "INTELLIGENCE_BOT_TURN_ID"
	EnvBotDir    = "INTELLIGENCE_BOT_DIR"
)

// owner is the server path of what spec's credential belongs to: the run, or the bot turn.
func (s CreateSpec) owner() string {
	if s.BotID != "" {
		return botTurnPath(s.RunID)
	}
	return ownerPath(s.RunID)
}

// CreateResult names the container and where its checkout starts: Restored is set when that
// is a checkpoint rather than the base branch.
type CreateResult struct {
	// Host-local boundaries of Engine.Run, absent when rejoining a start.
	RunBegan   time.Time `json:"-"`
	RunEnded   time.Time `json:"-"`
	StandbyMs  int64     `json:"-"` // part of preparation, zero on a cold start
	Container  string    `json:"container"`
	Generation int       `json:"generation"`
	Head       string    `json:"head"`
	Restored   string    `json:"restored,omitempty"`
	Branch     string    `json:"branch"`
	Base       string    `json:"base"`
}

// CheckpointResult has no CheckpointID when the checkout had nothing past its base to keep.
type CheckpointResult struct {
	CheckpointID string `json:"checkpointId,omitempty"` // "" when there was nothing to keep
	Head         string `json:"head"`
	Files        int    `json:"files"`
	// Change is the run's change against its base when taken, for a V2 sign-off (Meta.Change).
	Change *signoff.Diff `json:"change,omitempty"`
	// Transcripts are the agents' session files copied out of the container with it.
	Transcripts []TranscriptFile `json:"transcripts,omitempty"`
	// Delivery is what the checkout held that its base branch lacks when it was taken: the
	// server's evidence for an automatic move that ends a run (nil from a host before it).
	Delivery *Delivery `json:"delivery,omitempty"`
}

// Delivery is what a V2 run's checkout holds that origin's base branch lacks, as the host reads
// it (never the run's agents): Ahead commits on HEAD (for a checkpoint, 1 for any), and
// Uncommitted changes, tracked or new files Git does not ignore (for a checkpoint, 1 for any).
type Delivery struct {
	Ahead       int `json:"ahead"`
	Uncommitted int `json:"uncommitted"`
	// Landed is the newest commit the run made that the base branch has as it is ("" for none).
	Landed string `json:"landed,omitempty"`
}

// deliveryOf is the Delivery a checkpoint's meta shows: its bundle holds HEAD's commits that
// origin's base branch lacks, its diff the uncommitted changes (ignored files left out).
func deliveryOf(meta Meta) *Delivery {
	d := &Delivery{Landed: meta.Landed}
	if meta.Bundle != nil {
		d.Ahead = 1
	}
	if meta.Diff != nil {
		d.Uncommitted = 1
	}
	return d
}

// Typed failure classifications for scoped abandoned-guest removal so the server distinguishes
// transient engine/network failures (retryable) from real local identity ambiguity (fail closed).
const (
	RemoveFailureNone      = ""
	RemoveFailureTransient = "transient"
	RemoveFailureAmbiguous = "ambiguous"
)

// RemoveResult says whether the last checkpoint was kept: removal goes on when it fails.
type RemoveResult struct {
	Container  string            `json:"container"`
	Generation *int              `json:"generation,omitempty"`
	Checkpoint *CheckpointResult `json:"checkpoint,omitempty"`
	// CheckpointError is why the last checkpoint failed; the container was removed anyway.
	CheckpointError string `json:"checkpointError,omitempty"`
	// Transcripts are the agents' session files copied out of the container's home, as the host
	// holds them: with a removal that succeeded, what they held once the container had stopped.
	Transcripts []TranscriptFile `json:"transcripts,omitempty"`
	// Replayed reports that this outcome was replayed from a local removal receipt on redelivery.
	Replayed bool `json:"replayed,omitempty"`
	// Uncertain reports that a redelivered removal could not verify or recover its prior outcome.
	Uncertain       bool   `json:"uncertain,omitempty"`
	UncertainReason string `json:"uncertainReason,omitempty"`
	// AlreadyReplaced reports that a scoped removal found a newer generation already running on this host.
	AlreadyReplaced bool `json:"alreadyReplaced,omitempty"`
	// FailureKind classifies a failed scoped removal (RemoveFailureTransient or RemoveFailureAmbiguous).
	FailureKind string `json:"failureKind,omitempty"`
	// Recovery* describe uncheckpointed work preserved separately during an abandoned-guest cleanup.
	RecoveryKept        bool   `json:"recoveryKept,omitempty"`
	RecoveryDir         string `json:"recoveryDir,omitempty"`
	RecoveryHead        string `json:"recoveryHead,omitempty"`
	RecoveryUncommitted bool   `json:"recoveryUncommitted,omitempty"`
	RecoveryDetail      string `json:"recoveryDetail,omitempty"`
}

// state is a run's host-side record, in <run dir>/run.json (0600, never mounted).
type state struct {
	boxRun         string    // workflow that owns this box, distinct from its disk and network ID
	personal       string    // server-issued personal epoch, never a workflow ID
	RunID          string    `json:"run_id"`
	Container      string    `json:"container"`
	Generation     int       `json:"generation"`
	Image          string    `json:"image"`
	Repo           string    `json:"repo"`
	Branch         string    `json:"branch"`
	Base           string    `json:"base"`
	Root           string    `json:"root"`
	RootExpires    time.Time `json:"root_expires_at"`
	Providers      []string  `json:"providers"`
	Routes         []string  `json:"routes"`
	CapTokens      int64     `json:"cap_tokens"`
	GatewayExpires time.Time `json:"gateway_expires_at"`
	Paseo          bool      `json:"paseo"`
	// BotID: the container is a container bot's turn (RunID), not a workflow run's.
	BotID     string `json:"bot_id,omitempty"`
	StandbyID string `json:"standby_id,omitempty"` // original Docker label after a claim
	// Gate: it is a container bot's routine gate (bot_gate.go), RunID its command's.
	Gate bool `json:"-"`
	// Shell: it is an `intelligence shell` session's (shell.go), RunID the session's id.
	Shell bool `json:"-"`
	// KeepSession is the session the container's removal keeps for the bot's next turn (bot_sessions.go).
	KeepSession *BotSession `json:"keep_session,omitempty"`
	// Failed marks the record a failed start leaves (its container, network and credential gone,
	// a checkout it found kept): no command but the run's removal acts on it.
	Failed bool `json:"failed,omitempty"`
	// Transcripts are what the run's removal has copied so far, for the receipts of the one run
	// again after it failed: the agents' home may be gone by then.
	Transcripts []TranscriptFile `json:"transcripts,omitempty"`
	// Environment is the repository's environment the run uses (environment.go); nil before one is
	// settled, or for a run that looks for none.
	Environment *PinnedEnvironment `json:"environment,omitempty"`
	// Isolated: the environment's setup may be running, so the container has the setup's gateway token
	// and a closed agent socket (isolate), whatever host client looks after it.
	Isolated bool `json:"isolated,omitempty"`
	// CreatedAt is when this container generation was created on this host.
	CreatedAt time.Time `json:"created_at,omitzero"`
	// Start is what the next host client needs to follow this start to its end (rejoin.go); nil before the
	// container is made, and in the record of a host client from before it.
	Start *startRecord `json:"start,omitempty"`
}

// owner is the server path of the run (or bot turn, or shell) the container belongs to.
func (s state) owner() string {
	if s.boxRun != "" {
		return ownerPath(s.boxRun)
	}
	if s.personal != "" {
		return "/api/v2/shells/" + s.personal
	}
	if s.Shell {
		return "/api/v2/shells/" + s.RunID
	}
	if s.BotID != "" {
		return botTurnPath(s.RunID)
	}
	return ownerPath(s.RunID)
}

// run is a live run on this host. mu serializes what changes it (checkpoints, renewals,
// teardown); its agent socket reads only root, which never waits on them.
type run struct {
	boxGateway atomic.Pointer[GatewayToken]
	mu         sync.Mutex
	root       atomic.Pointer[string] // st.Root, as last set
	st         state
	spare      standbyKey // Docker settings for a session turn's next container
	dir        string
	sock       *agentSock
	paseo      *paseo.Client
	cancel     context.CancelFunc // the renewal loop
	done       chan struct{}
	// removed is set by the run's removal: a start still waiting for this container stops, and
	// leaves the removal's outcome as it is.
	removed atomic.Bool
	// ready is once the container's start has ended well: its Paseo daemon can be read.
	ready atomic.Bool
	// closed has the agent socket refuse everything: the run's setup and check are running (isolate).
	closed atomic.Bool
	// env is the start's own view of the run's environment.
	env envStart
	// rejoined: an earlier host client made the container and did part of the start (rejoin.go).
	rejoined bool
	// copy is the start's part in the host's saved copies.
	copy *startCopy
	// setup is the start's part in its saved setups.
	setup *startSetup
	// sessionsSent is the last agent-sessions report the server took (sessionsKey), so an
	// unchanged one is not sent again every heartbeat.
	sessionsSent string
	// tries is the run's `intelligence environment try` (environment_try.go), and try the one this
	// is the container of, nil for a run's own.
	tries tryState
	try   *envTry
	// checking holds the services a repair run's checks have for now (checkEnvironmentFor): one at a time.
	checking chan struct{}
	// held is the newest services that followed an attempt (followChecks).
	held atomic.Pointer[checkHold]
}

// Manager keeps one container per run on this host; each run's state is also on disk (run.json),
// so a restarted host client can Resume, Checkpoint or Remove it.
type Manager struct {
	bots botStandbys
	cfg  HostConfig
	api  api
	mu   sync.Mutex
	runs map[string]*run
	// started is the newest generation of each run whose start began on this host (its
	// credential minted): an older one still starting is stale, and stands down.
	started map[string]int
	// starts serializes, per run, what a start does to the run's containers, network, directory
	// and place in runs (all but its wait for ready) with other generations' and the removal.
	starts map[string]*sync.Mutex
	// removals has, for each run whose takeover (rejoin) was asked for, what its next removal closes.
	removals map[string]chan struct{}
	// drops has a slot for each run directory whose try is being removed (dropTry).
	drops map[string]chan struct{}
	// asked is the newest generation of each run whose start this host was asked for (before its
	// credential is minted); removedThrough is, for each run removed here, the newest one asked
	// for when it was: a start of that generation or older that was in flight stands down.
	asked          map[string]int
	removedThrough map[string]int
	// sockMu guards the path an agent socket is bound at before it is moved into place.
	sockMu sync.Mutex
	// images guards the record of the services' images (publicImages).
	images sync.Mutex
	// saved are the host's saved copies; nil when they are off.
	saved *savedCopies
	// sessions are the bots' kept sessions; sessionsLost says, by turn, why one was not kept (bot_sessions.go).
	sessions     *botSessions
	sessionsLost map[string]string
	// setupWaits holds at most one waiter per account and repository under mu.
	setupWaits map[copyID][]*run
	setupDone  sync.WaitGroup
	// bg is what the manager does beside its commands, until Close.
	bg       context.Context
	bgCancel context.CancelFunc
	bgDone   sync.WaitGroup // of what ends by itself
	sweeping sync.WaitGroup // the bots' kept sessions and the shells, until Close
}

// NewManager refuses a cfg without the network fence: a run container never starts unfenced.
func NewManager(cfg HostConfig) (*Manager, error) {
	if cfg.StateDir == "" || !filepath.IsAbs(cfg.StateDir) || strings.ContainsAny(cfg.StateDir, ",\n") {
		return nil, errors.New("the runner's state directory must be an absolute path (with no comma: it goes into --mount)")
	}
	if cfg.Server == "" || cfg.Key == nil {
		return nil, errors.New("the runner needs the server and the host key")
	}
	if cfg.Network == nil {
		return nil, errors.New("the runner needs the run network fence (netfw)")
	}
	if err := cfg.Policy.Validate(); err != nil {
		return nil, fmt.Errorf("run network policy: %w", err)
	}
	if cfg.Engine == nil {
		cfg.Engine = Docker{}
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 2 * time.Minute}
	}
	if cfg.User == "" {
		cfg.User = fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	}
	for _, d := range []struct {
		v   *time.Duration
		def time.Duration
	}{{&cfg.ReadyTimeout, 30 * time.Minute}, {&cfg.Heartbeat, time.Minute}, {&cfg.RenewBefore, time.Hour}, {&cfg.StopGrace, 30 * time.Second}, {&cfg.TryStop, time.Minute}, {&cfg.BuildPoll, 5 * time.Second}, {&cfg.ShellPoll, 5 * time.Second}} {
		if *d.v <= 0 {
			*d.v = d.def
		}
	}
	if cfg.SetupRetryAfter == nil {
		cfg.SetupRetryAfter = func() <-chan time.Time { return time.After(5 * time.Minute) }
	}
	if cfg.PullWaits == nil {
		cfg.PullWaits = defaultPullWaits
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	m := &Manager{cfg: cfg, api: api{server: cfg.Server, key: cfg.Key, client: cfg.Client}, runs: map[string]*run{}, started: map[string]int{}}
	m.bg, m.bgCancel = context.WithCancel(context.Background())
	m.sessions = &botSessions{dir: filepath.Join(cfg.StateDir, botSessionsDirName), now: m.now, logf: cfg.Logf}
	if cfg.SavedCopies {
		m.saved = newSavedCopies(cfg.StateDir, m.now, cfg.Logf)
	}
	return m, nil
}

// background runs f beside the manager's commands, with a context that ends at Close, which waits for it.
func (m *Manager) background(f func(ctx context.Context)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bg.Err() == nil {
		m.bgDone.Go(func() { f(m.bg) })
	}
}

func (m *Manager) now() time.Time {
	if m.cfg.Now != nil {
		return m.cfg.Now()
	}
	return time.Now()
}

// lockRun takes runID's start lock (Manager.starts) and returns its release.
func (m *Manager) lockRun(runID string) func() {
	m.mu.Lock()
	if m.starts == nil {
		m.starts = map[string]*sync.Mutex{}
	}
	l := m.starts[runID]
	if l == nil {
		l = &sync.Mutex{}
		m.starts[runID] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// removalAsked is closed once a removal of runID waits for its lock (lockForRemoval).
func (m *Manager) removalAsked(runID string) <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.removals == nil {
		m.removals = map[string]chan struct{}{}
	}
	c := m.removals[runID]
	if c == nil {
		c = make(chan struct{})
		m.removals[runID] = c
	}
	return c
}

// lockForRemoval is lockRun for a removal of runID, of generation gen or (-1) whichever it has. A takeover that
// holds the lock while it waits for the server (rejoin) gives way to it, unless it is of a newer generation.
func (m *Manager) lockForRemoval(runID string, gen int) func() {
	m.mu.Lock()
	if c := m.removals[runID]; c != nil && (gen < 0 || gen >= m.asked[runID]) {
		close(c)
		delete(m.removals, runID)
	}
	m.mu.Unlock()
	return m.lockRun(runID)
}

// newerStarted is the newer generation than gen of runID that began starting on this host, if one
// did.
func (m *Manager) newerStarted(runID string, gen int) (int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.started[runID]
	return g, ok && g > gen
}

// noteAsked records that a start of generation gen of runID was asked for.
func (m *Manager) noteAsked(runID string, gen int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.asked == nil {
		m.asked = map[string]int{}
	}
	if g, ok := m.asked[runID]; !ok || gen > g {
		m.asked[runID] = gen
	}
}

// noteRemoved records runID's removal, through the newest generation asked for or recorded (gen,
// -1 for none): a start of one of those still in flight stands down (removedBefore).
func (m *Manager) noteRemoved(runID string, gen int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g, ok := m.asked[runID]; ok && g > gen {
		gen = g
	}
	m.noteRemovedThroughLocked(runID, gen)
}

// noteRemovedExact records a scoped removal of generation gen without advancing past newer
// generations already asked for on this host.
func (m *Manager) noteRemovedExact(runID string, gen int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.noteRemovedThroughLocked(runID, gen)
}

// noteRemovedThroughLocked raises runID's removed generation to gen (-1 for none), with m.mu held.
func (m *Manager) noteRemovedThroughLocked(runID string, gen int) {
	if gen < 0 {
		return
	}
	if m.removedThrough == nil {
		m.removedThrough = map[string]int{}
	}
	if g, ok := m.removedThrough[runID]; !ok || gen > g {
		m.removedThrough[runID] = gen
	}
}

// removedBefore says whether runID was removed after a start of generation gen was asked for.
func (m *Manager) removedBefore(runID string, gen int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.removedThrough[runID]
	return ok && gen <= g
}

// noteStart records that generation gen of runID began starting on this host.
func (m *Manager) noteStart(runID string, gen int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started == nil {
		m.started = map[string]int{}
	}
	if g, ok := m.started[runID]; !ok || gen > g {
		m.started[runID] = gen
	}
}

// superseded is the newer generation of r's run that began starting on this host since r, if one
// did: r's run network, containers and directory are now that generation's.
func (m *Manager) superseded(r *run) (int, bool) {
	return m.newerStarted(r.st.RunID, r.st.Generation)
}

// cleanupContext is ctx without its cancellation or deadline, bounded by the time a teardown
// takes (the container's stop grace, then the server and network calls): what a failed start
// cleans up and reports with.
func (m *Manager) cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), m.cfg.StopGrace+time.Minute)
}

var imageRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*@sha256:[0-9a-f]{64}$`)

// ContainerName is a run's container at a generation: ir-<run12>-g<generation>. It is also the
// container id its run credential is bound to.
func ContainerName(runID string, gen int) (string, error) {
	n, err := netfw.NamesFor(runID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("ir-%s-g%d", n.Short, gen), nil
}

func (m *Manager) runDir(runID string) (string, error) {
	n, err := netfw.NamesFor(runID)
	if err != nil {
		return "", err
	}
	return filepath.Join(m.cfg.StateDir, n.Short), nil
}

// Validate checks spec as a host command carries it.
func (s CreateSpec) Validate() error {
	switch {
	case !runIDRE.MatchString(s.RunID):
		return errors.New("a run container needs the run's id")
	case s.Generation < 0:
		return errors.New("a generation is 0 or more")
	case !imageRE.MatchString(s.Image):
		return errors.New("a run container's image must be pinned by digest (image@sha256:...)")
	case !ValidBranch(s.Branch) || (s.Base != "" && !ValidBranch(s.Base)):
		return errors.New("a run container needs a valid branch (and base)")
	case s.CPUs < 0 || s.CPUs > 256 || s.MemoryMB < 0 || s.MemoryMB > 1<<21 || s.PidsLimit < 0:
		return errors.New("resources out of range")
	case s.BotID != "" && !runIDRE.MatchString(s.BotID):
		return errors.New("a bot turn's container needs the bot's id")
	}
	if s.Repo == "" {
		// No repository yet: a V2 run's project finder works in its home directory.
		return nil
	}
	_, _, err := CloneURL(s.Repo)
	return err
}

// Create starts the run's container at spec.Generation, replacing whatever older container the
// run has on this host: its network, a run credential bound to the container, a gateway token
// derived from it, its agent socket, the run's latest checkpoint when the checkout is new, and the
// container itself. It returns once the runner reports ready (the checkout prepared and Paseo
// serving), with the Paseo connection made.
func (m *Manager) Create(ctx context.Context, spec CreateSpec) (CreateResult, error) {
	if err := spec.Validate(); err != nil {
		return CreateResult{}, err
	}
	name, err := ContainerName(spec.RunID, spec.Generation)
	if err != nil {
		return CreateResult{}, err
	}
	dir, err := m.runDir(spec.RunID)
	if err != nil {
		return CreateResult{}, err
	}
	m.noteAsked(spec.RunID, spec.Generation)
	if r, err := m.rejoin(ctx, spec, name); r != nil {
		if err != nil {
			defer m.lockRun(spec.RunID)()
			return m.failStart(ctx, r, err)
		}
		return m.finishStart(ctx, r)
	}
	// An earlier container of the run here (its project finder's) goes, and its credential with the next line's.
	if ref, ok := m.earlier(spec); ok && m.cfg.BeforeRemove != nil {
		m.cfg.BeforeRemove(ctx, ref, "")
	}
	// The credential first: a stale generation is refused here, before the run's newer container,
	// which this host may be running, is touched. Minting a newer one revokes the older's.
	root, err := m.api.mintRoot(ctx, spec.owner(), name, spec.Generation, spec.Image)
	if err != nil {
		return CreateResult{}, fmt.Errorf("the run credential: %w", err)
	}
	// From here what the start does to the run on this host is one generation's at a time: its
	// lock is held but while it waits for the container to be ready.
	release := sync.OnceFunc(m.lockRun(spec.RunID))
	defer release()
	if m.removedBefore(spec.RunID, spec.Generation) {
		// The run was removed while its credential was on its way: the removal stands, and this
		// start touches nothing (it would recreate what the removal took away).
		cctx, cancel := m.cleanupContext(ctx)
		defer cancel()
		if err := m.api.revoke(cctx, root.Token, name, "container_exit"); err != nil {
			m.cfg.Logf("runner: run %s: revoking %s's run credential: %v", spec.RunID, name, err)
		}
		return CreateResult{}, errRunRemoved
	}
	if n, ok := m.newerStarted(spec.RunID, spec.Generation); ok {
		// The credential's answer came after a newer generation's start began: this one stands
		// down, touching nothing of the newer one's.
		cctx, cancel := m.cleanupContext(ctx)
		defer cancel()
		if err := m.api.revoke(cctx, root.Token, name, "container_exit"); err != nil {
			m.cfg.Logf("runner: run %s: revoking %s's run credential: %v", spec.RunID, name, err)
		}
		return CreateResult{}, fmt.Errorf("a newer generation (%d) of the run started on this host", n)
	}
	m.noteStart(spec.RunID, spec.Generation)
	// One container per run: the run's earlier one (if this host has one) goes.
	finder := m.finderBefore(ctx, spec)
	m.detach(spec.RunID)
	if err := errors.Join(m.dropTry(ctx, dir), m.removeRun(ctx, spec.RunID)); err != nil {
		_ = m.api.revoke(ctx, root.Token, name, "container_exit")
		return CreateResult{}, err
	}
	kept, err := m.dropFinderWork(finder)
	if err != nil {
		_ = m.api.revoke(ctx, root.Token, name, "container_exit")
		return CreateResult{}, err
	}
	_, repoName, _ := CloneURL(spec.Repo)
	bindStart := time.Now()
	standbyID := m.takeStandby(ctx, spec, dir, name)
	warm := standbyID != ""
	bindTime := time.Since(bindStart)
	ioDir, work := filepath.Join(dir, "io"), filepath.Join(dir, "work")
	dirErr := os.MkdirAll(work, 0o700)
	if dirErr == nil && spec.BotID != "" {
		dirErr = os.MkdirAll(filepath.Join(work, "bot"), 0o700)
	}
	if dirErr == nil && !warm {
		dirErr = os.RemoveAll(ioDir)
	}
	if dirErr == nil {
		dirErr = os.RemoveAll(filepath.Join(dir, attemptsDirName))
	}
	if dirErr == nil {
		dirErr = os.MkdirAll(ioDir, 0o700)
	}
	if dirErr == nil && len(filepath.Join(ioDir, PaseoSockName)) > 107 {
		dirErr = fmt.Errorf("the run's socket path under %s is too long for a Unix socket: set a shorter HOST_RUNNER_STATE_DIR", m.cfg.StateDir)
	}
	st := state{RunID: spec.RunID, Container: name, Generation: spec.Generation, Image: spec.Image, Repo: spec.Repo,
		Branch: spec.Branch, Base: spec.Base, Providers: spec.Providers, Routes: spec.Routes, CapTokens: spec.CapTokens, Paseo: !spec.NoPaseo,
		BotID: spec.BotID, StandbyID: standbyID, CreatedAt: m.now().UTC(), Transcripts: kept}
	r := &run{checking: make(chan struct{}, 1), st: st, dir: dir, env: envStart{on: spec.Repo != "" && spec.BotID == "", cpus: spec.CPUs, memoryMB: spec.MemoryMB}}
	if _, ok := m.cfg.Engine.(Docker); ok {
		r.spare = spec.standbyKey()
	}
	m.reportStart(ctx, r, PhaseCreating, "", "", "")
	fail := func(err error) (CreateResult, error) { return m.failStart(ctx, r, err) }
	r.setRoot(root)
	if dirErr != nil {
		return fail(dirErr)
	}
	if !warm {
		if _, err := m.cfg.Network.Create(ctx, spec.RunID, m.cfg.Policy); err != nil {
			return fail(fmt.Errorf("the run network: %w", err))
		}
	}
	if err := m.save(r); err != nil {
		return fail(err)
	}
	if err := m.renewGateway(ctx, r); err != nil {
		return fail(fmt.Errorf("the gateway token: %w", err))
	}
	if r.env.on {
		// The environment an earlier container of the run settled on, on this host or another.
		if err := m.loadEnvironment(ctx, r, r.currentRoot(), false); err != nil {
			return fail(err)
		}
		if err := m.giveProof(r); err != nil {
			return fail(fmt.Errorf("the run's environment: %w", err))
		}
	}
	if _, err := os.Stat(filepath.Join(work, repoName, ".git")); errors.Is(err, os.ErrNotExist) && spec.Repo != "" && !spec.NoRestore {
		if err := m.fetchRestore(ctx, r, filepath.Join(ioDir, RestoreName)); err != nil {
			return fail(fmt.Errorf("fetching the run's checkpoint: %w", err))
		}
	}
	if spec.Repo != "" && spec.BotID == "" {
		if err := m.fetchMergeInputs(ctx, r, filepath.Join(ioDir, MergeInputsName)); err != nil {
			return fail(fmt.Errorf("fetching merge inputs: %w", err))
		}
	}
	if len(spec.ClaudeModels) > 0 {
		b, err := json.Marshal(spec.ClaudeModels)
		if err == nil {
			err = writeFileAtomic(filepath.Join(ioDir, ClaudeModelsName), b, 0o600)
		}
		if err != nil {
			return fail(fmt.Errorf("the Claude models: %w", err))
		}
	}
	checkout := isCheckout(filepath.Join(work, repoName))
	if checkout || exists(filepath.Join(ioDir, RestoreName)) {
		// A run that has already worked and pinned none has none: its runner looks for no file.
		r.env.settled, r.env.worked = true, true
	}
	if err := m.serveAgentSock(r); err != nil {
		return fail(err)
	}
	_ = removeTree(filepath.Join(work, SetupCopyDir)) // a start before this one left it; with it there this one gets none
	if r.env.on && !checkout {
		r.copy = m.giveCopy(ctx, r, root.AccountID, work)
	}
	ttl := spec.TTL
	if ttl <= 0 {
		ttl = 48 * time.Hour
	}
	env := m.runnerEnv(r.st)
	env[EnvAgentSock] = filepath.Join(IODir, AgentSockName)
	if spec.NoPaseo {
		env[EnvPaseo] = "off"
	}
	if r.env.on {
		env[EnvEnvironment] = "on"
		if m.saved != nil && m.cfg.SavedSetups {
			switch {
			case r.env.worked:
				r.setup = &startSetup{why: notANewRun}
			case r.env.settled && r.st.Environment != nil && r.st.Environment.Found:
				// The first placement pinned the file but had no room to check out.
				r.env.wantInputs = true
				env[envSetupInputs] = "on"
			}
		}
	}
	if r.copy != nil && r.copy.commit != "" {
		env[EnvSavedCopy] = r.copy.commit
	}
	if spec.BotID != "" {
		env[EnvBotID], env[EnvBotTurnID], env[EnvBotDir] = spec.BotID, spec.RunID, BotWorkDir
	}
	if slices.Contains(spec.Routes, "pdw") {
		env[EnvPDW] = "on" // the runner points its agents' pdw at the gateway's /pdw/ route
	}
	cs, err := m.containerSpec(r, env, ttl, r.env.cpus, r.env.memoryMB, spec.PidsLimit)
	if err != nil {
		return fail(err)
	}
	if err := m.recordStart(r); err != nil {
		return fail(fmt.Errorf("recording the start: %w", err))
	}
	began := time.Now()
	if !warm {
		err = m.cfg.Engine.Run(ctx, cs)
	}
	ended := time.Now()
	if err != nil {
		result, err := fail(err)
		result.RunBegan, result.RunEnded = began, ended
		return result, err
	}
	m.mu.Lock()
	m.runs[spec.RunID] = r
	m.mu.Unlock()
	release()
	result, err := m.finishStart(ctx, r)
	if warm {
		result.StandbyMs = bindTime.Milliseconds()
	}
	if err == nil && spec.BotSession {
		m.offerStandby(r.spare)
	}
	result.RunBegan, result.RunEnded = began, ended
	return result, err
}

// finishStart waits for r's container, which runs and is in m.runs, and completes its start. The caller does
// not hold the run's start lock.
func (m *Manager) finishStart(ctx context.Context, r *run) (CreateResult, error) {
	status, err := m.waitReady(ctx, r)
	r.setup.stop()
	defer m.lockRun(r.st.RunID)() // no newer generation's start acts on the run while this one ends
	if err != nil {
		return m.failStart(ctx, r, err)
	}
	if r.removed.Load() {
		return m.failStart(ctx, r, errRunRemoved)
	}
	if n, ok := m.superseded(r); ok {
		return m.failStart(ctx, r, fmt.Errorf("the run container was replaced by a newer generation (%d) on this host", n))
	}
	if r.st.Paseo {
		// Its supervisor starts a daemon that ends again within seconds, as one may as the container starts.
		_, err := m.Paseo(ctx, r.st.RunID)
		for deadline := time.Now().Add(paseoAnswerWithin); err != nil && ctx.Err() == nil && !errors.Is(err, ErrNoRun) && time.Now().Before(deadline); _, err = m.Paseo(ctx, r.st.RunID) {
			time.Sleep(500 * time.Millisecond)
		}
		if err != nil {
			return m.failStart(ctx, r, fmt.Errorf("connecting to the run's Paseo daemon: %w", err))
		}
	}
	m.startRenewal(r)
	m.reportStart(ctx, r, PhaseReady, r.copy.checkoutDetail(status.Checkout), status.Head, status.Restored)
	m.refreshCopyLater(r, r.copy, status.Checkout)
	return CreateResult{Container: r.st.Container, Generation: r.st.Generation, Head: status.Head, Restored: status.Restored,
		Branch: r.st.Branch, Base: status.Base}, nil
}

// failStart ends r's start for err: it tears down what the start made and reports it failed. The caller holds
// the run's start lock.
func (m *Manager) failStart(ctx context.Context, r *run, err error) (CreateResult, error) {
	if r.removed.Load() {
		// The removal tore it all down and reported it removed: nothing is left to do or say.
		if !errors.Is(err, errRunRemoved) {
			err = fmt.Errorf("%w (%v)", errRunRemoved, err)
		}
		return CreateResult{}, err
	}
	// The start may have failed because its command's time ran out or the host client is
	// stopping: its teardown and its report still happen, in their own bounded time, so the
	// server's record says failed rather than the phase it was in.
	cctx, cancel := m.cleanupContext(ctx)
	defer cancel()
	// The work directory stays: it may be a surviving checkout with work no checkpoint has.
	if cerr := m.teardown(cctx, r, "container_exit", failedStart); cerr != nil {
		err = fmt.Errorf("%w (and its cleanup failed: %v)", err, cerr)
	}
	if IsEnvironmentFailure(err.Error()) {
		err = fmt.Errorf("%w%s", err, environmentRecovery)
	}
	m.reportStart(cctx, r, PhaseFailed, err.Error(), "", "")
	return CreateResult{}, err
}

// reportStart tells the server the phase of r's start.
func (m *Manager) reportStart(ctx context.Context, r *run, phase, detail, head, restored string) {
	if err := m.api.report(ctx, r.st.owner(), phaseReport{ContainerID: r.st.Container, Generation: r.st.Generation, Image: r.st.Image,
		Phase: phase, Detail: detail, Head: head, Restored: restored}); err != nil {
		m.cfg.Logf("runner: run %s: reporting %s: %v", r.st.RunID, phase, err)
	}
}

// runnerEnv is the environment of the container of st, a run's or a try's: what its runner needs and
// nothing secret.
func (m *Manager) runnerEnv(st state) map[string]string {
	env := map[string]string{
		EnvRunID: st.RunID, EnvRepo: st.Repo, EnvBranch: st.Branch, EnvIO: IODir, EnvWork: WorkDir,
		"HOME":     filepath.Join(WorkDir, "home"),
		"GOTMPDIR": filepath.Join(WorkDir, GoTmpDir),
		// in the /tmp tmpfs (containerSpec): secret files stay in memory and go with the container
		EnvSecretDir: SecretDir,
	}
	for k, v := range map[string]string{EnvBase: st.Base, EnvGitName: m.cfg.GitName, EnvGitEmail: m.cfg.GitEmail,
		"INTELLIGENCE_GATEWAY_URL": m.cfg.GatewayURL, "INTELLIGENCE_GATEWAY_PROXY": m.cfg.GatewayProxy} {
		if v != "" {
			env[k] = v
		}
	}
	if v := gatewayNoProxy(m.cfg.GatewayURL); v != "" && m.cfg.GatewayProxy != "" {
		env["NO_PROXY"], env["no_proxy"] = v, v
	}
	return env
}

// containerSpec is r's container, a run's or a try's, on its own network and its own io and work
// directories.
func (m *Manager) containerSpec(r *run, env map[string]string, ttl time.Duration, cpus float64, memoryMB, pids int) (ContainerSpec, error) {
	netArgs, err := netfw.ContainerArgs(r.st.RunID)
	if err != nil {
		return ContainerSpec{}, err
	}
	mounts := []Mount{{Source: filepath.Join(r.dir, "work"), Target: WorkDir}, {Source: filepath.Join(r.dir, "io"), Target: IODir}}
	if m.cfg.Binary != "" {
		mounts = append(mounts, Mount{Source: m.cfg.Binary, Target: RunnerBinary, ReadOnly: true})
	}
	if m.cfg.ToolsDir != "" {
		mounts = append(mounts, Mount{Source: m.cfg.ToolsDir, Target: ToolsDir, ReadOnly: true})
	}
	if pids == 0 {
		pids = 4096
	}
	return ContainerSpec{Name: r.st.Container, Image: r.st.Image, User: m.cfg.User, Env: env, Mounts: mounts,
		Labels: map[string]string{LabelRun: r.st.RunID, LabelGeneration: fmt.Sprint(r.st.Generation),
			LabelExpires: m.now().Add(ttl).UTC().Format(time.RFC3339)},
		Tmpfs: []string{"/tmp:rw,nosuid,size=2g"}, Network: netArgs, Hosts: m.cfg.Hosts, CPUs: cpus, MemoryMB: memoryMB, PidsLimit: pids,
		Entrypoint: RunnerBinary, Cmd: []string{"runner"}}, nil
}

func readyPoll(bot bool, phase string, age time.Duration) time.Duration {
	if bot && phase == PhaseStarting && age < 15*time.Second {
		return 25 * time.Millisecond
	}
	return 200 * time.Millisecond
}

// waitReady waits for the runner's ready (or failed) status, reporting its phases as they come.
func (m *Manager) waitReady(ctx context.Context, r *run) (Status, error) {
	ioDir := filepath.Join(r.dir, "io")
	limit := m.cfg.ReadyTimeout + m.startAllowance(r)
	started := m.now()
	if r.rejoined {
		// The time without a host client counts too.
		if began := r.st.Start.Began; began.Before(started) {
			started = began
		}
		if r.setup != nil && r.setup.again != "" {
			limit += m.startAllowance(r)
		}
	}
	last := ""
	checkAt := time.Now().Add(4800 * time.Millisecond)
	for {
		if r.removed.Load() {
			return Status{}, errRunRemoved
		}
		s, err := ReadStatus(ioDir)
		// After the read: a newer generation's start (which writes the same status file) began
		// before the status it wrote could be read here.
		if n, ok := m.superseded(r); ok {
			return s, fmt.Errorf("the run container was replaced by a newer generation (%d) on this host", n)
		}
		if err == nil && s.Phase != last {
			// The first phase a rejoined start sees may be one its last host client reported, or did its part of.
			seen := r.rejoined && last == ""
			last = s.Phase
			switch s.Phase {
			case PhaseReady:
				return s, m.restoreLogins(ctx, r)
			case PhaseFailed:
				return s, fmt.Errorf(containerFailed+"%s", s.Error)
			default:
				detail := ""
				switch s.Phase {
				case PhaseCloning:
					detail = r.copy.cloningDetail()
				case PhaseServices:
					if again, err := m.setupAgain(ctx, r, s.SetupAgain); err != nil {
						return s, err
					} else if again {
						limit += m.startAllowance(r)
						detail = "again, from nothing"
					}
				case PhaseSetup:
					if r.env.wantInputs {
						r.env.wantInputs = false
						m.givePinnedSetup(ctx, r)
					}
					detail = r.setup.detail()
				}
				if r.try != nil {
					r.try.began(s.Phase, m.now())
				} else if seen && r.st.Start.Reported == s.Phase {
					m.cfg.Logf("runner: run %s: %s goes on under this host client", r.st.RunID, s.Phase)
				} else if rerr := m.api.report(ctx, r.st.owner(), phaseReport{ContainerID: r.st.Container, Generation: r.st.Generation,
					Phase: s.Phase, Detail: detail, Head: s.Head}); rerr != nil {
					m.cfg.Logf("runner: run %s: reporting %s: %v", r.st.RunID, s.Phase, rerr)
				} else if nerr := m.noteStep(r, func(st *startRecord) { st.Reported = s.Phase }); nerr != nil {
					m.cfg.Logf("runner: run %s: recording that %s was reported: %v", r.st.RunID, s.Phase, nerr)
				}
			}
			switch s.Phase {
			case PhaseServices, PhaseSetup, PhaseCheck:
				if seen && exists(filepath.Join(ioDir, envGoName(s.Phase))) {
					break // the last host client gave its go
				}
				if seen && s.Phase == PhaseServices {
					// It may have started some. Nothing of the run's has used them.
					if err := m.removeServices(ctx, r.st.RunID, r.st.Generation); err != nil {
						return s, err
					}
				}
				if err := m.environmentPhase(ctx, r, s.Phase); err != nil {
					return s, err
				}
			case PhaseStarting:
				if err := m.restoreLogins(ctx, r); err != nil {
					return s, err
				}
			}
		}
		if r.env.on && !r.env.settled {
			more, err := m.pinFound(ctx, r)
			if err != nil {
				return s, err
			}
			limit += more
		}
		if time.Now().After(checkAt) {
			checkAt = time.Now().Add(5 * time.Second)
			if ok, err := m.cfg.Engine.Running(ctx, r.st.Container); err == nil && !ok {
				if s, err := ReadStatus(ioDir); err == nil && s.Phase == PhaseFailed {
					return s, fmt.Errorf(containerFailed+"%s", s.Error)
				}
				return s, m.exited(ctx, r.st.Container)
			}
		}
		if m.now().After(started.Add(limit)) {
			return s, fmt.Errorf("the run container was not ready within %s (last phase %q)", limit, last)
		}
		select {
		case <-ctx.Done():
			return s, ctx.Err()
		case <-time.After(readyPoll(r.st.BotID != "", last, m.now().Sub(started))):
		}
	}
}

// exited is the error for a container that stopped before its runner reported: with the last of
// its output when the engine keeps it (redacted, as the run's error is readable with SQL), so the
// run's error says why. Reading the output takes at most 10s.
func (m *Manager) exited(ctx context.Context, container string) error {
	const msg = "the run container exited before it was ready"
	l, ok := m.cfg.Engine.(interface {
		Logs(ctx context.Context, container string) (string, error)
	})
	if !ok {
		return errors.New(msg)
	}
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	out, err := l.Logs(lctx, container)
	if tail := exitTail(Redact(out), 4, 500); err == nil && tail != "" {
		return fmt.Errorf("%s: %s", msg, tail)
	}
	return errors.New(msg)
}

// exitTail is out's last n non-blank lines, trimmed and joined with " / ", and at most max bytes
// (its end).
func exitTail(out string, n, max int) string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	s := strings.Join(lines, " / ")
	if len(s) > max {
		s = s[len(s)-max:]
	}
	return s
}

// setRoot gives r a new credential. The gateway token derived from the one before ended with it, so it is
// due again, also when deriving the next one fails at first.
func (r *run) setRoot(c rootCredential) {
	r.st.Root, r.st.RootExpires, r.st.GatewayExpires = c.Token, c.HardExpiresAt, time.Time{}
	tok := c.Token
	r.root.Store(&tok)
}

// currentRoot is the run's credential as last set ("" before one is minted).
func (r *run) currentRoot() string {
	if p := r.root.Load(); p != nil {
		return *p
	}
	return ""
}

func (m *Manager) save(r *run) error {
	if r.try != nil || r.st.Shell || r.st.personal != "" || r.st.boxRun != "" {
		return nil // neither is picked up again: their records are tryRecordName and shellRecordName
	}
	b, err := json.Marshal(r.st)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(r.dir, "run.json"), b, 0o600)
}

func (m *Manager) load(runID string) (*run, error) {
	dir, err := m.runDir(runID)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil {
		return nil, err
	}
	r := &run{dir: dir, checking: make(chan struct{}, 1)}
	if err := json.Unmarshal(b, &r.st); err != nil || r.st.RunID != runID {
		return nil, errors.New("the run's run.json is not this run's")
	}
	tok := r.st.Root
	r.root.Store(&tok)
	r.closed.Store(r.st.Isolated)
	return r, nil
}

// get is the live run, or the one on disk (a host client that restarted), or nil.
func (m *Manager) get(runID string) *run {
	m.mu.Lock()
	r := m.runs[runID]
	m.mu.Unlock()
	if r != nil {
		return r
	}
	r, err := m.load(runID)
	if err != nil || r.st.Failed {
		return nil // a failed start's record is only its removal's (record)
	}
	return r
}

// record is get, or the record a failed start left.
func (m *Manager) record(runID string) *run {
	if r := m.get(runID); r != nil {
		return r
	}
	r, err := m.load(runID)
	if err != nil {
		return nil
	}
	return r
}

// hasCheckout says whether r's work directory holds its repository's checkout (a clone in
// progress is elsewhere, Prepare).
func (r *run) hasCheckout() bool {
	_, name, err := CloneURL(r.st.Repo)
	if r.st.Repo == "" || err != nil {
		return false
	}
	return isCheckout(filepath.Join(r.dir, "work", name))
}

// routes are the gateway routes of the run's own token: its workflow's, and the secrets route when
// its repository's environment asks for secrets. The route opens nothing by itself: the secret
// broker delivers only what the run asked for and the owner granted.
func (r *run) routes() []string {
	e := r.environment()
	if e == nil || len(e.Secrets) == 0 || slices.Contains(r.st.Routes, gatewayauth.RouteSecrets) {
		return r.st.Routes
	}
	return append(slices.Clone(r.st.Routes), gatewayauth.RouteSecrets)
}

// renewGateway derives a new gateway token from the run's credential and writes it to io: the
// run's own, or the setup's while the container is isolated.
func (m *Manager) renewGateway(ctx context.Context, r *run) error {
	derive := func() (GatewayToken, error) {
		return m.api.deriveGateway(ctx, r.st.Root, r.st.Container, r.st.Providers, r.routes(), r.st.CapTokens)
	}
	if r.st.Isolated {
		derive = func() (GatewayToken, error) {
			return m.api.deriveSetupToken(ctx, r.st.Root, r.st.Container, setupTokenTTL)
		}
	}
	g, err := derive()
	if err != nil {
		return err
	}
	if r.st.personal != "" || r.st.boxRun != "" {
		r.boxGateway.Store(&g)
		r.st.GatewayExpires = g.ExpiresAt
		return nil
	}
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(r.dir, "io", GatewayName), b, 0o600); err != nil {
		return err
	}
	r.st.GatewayExpires = g.ExpiresAt
	return m.save(r)
}

// fetchRestore downloads the run's latest checkpoint into dir, checked against its record.
func (m *Manager) fetchRestore(ctx context.Context, r *run, dir string) error {
	cp, ok, err := m.api.latestCheckpoint(ctx, r.st.RunID, r.st.Root, r.st.Container)
	if err != nil || !ok {
		return err
	}
	if !shaRE.MatchString(cp.Head) {
		return errors.New("the checkpoint has no head")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	meta := Meta{Head: cp.Head, Branch: cp.Branch, Base: cp.Base, BaseCommit: cp.BaseCommit, StartBase: cp.StartBase}
	for _, f := range cp.Files {
		var file string
		switch f.Kind {
		case "bundle":
			file, meta.Bundle = BundleName, &File{Bytes: f.Bytes, SHA256: f.SHA256}
		case "diff":
			file, meta.Diff = DiffName, &File{Bytes: f.Bytes, SHA256: f.SHA256}
		default:
			continue
		}
		if err := m.download(ctx, f.URL, filepath.Join(dir, file), f.Bytes, f.SHA256); err != nil {
			return err
		}
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, MetaName), b, 0o600)
}

func (m *Manager) download(ctx context.Context, url, to string, size int64, sum string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := m.cfg.Client.Do(req)
	if err != nil {
		return errors.New("downloading a checkpoint file failed") // the URL is a credential: not in the error
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading a checkpoint file: object storage answered %d", resp.StatusCode)
	}
	f, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != sum {
		return errors.New("a downloaded checkpoint file does not match its checksum")
	}
	return nil
}

func (m *Manager) upload(ctx context.Context, url, dir, name string, size int64) error {
	f, err := openGuest(filepath.Dir(dir), filepath.Join(filepath.Base(dir), name))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, f)
	if err != nil {
		return err
	}
	req.ContentLength = size
	resp, err := m.cfg.Client.Do(req)
	if err != nil {
		return errors.New("uploading a checkpoint file failed") // the URL is a credential: not in the error
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("uploading a checkpoint file: object storage answered %d", resp.StatusCode)
	}
	return nil
}

// errRunRemoved ends a start whose run was removed while its container was starting.
var errRunRemoved = errors.New("the run was removed while its container was starting")

// ErrNoRun is a command for a run this host has no container for.
var ErrNoRun = errors.New("no run container for this run on this host")

// Exec runs argv in the run's container as the run user, from its checkout's parent (/work).
func (m *Manager) Exec(ctx context.Context, runID string, argv []string) (ExecResult, error) {
	r := m.get(runID)
	if r == nil {
		return ExecResult{}, ErrNoRun
	}
	if len(argv) == 0 {
		return ExecResult{}, errors.New("nothing to run")
	}
	return m.cfg.Engine.Exec(ctx, r.st.Container, m.cfg.User, WorkDir, argv)
}

// Checkpoint takes the run's checkpoint now, for reason (next, back, skip, done, manual) at step,
// and uploads it: the runner writes it in the container, the host uploads its files straight to
// object storage with the server's presigned URLs. A checkout with nothing past its base and
// nothing uncommitted has nothing to keep: no checkpoint is recorded.
func (m *Manager) Checkpoint(ctx context.Context, runID, reason string, step *int) (CheckpointResult, error) {
	if r := m.get(runID); r != nil {
		if err := m.reportAgentSessions(ctx, r); err != nil {
			m.cfg.Logf("runner: run %s: reporting its agents' sessions: %v", runID, err)
		}
	}
	return m.checkpoint(ctx, runID, reason, step, "")
}

// earlier is the container of an older generation that spec's run has here.
func (m *Manager) earlier(spec CreateSpec) (RunContainerRef, bool) {
	m.mu.Lock()
	r := m.runs[spec.RunID]
	m.mu.Unlock()
	if r == nil || !r.saysThings() || r.st.Generation >= spec.Generation {
		return RunContainerRef{}, false
	}
	return RunContainerRef{spec.RunID, r.st.Generation}, true
}

// checkpoint is Checkpoint, recorded with the removal command collect when it is not "" (the
// run has ended: its run credential is revoked).
func (m *Manager) checkpoint(ctx context.Context, runID, reason string, step *int, collect string) (CheckpointResult, error) {
	r := m.get(runID)
	if r == nil {
		return CheckpointResult{}, ErrNoRun
	}
	if r.st.Repo == "" {
		// No checkout: nothing to keep, but its agents' sessions.
		return CheckpointResult{Transcripts: m.copyTranscripts(runID, r.dir, false)}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := filepath.Join(r.dir, "io", CheckpointDir)
	res, err := m.cfg.Engine.Exec(ctx, r.st.Container, m.cfg.User, WorkDir,
		[]string{"intelligence", "runner", "checkpoint", "--out", filepath.Join(IODir, CheckpointDir)})
	if err != nil {
		return CheckpointResult{}, err
	}
	if res.ExitCode != 0 {
		return CheckpointResult{}, fmt.Errorf("the runner could not write a checkpoint (exit %d): %s", res.ExitCode, lastLines(res.Output, 20))
	}
	cp, err := m.uploadCheckpoint(ctx, r, out, reason, step, collect)
	if err != nil {
		return cp, err
	}
	cp.Transcripts = m.copyTranscripts(runID, r.dir, false)
	return cp, nil
}

func (m *Manager) uploadCheckpoint(ctx context.Context, r *run, dir, reason string, step *int, collect string) (CheckpointResult, error) {
	meta, err := ReadMeta(dir)
	if err != nil {
		return CheckpointResult{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if meta.Change != nil {
		meta.Change.Environment = fitEnvironment(meta.Change.Environment)
	}
	if meta.Bundle == nil && meta.Diff == nil {
		return CheckpointResult{Head: meta.Head, Change: meta.Change, Delivery: deliveryOf(meta)}, nil
	}
	auth := checkpointAuth{Root: r.st.Root, Collect: collect}
	rec, err := m.api.createCheckpoint(ctx, r.st.RunID, auth, r.st.Container, reason, step, meta)
	if err != nil {
		return CheckpointResult{}, err
	}
	for _, f := range rec.Files {
		name := map[string]string{"bundle": BundleName, "diff": DiffName}[f.Kind]
		if name == "" {
			continue
		}
		if err := m.upload(ctx, f.URL, dir, name, f.Bytes); err != nil {
			return CheckpointResult{}, err
		}
	}
	if err := m.api.completeCheckpoint(ctx, r.st.RunID, auth, r.st.Container, rec.CheckpointID); err != nil {
		return CheckpointResult{}, err
	}
	return CheckpointResult{CheckpointID: rec.CheckpointID, Head: meta.Head, Files: len(rec.Files), Change: meta.Change, Delivery: deliveryOf(meta)}, nil
}

// ErrNoCheckout refuses gate checks of a run with no repository.
var ErrNoCheckout = errors.New("this run has no repository to check")

// Gate runs the checks the run's repository declares at sha (`intelligence runner gate`, in the
// container, on a scratch checkout of sha) and returns their outcomes. It tracks the execution in
// r.dir/io/gate-<cmdID> so a host restart rejoins or reads the completed result without starting
// duplicate checks, and terminates any stale prior gate attempt when a new cmdID arrives. It does
// not hold the run's lock: checks may take most of an hour, and moves and checkpoints go on
// meanwhile.
// reviewed is the run's commits its gates reviewed or its sign-offs decided on, which the result
// says Head is an ordinary rebase of (GateResult.RebaseOf). passed is the commands of the checks that
// passed at sha before: they don't run again, but for a public one and those of a commit with a setup of its own.
func (m *Manager) Gate(ctx context.Context, runID, cmdID, sha string, reviewed, passed []string) (GateResult, error) {
	if !ValidCommandID(cmdID) {
		return GateResult{}, fmt.Errorf("%q is not a valid command id", cmdID)
	}
	r := m.get(runID)
	if r == nil {
		return GateResult{}, ErrNoRun
	}
	if r.st.Repo == "" {
		return GateResult{}, ErrNoCheckout
	}
	if !shaRE.MatchString(sha) {
		return GateResult{}, fmt.Errorf("%q is not a commit's id", sha)
	}
	argv := []string{"intelligence", "runner", "gate", "--sha", sha, "--out", attemptContainerDir(attemptKindGate, cmdID)}
	var ok []string
	for _, c := range reviewed {
		if shaRE.MatchString(c) && len(ok) < maxGateReviewed {
			ok = append(ok, c)
		}
	}
	// A commit that changes the environment file has its checks in the setup it brings, apart from the run.
	if g, err := m.ownGate(ctx, r, cmdID, sha, ok); err != nil {
		return GateResult{}, err
	} else if g != nil {
		return *g, nil
	}
	var vars []string
	if len(ok) > 0 {
		vars = append(vars, GateReviewedEnv+"="+strings.Join(ok, ","))
	}
	if len(passed) > 0 {
		b, err := json.Marshal(passed)
		if err != nil {
			return GateResult{}, err
		}
		vars = append(vars, GatePassedEnv+"="+string(b))
	}
	res, out, cleanup, err := m.runTrackedAttempt(ctx, r, attemptKindGate, cmdID, sha, vars, argv)
	if err != nil {
		return GateResult{}, err
	}
	defer cleanup()
	if res.ExitCode != 0 {
		return GateResult{}, fmt.Errorf("the runner could not run the checks (exit %d): %s", res.ExitCode, lastLines(Redact(res.Output), 20))
	}
	g, err := ReadGateResult(out)
	if err != nil {
		return GateResult{}, err
	}
	if g.Head != sha {
		return GateResult{}, fmt.Errorf("the runner checked %s, not %s", short(g.Head), short(sha))
	}
	return g, nil
}

// LandTokenTTL bounds the gateway token a land pushes with.
const LandTokenTTL = 30 * time.Minute

// Verify verifies the deploy of the landed commit sha (`intelligence runner verify`, in the
// container): it polls the deploy's version URL until it reports sha, runs the smoke checks, and
// under auto_revert leaves a commit reverting base..sha for the land service. Like Gate, it tracks
// the execution (in r.dir/io/verify-<cmdID>) so host restarts rejoin or collect the saved result,
// and does not hold the run's lock.
func (m *Manager) Verify(ctx context.Context, runID, cmdID, sha, base string) (VerifyResult, error) {
	if !ValidCommandID(cmdID) {
		return VerifyResult{}, fmt.Errorf("%q is not a valid command id", cmdID)
	}
	r := m.get(runID)
	if r == nil {
		return VerifyResult{}, ErrNoRun
	}
	if r.st.Repo == "" {
		return VerifyResult{}, ErrNoCheckout
	}
	if !shaRE.MatchString(sha) || (base != "" && !shaRE.MatchString(base)) {
		return VerifyResult{}, fmt.Errorf("%q is not a commit's id", sha)
	}
	argv := []string{"intelligence", "runner", "verify", "--sha", sha}
	if base != "" {
		argv = append(argv, "--base", base)
	}
	argv = append(argv, "--out", attemptContainerDir(attemptKindVerify, cmdID))
	res, out, cleanup, err := m.runTrackedAttempt(ctx, r, attemptKindVerify, cmdID, sha, nil, argv)
	if err != nil {
		return VerifyResult{}, err
	}
	defer cleanup()
	if res.ExitCode != 0 {
		return VerifyResult{}, fmt.Errorf("the runner could not verify the deploy (exit %d): %s", res.ExitCode, lastLines(Redact(res.Output), 20))
	}
	v, err := ReadVerifyResult(out)
	if err != nil {
		return VerifyResult{}, err
	}
	if v.Sha != sha {
		return VerifyResult{}, fmt.Errorf("the runner verified %s, not %s", short(v.Sha), short(sha))
	}
	return v, nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// Remove ends the run's container: with collect, a last checkpoint first (its failure is reported
// and does not stop the removal); then SIGTERM, which has the runner stop Paseo and write io/collect
// (uploaded when collect found the container gone); the container's removal; the revocation of
// its run credential, which revokes its gateway tokens; the run network; and the run's directory.
// The agents' sessions are copied out before the SIGTERM and again before the directory goes.
func (m *Manager) Remove(ctx context.Context, runID string, collect bool) (RemoveResult, error) {
	if !runIDRE.MatchString(runID) {
		return RemoveResult{}, errors.New("a run container needs the run's id")
	}
	defer m.lockForRemoval(runID, -1)()
	out, err := m.removeLocked(ctx, runID, "", collect, false)
	return out.res, err
}

// removeOutcome is a removal's result with what its receipt records beyond it.
type removeOutcome struct {
	res        RemoveResult
	kept       bool   // the run's checkout stayed on this host
	checkpoint string // cpOutcome*
	stopped    bool   // the container is confirmed stopped or removed
}

// removeLocked is Remove with the run's lock held. priorCheckpointSaved says an earlier attempt
// saved the last checkpoint and the container has been stopped since: with nothing newer to
// collect, the checkout need not be kept. command is the fleet command it runs, "" for none.
func (m *Manager) removeLocked(ctx context.Context, runID, command string, collect, priorCheckpointSaved bool) (removeOutcome, error) {
	r := m.record(runID)
	gen := -1
	if r != nil {
		gen = r.st.Generation
	}
	m.noteRemoved(runID, gen)
	if r == nil {
		// Nothing recorded: still make sure no container or network of the run is left.
		rmErr := m.removeRun(ctx, runID)
		err := errors.Join(rmErr, m.cfg.Network.Remove(ctx, runID))
		var res RemoveResult
		var kept bool
		var cpOutcome string
		if dir, derr := m.runDir(runID); derr == nil {
			err = errors.Join(err, m.dropTry(ctx, dir))
			res.Transcripts = m.copyTranscripts(runID, dir, true)
			name := keptCheckoutName(dir)
			switch {
			case collect && !priorCheckpointSaved && hasKeptCheckout(dir, name):
				// A checkout an earlier removal (or a failed start) kept, its record gone: the
				// removal run again (its answer lost, the host client restarted) keeps it too.
				res.CheckpointError = "no last checkpoint: the run has no container on this host; " + checkoutKept
				kept = true
				cpOutcome = cpOutcomeSkippedNotRunning
				err = errors.Join(err, keepOnlyCheckout(dir, name))
			case err != nil:
				// Not removed: the agents' home stays, with no credential, for the removal run again.
				if kerr := keepOnlyCheckout(dir, ""); !errors.Is(kerr, os.ErrNotExist) {
					err = errors.Join(err, kerr)
				}
			default:
				_ = os.RemoveAll(dir)
			}
		}
		return removeOutcome{res, kept, cpOutcome, rmErr == nil}, err
	}
	r.removed.Store(true) // a start still waiting for this container stops (Create)
	r.copy.stop()         // do not wait for the final checkpoint to cancel a refresh
	g := r.st.Generation
	res := RemoveResult{Container: r.st.Container, Generation: &g}
	// The agents' sessions, once more before the daemon goes (best effort).
	if err := m.reportAgentSessions(ctx, r); err != nil {
		m.cfg.Logf("runner: run %s: reporting its agents' sessions: %v", runID, err)
	}
	report := func(phase, detail string) {
		if err := m.api.report(ctx, r.st.owner(), phaseReport{ContainerID: r.st.Container, Generation: r.st.Generation, Phase: phase, Detail: detail}); err != nil {
			m.cfg.Logf("runner: run %s: reporting %s: %v", runID, phase, err)
		}
	}
	cpOutcome := cpOutcomeNone
	if collect && r.st.Repo != "" {
		// An ended run's credential was revoked when it ended: the server answers the collecting
		// report with the removal command it takes the last checkpoint with instead.
		ans, rerr := m.api.reportPhase(ctx, r.st.owner(), phaseReport{ContainerID: r.st.Container, Generation: r.st.Generation, Phase: PhaseCollecting})
		if rerr != nil {
			m.cfg.Logf("runner: run %s: reporting %s: %v", runID, PhaseCollecting, rerr)
		}
		running, _ := m.cfg.Engine.Running(ctx, r.st.Container)
		var cp CheckpointResult
		var err error
		if running {
			cp, err = m.checkpoint(ctx, runID, "collect", nil, ans.CollectCommand)
		} else if _, serr := os.Stat(filepath.Join(r.dir, "io", CollectDir, MetaName)); serr == nil {
			// The container already stopped and left its last checkpoint.
			r.mu.Lock()
			cp, err = m.uploadCheckpoint(ctx, r, filepath.Join(r.dir, "io", CollectDir), "collect", nil, ans.CollectCommand)
			r.mu.Unlock()
		}
		if err != nil {
			res.CheckpointError = err.Error()
			cpOutcome = cpOutcomeFailed
			m.cfg.Logf("runner: run %s: the last checkpoint failed: %v", runID, err)
		} else if cp.Head != "" {
			res.Checkpoint = &cp
			cpOutcome = cpOutcomeSaved
		}
	}
	// Work the last checkpoint could not keep (no container to take it in, or it failed) stays on
	// this host, as a failed start leaves it, rather than going with the run's directory.
	how := removeAll
	kept := false
	if collect && res.Checkpoint == nil && r.hasCheckout() && (!priorCheckpointSaved || res.CheckpointError != "") {
		how = removeKeepCheckout
		kept = true
		if res.CheckpointError == "" {
			res.CheckpointError = "no last checkpoint: the run's container was not running; " + checkoutKept
			cpOutcome = cpOutcomeSkippedNotRunning
		} else {
			res.CheckpointError += "; " + checkoutKept
		}
	}
	if m.cfg.BeforeRemove != nil && r.saysThings() {
		m.cfg.BeforeRemove(ctx, RunContainerRef{runID, r.st.Generation}, command)
	}
	// The agents' sessions as they are now, should the stop lose or cut short one; the teardown
	// copies them again once the container has stopped.
	r.mu.Lock()
	m.collectTranscripts(r)
	r.mu.Unlock()
	stopped, err := m.teardownWithStatus(ctx, r, "container_exit", how)
	r.mu.Lock()
	res.Transcripts = r.st.Transcripts
	session := r.st.KeepSession
	r.mu.Unlock()
	if err != nil {
		// Not removed: the record stays, so the removal can be run again.
		err = fmt.Errorf("removing the run's container: %w", err)
		cctx, cancel := m.cleanupContext(ctx)
		defer cancel()
		if rerr := m.api.report(cctx, r.st.owner(), phaseReport{ContainerID: r.st.Container, Generation: r.st.Generation, Phase: PhaseFailed,
			Detail: err.Error()}); rerr != nil {
			m.cfg.Logf("runner: run %s: reporting %s: %v", runID, PhaseFailed, rerr)
		}
		return removeOutcome{res, kept, cpOutcome, stopped}, err
	}
	report(PhaseRemoved, res.CheckpointError)
	// A long turn can outlast the spare offered at start. Replenish only
	// after successful collection, when there is a session to resume and
	// no other active container needs the room. A live slot wins.
	if r.spare.image != "" && session != nil && m.sessions.has(*session) && len(m.Runs()) == 0 {
		m.offerStandby(r.spare)
	}
	return removeOutcome{res, kept, cpOutcome, stopped}, nil
}

// checkoutKept says, in a removal's result and report, that the run's checkout stayed on the host.
const checkoutKept = "its checkout is kept on this host"

// keptName is the host-only note a removal that keeps a run's checkout leaves in its directory
// (keptCheckout): which directory of work/ is the checkout. It holds no credential.
const keptName = "kept.json"

type keptCheckout struct {
	Checkout string `json:"checkout"`
}

// keptCheckoutName is the checkout an earlier removal kept in the run directory dir ("" when none
// says).
func keptCheckoutName(dir string) string {
	var k keptCheckout
	b, err := os.ReadFile(filepath.Join(dir, keptName))
	if err != nil || json.Unmarshal(b, &k) != nil || k.Checkout != filepath.Base(k.Checkout) || strings.HasPrefix(k.Checkout, ".") {
		return ""
	}
	return k.Checkout
}

// isCheckout says whether p is a directory with a .git directory.
func isCheckout(p string) bool {
	fi, err := os.Stat(filepath.Join(p, ".git"))
	if err != nil {
		return false
	}
	return fi.IsDir()
}

// hasKeptCheckout says whether the run directory dir's work directory holds a checkout to keep:
// the one name says (keptCheckoutName), or, when none does, any directory with a .git directory
// (with no name to tell a checkout from a clone in progress, none is taken for one).
func hasKeptCheckout(dir, name string) bool {
	work := filepath.Join(dir, "work")
	if name != "" {
		return isCheckout(filepath.Join(work, name))
	}
	entries, err := os.ReadDir(work)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() && isCheckout(filepath.Join(work, e.Name())) {
			return true
		}
	}
	return false
}

// dropAttachments removes the attachments the host gave the run's agents (attachment.Dir) from the directories in
// work, a run's work directory that stays when its container has gone. A link there is the agents' own, and
// nothing is removed through it.
func dropAttachments(work string) error {
	root, err := os.OpenRoot(work)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	entries, err := os.ReadDir(work)
	errs := []error{err}
	for _, e := range entries {
		scratch := filepath.Join(e.Name(), filepath.Dir(attachment.Dir))
		if st, err := root.Lstat(scratch); e.IsDir() && err == nil && st.IsDir() {
			_ = root.Chmod(scratch, st.Mode().Perm()|0o700) // one that refuses its owner; what this cannot do fails below
			errs = append(errs, removeTreeIn(root, filepath.Join(e.Name(), attachment.Dir)))
		}
	}
	return errors.Join(errs...)
}

// removeTreeIn is removeTree for p in root, where a container that still runs can change a directory for a link
// meanwhile: nothing outside root is removed.
func removeTreeIn(root *os.Root, p string) error {
	fi, err := root.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return root.Remove(p)
	}
	parent, err := root.OpenFile(filepath.Dir(p), os.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return removeDirIn(int(parent.Fd()), filepath.Join(root.Name(), p))
}

// keepOnlyCheckout removes all of the run directory dir but its work directory, and from that the
// attachments, the saved copies a start did not get to use (givenDirs) and, for the checkout name ("" unknown), the
// clone in progress beside it (<name>.clone, Prepare). What stays is the work directory and a note
// naming its checkout (keptName), with no record or credential.
func keepOnlyCheckout(dir, name string) error {
	var errs []error
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != "work" && e.Name() != keptName {
			errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}
	errs = append(errs, removeGiven(filepath.Join(dir, "work")), dropAttachments(filepath.Join(dir, "work")))
	if name != "" {
		errs = append(errs, os.RemoveAll(filepath.Join(dir, "work", name+".clone")))
		b, err := json.Marshal(keptCheckout{Checkout: name})
		if err == nil {
			err = writeFileAtomic(filepath.Join(dir, keptName), b, 0o600)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// teardownHow is what a teardown leaves of a run's directory.
type teardownHow int

const (
	// failedStart keeps the work directory (it may be a surviving checkout with work no checkpoint
	// has) and a failed record (state.Failed) for the run's removal.
	failedStart        teardownHow = iota
	removeAll                      // the run's whole directory goes
	removeKeepCheckout             // all but the work directory goes
)

// teardown stops and removes r's container, revokes its credential and removes its network and
// its directory (how says what of the directory stays). A removal copies the agents' sessions
// just before the directory goes, once nothing in the container can write them (it stopped or was
// removed), and after the credential's revocation and the network's removal, so neither waits for
// the copy; its receipts are in the run's record (state.Transcripts). Each step runs whatever the earlier ones
// did, and what failed is the error. Failed, the run's record stays, so its removal can run again.
// A start a newer generation replaced on this host touches only its own container and credential:
// the run's network, containers and directory are the newer one's.
func (m *Manager) teardown(ctx context.Context, r *run, reason string, how teardownHow) error {
	_, err := m.teardownWithStatus(ctx, r, reason, how)
	return err
}

// teardownWithStatus is teardown, also saying whether the container is confirmed stopped or removed.
func (m *Manager) teardownWithStatus(ctx context.Context, r *run, reason string, how teardownHow) (bool, error) {
	m.detachRun(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	_, replaced := m.superseded(r)
	var errs []error
	stopped := true
	if err := m.cfg.Engine.Stop(ctx, r.st.Container, m.cfg.StopGrace); err != nil {
		stopped = false
		errs = append(errs, fmt.Errorf("stopping %s: %w", r.st.Container, err))
	}
	if !replaced {
		if err := m.dropTry(ctx, r.dir); err != nil {
			errs = append(errs, err)
		}
		if err := m.removeRun(ctx, r.st.RunID); err != nil {
			errs = append(errs, fmt.Errorf("removing its containers: %w", err))
		} else {
			stopped = true
		}
	}
	if r.st.Root != "" {
		if err := m.api.revoke(ctx, r.st.Root, r.st.Container, reason); err != nil {
			var ae *APIError
			// Already revoked or expired is the outcome wanted.
			if !errors.As(err, &ae) || (ae.Status != http.StatusUnauthorized && ae.Status != http.StatusConflict) {
				errs = append(errs, fmt.Errorf("revoking its run credential: %w", err))
			}
		}
	}
	if !replaced {
		if err := m.cfg.Network.Remove(ctx, r.st.RunID); err != nil {
			errs = append(errs, fmt.Errorf("removing its network: %w", err))
		}
	}
	if replaced {
		return stopped, errors.Join(errs...)
	}
	if stopped {
		scrubLandTokens(r.dir)
	}
	if how != failedStart {
		if stopped {
			m.collectTranscripts(r)
			m.keepBotSession(r)
		}
		m.saveReceipts(r)
	}
	cleaned := len(errs) == 0
	switch {
	case how == failedStart:
		if err := os.RemoveAll(filepath.Join(r.dir, "io")); err != nil {
			errs = append(errs, fmt.Errorf("removing its io directory: %w", err))
		}
		if err := removeGiven(filepath.Join(r.dir, "work")); err != nil {
			errs = append(errs, fmt.Errorf("removing its saved copies: %w", err))
		}
		r.st.Failed = true
		if err := m.save(r); err != nil {
			errs = append(errs, fmt.Errorf("recording the failed start: %w", err))
		}
	case len(errs) > 0:
		// The record stays for the removal to run again.
	case how == removeKeepCheckout:
		_, name, _ := CloneURL(r.st.Repo)
		if err := keepOnlyCheckout(r.dir, name); err != nil {
			errs = append(errs, fmt.Errorf("removing its directory: %w", err))
		}
	default:
		// Its container is stopped and removed (no error above): a tree it left read-only goes too.
		if err := removeRunDir(r.dir); err != nil {
			errs = append(errs, fmt.Errorf("removing its directory: %w", err))
		}
	}
	if how != failedStart && cleaned && len(errs) > 0 {
		m.saveReceipts(r) // the record may have gone with part of the directory
	}
	err := errors.Join(errs...)
	if err != nil {
		m.cfg.Logf("runner: run %s: tearing down %s: %v", r.st.RunID, r.st.Container, err)
	}
	return stopped, err
}

// detachRun is detach for r alone: it leaves a newer run in r's place, but always stops what r
// itself holds (its renewal loop, agent socket and Paseo connection).
func (m *Manager) detachRun(r *run) {
	m.mu.Lock()
	r.copy.stop()
	if m.runs[r.st.RunID] == r {
		delete(m.runs, r.st.RunID)
	}
	m.mu.Unlock()
	m.stopRun(r)
}

// detach forgets the run: its renewal loop, agent socket and Paseo connection stop.
func (m *Manager) detach(runID string) {
	m.mu.Lock()
	r := m.runs[runID]
	if r != nil {
		r.copy.stop()
		delete(m.runs, runID)
	}
	m.mu.Unlock()
	if r == nil {
		return
	}
	m.stopRun(r)
}

// stopRun stops what r holds on this host: its renewal loop, agent socket and Paseo connection.
func (m *Manager) stopRun(r *run) {
	if !r.tries.stop(m.cfg.TryStop) {
		m.cfg.Logf("runner: run %s: its environment try did not stop in %s: going on without it", r.st.RunID, m.cfg.TryStop)
	}
	if r.cancel != nil {
		r.cancel()
		<-r.done
	}
	if r.sock != nil {
		_ = r.sock.Close()
	}
	if r.paseo != nil {
		_ = r.paseo.Close()
	}
}

// Paseo is the connection to the run's Paseo daemon, through the socket its container serves;
// it reconnects when the last connection ended.
func (m *Manager) Paseo(ctx context.Context, runID string) (*paseo.Client, error) {
	m.mu.Lock()
	r := m.runs[runID]
	m.mu.Unlock()
	if r == nil {
		return nil, ErrNoRun
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paseo != nil {
		select {
		case <-r.paseo.Done():
		default:
			return r.paseo, nil
		}
	}
	ioDir := filepath.Join(r.dir, "io")
	cred, err := readGuest(ioDir, PaseoCredName, maxGuestFile)
	if err != nil {
		return nil, err
	}
	c, err := paseo.Dial(ctx, paseo.Target{URL: PaseoSockURL, Socket: filepath.Join(ioDir, PaseoSockName),
		Token: strings.TrimSpace(string(cred)), ClientID: "intelligence-host-" + r.st.Container})
	if err != nil {
		return nil, err
	}
	r.paseo = c
	return c, nil
}

// Runs lists the runs this host has live containers for.
func (m *Manager) Runs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.runs))
	for id := range m.runs {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// Generation is that of the container run runID has here, false for none.
func (m *Manager) Generation(runID string) (int, bool) {
	r := m.get(runID)
	if r == nil {
		return 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.st.Generation, true
}

// startRenewal heartbeats the run's credential and renews it, and its gateway token, before they
// end, and samples its container's CPU for the stall watchdog, until the run is detached.
func (m *Manager) startRenewal(r *run) {
	r.ready.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan struct{})
	go func() {
		defer close(r.done)
		t := time.NewTicker(m.cfg.Heartbeat)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if err := m.renew(ctx, r); err != nil {
				m.cfg.Logf("runner: run %s: renewing its credentials: %v", r.st.RunID, err)
			}
			if err := m.dropIdleTry(ctx, r); err != nil {
				m.cfg.Logf("runner: run %s: %v", r.st.RunID, err)
			}
			if err := m.sampleUsage(ctx, r); err != nil {
				m.cfg.Logf("runner: run %s: sampling its CPU: %v", r.st.RunID, err)
			}
			if err := m.reportAgentSessions(ctx, r); err != nil {
				m.cfg.Logf("runner: run %s: reporting its agents' sessions: %v", r.st.RunID, err)
			}
		}
	}()
}

// renew is one pass: heartbeat, then renew what ends within RenewBefore. A renewed credential
// (same container and generation) revokes the old one and its gateway tokens, so a new gateway
// token follows it at once.
func (m *Manager) renew(ctx context.Context, r *run) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := m.api.heartbeat(ctx, r.st.Root, r.st.Container); err != nil {
		return err
	}
	now := m.now()
	if r.st.RootExpires.Sub(now) < m.cfg.RenewBefore {
		root, err := m.api.mintRoot(ctx, r.st.owner(), r.st.Container, r.st.Generation, r.st.Image)
		if err != nil {
			return err
		}
		r.setRoot(root)
		if err := m.save(r); err != nil {
			return err
		}
		return m.renewGateway(ctx, r)
	}
	if r.st.GatewayExpires.Sub(now) < m.cfg.RenewBefore {
		return m.renewGateway(ctx, r)
	}
	return nil
}

// SampleUsage samples the run's container's cgroup CPU once and reports it to the server (POST
// /api/v2/runs/{id}/container/usage), as the renewal loop does every Heartbeat. An Engine that
// cannot sample (not a UsageReader) reports nothing.
func (m *Manager) SampleUsage(ctx context.Context, runID string) error {
	r := m.get(runID)
	if r == nil {
		return fmt.Errorf("no run container for run %s on this host", runID)
	}
	return m.sampleUsage(ctx, r)
}

func (m *Manager) sampleUsage(ctx context.Context, r *run) error {
	ur, ok := m.cfg.Engine.(UsageReader)
	if !ok || r.st.BotID != "" { // a bot turn has no run liveness to feed
		return nil
	}
	r.mu.Lock()
	runID, container, gen := r.st.RunID, r.st.Container, r.st.Generation
	r.mu.Unlock()
	u, err := ur.Usage(ctx, container)
	if err != nil {
		return err
	}
	s, _ := ReadStatus(filepath.Join(r.dir, "io")) // an unreadable one says nothing
	return m.api.usage(ctx, runID, usageReport{ContainerID: container, Generation: gen, Running: u.Running, CPUUsageUsec: u.CPUUsageUsec,
		DaemonRestarts: s.DaemonRestarts, DaemonGone: s.DaemonGone})
}

// ReportAgentSessions reads which provider session each agent of the run's Paseo daemon holds
// (archived agents included) and reports them to the server (POST
// /api/v2/runs/{id}/container/agent-sessions), as the renewal loop does every Heartbeat and each
// checkpoint and removal do. An agent with no session yet is left out; a report the server
// already took is not sent again. The daemon is in the container: this is the guest's account of
// its agents, which the server keeps as such (README, Agent API gateway, Which agent made a call).
func (m *Manager) ReportAgentSessions(ctx context.Context, runID string) error {
	r := m.get(runID)
	if r == nil {
		return fmt.Errorf("no run container for run %s on this host", runID)
	}
	return m.reportAgentSessions(ctx, r)
}

func (m *Manager) sessionSyncTimeout() time.Duration {
	if m.cfg.SessionSyncTimeout > 0 {
		return m.cfg.SessionSyncTimeout
	}
	return defaultSessionSyncTimeout
}

func (m *Manager) reportAgentSessions(ctx context.Context, r *run) error {
	r.mu.Lock()
	runID, hasPaseo := r.st.RunID, r.st.Paseo
	bot := r.st.BotID != ""
	r.mu.Unlock()
	if !hasPaseo || bot { // a bot turn's agents are its turn's; the server keeps no run sessions for it
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c, err := m.Paseo(ctx, runID)
	if err != nil {
		return err
	}
	list, err := c.AgentsWithArchived(ctx)
	if err != nil {
		return err
	}
	if _, ok := validatePaseoRoster(list); !ok {
		return errors.New("agent roster is invalid or over limit")
	}
	return m.syncAgentSessions(ctx, r, list)
}

func (m *Manager) syncAgentSessionsPreTransition(ctx context.Context, r *run, list []paseo.Agent) {
	r.mu.Lock()
	runID, hasPaseo := r.st.RunID, r.st.Paseo
	bot := r.st.BotID != ""
	r.mu.Unlock()
	if !hasPaseo || bot || m.api.server == "" {
		return
	}
	syncCtx, cancel := context.WithTimeout(ctx, m.sessionSyncTimeout())
	defer cancel()
	if err := m.syncAgentSessions(syncCtx, r, list); err != nil {
		if m.cfg.Logf != nil {
			m.cfg.Logf("runner: run %s: pre-transition session metadata sync failed", runID)
		}
	}
}

func (m *Manager) syncAgentSessions(ctx context.Context, r *run, list []paseo.Agent) error {
	r.mu.Lock()
	runID, container, gen, sent := r.st.RunID, r.st.Container, r.st.Generation, r.sessionsSent
	r.mu.Unlock()
	rep := agentSessionsReport{ContainerID: container, Generation: gen, Agents: []agentSession{}}
	for _, a := range list {
		if s := a.NativeSessionID(); s != "" && a.ID != "" {
			rep.Agents = append(rep.Agents, agentSession{ID: a.ID, Parent: a.ParentAgentID(), Provider: a.Provider, SessionID: s})
		}
	}
	if len(rep.Agents) == 0 {
		return nil
	}
	key := rep.key()
	if key == sent {
		return nil
	}
	if err := m.api.agentSessions(ctx, runID, rep); err != nil {
		return err
	}
	r.mu.Lock()
	r.sessionsSent = key
	r.mu.Unlock()
	return nil
}

// Resume picks up the run containers a restarted host client left running: their agent sockets,
// renewal and Paseo connections. A run whose container is gone is left for the server to remove.
func (m *Manager) Resume(ctx context.Context) error {
	pruneRemoveReceipts(m.removeReceiptsDir(), m.now().UTC(), m.removeReceiptTTL(), maxRemoveReceipts, "")
	pruneRecoveredDirs(m.recoveredRootDir(), m.now().UTC(), m.recoveredTTL(), maxRecoveredDirs, "")
	m.sweepBotSessions()
	m.pruneServiceImages(ctx)
	m.resumeSetupBuild(ctx)
	m.watchShells()
	if m.saved != nil {
		m.background(m.saved.sweep)
		if !m.cfg.SavedSetups {
			m.background(m.dropSetups)
		}
	} else if err := newSavedCopies(m.cfg.StateDir, m.now, m.cfg.Logf).clear(ctx); err != nil {
		m.cfg.Logf("runner: throwing away the saved copies: %v", err)
	}
	entries, err := os.ReadDir(m.cfg.StateDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if id, ok := strings.CutPrefix(e.Name(), standbyPrefix); ok && runIDRE.MatchString(id) {
			if err := m.discardStandby(ctx, id); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if e.Name() == removeReceiptsDirName || e.Name() == recoveredDirName || e.Name() == savedCopiesDirName || e.Name() == setupBuildDirName || e.Name() == botSessionsDirName {
			continue
		}
		if id := leftBotGate(filepath.Join(m.cfg.StateDir, e.Name())); id != "" { // the last host client died with it
			if err := m.dropBotGate(ctx, &run{dir: filepath.Join(m.cfg.StateDir, e.Name()), st: state{RunID: id}}); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		// A try the last host client was running is over: nothing waits for it any more.
		leftTry := readTryRecord(filepath.Join(m.cfg.StateDir, e.Name())).ID
		if err := m.dropTry(ctx, filepath.Join(m.cfg.StateDir, e.Name())); err != nil {
			errs = append(errs, err)
			leftTry = ""
		}
		b, err := os.ReadFile(filepath.Join(m.cfg.StateDir, e.Name(), "run.json"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && e.IsDir() {
				if err := m.reapUnrecorded(ctx, filepath.Join(m.cfg.StateDir, e.Name())); err != nil {
					errs = append(errs, err)
				}
			}
			continue
		}
		var st state
		if json.Unmarshal(b, &st) != nil || !runIDRE.MatchString(st.RunID) {
			continue
		}
		r, err := m.load(st.RunID)
		if err != nil {
			continue
		}
		if leftTry != "" {
			if err := m.api.finishTry(ctx, r, leftTry, TryResult{Result: TryInterrupted, Error: "the host client restarted"}); err != nil {
				m.cfg.Logf("runner: run %s: recording the end of its environment try: %v", r.st.RunID, err)
			}
		}
		if ok, err := m.cfg.Engine.Running(ctx, r.st.Container); err != nil || !ok {
			if err == nil {
				m.pruneRunAttempts(ctx, r, false)
			}
			continue
		}
		m.pruneRunAttempts(ctx, r, true)
		reconcile := false
		if r.st.Repo != "" && r.st.BotID == "" {
			if err := m.loadEnvironment(ctx, r, r.currentRoot(), true); err != nil {
				// A lost host can return with a revoked run still awaiting cleanup.
				// Leave its state on disk for removal without reconnecting the agent.
				if adoptionRefused(err) {
					if strings.HasPrefix(err.Error(), NoServiceRoom) {
						errs = append(errs, err)
					}
					continue
				}
				m.cfg.Logf("runner: run %s: retrying limits after adoption: %v", r.st.RunID, err)
				reconcile = true
			}
		}
		if r.repairs() {
			m.resumeChecks(ctx, r)
		}
		if err := m.serveAgentSock(r); err != nil {
			errs = append(errs, err)
			continue
		}
		m.mu.Lock()
		m.runs[r.st.RunID] = r
		m.mu.Unlock()
		if r.st.Paseo {
			if _, err := m.Paseo(ctx, r.st.RunID); err != nil {
				m.cfg.Logf("runner: run %s: reconnecting to its Paseo daemon: %v", r.st.RunID, err)
			}
		}
		m.startRenewal(r)
		if reconcile {
			m.background(func(ctx context.Context) { m.retryAdoptedLimits(ctx, r) })
		}
	}
	return errors.Join(errs...)
}

func adoptionRefused(err error) bool {
	var ae *APIError
	return strings.HasPrefix(err.Error(), NoServiceRoom) || adoptionAuthRefused(err) ||
		errors.As(err, &ae) && ae.Status == http.StatusConflict
}

func adoptionAuthRefused(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && (ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden)
}

// Retry independently of renewal. The start lock keeps an old reconciliation
// from updating a replacement container with the same name on a Create replay.
func (m *Manager) retryAdoptedLimits(ctx context.Context, r *run) {
	for delay := time.Second; ; delay = min(2*delay, time.Minute) {
		select {
		case <-ctx.Done():
			return
		case <-r.done:
			return
		case <-time.After(delay):
		}
		unlock := m.lockRun(r.st.RunID)
		m.mu.Lock()
		current := m.runs[r.st.RunID] == r && !r.removed.Load()
		m.mu.Unlock()
		if !current {
			unlock()
			return
		}
		lookup, cancel := context.WithTimeout(ctx, 10*time.Second)
		usedRoot := r.currentRoot()
		err := m.loadEnvironment(lookup, r, usedRoot, true)
		cancel()
		if err != nil && adoptionRefused(err) {
			// The server revokes the old root before renew receives its replacement.
			// Wait for renew to publish it, or stop renewal before releasing r.mu.
			// detach waits for the renewal loop, so it must run outside r.mu.
			r.mu.Lock()
			superseded := adoptionAuthRefused(err) && usedRoot != r.currentRoot()
			if !superseded {
				r.cancel()
			}
			r.mu.Unlock()
			if superseded {
				unlock()
				continue
			}
			m.detach(r.st.RunID)
			unlock()
			return
		}
		unlock()
		if err == nil {
			return
		}
		m.cfg.Logf("runner: run %s: retrying booked limits: %v", r.st.RunID, err)
	}
}

// Close detaches every run (their containers keep running; Resume picks them up again).
func (m *Manager) Close() {
	for _, id := range m.Runs() {
		m.detach(id)
	}
	m.mu.Lock()
	m.bgCancel()
	m.mu.Unlock()
	m.bgDone.Wait()
	m.sweeping.Wait()
	m.setupDone.Wait()
}

// collectTranscripts copies the agents' sessions for r's removal and brings its receipts
// (state.Transcripts) up to date. The caller holds r.mu.
func (m *Manager) collectTranscripts(r *run) {
	copied := m.copyTranscripts(r.st.RunID, r.dir, true)
	r.st.Transcripts = mergeTranscripts(m.cfg.TranscriptDir, r.st.Transcripts, copied)
}

// saveReceipts records r with its removal's receipts, for the removal run again if this one does
// not finish. A failure is logged: the removal goes on.
func (m *Manager) saveReceipts(r *run) {
	if err := m.save(r); err != nil {
		m.cfg.Logf("runner: run %s: recording its removal's transcripts: %v", r.st.RunID, err)
	}
}

// copyTranscripts copies the agents' session files out of the run's container home (in its work
// directory, dir/work/home) to the host's transcript directory, and returns what it copied. A
// removal's copy keeps the host's earlier copy of a session whose file is now shorter. A failure is
// logged, never fatal: the move or removal goes on.
func (m *Manager) copyTranscripts(runID, dir string, removal bool) []TranscriptFile {
	if m.cfg.TranscriptDir == "" {
		return nil
	}
	lim := defaultTranscriptLimits
	lim.keepLonger = removal
	files, err := copyTranscriptsWith(filepath.Join(dir, "work", "home"), m.cfg.TranscriptDir, runID, lim)
	if err != nil {
		m.cfg.Logf("runner: run %s: copying its agents' transcripts: %v", runID, err)
	}
	return files
}

// imageNoProxy is the runtime image's own NO_PROXY (Dockerfile.runner): loopback, for the CLIs'
// local traffic.
const imageNoProxy = "localhost,127.0.0.1,::1"

// gatewayNoProxy is a run container's NO_PROXY: the image's, plus the gateway's host, so the CLIs
// send their base-URL requests to the gateway's provider routes directly rather than through its
// CONNECT port, which refuses the gateway's own (tailnet) address. "" for a URL with no host.
func gatewayNoProxy(gatewayURL string) string {
	u, err := url.Parse(gatewayURL)
	if gatewayURL == "" || err != nil || u.Hostname() == "" {
		return ""
	}
	return imageNoProxy + "," + u.Hostname()
}

// RunWorkDir is the host directory mounted at WorkDir in the run's container. Its agents can change anything
// in it, links included, so the host opens what is in it only through an os.Root of it.
func (m *Manager) RunWorkDir(runID string) (string, error) {
	r := m.get(runID)
	if r == nil {
		return "", ErrNoRun
	}
	return filepath.Join(r.dir, "work"), nil
}

// BotDir is the host directory mounted at BotWorkDir in a container bot's turn's container:
// where the host writes the bot's files before the turn and reads them back after.
func (m *Manager) BotDir(turnID string) (string, error) {
	r := m.get(turnID)
	if r == nil || r.st.BotID == "" {
		return "", ErrNoRun
	}
	return filepath.Join(r.dir, "work", "bot"), nil
}

// BotTurnFinish is the payload a container host's watcher posts to POST /api/bot-turns/{id}/finish
// when the container agent settles or stops.
type BotTurnFinish struct {
	// Answer is the last text the agent wrote.
	Answer string `json:"answer,omitempty"`
	// ReplyIDs are the ids of bot replies its tool calls show, in order; the first RepliesBefore of them
	// come before Answer. A host whose client is older sends neither.
	ReplyIDs      []int64 `json:"replyIds,omitempty"`
	RepliesBefore int     `json:"repliesBefore,omitempty"`
	// Earlier are the last texts of the agent's own turns before the one Answer is from, newest first, for as
	// long as it began each turn after them by itself. A host whose client is older sends none.
	Earlier []EarlierAnswer `json:"earlier,omitempty"`
	Error   string          `json:"error,omitempty"`
	// Session is what the lane's next turn may go on with, for a turn whose start asked (hostclient.BotContainerSession).
	Session *BotTurnSession `json:"session,omitempty"`
	// Steered are the send_message commands whose text the agent got during the turn, before the host saw it
	// settle: their results come apart, and may come later. A host whose client is older gets none sent.
	Steered []string `json:"steered,omitempty"`
}

// BotTurnSession is what the lane's next turn may go on with, and what went wrong with the one this turn was to.
type BotTurnSession struct {
	ID string `json:"id,omitempty"` // the provider's own; empty when the turn failed or the host does not know it
	// The tokens in its context, and the most its model takes: 0 when the provider did not say.
	ContextTokens int64 `json:"contextTokens,omitempty"`
	ContextWindow int64 `json:"contextWindow,omitempty"`
	// ResumeFailed is why the session the turn began to go on with could not, and AgentID the new agent that then did the
	// whole turn.
	ResumeFailed string `json:"resumeFailed,omitempty"`
	AgentID      string `json:"agentId,omitempty"`
}

// EarlierAnswer is the last text of one of the agent's own turns; the first RepliesBefore of the ReplyIDs come before it.
type EarlierAnswer struct {
	Answer        string `json:"answer"`
	RepliesBefore int    `json:"repliesBefore,omitempty"`
}

// FinishBotTurn tells the server a container bot's turn's agent finished with finish (its last
// message and where its replies stand, or Error), with the turn's run credential. A server older than Steered, Session,
// Earlier, or ReplyIDs and RepliesBefore, refuses them with a 400, so finish is then sent once more without
// Steered, once more without Session too, once more without Earlier too, and once more without all of them.
func (m *Manager) FinishBotTurn(ctx context.Context, turnID string, finish BotTurnFinish) error {
	r := m.get(turnID)
	if r == nil || r.st.BotID == "" {
		return ErrNoRun
	}
	post := func() error {
		return m.api.postBotTurn(ctx, turnID, checkpointAuth{Root: r.currentRoot()}, r.st.Container, "finish", finish, nil)
	}
	refused := func(err error) bool {
		var ae *APIError
		return errors.As(err, &ae) && ae.Status == http.StatusBadRequest
	}
	err := post()
	if refused(err) && len(finish.Steered) > 0 {
		m.cfg.Logf("runner: bot turn %s: finishing it again without its follow-ups: %v", turnID, err)
		finish.Steered = nil
		err = post()
	}
	if refused(err) && finish.Session != nil {
		m.cfg.Logf("runner: bot turn %s: finishing it again without its session: %v", turnID, err)
		finish.Session = nil
		err = post()
	}
	if refused(err) && len(finish.Earlier) > 0 {
		m.cfg.Logf("runner: bot turn %s: finishing it again without its earlier answers: %v", turnID, err)
		finish.Earlier = nil
		err = post()
	}
	if !refused(err) || len(finish.ReplyIDs) == 0 && finish.RepliesBefore == 0 {
		return err
	}
	m.cfg.Logf("runner: bot turn %s: finishing it again without its reply ids: %v", turnID, err)
	finish.ReplyIDs, finish.RepliesBefore = nil, 0
	return post()
}
