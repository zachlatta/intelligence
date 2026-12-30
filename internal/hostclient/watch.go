package hostclient

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/paseo"
)

// Watcher keeps one connection to the host's Paseo daemon and its workspaces and agents current:
// it reads them once per connection, then applies the updates the daemon pushes. When the
// connection ends it reports why and dials again.
type Watcher struct {
	Train *TrainEndpoint
	// QueuePlanner plans merge queues' trains (queueplan.go); nil: this host plans none.
	QueuePlanner *QueuePlanner
	// FixedActions makes a workflow run's one retry or skill edit (fixed_action.go); nil: this host makes none.
	FixedActions *FixedActions
	// BotGuard is the intelligence binary that a bot turn's agent asks before each shell command (bot_guard.go); "": none.
	BotGuard    string
	Dial        func(ctx context.Context) (*paseo.Client, error)
	RetryEvery  time.Duration // between dial attempts; default 5s
	ConnectWait time.Duration // max wait for Paseo to connect before failing a command; default 60s when Run is active
	TurnPoll    time.Duration // between checks for a turn to end before archiving or parking; default 1s
	StopQuiet   time.Duration // how long stop_run_agents looks on after its last interrupt; default 30s
	StopLimit   time.Duration // the longest it looks in all; default 2m
	Now         func() time.Time
	// Tags, when set, gives a workspace's tags (tags.go). It is asked once per workspace, and again
	// only after it fails.
	Tags func(workspaceID string) ([]string, error)
	// Credentials, when set, is the host's RAM directory of broker-leased logins: create_agent
	// starts an agent on its login's own directory there (LoginEnv).
	Credentials *devboxsecrets.Dir
	// AgentEnv, when set, is added to every agent create_agent starts (LoginEnv's pointers win): on
	// a devbox, AgentProxyEnv, so its agents reach their providers through the US proxy.
	AgentEnv map[string]string
	// GatewayRelayAddr, when set in gateway mode, is the loopback relay address (host:port) so
	// Paseo bot turns point at /bot/<botID>/anthropic and get turn-attributed gateway tokens.
	GatewayRelayAddr string
	// BotGateway, when set in gateway mode, tracks each Paseo bot's active turn for the relay.
	BotGateway *BotGatewayTokens
	// BotPDW, when set in gateway mode, gives a Paseo bot's PDW calls the bot's own identity.
	BotPDW *BotPDW
	// RunContainers, when set (HOST_RUNNER=on), runs the V2 run_container_* commands on this
	// host. Nil: the host refuses them.
	RunContainers RunContainers
	// BotContainerPoll is how often the host looks at a container bot turn's agent (0: 1s).
	BotContainerPoll time.Duration
	// RunTranscriptPoll is how often the host looks for what is new in its run containers' transcripts (0: 2s).
	RunTranscriptPoll time.Duration
	// DiagnoseProvider, when set, runs a provider diagnostic when a provider is in error state;
	// nil runs `paseo provider diagnostic <provider>`.
	DiagnoseProvider func(ctx context.Context, provider string) error
	// HeaderWipe, set only on a devbox (HOST_DEVBOX_WIPE=on), runs devbox_header_wipe: it destroys
	// the LUKS header under / (LiveHeaderWipe). Nil: the host refuses the command.
	HeaderWipe func(ctx context.Context) error
	// SessionUploader, set only on a devbox, runs devbox_upload_sessions (sessionupload.go).
	SessionUploader *SessionUploader
	// DevboxOps, set only on a devbox (HOST_DEVBOX_WIPE=on), enables devbox_sync_ssh,
	// devbox_ensure_repo, and devbox_check_readiness. Nil: the host refuses those commands.
	DevboxOps *DevboxOps
	// Visibility, when set, says whether a git origin is public or private ("" for unknown; for
	// example GitHubVisibility). Reported projects carry it, so the server knows the account's
	// private repositories, and a public repository's workflow worktrees get HostHooks.
	Visibility func(ctx context.Context, origin string) string
	// HostHooks, when set, are the commit hooks a public repository's workflow worktrees get.
	HostHooks *HostHooks
	// Handovers takes runs' branches to and from the server (handover.go); Client sets it. Nil: the
	// host refuses to save or start one.
	Handovers *HandoverLink
	// HandoverLimit is the largest bundle the host sends; default MaxHandoverBytes.
	HandoverLimit int64
	// BotsDir is where each bot's own directory is (bots.go); "" is
	// ~/.local/share/intelligence/bots.
	BotsDir string
	// FreshAgentsFile keeps, for the next host client, which Antigravity agents hold the login as it is
	// leased now (freshagents.go); "" keeps none.
	FreshAgentsFile string
	// BotStartMarks keeps which bot turns' starts may have reached an agent (bot_start_marks.go); nil: none,
	// and a start that was delivered more than once is then in doubt.
	BotStartMarks  *BotStartMarks
	botGateTimeout time.Duration                    // a gate command's limit; default 30s (tests shorten it)
	slowBotStart   time.Duration                    // a bot turn's start past this is logged; default 5s (tests shorten it)
	botTranscripts sync.Map                         // turn ID -> *botTranscript until the last upload or collection
	botLive        sync.Map                         // turn ID -> *liveBotTurn while a container turn is watched
	runTranscripts sync.Map                         // runner.RunContainerRef -> *runTranscript
	botDirLocks    sync.Map                         // bot folder -> *sync.Mutex (lockBotDir)
	logf           func(format string, args ...any) // default log.Printf

	visOnce    sync.Once
	visibility *visibilityCache

	mu          sync.Mutex
	running     bool
	diagRanAt   map[string]time.Time
	client      *paseo.Client
	err         string
	info        paseo.ServerInfo
	status      paseo.DaemonStatus
	statusAt    time.Time
	statusErr   string
	catalog     map[string]paseo.ProviderEntry // each provider's last ready entry, kept across connections
	projects    []Project
	workspaces  map[string]paseo.Workspace
	agents      map[string]paseo.Agent
	tags        map[string][]string // each workspace's, kept across connections: they do not change
	changed     chan struct{}
	fastChanged chan struct{}
	once        sync.Once

	// queued messages (queue.go): each agent's, in order; when a queued one was last sent, until
	// word of its turn arrives; and a channel closed (and replaced) on every change to look again
	queues   map[string][]queuedMessage
	messaged map[string]time.Time    // when each agent's newest message was created (stoprun.go)
	sends    map[string]*messageSend // the last message handed to the daemon for each agent (stoprun.go)
	settling map[string]time.Time
	wake     chan struct{}

	// Antigravity lease rotations: whether the count is seeded from disk, the count, and the count
	// each agent was last started or reloaded at (an agent behind it holds an old token)
	agySeeded   bool
	agyLeaseGen uint64
	agyAgentGen map[string]uint64
	agyDir      string     // where the leased login files are
	agyLease    string     // a checksum of them at that count, "" with none (freshagents.go)
	agySaving   sync.Mutex // one write of FreshAgentsFile at a time, the newest state last

	turnEnds map[string]time.Time // when each agent's last turn was seen to end (setAgentLocked)

	// early reloads of stale Antigravity bot agents (earlyreload.go): the agents waiting for one,
	// the one under way, the bot turn starts under way for each agent, and the early reload
	// such a start met
	earlyQueue     []string
	earlyWake      chan struct{}
	early          map[string]*earlyReload
	botStarts      map[string]int
	earlyMet       map[string]metEarlyReload
	earlyGrace     time.Duration // default EarlyReloadGrace (tests shorten it)
	earlyConnected time.Time     // a newly discovered idle agent may have just finished a turn

	agentLocks map[string]*agentLockEntry // lockAgent's, one per agent in use

	// pushed timelines: the daemon streams the timelines of live agents (LiveLabel) on this
	// connection's subscription (subID, for the agents subSet names), and each push goes to
	// streamEvents; a full channel drops it and signals streamDropped so the reader rereads.
	streamEvents  chan paseo.TimelineStreamEvent
	streamDropped chan struct{}
	subID         string
	subSet        string
}

