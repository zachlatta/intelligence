package workflow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/hostwatch"
	"github.com/zachlatta/intelligence/internal/plans"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/scheduler"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/signoff"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// Engine keeps workflows and their runs in Postgres, and moves runs: it queues the commands that
// make each run's project finder, worktree and orchestrator, follows their results, and records
// the orchestrator's moves. It writes as the tables' owner; accounts read through their own roles.
type Engine struct {
	// trains is what BindReleases set up. Only release_gate.go reads it: whatever acts on a release asks
	// releases for the mode as well. No queue setting or repository file can put anything here.
	trains map[queueRepo]trainAuthority
	// ReleaseSetup is what the server's settings say of releases, for /queue.
	ReleaseSetup ReleaseSetup
	// TrainCoalesce configures the short batching window before starting a new release train
	// (merge_queue_coalesce.go). Nil starts trains immediately without waiting.
	TrainCoalesce *CoalesceConfig
	// MainTip reads a protected branch, to settle a release whose host went away; nil: none is settled.
	MainTip MainTip
	// Delivery reads what became of a failed delivery, for its run to finish on (release_finish.go).
	Delivery DeliveryReads
	// landLooks says, by land request, when the branch may be read for an uncertain land again, and tips
	// keeps what /queue read of it for a moment (land_settle.go). They save reads, and decide nothing.
	landLooks, landTips sync.Map
	p                   *pgxpool.Pool
	reg                 *fleet.Registry
	Now                 func() time.Time
	// HomeZone is the zone of a morning notice to an owner whose own zone is not known; nil is UTC.
	HomeZone *time.Location
	// Changes wakes synchronous host reads (such as Git outline verification for project.mode="map").
	Changes *fleet.Changes
	// Limits are when a host is too busy to start another run: a new run queues (queue.go).
	Limits Limits
	cpu    workflowCPUCache
	// Logf records admission decisions and background events; defaults to log.Printf when nil.
	Logf func(format string, args ...any)
	// Notify, when set, sends phone notifications through PDW for runs belonging to NotifyAccount:
	// when an answer-expected run fails, and at most one host-level notice when runs on a host
	// wait on model quota past ModelQuotaAlertAfter (default 30 minutes).
	Notify               hostwatch.Notifier
	NotifyAccount        string
	Push                 webpush.Sender
	SecretBox            *secretbox.Box // INTELLIGENCE_SECRETS_KEY; nil: asks cannot take secrets
	ModelQuotaAlertAfter time.Duration
	// SweepLockWait bounds how long each of the model quota watcher's two sweeps (running runs, then
	// parked asks) waits, in all, for runs other transactions hold (default 10 seconds).
	SweepLockWait time.Duration
	// Deferred, when set, runs work that follows a committed change and that its caller need not
	// wait for (failure alerts through PDW, dependency releases that may read a Git outline from
	// a host, phone pushes), with its own context, after the caller has its answer. Nil runs it
	// inline, before the call returns.
	Deferred func(work func(context.Context))
	// OutlineReadWait is how long a Git outline read waits for its host (0: outlineReadWait).
	OutlineReadWait time.Duration
	outlines        outlineReads // Git outline reads in flight, shared and limited per host
	// ContainerRuntime lets a workflow with runtime v2 start runs, each in its own container placed
	// by the pool scheduler (WORKFLOW_CONTAINER_RUNTIME; container_runs.go). Off, they are refused.
	ContainerRuntime bool
	// HostRuntimeOff (WORKFLOW_HOST_RUNTIME=off) starts no new V1 run and saves no V1 workflow; V1 runs that
	// are open go on to their end (host_runtime.go).
	HostRuntimeOff bool
	// ContainerReleases enables devbox-native V2 container merge queue releases (DB-sealed
	// .intelligence/release.json, ephemeral fenced container trains on any online V2 host) for
	// repositories without a legacy BindReleases env setup.
	ContainerReleases bool
	// ContainerReleaseActive reports whether this server can still start container trains.
	// Nil allows starts. A retiring server can still take handovers and finish existing trains.
	ContainerReleaseActive func() bool
	// CheckRepo inspects a repository's GitHub App installation, branch protection rules, and
	// .intelligence/{queue.txt,release.json} via the secret broker (POST /v1/github/check-repo).
	CheckRepo func(ctx context.Context, account int64, repo, branch string) (secretbroker.GitHubRepoCheck, error)
	// ReadBranch reads a branch's newest commits from GitHub now, through the secret broker (merge_run.go).
	ReadBranch func(ctx context.Context, account int64, repo, branch string) (secretbroker.GitHubRepoCheck, error)
	// RunCreds mints, authenticates, derives gateway tokens from, and revokes V2 container train
	// credentials (container_trains.go).
	RunCreds *runcreds.Store
	// GatewayURL is returned by MintTrainCredentials when configured; hosts fall back to their
	// own configured gateway URL when empty.
	GatewayURL string
	// Version is the server's: a V2 run's container gets the permanent hosts' Claude models on a
	// host that runs it (fleet.ContainerClaudeModels). "" sends none.
	Version string
	// SignoffClassifier is the independent half of a V2 run's risk sign-off policy (signoff.go); nil
	// is signoff.ContentClassifier.
	SignoffClassifier signoff.Classifier
	// FixedActionsOff (WORKFLOW_FIXED_ACTIONS=off) starts no more fixed actions and lets none act that has not
	// yet; what was let act is followed to its end (fixed_action.go).
	FixedActionsOff bool
	// BotProposals validates, applies, undoes and checks freshness of bot lifecycle proposals
	// and those of their routines. Implemented by *bot.Store and wired by the web server.
	BotProposals BotProposalHandler
	// ScheduleProposals does the same for each schedule of a schedule_update proposal. Implemented by
	// *schedule.Service and wired by the web server.
	ScheduleProposals ScheduleProposalHandler
	// PostProposals validates and posts messages proposed for Channels. Nil disables those proposals.
	PostProposals PostProposalHandler
	// Posted, when set, is called after an approved channel_post was posted.
	Posted func()
	// Bundles is the object storage signed changes are handed over in for the merge queue
	// (merge_queue_bundles.go); nil: they are not.
	Bundles BundleStore
	// ReleaseBroker is the secret broker, which reads the branch's rules for a release and pushes it
	// (release_branch.go); nil: every release is refused.
	ReleaseBroker  ReleaseBroker
	branchRefusals sync.Map // queueRepo → branchRefusal

	coalesceMu     sync.Mutex
	coalesceTimers map[queueRepo]*time.Timer
	// RepositoryAccess says whether account's GitHub App reaches repo (github.com/<owner>/<repo>):
	// nil when it does, else a Refusal that says what is missing and where to change it. A run of
	// the built-in repository setup workflow starts only when it does (repository_setup.go).
	RepositoryAccess func(ctx context.Context, account int64, repo string) error
}

// afterCommit runs work, which follows a committed change, through Deferred, or inline with ctx.
func (e *Engine) afterCommit(ctx context.Context, work func(context.Context)) {
	if e.Deferred == nil {
		work(ctx)
		return
	}
	e.Deferred(work)
}

func NewEngine(p *pgxpool.Pool, now func() time.Time) *Engine {
	if now == nil {
		now = time.Now
	}
	return &Engine{p: p, reg: fleet.New(p), Now: now, Limits: DefaultLimits()}
}

// ErrNotFound: no such workflow or run in the account (or for the host).
var ErrNotFound = errors.New("not found")

// Refusal is a request that cannot be done as asked. Conflict: not in the run's present state;
// Forbidden: caller is not authorized for this action (else the request itself is wrong). Msg is
// meant for whoever asked, an agent or a person. Reason is Msg without what they wrote (audit.Reason).
type Refusal struct {
	Conflict  bool
	Forbidden bool
	// HostNotReady: refused only because of a brief host state that fixes itself (the host reports
	// no repositories yet, or did not read a Git outline in time). A dependent run's start-time
	// validation retries it (startCheckWait); a caller that asked directly can simply ask again.
	HostNotReady    bool
	ScheduleOverlap bool // Run now skipped because a run of this schedule is still active
	Msg             string
	Reason          audit.Words
}

func (r *Refusal) Error() string { return r.Msg }

// AuditReason is why, as audit keeps it.
func (r *Refusal) AuditReason() audit.Words { return r.Reason }

// saying keeps the kind of refusal that r is. format is a constant: what it does not say itself is in a.
func (r Refusal) saying(format string, a ...any) *Refusal {
	r.Msg, r.Reason = fmt.Sprintf(format, a...), audit.Reason(format, a...)
	return &r
}

func bad(format string, a ...any) error { return Refusal{}.saying(format, a...) }

func forbidden(format string, a ...any) error {
	return Refusal{Forbidden: true}.saying(format, a...)
}

// Credential errors are permanent input refusals, including when wrapped by
// fleet command validation. Leave infrastructure errors retryable.
func credentialRefusal(err error) error {
	if errors.Is(err, agenttext.ErrCredential) {
		return bad("%s", agenttext.ErrCredential)
	}
	return err
}
func conflict(format string, a ...any) error {
	return Refusal{Conflict: true}.saying(format, a...)
}

// Run statuses.
const (
	WaitingDependency    = "waiting_dependency" // approved, waiting on upstream run/proposal dependencies (does not consume host capacity)
	DependencyBlocked    = "dependency_blocked" // an upstream dependency failed/canceled/rejected; awaits human start-anyway or cancel
	Queued               = "queued"             // waits for its host to have room (queue_reason says why; queue.go)
	FindingProject       = "finding_project"
	StartingOrchestrator = "starting"
	Running              = "running"
	Waiting              = "waiting"
	Stalled              = "stalled"
	Succeeded            = "succeeded"
	Failed               = "failed"
	Canceled             = "canceled"
)

// commandTTL is how long a run's own commands may wait for their host; a reply waits longer, as
// the host may be away when Zach answers.
const (
	commandTTL = time.Hour
	replyTTL   = 24 * time.Hour
)

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func checkName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return "", bad("a workflow needs a name, up to 100 characters")
	}
	return name, nil
}

// WorkflowState is the complete editable state captured for review and undo.
// Version is the monotonic definition revision; deletion preserves it, restores increment it.
type WorkflowState struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Definition  Definition `json:"definition"`
	Version     int        `json:"version"`
	IsDefault   bool       `json:"isDefault"`
	Deleted     bool       `json:"deleted"`
}

// workflowState locks the workflow no more strongly than lockQueue allows: a save waits for the
// queues of the runs it retries.
func workflowState(ctx context.Context, tx pgx.Tx, account int64, id string) (*WorkflowState, error) {
	return scanWorkflowState(ctx, tx, account, id, " FOR NO KEY UPDATE OF w")
}

// scanWorkflowState is workflowState with lock, its locking clause: "" for none.
func scanWorkflowState(ctx context.Context, tx pgx.Tx, account int64, id, lock string) (*WorkflowState, error) {
	var s WorkflowState
	var def []byte
	err := tx.QueryRow(ctx, `SELECT w.name,w.description,w.version,w.is_default,w.deleted_at IS NOT NULL,v.definition
 FROM workflows w JOIN workflow_versions v ON v.workflow_id=w.id AND v.version=w.version
 WHERE w.id=$1 AND w.account_id=$2`+lock, id, account).Scan(&s.Name, &s.Description, &s.Version, &s.IsDefault, &s.Deleted, &def)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(def, &s.Definition)
	return &s, err
}

// lockForStart holds the account's workflow id as it is until tx ends, for a run to start on it, and
// returns its current version. A deleted workflow is returned too (deleted), for callers to refuse.
//
// Lock, then read: a statement that waits here for a save sees the new version's number, but not its
// row in workflow_versions, so one that joined them would find nothing.
func lockForStart(ctx context.Context, tx pgx.Tx, account int64, id string) (version int, d Definition, deleted bool, err error) {
	if _, err := tx.Exec(ctx, "SELECT 1 FROM workflows WHERE id = $1 AND account_id = $2 FOR SHARE", id, account); err != nil {
		return 0, d, false, err
	}
	var def []byte
	err = tx.QueryRow(ctx, `SELECT w.version, v.definition, w.deleted_at IS NOT NULL
		FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $1 AND w.account_id = $2`, id, account).Scan(&version, &def, &deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, d, false, ErrNotFound
	}
	if err != nil {
		return 0, d, false, err
	}
	err = json.Unmarshal(def, &d)
	return version, d, deleted, err
}

func (e *Engine) CreateWorkflow(ctx context.Context, account int64, name, description string, d Definition) (string, error) {
	return e.CreateVariant(ctx, account, name, description, d, "")
}

// CreateVariant makes a workflow, as a model-only variant of account's workflow source unless
// source is "": it takes source's steps and prompt, and only its orchestrator agent and trigger from d.
func (e *Engine) CreateVariant(ctx context.Context, account int64, name, description string, d Definition, source string) (string, error) {
	var id string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		if source != "" {
			if err := checkVariantSource(ctx, tx, account, "", source); err != nil {
				return err
			}
			s, err := workflowState(ctx, tx, account, source)
			if err != nil {
				return err
			}
			d = d.AsVariantOf(s.Definition)
		}
		var err error
		id, _, err = e.applyWorkflowState(ctx, tx, account, "", nil, &WorkflowState{Name: name, Description: description, Definition: d})
		if err != nil {
			return err
		}
		if source != "" {
			_, err = tx.Exec(ctx, `UPDATE workflows SET variant_of=$2 WHERE id=$1`, id, source)
		}
		return err
	})
	return id, err
}

// SetDefault chooses (or clears) the task workflow shown first for this account.
// Lock the account so concurrent choices replace each other without racing the unique index.
func (e *Engine) SetDefault(ctx context.Context, account int64, id string, chosen bool) error {
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var accountID int64
		if err := tx.QueryRow(ctx, "SELECT id FROM accounts WHERE id = $1 FOR NO KEY UPDATE", account).Scan(&accountID); err != nil {
			return err
		}
		var trigger, wfName string
		var wasDefault bool
		err := tx.QueryRow(ctx, `SELECT v.definition ->> 'trigger', w.name, w.is_default FROM workflows w
			JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
			WHERE w.id = $1 AND w.account_id = $2 AND w.deleted_at IS NULL FOR UPDATE OF w`, id, account).Scan(&trigger, &wfName, &wasDefault)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if chosen && trigger != TriggerTask {
			return bad("only a task workflow can be the default")
		}
		if chosen {
			// the one it was before, if another
			rows, err := tx.Query(ctx, "UPDATE workflows SET is_default = false WHERE account_id = $1 AND is_default AND id <> $2 RETURNING id::text, name", account, id)
			if err != nil {
				return err
			}
			type former struct{ ID, Name string }
			formers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[former])
			if err != nil {
				return err
			}
			for _, f := range formers {
				if err := e.auditWorkflow(ctx, tx, account, f.ID, "workflow.set_default", e.Now(), map[string]any{"name": f.Name, "before": true, "after": false}); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, "UPDATE workflows SET is_default = $3 WHERE id = $1 AND account_id = $2", id, account, chosen); err != nil {
			return err
		}
		return e.auditWorkflow(ctx, tx, account, id, "workflow.set_default", e.Now(), map[string]any{"name": wfName, "before": wasDefault, "after": chosen})
	})
}

// UpdateWorkflow saves d as the next version of account's workflow id, and returns that version.
// Runs keep the version they started with.
func (e *Engine) UpdateWorkflow(ctx context.Context, account int64, id, name, description string, d Definition) (int, error) {
	return e.UpdateWorkflowVariant(ctx, account, id, name, description, d, nil)
}

// UpdateWorkflowVariant is UpdateWorkflow that, with variantOf, also makes id a model-only variant
// of account's workflow *variantOf (taking its steps and prompt), or with "", no variant (keeping
// d as given). With none, a variant stays one, and d must keep what it takes from its source.
func (e *Engine) UpdateWorkflowVariant(ctx context.Context, account int64, id, name, description string, d Definition, variantOf *string) (int, error) {
	if !uuidRe.MatchString(id) {
		return 0, ErrNotFound
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	var version int
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		current, err := workflowState(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if current.Deleted {
			return ErrNotFound
		}
		if variantOf != nil {
			if err := setVariantOf(ctx, tx, account, id, *variantOf); err != nil {
				return err
			}
		} else if err := keepsInherited(ctx, tx, account, id, d); err != nil {
			return err
		}
		target := &WorkflowState{Name: name, Description: description, Definition: d, IsDefault: current.IsDefault && d.Trigger == TriggerTask}
		_, applied, err := e.applyWorkflowState(ctx, tx, account, id, current, target)
		if err != nil {
			return err
		}
		version = applied.Version
		return nil
	})
	if err == nil {
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
	}
	return version, err
}

// DeleteWorkflow deletes account's workflow id. Its row and versions stay, marked deleted_at, so
// its runs and what happened in them stay readable; it is no longer listed, edited, the default or
// run. A workflow with a run still going is refused: cancel or finish the run first.
func (e *Engine) DeleteWorkflow(ctx context.Context, account int64, id string) error {
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		current, err := workflowState(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if current.Deleted {
			return ErrNotFound
		}
		target := *current
		target.Deleted = true
		_, _, err = e.applyWorkflowState(ctx, tx, account, id, current, &target)
		return err
	})
}

// Lock the account before workflows/proposals, including email/default validation, and after any token
// (LockForBotChange has the whole order).
func lockWorkflowAccount(ctx context.Context, tx pgx.Tx, account int64) error {
	_, err := tx.Exec(ctx, "SELECT id FROM accounts WHERE id=$1 FOR NO KEY UPDATE", account)
	return err
}

