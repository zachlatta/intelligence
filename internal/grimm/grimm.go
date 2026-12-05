// Package grimm runs Grimm sessions: one manager agent (Claude Opus 5.5 by default, selectable
// per session) is the main thread, and it hires named workers on the account's plans, which talk
// to each other and to it on a shared bus. Every agent is a Paseo agent on the session's host (in
// a V2 container session, of its container's Paseo daemon there: container.go), started and
// steered through the host command queue (fleet.EnqueueTx), so nothing here holds a
// process or a login. All state is in the grimm_* tables (readable with read-only SQL); the
// Supervisor moves sessions along as hosts report, and survives a restart because it keeps nothing
// in memory.
package grimm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	// ManagerName is how workers and the bus address the manager.
	ManagerName = "grimm"
	// DefaultMaxWorkers is a new session's live-worker cap; each session can set its own.
	DefaultMaxWorkers = 20
	// MaxWorkersLimit is the highest cap a session can set.
	MaxWorkersLimit = 100
	// DefaultMaxDepth is how many levels of workers a new session's tree may have: the manager's
	// workers and, when they have a hire budget, their sub-workers.
	DefaultMaxDepth = 2
	// MaxDepthLimit is the deepest tree a session can allow.
	MaxDepthLimit = 3
	// MaxChildren bounds one worker's live sub-workers.
	MaxChildren = 5
	// ManagerReserve is how many slots of the session cap a worker's hire may not take, so the
	// manager can always hire.
	ManagerReserve = 2
	// MaxHiresPerMinute bounds how fast one worker hires.
	MaxHiresPerMinute = 3
	// ManagerProvider and ManagerModel are what the manager runs on by default.
	ManagerProvider = "claude"
	ManagerModel    = "claude-opus-5-5"
	// OpusProvider and OpusModel are what Opus-pinned roles (reviewers, checkers, auditors, verifiers) run on.
	OpusProvider = "claude"
	OpusModel    = "claude-opus-5-5"
	// FableProvider and FableModel identify Claude Fable 5.2, which is opt-in only for Grimm workers.
	FableProvider = "claude"
	FableModel    = "claude-fable-5-2"
	// MaxText bounds one message, task or directive.
	MaxText = 20000
	// MaxResultSummary bounds a bus post's --summary, in characters: it is what the manager's
	// wakeup carries in place of the body.
	MaxResultSummary = 400
	// MaxUnsummarizedPost is the longest post to grimm, in characters, that may go without a
	// --summary: its wakeup carries it whole. A longer one is refused, never cut.
	MaxUnsummarizedPost = 1500
	// commandTTL is how long a Grimm command may wait for its host.
	commandTTL = 10 * time.Minute
	// updateDebounce gathers worker news for this long before waking a steering-capable manager.
	updateDebounce = 750 * time.Millisecond
	// antigravityUpdateDebounce keeps a wider batching window for non-steering Antigravity managers.
	antigravityUpdateDebounce = 2 * time.Second
	// IdleWorkerArchiveAfter auto-archives finished idle Grimm workers after this much idle time.
	IdleWorkerArchiveAfter = 10 * time.Minute
	// startGrace: an agent just asked to work that still reads idle after this has finished.
	startGrace = 20 * time.Second
)

// updateDebounceFor returns how long worker news settles before waking a manager on provider.
func updateDebounceFor(provider string) time.Duration {
	if strings.EqualFold(strings.TrimSpace(provider), "antigravity") {
		return antigravityUpdateDebounce
	}
	return updateDebounce
}

// Labels on every Grimm agent. LiveLabel asks the host to copy its transcript at once while it
// runs, so the page streams it with little delay.
const (
	SessionLabel = "intelligence.grimm.session"
	RoleLabel    = "intelligence.grimm.role"
	NameLabel    = "intelligence.grimm.name"
	LiveLabel    = hostclient.LiveLabel
)

// Service is Grimm's writes. DB is the owner pool; reads for an account go through its own role.
type Service struct {
	DB        *pgxpool.Pool
	Now       func() time.Time
	Workflows *workflow.Engine
	Push      PushSender
	Devbox    DevboxProposer // nil: burst devboxes are not configured on this server
	// ContainerRuntime lets a session be made on the V2 container runtime (GRIMM_CONTAINER_RUNTIME).
	// Off (the default), runtime container is refused and every session is V1 (paseo).
	ContainerRuntime bool

	// Optional overrides for manager prompt versioning (defaults to CurrentPromptVersion,
	// ManagerPromptFingerprint and PromptUpdateSummary).
	PromptVersion    func() int
	PromptHash       func() string
	PromptUpdateNote func(fromVersion int) string
}

func (s *Service) promptVersion() int {
	if s.PromptVersion != nil {
		return s.PromptVersion()
	}
	return CurrentPromptVersion()
}