func (w *Watcher) init() {
	w.once.Do(func() {
		w.changed = make(chan struct{}, 1)
		w.fastChanged = make(chan struct{}, 1)
		w.earlyWake = make(chan struct{}, 1)
		w.streamEvents = make(chan paseo.TimelineStreamEvent, 1024)
		w.streamDropped = make(chan struct{}, 1)
		if w.RetryEvery == 0 {
			w.RetryEvery = 5 * time.Second
		}
		if w.Now == nil {
			w.Now = time.Now
		}
	})
}

// TimelineStreamEvents delivers decoded agent_stream timeline events from the daemon.
func (w *Watcher) TimelineStreamEvents() <-chan paseo.TimelineStreamEvent {
	w.init()
	return w.streamEvents
}

// TimelineStreamDropped signals that one or more timeline stream events were dropped due to backpressure.
func (w *Watcher) TimelineStreamDropped() <-chan struct{} {
	w.init()
	return w.streamDropped
}

// liveSet is the ids of the agents labelled LiveLabel, sorted and joined: whose timelines the
// daemon should push.
func (w *Watcher) liveSetLocked() []string {
	var ids []string
	for id, a := range w.agents {
		if a.Labels[LiveLabel] != "" && loaded[a.Status] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// subscribe keeps c's timeline subscription on the live agents: a new one when they change, then
// the old one released. A failure is tried again on the next change of the agents.
func (w *Watcher) subscribe(ctx context.Context, c *paseo.Client) {
	w.mu.Lock()
	ids := w.liveSetLocked()
	set, old := strings.Join(ids, ","), w.subID
	if set == w.subSet {
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	id := ""
	if len(ids) > 0 {
		var err error
		if id, err = c.SubscribeTimelines(rctx, ids); err != nil {
			return
		}
	}
	if old != "" {
		_ = c.ReleaseSubscription(rctx, old)
	}
	w.mu.Lock()
	w.subID, w.subSet = id, set
	w.mu.Unlock()
}

// Changed receives after the snapshot changes (coalesced: one pending signal at most).
func (w *Watcher) Changed() <-chan struct{} {
	w.init()
	return w.changed
}

// FastChanged receives immediately when a LiveFast agent changes status (e.g. idle <-> running),
// so the host can flush the report without waiting for the normal Settle window.
func (w *Watcher) FastChanged() <-chan struct{} {
	w.init()
	return w.fastChanged
}

func (w *Watcher) signal() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

func (w *Watcher) signalFast() {
	select {
	case w.fastChanged <- struct{}{}:
	default:
	}
}

// Run connects and follows the daemon until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	w.init()
	w.mu.Lock()
	w.running = true
	w.mu.Unlock()
	var early sync.WaitGroup
	early.Go(func() { w.runEarlyReloads(ctx) })
	defer early.Wait()
	defer func() {
		w.mu.Lock()
		w.running = false
		w.wakeLocked()
		w.mu.Unlock()
	}()
	for ctx.Err() == nil {
		err := w.session(ctx)
		w.mu.Lock()
		w.client, w.workspaces, w.agents = nil, nil, nil
		w.subID, w.subSet = "", "" // a subscription ends with its connection
		if ctx.Err() == nil {
			w.err = err.Error()
		}
		w.wakeLocked()
		w.mu.Unlock()
		w.signal()
		select {
		case <-ctx.Done():
		case <-time.After(w.RetryEvery):
		}
	}
}

// session is one connection: read everything, then apply updates until it ends. It returns why.
func (w *Watcher) session(ctx context.Context) error {
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	c, err := w.Dial(dialCtx)
	cancel()
	if err != nil {
		return err
	}
	defer c.Close()
	readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// workspaces and agents first: they subscribe, so no update between the reads is lost
	workspaces, err := c.Workspaces(readCtx)
	if err != nil {
		return err
	}
	agents, err := c.Agents(readCtx)
	if err != nil {
		return err
	}
	// status too, so the first snapshot of this connection is whole
	status, statusErr := c.DaemonStatus(readCtx)
	catalog, _ := c.ProviderCatalog(readCtx)     // a failure keeps the last; the next status read tries again
	projects, projectsErr := c.Projects(readCtx) // a failure keeps the last, like the catalog
	var enrichedProjects []Project
	if projectsErr == nil {
		enrichedProjects = w.enrichProjects(readCtx, projects)
	}
	ids := make([]string, len(workspaces))
	for i, x := range workspaces {
		ids[i] = x.ID
	}
	w.tag(ids)
	w.mu.Lock()
	if statusErr != nil {
		w.statusErr = statusErr.Error()
	} else {
		w.status, w.statusAt, w.statusErr = status, w.Now(), ""
	}
	w.mergeCatalogLocked(catalog)
	if projectsErr == nil {
		w.projects = enrichedProjects
	}
	w.client, w.err, w.info = c, "", c.Info()
	w.workspaces = make(map[string]paseo.Workspace, len(workspaces))
	for _, x := range workspaces {
		w.workspaces[x.ID] = x
	}
	w.agents = make(map[string]paseo.Agent, len(agents))
	for _, a := range agents {
		w.agents[a.ID] = a
	}
	// A rotation while disconnected has no agents to queue. Rebuild that queue
	// from the complete snapshot, including after a host client update.
	if w.agyLeaseGen != 0 {
		w.earlyConnected = w.now()
		w.queueEarlyReloadsLocked()
	}
	w.wakeLocked()
	w.mu.Unlock()
	cancel()
	w.signal()
	// The subscription follows the agents on its own goroutine: its round trip waits on the daemon,
	// and the updates the daemon pushes meanwhile must still be read, or the connection is dropped
	// as a reader that stopped taking them (paseo's updateStall).
	subCtx, stopSub := context.WithCancel(ctx)
	resubscribe := make(chan struct{}, 1)
	subDone := make(chan struct{})
	go func() {
		defer close(subDone)
		for {
			w.subscribe(subCtx, c)
			select {
			case <-subCtx.Done():
				return
			case <-resubscribe:
			}
		}
	}()
	defer func() { stopSub(); <-subDone }()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.Done():
			return c.Err()
		case e := <-c.Events():
			w.apply(e)
			if e.Agent != nil || e.AgentRemoved != "" {
				select {
				case resubscribe <- struct{}{}:
				default: // one is pending already; it reads the agents when it runs
				}
			}
		case ev := <-c.TimelineStreamEvents():
			select {
			case w.streamEvents <- ev:
			default:
				select {
				case w.streamDropped <- struct{}{}:
				default:
				}
			}
		case <-c.TimelineStreamDropped():
			select {
			case w.streamDropped <- struct{}{}:
			default:
			}
		}
	}
}