// applyWorkflowState is the sole workflow persistence path for direct writes and
// reviewed approval/undo. The caller holds the account and current workflow locks.
// Deletion preserves the definition version; creates, updates and restores save a
// new immutable definition. Each is audited here. All deletion paths use terminal
// status, not timestamps.
func (e *Engine) applyWorkflowState(ctx context.Context, tx pgx.Tx, account int64, id string, current, target *WorkflowState) (string, *WorkflowState, error) {
	s := *target
	at := e.Now()
	if s.Deleted {
		if current == nil || current.Deleted {
			return "", nil, ErrNotFound
		}
		var live int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workflow_runs WHERE workflow_id=$1 AND status NOT IN ($2,$3,$4)`, id, Succeeded, Failed, Canceled).Scan(&live); err != nil {
			return "", nil, err
		}
		if live > 0 {
			return "", nil, conflict("this workflow has runs still going (%d): cancel them or let them finish first", live)
		}
		s = *current
		s.Deleted = true
		s.IsDefault = false
		_, err := tx.Exec(ctx, "UPDATE workflows SET deleted_at=$2,is_default=false,updated_at=$2 WHERE id=$1", id, at)
		if err != nil {
			return "", nil, err
		}
		if err := e.auditWorkflow(ctx, tx, account, id, "workflow.delete", at, map[string]any{"name": s.Name, "version": s.Version}); err != nil {
			return "", nil, err
		}
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowTopic(id))
		return id, &s, err
	}
	name, err := checkName(s.Name)
	if err != nil {
		return "", nil, err
	}
	s.Name = name
	source, _, err := variantSource(ctx, tx, account, id)
	if err != nil {
		return "", nil, err
	}
	if source != nil { // a variant runs its source's steps and prompt, whatever it was given
		s.Definition = s.Definition.AsVariantOf(source.Definition)
	}
	s.Description = strings.TrimSpace(s.Description)
	s.Definition = s.Definition.normalized()
	if err := s.Definition.Validate(); err != nil {
		return "", nil, bad("%s", err)
	}
	if err := e.refuseV1Workflow(s.Definition); err != nil {
		return "", nil, err
	}
	if err := validateModelTokens(ctx, tx, account, s.Definition); err != nil {
		return "", nil, err
	}
	if err := ownsDefinitionHost(ctx, tx, account, s.Definition); err != nil {
		return "", nil, err
	}
	if err := uniqueEmailTrigger(ctx, tx, account, id, s.Definition); err != nil {
		return "", nil, err
	}
	if s.IsDefault {
		if s.Definition.Trigger != TriggerTask {
			return "", nil, bad("only a task workflow can be the default")
		}
		var other bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM workflows WHERE account_id=$1 AND is_default AND id::text<>$2)", account, id).Scan(&other); err != nil {
			return "", nil, err
		}
		if other {
			return "", nil, conflict("another workflow is now the default; cannot restore the previous default")
		}
	}
	s.Version = 1
	if current != nil {
		s.Version = current.Version + 1
	}
	if current == nil {
		err = tx.QueryRow(ctx, `INSERT INTO workflows(account_id,name,description,version,created_at,updated_at) VALUES($1,$2,$3,1,$4,$4) RETURNING id::text`, account, s.Name, s.Description, at).Scan(&id)
	} else {
		_, err = tx.Exec(ctx, `UPDATE workflows SET name=$2,description=$3,version=$4,is_default=$5,deleted_at=NULL,updated_at=$6 WHERE id=$1`, id, s.Name, s.Description, s.Version, s.IsDefault, at)
	}
	if err != nil {
		return "", nil, err
	}
	def, _ := json.Marshal(s.Definition)
	if _, err = tx.Exec(ctx, "INSERT INTO workflow_versions(workflow_id,version,account_id,definition,created_at) VALUES($1,$2,$3,$4,$5)", id, s.Version, account, def, at); err != nil {
		return "", nil, err
	}
	if current != nil {
		if source == nil {
			if err := e.saveVariants(ctx, tx, account, id, s.Definition); err != nil {
				return "", nil, err
			}
		}
		if err := e.retryFailedRunsForWorkflow(ctx, tx, account, id, s.Version, s.Definition.Host); err != nil {
			return "", nil, err
		}
		if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowTopic(id)); err != nil {
			return "", nil, err
		}
	}
	action := "workflow.create"
	change := map[string]any{"name": s.Name, "version": s.Version, "trigger": s.Definition.Trigger, "runtime": s.Definition.Runtime}
	if current != nil {
		action = "workflow.update"
		if current.Deleted {
			action = "workflow.restore"
		}
		change = map[string]any{
			"name":           s.Name,
			"changed_fields": changedWorkflowFields(current, &s),
			"before":         map[string]any{"name": current.Name, "version": current.Version, "trigger": current.Definition.Trigger, "runtime": current.Definition.Runtime},
			"after":          map[string]any{"name": s.Name, "version": s.Version, "trigger": s.Definition.Trigger, "runtime": s.Definition.Runtime},
		}
	}
	if err := e.auditWorkflow(ctx, tx, account, id, action, at, change); err != nil {
		return "", nil, err
	}
	return id, &s, nil
}

func (e *Engine) auditWorkflow(ctx context.Context, tx pgx.Tx, account int64, id, action string, at time.Time, summary map[string]any) error {
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: at, AccountID: audit.AccountID(account), Action: action, ObjectType: "workflow", ObjectID: id, Summary: summary,
	})
}

// changedWorkflowFields names what differs between two saved states of a workflow.
func changedWorkflowFields(before, after *WorkflowState) []string {
	changed := audit.ChangedFields(before.Definition, after.Definition)
	if before.Name != after.Name {
		changed = append(changed, "name")
	}
	if before.Description != after.Description {
		changed = append(changed, "description")
	}
	return changed
}

// uniqueEmailTrigger refuses an email trigger that another of account's workflows (not id) has
// already, with nothing to tell the two apart: one email starts one run.
func uniqueEmailTrigger(ctx context.Context, tx pgx.Tx, account int64, id string, d Definition) error {
	if d.Trigger != TriggerEmail || d.Email == nil {
		return nil
	}
	others, err := EmailWorkflows(ctx, tx, account)
	if err != nil {
		return err
	}
	for _, o := range others {
		if o.ID == id || !d.Email.Overlaps(*o.Def.Email) {
			continue
		}
		if shared := d.Email.Shared(*o.Def.Email); len(shared) > 0 {
			return bad("email from %s already starts “%s”. Remove it from one of them, or add a field (subject, words, To) to tell them apart",
				strings.Join(shared, ", "), o.Name)
		}
		return bad("“%s” already starts for the same email. Add a field (sender, subject, words, To) to tell them apart", o.Name)
	}
	return nil
}

type EmailWorkflow struct {
	ID, Name string
	Def      Definition
}

func EmailWorkflows(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, account int64) ([]EmailWorkflow, error) {
	rows, err := q.Query(ctx, `SELECT w.id::text, w.name, v.definition FROM workflows w
		JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.account_id = $1 AND w.deleted_at IS NULL AND v.definition ->> 'trigger' = 'email' ORDER BY w.created_at, w.id`, account)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (EmailWorkflow, error) {
		var w EmailWorkflow
		var def []byte
		err := row.Scan(&w.ID, &w.Name, &def)
		if err == nil {
			err = json.Unmarshal(def, &w.Def)
		}
		return w, err
	})
	out := list[:0]
	for _, w := range list {
		if w.Def.Email != nil {
			out = append(out, w)
		}
	}
	return out, err
}

// ownsHost refuses a host that is not account's.
func ownsHost(ctx context.Context, tx pgx.Tx, account int64, host string) error {
	var owns bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM host_keys WHERE host = $1 AND account_id = $2)", host, account).Scan(&owns); err != nil {
		return err
	}
	if !owns {
		return bad("host %s is not one of this account's hosts", host)
	}
	return nil
}

// hasFixedDirectory refuses host, another than d's, when d always works in a project host has not
// reported: a fixed project's directory is the workflow host's, and another host must have its own
// folder for it (repo_places.go).
func hasFixedDirectory(ctx context.Context, tx pgx.Tx, account int64, d Definition, host string) error {
	if d.Project.Mode != ProjectFixed {
		return nil
	}
	_, has, err := repoOn(ctx, tx, account, host, repoRef{d.Host, d.Project.Directory})
	if err != nil {
		return err
	}
	if !has {
		return bad("this workflow always works in %s, which host %s has not reported: run it on %s, or pick a host with that repository", d.Project.Directory, host, d.Host)
	}
	return nil
}

type run struct {
	yieldSetup                                   bool // this admission needs the locked setup booking, only valid in its transaction
	Waits                                        bool // eligible to give back its place if idle (runWaitsSQL)
	ContinuedRun                                 string
	Runtime                                      string // paseo (V1) or container (V2): workflow_runs.runtime
	MergeTarget                                  string // what a V2 run that pushes its work has it merged into (merge_branches.go); "" for one that does not
	ID, Host, Title, Input, Status, Repo, Branch string
	TaskSummary                                  string
	RequestedRepo                                string // explicit repo requested for the run; preserved across retries
	WorkflowID                                   string
	Account                                      int64
	Step                                         int
	WorkspaceID, ProjectAgent, Orchestrator      string
	ProjectCommand                               *string
	StartRetryAt                                 *time.Time
	ReconnectWaitDueAt                           *time.Time // when a retry waiting for its host to reconnect was first due
	StartRetries                                 int
	EstimatedMemory                              int64
	EstimatedMemorySource                        string // where EstimatedMemory came from, for queue reasons
	ProjectSelected                              bool
	StartedByHand                                bool   // Start now: it bypasses its host's queue until it has started
	HostChosen                                   bool   // started on a host other than its workflow's: its retries stay there
	HostAuto                                     bool   // host "auto": the queue places it on any eligible host with room
	FixedAction                                  string // a run that starts no agent (fixed_action.go): its kind, else ""
	WithoutEnvironment                           bool   // a V2 run started without its repository's environment
	HostNamed                                    *bool  // whether someone named Host (host_named); nil when unknown
	Scheduled                                    bool   // still linked to a schedule, including Run now
	AutomaticSchedule                            bool   // a slot fired, even if its schedule was later deleted
	AnswerExpected                               bool
	Name                                         string
	Priority                                     string // the effective priority snapshotted at creation: normal or immediate
	ParkCommand                                  *string
	ResumeQueuedAt                               *time.Time
	ResumePrompt                                 string
	ResumeOptions                                *hostclient.AgentArgs
	ResumeEventID                                *int64
	Def                                          Definition
	Recovery                                     *quotaRecovery
}

// estimate is the memory estimate r was charged and where it came from.
func (r run) estimate() memoryEstimate {
	return memoryEstimate{r.EstimatedMemory, r.EstimatedMemorySource}
}

// skipsQueue says r goes ahead of its host's queue and whatever the host's load, through project
// selection and start retries: it was started by hand (Start now), or its priority is immediate.
func (r run) skipsQueue() bool { return r.StartedByHand || r.Priority == PriorityImmediate }

// skipReason is the admission reason of a run that skips the queue (skipsQueue).
func (r run) skipReason() string {
	if r.StartedByHand {
		return "started by hand"
	}
	return "immediate priority"
}

func (r run) vars() Vars {
	return Vars{Run: r.ID, Input: r.Input, Repo: r.Repo, Branch: r.Branch, TaskSummary: r.TaskSummary, MergeTarget: r.MergeTarget}
}

const runSelect = `SELECT r.id::text, r.host, r.title, r.task_summary, r.input, r.status, r.repo, r.branch, r.requested_repo, r.account_id, r.step, r.workspace_id,
	r.project_agent_id, r.orchestrator_id, r.project_command::text, w.name, v.definition, r.start_retry_at, r.start_retries,
	r.estimated_memory_bytes, r.estimated_memory_source, r.project_selected, r.started_by_hand, r.answer_expected, r.priority, r.workflow_id::text, coalesce(r.continued_run_id::text,''), r.host_chosen,
	r.park_command::text, r.resume_queued_at, r.resume_prompt, r.resume_options, r.resume_event_id, r.host_auto, r.reconnect_wait_due_at, r.runtime,
	r.orchestrator_provider, r.orchestrator_model, r.orchestrator_thinking, r.host_named, r.orchestrator_model_group, r.schedule_id IS NOT NULL, r.automatic_schedule, r.without_environment, r.fixed_action, ` + runWaitsSQL + `, r.orchestrator_recovery, r.merge_target
	FROM workflow_runs r JOIN workflow_versions v USING (workflow_id, version) JOIN workflows w ON w.id = r.workflow_id `

func scanRun(row pgx.Row) (run, error) {
	var r run
	var def []byte
	var ov OrchestratorOverride
	err := row.Scan(&r.ID, &r.Host, &r.Title, &r.TaskSummary, &r.Input, &r.Status, &r.Repo, &r.Branch, &r.RequestedRepo, &r.Account, &r.Step, &r.WorkspaceID,
		&r.ProjectAgent, &r.Orchestrator, &r.ProjectCommand, &r.Name, &def, &r.StartRetryAt, &r.StartRetries, &r.EstimatedMemory, &r.EstimatedMemorySource, &r.ProjectSelected, &r.StartedByHand, &r.AnswerExpected, &r.Priority, &r.WorkflowID, &r.ContinuedRun, &r.HostChosen,
		&r.ParkCommand, &r.ResumeQueuedAt, &r.ResumePrompt, &r.ResumeOptions, &r.ResumeEventID, &r.HostAuto, &r.ReconnectWaitDueAt, &r.Runtime,
		&ov.Provider, &ov.Model, &ov.Thinking, &r.HostNamed, &ov.Group, &r.Scheduled, &r.AutomaticSchedule, &r.WithoutEnvironment, &r.FixedAction, &r.Waits, &r.Recovery, &r.MergeTarget)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	if err == nil {
		err = json.Unmarshal(def, &r.Def)
	}
	if err == nil {
		applyOrchestratorOverride(&r.Def, ov)
	}
	return r, err
}

func applyOrchestratorOverride(d *Definition, ov OrchestratorOverride) {
	if ov.IsZero() {
		return
	}
	if ov.Group != "" {
		d.Orchestrator = Orchestrator{ModelGroup: ov.Group, Instructions: d.Orchestrator.Instructions}
		return
	}
	d.Orchestrator.ModelGroup = ""
	if ov.Provider != "" && ov.Provider != d.Orchestrator.Provider {
		d.Orchestrator.ServiceTier = ""
		d.Orchestrator.Thinking = ""
	}
	if ov.Provider != "" {
		d.Orchestrator.Provider = ov.Provider
	}
	if ov.Model != "" {
		d.Orchestrator.Model = ov.Model
	}
	d.Orchestrator.Thinking = ov.Thinking
}

func (e *Engine) event(ctx context.Context, tx pgx.Tx, r run, kind string, step, to *int, text string) error {
	_, err := e.eventID(ctx, tx, r, kind, step, to, text)
	return err
}

// eventID is event, returning the new event's id (an ask's secret requests point at it).
func (e *Engine) eventID(ctx context.Context, tx pgx.Tx, r run, kind string, step, to *int, text string) (int64, error) {
	actor := apiActorFrom(ctx)
	host := hostActorFrom(ctx)
	var id int64
	tok := agentTokenActorFrom(ctx)
	if kind == "cancel" && actor.KeyID == "" && host.Host == "" && tok.TokenID == "" && audit.Caller(ctx) == nil {
		// Every cancel says who did it: with nobody named, the server did.
		ctx = audit.WithActor(ctx, audit.Actor{Kind: audit.ActorServer})
	}
	if err := tx.QueryRow(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step, text, api_key_id, mcp_token_id, actor_host, actor_agent_id, agent_token_id, caller)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13) RETURNING id`, r.ID, r.Account, e.Now(), kind, step, to, text, nullUUID(actor.KeyID), nullUUID(mcpActorFrom(ctx).TokenID), nullText(host.Host), nullText(actorAgentID(ctx)), nullUUID(tok.TokenID), audit.Caller(ctx)).Scan(&id); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID)); err != nil {
		return 0, err
	}
	return id, nil
}

func ptr(i int) *int { return &i }

type verifiedTreeKey struct{}

type verifiedTreeData struct {
	host    string
	dir     string
	path    string
	commit  string
	content string
}

func withVerifiedTree(ctx context.Context, vt *verifiedTreeData) context.Context {
	if vt == nil {
		return ctx
	}
	return context.WithValue(ctx, verifiedTreeKey{}, vt)
}

func verifiedTreeFrom(ctx context.Context) *verifiedTreeData {
	vt, _ := ctx.Value(verifiedTreeKey{}).(*verifiedTreeData)
	return vt
}

// prepareVerifiedTree fetches the authoritative Git outline file from the workflow's host before
// opening the run-creation transaction so no database locks are held during the host round-trip.
// It returns a Refusal (400) if the workflow uses project.treeSource and the input's commit/tree
// cannot be verified against Git on origin's default branch.
func (e *Engine) prepareVerifiedTree(ctx context.Context, account int64, workflowID, input, chosen string) (context.Context, error) {
	vt, err := e.verifiedTree(ctx, account, workflowID, input, chosen)
	if err != nil {
		return ctx, err
	}
	return withVerifiedTree(ctx, vt), nil
}

// verifiedTree is prepareVerifiedTree's check: the verified outline to attach to ctx, or nil when
// the workflow does not take its routes from Git.
func (e *Engine) verifiedTree(ctx context.Context, account int64, workflowID, input, chosen string) (*verifiedTreeData, error) {
	if !uuidRe.MatchString(workflowID) {
		return nil, nil // let startRunTx return ErrNotFound
	}
	if chosen != "" && !hostclient.ValidName(chosen) {
		return nil, bad("%q is not a host's name", chosen)
	}
	var defBytes []byte
	err := e.p.QueryRow(ctx, `SELECT v.definition FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $1 AND w.account_id = $2 AND w.deleted_at IS NULL`, workflowID, account).Scan(&defBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // let startRunTx return ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var d Definition
	if err := json.Unmarshal(defBytes, &d); err != nil {
		return nil, err
	}
	d = d.normalized()
	if d.Project.Mode != ProjectMap || d.Project.TreeSource == nil {
		return nil, nil
	}
	// Fast local validation before touching the host.
	hdr, err := parseRoutingHeader(input)
	if err != nil {
		return nil, err
	}
	if !hdr.hasTree || len(hdr.tree) == 0 {
		return nil, bad("mapped workflow with treeSource requires contract_tree in leading YAML frontmatter")
	}
	if !gitCommitSHARe.MatchString(hdr.commitSHA) {
		return nil, bad("mapped workflow with treeSource requires a 40-character hex outline_commit_sha in leading YAML frontmatter")
	}
	var host string
	if d.IsV2() {
		// A V2 run's container is placed later, on any container host: the outline is read now,
		// on a host of the account's with its checkout, and never reaches the container.
		if host, err = v2OutlineHost(ctx, e.p, account, d, chosen); err != nil {
			return nil, err
		}
	} else {
		if chosen == HostAuto {
			return nil, bad("host auto cannot place a mapped workflow whose routes come from Git (treeSource): name a host")
		}
		host = d.Host
		if chosen != "" && chosen != d.Host {
			host = chosen
		}
		if host == "" {
			return nil, bad("this workflow does not say which host it runs on: pick one in its editor, and save")
		}
	}
	var owns bool
	if err := e.p.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM host_keys WHERE host = $1 AND account_id = $2)", host, account).Scan(&owns); err != nil {
		return nil, err
	}
	if !owns {
		return nil, bad("host %s is not one of this account's hosts", host)
	}
	treeDir, hasRepo, err := repoOn(ctx, e.p, account, host, repoRef{d.Host, d.Project.TreeSource.Directory})
	if err != nil {
		return nil, err
	}
	if !hasRepo {
		none, err := reportsNoRepositories(ctx, e.p, host)
		if err != nil {
			return nil, err
		}
		if none {
			return nil, Refusal{HostNotReady: true}.saying("treeSource repository %s is not reported on host %s%s",
				d.Project.TreeSource.Directory, host, reportedReposHint("", nil))
		}
		return nil, bad("treeSource repository %s is not reported on host %s", d.Project.TreeSource.Directory, host)
	}
	content, err := e.fetchGitFileFromHost(ctx, host, treeDir, hdr.commitSHA, d.Project.TreeSource.Path)
	if err != nil {
		return nil, Refusal{HostNotReady: outlineReadRetryable(err)}.saying("could not verify contract_tree against Git (%s@%s): %s",
			d.Project.TreeSource.Path, hdr.commitSHA, err)
	}
	return &verifiedTreeData{
		host:    host,
		dir:     d.Project.TreeSource.Directory,
		path:    d.Project.TreeSource.Path,
		commit:  hdr.commitSHA,
		content: content,
	}, nil
}

// StartRun starts account's workflow with input on host, one of the account's ("": the one with
// the most room), and returns the run's id. A matched project starts its finder agent unless
// an explicit repository is given; a fixed or mapped one starts the orchestrator directly.
func (e *Engine) StartRun(ctx context.Context, account int64, workflowID, input, host string) (string, error) {
	return e.startRunWithRepo(ctx, account, workflowID, input, host, "", nil)
}

func (e *Engine) startRunWithRepo(ctx context.Context, account int64, workflowID, input, host, repo string, launch *launchSecretsContext) (string, error) {
	ctx, err := e.prepareVerifiedTree(ctx, account, workflowID, input, host)
	if err != nil {
		return "", err
	}
	ctx = e.checkSetupRepository(ctx, account, workflowID, input, repo)
	ctx, flushPushes := e.CollectPushes(ctx)
	var id string
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var err error
		id, err = e.startRunWithDepsAndSecretsTx(ctx, tx, account, workflowID, input, host, repo, time.Time{}, nil, launch)
		return err
	})
	if err == nil {
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
	}
	return id, err
}

// StartRunTx is StartRun in tx with no host named, for a request sent at requestedAt (zero: now).
func (e *Engine) StartRunTx(ctx context.Context, tx pgx.Tx, account int64, workflowID, input string, requestedAt time.Time) (string, error) {
	return e.startRunTx(ctx, tx, account, workflowID, input, "", requestedAt)
}

// StartRunWithOverrideTx starts a run in tx with an explicit orchestrator override persisted on workflow_runs.
func (e *Engine) StartRunWithOverrideTx(ctx context.Context, tx pgx.Tx, account int64, workflowID, input string, requestedAt time.Time, ov OrchestratorOverride) (string, error) {
	if !ov.IsZero() {
		ctx = WithOrchestratorOverride(ctx, ov)
	}
	return e.startRunTx(ctx, tx, account, workflowID, input, "", requestedAt)
}

type hostNamedKey struct{}

// withHostNamed says whether someone named the host a new run is started on (nil when unknown), when
// its caller chose it without being asked to: a retry goes where the failed run went.
func withHostNamed(ctx context.Context, named *bool) context.Context {
	return context.WithValue(ctx, hostNamedKey{}, named)
}

// hostNamed says whether a new run's maker named chosen, the host it asked for.
func hostNamed(ctx context.Context, chosen string) *bool {
	if v, ok := ctx.Value(hostNamedKey{}).(*bool); ok {
		return v
	}
	named := chosen != "" && chosen != HostAuto
	return &named
}

// opensHost says whether a new run started on chosen is placed like one on host auto: nobody named a
// host. One that waits on dependencies is placed when they are done, a retry goes where the failed run
// went, and a person who accepted a workflow's burst devbox gets that. A workflow set to a host that is
// not the account's, or never reported, is refused as before.
func opensHost(ctx context.Context, tx pgx.Tx, account int64, home, chosen string, deps bool) (bool, error) {
	if retryOf, _ := ctx.Value(retryOfKey{}).(string); chosen != "" || deps || retryOf != "" {
		return false, nil
	}
	if devboxAccepted(ctx) {
		if box, err := IsDevbox(ctx, tx, home); err != nil || box {
			return false, err
		}
	}
	if err := ownsHost(ctx, tx, account, home); err != nil {
		return false, err
	}
	var reported bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM hosts WHERE name = $1)", home).Scan(&reported); err != nil || reported {
		return reported, err
	}
	return false, fleet.ErrUnknownHost
}

// newRunRepo is host's own folder for dir, a repository named for a new run of d asked to run on
// chosen, and whether host has it: the directory of that name on the host someone chose, else
// whatever project the workflow's host knows by it (repo_places.go).
func newRunRepo(ctx context.Context, tx pgx.Tx, account int64, d Definition, host, chosen, dir string) (string, bool, error) {
	if host == chosen {
		return namedRepoOn(ctx, tx, account, host, d.Host, dir)
	}
	return repoOn(ctx, tx, account, host, repoRef{d.Host, dir})
}

type orchestratorOverrideKey struct{}