func (s *Service) promptHash() string {
	if s.PromptHash != nil {
		return s.PromptHash()
	}
	return ManagerPromptFingerprint()
}

func (s *Service) promptUpdateNote(fromVersion int) string {
	if s.PromptUpdateNote != nil {
		return s.PromptUpdateNote(fromVersion)
	}
	return PromptUpdateSummary(fromVersion)
}

func (s *Service) now() time.Time {
	if s.Now == nil {
		return time.Now()
	}
	return s.Now()
}

// Error is a refusal a person or agent can act on, with the HTTP status it answers with.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func refuse(status int, format string, a ...any) error {
	return &Error{Status: status, Msg: fmt.Sprintf(format, a...)}
}

func badRequest(format string, a ...any) error { return refuse(400, format, a...) }
func conflict(format string, a ...any) error   { return refuse(409, format, a...) }

// ErrNotFound: no such session (or worker) in the account.
var ErrNotFound = &Error{Status: 404, Msg: "no such Grimm session"}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ValidID reports whether id can name a session.
func ValidID(id string) bool { return uuidRe.MatchString(id) }

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Session is a session row with what the code needs of it.
type Session struct {
	ID                   string
	Account              int64
	Host                 string
	Repo                 string
	Title                string
	Branch               string
	WorkspaceID          string
	WorkspaceError       string
	MaxWorkers           int
	MaxDepth             int
	Status               string
	ManagerProvider      string
	ManagerModel         string
	ManagerThinking      string
	ManagerServiceTier   string // codex speed asked for the manager ("" is Paseo's default)
	Sandbox              bool
	SandboxImage         string
	SandboxStatus        string
	SandboxContainerID   string
	SandboxError         string
	NeedsContextRebuild  bool
	ContextRebuildReason string
	Runtime              string // paseo (V1) or container (V2): grimm_sessions.runtime
}

func (s Session) sandboxReady() bool {
	return !s.Sandbox || s.SandboxStatus == "running"
}

// inContainer says whether the session runs on the V2 container runtime: its manager and workers
// are agents of its container's own Paseo daemon, not of its host's.
func (s Session) inContainer() bool { return s.Runtime == workflow.RuntimeContainer }

// agentCmd queues an agent command of sess on its host (commandTTL).
func (s *Service) agentCmd(ctx context.Context, tx pgx.Tx, sess Session, kind string, args any) (fleet.Command, error) {
	return s.agentCmdOn(ctx, tx, sess, sess.Host, kind, args, commandTTL)
}

// agentCmdOn queues an agent command of sess on host. A container session's goes to its own host
// and names its container (hostclient.RunContainerArg), so the host runs it in the container's
// Paseo daemon. While a container session has no host (its host was lost and it waits to be
// placed again), its agents went with its container: stopping one has nothing to do, and anything
// else is refused until it is placed again.
func (s *Service) agentCmdOn(ctx context.Context, tx pgx.Tx, sess Session, host, kind string, args any, ttl time.Duration) (fleet.Command, error) {
	if !sess.inContainer() {
		return enqueue(ctx, tx, host, kind, args, ttl, s.now())
	}
	if sess.Host == "" {
		switch kind {
		case hostclient.ArchiveAgentKind, hostclient.CancelAgentKind, hostclient.WatchAgentKind:
			return fleet.Command{}, nil
		}
		return fleet.Command{}, conflict("the session's container is being placed again on a host: try again in a minute")
	}
	b, err := json.Marshal(args)
	if err != nil {
		return fleet.Command{}, err
	}
	raw, err := hostclient.WithRunContainer(b, sess.ID)
	if err != nil {
		return fleet.Command{}, err
	}
	return enqueue(ctx, tx, sess.Host, kind, json.RawMessage(raw), ttl, s.now())
}