func (w *Watcher) apply(e paseo.Event) {
	if e.Workspace != nil {
		w.tag([]string{e.Workspace.ID})
	}
	fast := false
	w.mu.Lock()
	switch {
	case e.Agent != nil:
		old, had := w.agents[e.Agent.ID]
		if e.Agent.Labels[LiveLabel] == LiveFast && (!had || old.Status != e.Agent.Status) {
			fast = true
		}
		w.setAgentLocked(*e.Agent)
		delete(w.settling, e.Agent.ID) // word of the turn a queued message started
	case e.AgentRemoved != "":
		if old, had := w.agents[e.AgentRemoved]; had && old.Labels[LiveLabel] == LiveFast {
			fast = true
		}
		delete(w.agents, e.AgentRemoved)
		delete(w.agyAgentGen, e.AgentRemoved)
		delete(w.turnEnds, e.AgentRemoved)
	case e.Workspace != nil:
		w.workspaces[e.Workspace.ID] = *e.Workspace
	case e.WorkspaceRemoved != "":
		delete(w.workspaces, e.WorkspaceRemoved)
		delete(w.tags, e.WorkspaceRemoved)
	}
	w.wakeLocked()
	w.mu.Unlock()
	if fast {
		w.signalFast()
	}
	w.signal()
}