// WithOrchestratorOverride attaches an orchestrator override to ctx for StartRunTx.
func WithOrchestratorOverride(ctx context.Context, ov OrchestratorOverride) context.Context {
	if ov.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, orchestratorOverrideKey{}, ov)
}

func orchestratorOverrideFrom(ctx context.Context) OrchestratorOverride {
	ov, _ := ctx.Value(orchestratorOverrideKey{}).(OrchestratorOverride)
	return ov
}

// startRunTx is StartRunTx on chosen, a host of the account's ("": nobody named one).
func (e *Engine) startRunTx(ctx context.Context, tx pgx.Tx, account int64, workflowID, input, chosen string, requestedAt time.Time) (string, error) {
	return e.startRunWithDepsTx(ctx, tx, account, workflowID, input, chosen, "", requestedAt, nil)
}

func (e *Engine) startRunWithDepsTx(ctx context.Context, tx pgx.Tx, account int64, workflowID, input, chosen, explicitRepo string, requestedAt time.Time, deps []resolvedDep) (string, error) {
	return e.startRunWithDepsAndSecretsTx(ctx, tx, account, workflowID, input, chosen, explicitRepo, requestedAt, deps, nil)
}

func (e *Engine) startRunWithDepsAndSecretsTx(ctx context.Context, tx pgx.Tx, account int64, workflowID, input, chosen, explicitRepo string, requestedAt time.Time, deps []resolvedDep, launch *launchSecretsContext) (string, error) {
	ctx = withCPUReads(ctx)
	if chosen != "" && !hostclient.ValidName(chosen) {
		return "", bad("%q is not a host's name", chosen)
	}
	explicitRepo = strings.TrimSpace(explicitRepo)
	if strings.ContainsRune(explicitRepo, 0) {
		return "", bad("repo cannot contain a NUL character")
	}
	if err := agenttext.Validate(input); err != nil {
		return "", credentialRefusal(err)
	}
	if requestedAt.IsZero() {
		requestedAt = e.Now()
	}
	if strings.ContainsRune(input, 0) {
		return "", bad("input cannot contain a NUL character")
	}
	if strings.TrimSpace(input) == "" {
		return "", bad("a run needs input: what should be done")
	}
	if !uuidRe.MatchString(workflowID) {
		return "", ErrNotFound
	}
	var id, host string
	var onDevbox bool // a person put it on a burst devbox, warned
	err := func() error {
		version, d, deleted, err := lockForStart(ctx, tx, account, workflowID)
		if err != nil {
			return err
		}
		if deleted {
			return ErrNotFound
		}
		d = d.normalized()
		ov := orchestratorOverrideFrom(ctx)
		if !ov.IsZero() {
			applyOrchestratorOverride(&d, ov)
		}
		if err := checkDefinitionRuntime(d.Runtime); err != nil {
			return bad("%v", err)
		}
		runtime := d.EffectiveRuntime()
		if runtime == RuntimeContainer {
			id, err = e.startContainerRunTx(ctx, tx, account, workflowID, version, d, input, chosen, explicitRepo, requestedAt, deps, launch)
			return err
		}
		if err := e.refuseV1Run(d); err != nil {
			return err
		}
		if withoutEnvironmentFrom(ctx) {
			return bad("withoutEnvironment is for V2 runs: only those start with a repository's environment")
		}
		host = d.Host
		auto := chosen == HostAuto
		hostChosen := !auto && chosen != "" && chosen != d.Host
		if hostChosen {
			host = chosen
		}
		if host == "" {
			return bad("this workflow does not say which host it runs on: pick one in its editor, and save")
		}
		if explicitRepo != "" && d.Project.Mode == ProjectMap {
			return bad("mapped project workflows do not accept an explicit repo")
		}
		schedCtx := scheduledRunFrom(ctx)
		newRank := newRunQueueRank(d.EffectivePriority(), schedCtx.scheduleID, schedCtx.queuePriority)
		var placed, waits string // why it is on host, or waits there, when nobody named one
		if open, err := opensHost(ctx, tx, account, d.Host, chosen, len(deps) > 0); err != nil {
			return err
		} else if auto || open {
			// Placed: the connected, available host with the repository that has the most room.
			if host, placed, waits, err = e.placeNewRun(ctx, tx, account, d, workflowID, input, explicitRepo, d.EffectivePriority(), newRank.Tier, auto, len(deps) > 0); err != nil {
				return err
			}
		}
		if err := ownsHost(ctx, tx, account, host); err != nil {
			return err
		}
		// A burst devbox takes only a run that may go there (devbox_logins.go).
		if host, onDevbox, err = e.newRunHost(ctx, tx, account, workflowID, d, host, chosen, input, explicitRepo); err != nil {
			return err
		}
		hostChosen = host != d.Host
		named := hostNamed(ctx, chosen)
		if named != nil && *named && host != chosen && chosen != "" {
			named = nil // sent home from the burst devbox it was named for: nobody chose this host
		}
		title := explicitTitleFrom(ctx)
		if title == "" {
			title = taskName(input)
		}
		initialSummary := initialSummaryFrom(ctx)
		if initialSummary != "" {
			cleaned, err := CleanOptionalRunSummary(initialSummary)
			if err != nil {
				return err
			}
			initialSummary = cleaned
		}
		priority := d.EffectivePriority()
		answerExpected := apiActorFrom(ctx).KeyID == "" && (d.Trigger == TriggerEmail || d.Trigger == TriggerVoiceMemo)

		if len(deps) > 0 {
			// Dependent runs defer host repository/tree validation and capacity admission until
			// dependencies are satisfied, so they never fail prematurely or hold capacity slots.
			repo := ""
			selected := false
			switch d.Project.Mode {
			case ProjectFixed:
				if repo, _, err = repoOn(ctx, tx, account, host, repoRef{d.Host, d.Project.Directory}); err != nil {
					return err
				}
				selected = true
			case ProjectMatch:
				if explicitRepo != "" {
					if explicitRepo, _, err = newRunRepo(ctx, tx, account, d, host, chosen, explicitRepo); err != nil {
						return err
					}
					repo = explicitRepo
				}
			}
			estimate, err := repositoryMemory(ctx, tx, account, host, workflowID, repo, selected)
			if err != nil {
				return err
			}
			now := e.Now()
			if err := tx.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, task_summary, input, status, queue_reason, created_at, updated_at,
				repo, requested_repo, project_selected, estimated_memory_bytes, queued_at_creation, requested_at, answer_expected, priority, host_chosen, host_auto,
				estimated_memory_source, runtime, orchestrator_provider, orchestrator_model, orchestrator_thinking, schedule_id, queue_priority_reason, host_named, orchestrator_model_group, automatic_schedule)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, '', $9, $9, $10, $11, $12, $13, false, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28) RETURNING id::text`,
				account, workflowID, version, host, title, initialSummary, input, WaitingDependency, now, repo, explicitRepo, selected, estimate.Bytes, requestedAt, answerExpected, priority, hostChosen, auto,
				estimate.Source, runtime, ov.Provider, ov.Model, ov.Thinking, nullUUID(schedCtx.scheduleID), newRank.Reason, named, ov.Group, schedCtx.automatic).Scan(&id); err != nil {
				return err
			}
			if err := insertRunDependenciesTx(ctx, tx, account, id, deps, now); err != nil {
				return err
			}
			r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", id))
			if err != nil {
				return err
			}
			if err := e.event(ctx, tx, r, "started", nil, nil, input); err != nil {
				return err
			}
			if err := holdToGateReviews(ctx, tx, r); err != nil {
				return err
			}
			if err := e.applyStandingInputsTx(ctx, tx, r); err != nil {
				return err
			}
			if err := e.insertLaunchSecretsTx(ctx, tx, r, launch); err != nil {
				return err
			}
			if err := linkOriginTx(ctx, tx, r); err != nil {
				return err
			}
			if err := e.markDevboxStart(ctx, tx, r.ID, onDevbox); err != nil {
				return err
			}
			ev, err := evaluateRunDependenciesTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if len(ev.blocked) > 0 {
				return e.markRunDependencyBlockedTx(ctx, tx, r, formatBlockedDepsReason(ev.blocked))
			}
			if ev.allSatisfied {
				// Leave in waiting_dependency so post-commit ReconcileDependencies can perform
				// any out-of-transaction host validation (e.g. map-mode treeSource) before release.
				return nil
			}
			return e.event(ctx, tx, r, "waiting_dependency", nil, nil, formatWaitingDepsSummary(ev.waiting))
		}

		if hostChosen {
			if err := hasFixedDirectory(ctx, tx, account, d, host); err != nil {
				return err
			}
		}
		repo := ""
		selected := false
		switch d.Project.Mode {
		case ProjectMatch:
			if explicitRepo != "" {
				local, has, err := newRunRepo(ctx, tx, account, d, host, chosen, explicitRepo)
				if err != nil {
					return err
				}
				if !has {
					hint, err := ReportedReposHint(ctx, tx, host, explicitRepo)
					if err != nil {
						return err
					}
					return bad("requested repository %s is not reported on host %s%s", explicitRepo, host, hint)
				}
				selected = true
				explicitRepo = local
				repo = local
			} else if prefixRepo := extractRequestedRepoPrefix(input); prefixRepo != "" {
				local, has, err := newRunRepo(ctx, tx, account, d, host, chosen, prefixRepo)
				if err != nil {
					return err
				}
				if has {
					selected = true
					repo = local
				}
			}
		case ProjectFixed:
			selected = true
			if repo, _, err = repoOn(ctx, tx, account, host, repoRef{d.Host, d.Project.Directory}); err != nil {
				return err
			}
		case ProjectMap:
			var verifiedOutline, verifiedCommit string
			if d.Project.TreeSource != nil {
				_, hasTreeRepo, err := repoOn(ctx, tx, account, host, repoRef{d.Host, d.Project.TreeSource.Directory})
				if err != nil {
					return err
				}
				if !hasTreeRepo {
					return bad("treeSource repository %s is not reported on host %s", d.Project.TreeSource.Directory, host)
				}
				vt := verifiedTreeFrom(ctx)
				if vt == nil || vt.host != host || vt.dir != d.Project.TreeSource.Directory || vt.path != d.Project.TreeSource.Path {
					return bad("verified Git outline is required for mapped workflow treeSource")
				}
				verifiedOutline = vt.content
				verifiedCommit = vt.commit
			}
			route, err := ResolveProjectRoute(d.Project.Routes, d.Project.TreeSource, input, verifiedOutline, verifiedCommit)
			if err != nil {
				return err
			}
			local, has, err := repoOn(ctx, tx, account, host, repoRef{d.Host, route.Directory})
			if err != nil {
				return err
			}
			if !has {
				return bad("mapped repository %s is not reported on host %s", route.Directory, host)
			}
			selected = true
			repo = local
		}
		if err := lockQueue(ctx, tx, host); err != nil {
			return err
		}
		estimate, err := repositoryMemory(ctx, tx, account, host, workflowID, repo, selected)
		if err != nil {
			return err
		}
		// Not even immediate priority starts a run on a host that cannot run its plan's models.
		why, err := catalogReason(ctx, tx, host, d.modelNeeds(account, !selected))
		if err != nil {
			return err
		}
		var admitReason string
		var yieldSetup bool
		switch {
		case why != "": // queued, saying why
		case priority != PriorityImmediate: // immediate skips normal queue thresholds
			why, admitReason, yieldSetup, err = e.roomDecision(ctx, tx, host, "", workflowID, repo, estimate, newRank.Tier)
		default: // but not an away host or hard per-host headroom/concurrency overrides
			why, yieldSetup, err = e.roomImmediate(ctx, tx, host, "", workflowID, repo, estimate)
			if why == "" {
				admitReason = "immediate priority"
			}
		}
		if err != nil {
			return err
		}
		status := FindingProject
		if why != "" {
			status = Queued
			admitReason = ""
			why += waits
		} else {
			admitReason = cmp.Or(admitReason, "normal")
			if placed != "" {
				admitReason += "; " + placed
			}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, task_summary, input, status, queue_reason, admission_reason, created_at, updated_at,
			repo, requested_repo, project_selected, estimated_memory_bytes, queued_at_creation, requested_at, answer_expected, priority, host_chosen, host_auto,
			estimated_memory_source, runtime, orchestrator_provider, orchestrator_model, orchestrator_thinking, schedule_id, queue_priority_reason, host_named, orchestrator_model_group, automatic_schedule)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31) RETURNING id::text`, account, workflowID, version, host, title, initialSummary, input,
			status, why, admitReason, e.Now(), repo, explicitRepo, selected, estimate.Bytes, why != "", requestedAt, answerExpected, priority, hostChosen, auto, estimate.Source, runtime, ov.Provider, ov.Model, ov.Thinking, nullUUID(schedCtx.scheduleID), newRank.Reason, named, ov.Group, schedCtx.automatic).Scan(&id); err != nil { // now, holding the lock: the queue's order is the order decided
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", id))
		if err != nil {
			return err
		}
		if err := e.event(ctx, tx, r, "started", nil, nil, input); err != nil {
			return err
		}
		if err := holdToGateReviews(ctx, tx, r); err != nil {
			return err
		}
		if err := e.applyStandingInputsTx(ctx, tx, r); err != nil {
			return err
		}
		if err := e.insertLaunchSecretsTx(ctx, tx, r, launch); err != nil {
			return err
		}
		if err := linkOriginTx(ctx, tx, r); err != nil {
			return err
		}
		if err := e.markDevboxStart(ctx, tx, r.ID, onDevbox); err != nil {
			return err
		}
		if selected {
			if err := e.recordProject(ctx, tx, r, repo); err != nil {
				return err
			}
		}
		if why != "" {
			return e.event(ctx, tx, r, "queued", nil, nil, why)
		}
		e.logAdmissionStage(r.ID, r.Host, "start", admitReason)
		e.recordAdmitted(ctx, tx, r.ID)
		r.yieldSetup = yieldSetup
		return e.launch(ctx, tx, r)
	}()
	if errors.Is(err, fleet.ErrUnknownHost) {
		return "", bad("host %s has not reported yet", host)
	}
	if err == nil && id != "" {
		if ownerBotID, ownerBotSlug := ownerBotFrom(ctx); ownerBotID != "" || ownerBotSlug != "" {
			if _, uerr := tx.Exec(ctx, `UPDATE workflow_runs SET owner_bot_id = NULLIF($2, '')::uuid, owner_bot_slug = $3 WHERE id = $1`,
				id, ownerBotID, ownerBotSlug); uerr != nil {
				return "", uerr
			}
		}
	}
	return id, err
}

// launch starts run r: its project finder, or for a fixed project the orchestrator at once. It
// records when (launched_at) and the command that starts it (launch_command), which reserve the
// run's footprint in its host's projected load until the host has carried it out (queue.go).
func (e *Engine) launch(ctx context.Context, tx pgx.Tx, r run) error {
	_, err := e.startAttempt(ctx, tx, r, func(start pgx.Tx) error {
		if err := checkWorkflowProviders(ctx, start, r.Def, !r.ProjectSelected); err != nil {
			return err
		}
		if err := e.startFirst(ctx, start, r); err != nil {
			return err
		}
		if err := e.claimSetupMemory(ctx, start, r); err != nil {
			return err
		}
		_, err := start.Exec(ctx, "UPDATE workflow_runs SET launched_at = $2, launch_command = pending_command WHERE id = $1", r.ID, e.Now())
		return err
	})
	return err
}

