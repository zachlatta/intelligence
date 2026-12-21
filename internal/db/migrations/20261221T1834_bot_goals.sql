-- Bot goals: autonomous multi-round objectives tracked per bot with mandatory self-audit,
-- stall detection, round-budget auto-pause, FIFO queueing (at most one active/auditing goal per
-- bot), and append-only-style lifecycle/checkpoint events (bot_goal_events). bot_turns gains
-- goal_id, goal_round, goal_phase and kind = 'goal'; bot_status gains additive goal summary
-- columns at the end.

CREATE TABLE bot_goals (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id            uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    thread_id         uuid NOT NULL REFERENCES bot_threads(id) ON DELETE CASCADE,
    title             text NOT NULL CHECK (length(title) BETWEEN 1 AND 160),
    objective         text NOT NULL CHECK (objective <> ''),
    criteria          text NOT NULL DEFAULT '',
    status            text NOT NULL DEFAULT 'active'
                          CHECK (status IN ('queued', 'active', 'auditing', 'needs_input', 'paused', 'completed', 'canceled')),
    created_by        text NOT NULL DEFAULT 'owner'
                          CHECK (created_by IN ('owner', 'bot', 'routine', 'delegate')),
    created_by_bot_id uuid REFERENCES bots(id) ON DELETE SET NULL,
    source_turn_id    uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    source_routine_id uuid REFERENCES bot_routines(id) ON DELETE SET NULL,
    round_count       integer NOT NULL DEFAULT 0 CHECK (round_count >= 0),
    max_rounds        integer NOT NULL DEFAULT 12 CHECK (max_rounds >= 1 AND max_rounds <= 100),
    stall_count       integer NOT NULL DEFAULT 0 CHECK (stall_count >= 0),
    stall_limit       integer NOT NULL DEFAULT 3 CHECK (stall_limit >= 1 AND stall_limit <= 20),
    audit_done        boolean NOT NULL DEFAULT false,
    tokens_used       bigint NOT NULL DEFAULT 0 CHECK (tokens_used >= 0),
    elapsed_ms        bigint NOT NULL DEFAULT 0 CHECK (elapsed_ms >= 0),
    last_progress     text NOT NULL DEFAULT '',
    blocked_reason    text NOT NULL DEFAULT '',
    pause_reason      text NOT NULL DEFAULT '',
    audit_summary     text NOT NULL DEFAULT '',
    next_round_after  timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    completed_at      timestamptz
);

-- At most one actively running or auditing goal loop per bot; extra goals queue FIFO.
CREATE UNIQUE INDEX bot_goals_one_running ON bot_goals (bot_id) WHERE status IN ('active', 'auditing');
CREATE INDEX bot_goals_bot_status ON bot_goals (bot_id, status, created_at);
CREATE INDEX bot_goals_account ON bot_goals (account_id, updated_at DESC);

COMMENT ON TABLE bot_goals IS 'Autonomous multi-round goals assigned to or self-created by a bot, orchestrated server-side with checkpointing, mandatory self-audit, stall detection and round budgets';
COMMENT ON COLUMN bot_goals.account_id IS 'Account that owns this goal';
COMMENT ON COLUMN bot_goals.bot_id IS 'Bot pursuing this goal';
COMMENT ON COLUMN bot_goals.thread_id IS 'Chat thread where this goal runs and reports';
COMMENT ON COLUMN bot_goals.title IS 'Short display title (at most 160 characters)';
COMMENT ON COLUMN bot_goals.objective IS 'Full objective text for the bot to accomplish';
COMMENT ON COLUMN bot_goals.criteria IS 'Verifiable finish criteria checked during the mandatory self-audit round';
COMMENT ON COLUMN bot_goals.status IS 'Lifecycle status: queued, active, auditing, needs_input, paused, completed or canceled';
COMMENT ON COLUMN bot_goals.created_by IS 'How the goal was created: owner (/goal or UI), bot (self-created), routine or delegate (from primary bot)';
COMMENT ON COLUMN bot_goals.created_by_bot_id IS 'Bot that created or delegated this goal, when applicable';
COMMENT ON COLUMN bot_goals.source_turn_id IS 'Turn that created this goal, when applicable';
COMMENT ON COLUMN bot_goals.source_routine_id IS 'Routine that surfaced this goal, when applicable';
COMMENT ON COLUMN bot_goals.round_count IS 'Number of completed goal rounds so far';
COMMENT ON COLUMN bot_goals.max_rounds IS 'Maximum work rounds before auto-pausing (1..100, default 12)';
COMMENT ON COLUMN bot_goals.stall_count IS 'Consecutive rounds without progress or explicit checkpoint';
COMMENT ON COLUMN bot_goals.stall_limit IS 'Consecutive stalled rounds before auto-pausing (1..20, default 3)';
COMMENT ON COLUMN bot_goals.audit_done IS 'True once the mandatory self-audit round has passed';
COMMENT ON COLUMN bot_goals.tokens_used IS 'Cumulative tokens attributed to this goal''s turns';
COMMENT ON COLUMN bot_goals.elapsed_ms IS 'Cumulative execution time across this goal''s turns, in milliseconds';
COMMENT ON COLUMN bot_goals.last_progress IS 'Most recent checkpoint progress summary';
COMMENT ON COLUMN bot_goals.blocked_reason IS 'Why the goal is waiting on owner input (needs_input)';
COMMENT ON COLUMN bot_goals.pause_reason IS 'Why the goal was paused (owner, stalled, max_rounds_reached, turn_failed, ...)';
COMMENT ON COLUMN bot_goals.audit_summary IS 'Summary recorded when the self-audit round passed';
COMMENT ON COLUMN bot_goals.next_round_after IS 'Earliest time the engine may enqueue the next round';
COMMENT ON COLUMN bot_goals.completed_at IS 'When the goal completed; NULL otherwise';