func lockSession(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('grimm:' || $1, 0))`, id)
	return err
}

// session reads and locks a session of account (account 0: any, for the supervisor and agents).
func session(ctx context.Context, tx pgx.Tx, account int64, id string) (Session, error) {
	if !ValidID(id) {
		return Session{}, ErrNotFound
	}
	if err := lockSession(ctx, tx, id); err != nil {
		return Session{}, err
	}
	var s Session
	err := tx.QueryRow(ctx, `SELECT id::text, account_id, host, repo, title, branch, workspace_id, workspace_error, max_workers, max_depth, status,
		requested_manager_provider, requested_manager_model, requested_manager_thinking, requested_manager_service_tier,
		container, container_image, container_status, container_id, container_error,
		needs_context_rebuild, context_rebuild_reason, runtime
		FROM grimm_sessions WHERE id = $1 AND ($2 = 0 OR account_id = $2)`, id, account).
		Scan(&s.ID, &s.Account, &s.Host, &s.Repo, &s.Title, &s.Branch, &s.WorkspaceID, &s.WorkspaceError, &s.MaxWorkers, &s.MaxDepth, &s.Status,
			&s.ManagerProvider, &s.ManagerModel, &s.ManagerThinking, &s.ManagerServiceTier,
			&s.Sandbox, &s.SandboxImage, &s.SandboxStatus, &s.SandboxContainerID, &s.SandboxError,
			&s.NeedsContextRebuild, &s.ContextRebuildReason, &s.Runtime)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, err
}

func activeSession(ctx context.Context, tx pgx.Tx, account int64, id string) (Session, error) {
	s, err := session(ctx, tx, account, id)
	if err == nil && s.Status != "active" {
		err = conflict("this session is archived")
	}
	return s, err
}

// notify wakes the session's stream and the supervisor once tx commits.
func notify(ctx context.Context, tx pgx.Tx, id string) error {
	if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.GrimmTopic(id)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, fleet.NotifySQL, fleet.GrimmTopic(""))
	return err
}

func event(ctx context.Context, tx pgx.Tx, s Session, actor, kind, level, text string, data any) error {
	b, _ := json.Marshal(data)
	if data == nil {
		b = []byte("{}")
	}
	_, err := tx.Exec(ctx, `INSERT INTO grimm_events (session_id, account_id, actor, event, level, text, data)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, s.ID, s.Account, actor, kind, level, text, b)
	return err
}

func (s *Service) threadRow(ctx context.Context, tx pgx.Tx, sess Session, kind, sender, body string, data any) (int64, error) {
	b, _ := json.Marshal(data)
	if data == nil {
		b = []byte("{}")
	}
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO grimm_messages (session_id, account_id, channel, sender, kind, body, data, created_at)
		VALUES ($1, $2, 'thread', $3, $4, $5, $6, $7) RETURNING id`, sess.ID, sess.Account, sender, kind, body, b, s.now()).Scan(&id)
	return id, err
}

func threadRow(ctx context.Context, tx pgx.Tx, s Session, kind, sender, body string, data any) (int64, error) {
	b, _ := json.Marshal(data)
	if data == nil {
		b = []byte("{}")
	}
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO grimm_messages (session_id, account_id, channel, sender, kind, body, data)
		VALUES ($1, $2, 'thread', $3, $4, $5, $6) RETURNING id`, s.ID, s.Account, sender, kind, body, b).Scan(&id)
	return id, err
}

func busRow(ctx context.Context, tx pgx.Tx, s Session, sender, recipient, kind, body string) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body)
		VALUES ($1, $2, 'bus', $3, $4, $5, $6) RETURNING id`, s.ID, s.Account, sender, recipient, kind, body).Scan(&id)
	return id, err
}

func enqueue(ctx context.Context, tx pgx.Tx, host, kind string, args any, ttl time.Duration, at time.Time) (fleet.Command, error) {
	b, err := json.Marshal(args)
	if err != nil {
		return fleet.Command{}, err
	}
	// in a savepoint, so a refused command leaves the rest of tx usable
	sp, err := tx.Begin(ctx)
	if err != nil {
		return fleet.Command{}, err
	}
	c, err := fleet.EnqueueTx(ctx, sp, host, kind, b, ttl, at)
	if err != nil {
		_ = sp.Rollback(ctx)
	} else if err = sp.Commit(ctx); err != nil {
		return c, err
	}
	var bad *fleet.BadCommandError
	if errors.As(err, &bad) {
		return c, badRequest("%v", bad.Err)
	}
	if errors.Is(err, fleet.ErrUnknownHost) {
		return c, conflict("host %s has never connected", host)
	}
	return c, err
}

// cleanText trims a message and checks its size.
func cleanText(what, s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", badRequest("%s is empty", what)
	}
	if len(s) > MaxText {
		return "", badRequest("%s is longer than %d bytes", what, MaxText)
	}
	return s, nil
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8Valid(s) {
		s = s[:len(s)-1]
	}
	return s + " …"
}

// checkServiceTier says why an agent on provider cannot run at the codex speed tier, if it
// cannot: only codex takes one, and only Paseo's tiers (workflow.ServiceTiers), as for a
// workflow's codex orchestrator.
func checkServiceTier(who, provider, tier string) error {
	if tier == "" {
		return nil
	}
	if !slices.Contains(workflow.ServiceTiers, tier) {
		return badRequest("%s speed %q: want %s, or empty for the default", who, tier, strings.Join(workflow.ServiceTiers, " or "))
	}
	if provider != "codex" {
		return badRequest("%s speed %s is for codex only; %s takes no speed", who, tier, provider)
	}
	return nil
}

// tierName is a codex speed as people read it: "" is the default.
func tierName(tier string) string {
	if tier == "" {
		return "the default"
	}
	return tier
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "�") == s }