// Check both startup roles before starting either. Fixed projects and runs with an explicit
// repository already selected have no finder.
func checkWorkflowProviders(ctx context.Context, tx pgx.Tx, d Definition, needFinder bool) error {
	disabled, err := fleet.DisabledProviders(ctx, tx)
	if err != nil {
		return err
	}
	var providers []string // a model group offers no disabled provider
	if d.IsDirect() {
		if b := d.directBuilderModel(); GroupRef(b.ModelGroup) == "" {
			providers = append(providers, b.Provider)
		}
		if rv := d.directReviewerModel(); GroupRef(rv.ModelGroup) == "" {
			providers = append(providers, rv.Provider)
		}
	} else if GroupRef(d.Orchestrator.ModelGroup) == "" {
		providers = append(providers, d.Orchestrator.Provider)
	}
	if d.Project.Mode == ProjectMatch && needFinder && GroupRef(d.Project.ModelGroup) == "" {
		providers = append(providers, d.Project.Provider)
	}
	for _, provider := range providers {
		if err := fleet.CheckProvider(disabled, provider); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) startFirst(ctx context.Context, tx pgx.Tx, r run) error {
	if r.ContinuedRun != "" && r.Orchestrator != "" {
		return e.startEmailContinuation(ctx, tx, r)
	}
	if r.ProjectSelected {
		return e.startOrchestrator(ctx, tx, r, r.Repo)
	}
	return e.startFinder(ctx, tx, r)
}

// startFinder queues r's project finder: on its host, or in its container for a V2 run.
func (e *Engine) startFinder(ctx context.Context, tx pgx.Tx, r run) error {
	args, err := e.projectStartArgs(ctx, tx, r)
	if err != nil {
		return err
	}
	c, err := e.enqueueAgentCmd(ctx, tx, r, hostclient.CreateAgentKind, args, commandTTL)
	if err != nil {
		return credentialRefusal(err)
	}
	_, err = tx.Exec(ctx, "UPDATE workflow_runs SET status = $2, pending_command = $3, project_command = $3, updated_at = $4 WHERE id = $1",
		r.ID, FindingProject, c.ID, e.Now())
	return err
}

// repositories lists host's git repositories, including registered projects without workspaces and workspace roots as fallback.
func repositories(ctx context.Context, q repoQuerier, host string) ([]string, error) {
	rows, err := q.Query(ctx, "SELECT DISTINCT directory FROM host_repositories WHERE host = $1 ORDER BY 1", host)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Rebuild starts from the run's unresolved input. Reusing commands.args would both
// replay a stale repository catalog and try to resolve already-delivered images twice.
func (e *Engine) projectStartArgs(ctx context.Context, tx pgx.Tx, r run) (json.RawMessage, error) {
	container := r.Runtime == RuntimeContainer
	var repos []string
	var err error
	if container {
		repos, err = containerRepos(ctx, tx, r.Account) // repository URLs: the container clones the one it picks
	} else {
		repos, err = repositories(ctx, tx, r.Host)
	}
	if err != nil {
		return nil, err
	}
	input := r.Input
	if outcomes, oerr := loadDependencyOutcomes(ctx, tx, r.ID); oerr == nil && len(outcomes) > 0 {
		input = strings.TrimSpace(input) + "\n\n" + formatDependencyContext(outcomes)
	}
	// Match the prompt to the runtime that supplied the catalog, including on restart.
	r.Def.Runtime = r.Runtime
	prompt, err := ProjectPrompt(r.ID, r.Def, input, repos)
	if err != nil {
		return nil, credentialRefusal(err)
	}
	p, err := e.startModel(ctx, tx, r, roleProjectFinder)
	if err != nil {
		return nil, err
	}
	login, cwd := "", containerHome // a V2 run's agents use the gateway's logins
	if !container {
		cwd = "~"
		if login, err = plans.BrokerLogin(ctx, tx, r.Host, p.Provider); err != nil {
			return nil, err
		}
	}
	return json.Marshal(hostclient.CreateAgentArgs{Cwd: cwd, Provider: p.Provider, Model: p.Model, Thinking: p.Thinking,
		ServiceTier: p.ServiceTier, Mode: agentMode(p.Provider), Title: agentTitle("Find the project", r.Name, r.Title), Prompt: prompt,
		Labels: map[string]string{"intelligence.run": r.ID, "intelligence.role": "project"}, Login: login})
}

// admittedPDW is the PDW access the secret broker gave a V2 run as its container was admitted, which
// is before its orchestrator starts: none when it asked for none of the account's (no PDW set up, or
// no broker answered), "" when it was not recorded. One admitted waiting for the owner's approval has
// none if they denied it since, and is still waiting (awaiting) until they approve it.
func admittedPDW(ctx context.Context, tx pgx.Tx, run string) (access string, awaiting bool, err error) {
	err = tx.QueryRow(ctx, `SELECT CASE WHEN sr.admitted_awaiting AND a.status = 'denied' THEN 'none' ELSE coalesce(sr.admitted_access, '') END,
			sr.admitted_awaiting AND coalesce(a.status, 'pending') = 'pending'
		FROM secret_requests sr
		JOIN secret_catalog c ON c.account_id = sr.account_id AND c.name = sr.name AND c.engine = 'pdw'
		LEFT JOIN secret_approvals a ON a.catalog_id = c.id AND a.run_id = sr.run_id AND a.scope = 'per_run'
		WHERE sr.run_id = $1::uuid`, run).Scan(&access, &awaiting)
	if errors.Is(err, pgx.ErrNoRows) {
		return PDWNone, false, nil
	}
	return access, awaiting, err
}

// Build the same contract at startup and after an in-place handoff.
func (e *Engine) orchestratorPrompt(ctx context.Context, tx pgx.Tx, r run, start int, handoff string) (string, bool, error) {
	d, err := e.fillModels(ctx, tx, r, start)
	if err != nil {
		return "", false, err
	}
	v, err := e.runVars(ctx, tx, r)
	if err != nil {
		return "", false, err
	}
	if outcomes, oerr := loadDependencyOutcomes(ctx, tx, r.ID); oerr == nil && len(outcomes) > 0 {
		v.Dependencies = formatDependencyContext(outcomes)
	}
	if sec, serr := e.loadLaunchSecretsSection(ctx, tx, r); serr != nil {
		return "", false, serr
	} else if sec != "" {
		v.LaunchSecrets = sec
	}
	v.StartStep = start
	v.WithoutEnvironment = r.WithoutEnvironment
	if r.Runtime != RuntimeContainer {
		if v.OnDevbox, err = IsDevbox(ctx, tx, r.Host); err != nil {
			return "", false, err
		}
		if v.OnDevbox {
			if v.DevboxPDW, err = hostReadsPDW(ctx, tx, r.Host, e.Now()); err != nil {
				return "", false, err
			}
		}
	} else if v.PDWAccess, v.PDWAwaiting, err = admittedPDW(ctx, tx, r.ID); err != nil {
		return "", false, err
	}
	if d.Trigger == TriggerEmail || d.Trigger == TriggerVoiceMemo {
		live, err := liveRuns(ctx, tx, r.Account, r.ID)
		if err != nil {
			return "", false, err
		}
		v.Live = &live
	}
	var rescheduled bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM workflow_run_host_moves WHERE run_id = $1 AND kind = 'reschedule'
	)`, r.ID).Scan(&rescheduled); err != nil {
		return "", false, err
	}
	if rescheduled {
		if r.Step >= 0 && r.Step < len(d.Steps) {
			v.StartStep = r.Step
		}
		resumeCtx, err := loadRescheduledResumeContext(ctx, tx, r, d)
		if err != nil {
			return "", false, err
		}
		v.ResumeContext = resumeCtx
	}
	if lost, err := replacesLost(ctx, tx, r); err != nil {
		return "", false, err
	} else if lost {
		if r.Step >= 0 && r.Step < len(d.Steps) {
			v.StartStep = r.Step
		}
		if v.ResumeContext, err = e.lostContext(ctx, tx, r, d); err != nil {
			return "", false, err
		}
	}
	v.ResumeContext += handoff
	prompt, err := OrchestratorPrompt(r.Name, d, v)
	if err != nil {
		return "", false, credentialRefusal(err)
	}
	return prompt, rescheduled, nil
}

func (e *Engine) orchestratorStartArgs(ctx context.Context, tx pgx.Tx, r run) (json.RawMessage, error) {
	if len(r.Def.Steps) == 0 {
		return nil, errors.New("cannot start an orchestrator without workflow steps")
	}
	// A V2 run's orchestrator also starts again in each new container generation (a restore after
	// Resume, a lost host, a restarted container): it goes on from the step the run is on, with
	// that step's models filled. A V1 run starts at step 0 unless rescheduled (below).
	start := 0
	if r.Runtime == RuntimeContainer && r.Step >= 0 && r.Step < len(r.Def.Steps) {
		start = r.Step
	}
	// Before the step's own models: what it gets ends the run's wait for one.
	var o launchModel
	if r.ContinuedRun == "" || r.Orchestrator == "" { // else its orchestrator goes on as it is
		var err error
		if o, err = e.startModel(ctx, tx, r, roleOrchestrator); err != nil {
			return nil, err
		}
	}
	prompt, rescheduled, err := e.orchestratorPrompt(ctx, tx, r, start, "")
	if err != nil {
		return nil, err
	}
	wsTitle, _ := runNames(r.ID, r.Name, r.Title)
	lost, err := replacesLost(ctx, tx, r)
	if err != nil {
		return nil, err
	}
	login := "" // a V2 run's agents use the gateway's logins
	if r.Runtime != RuntimeContainer {
		if login, err = plans.BrokerLogin(ctx, tx, r.Host, o.Provider); err != nil {
			return nil, err
		}
	}
	agent := &hostclient.CreateAgentArgs{Provider: o.Provider, Model: o.Model, Thinking: o.Thinking, ServiceTier: o.ServiceTier, Mode: agentMode(o.Provider),
		Title: agentTitle("Orchestrator", r.Name, r.Title), Prompt: prompt,
		Labels: map[string]string{"intelligence.run": r.ID, "intelligence.role": "orchestrator"}, Login: login}
	if r.AutomaticSchedule && len(r.Def.Steps) == 1 {
		agent.Labels[hostclient.SingleStepScheduleLabel] = "true"
	}
	ws := hostclient.CreateWorkspaceArgs{Cwd: "~", Title: wsTitle, Agent: agent}
	if r.Runtime == RuntimeContainer {
		// The container's checkout is already on the run's branch: no worktree.
		return json.Marshal(hostclient.CreateWorkspaceArgs{Cwd: containerWorkDir(r.Repo), Title: wsTitle, Agent: agent})
	}
	if r.Repo != "" {
		attempt := worktreeAttemptFromBranch(r.Branch, r.ID)
		slug := worktreeSlug(r.ID, r.Name, r.Title, attempt)
		var handover *hostclient.Handover
		base := ""
		if rescheduled && !lost && r.Branch != "" { // a lost agent's branch is on this host already
			if handover, base, err = handoverForStart(ctx, tx, r); err != nil {
				return nil, err
			}
		}
		ws = hostclient.CreateWorkspaceArgs{Cwd: r.Repo, Worktree: true, Branch: r.Branch, Base: base, Handover: handover, WorktreeSlug: slug, Title: wsTitle, Agent: agent}
	}
	return json.Marshal(ws)
}

// startOrchestrator records r's project (repo, or "" for none) and queues the workspace with the
// orchestrator in it: a worktree of repo on the run's branch, or the home directory.
func (e *Engine) startOrchestrator(ctx context.Context, tx pgx.Tx, r run, repo string) error {
	r.Repo = repo
	// A run started before clean titles has its raw first line; upgrade that to taskName while
	// preserving an explicit title (such as one supplied via POST /api/workflow-api/runs).
	if r.Title == "" || r.Title == firstLine(r.Input) {
		r.Title = taskName(r.Input)
	}
	wsTitle, branch := runNames(r.ID, r.Name, r.Title)
	if repo != "" && r.Branch == "" {
		r.Branch = branch
	}
	args, err := e.orchestratorStartArgs(ctx, tx, r)
	if err != nil {
		return err
	}
	c, err := e.enqueueAgentCmd(ctx, tx, r, hostclient.CreateWorkspaceKind, args, commandTTL)
	if err != nil {
		return credentialRefusal(err)
	}
	if err := e.carriedByStart(ctx, tx, r, c.ID); err != nil {
		return err
	}
	if err := e.recordProject(ctx, tx, r, repo); err != nil {
		return err
	}
	// the workspace becomes the command that starts the run (launch_command): a run whose finder ran
	// keeps its place in its host's projected load until the host has made its orchestrator too
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, repo = $3, branch = $4, workspace_title = $5, pending_command = $6, launch_command = $6, updated_at = $7,
		start_retries = CASE WHEN runtime = 'container' THEN start_retries ELSE 0 END, start_retry_at=NULL, start_retry_queued=false, reconnect_wait_due_at=NULL, error='',
		title = $8 WHERE id = $1`, r.ID, StartingOrchestrator, repo, r.Branch, wsTitle, c.ID, e.Now(), r.Title)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
	return err
}