// RefreshStatus re-reads the daemon's status and providers. A failed read keeps the last one.
// It signals Changed only when what it read differs from before (a status that failed, or came
// back, counts).
func (w *Watcher) RefreshStatus(ctx context.Context) {
	w.init()
	w.mu.Lock()
	c := w.client
	w.mu.Unlock()
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	s, err := c.DaemonStatus(ctx)
	catalog, _ := c.ProviderCatalog(ctx) // a failure keeps the last
	projects, projectsErr := c.Projects(ctx)
	var enrichedProjects []Project
	if projectsErr == nil {
		enrichedProjects = w.enrichProjects(ctx, projects)
	}
	w.mu.Lock()
	before, beforeErr := w.status, w.statusErr
	if err != nil {
		w.statusErr = err.Error()
	} else {
		w.status, w.statusAt, w.statusErr = s, w.Now(), ""
	}
	catalogChanged := w.mergeCatalogLocked(catalog)
	projectsChanged := projectsErr == nil && !reflect.DeepEqual(w.projects, enrichedProjects)
	if projectsErr == nil {
		w.projects = enrichedProjects
	}
	changed := projectsChanged || catalogChanged || w.statusErr != beforeErr || !sameStatus(w.status, before)
	w.mu.Unlock()
	if changed {
		w.signal()
	}
}

