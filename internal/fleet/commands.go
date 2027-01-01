package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/settings"
)

var (
	ErrArchivedAgent = errors.New("agent was archived and is read-only")
	// ErrUnknownHost refuses a command for a host that has never connected.
	ErrUnknownHost = errors.New("no such host")
	// ErrUnknownCommand: no command with that id for that host.
	ErrUnknownCommand = errors.New("no such command")
)

// BadCommandError refuses a command whose kind or arguments do not parse (hostclient.ParseCommand).
type BadCommandError struct{ Err error }

func (e *BadCommandError) Error() string { return e.Err.Error() }
func (e *BadCommandError) Unwrap() error { return e.Err }

// Command is a command and how far it got (the commands table).
type Command struct {
	ID             string          `json:"id"`
	Host           string          `json:"host"`
	Kind           string          `json:"kind"`
	Args           json.RawMessage `json:"args"`
	Status         string          `json:"status"`
	Result         json.RawMessage `json:"result,omitempty"`
	Error          string          `json:"error,omitempty"`
	Attempts       int             `json:"attempts"`
	CreatedAt      time.Time       `json:"createdAt"`
	ExpiresAt      time.Time       `json:"expiresAt"`
	SentAt         time.Time       `json:"sentAt,omitzero"`
	StartedAt      time.Time       `json:"startedAt,omitzero"`
	FinishedAt     time.Time       `json:"finishedAt,omitzero"`
	IdempotencyKey string          `json:"idempotencyKey,omitempty"`
}

// Finished reports whether c will not change again (expired can, if a late result arrives).
func (c Command) Finished() bool {
	return c.Status == hostclient.CommandSucceeded || c.Status == hostclient.CommandFailed || c.Status == hostclient.CommandExpired
}

func (c Command) Wire() hostclient.Command {
	return hostclient.Command{ID: c.ID, Kind: c.Kind, Args: c.Args, CreatedAt: c.CreatedAt, ExpiresAt: c.ExpiresAt, IdempotencyKey: c.IdempotencyKey,
		Attempt: c.Attempts}
}

const commandColumns = `id::text, host, kind, args, status, result, error, attempts, created_at, expires_at, sent_at, started_at, finished_at, idempotency_key`

func scanCommand(row pgx.Row) (Command, error) {
	var c Command
	var result []byte
	var sent, started, finished *time.Time
	err := row.Scan(&c.ID, &c.Host, &c.Kind, &c.Args, &c.Status, &result, &c.Error, &c.Attempts, &c.CreatedAt, &c.ExpiresAt,
		&sent, &started, &finished, &c.IdempotencyKey)
	if result != nil {
		c.Result = result
	}
	c.CreatedAt, c.ExpiresAt = c.CreatedAt.UTC(), c.ExpiresAt.UTC()
	c.SentAt, c.StartedAt, c.FinishedAt = deref(sent), deref(started), deref(finished)
	return c, err
}

// Enqueue queues a command someone sends host, created at at, that expires ttl later, and audits
// who sent it: the commands row does not say, and goes with the host.
func (r *Registry) Enqueue(ctx context.Context, host, kind string, args json.RawMessage, ttl time.Duration, at time.Time) (Command, error) {
	return r.EnqueueWithAdmission(ctx, host, kind, args, ttl, at, nil)
}