// The selection event precedes any capacity wait. Legacy queued selections may
// lack it, so launch also calls this without duplicating a recorded choice.
func (e *Engine) recordProject(ctx context.Context, tx pgx.Tx, r run, repo string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_events (run_id,account_id,at,kind,text)
		SELECT $1,$2,$3,'project',$4 WHERE NOT EXISTS
		(SELECT 1 FROM workflow_run_events WHERE run_id=$1 AND kind='project')`, r.ID, r.Account, e.Now(), orNone(repo)); err != nil {
		return err
	}
	if repo != "" {
		r.Repo = repo
		return e.applyStandingInputsTx(ctx, tx, r)
	}
	return nil
}

// CommandUpdated follows a host's update to a command a run waits on: the finder or the
// orchestrator started (or not).
func (e *Engine) CommandUpdated(ctx context.Context, commandID string) error {
	c, err := e.reg.Command(ctx, commandID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || !c.Finished() {
		return err
	}
	if c.Kind == hostclient.MergeQueueReleaseKind {
		return e.trainCommandDone(ctx, c)
	}
	var res hostclient.CommandResult
	if len(c.Result) > 0 {
		_ = json.Unmarshal(c.Result, &res)
	}
	if err := e.recordContainerTranscripts(ctx, c, res); err != nil { // container_runs.go
		return err
	}
	if c.Kind == hostclient.RunContainerRemoveKind {
		if err := scheduler.RecordCleanupResult(ctx, e.p, c, res, e.Now()); err != nil {
			return err
		}
	}
	if c.Kind == hostclient.DevboxSaveBranchKind {
		e.reconcileDevboxReturnsBestEffort(ctx) // devbox_return.go: a run may wait for this save to go home
		return nil
	}
	if c.Kind == hostclient.FixedActionKind {
		return e.fixedActionCommandUpdated(ctx, c, res) // fixed_action.go
	}
	if c.Kind == hostclient.StopRunAgentsKind {
		return e.runAgentsStopped(ctx, c, res) // stop_agents.go
	}
	if c.Kind == hostclient.RunContainerGateKind {
		return e.gateCommandUpdated(ctx, c, res) // gates.go: no run waits on it as its pending command
	}
	if c.Kind == hostclient.RunContainerLandKind {
		return e.landCommandUpdated(ctx, c, res) // land.go
	}
	if c.Kind == hostclient.RunContainerTrainKind {
		return e.finishContainerTrain(ctx, c, res) // container_trains.go
	}
	if c.Kind == hostclient.MergeQueuePlanKind {
		return e.finishPlan(ctx, c) // merge_queue.go
	}
	if c.Kind == hostclient.RunContainerVerifyKind {
		return e.verifyCommandUpdated(ctx, c, res) // verify.go
	}
	if c.Kind == hostclient.RunContainerDirectTurnKind {
		return e.directTurnCommandUpdated(ctx, c, res) // direct_coding.go
	}
	if c.Kind == hostclient.RunContainerDirectCheckKind {
		return e.directCheckCommandUpdated(ctx, c, res) // direct_coding.go
	}
	if c.Kind == hostclient.RunContainerMergePushKind {
		return e.directMergePushCommandUpdated(ctx, c, res) // direct_coding.go
	}
	if c.Kind == hostclient.RunContainerCheckpointKind {
		if err := e.recordEnvironmentChange(ctx, c, res); err != nil { // signoff_environment.go
			return err
		}
		// A direct V2 coding run's risk sign-off may wait on the change this checkpoint read.
		handled, err := e.directSignoffChangeRead(ctx, c, res)
		if handled || err != nil {
			return err
		}
		// A V2 run's sign-off may wait on the change this checkpoint read.
		handled, err = e.signoffChangeRead(ctx, c, res)
		if handled && err == nil {
			e.reconcileDependenciesBestEffort(ctx)
		}
		if handled || err != nil {
			return err
		}
	}
	if c.Status != hostclient.CommandSucceeded { // its retry may leave a host that is away
		if ctx, err = e.withUsualRoom(ctx, "WHERE r.pending_command = $1", commandID, func(tx pgx.Tx, r run) (bool, error) {
			return e.awayRetryMayMove(ctx, tx, r, e.Now())
		}); err != nil {
			return err
		}
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	ctx, flushEnded := e.collectEndedRuns(ctx)
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		// A refused provider goes on the host's row (recordProviderRefusal). A report holds that row while it
		// locks the host's open runs, so it comes before the run.
		if c.Status != hostclient.CommandSucceeded && missingProvider(c.Error) != "" {
			if _, err := tx.Exec(ctx, "SELECT 1 FROM hosts WHERE name = $1 FOR NO KEY UPDATE", c.Host); err != nil {
				return err
			}
		}
		// Queue admission and retry eligibility share this lock. Take it
		// before the run row, in the same order as startNext.
		if err := lockQueue(ctx, tx, c.Host); err != nil {
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.pending_command = $1 FOR UPDATE OF r", commandID))
		if errors.Is(err, ErrNotFound) {
			if c.Kind == hostclient.ContinueEmailKind || c.Kind == hostclient.SendMessageKind {
				return e.lateAgentResult(ctx, tx, c, res) // continuation_results.go
			}
			return e.stopLateStart(ctx, tx, c, res) // stop_agents.go
		}
		if err != nil {
			return err
		}
		at := e.Now()
		if r.Runtime == RuntimeContainer {
			return e.containerCommandUpdated(ctx, tx, r, c, res)
		}
		if c.Kind == hostclient.ContinueEmailKind {
			return e.emailContinued(ctx, tx, r, c, res)
		}
		var rescheduled bool
		if r.Status == StartingOrchestrator && c.Kind == hostclient.CreateWorkspaceKind {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (
				SELECT 1 FROM workflow_run_host_moves WHERE run_id = $1 AND kind = 'reschedule'
			)`, r.ID).Scan(&rescheduled); err != nil {
				return err
			}
		}
		if r.Status == StartingOrchestrator && c.Kind == hostclient.CreateWorkspaceKind && res.WorktreeBaseFallback {
			fallbackMsg := "Could not resolve or fetch origin's default branch. Using Paseo's usual worktree base."
			// Retry reconciliation may process the same finished command again.
			_, err := tx.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, text)
				SELECT $1, $2, $3, 'worktree_base_fallback', $4 WHERE NOT EXISTS
				(SELECT 1 FROM workflow_run_events WHERE run_id=$1 AND kind='worktree_base_fallback')`,
				r.ID, r.Account, at, fallbackMsg)
			if err != nil {
				return err
			}
		}
		unconfirmed := false
		if rescheduled && c.Status == hostclient.CommandSucceeded {
			ok, err := collectHandover(ctx, tx, r, res.HandoverHead, at)
			if err != nil {
				return err
			}
			if unconfirmed = !ok; unconfirmed {
				c.Error = r.Host + " did not confirm that the worktree has the run's saved work"
			}
		}
		if c.Status != hostclient.CommandSucceeded || unconfirmed {
			what := "could not start the project finder"
			if r.Status == StartingOrchestrator {
				what = "could not start the orchestrator"
			}
			msg := what + ": " + c.Error
			if res.WorkspaceID == "" {
				res.WorkspaceID = r.WorkspaceID
			}
			if (r.Status == FindingProject || r.Status == StartingOrchestrator) && !unconfirmed {
				var handled bool
				if provider := missingProvider(c.Error); provider != "" {
					// The host lacks the provider: permanent there, never retried.
					var refused string
					if handled, refused, err = e.providerRefused(ctx, tx, r, provider, what, c.Error, res.WorkspaceID, at); refused != "" {
						msg = refused
					} else if !handled && err == nil { // its model group has another model for the host
						handled, msg, err = e.retryStart(ctx, tx, r, c, msg, res.WorkspaceID, at)
					}
				} else {
					handled, msg, err = e.retryStart(ctx, tx, r, c, msg, res.WorkspaceID, at)
				}
				if handled || err != nil {
					return err
				}
			}
			if rescheduled {
				note, err := savedWorkNote(ctx, tx, r.ID)
				if err != nil {
					return err
				}
				msg = strings.TrimSpace(msg + ". " + note)
			}
			if err := e.event(ctx, tx, r, "error", nil, nil, msg); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, error = $3, pending_command = NULL, start_retry_at=NULL, start_retry_queued=false, workspace_id = $4,
				updated_at = $5, finished_at = $5 WHERE id = $1`, r.ID, Failed, msg, res.WorkspaceID, at)
			if err != nil {
				return err
			}
			if err := e.recordFailureAlert(ctx, tx, r, msg); err != nil {
				return err
			}
			noteEndedRun(ctx, r, Failed)
			r.WorkspaceID, r.Orchestrator = res.WorkspaceID, res.AgentID
			return e.archiveRun(ctx, tx, r)
		}
		if r.Status == FindingProject {
			if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET project_agent_id = $2, pending_command = NULL, error='', start_retries=0, start_retry_at=NULL, start_retry_queued=false, updated_at = $3 WHERE id = $1",
				r.ID, res.AgentID, at); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
			return err
		}
		lost, err := replacesLost(ctx, tx, r)
		if err != nil {
			return err
		}
		if err := e.event(ctx, tx, r, "workspace", nil, nil, res.AgentID); err != nil {
			return err
		}
		nextStep := 0
		if (rescheduled || lost) && r.Step >= 0 && r.Step < len(r.Def.Steps) {
			nextStep = r.Step
		}
		// A run approved before its move is still approved at the same commit, and waits again on
		// what its approval is held for (moved_approval.go).
		status := Running
		if rescheduled && !lost {
			approval, err := approvalAfterMove(ctx, tx, r)
			if err != nil {
				return err
			}
			switch {
			case approval == nil:
			case approval.ended != "":
				if err := e.endMovedApproval(ctx, tx, r, *approval); err != nil {
					return err
				}
			case approval.waits:
				status = Waiting
			}
		}
		_, err = tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, step = $3, workspace_id = $4, orchestrator_id = $5,
			pending_command = NULL, resume_prompt = '', resume_event_id = NULL, error='', start_retry_at=NULL, start_retry_queued=false, updated_at = $6 WHERE id = $1`,
			r.ID, status, nextStep, res.WorkspaceID, res.AgentID, at)
		if err != nil {
			return err
		}
		r.Status, r.Step, r.WorkspaceID, r.Orchestrator = status, nextStep, res.WorkspaceID, res.AgentID
		if err := e.deliverQueuedInputs(ctx, tx, r, nil); err != nil || status != Waiting {
			return err
		}
		if err := e.refreshActivity(ctx, tx, r); err != nil {
			return err
		}
		return e.parkRun(ctx, tx, r) // once its first turn, which only reads this, is over
	})
	if err == nil {
		flushEnded()
		e.sendFailureAlertsBestEffort(ctx)
		e.reconcileDependenciesBestEffort(ctx)
		flushPushes()
	}
	return err
}

// Move is what `intelligence workflow` asks of a run.
type Move struct {
	Train     bool   `json:"train,omitempty"`     // explicit land handover, never inferred from a sign-off
	Move      string `json:"move"`                // summarize, status, project, next, skip, back, ask, done, fail, claim, steer
	Directory string `json:"directory,omitempty"` // project: a repository, or "none"
	Step      string `json:"step,omitempty"`      // back: the step's id
	Summary   string `json:"summary,omitempty"`
	Why       string `json:"why,omitempty"`
	Note      string `json:"note,omitempty"` // ask: Markdown, for Zach
	// ask: the id of a later step that needs what is asked (an ask ahead): Zach is asked at once and
	// the run keeps running; it waits on the ask only if it reaches that step unanswered.
	ForStep   string `json:"forStep,omitempty"`
	Token     string `json:"token,omitempty"`   // suggest: a model group's stable token
	Exclude   string `json:"exclude,omitempty"` // suggest: comma-separated provider/model routes to skip
	Now       string `json:"now,omitempty"`     // status: one plain sentence on what the run is doing
	WaitingOn string `json:"waitingOn,omitempty"`
	Paused    bool   `json:"paused,omitempty"` // status: the run has stopped for now (workflow_runs.paused_at)
	ETA       string `json:"eta,omitempty"`    // status: RFC3339 estimated completion, "" for unknown
	// claim: what the run will change or publish; steer: optionally, what the two runs share
	Deliverable string          `json:"deliverable,omitempty"`
	Into        string          `json:"into,omitempty"`    // steer: the live run on the same deliverable
	Secrets     []SecretRequest `json:"secrets,omitempty"` // ask: secrets requested from Zach (stored encrypted by Intelligence)
	// ask: what truly blocks the run (BlockedByReasons), required when Zach pre-approved it; other takes Why
	BlockedBy string `json:"blockedBy,omitempty"`
	// ask: the answers offered as buttons, 2 to 6 (choices.go)
	Choices []Choice `json:"choices,omitempty"`
	// next, skip: the worktree's scripts/preflight result, run by the CLI; nil when it has none
	Preflight *Preflight `json:"preflight,omitempty"`
	// review: a gate's reviewer's verdict, pass or fail (Summary says why)
	Verdict string `json:"verdict,omitempty"`
	// review: the release (repo_merge_trains.id) whose second review this is, not a gate's, and the id of
	// the request that asked for it (repo_merge_train_items.review_request)
	TrainID string `json:"trainId,omitempty"`
	Request string `json:"request,omitempty"`
	// review: the id of the gate of a V1 run it is for, which the run may not have reached; "" is the one it is at
	Gate string `json:"gate,omitempty"`
	// next, skip, done and review of a V1 run: the work where the command ran, read by the CLI; nil from
	// one too old to read it (gate_reviews.go)
	Work *GateWork `json:"work,omitempty"`
	// next: run a V2 gate's failed mechanical checks again at the same commit (a flaky failure)
	Recheck bool `json:"recheck,omitempty"`
	// landed: the push to the base branch a V1 run made itself, read by the CLI in its worktree
	Landed *LandReport `json:"landed,omitempty"`
	// landed, for commits this run did not push: By, the run that did, or Nothing, why none was to land
	By      string `json:"by,omitempty"`
	Nothing string `json:"nothing,omitempty"`
	// done, next, skip, steer, landed: the run's own commits against its base branch, read by the CLI (finish.go)
	Finish *FinishReport `json:"finish,omitempty"`
	// base-check, next, skip: how the worktree's branch stands against origin's default branch, read
	// by the CLI after fetching it; nil outside a git checkout
	Base *runner.BaseCheck `json:"base,omitempty"`
	// ask and skip at a sign-off step, review at a V1 run's land step: the change the worktree holds,
	// read by the CLI; nil outside a git checkout
	Change *SignoffChange `json:"change,omitempty"`
	// ask at a sign-off step: why the change goes in a train of its own in the merge queue
	Solo string `json:"solo,omitempty"`
	// land: how a V1 run's rebased commit stands against the approved change, read by the CLI in its
	// worktree (land_rule.go)
	Check *runner.LandCheck `json:"check,omitempty"`
	// ask at a sign-off step: the release tag its approval is for, instead of a change. land: that tag as
	// the CLI read it, with its proof or its result (land_tag.go)
	Tag *ReleaseTag `json:"tag,omitempty"`
	// land: the test command for a repository that declares no checks, which the CLI runs
	Test string `json:"-"`
	// next, skip, done, review: the report file of a V1 run with no commits of its own, which the CLI reads (Work)
	Report string `json:"-"`
}

// MoveRun makes m on run, for host (whose key the caller checked): the run must be on host. It
// returns what the agent should read next.
func (e *Engine) MoveRun(ctx context.Context, host, runID string, m Move) (string, error) {
	for _, text := range []string{m.Move, m.Directory, m.Step, m.Summary, m.Why, m.Note, m.ForStep, m.Token, m.Exclude,
		m.Now, m.WaitingOn, m.ETA, m.Deliverable, m.Into, m.BlockedBy, m.Verdict, m.Gate, workReportName(m.Work), preflightOutput(m.Preflight), reportText(m)} {
		if err := agenttext.Validate(text); err != nil {
			return "", bad("%s", err)
		}
	}
	if secrets, serr := ValidateSecretRequests(m.Move, m.Secrets); serr != nil {
		return "", serr
	} else {
		m.Secrets = secrets
	}
	choices, err := ValidateChoices(m)
	if err != nil {
		return "", err
	}
	m.Choices = choices
	if m.Move == "skip" && m.Change != nil && m.Change.Head == "" {
		m.Change = nil // no HEAD read: checkSignoffSkip says what to do when the step needs one
	}
	if err := validChange(m.Change); err != nil {
		return "", err
	}
	if err := validGateWork(m.Work); err != nil {
		return "", err
	}
	if !uuidRe.MatchString(runID) {
		return "", ErrNotFound
	}
	if m.Tag != nil && (m.Train || (m.Move != "ask" && m.Move != "land")) {
		return "", bad("a release tag goes with ask at a sign-off step, or with land, and never with a train.")
	}
	if e.releasesBound() && (m.Train || (m.Move == "land" && m.Tag == nil) || m.Move == "landed" || m.Move == "back") {
		sampled, err := e.sampleMove(ctx, host, runID, m)
		if err != nil {
			return "", err
		}
		ctx = sampled
	}
	if m.Move == "next" {
		var err error
		if ctx, err = e.readFailedDelivery(ctx, host, runID); err != nil {
			return "", err
		}
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	ctx, flushEnded := e.collectEndedRuns(ctx)
	var msg string
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, host); err != nil {
			return err
		}
		if m.Train {
			var err error
			msg, err = e.handToTrain(ctx, tx, host, runID, m)
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", runID))
		if err != nil {
			return err
		}
		if r.Host != host {
			return ErrNotFound
		}
		if err := r.notFixed(); err != nil {
			return err
		}
		if err := r.checkMoveWriter(ctx, tx, m.Move); err != nil {
			return err
		}
		// An orchestrator that moves the run has its first prompt, whatever the host has said so far.
		held, err := e.settleContinuation(ctx, tx, r, true)
		if err != nil {
			return err
		}
		if r.ContinuedRun != "" { // stalled, or resumed since by a chat with the agent itself
			first, err := e.followUpReceived(ctx, tx, r.ID)
			if err != nil {
				return err
			}
			held = held || first || r.Status == Stalled
		}
		if r.Status == Stalled {
			// Move validation below shares this transaction: an invalid move rolls
			// back both the recovery event and the state change.
			if err := e.unstall(ctx, tx, r, "Resumed: orchestrator continued with "+m.Move+"."); err != nil {
				return err
			}
			r.Status = Running
		}
		if r.ContinuedRun != "" && (r.Status == Running || r.Status == Waiting) && finishes(r, m) {
			if home, err := returnsTo(ctx, tx, r, m); err != nil {
				return err
			} else if home == "" { // else it does not end: its next agent gets the input there
				if msg, err = e.notFinished(ctx, tx, r, m.Move); err != nil || msg != "" {
					return err
				}
			}
		}
		if m.Paused && m.Move != "status" {
			return bad("paused goes with status: intelligence workflow status --run %s --now '<why>' --paused --waiting-on '<who or what>'", r.ID)
		}
		msg, err = e.move(ctx, tx, r, m)
		if err != nil {
			return err
		}
		if m.Move != "status" && m.Move != "summarize" { // status says itself whether it is paused
			if err := goesOn(ctx, tx, r.ID); err != nil {
				return err
			}
		}
		if err := e.checkpointContainer(ctx, tx, r, m.Move); err != nil {
			return err
		}
		if held {
			if err := e.sendHeld(ctx, tx, r.ID); err != nil {
				return err
			}
		}
		if err := agenttext.Validate(msg); err != nil {
			return bad("%s", err)
		}
		if m.Move == "ask" {
			var newStatus, note string
			// An ask ahead leaves the run running with its note set: Zach is told at once all the same.
			if err := tx.QueryRow(ctx, "SELECT status, note FROM workflow_runs WHERE id = $1", r.ID).Scan(&newStatus, &note); err == nil &&
				(newStatus == Waiting || (m.ForStep != "" && newStatus == Running && note != "")) {
				target, terr := EvaluateRunWaitTarget(ctx, tx, r.ID, e.Now())
				if terr != nil {
					return terr
				}
				if target.NeedsOwner {
					if err := e.alertAskTx(ctx, tx, r, m.Note, false); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		e.noteSharedWait(ctx, runID, err)
		return "", err
	}
	flushEnded()
	if m.Move == "land" && !m.Train {
		// The land lease is given in a transaction of its own (land.go): its grant writes rows that
		// reference other runs. The move has committed, and the stall watchdog grants each minute,
		// so a grant's error (perhaps another repository's) does not fail it.
		e.reconcileLandBestEffort(ctx)
	}
	if m.Move == "landed" && m.Landed != nil && !m.Landed.known {
		// The other runs are told after the move commits, each in a transaction of its own: a
		// message locks its run's row, and two runs telling each other at once must not deadlock.
		if r, err := scanRun(e.p.QueryRow(ctx, runSelect+"WHERE r.id = $1", runID)); err == nil {
			told, shown := e.tellSiblingsBestEffort(ctx, noticeFromReport(r, *m.Landed))
			msg += fmt.Sprintf(" Told %d other live %s on %s, whose builders rebase now if it touches their work.", told, plural(told, "run", "runs"), shown)
		}
	}
	// The agent waits for msg; what follows the move does not change it.
	e.afterCommit(ctx, func(ctx context.Context) {
		e.sendFailureAlertsBestEffort(ctx)
		e.reconcileDependenciesBestEffort(ctx)
		switch m.Move {
		case "ask", "fail", "next", "skip", "back", "land", "base-check": // what may send it home
			e.reconcileDevboxReturnsBestEffort(ctx)
		}
		flushPushes()
	})
	return msg, nil
}

func (e *Engine) move(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	msg, err := e.moveOnce(ctx, tx, r, m)
	if err != nil || m.Move == "ask" {
		return msg, err
	}
	// Whoever moved the run (its orchestrator, or an automatic sign-off), an open ask ahead stays on
	// show, and the step it is for does not start without Zach's answer.
	return e.keepAheadAsk(ctx, tx, r.ID, msg)
}

// chooseProject is the project finder's answer: it starts the run's orchestrator there, or queues it.
func (e *Engine) chooseProject(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	if r.Status != FindingProject {
		return "", conflict("The project is already chosen: %s.", orNone(r.Repo))
	}
	if r.Runtime == RuntimeContainer {
		return e.containerProject(ctx, tx, r, m.Directory)
	}
	repo := strings.TrimSpace(m.Directory)
	if repo == "none" {
		repo = ""
	} else {
		repos, err := repositories(ctx, tx, r.Host)
		if err != nil {
			return "", err
		}
		if !contains(repos, repo) {
			return "", bad("%q is not one of this host's repositories: %s, or none.", repo, strings.Join(repos, ", "))
		}
	}
	if err := e.archiveFinder(ctx, tx, r); err != nil {
		return "", err
	}
	// A disabled orchestrator subscription fails the run now, rather than queueing it.
	var startErr error
	terminal, err := e.startAttempt(ctx, tx, r, func(start pgx.Tx) error {
		startErr = checkWorkflowProviders(ctx, start, r.Def, false)
		return startErr
	})
	if err != nil {
		return "", err
	}
	if terminal {
		return fmt.Sprintf("This run failed: %s. Stop now: do nothing more for it.", startErr), nil
	}
	estimate, err := repositoryMemory(ctx, tx, r.Account, r.Host, r.WorkflowID, repo, true)
	if err != nil {
		return "", err
	}
	r.Repo, r.ProjectSelected, r.EstimatedMemory, r.EstimatedMemorySource = repo, true, estimate.Bytes, estimate.Source
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET repo=$2, project_selected=true, estimated_memory_bytes=$3, estimated_memory_source=$4 WHERE id=$1`,
		r.ID, repo, estimate.Bytes, estimate.Source); err != nil {
		return "", err
	}
	if err := e.recordProject(ctx, tx, r, repo); err != nil {
		return "", err
	}
	// This run already holds a startup reservation. Replace it with the selected
	// project's estimate; do not count the finder twice or lose its place in the queue.
	// A run started by hand or with immediate priority went ahead of the queue and whatever
	// the load: its orchestrator starts too, rather than waiting behind the queue it skipped.
	// Its orchestrator, too, needs a host that can run its model.
	why, err := catalogReason(ctx, tx, r.Host, r.Def.normalized().modelNeeds(r.Account, false))
	if err != nil {
		return "", err
	}
	rk, err := runQueueRankTx(ctx, tx, r.ID)
	if err != nil {
		return "", err
	}
	if rk.Tier > tierResumed {
		rk = queueRank{Tier: tierResumed, Reason: PriorityReasonResumed}
	}
	admitReason := ""
	switch {
	case why != "": // queued, saying why
	case !r.skipsQueue():
		why, admitReason, r.yieldSetup, err = e.roomDecision(ctx, tx, r.Host, r.ID, r.WorkflowID, repo, estimate, rk.Tier)
	default:
		why, r.yieldSetup, err = e.roomImmediate(ctx, tx, r.Host, r.ID, r.WorkflowID, repo, estimate)
		if why == "" {
			admitReason = r.skipReason()
		}
	}
	if err != nil {
		return "", err
	}
	if why != "" {
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status='queued', queue_reason=$2, queue_priority_reason=$4, pending_command=NULL,
			start_retry_at=NULL, start_retry_queued=false, updated_at=$3 WHERE id=$1`, r.ID, why, e.Now(), rk.Reason); err != nil {
			return "", err
		}
		return "Project selected. The orchestrator is queued. Stop now.", e.event(ctx, tx, r, "queued", nil, nil, why)
	}
	if err := e.recordAdmission(ctx, tx, r.ID, r.Host, "project_selected", admitReason, rk.Reason); err != nil {
		return "", err
	}
	terminal, err = e.startAttempt(ctx, tx, r, func(start pgx.Tx) error {
		startErr = e.startOrchestrator(ctx, start, r, repo)
		if startErr != nil {
			return startErr
		}
		return e.claimSetupMemory(ctx, start, r)
	})
	if err != nil {
		return "", err
	}
	var noModel *noModelError
	if errors.As(startErr, &noModel) {
		return "Project selected. The orchestrator is queued until its model group has an eligible model. Stop now.", nil
	}
	if terminal {
		return fmt.Sprintf("This run failed: %s. Stop now: do nothing more for it.", startErr), nil
	}
	return fmt.Sprintf("Thanks: the project is %s. The orchestrator takes it from here. Stop now.", orNone(repo)), nil
}

// mayLeave refuses m, which leaves r's step forward, or with finishing ends r, while the step's work is
// not reviewed or delivered.
func (e *Engine) mayLeave(ctx context.Context, tx pgx.Tx, r run, m Move, finishing bool) error {
	if err := e.requireVerdict(ctx, tx, r, m); err != nil { // a V1 run's gate (gate_reviews.go)
		return err
	}
	// A V2 run with a land step does not end, or leave that step, with work the land service
	// has not delivered (delivery.go).
	if err := requireDelivery(ctx, tx, r, finishing); err != nil {
		return err
	}
	return e.requireFinish(ctx, tx, r, m, finishing)
}

// moveOnce is move, before keepAheadAsk.
func (e *Engine) moveOnce(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	// A label is independent of the run's lifecycle, so historical and in-flight runs
	// can be backfilled without restarting agents or advancing a step.
	if m.Move == "summarize" {
		summary := strings.TrimSpace(m.Summary)
		if summary == "" || utf8.RuneCountInString(summary) > MaxTaskSummaryLen || hasDisallowedSummaryRune(m.Summary) {
			return "", bad("a task summary must be one line of 1–%d characters", MaxTaskSummaryLen)
		}
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET task_summary = $2, updated_at = $3 WHERE id = $1", r.ID, summary, e.Now()); err != nil {
			return "", err
		}
		return "Task summary saved. Only the label changed; run status and step are unchanged.", e.event(ctx, tx, r, "summarize", nil, nil, summary)
	}
	if r.Status == WaitingGateway || r.Status == WaitingQuota {
		// Its orchestrator moved: the run is working again.
		if err := e.setContainerWait(ctx, tx, r, Running); err != nil {
			return "", err
		}
		r.Status = Running
	}
	switch r.Status {
	case Canceled:
		var cancelKey string
		_ = tx.QueryRow(ctx, `SELECT coalesce(k.name, '') FROM workflow_run_events e
			JOIN workflow_api_keys k ON k.id = e.api_key_id
			WHERE e.run_id = $1 AND e.kind = 'cancel' ORDER BY e.id DESC LIMIT 1`, r.ID).Scan(&cancelKey)
		if cancelKey != "" {
			return "", conflict("API key %q canceled this run. Stop: do nothing more for it.", cancelKey)
		}
		return "", conflict("Zach canceled this run. Stop: do nothing more for it.")
	case Succeeded, Failed:
		return "", conflict("This run is over (%s). Do nothing more for it.", r.Status)
	case Queued:
		return "", conflict("This run is queued for room on its host. Do nothing for it.")
	case WaitingDependency, DependencyBlocked:
		return "", conflict("This run is waiting on its upstream dependencies. Do nothing for it.")
	}
	if m.Move == "status" {
		line, eta, err := ActivityValues(m)
		if err != nil {
			return "", err
		}
		if m.Paused && r.Status != Running {
			return "", conflict("Only a run at work can be paused, and this one is %s: report it without --paused.", strings.ReplaceAll(r.Status, "_", " "))
		}
		at := e.Now()
		waiting := strings.TrimSpace(m.WaitingOn)
		if waitsOnPerson(r) {
			target, err := EvaluateRunWaitTarget(ctx, tx, r.ID, e.Now())
			if err != nil {
				return "", err
			}
			waiting = target.WaitingOn
		} else if waiting == "" {
			modelWait, err := hasOpenModelWait(ctx, tx, r.ID)
			if err != nil {
				return "", err
			}
			if modelWait {
				waiting = ModelQuotaWaitingOn
			}
		}
		if m.Paused && waiting == "" {
			return "", bad("A paused run says what it waits for: add --waiting-on '<who or what>', such as 'room on the host', or the id of the run it waits for. Nothing changed: send the line again.")
		}
		estimated := false
		if waiting != "" {
			eta = nil
		} else if eta == nil && r.Step >= 0 && !m.Paused {
			eta, err = historyETA(ctx, tx, r, at)
			if err != nil {
				return "", err
			}
			estimated = eta != nil
		}
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET current_activity=$2, activity_updated_at=$3, activity_eta=$4, updated_at=$3, activity_eta_estimated=$5, activity_waiting_on=$6, paused_at=CASE WHEN $7 THEN coalesce(paused_at, $3) END WHERE id=$1", r.ID, line, at, eta, estimated, waiting, m.Paused); err != nil {
			return "", err
		}
		text := line + " · ETA unknown"
		if eta != nil {
			text = line + " · ETA " + eta.Format(time.RFC3339)
		}
		if estimated {
			text += " (estimate)"
		}
		if waiting != "" {
			text = line + " · waiting on " + waiting
		}
		saved := "Current activity saved; run status and step are unchanged."
		if m.Paused {
			text += " · paused"
			saved += " The run shows as paused until it reports again without --paused, moves or is told to go on."
		}
		if e.releasesBound() && onLandStep(r) {
			if err := e.trainProgress(ctx, tx, r, m.Paused); err != nil {
				return "", err
			}
		}
		return saved, e.event(ctx, tx, r, "status", nil, nil, text)
	}
	if m.Move == "project" {
		return e.chooseProject(ctx, tx, r, m)
	}
	switch r.Status {
	case FindingProject, StartingOrchestrator:
		return "", conflict("This run has no orchestrator yet (%s).", strings.ReplaceAll(r.Status, "_", " "))
	case Waiting, ParkedSignoff:
		if m.Move == "cancel" {
			return "", conflict("%s", cancelNeedsHumanAsk)
		}
		held, err := waitingHold(ctx, tx, r.ID)
		if err != nil {
			return "", err
		}
		if held != "" {
			return "", conflict("The sign-off is approved with a hold: %s. End your turn: a message comes when the hold is over.", held)
		}
		return "", conflict("Zach has not replied yet. End your turn: his reply comes as your next message.")
	}
	if msg, handled, err := e.returnFromDevbox(ctx, tx, r, m); err != nil || handled {
		return msg, err // a login is missing on its burst devbox: it goes home, and no one is asked
	}
	if v2Signoff(r) {
		switch m.Move {
		case "next", "skip", "done", "back", "ask":
			decision, err := latestReview(ctx, tx, r)
			if err != nil {
				return "", err
			}
			if decision == reviewPending {
				return "", conflict("Intelligence is still reading the change to decide whether this sign-off needs Zach. End your turn: a message will say how to go on.")
			}
		}
	}
	last := len(r.Def.Steps) - 1
	set := func(status string, step int, note string) error {
		var finished any
		errText := ""
		if status == Succeeded || status == Failed || status == Canceled {
			finished = e.Now()
		}
		if status == Failed || status == Canceled {
			errText = m.Why
		}
		if finished != nil {
			waitStatus := "finished"
			if status == Canceled {
				waitStatus = "canceled"
			}
			if _, err := e.resolveModelWait(ctx, tx, r.ID, waitStatus); err != nil {
				return err
			}
			if err := fleet.CaptureWorkflowAgents(ctx, tx, r.Host, r.ID, e.Now()); err != nil {
				return err
			}
			if err := e.noteUnansweredSteers(ctx, tx, r, status); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, step = $3, note = $4, error = $5, updated_at = $6,
            finished_at = $7 WHERE id = $1`, r.ID, status, step, note, errText, e.Now(), finished)
		if err != nil {
			return err
		}
		updated := r
		updated.Status, updated.Step = status, step
		if err := e.refreshActivity(ctx, tx, updated); err != nil {
			return err
		}

		if status == Succeeded || status == Failed || status == Canceled {
			noteEndedRun(ctx, updated, status)
		}
		if status == Failed {
			if err := e.recordFailureAlert(ctx, tx, r, errText); err != nil {
				return err
			}
		}
		// A failed or canceled V1 run keeps its workspace for inspection (matching UI cancel);
		// a failed or canceled V2 run's container goes, after a last checkpoint that keeps its work.
		if status == Succeeded || ((status == Failed || status == Canceled) && r.Runtime == RuntimeContainer) {
			return e.archiveRun(ctx, tx, r)
		}
		if status == Failed || status == Canceled {
			return e.stopRunAgents(ctx, tx, r, r.Orchestrator) // which ends its own turn
		}
		return nil
	}
	switch m.Move {
	case "next", "skip", "done", "back":
		// A failed train can go back for a fresh sign-off, or finish on what the server read now.
		if err := e.refuseLeavingLand(ctx, tx, r, m.Move); err != nil {
			return "", err
		}
		// A V2 run's agents as it leaves a work step: none of them may review the work (gates.go).
		if err := recordStepAgents(ctx, tx, r); err != nil {
			return "", err
		}
		if err := e.recordWorkers(ctx, tx, r); err != nil { // and a V1 run's (gate_reviews.go)
			return "", err
		}
	}
	switch m.Move {
	case "review":
		return e.reviewMove(ctx, tx, r, m)
	case "land":
		return e.land(ctx, tx, r, m)
	case "claim":
		return e.claim(ctx, tx, r, m.Deliverable)
	case "landed":
		return e.landed(ctx, tx, r, m)
	case "base-check":
		return e.baseCheck(ctx, tx, r, m)
	case "steer":
		if err := e.requireFinish(ctx, tx, r, m, true); err != nil {
			return "", err
		}
		if err := e.steer(ctx, tx, r, &m); err != nil {
			return "", err
		}
		into := m.Into // steer resolved it to the live run at the end of a steer chain
		if err := e.event(ctx, tx, r, "done", ptr(r.Step), nil, "Steered into run "+into+"."); err != nil {
			return "", err
		}
		return "Steered: run " + into + " has this request now, and it delivers and answers it. This run is finished: send nothing more for it. " +
			"Archive any sub-agents you started outside this workspace, then end your turn.", set(Succeeded, r.Step, "")
	case "next", "skip", "done":
		auto := false
		if v2Signoff(r) && !r.Def.Steps[r.Step].RequireHumanSignoff {
			var err error
			if auto, err = autoApproved(ctx, tx, r); err != nil {
				return "", err
			}
		}
		if stepRequiresHumanSignoff(r) && !auto {
			if m.Move == "skip" {
				return "", conflict("this sign-off step requires an explicit human browser approval in Intelligence and cannot be skipped")
			}
			approved, err := hasHumanSignoffApproval(ctx, tx, r.ID, r.Step)
			if err != nil {
				return "", err
			}
			if !approved {
				return "", conflict("this sign-off step requires an ask followed by an explicit human browser approval in Intelligence before advancing (plain replies, rejections, email replies, and API calls do not authorize advancing)")
			}
		}
		if m.Move == "skip" && onSignoffStep(r) {
			if err := checkSignoffSkip(ctx, tx, r, m.Change); err != nil {
				return "", err
			}
		}
		// A stale branch does not enter a gate that checks the base: from such a gate it goes back for
		// a rebase, from a work step the move is refused (sibling_lands.go). When a later step rebases
		// and main renamed nothing the branch changes, it enters, and the gate reviews it as it is.
		var reviewStale, reviewedEvent string
		if m.Move != "done" && r.Step < last && m.Base != nil && m.Base.Stale && baseCheckGate(r.Def, r.Step+1) {
			if err := validBaseCheck(*m.Base); err != nil {
				return "", err
			}
			at, later := rebaseLater(r.Def, r.Step+1, *m.Base)
			switch {
			case later:
				reviewStale = "\n\n" + reviewAsIs(r.Def, at, *m.Base)
				reviewedEvent = staleReviewedText(r.Def, at, *m.Base)
			case baseCheckGate(r.Def, r.Step):
				return e.sendBackStale(ctx, tx, r, *m.Base)
			default:
				return "", staleRefusal(r.Def, r.Step+1, *m.Base)
			}
		}
		if gatesApply(r) {
			if err := e.requireAttestations(ctx, tx, r, m); err != nil {
				return "", err
			}
		}
		if err := e.mayLeave(ctx, tx, r, m, m.Move == "done" || r.Step >= last); err != nil {
			return "", err
		}
		text := m.Summary
		if m.Move == "skip" {
			text = m.Why
		}
		enteringGate := m.Move != "done" && r.Step < last && r.Step+1 == firstGate(r.Def)
		if enteringGate && m.Preflight != nil && !m.Preflight.Passed {
			return "", preflightRefusal(r.Def, r.Step+1, m.Preflight)
		}
		if m.Move == "done" || r.Step >= last {
			if err := e.event(ctx, tx, r, "done", ptr(r.Step), nil, text); err != nil {
				return "", err
			}
			return "That was the last step: the run is finished. Archive any sub-agents you started outside this workspace, then end your turn. The workspace and its agents will be archived automatically.", set(Succeeded, r.Step, "")
		}
		if err := e.leftStep(ctx, tx, r, m, text, reviewedEvent); err != nil {
			return "", err
		}
		if _, err := e.resolveModelWait(ctx, tx, r.ID, "moved"); err != nil {
			return "", err
		}
		if landsAt(r.Def, r.Step+1) {
			entered := r
			entered.Status, entered.Step = Running, r.Step+1
			if msg, gone, err := e.goHomeToLand(ctx, tx, entered); err != nil {
				return "", err
			} else if gone {
				return fmt.Sprintf("Step %d is done.\n\n%s", r.Step+1, msg), set(Running, r.Step+1, "")
			}
		}
		d, err := e.fillModels(ctx, tx, r, r.Step+1)
		if err != nil {
			return "", err
		}
		v, err := e.runVars(ctx, tx, r)
		if err != nil {
			return "", err
		}
		step, err := StepMessage(d, r.Step+1, v)
		if err != nil {
			return "", bad("%s", err)
		}
		done := fmt.Sprintf("Step %d is done.", r.Step+1)
		if enteringGate && m.Preflight != nil {
			done += " Preflight passed: the mechanical checks found nothing to fix."
		}
		if r.Runtime == RuntimeContainer && r.Def.Steps[r.Step+1].Kind == KindSignoff {
			if err := set(Running, r.Step+1, ""); err != nil {
				return "", err
			}
			entered := r
			entered.Status, entered.Step = Running, r.Step+1
			return e.enterSignoff(ctx, tx, entered, m.Move, done)
		}
		gateNote, err := e.enteringGate(ctx, tx, r, r.Step+1)
		if err != nil {
			return "", err
		}
		return done + "\n\n" + step + gateNote + reviewStale + sameTurnReminder, set(Running, r.Step+1, "")
	case "back":
		to := r.Def.Index(m.Step)
		if msg, ok, err := e.alreadyBack(ctx, tx, r, to); err != nil || ok {
			return msg, err
		}
		if to < 0 || to >= r.Step {
			return "", bad("back goes to an earlier step, by id: %s.", strings.Join(stepIDs(r.Def.Steps[:r.Step]), ", "))
		}
		if strings.TrimSpace(m.Why) == "" {
			return "", bad("say why with --why: the step it goes back to needs to know what is missing.")
		}
		if v := evidence(ctx); !serviceMoveFrom(ctx) && v.lease != "" && v.member == r.ID {
			k, err := e.workerRepo(ctx, tx, r)
			if err != nil {
				return "", err
			}
			if err := e.retireWorker(ctx, tx, k, r, v.branch, v.answers["history"].Head, false); err != nil {
				return "", err
			}
		}
		if baseCheckGate(r.Def, r.Step) && r.Def.Steps[to].Kind != KindGate {
			// The gate reviewed a stale branch as it is and blocks on content: the rebase goes too, to
			// a step that can do it (an earlier gate checks the base itself).
			detail, stale, err := staleReviewed(ctx, tx, r)
			if err != nil {
				return "", err
			}
			if stale {
				m.Why = withRebase(m.Why, detail)
			}
		}
		if err := e.event(ctx, tx, r, "back", ptr(r.Step), ptr(to), m.Why); err != nil {
			return "", err
		}
		if _, err := e.resolveModelWait(ctx, tx, r.ID, "moved"); err != nil {
			return "", err
		}
		if landsAt(r.Def, to) {
			entered := r
			entered.Status, entered.Step = Running, to
			if msg, gone, err := e.goHomeToLand(ctx, tx, entered); err != nil {
				return "", err
			} else if gone {
				return msg, set(Running, to, "")
			}
		}
		d, err := e.fillModels(ctx, tx, r, to)
		if err != nil {
			return "", err
		}
		v, err := e.runVars(ctx, tx, r)
		if err != nil {
			return "", err
		}
		step, err := StepMessage(d, to, v)
		if err != nil {
			return "", bad("%s", err)
		}
		if r.Runtime == RuntimeContainer && r.Def.Steps[to].Kind == KindSignoff {
			if err := set(Running, to, ""); err != nil {
				return "", err
			}
			entered := r
			entered.Status, entered.Step = Running, to
			return e.enterSignoff(ctx, tx, entered, m.Move, fmt.Sprintf("Back to step %d. What is missing, as you said: %s", to+1, m.Why))
		}
		return fmt.Sprintf("Back to step %d. What is missing, as you said: %s\n\n%s", to+1, m.Why, step+sameTurnReminder), set(Running, to, "")
	case "ask":
		if strings.TrimSpace(m.Note) == "" {
			return "", bad("ask needs a note for Zach: --note <file>, in Markdown.")
		}
		lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
		if err != nil {
			return "", err
		}
		if answeredAsk(lost) {
			// The reply never reached this orchestrator: the ask it is repeating is answered.
			return answeredAskMessageFor(lost) + redelivery(lost), e.carried(ctx, tx, r, lost, "ask", nil)
		}
		tagLanding, tagShown, err := e.checkTagAsk(ctx, tx, r, m)
		if err != nil {
			return "", err
		}
		if err := e.recordSolo(ctx, tx, r, m); err != nil {
			return "", err
		}
		if m.ForStep != "" {
			return e.askAhead(ctx, tx, r, m)
		}
		if r.Step >= 0 && r.Step < len(r.Def.Steps) && r.Def.Steps[r.Step].Kind != KindSignoff {
			groupID, token, exclude, blocked, err := blockedModelToken(ctx, tx, r)
			if err != nil {
				return "", err
			}
			if blocked && looksLikeModelAsk(m.Note, token) {
				if err := e.openModelWaitFor(ctx, tx, r, r.Step, "", groupID, token, exclude); err != nil {
					return "", err
				}
				return fmt.Sprintf("Not asked: this run is waiting on model quota for %s. Do not ask Zach and do not launch a worker without an eligible suggestion. Poll %s every minute, or end your turn and Intelligence will resume this run automatically when an eligible model returns.", token, suggestPollCommand(r.ID, token, exclude)), nil
			}
		}
		note, err := askBlockedBy(ctx, tx, r, m)
		if err != nil {
			return "", err
		}
		ahead, err := aheadToCarry(ctx, tx, r, m)
		if err != nil {
			return "", err
		}
		if ahead.Open {
			// This ask replaces the open ask ahead: it carries its question and its secret fields.
			note += fmt.Sprintf("\n\n---\n\n**Still open, asked earlier for step %d (%s):**\n\n%s", ahead.Step+1, r.Def.Steps[ahead.Step].Title, ahead.Note)
		}
		note += tagShown
		askEventID, err := e.askEvent(ctx, tx, r, note, m.Choices)
		if err != nil {
			return "", err
		}
		if err := e.recordAskedChange(ctx, tx, r, askEventID, m.Change); err != nil {
			return "", err
		}
		if err := e.recordTagAsk(ctx, tx, r, askEventID, m.Tag, tagLanding); err != nil {
			return "", err
		}
		askBlocked := strings.ToLower(strings.TrimSpace(m.BlockedBy))
		var carriedExplicit, carriedInferred int64
		if ahead.Open {
			if len(m.Secrets) > 0 {
				if _, err := tx.Exec(ctx, `UPDATE workflow_run_secrets SET status = 'dismissed'
					WHERE run_id = $1 AND ask_event_id = $2 AND status = 'pending' AND inferred`,
					r.ID, ahead.Event); err != nil {
					return "", err
				}
			}
			if askBlocked == "credential" {
				if _, err := tx.Exec(ctx, `UPDATE workflow_run_secrets SET inferred = false
					WHERE run_id = $1 AND ask_event_id = $2 AND status = 'pending' AND inferred`,
					r.ID, ahead.Event); err != nil {
					return "", err
				}
			}
			if err := tx.QueryRow(ctx, `WITH moved AS (
					UPDATE workflow_run_secrets SET ask_event_id = $2
					WHERE run_id = $1 AND ask_event_id = $3 AND status = 'pending'
					RETURNING inferred
				)
				SELECT count(*) FILTER (WHERE NOT inferred), count(*) FILTER (WHERE inferred) FROM moved`,
				r.ID, askEventID, ahead.Event).Scan(&carriedExplicit, &carriedInferred); err != nil {
				return "", err
			}
		}
		secrets := m.Secrets
		if len(secrets) == 0 && carriedExplicit == 0 && askBlocked == "credential" {
			secrets = []SecretRequest{defaultCredentialSlot()}
		}
		if err := e.insertSecretRequests(ctx, tx, r, askEventID, secrets); err != nil {
			return "", err
		}
		if len(secrets) == 0 && carriedExplicit == 0 && carriedInferred == 0 && AskNeedsCredentialSlot(m.BlockedBy, m.Note) {
			if err := e.insertInferredCredentialSlot(ctx, tx, r, askEventID); err != nil {
				return "", err
			}
		}
		if askBlocked == "" && (len(secrets) > 0 || carriedExplicit > 0) {
			askBlocked = "credential"
		}
		if ahead.Open && !OwnerOnlyBlockedBy(askBlocked) {
			var prevBlocked string
			if err := tx.QueryRow(ctx, `SELECT ask_blocked_by FROM workflow_runs WHERE id = $1`, r.ID).Scan(&prevBlocked); err != nil {
				return "", err
			}
			if OwnerOnlyBlockedBy(prevBlocked) {
				askBlocked = strings.ToLower(strings.TrimSpace(prevBlocked))
			} else if reason := ownerOnlyReasonIn(ahead.Note); reason != "" {
				askBlocked = reason
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET ask_blocked_by = $2, escalated_to_owner = false, escalated_reason = '' WHERE id = $1`, r.ID, askBlocked); err != nil {
			return "", err
		}
		asked := "Asked Zach. End your turn now: his reply comes as your next message."
		if len(m.Secrets) > 0 && e.SecretBox == nil {
			asked = "Asked Zach, but secret storage is not configured on this server (INTELLIGENCE_SECRETS_KEY), so he cannot give the secrets on the page; he can still reply. End your turn now: his reply comes as your next message."
		}
		if v2Signoff(r) {
			// A V2 run waiting on Zach's sign-off holds no room; a digest tells him (signoff.go).
			asked = "Asked Zach for his sign-off: the run is parked until he answers. End your turn now: his reply comes as your next message."
			return asked, set(ParkedSignoff, r.Step, note)
		}
		if err := set(Waiting, r.Step, note); err != nil {
			return "", err
		}
		return asked, e.parkRun(ctx, tx, r)
	case "fail":
		if strings.TrimSpace(m.Why) == "" {
			return "", bad("say why with --why.")
		}
		if err := e.event(ctx, tx, r, "fail", ptr(r.Step), nil, m.Why); err != nil {
			return "", err
		}
		if r.Runtime == RuntimeContainer {
			return "The run is marked failed. Its container is removed after a last checkpoint of its work (commits and uncommitted files). End your turn.", set(Failed, r.Step, "")
		}
		return "The run is marked failed. The workspace stays for inspection. Intelligence stops any sub-agent still working. Archive any sub-agents you started outside this workspace, then end your turn.", set(Failed, r.Step, "")
	case "cancel":
		m.Why = cancelFields(ctx).Reason(m.Why)
		ok, err := hasHumanMessageSinceLastAskOrStatus(ctx, tx, r.ID)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", conflict("%s", cancelNeedsHumanAsk)
		}
		if err := e.cancelEvent(ctx, tx, r, ptr(r.Step), m.Why); err != nil {
			return "", err
		}
		if r.Runtime == RuntimeContainer {
			return "The run is marked canceled. Its container is removed after a last checkpoint of its work (commits and uncommitted files). End your turn.", set(Canceled, r.Step, "")
		}
		return "The run is marked canceled. The workspace stays for inspection. Intelligence stops any sub-agent still working. Archive any sub-agents you started outside this workspace, then end your turn.", set(Canceled, r.Step, "")
	}
	return "", bad("unknown move %q: want next, back, skip, ask, done, fail, cancel, claim, steer, review or land.", m.Move)
}

const sameTurnReminder = "\n\nContinue in this same turn until the next wait. Leave every gate to its instructions."

// archiveRun queues durable cleanup in the same transaction as the terminal move. Its
// command's outcome is independent of the run's outcome and readable through archive_command.
func (e *Engine) archiveRun(ctx context.Context, tx pgx.Tx, r run) error {
	if r.Runtime == RuntimeContainer {
		// V2: the run's container goes, after a last checkpoint of its work (README, Run containers).
		// The removal is the run's archive command: while its host runs it, it is what the host
		// records that checkpoint with, the run's credentials being revoked when it ended.
		args, _ := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: r.ID, Collect: true})
		c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerRemoveKind, args, replyTTL, e.Now())
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE workflow_runs SET archive_command = $2 WHERE id = $1", r.ID, c.ID)
		return err
	}
	if r.WorkspaceID == "" {
		return nil
	}
	args, _ := json.Marshal(hostclient.WorkspaceArgs{WorkspaceID: r.WorkspaceID, WaitForAgent: r.Orchestrator})
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.ArchiveWorkspaceKind, args, replyTTL, e.Now())
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE workflow_runs SET archive_command = $2 WHERE id = $1", r.ID, c.ID)
	return err
}

// checkpointContainer queues a checkpoint of a V2 container run's work at a move that changes its
// step (next, back, skip), for the step it leaves, so a lost container restarts from there. A
// move that ends the run queues none: its container's removal collects the last one.
func (e *Engine) checkpointContainer(ctx context.Context, tx pgx.Tx, r run, move string) error {
	if r.Runtime != RuntimeContainer || (move != "next" && move != "back" && move != "skip") {
		return nil
	}
	var status string
	if err := tx.QueryRow(ctx, "SELECT status FROM workflow_runs WHERE id = $1", r.ID).Scan(&status); err != nil {
		return err
	}
	if status == Succeeded || status == Failed || status == Canceled {
		return nil
	}
	// Entering a sign-off step under the risk policy already queued this checkpoint (signoff.go).
	var reviewing bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM signoff_reviews WHERE run_id = $1 AND decision = 'pending')`, r.ID).Scan(&reviewing); err != nil || reviewing {
		return err
	}
	step := r.Step
	args, _ := json.Marshal(hostclient.RunContainerCheckpointArgs{RunID: r.ID, Reason: move, Step: &step})
	_, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerCheckpointKind, args, replyTTL, e.Now())
	return err
}