// RefreshProviderCatalog asks the local Paseo daemon to re-probe providers (for example after
// fresh broker credentials arrive) and refreshes the watcher's cached status.
func (w *Watcher) RefreshProviderCatalog(ctx context.Context, providers []string) {
	w.init()
	w.mu.Lock()
	c := w.client
	w.mu.Unlock()
	if c == nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_ = c.RefreshProviderCatalog(rctx, providers)
	w.RefreshStatus(rctx)
}

// mergeCatalogLocked takes each ready provider's entry from entries and drops a provider the
// daemon says it cannot run; one still loading or failing keeps its last. It says whether the
// catalog changed. Called with w.mu held.
func (w *Watcher) mergeCatalogLocked(entries []paseo.ProviderEntry) bool {
	if w.catalog == nil {
		w.catalog = map[string]paseo.ProviderEntry{}
	}
	changed := false
	for _, e := range entries {
		old, had := w.catalog[e.Provider]
		switch {
		case e.Status == "ready" && (e.Enabled == nil || *e.Enabled):
			e.Enabled, e.Error = nil, ""
			if !had || !reflect.DeepEqual(old, e) {
				w.catalog[e.Provider], changed = e, true
			}
		case e.Status == "unavailable" || (e.Enabled != nil && !*e.Enabled):
			if had {
				delete(w.catalog, e.Provider)
				changed = true
			}
		}
	}
	return changed
}

func sameStatus(a, b paseo.DaemonStatus) bool {
	return a.Version == b.Version && a.Listen == b.Listen && a.PID == b.PID && a.ServerID == b.ServerID &&
		a.StartedAt.Equal(b.StartedAt) && slices.Equal(a.Providers, b.Providers)
}