ALTER TABLE bot_goals ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_goals FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE bot_goal_events (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id    bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    goal_id       uuid NOT NULL REFERENCES bot_goals(id) ON DELETE CASCADE,
    bot_id        uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    turn_id       uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    round         integer NOT NULL DEFAULT 0,
    kind          text NOT NULL CHECK (kind IN (
                      'created', 'promoted', 'round_started', 'checkpoint',
                      'audit_started', 'audit_passed', 'audit_failed',
                      'needs_input', 'paused', 'resumed', 'stalled',
                      'completed', 'canceled'
                  )),
    decision      text NOT NULL DEFAULT '',
    made_progress boolean NOT NULL DEFAULT true,
    reason        text NOT NULL DEFAULT '',
    summary       text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX bot_goal_events_goal ON bot_goal_events (goal_id, id DESC);
CREATE INDEX bot_goal_events_account ON bot_goal_events (account_id, created_at DESC);

COMMENT ON TABLE bot_goal_events IS 'Lifecycle and per-round checkpoint log for bot_goals';
COMMENT ON COLUMN bot_goal_events.goal_id IS 'Goal this event belongs to';
COMMENT ON COLUMN bot_goal_events.turn_id IS 'Execution turn associated with this event, when applicable';
COMMENT ON COLUMN bot_goal_events.round IS 'Goal round number at the time of this event';
COMMENT ON COLUMN bot_goal_events.kind IS 'Event kind: created, promoted, round_started, checkpoint, audit_started, audit_passed, audit_failed, needs_input, paused, resumed, stalled, completed or canceled';
COMMENT ON COLUMN bot_goal_events.decision IS 'Checkpoint decision: continue, needs_input, audit or complete (empty for non-checkpoint events)';
COMMENT ON COLUMN bot_goal_events.made_progress IS 'Whether the checkpoint reported forward progress (false increments stall_count)';
COMMENT ON COLUMN bot_goal_events.reason IS 'Optional reason for needs_input, pause or cancellation';
COMMENT ON COLUMN bot_goal_events.summary IS 'Human-readable progress or lifecycle summary';

ALTER TABLE bot_goal_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_goal_events FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Extend bot_turns for goal turns.
ALTER TABLE bot_turns ADD COLUMN goal_id uuid REFERENCES bot_goals(id) ON DELETE SET NULL;
ALTER TABLE bot_turns ADD COLUMN goal_round integer NOT NULL DEFAULT 0;
ALTER TABLE bot_turns ADD COLUMN goal_phase text NOT NULL DEFAULT '' CHECK (goal_phase IN ('', 'work', 'audit'));

ALTER TABLE bot_turns DROP CONSTRAINT IF EXISTS bot_turns_kind_check;
ALTER TABLE bot_turns ADD CONSTRAINT bot_turns_kind_check CHECK (kind IN ('message', 'routine', 'heartbeat', 'goal'));

CREATE INDEX bot_turns_goal ON bot_turns (goal_id, created_at DESC) WHERE goal_id IS NOT NULL;

COMMENT ON COLUMN bot_turns.kind IS 'message (answer the thread''s new messages), routine (a routine fired), heartbeat or goal (an autonomous goal round)';
COMMENT ON COLUMN bot_turns.goal_id IS 'bot_goals.id this turn is working on; NULL for non-goal turns';
COMMENT ON COLUMN bot_turns.goal_round IS '1-indexed goal round number for goal turns (0 otherwise)';
COMMENT ON COLUMN bot_turns.goal_phase IS 'Goal turn phase: work, audit or empty for non-goal turns';

-- Update bot_status additively with active goal summary columns at the end.
DROP VIEW bot_status;
CREATE VIEW bot_status WITH (security_invoker = true) AS
SELECT b.id,
       b.account_id,
       b.slug,
       b.name,
       b.role,
       b.is_primary,
       b.template,
       b.status,
       b.provider,
       b.model,
       b.thinking,
       b.bg_provider,
       b.bg_model,
       b.bg_thinking,
       b.runtime,
       b.host,
       b.repo,
       b.repo_url,
       b.pdw_capabilities,
       b.notify_policy,
       b.quiet_hours,
       b.created_by,
       b.created_by_agent_token_id,
       b.created_at,
       b.updated_at,
       b.deleted_at,
       (SELECT count(*) FROM bot_files f WHERE f.bot_id = b.id) AS files,
       (SELECT count(*) FROM bot_threads th WHERE th.bot_id = b.id AND th.archived_at IS NULL) AS threads,
       (SELECT max(th.last_message_at) FROM bot_threads th WHERE th.bot_id = b.id) AS last_message_at,
       (SELECT count(*) FROM bot_turns t WHERE t.bot_id = b.id AND t.status = 'queued') AS queued_turns,
       a.id AS active_turn_id,
       a.status AS active_turn_status,
       a.host AS active_turn_host,
       (SELECT max(t.finished_at) FROM bot_turns t WHERE t.bot_id = b.id) AS last_turn_finished_at,
       (SELECT count(*) FROM bot_routines r WHERE r.bot_id = b.id AND r.status = 'active') AS active_routines,
       (SELECT count(*) FROM bot_routines r WHERE r.bot_id = b.id AND r.status = 'pending_approval') AS pending_routines,
       b.emoji,
       (SELECT count(*) FROM bot_files f WHERE f.bot_id = b.id AND f.path LIKE 'pages/%.md') AS pages,
       m.role AS last_message_role,
       m.preview AS last_message_preview,
       a.agent_id AS active_turn_agent_id,
       b.model_group_id,
       fg.name AS model_group,
       fg.token AS model_group_token,
       b.bg_model_group_id,
       bg.name AS bg_model_group,
       bg.token AS bg_model_group_token,
       (SELECT count(*) FROM bot_messages x
        WHERE x.bot_id = b.id AND x.role = 'bot'
          AND x.id > coalesce((SELECT rd.last_read_message_id FROM bot_reads rd
                               WHERE rd.account_id = b.account_id AND rd.bot_id = b.id), 0)) AS unread_count,
       g.id AS active_goal_id,
       g.title AS active_goal_title,
       g.status AS active_goal_status,
       g.round_count AS active_goal_round,
       g.max_rounds AS active_goal_max_rounds,
       (SELECT count(*) FROM bot_goals og
        WHERE og.bot_id = b.id AND og.status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')) AS open_goals
FROM bots b
LEFT JOIN LATERAL (
    SELECT t.id, t.status, t.host, t.agent_id FROM bot_turns t
    WHERE t.bot_id = b.id AND t.status IN ('starting', 'running')
    LIMIT 1
) a ON true
LEFT JOIN LATERAL (
    SELECT x.role,
           (SELECT left(l.t, 1000)
            FROM regexp_split_to_table(x.body, E'\n') WITH ORDINALITY AS r(line, n),
                 LATERAL (SELECT btrim(r.line, E' \t\r') AS t, r.n) l
            WHERE l.t <> ''
              AND l.t !~ '^(```|~~~)'
              AND l.t !~ '^([-*_][ \t]*){3,}$'
              AND l.t !~ '^(([#>]+|[-*+]|[0-9]+[.)])[ \t]*)+$'
              AND NOT (l.t ~ '\|' AND l.t ~ '^[-|: \t]+$')
            ORDER BY l.n LIMIT 1) AS preview
    FROM bot_messages x
    WHERE x.bot_id = b.id ORDER BY x.id DESC LIMIT 1
) m ON true
LEFT JOIN model_groups fg ON fg.id = b.model_group_id
LEFT JOIN model_groups bg ON bg.id = b.bg_model_group_id
LEFT JOIN LATERAL (
    SELECT bg.id, bg.title, bg.status, bg.round_count, bg.max_rounds
    FROM bot_goals bg
    WHERE bg.bot_id = b.id AND bg.status IN ('active', 'auditing', 'needs_input')
    ORDER BY CASE WHEN bg.status IN ('active', 'auditing') THEN 0 ELSE 1 END, bg.updated_at DESC
    LIMIT 1
) g ON true;

COMMENT ON VIEW bot_status IS 'Each bot (deleted ones too: deleted_at) with its counts of files, living pages, threads, queued turns, routines and open goals, its newest message (when, its role and its first line with text) and finished turn, its active turn (active_turn_id, _status, _host, _agent_id), its active/auditing/needs_input goal summary, the names and tokens of its model groups (model_group, bg_model_group; NULL for a fixed model), and unread_count: its replies (bot_messages with role bot) past the account''s read cursor (bot_reads)';
COMMENT ON COLUMN bot_status.unread_count IS 'The bot''s messages (role bot: chat replies and routine alerts) newer than bot_reads.last_read_message_id (0 when never read)';
COMMENT ON COLUMN bot_status.active_goal_id IS 'ID of the bot''s current active or auditing goal, or most recent needs_input goal if none is running';
COMMENT ON COLUMN bot_status.active_goal_title IS 'Title of active_goal_id';
COMMENT ON COLUMN bot_status.active_goal_status IS 'Status of active_goal_id (active, auditing or needs_input)';
COMMENT ON COLUMN bot_status.active_goal_round IS 'Completed round count of active_goal_id';
COMMENT ON COLUMN bot_status.active_goal_max_rounds IS 'Maximum rounds configured for active_goal_id';
COMMENT ON COLUMN bot_status.open_goals IS 'Count of the bot''s goals in queued, active, auditing, needs_input or paused status';