// parkRun queues parking all of a waiting run's agents (including known sub-agents in other
// workspaces) once they end their turns, freeing host memory while keeping workspaces intact.
func (e *Engine) parkRun(ctx context.Context, tx pgx.Tx, r run) error {
	// A V2 run's agents wait in its container, which holds its own room.
	if r.Runtime == RuntimeContainer || (r.WorkspaceID == "" && r.Orchestrator == "") {
		return nil
	}
	if err := fleet.CaptureWorkflowAgents(ctx, tx, r.Host, r.ID, e.Now()); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT agent_id FROM (
		SELECT agent_id FROM workflow_run_agents WHERE run_id = $1
		UNION SELECT $2 WHERE $2 <> ''
	) a ORDER BY agent_id`, r.ID, r.Orchestrator)
	if err != nil {
		return err
	}
	agentIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	args, _ := json.Marshal(hostclient.ParkAgentsArgs{
		WorkspaceID:  r.WorkspaceID,
		AgentID:      r.Orchestrator,
		AgentIDs:     agentIDs,
		WaitForAgent: r.Orchestrator,
	})
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.ParkAgentsKind, args, replyTTL, e.Now())
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE workflow_runs SET park_command = $2 WHERE id = $1", r.ID, c.ID)
	return err
}

// parkedSubAgents returns any sub-agent IDs (excluding the orchestrator) that parkCmd actually
// archived, so send_message unparks them alongside the orchestrator on resume.
func (e *Engine) parkedSubAgents(ctx context.Context, tx pgx.Tx, parkCmd *string, orchestrator string) ([]string, error) {
	if parkCmd == nil || *parkCmd == "" {
		return nil, nil
	}
	var raw []byte
	err := tx.QueryRow(ctx, "SELECT result FROM commands WHERE id = $1 AND status = 'succeeded'", *parkCmd).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) || len(raw) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var res hostclient.CommandResult
	if err := json.Unmarshal(raw, &res); err != nil || res.ParkedAgents == nil {
		return nil, nil
	}
	var subs []string
	for _, id := range *res.ParkedAgents {
		if id != "" && id != orchestrator {
			subs = append(subs, id)
		}
	}
	return subs, nil
}

// cancelOrAwaitPark cancels a still-queued park_agents command so the host never parks the agent,
// or returns its ID when it is already sent/running so the resume message waits for it to finish.
func (e *Engine) cancelOrAwaitPark(ctx context.Context, tx pgx.Tx, parkCmd *string) (*string, error) {
	if parkCmd == nil || *parkCmd == "" {
		return nil, nil
	}
	tag, err := tx.Exec(ctx, `UPDATE commands SET status = 'failed', error = 'Canceled: run resumed before parking', finished_at = $2
		WHERE id = $1 AND status = 'queued'`, *parkCmd, e.Now())
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() > 0 {
		return nil, nil
	}
	var status string
	err = tx.QueryRow(ctx, "SELECT status FROM commands WHERE id = $1", *parkCmd).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && status != hostclient.CommandSent && status != hostclient.CommandRunning {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parkCmd, nil
}

// archiveFinder queues archiving r's project finder, once its agent is known.
func (e *Engine) archiveFinder(ctx context.Context, tx pgx.Tx, r run) error {
	agent := r.ProjectAgent
	if agent == "" && r.ProjectCommand != nil {
		// In tx, which holds the run's row: never wait for a second connection from the pool with it.
		if err := tx.QueryRow(ctx, "SELECT coalesce(result->>'agentId','') FROM commands WHERE id = $1", *r.ProjectCommand).Scan(&agent); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	if agent == "" {
		return nil
	}
	args, _ := json.Marshal(hostclient.AgentArgs{AgentID: agent})
	_, err := e.enqueueAgentCmd(ctx, tx, r, hostclient.ArchiveAgentKind, args, commandTTL)
	return err
}

// Reply sends a non-browser reply (e.g. email or API) to the note account's run is waiting on.
// Non-browser callers can never record an explicit sign-off approval.
func (e *Engine) Reply(ctx context.Context, account int64, runID, text string) error {
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.replyTx(ctx, tx, account, runID, text, false, false) })
}

// questionAnswered refuses an answer to an ask that is over. Needs you knows it by its first words.
const questionAnswered = "This question was answered. Here is the new one."

type expectedAskKey struct{}

func withExpectedAskEventID(ctx context.Context, id int64) context.Context {
	if id <= 0 {
		return ctx
	}
	return context.WithValue(ctx, expectedAskKey{}, id)
}

func expectedAskEventIDFrom(ctx context.Context) int64 {
	if id, ok := ctx.Value(expectedAskKey{}).(int64); ok && id > 0 {
		return id
	}
	return 0
}

// ReplyFromBrowser sends Zach's reply from an authenticated Intelligence browser session.
// Only this path and ActWithAgentToken (an agent approval token Zach granted the approve action)
// may pass approve=true to record an explicit signoff_approved decision.
func (e *Engine) ReplyFromBrowser(ctx context.Context, account int64, runID, text string, approve bool) error {
	return e.ReplyFromBrowserForAsk(ctx, account, runID, text, approve, 0)
}

// ReplyFromBrowserForAsk is ReplyFromBrowser bound to expectedAskEventID when > 0: if the run no
// longer waits on that ask event, it refuses with 409, so an answer never lands on a newer question
// and an answered one is not answered again.
func (e *Engine) ReplyFromBrowserForAsk(ctx context.Context, account int64, runID, text string, approve bool, expectedAskEventID int64) error {
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	if expectedAskEventID < 0 {
		return bad("askEventId must not be negative")
	}
	ctx = withExpectedAskEventID(ctx, expectedAskEventID)
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.replyTx(ctx, tx, account, runID, text, true, approve) })
}

func (e *Engine) ReplyTx(ctx context.Context, tx pgx.Tx, account int64, runID, text string) error {
	return e.replyTx(ctx, tx, account, runID, text, false, false)
}

func (e *Engine) replyTx(ctx context.Context, tx pgx.Tx, account int64, runID, text string, fromBrowser, approve bool) error {
	return e.replyTxRecording(ctx, tx, account, runID, text, "", fromBrowser, approve)
}

// replyTxRecording is replyTx where the run's events keep recorded instead of text when it is set
// (a secret reply keeps its summary, not the orchestrator's fetch instructions).
func (e *Engine) replyTxRecording(ctx context.Context, tx pgx.Tx, account int64, runID, text, recorded string, fromBrowser, approve bool) error {
	actor := apiActorFrom(ctx)
	tok := agentTokenActorFrom(ctx)
	if approve && ((!fromBrowser && tok.TokenID == "") || actor.KeyID != "") {
		return forbidden("explicit sign-off approval requires an authenticated human browser session in Intelligence, or an agent approval token Zach granted with the approve action")
	}
	r, err := e.lockQueueAndRun(ctx, tx, account, runID)
	if err != nil {
		return err
	}
	if _, err := e.settleContinuation(ctx, tx, r, false); err != nil {
		return err
	}
	ahead := aheadAsk{}
	if AheadAnswerable(r.Status) && !approve {
		// A run that is not waiting on an ask takes a reply to its open ask ahead, whatever else it
		// waits on (model quota, the gateway) or however long it has been quiet (stalled).
		if ahead, err = openAheadAsk(ctx, tx, r.ID); err != nil {
			return err
		}
	}
	if r.Status != Waiting && r.Status != Stalled && r.Status != ParkedSignoff && !ahead.Open {
		return conflict("this run is not waiting for a reply (%s)", audit.Words(r.Status))
	}
	if actor.KeyID != "" {
		if err := onlyZachAnswers(ctx, tx, r); err != nil {
			return err
		}
	}
	if wantAsk := expectedAskEventIDFrom(ctx); wantAsk > 0 {
		var curAsk int64
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, r.ID).Scan(&curAsk); err != nil {
			return err
		}
		// A stalled run was at work, so its latest ask is over, unless that was made ahead and is still open.
		if curAsk != wantAsk || (r.Status == Stalled && !ahead.Open) {
			return conflict(questionAnswered)
		}
	}
	onSignoff := r.Step >= 0 && r.Step < len(r.Def.Steps) && r.Def.Steps[r.Step].Kind == KindSignoff
	if approve && !onSignoff {
		return bad("approve is only valid on a sign-off step")
	}
	hold := signoffHoldFrom(ctx)
	if hold != "" && !approve {
		return bad("a hold goes with an approval: %s", audit.Words(holdForms))
	}
	if approve && strings.TrimSpace(text) == "" {
		text = "Approved"
	}
	if tok.Deny && strings.TrimSpace(text) == "" {
		text = "Denied"
	}
	if approve {
		if err := checkTagApproval(ctx, tx, r, text); err != nil {
			return err
		}
	}
	if err := agenttext.Validate(text); err != nil {
		return bad("%s", err)
	}
	if strings.ContainsRune(text, 0) {
		return bad("a reply cannot contain a NUL character")
	}
	if strings.TrimSpace(text) == "" {
		return bad("a reply needs text")
	}
	if stepRequiresHumanSignoff(r) {
		if actor.KeyID != "" {
			return forbidden("this sign-off step requires an authenticated human browser action in Intelligence; API-key replies are refused")
		}
		if !fromBrowser && tok.TokenID == "" {
			return forbidden("this sign-off step requires an authenticated human browser action in Intelligence; email replies cannot answer or approve sign-off")
		}
	}
	if recorded == "" && e.sealsReply(text) {
		secretMsg, err := e.storePlainReplyAsSecret(ctx, tx, r, actor, strings.TrimSpace(text))
		if err != nil {
			return err
		}
		text = secretMsg
		recorded = RedactedSecretReplyText
	}
	if recorded == "" {
		recorded = text
	}
	if handled, err := e.directReplyDecision(ctx, tx, r, text, recorded, approve); handled || err != nil {
		return err
	}
	heading := "Zach replied to your note:"
	signoffNote := ""
	if actor.KeyID != "" {
		heading = fmt.Sprintf("API key %q replied to your note (this is an automated API caller, not Zach):", actor.KeyName)
		if onSignoff {
			signoffNote = fmt.Sprintf("\n\nNote: This reply came from API key %q, not from Zach. It is not Zach's approval unless this workflow's instructions explicitly authorize this API key to approve sign-off.", actor.KeyName)
		}
	} else if tok.TokenID != "" {
		who := agentTokenWho(tok)
		switch {
		case approve:
			heading = fmt.Sprintf("%s approved this sign-off step on Zach's behalf (Zach granted this token the approve action in Intelligence):", who)
		case tok.Deny:
			heading = fmt.Sprintf("%s DENIED what you asked, on Zach's behalf:", who)
			signoffNote = "\n\nNote: This is a denial. Do NOT do what you asked about, and do NOT advance past this step on its account; apply requested changes (back), re-ask, or fail/cancel as instructed."
		default:
			heading = fmt.Sprintf("%s replied to your note on Zach's behalf (not Zach directly):", who)
			if stepRequiresHumanSignoff(r) {
				signoffNote = "\n\nNote: This plain reply does NOT approve sign-off. Do NOT advance past this sign-off step; apply requested changes (back), re-ask, or fail/cancel as instructed."
			}
		}
	} else if approve {
		heading = "Zach explicitly approved this sign-off step in Intelligence:"
	} else if stepRequiresHumanSignoff(r) {
		heading = "Zach replied to your note (WITHOUT approving sign-off):"
		signoffNote = "\n\nNote: Zach sent a plain reply without clicking Approve sign-off. Do NOT advance past this sign-off step; apply requested changes (back), re-ask, or fail/cancel as instructed."
	}
	held, err := e.quotaHold(ctx, tx, r)
	if err != nil {
		return err
	}
	if held && hold != "" {
		return conflict("A sign-off hold cannot start during quota recovery.")
	}
	if r.Status == Stalled && !held {
		if actor.KeyID != "" {
			heading = fmt.Sprintf("API key %q replied for this workflow (this is an automated API caller, not Zach):", actor.KeyName)
			if err := e.unstall(ctx, tx, r, fmt.Sprintf("Resumed: API key %q replied for the existing orchestrator.", actor.KeyName)); err != nil {
				return err
			}
		} else {
			if !approve && tok.TokenID == "" {
				heading = "A reply arrived for this workflow:"
			}
			if err := e.unstall(ctx, tx, r, "Resumed: a reply arrived for the existing orchestrator."); err != nil {
				return err
			}
		}
	}
	if hold != "" {
		held, note, err := e.holdApproval(ctx, tx, r, hold, heading+"\n\n"+text+signoffNote, recorded)
		if err != nil || held {
			return err
		}
		signoffNote += "\n\n" + note
	}
	prompt := fmt.Sprintf("%s\n\n%s%s\n\n"+
		"Decide what it means for the run, then move it with intelligence workflow (next, back, skip, ask, fail or cancel) --run %s.", heading, text, signoffNote, r.ID)
	if ahead.Open {
		who := "Zach"
		if actor.KeyID != "" {
			who = fmt.Sprintf("API key %q (an automated API caller, not Zach)", actor.KeyName)
		} else if tok.TokenID != "" {
			who = agentTokenWho(tok) + " (on Zach's behalf, not Zach directly)"
		}
		aheadHeading, closing := aheadReplyHeading(r, ahead, who)
		prompt = fmt.Sprintf("%s\n\n%s\n\n%s", aheadHeading, text, closing)
	}
	// A plain reply dismisses the secrets still asked for (dismissPendingSecrets, below): say so, so
	// the orchestrator does not go on as if it had them.
	pendingNames, err := pendingSecretNames(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if len(pendingNames) > 0 {
		who := "Zach"
		if actor.KeyID != "" {
			who = fmt.Sprintf("API key %q", actor.KeyName)
		} else if tok.TokenID != "" {
			who = agentTokenWho(tok)
		}
		prompt += fmt.Sprintf("\n\n%s replied without providing the requested secret(s) %s; they were dismissed. Ask again with --secret if you still need them.",
			who, quotedNames(pendingNames))
	}
	if held {
		if err := e.queueQuotaMessage(ctx, tx, r, "reply", recorded, prompt); err != nil {
			return err
		}
		if err := e.recordDecision(ctx, tx, r, approve, recorded); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET note='',ask_blocked_by='',escalated_to_owner=false,escalated_reason='' WHERE id=$1", r.ID); err != nil {
			return err
		}
		return e.dismissPendingSecrets(ctx, tx, r)
	}
	admit, err := e.needsWakeAdmission(ctx, tx, r)
	if err != nil {
		return err
	}
	if r.Status == Waiting || admit {
		if err := goesOn(ctx, tx, r.ID); err != nil {
			return err
		}
		return e.resumeWaiting(ctx, tx, r, prompt, "reply", recorded, approve)
	}
	after := Running
	if ahead.Open && (r.Status == WaitingQuota || r.Status == WaitingGateway) {
		after = r.Status // an answer to the ask ahead does not end the wait on a model
	}
	return e.sendAnswer(ctx, tx, r, prompt, "reply", recorded, approve, after)
}

// sendAnswer sends prompt, the answer to r's ask, to its orchestrator, which needs no room, and
// leaves r in status after, its ask over. kind is the input's event and recorded its text; approve
// records a sign-off.
func (e *Engine) sendAnswer(ctx context.Context, tx pgx.Tx, r run, prompt, kind, recorded string, approve bool, after string) error {
	if r.Orchestrator != "" { // an ask ahead, answered while the run leaves its devbox
		if kept, err := e.answerForHome(ctx, tx, r, r.withMessages(prompt), kind, recorded, approve); err != nil || kept {
			return err
		}
	}
	lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
	if err != nil {
		return err
	}
	c, err := e.sendToOrchestrator(ctx, tx, r, lost, hostclient.AgentArgs{Text: prompt})
	if err != nil {
		return err
	}
	if err := e.recordInput(ctx, tx, r, kind, ptr(r.Step), recorded, c.ID); err != nil {
		return err
	}
	if err := e.recordDecision(ctx, tx, r, approve, recorded); err != nil {
		return err
	}
	if err := e.dismissPendingSecrets(ctx, tx, r); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "UPDATE workflow_runs SET status = $2, note = '', ask_blocked_by = '', escalated_to_owner = false, escalated_reason = '', updated_at = $3 WHERE id = $1", r.ID, after, e.Now()); err != nil {
		return err
	}
	r.Status = after
	return e.refreshActivity(ctx, tx, r)
}

// recordDecision records an explicit sign-off approval (signoff_approved) or an agent token's
// denial (denied) beside the reply that carried it. Any answer replaces a hold the run waits on.
func (e *Engine) recordDecision(ctx context.Context, tx pgx.Tx, r run, approve bool, recorded string) error {
	if err := e.withdrawHold(ctx, tx, r.ID, "a later answer replaced it"); err != nil {
		return err
	}
	switch {
	case approve:
		event, err := e.eventID(ctx, tx, r, "signoff_approved", ptr(r.Step), nil, recorded)
		if err != nil {
			return err
		}
		return e.approveChange(ctx, tx, r, event, SignoffChange{})
	case agentTokenActorFrom(ctx).Deny:
		return e.event(ctx, tx, r, "denied", ptr(r.Step), nil, recorded)
	}
	return nil
}

// lockQueueAndRun locks account's run runID for an input that may resume it (a reply, or a
// sibling's land notice to a waiting run): it takes the host's queue lock before the run row, in the
// same order as startNext and StartNow.
func (e *Engine) lockQueueAndRun(ctx context.Context, tx pgx.Tx, account int64, runID string) (run, error) {
	var host string
	if err := tx.QueryRow(ctx, "SELECT host FROM workflow_runs WHERE id = $1 AND account_id = $2", runID, account).Scan(&host); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return run{}, ErrNotFound
		}
		return run{}, err
	}
	if err := lockQueue(ctx, tx, host); err != nil {
		return run{}, err
	}
	r, err := e.lockRun(ctx, tx, account, runID)
	if err == nil && r.Host != host {
		return run{}, conflict("the run changed hosts, try again")
	}
	return r, err
}

// withMessages is prompt with the messages kept for r meanwhile (messageLater).
func (r run) withMessages(prompt string) string {
	if r.ResumePrompt == "" {
		return prompt
	}
	return prompt + "\n\nWhile you were waiting, the following additional message(s) arrived for this run:" + r.ResumePrompt
}

// resumeWaiting wakes r, waiting on its ask, with prompt: it unparks its orchestrator and sends it
// prompt, or queues the run with it when the host has no room (a V2 run never needs any: it kept
// its container, and the queue starts V1 runs only). kind is the input's event (a reply,
// or a message such as a sibling's land notice) and recorded its text; approve records a sign-off.
// The ask is over: the run is running again, and its pending secret requests are dismissed.
func (e *Engine) resumeWaiting(ctx context.Context, tx pgx.Tx, r run, prompt, kind, recorded string, approve bool) error {
	prompt = r.withMessages(prompt)
	if kept, err := e.answerForHome(ctx, tx, r, prompt, kind, recorded, approve); err != nil || kept {
		return err
	}
	rk, err := resumeQueueRank(ctx, tx, r, approve)
	if err != nil {
		return err
	}
	var why, admitReason string
	if r.Runtime == RuntimeContainer {
		admitReason = containerKeepsRoom
	} else if r.skipsQueue() {
		why, r.yieldSetup, err = e.roomImmediate(ctx, tx, r.Host, r.ID, r.WorkflowID, r.Repo, r.estimate())
		if why == "" {
			admitReason = r.skipReason()
		}
	} else {
		why, admitReason, r.yieldSetup, err = e.roomToResume(ctx, tx, r, rk.Tier)
	}
	if err != nil {
		return err
	}
	if why != "" {
		replyEventID, err := e.eventID(ctx, tx, r, kind, ptr(r.Step), nil, recorded)
		if err != nil {
			return err
		}
		if err := e.recordDecision(ctx, tx, r, approve, recorded); err != nil {
			return err
		}
		if err := e.dismissPendingSecrets(ctx, tx, r); err != nil {
			return err
		}
		if err := e.event(ctx, tx, r, "queued", nil, nil, why); err != nil {
			return err
		}
		now := e.Now()
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs
			SET status = $2, note = '', ask_blocked_by = '', escalated_to_owner = false, escalated_reason = '', queue_reason = $3,
			    queue_priority_reason = $7, resume_queued_at = $4, resume_prompt = $5, resume_event_id = $6,
			    updated_at = $4
			WHERE id = $1`, r.ID, Queued, why, now, prompt, replyEventID, rk.Reason); err != nil {
			return err
		}
		r.Status = Queued
		r.ResumeQueuedAt = &now
		return e.refreshActivity(ctx, tx, r)
	}
	if err := e.recordAdmission(ctx, tx, r.ID, r.Host, "resume", admitReason, rk.Reason); err != nil {
		return err
	}
	if err := e.claimSetupMemory(ctx, tx, r); err != nil {
		return err
	}
	afterCmd, err := e.cancelOrAwaitPark(ctx, tx, r.ParkCommand)
	if err != nil {
		return err
	}
	unparkSubs, err := e.parkedSubAgents(ctx, tx, r.ParkCommand, r.Orchestrator)
	if err != nil {
		return err
	}
	lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
	if err != nil {
		return err
	}
	c, err := e.sendToOrchestrator(ctx, tx, r, lost, hostclient.AgentArgs{AfterCommand: afterCmd, UnparkAgents: unparkSubs, Text: prompt})
	if err != nil {
		return err
	}
	if err := e.recordInput(ctx, tx, r, kind, ptr(r.Step), recorded, c.ID); err != nil {
		return err
	}
	if err := e.recordDecision(ctx, tx, r, approve, recorded); err != nil {
		return err
	}
	if err := e.dismissPendingSecrets(ctx, tx, r); err != nil {
		return err
	}
	now := e.Now()
	if _, err = tx.Exec(ctx, `UPDATE workflow_runs
		SET status = $2, note = '', ask_blocked_by = '', escalated_to_owner = false, escalated_reason = '', park_command = NULL, resume_prompt = '', dequeued_at = $3,
		    idle_since = NULL, idle_observation = '', updated_at = $3
		WHERE id = $1`, r.ID, Running, now); err != nil {
		return err
	}
	r.Status = Running
	return e.refreshActivity(ctx, tx, r)
}