// Snapshot is the daemon as the watcher knows it now. Workspaces are in name order and agents
// in creation order.
func (w *Watcher) Snapshot() PaseoStatus {
	w.init()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.client == nil {
		return PaseoStatus{Error: cmp.Or(w.err, "connecting to the Paseo daemon")}
	}
	s := PaseoStatus{Connected: true, StatusError: w.statusErr, Version: cmp.Or(w.status.Version, w.info.Version),
		Hostname: w.info.Hostname, Listen: w.status.Listen, PID: w.status.PID, StartedAt: w.status.StartedAt, ProvidersAt: w.statusAt,
		Workspaces: []Workspace{}, Agents: []Agent{}}
	for _, p := range w.status.Providers {
		pr := withCatalog(Provider{Name: p.Provider, Available: p.Available, Error: p.Error}, w.catalog[p.Provider])
		pr.Models = withFlatModels(pr.Name, withBaseModels(pr.Name, pr.Models))
		s.Providers = append(s.Providers, pr)
	}
	s.Projects = append(s.Projects, w.projects...)
	for _, x := range w.workspaces {
		s.Workspaces = append(s.Workspaces, Workspace{ID: x.ID, Name: cmp.Or(x.Title, x.Name), Kind: x.Kind, Status: x.Status,
			Directory: x.Directory, Project: x.Project, ProjectRoot: x.ProjectRoot, Branch: x.Branch(), Dirty: x.Dirty(), Additions: x.Additions(),
			Deletions: x.Deletions(), CreatedAt: x.CreatedAt, ActivityAt: x.ActivityAt, LastUserMessageAt: x.LastUserMessageAt,
			Tags: w.tags[x.ID]})
	}
	slices.SortFunc(s.Workspaces, func(a, b Workspace) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
	for _, a := range w.agents {
		model, thinking := flatAgentModel(w.catalog, a.Provider, a.ModelName(), a.Thinking())
		s.Agents = append(s.Agents, Agent{ID: a.ID, WorkspaceID: a.WorkspaceID, ParentID: a.ParentAgentID(), Title: a.Title,
			Provider: a.Provider, Model: model, Thinking: thinking, Status: a.Status, WaitingOn: a.WaitCount(), Cwd: a.Cwd,
			RequiresAttention: a.RequiresAttention, AttentionReason: a.AttentionReason, CreatedAt: a.CreatedAt,
			UpdatedAt: a.UpdatedAt, LastUserMessageAt: a.LastUserMessageAt, Live: a.Labels[LiveLabel],
			ContextTokens: int64(max(a.LastUsage.ContextTokens, 0)), ContextWindow: int64(max(a.LastUsage.ContextWindow, 0))})
	}
	slices.SortFunc(s.Agents, func(a, b Agent) int { return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID)) })
	return s
}

// waitClient returns the connected Paseo client, waiting while Watcher.Run is reconnecting
// instead of immediately failing commands during a transient daemon restart.
func (w *Watcher) waitClient(ctx context.Context, cmd Command) *paseo.Client {
	w.init()
	w.mu.Lock()
	if w.client != nil || (!w.running && w.ConnectWait == 0) {
		c := w.client
		w.mu.Unlock()
		return c
	}
	wait := w.ConnectWait
	if wait <= 0 {
		wait = 60 * time.Second
	}
	deadline := w.Now().Add(wait)
	if !cmd.ExpiresAt.IsZero() && cmd.ExpiresAt.Before(deadline) {
		deadline = cmd.ExpiresAt
	}
	w.mu.Unlock()

	rem := time.Until(deadline)
	if rem <= 0 {
		return nil
	}
	timer := time.NewTimer(rem)
	defer timer.Stop()
	for {
		w.mu.Lock()
		if w.client != nil {
			c := w.client
			w.mu.Unlock()
			return c
		}
		if !w.running && w.ConnectWait == 0 {
			w.mu.Unlock()
			return nil
		}
		if w.wake == nil {
			w.wake = make(chan struct{})
		}
		ch := w.wake
		w.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return nil
		case <-ch:
		}
	}
}

// providerDiagnosticCooldown bounds how often `paseo provider diagnostic <p>` runs per provider.
const providerDiagnosticCooldown = 30 * time.Second