// EnqueueWithAdmission is Enqueue for a message that may wake a run. admit, given the host and
// agent, returns the id of the run to hold it for until that run has room, or "" to send it at once.
func (r *Registry) EnqueueWithAdmission(ctx context.Context, host, kind string, args json.RawMessage, ttl time.Duration, at time.Time,
	admit func(context.Context, pgx.Tx, string, string) (string, error)) (Command, error) {
	if kind == hostclient.MergeQueueReleaseKind {
		return Command{}, &BadCommandError{errReleaseAuthority}
	}
	if err := refuseOversizedArgs(args); err != nil {
		return Command{}, err
	}
	var c Command
	err := pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		var err error
		parsed, err := hostclient.ParseCommand(kind, args)
		if err != nil {
			return &BadCommandError{err}
		}
		switch kind {
		case hostclient.MergeQueuePlanKind:
			return &BadCommandError{errors.New("only the server plans merge trains")}
		case hostclient.DevboxHeaderWipeKind:
			// destroys the box's disk: only the devbox reconciler queues it (EnqueueTx), at teardown
			return &BadCommandError{errors.New("devbox_header_wipe is queued only by devbox teardown")}
		case hostclient.FixedActionKind:
			// acts on GitHub or the skills library, for a run that was authorized and recorded: only the engine queues it
			return &BadCommandError{errors.New("fixed_action is queued only by a workflow run's fixed step")}
		case hostclient.StopRunAgentsKind:
			// ends processes, on the word of whoever names the run's agents: only the engine does
			return &BadCommandError{errors.New("stop_run_agents is queued only when a workflow run ends")}
		case hostclient.DevboxSyncSSHKind, hostclient.DevboxEnsureRepoKind, hostclient.DevboxCheckReadinessKind, hostclient.DevboxSaveBranchKind,
			hostclient.DevboxUploadSessionsKind:
			return &BadCommandError{fmt.Errorf("%s is queued only by devbox management", kind)}
		}
		var heldFor string
		if a, ok := parsed.(hostclient.AgentArgs); ok {
			var archived bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM archived_workflow_agents WHERE host=$1 AND agent_id=$2)
                AND NOT EXISTS (SELECT 1 FROM agents WHERE host=$1 AND id=$2)`, host, a.AgentID).Scan(&archived); err != nil {
				return err
			}
			if archived {
				return ErrArchivedAgent
			}
			if kind == hostclient.SendMessageKind && admit != nil {
				heldFor, err = admit(ctx, tx, host, a.AgentID)
				if err != nil {
					return err
				}
			}
		}
		c, err = EnqueueWithHoldTx(ctx, tx, host, kind, args, ttl, at, heldFor)
		if err != nil {
			return err
		}
		return auditCommand(ctx, tx, c)
	})
	return c, err
}

// EnqueueWithHoldTx is EnqueueTx with delivery held until runID resumes.
// An empty runID lets the host take the command at once.
func EnqueueWithHoldTx(ctx context.Context, tx pgx.Tx, host, kind string, args json.RawMessage, ttl time.Duration, at time.Time, runID string) (Command, error) {
	c, err := EnqueueTx(ctx, tx, host, kind, args, ttl, at)
	if err == nil && runID != "" {
		_, err = tx.Exec(ctx, `INSERT INTO workflow_run_held_commands(command_id,run_id) VALUES ($1,$2)`, c.ID, runID)
	}
	return c, err
}

var commandTargetID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// auditCommand records c with the ids of what it acts on. Its other args hold prompts, messages
// and paths, and are left out.
func auditCommand(ctx context.Context, tx pgx.Tx, c Command) error {
	account, err := hostAccountIDTx(ctx, tx, c.Host)
	if err != nil {
		return err
	}
	summary := map[string]any{"command_id": c.ID, "kind": c.Kind}
	var target struct {
		AgentID     string `json:"agentId"`
		WorkspaceID string `json:"workspaceId"`
		ScheduleID  string `json:"scheduleId"`
	}
	if err := json.Unmarshal(c.Args, &target); err != nil {
		return err
	}
	for key, id := range map[string]string{"agent_id": target.AgentID, "workspace_id": target.WorkspaceID, "schedule_id": target.ScheduleID} {
		if commandTargetID.MatchString(id) {
			summary[key] = id
		}
	}
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: c.CreatedAt, AccountID: account, Action: "host.command", ObjectType: "host", ObjectID: c.Host, Summary: summary,
	})
}

// EnqueueTx is Enqueue in tx, so a command is queued with whatever else tx changes, or not at
// all. The host hears of it when tx commits.
func EnqueueTx(ctx context.Context, tx pgx.Tx, host, kind string, args json.RawMessage, ttl time.Duration, at time.Time) (Command, error) {
	return EnqueueByTx(ctx, tx, host, kind, args, ttl, nil, at)
}

// EnqueueByTx is EnqueueTx for a command that is of no use to a host that does not get it before by (nil:
// none such). It says nothing of one a host has: that has its whole ttl.
func EnqueueByTx(ctx context.Context, tx pgx.Tx, host, kind string, args json.RawMessage, ttl time.Duration, by *time.Time, at time.Time) (Command, error) {
	if kind == hostclient.MergeQueueReleaseKind {
		return Command{}, &BadCommandError{errReleaseAuthority}
	}
	return enqueueByTx(ctx, tx, host, kind, args, ttl, by, at)
}

func enqueueByTx(ctx context.Context, tx pgx.Tx, host, kind string, args json.RawMessage, ttl time.Duration, by *time.Time, at time.Time) (Command, error) {
	if err := refuseOversizedArgs(args); err != nil {
		return Command{}, err
	}
	parsed, err := hostclient.ParseCommand(kind, args)
	if err != nil {
		return Command{}, &BadCommandError{err}
	}
	if err := checkCommandProvider(ctx, tx, host, parsed); err != nil {
		var disabled *DisabledProviderError
		if errors.As(err, &disabled) {
			return Command{}, &BadCommandError{err}
		}
		return Command{}, err
	}
	var resolveErr error
	args, resolveErr = resolveImages(ctx, tx, host, kind, args)
	if resolveErr != nil {
		return Command{}, &BadCommandError{resolveErr}
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	// Guarantee the command frame sent down the host WebSocket cannot exceed hostclient.MaxFrame.
	frameBytes, err := json.Marshal(hostclient.Frame{
		ID:      1 << 60,
		Type:    "command",
		Command: &hostclient.Command{ID: "00000000-0000-0000-0000-000000000000", Kind: kind, Args: args, CreatedAt: at, ExpiresAt: at.Add(ttl), IdempotencyKey: "00000000-0000-0000-0000-000000000000"},
	})
	if err != nil {
		return Command{}, &BadCommandError{err}
	}
	if len(frameBytes) > hostclient.MaxFrame {
		return Command{}, &BadCommandError{fmt.Errorf("command exceeds maximum host frame size (%d bytes)", hostclient.MaxFrame)}
	}
	var known bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM hosts WHERE name = $1)", host).Scan(&known); err != nil {
		return Command{}, err
	}
	if !known {
		return Command{}, ErrUnknownHost
	}
	c, err := scanCommand(tx.QueryRow(ctx, `INSERT INTO commands (host, kind, args, created_at, expires_at, deliver_by, run_id)
		VALUES ($1, $2, $3, $4, $5, $6, substring($3::jsonb ->> 'runId' FROM '^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$')::uuid) RETURNING `+commandColumns, host, kind, []byte(args), at, at.Add(ttl), by))
	if err != nil {
		return Command{}, err
	}
	_, err = tx.Exec(ctx, notifySQL, CommandsTopic(host))
	return c, err
}

var attachmentRefPrefix = []byte("[attachment:")

// refuseOversizedArgs refuses, before any parsing or credential scan, args whose frame must exceed
// hostclient.MaxFrame. The frame holds args compacted, which drops only whitespace; and without
// escapes or a literal attachment reference, resolveImages returns args unchanged, so the bound
// holds. Other args fall through to the exact check after marshaling.
func refuseOversizedArgs(args json.RawMessage) error {
	if len(args) <= hostclient.MaxFrame || bytes.IndexByte(args, '\\') >= 0 || bytes.Contains(args, attachmentRefPrefix) {
		return nil
	}
	minCompact := len(args)
	for _, ws := range [...]byte{' ', '\t', '\n', '\r'} {
		minCompact -= bytes.Count(args, []byte{ws})
	}
	if minCompact > hostclient.MaxFrame {
		return &BadCommandError{fmt.Errorf("command exceeds maximum host frame size (%d bytes)", hostclient.MaxFrame)}
	}
	return nil
}

// Command is one command; pgx.ErrNoRows when there is none.
func (r *Registry) Command(ctx context.Context, id string) (Command, error) {
	if !uuidRe.MatchString(id) {
		return Command{}, pgx.ErrNoRows
	}
	return scanCommand(r.p.QueryRow(ctx, "SELECT "+commandColumns+" FROM commands WHERE id = $1", id))
}

// ExpireCommands expires overdue deliveries among ids, including those with no open stream.
func (r *Registry) ExpireCommands(ctx context.Context, ids []string, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	return r.expireCommands(ctx, at, "id = ANY($2::uuid[])", ids)
}

// ExpireUndelivered expires command id if it is past its deliver_by at at with no host having it.
func (r *Registry) ExpireUndelivered(ctx context.Context, id string, at time.Time) error {
	return r.expireCommands(ctx, at, "status = 'queued' AND deliver_by <= $1 AND id = $2::uuid", id)
}

// commandEnds is when an unfinished command ends by itself: at its expiry, or at its deliver_by while no
// host has it (least passes over NULL).
const commandEnds = `least(expires_at, CASE status WHEN 'queued' THEN deliver_by END)`

func (r *Registry) expireCommands(ctx context.Context, at time.Time, scope string, value any) error {
	_, err := r.p.Exec(ctx, `WITH expired AS (UPDATE commands SET status = 'expired', finished_at = `+commandEnds+`,
		error = CASE status WHEN 'queued' THEN 'expired before the host was connected to receive it'
		                    ELSE 'expired with no result from the host: it may or may not have run' END
		WHERE `+scope+` AND status IN ('queued', 'sent', 'running') AND `+commandEnds+` <= $1
		  AND NOT EXISTS (SELECT 1 FROM workflow_run_held_commands h WHERE h.command_id=commands.id)
		RETURNING id)
		SELECT pg_notify('`+channel+`', 'command:' || id) FROM expired`, at, value)
	return err
}

type ClaimOptions struct {
	StreamID      string // the claiming stream, which must be the host's now; "" for none (tests)
	Replay        bool   // resend ordinary unfinished commands on connect
	RetryReady    bool   // the stream has acknowledged its report of what the host supports (retry keys, bot lanes)
	ReplayRetries bool   // resend unfinished commands that need it on the first claim after that report
}

// Claim marks eligible commands sent and returns them oldest first. Overdue
// commands expire. A retry delivery, a command for a bot lane's own folder (laneId), and a run's
// branch handed over (devbox_save_branch, handover), requires support reported on the current
// stream: an older host refuses the first's key, and the others' fields and kind. A
// devbox_push_branch that an older server queued is never sent: it pushed a run's branch to GitHub.
// From its deliver_by on, a command goes only to a host that has said it runs it: one it never
// answered for may never have reached it. A host that did get it reports its result unasked.
func (r *Registry) Claim(ctx context.Context, host string, options ClaimOptions, at time.Time) ([]Command, error) {
	if err := r.expireCommands(ctx, at, "host = $2", host); err != nil {
		return nil, err
	}
	if err := RefuseDisabled(ctx, r.p, host, at); err != nil {
		return nil, err
	}
	// A stream takes commands only while it is the host's. One that another has replaced can run on for
	// a while (its connection is dead, or it has not heard yet), and what it marked sent the new
	// one, which sends again what has no result only when it starts, might never look at. FOR SHARE has
	// this and Attach wait for each other, so the new stream's first claim sees all this one took.
	rows, err := r.p.Query(ctx, `WITH current AS MATERIALIZED (
			SELECT 1 FROM hosts WHERE name = $1 AND stream_id = NULLIF($4, '')::uuid FOR SHARE)
		UPDATE commands SET status = CASE WHEN status = 'queued' THEN 'sent' ELSE status END,
		sent_at = coalesce(sent_at, $2), attempts = attempts + 1
		WHERE id IN (SELECT id FROM commands WHERE host = $1 AND expires_at > $2
			AND NOT EXISTS (SELECT 1 FROM workflow_run_held_commands h WHERE h.command_id=commands.id)
			AND (status = 'running' OR deliver_by IS NULL OR deliver_by > $2)
			AND ($4 = '' OR EXISTS (SELECT 1 FROM current))
			-- a bot's turn or gate goes to no host that has stopped being allowed to run them since it was queued
			AND (status <> 'queued' OR kind NOT IN ('bot_turn_start', 'bot_gate_run') OR EXISTS (SELECT 1 FROM hosts WHERE name = $1 AND bot_turns_allowed))
			-- one that may have reached the host is not sent again for a provider that is off now; its result still counts
			AND (status <> 'sent' OR NOT EXISTS (`+settings.ProvidersOffSQL+` AND key = lower(`+launchProviderSQL+`)))
			AND (status = 'queued' OR (status IN ('sent', 'running')
				AND CASE WHEN idempotency_key = '' AND NOT args ? 'laneId' AND NOT args ? 'handover' AND kind <> 'devbox_save_branch' THEN $3::boolean ELSE $6::boolean END))
			AND kind <> 'devbox_push_branch'
			AND ((NOT args ? 'handover' AND kind <> 'devbox_save_branch') OR ($5 AND EXISTS (
				SELECT 1 FROM hosts WHERE name = $1 AND stream_id = NULLIF($4, '')::uuid AND features @> '{start_retry_keys,run_handovers}')))
			AND (NOT args ? 'laneId' OR ($5 AND EXISTS (
				SELECT 1 FROM hosts WHERE name = $1 AND stream_id = NULLIF($4, '')::uuid AND features @> '{start_retry_keys,bot_lanes}')))
			AND (idempotency_key = '' OR ($5 AND EXISTS (
				SELECT 1 FROM hosts WHERE name = $1 AND stream_id = NULLIF($4, '')::uuid AND 'start_retry_keys' = ANY (features))))
			AND (args->>'afterCommand' IS NULL OR EXISTS (
				SELECT 1 FROM commands prior WHERE prior.id::text = commands.args->>'afterCommand' AND prior.host=commands.host
				-- Ordinary sends can depend on the same start. Only a bound startup
				-- steer must lock its unanswered turn for both claim and replay.
				AND (commands.kind<>'send_message' OR prior.kind<>'bot_turn_start' OR NOT EXISTS (
					SELECT 1 FROM bot_messages m WHERE m.steer_command_id=commands.id AND m.steered_at IS NULL)
				OR EXISTS (
					SELECT 1 FROM bot_turns t JOIN bot_messages m ON m.turn_id=t.id
					WHERE m.steer_command_id=commands.id AND m.steered_at IS NULL AND t.start_command_id=prior.id
					  AND t.host=commands.host AND t.agent_id=commands.args->>'agentId' AND t.status='running'
					  AND NOT t.replied AND t.reply_held_at IS NULL AND t.outcome='' FOR SHARE OF t))
				AND (prior.status='succeeded' OR ((commands.kind='continue_email' OR prior.kind='park_agents' OR prior.kind='run_container_remove') AND prior.status IN ('failed','expired')))))
			AND (kind<>'continue_email' OR run_id IS NULL OR EXISTS (
				SELECT 1 FROM workflow_runs r WHERE r.id=commands.run_id AND r.pending_command=commands.id
				AND r.status IN ('running','waiting','stalled')))
			-- A follow-up run goes on with an ended run's orchestrator: not while the host may still be
			-- stopping that agent (or be sent the stop again), or it would stop the follow-up.
			AND (kind<>'continue_email' OR NOT EXISTS (
				SELECT 1 FROM commands stop WHERE stop.host=commands.host AND stop.status IN ('queued','sent','running') AND stop.expires_at > $2
				AND ((stop.kind='stop_run_agents' AND stop.args->'agentIds' ? (commands.args->>'agentId'))
					OR (stop.kind='cancel_agent' AND stop.args->>'agentId'=commands.args->>'agentId'))))
			-- A reconnect or a separate login recovery must not reload an
			-- orchestrator fenced by a Paseo quota handoff.
			AND (kind NOT IN ('send_message','refresh_agent','continue_email') OR args ? 'runContainer'
			  OR NOT EXISTS (SELECT FROM workflow_runs r WHERE r.host=commands.host
			    AND r.runtime='paseo' AND r.orchestrator_recovery IS NOT NULL
			    AND r.orchestrator_recovery->>'old'=commands.args->>'agentId'
			    AND r.orchestrator_recovery->>'phase'<>'resumed'))
            AND NOT EXISTS (SELECT 1 FROM workflow_run_continuations k JOIN workflow_runs r ON r.id=k.run_id
              WHERE k.command_id=commands.id AND (r.status<>'running'
                OR k.event_id<>(SELECT event_id FROM workflow_run_latest_transition WHERE run_id=r.id)))
			FOR UPDATE SKIP LOCKED)
		RETURNING `+commandColumns, host, at, options.Replay, options.StreamID, options.RetryReady, options.ReplayRetries)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Command, error) { return scanCommand(row) })
	slices.SortFunc(out, func(a, b Command) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, err
}

// UpdateCommand records a host's update to one of its commands, received at at. The first result
// stands: a later update (a resent command reporting again) changes nothing. A result for an
// expired command replaces the expiry, as it is what happened.
func (r *Registry) UpdateCommand(ctx context.Context, host string, u hostclient.CommandUpdate, at time.Time) error {
	if !uuidRe.MatchString(u.ID) {
		return ErrUnknownCommand
	}
	var changed bool
	err := pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		var kind string
		var cmdArgs []byte
		var expiry time.Time
		var attempts int
		err := tx.QueryRow(ctx, `SELECT kind,args,expires_at,attempts FROM commands WHERE host=$1 AND id=$2 FOR NO KEY UPDATE`, host, u.ID).Scan(&kind, &cmdArgs, &expiry, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownCommand
		}
		if err != nil {
			return err
		}
		if kind == hostclient.MergeQueueReleaseKind {
			u = trainUpdate(u, host, cmdArgs, attempts, at, expiry)
		}
		var sql string
		args := []any{host, u.ID, at}
		switch u.Status {
		case hostclient.CommandRunning:
			sql = `UPDATE commands SET status = 'running', started_at = coalesce(started_at, $3)
				WHERE host = $1 AND id = $2 AND status IN ('queued', 'sent', 'running')`
		case hostclient.CommandSucceeded, hostclient.CommandFailed:
			var result []byte
			if len(u.Result) > 0 {
				if !json.Valid(u.Result) {
					return errors.New("command result is not JSON")
				}
				result = u.Result
			}
			sql = `UPDATE commands SET status = $4, result = $5, error = $6, finished_at = $3
				WHERE host = $1 AND id = $2 AND status NOT IN ('succeeded', 'failed')
				RETURNING kind, args, created_at`
			args = append(args, u.Status, result, u.Error)
		default:
			return fmt.Errorf("a host cannot set a command %q", u.Status)
		}
		var createdAt time.Time
		if u.Status == hostclient.CommandRunning {
			tag, err := tx.Exec(ctx, sql, args...)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
		} else {
			err := tx.QueryRow(ctx, sql, args...).Scan(&kind, &cmdArgs, &createdAt)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		changed = true
		if (u.Status == hostclient.CommandSucceeded || (u.Status == hostclient.CommandFailed && kind == hostclient.RunContainerRemoveKind)) && len(u.Result) > 0 {
			var res hostclient.CommandResult
			if json.Unmarshal(u.Result, &res) == nil {
				if kind == hostclient.RunContainerCheckpointKind || kind == hostclient.RunContainerRemoveKind {
					if err := RecordContainerTranscriptsTx(ctx, tx, Command{
						ID: u.ID, Host: host, Kind: kind, Args: cmdArgs, Status: u.Status, CreatedAt: createdAt.UTC(),
					}, res, at); err != nil {
						return err
					}
				}
				// When park_agents succeeds, propagate any sub-agents it archived into queued send_message
				// commands waiting on it via afterCommand so replies landing mid-park unpark them too.
				if u.Status == hostclient.CommandSucceeded && res.ParkedAgents != nil && len(*res.ParkedAgents) > 0 {
					if _, err := tx.Exec(ctx, `UPDATE commands
						SET args = jsonb_set(args, '{unparkAgents}', merged.ids)
						FROM (
							SELECT c.id AS cmd_id, jsonb_agg(DISTINCT a.agent_id ORDER BY a.agent_id) AS ids
							FROM commands c
							CROSS JOIN LATERAL (
								SELECT jsonb_array_elements_text(coalesce(c.args->'unparkAgents', '[]'::jsonb)) AS agent_id
								UNION
								SELECT unnest($3::text[]) AS agent_id
							) a
							WHERE c.host = $1 AND c.kind = 'send_message' AND c.status = 'queued'
							  AND c.args->>'afterCommand' = $2
							  AND a.agent_id <> '' AND a.agent_id <> coalesce(c.args->>'agentId', '')
							GROUP BY c.id
						) merged
						WHERE commands.id = merged.cmd_id
						  AND EXISTS (SELECT 1 FROM commands p WHERE p.id = $2::uuid AND p.kind = 'park_agents')`,
						host, u.ID, *res.ParkedAgents); err != nil {
						return err
					}
				}
			}
		}
		// A finished cleanup may release a waiting email continuation.
		if u.Status == hostclient.CommandSucceeded || u.Status == hostclient.CommandFailed {
			if _, err := tx.Exec(ctx, notifySQL, CommandsTopic(host)); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, notifySQL, CommandTopic(u.ID))
		return err
	})
	if err != nil || changed {
		return err
	}
	var known bool
	if err := r.p.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM commands WHERE host = $1 AND id = $2)", host, u.ID).Scan(&known); err != nil {
		return err
	}
	if !known {
		return ErrUnknownCommand
	}
	return nil
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