// releaseHeldChats starts the original delivery timeout only on admission.
// If the only reason to wake disappeared, leave no starting reservation.
func (e *Engine) releaseHeldChats(ctx context.Context, tx pgx.Tx, r run) (bool, error) {
	now := e.Now()
	tag, err := tx.Exec(ctx, `WITH held AS (
		DELETE FROM workflow_run_held_commands WHERE run_id=$1 RETURNING command_id
	) UPDATE commands SET expires_at=$2::timestamptz+(expires_at-created_at)
	FROM held WHERE commands.id=held.command_id AND commands.status='queued'`, r.ID, now)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() > 0 {
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.CommandsTopic(r.Host))
		return true, err
	}
	if r.ResumePrompt != "" {
		return true, nil
	}
	var inputPending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_run_events ev
		WHERE ev.run_id=$1 AND ev.kind='input' AND NOT EXISTS (
			SELECT 1 FROM workflow_run_input_deliveries d WHERE d.event_id=ev.id))`, r.ID).Scan(&inputPending); err != nil || inputPending {
		return inputPending, err
	}
	const why = "The queued message is no longer available. Resume the run or send new input."
	if err := e.event(ctx, tx, r, "stalled", ptr(r.Step), nil, why); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET status='stalled', error=$2, resume_queued_at=NULL,
		resume_event_id=NULL, queue_reason='',updated_at=$3 WHERE id=$1`, r.ID, why, now)
	return false, err
}