// ensureProviderReady checks the daemon's reported status for provider before starting an agent.
// If the provider is in an error state (e.g. sticky `spawn agy ENOENT`), it runs
// `paseo provider diagnostic <provider>` once, refreshes daemon status, and returns an error if
// the provider is still unavailable so the caller can retry later instead of failing blindly.
func (w *Watcher) ensureProviderReady(ctx context.Context, provider string) error {
	if provider == "" {
		return nil
	}
	w.init()
	check := func() (inError bool, errMsg string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, p := range w.status.Providers {
			if p.Provider == provider {
				if !p.Available || p.Error != "" {
					return true, cmp.Or(p.Error, "provider unavailable")
				}
				return false, ""
			}
		}
		return false, ""
	}
	inErr, errMsg := check()
	if !inErr {
		return nil
	}
	w.mu.Lock()
	if w.diagRanAt == nil {
		w.diagRanAt = map[string]time.Time{}
	}
	last := w.diagRanAt[provider]
	shouldRun := last.IsZero() || w.Now().Sub(last) >= providerDiagnosticCooldown
	if shouldRun {
		w.diagRanAt[provider] = w.Now()
	}
	diagFn := w.DiagnoseProvider
	w.mu.Unlock()
	if shouldRun {
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if diagFn != nil {
			_ = diagFn(dctx, provider)
		} else {
			_ = exec.CommandContext(dctx, "paseo", "provider", "diagnostic", provider).Run()
		}
		cancel()
		w.RefreshStatus(ctx)
		inErr, errMsg = check()
		if !inErr {
			return nil
		}
	}
	return fmt.Errorf("provider %s is in error state: %s", provider, errMsg)
}

// withCatalog is p with the models and modes of its catalog entry e.
func withCatalog(p Provider, e paseo.ProviderEntry) Provider {
	p.Label, p.DefaultMode = e.Label, e.DefaultModeID
	for _, m := range e.Models {
		x := Model{ID: m.ID, Label: m.Label, Description: m.Description, Default: m.IsDefault, DefaultThinking: m.DefaultThinking}
		for _, o := range m.ThinkingOptions {
			x.Thinking = append(x.Thinking, o.ID)
		}
		p.Models = append(p.Models, x)
	}
	for _, m := range e.Modes {
		p.Modes = append(p.Modes, Mode{ID: m.ID, Label: m.Label, Description: m.Description})
	}
	return p
}

// Timeline reads an agent's timeline on the current connection (see paseo.Client.Timeline: only
// for loaded agents).
func (w *Watcher) Timeline(ctx context.Context, agentID string, after *paseo.Cursor) (paseo.Timeline, error) {
	w.mu.Lock()
	c := w.client
	w.mu.Unlock()
	if c == nil {
		return paseo.Timeline{}, errors.New("not connected to the Paseo daemon")
	}
	return c.Timeline(ctx, agentID, after)
}

// agentLockEntry is one agent's lock; refs counts its holder and waiters, so the last one drops it.
type agentLockEntry struct {
	sem  chan struct{}
	refs int
}