// resumeAnswered dequeues a previously answered waiting run, unparking its orchestrator and any
// parked sub-agents, and delivering the saved reply prompt.
func (e *Engine) resumeAnswered(ctx context.Context, tx pgx.Tx, r run) error {
	if err := e.sendResumePrompt(ctx, tx, r); err != nil {
		return err
	}
	now := e.Now()
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs
		SET status = $2, park_command = NULL, resume_queued_at = NULL, resume_prompt = '', resume_event_id = NULL,
		    queue_reason = '', idle_since = NULL, idle_observation = '', updated_at = $3
		WHERE id = $1`, r.ID, Running, now); err != nil {
		return err
	}
	r.Status = Running
	r.ResumeQueuedAt = nil
	return e.refreshActivity(ctx, tx, r)
}

// A transcript chat already has its own command. Only send an additional
// prompt when the workflow has saved one, then deliver any further inputs.
func (e *Engine) sendResumePrompt(ctx context.Context, tx pgx.Tx, r run) error {
	if r.ResumePrompt == "" {
		return e.deliverQueuedInputs(ctx, tx, r, nil)
	}
	var msg hostclient.AgentArgs
	if r.ResumeOptions != nil {
		msg = *r.ResumeOptions
	}
	// A reply may still be waiting for its park to finish. A retry of a
	// failed wake has already cleared park_command and saved its own list.
	if r.ParkCommand != nil {
		var err error
		if msg.AfterCommand, err = e.cancelOrAwaitPark(ctx, tx, r.ParkCommand); err != nil {
			return err
		}
		if msg.UnparkAgents, err = e.parkedSubAgents(ctx, tx, r.ParkCommand, r.Orchestrator); err != nil {
			return err
		}
	}
	lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
	if err != nil {
		return err
	}
	msg.Text = r.ResumePrompt
	c, err := e.sendToOrchestrator(ctx, tx, r, lost, msg)
	if err != nil {
		return err
	}
	if r.ResumeEventID != nil {
		if err := e.carried(ctx, tx, r, []input{{Event: *r.ResumeEventID}}, "original", &c.ID); err != nil {
			return err
		}
	}
	return e.deliverQueuedInputs(ctx, tx, r, &c.ID)
}

// MessageTx gives account's live run more to go on: what arrived later in the thread that started
// it (an email). While it is queued or its project is being found, it joins the run's input, which the orchestrator
// starts with; once the orchestrator runs, it goes to it as a message. It cannot reach an
// orchestrator that is being started, and refuses a run that is over.
func (e *Engine) MessageTx(ctx context.Context, tx pgx.Tx, account int64, runID, what, text string) error {
	r, err := e.lockQueueAndRun(ctx, tx, account, runID)
	if err != nil {
		return err
	}
	return e.messageLocked(ctx, tx, r, what, text)
}

// messageLocked is MessageTx for r, locked under its host's queue lock.
func (e *Engine) messageLocked(ctx context.Context, tx pgx.Tx, r run, what, text string) error {
	if err := agenttext.Validate(what + "\n" + text); err != nil {
		return bad("%s", err)
	}
	if err := r.notFixed(); err != nil {
		return err
	}
	switch r.Status {
	case Succeeded, Failed, Canceled:
		return conflict("the run is over (%s)", r.Status)
	case StartingOrchestrator:
		return conflict("the run's orchestrator was still starting")
	case Waiting:
		// Keep a waiting run parked so it does not unpark and consume host memory before Zach
		// answers; buffer the follow-up message and deliver it alongside the reply on resume.
		return e.messageLater(ctx, tx, r, what, text)
	case FindingProject, Queued, WaitingDependency, DependencyBlocked:
		if r.ResumeQueuedAt != nil {
			event, err := e.eventID(ctx, tx, r, "message", nil, nil, what)
			if err != nil {
				return err
			}
			// The wake-up is recorded as the delivery of the event the prompt already has, or of this one.
			_, err = tx.Exec(ctx, `UPDATE workflow_runs SET resume_prompt = resume_prompt || $2,
				resume_event_id = coalesce(resume_event_id, $4), updated_at = $3 WHERE id = $1`,
				r.ID, "\n\n"+what+":\n\n"+text, e.Now(), event)
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET input = input || $2, updated_at = $3 WHERE id = $1",
			r.ID, "\n\n"+what+":\n\n"+text, e.Now()); err != nil {
			return err
		}
		return e.event(ctx, tx, r, "message", nil, nil, what)
	}
	if leaving, err := goingHome(ctx, tx, r); err != nil {
		return err
	} else if leaving {
		return e.messageLater(ctx, tx, r, what, text)
	}
	continuation, err := pendingContinuation(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if continuation != nil {
		addition := "\n\n" + what + ":\n\n" + text
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET input=input || $2 WHERE id=$1", r.ID, addition); err != nil {
			return err
		}
		// A not-yet-delivered continuation can take the email in its first prompt. One that carries
		// inputs again (sendToOrchestrator) does not: the email needs a delivery record of its own.
		tag, err := tx.Exec(ctx, `UPDATE commands SET args=jsonb_set(args,'{text}',to_jsonb((args->>'text') || $2::text)) WHERE id=$1 AND status='queued'
			AND NOT EXISTS (SELECT 1 FROM workflow_run_input_deliveries d WHERE d.command_id=commands.id)`, *continuation, addition)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return e.event(ctx, tx, r, "message", nil, nil, what)
		}
	}
	waiting := ""
	if r.Status == Waiting || r.Status == ParkedSignoff {
		waiting = "\n\nYou are still waiting on Zach's reply to your note: this is not it."
	}
	prompt := fmt.Sprintf("%s:\n\n%s%s", what, text, waiting) + carryOn
	return e.sendInput(ctx, tx, r, "message", what, prompt, continuation)
}

const carryOn = "\n\nDecide what it means for the run, and carry on."

// pendingContinuation is the continue_email command the run waits on, if any: what is sent to its
// orchestrator meanwhile goes after it.
func pendingContinuation(ctx context.Context, tx pgx.Tx, runID string) (id *string, err error) {
	err = tx.QueryRow(ctx, `SELECT c.id::text FROM workflow_runs r LEFT JOIN commands c ON c.id=r.pending_command AND c.kind='continue_email' WHERE r.id=$1`, runID).Scan(&id)
	return id, err
}

// messageLater keeps a message for r's next prompt: the one with its answer, or its start at home.
func (e *Engine) messageLater(ctx context.Context, tx pgx.Tx, r run, what, text string) error {
	if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET resume_prompt = resume_prompt || $2, updated_at = $3 WHERE id = $1",
		r.ID, "\n\n"+what+":\n\n"+text, e.Now()); err != nil {
		return err
	}
	return e.event(ctx, tx, r, "message", nil, nil, what)
}

// AddInput sends a note from the run page to an existing orchestrator. storedAsSecret says the text looked
// like a secret and was stored as one, not sent as text (sealInput).
func (e *Engine) AddInput(ctx context.Context, account int64, runID, text string) (storedAsSecret bool, _ error) {
	if err := agenttext.Validate(text); err != nil {
		return false, bad("%s", err)
	}
	if strings.TrimSpace(text) == "" {
		return false, bad("additional input needs text")
	}
	if strings.ContainsRune(text, 0) {
		return false, bad("additional input cannot contain a NUL character")
	}
	err := e.forAccount(ctx, account, runID, func(tx pgx.Tx, r run) (err error) {
		storedAsSecret, err = e.addInputLocked(ctx, tx, account, r, text)
		return err
	})
	return storedAsSecret && err == nil, err
}

func (e *Engine) addInputLocked(ctx context.Context, tx pgx.Tx, account int64, r run, text string) (storedAsSecret bool, _ error) {
	if err := agenttext.Validate(text); err != nil {
		return false, bad("%s", err)
	}
	if err := r.notFixed(); err != nil {
		return false, err
	}
	if r.Status == Waiting || r.Status == ParkedSignoff {
		return false, conflict("the orchestrator is asking you a question; use the reply box")
	}
	switch r.Status {
	case Succeeded, Failed, Canceled:
		return false, conflict("additional input cannot be sent to a finished run (%s)", audit.Words(r.Status))
	case WaitingDependency, DependencyBlocked, Queued, FindingProject, StartingOrchestrator, Running, Stalled:
	default:
		return false, conflict("additional input cannot be sent in status %s", audit.Words(r.Status))
	}
	// Enrolled host names can be reused. Hold ownership until the message commits.
	var host string
	if err := tx.QueryRow(ctx, "SELECT host FROM host_keys WHERE host=$1 AND account_id=$2 FOR KEY SHARE", r.Host, account).Scan(&host); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, conflict("this run's host is no longer enrolled in this account")
		}
		return false, err
	}
	actor := apiActorFrom(ctx)
	if actor.KeyID != "" && stepRequiresHumanSignoff(r) {
		return false, forbidden("API-key steering input is refused during human sign-off; reply in Intelligence")
	}
	mcpActor := mcpActorFrom(ctx)
	if mcpActor.TokenID != "" {
		if stepRequiresHumanSignoff(r) {
			return false, forbidden("MCP steering input is refused during human sign-off; the human must respond in Intelligence")
		}
		// The run row is locked, so concurrent MCP inputs count each other.
		var sent int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events
			WHERE run_id = $1 AND kind = 'input' AND mcp_token_id IS NOT NULL AND at > $2`,
			r.ID, e.Now().Add(-MCPInputWindow)).Scan(&sent); err != nil {
			return false, err
		}
		if sent >= MaxMCPInputsPerRun {
			return false, conflict("rate limit reached: MCP clients already sent %d inputs to this run in the last %s; wait for the run to progress or ask the human", sent, MCPInputWindow)
		}
	}
	if hostActor := hostActorFrom(ctx); hostActor.Host != "" {
		if hostActor.Host == r.Host {
			if err := r.checkAgentInput(strings.TrimSpace(hostActor.AgentID)); err != nil {
				return false, err
			}
		}
		if stepRequiresHumanSignoff(r) {
			return false, forbidden("an agent's input is refused during human sign-off; the human must respond in Intelligence")
		}
		// The run row is locked, so concurrent host inputs count each other.
		var sent int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events
			WHERE run_id = $1 AND kind = 'input' AND actor_host IS NOT NULL AND at > $2`,
			r.ID, e.Now().Add(-HostInputWindow)).Scan(&sent); err != nil {
			return false, err
		}
		if sent >= MaxHostInputsPerRun {
			return false, conflict("rate limit reached: agents already sent %d inputs to this run with host keys in the last %s; wait for the run to progress or ask the human", sent, HostInputWindow)
		}
	}
	text, storedAsSecret, err := e.sealInput(ctx, tx, r, text)
	if err != nil {
		return false, err
	}
	leaving, err := goingHome(ctx, tx, r)
	if err != nil {
		return false, err
	}
	if leaving || (r.Status != Running && r.Status != Stalled) || r.Orchestrator == "" {
		return storedAsSecret, e.recordQueuedInput(ctx, tx, r, text)
	}
	prompt := formatInputPrompt(inputSourceFrom(ctx), text)
	continuation, err := pendingContinuation(ctx, tx, r.ID)
	if err != nil {
		return false, err
	}
	return storedAsSecret, e.sendInput(ctx, tx, r, "input", text, prompt, continuation)
}

// sendInput records the new input and any redeliveries with their shared command.
func (e *Engine) sendInput(ctx context.Context, tx pgx.Tx, r run, kind, eventText, prompt string, continuation *string) error {
	if held, err := e.quotaHold(ctx, tx, r); err != nil || held {
		if err != nil {
			return err
		}
		if kind == "input" {
			return e.recordQueuedInput(ctx, tx, r, eventText)
		}
		return e.queueQuotaMessage(ctx, tx, r, kind, eventText, prompt)
	}
	lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
	if err != nil {
		return err
	}
	if landNoticeFrom(ctx) {
		// Every run on the repository gets one: it is nobody's word to send an uncertain prompt again.
		if restore, err := needsRestore(ctx, tx, r, lost); err != nil {
			return err
		} else if restore {
			return e.holdNotice(ctx, tx, r, kind, eventText, prompt)
		}
	}
	actor := apiActorFrom(ctx)
	why := "Resumed: new input arrived for the existing orchestrator."
	if mcp := mcpActorFrom(ctx); mcp.TokenID != "" {
		why = fmt.Sprintf("Resumed: new input from MCP token %s arrived for the existing orchestrator.", shortRef(mcp.TokenID))
	} else if host := hostActorFrom(ctx); host.Host != "" {
		why = fmt.Sprintf("Resumed: new input from an agent on host %q arrived for the existing orchestrator.", host.Host)
	} else if actor.KeyID != "" {
		why = fmt.Sprintf("Resumed: new input from API key %q arrived for the existing orchestrator.", actor.KeyName)
	}
	if err := e.unstall(ctx, tx, r, why); err != nil {
		return err
	}
	msg := hostclient.AgentArgs{AgentID: r.Orchestrator, AfterCommand: continuation, Text: prompt}
	if queued, err := e.wakeRun(ctx, tx, r, kind, eventText, msg); err != nil || queued {
		return err
	}
	if !landNoticeFrom(ctx) {
		if err := goesOn(ctx, tx, r.ID); err != nil {
			return err
		}
	}
	c, err := e.sendToOrchestrator(ctx, tx, r, lost, msg)
	if err != nil {
		return err
	}
	return e.recordInput(ctx, tx, r, kind, ptr(r.Step), eventText, c.ID)
}

func (e *Engine) RunStatus(ctx context.Context, tx pgx.Tx, account int64, runID string) (status, workflowID string, err error) {
	err = tx.QueryRow(ctx, "SELECT status, workflow_id::text FROM workflow_runs WHERE id = $1 AND account_id = $2", runID, account).Scan(&status, &workflowID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return status, workflowID, err
}

func (e *Engine) lockRun(ctx context.Context, tx pgx.Tx, account int64, runID string) (run, error) {
	if !uuidRe.MatchString(runID) {
		return run{}, ErrNotFound
	}
	return scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.account_id = $2 FOR UPDATE OF r", runID, account))
}

// stepRequiresHumanSignoff says only Zach's browser approval moves r past its step: a sign-off
// step with requireHumanSignoff, or any sign-off step of a V2 run (one the policy approved has
// moved on by itself; see autoApproved).
func stepRequiresHumanSignoff(r run) bool {
	return r.Step >= 0 && r.Step < len(r.Def.Steps) &&
		r.Def.Steps[r.Step].Kind == KindSignoff &&
		(r.Def.Steps[r.Step].RequireHumanSignoff || r.Runtime == RuntimeContainer)
}

// hasHumanSignoffApproval reports whether the current visit to step has an ask followed by an
// explicit typed approval event (kind='signoff_approved', api_key_id IS NULL), from Zach's browser
// or an agent approval token he granted the approve action, strictly after the latest ask on this
// visit. Plain replies, rejections, email replies, API-key calls, and approvals from earlier
// visits, before a re-ask or ended by a move (moved_approval.go) never satisfy this check.
func hasHumanSignoffApproval(ctx context.Context, tx pgx.Tx, runID string, step int) (bool, error) {
	var visitStart int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM workflow_run_events
		WHERE run_id = $1 AND to_step = $2`, runID, step).Scan(&visitStart); err != nil {
		return false, err
	}
	var askID int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM workflow_run_events
		WHERE run_id = $1 AND kind = 'ask' AND step = $2 AND id > $3`, runID, step, visitStart).Scan(&askID); err != nil {
		return false, err
	}
	if askID == 0 {
		return false, nil
	}
	var approved bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_run_events
		WHERE run_id = $1 AND kind = 'signoff_approved' AND step = $2 AND api_key_id IS NULL AND mcp_token_id IS NULL AND actor_host IS NULL AND id > $3
		AND NOT EXISTS (SELECT 1 FROM signoff_changes c WHERE c.run_id = $1 AND c.approved_event_id = workflow_run_events.id AND c.hold_state NOT IN ('', 'released'))
		AND NOT EXISTS (SELECT 1 FROM workflow_run_events x WHERE x.run_id = $1 AND x.kind = '`+approvalEnded+`' AND x.id > workflow_run_events.id))`,
		runID, step, askID).Scan(&approved); err != nil {
		return false, err
	}
	return approved, nil
}

// cancelNeedsHumanAsk refuses a cancel move no human asked for since the run last asked or moved.
const cancelNeedsHumanAsk = "cancel is only allowed when a human reply or input arrived after the latest ask or status move; use fail if the run cannot be done, or ask to check with Zach."

// hasHumanMessageSinceLastAskOrStatus reports whether the run has a human reply or input
// strictly after its latest ask, status, or step move. Non-human replies and inputs (API keys,
// MCP clients, host agents, agent approval tokens, and automatic standing inputs) do not count. Nor does
// an input whose caller alone says that it is not the human's: a message a move carried (carryMessages), or
// one whose token or API key is deleted.
func hasHumanMessageSinceLastAskOrStatus(ctx context.Context, tx pgx.Tx, runID string) (bool, error) {
	var humanID int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM workflow_run_events
		WHERE run_id = $1
		  AND kind IN ('reply', 'input')
		  AND api_key_id IS NULL
		  AND mcp_token_id IS NULL
		  AND actor_host IS NULL
		  AND agent_token_id IS NULL
		  AND standing_input_id IS NULL
		  AND (kind = 'reply' OR coalesce(caller->>'kind', 'browser') IN ('browser', 'server'))`, runID).Scan(&humanID); err != nil {
		return false, err
	}
	if humanID == 0 {
		return false, nil
	}
	var latestMoveID int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM workflow_run_events
		WHERE run_id = $1
		  AND kind IN ('ask', 'status', 'next', 'skip', 'back')`, runID).Scan(&latestMoveID); err != nil {
		return false, err
	}
	return humanID > latestMoveID, nil
}

// Cancel ends account's run and stops its agents (stopRunAgents).
func (e *Engine) Cancel(ctx context.Context, account int64, runID string) error {
	return e.CancelWithReason(ctx, account, runID, "")
}

func validateCancelReason(reason string) error {
	if strings.ContainsRune(reason, 0) {
		return bad("cancel reason cannot contain a NUL character")
	}
	if err := agenttext.Validate(reason); err != nil {
		return bad("%s", err)
	}
	return nil
}

// CancelWithReason ends account's run with an optional reason recorded on the cancel event.
func (e *Engine) CancelWithReason(ctx context.Context, account int64, runID, reason string) error {
	reason = strings.TrimSpace(reason)
	if err := validateCancelReason(reason); err != nil {
		return err
	}
	var endedTitle string
	err := e.forAccount(ctx, account, runID, func(tx pgx.Tx, r run) error {
		endedTitle = runLabel(r)
		return e.cancelRunTx(ctx, tx, r, reason)
	})
	if err == nil {
		e.wakeWaitersBestEffort(ctx, account, runID, endedTitle, Canceled)
		e.reconcileDependenciesBestEffort(ctx)
	}
	return err
}

// cancelRunTx cancels locked run r inside tx, stopping its running agents/container while keeping
// its git branch, recording a cancel event with any actor on ctx, and sending no failure notice.
func (e *Engine) cancelRunTx(ctx context.Context, tx pgx.Tx, r run, reason string) error {
	switch r.Status {
	case Succeeded, Failed, Canceled:
		return conflict("this run is already over (%s)", audit.Words(r.Status))
	}
	if err := e.cancelFixedAction(ctx, tx, r); err != nil {
		return err
	}
	if err := e.cancelDirectRun(ctx, tx, r, reason); err != nil {
		return err
	}
	// A container run's agents go with its container (below).
	if err := e.stopRunAgents(ctx, tx, r, ""); err != nil {
		return err
	}
	if r.Runtime == RuntimeContainer && r.Host != "" {
		if err := e.archiveRun(ctx, tx, r); err != nil {
			return err
		}
	} else if r.Runtime == RuntimeContainer && r.Host == "" {
		var lostHost string
		if err := tx.QueryRow(ctx, `SELECT lost_host FROM run_placements WHERE run_id = $1`, r.ID).Scan(&lostHost); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if lostHost != "" {
			if err := scheduler.ArmAbandonedCleanupTx(ctx, tx, r.Account, r.ID, lostHost, scheduler.CleanupReasonTerminalLoss, e.Now()); err != nil {
				return err
			}
		}
	}
	if _, err := e.resolveModelWait(ctx, tx, r.ID, "canceled"); err != nil {
		return err
	}
	if err := fleet.CaptureWorkflowAgents(ctx, tx, r.Host, r.ID, e.Now()); err != nil {
		return err
	}
	cancelText := reason
	if actor := apiActorFrom(ctx); actor.KeyID != "" {
		cancelText = fmt.Sprintf("Canceled by API key %q", actor.KeyName)
	}
	note, err := savedWorkNote(ctx, tx, r.ID) // a run on its way off a devbox (handover.go)
	if err != nil {
		return err
	}
	cancelText = strings.TrimSpace(cancelText + " " + note)
	if err := e.cancelEvent(ctx, tx, r, nil, cancelText); err != nil {
		return err
	}
	if err := e.noteUnansweredSteers(ctx, tx, r, Canceled); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, pending_command = NULL, start_retry_at=NULL, start_retry_queued=false,
		park_command = NULL, resume_queued_at = NULL, resume_prompt = '', resume_event_id = NULL, queue_reason = '',
		updated_at = $3, finished_at = $3 WHERE id = $1`,
		r.ID, Canceled, e.Now())
	return err
}

func (e *Engine) forAccount(ctx context.Context, account int64, runID string, f func(pgx.Tx, run) error) error {
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := e.lockQueueAndRun(ctx, tx, account, runID)
		if err != nil {
			return err
		}
		return f(tx, r)
	})
}

func orNone(repo string) string {
	if repo == "" {
		return "none (the home directory)"
	}
	return repo
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func stepIDs(steps []Step) []string {
	out := make([]string, len(steps))
	for i, s := range steps {
		out[i] = s.ID
	}
	return out
}