// lockAgent serializes reload and message/turn delivery for agentID while respecting ctx
// cancellation so an expired command does not hang behind a slow RPC.
func (w *Watcher) lockAgent(ctx context.Context, agentID string) (func(), error) {
	if agentID == "" {
		return func() {}, nil
	}
	w.mu.Lock()
	if w.agentLocks == nil {
		w.agentLocks = map[string]*agentLockEntry{}
	}
	e := w.agentLocks[agentID]
	if e == nil {
		e = &agentLockEntry{sem: make(chan struct{}, 1)}
		w.agentLocks[agentID] = e
	}
	e.refs++
	w.mu.Unlock()

	releaseRef := func() {
		w.mu.Lock()
		e.refs--
		if e.refs == 0 && w.agentLocks[agentID] == e {
			delete(w.agentLocks, agentID)
		}
		w.mu.Unlock()
	}

	select {
	case e.sem <- struct{}{}:
		return func() {
			<-e.sem
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

// seedAntigravityLeaseState initializes the Antigravity rotation generation before LeaseSync
// starts. If an Antigravity lease file already exists on disk (such as after a hostclient restart
// or self-update), the agents that the host client before this one knew to hold these very files are
// fresh (FreshAgentsFile). Of the others only recent, reusable bot agents qualify for an early reload.
func (w *Watcher) seedAntigravityLeaseState(dir string) {
	lease := antigravityLeaseSum(dir)
	fresh := readFreshAgents(w.FreshAgentsFile, lease)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.agySeeded, w.agyDir, w.agyLease = true, dir, lease
	if lease == "" || w.agyLeaseGen != 0 {
		return
	}
	w.agyLeaseGen = 1
	for _, id := range fresh {
		w.setAgentFreshLocked(id, 1)
	}
}

// ensureAntigravitySeeded seeds from Credentials when no LeaseSync has done so.
func (w *Watcher) ensureAntigravitySeeded() {
	w.mu.Lock()
	seeded := w.agySeeded
	w.mu.Unlock()
	if !seeded && w.Credentials != nil {
		w.seedAntigravityLeaseState(w.Credentials.Path)
	}
}

// NoteAntigravityRotated records that an existing leased Antigravity OAuth token file on disk was
// replaced with fresh bytes. The warm agents bots would go on with are reloaded ahead of time, one
// after another (earlyreload.go). Any other idle Antigravity agent is not reloaded eagerly, but lazily
// right before its next turn delivery if it is still idle/errored and has not yet been started or
// reloaded since this rotation.
func (w *Watcher) NoteAntigravityRotated() {
	w.ensureAntigravitySeeded()
	w.mu.Lock()
	dir := w.agyDir
	w.mu.Unlock()
	lease := antigravityLeaseSum(dir)
	w.mu.Lock()
	w.agySeeded, w.agyLease = true, lease
	w.agyLeaseGen++
	w.queueEarlyReloadsLocked()
	w.mu.Unlock()
	w.saveFreshAgents()
}

// antigravityLeaseGen is the current rotation count. Read it before starting or reloading an agent
// and pass it to noteAntigravityAgentFresh after, so a rotation in between still leaves it stale.
func (w *Watcher) antigravityLeaseGen() uint64 {
	w.ensureAntigravitySeeded()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.agyLeaseGen
}

// antigravityAgentStale reports whether the lease rotated since agentID was last started or reloaded.
func (w *Watcher) antigravityAgentStale(agentID string) bool {
	gen := w.antigravityLeaseGen()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.agyAgentGen[agentID] < gen
}

// noteAntigravityAgentFresh records that agentID was started or reloaded at rotation count gen.
func (w *Watcher) noteAntigravityAgentFresh(agentID string, gen uint64) {
	if agentID == "" || gen == 0 {
		return
	}
	w.mu.Lock()
	w.setAgentFreshLocked(agentID, gen)
	w.mu.Unlock()
	w.saveFreshAgents()
}

func (w *Watcher) enrichProjects(ctx context.Context, raw []paseo.Project) []Project {
	home := ""
	if w.DevboxOps != nil {
		home = w.DevboxOps.Home
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	out := make([]Project, 0, len(raw))
	for _, p := range raw {
		proj := Project{ID: p.ID, Name: p.Name, Kind: p.Kind, Directory: p.Directory}
		if p.Kind == "git" && p.Directory != "" {
			if _, err := os.Stat(p.Directory); err == nil {
				gctx, cancel := context.WithTimeout(ctx, 2*time.Second)
				origin := SanitizeRemoteURL(gitRemoteOrigin(gctx, home, p.Directory))
				cancel()
				if origin != "" {
					proj.OriginURL = origin
					proj.Checkout = checkoutOf(ctx, home, p.Directory)
					if w.Visibility != nil {
						proj.Visibility = w.visibilities().peek(origin, w.Visibility)
					}
				}
			}
		}
		out = append(out, proj)
	}
	return out
}

// CatalogProvider is the provider a daemon's catalog entry describes, as the host reports it in
// hosts.providers (models with Antigravity's flat thinking models added), and available when the
// daemon says it is ready and enabled. The V2 runtime image's build-time catalog is made of these.
func CatalogProvider(e paseo.ProviderEntry) Provider {
	ready := e.Status == "ready" && (e.Enabled == nil || *e.Enabled)
	pr := withCatalog(Provider{Name: e.Provider, Available: ready, Error: e.Error}, e)
	pr.Models = withFlatModels(pr.Name, withBaseModels(pr.Name, pr.Models))
	return pr
}
