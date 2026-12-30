package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// Goal statuses.
const (
	GoalQueued     = "queued"
	GoalActive     = "active"
	GoalAuditing   = "auditing"
	GoalNeedsInput = "needs_input"
	GoalPaused     = "paused"
	GoalCompleted  = "completed"
	GoalCanceled   = "canceled"
)

// Goal creators.
const (
	GoalCreatedByOwner    = "owner"
	GoalCreatedByBot      = "bot"
	GoalCreatedByRoutine  = "routine"
	GoalCreatedByDelegate = "delegate"
)

// Goal checkpoint decisions.
const (
	GoalDecisionContinue   = "continue"
	GoalDecisionNeedsInput = "needs_input"
	GoalDecisionAudit      = "audit"
	GoalDecisionComplete   = "complete"
)

// Goal turn phases.
const (
	GoalPhaseWork  = "work"
	GoalPhaseAudit = "audit"
)

// Goal limits and defaults.
const (
	DefaultGoalMaxRounds  = 12
	MaxGoalMaxRounds      = 100
	DefaultGoalStallLimit = 3
	MaxGoalStallLimit     = 20
	maxGoalTitleRunes     = 160
	maxGoalTextBytes      = 64 << 10
	maxGoalProgressBytes  = 8 << 10
	goalRoundGap          = 3 * time.Second
	goalAuditGap          = 2 * time.Second
	goalSelfCreateGap     = 2 * time.Second
	goalFailedRetryGap    = 15 * time.Second
)

// Goal is an autonomous multi-round objective tracked for a bot.
type Goal struct {
	ID              string     `json:"id"`
	Account         int64      `json:"-"`
	BotID           string     `json:"botId"`
	ThreadID        string     `json:"threadId"`
	Title           string     `json:"title"`
	Objective       string     `json:"objective"`
	Criteria        string     `json:"criteria"`
	Status          string     `json:"status"`
	CreatedBy       string     `json:"createdBy"`
	CreatedByBotID  *string    `json:"createdByBotId,omitempty"`
	SourceTurnID    *string    `json:"sourceTurnId,omitempty"`
	SourceRoutineID *string    `json:"sourceRoutineId,omitempty"`
	RoundCount      int        `json:"roundCount"`
	MaxRounds       int        `json:"maxRounds"`
	StallCount      int        `json:"stallCount"`
	StallLimit      int        `json:"stallLimit"`
	AuditDone       bool       `json:"auditDone"`
	TokensUsed      int64      `json:"tokensUsed"`
	ElapsedMs       int64      `json:"elapsedMs"`
	LastProgress    string     `json:"lastProgress"`
	BlockedReason   string     `json:"blockedReason"`
	PauseReason     string     `json:"pauseReason"`
	AuditSummary    string     `json:"auditSummary"`
	NextRoundAfter  *time.Time `json:"nextRoundAfter,omitempty" tstype:"string | null"`
	CreatedAt       time.Time  `json:"createdAt" tstype:"string"`
	UpdatedAt       time.Time  `json:"updatedAt" tstype:"string"`
	CompletedAt     *time.Time `json:"completedAt,omitempty" tstype:"string | null"`
}

// GoalEvent is one lifecycle or checkpoint entry in bot_goal_events.
type GoalEvent struct {
	ID           int64     `json:"id"`
	GoalID       string    `json:"goalId"`
	BotID        string    `json:"botId"`
	TurnID       *string   `json:"turnId,omitempty"`
	Round        int       `json:"round"`
	Kind         string    `json:"kind"`
	Decision     string    `json:"decision"`
	MadeProgress bool      `json:"madeProgress"`
	Reason       string    `json:"reason"`
	Summary      string    `json:"summary"`
	CreatedAt    time.Time `json:"createdAt" tstype:"string"`
}

// CreateGoalInput creates a new goal for a bot.
type CreateGoalInput struct {
	Title           string `json:"title"`
	Objective       string `json:"objective"`
	Criteria        string `json:"criteria"`
	ThreadID        string `json:"threadId"`
	MaxRounds       int    `json:"maxRounds"`
	StallLimit      int    `json:"stallLimit"`
	CreatedBy       string `json:"-"`
	CreatedByBotID  string `json:"-"`
	SourceTurnID    string `json:"-"`
	SourceRoutineID string `json:"-"`
	Start           *bool  `json:"start,omitempty"`

	opened  bool // the caller posts the thread's opening message
	replied bool // the caller tells the main chat it started

	asked int64 // the owner's message it is for (bot_goals.asked_message_id)
}

// UpdateGoalInput edits mutable goal fields.
type UpdateGoalInput struct {
	Title      *string `json:"title,omitempty"`
	Objective  *string `json:"objective,omitempty"`
	Criteria   *string `json:"criteria,omitempty"`
	MaxRounds  *int    `json:"maxRounds,omitempty"`
	StallLimit *int    `json:"stallLimit,omitempty"`
}

// CheckpointInput records a bot's per-round decision and progress summary.
type CheckpointInput struct {
	GoalID       string  `json:"id"`
	Decision     string  `json:"decision"`
	Progress     string  `json:"progress"`
	MadeProgress *bool   `json:"madeProgress,omitempty"`
	Reason       string  `json:"reason"`
	Criteria     *string `json:"criteria,omitempty"`
	Check        string  `json:"check,omitempty"` // the check that this turn made of what needs_input asks the owner about (ask_gate.go)
}

const goalColumns = `id::text, account_id, bot_id::text, thread_id::text, title, objective, criteria, status,
	created_by, created_by_bot_id::text, source_turn_id::text, source_routine_id::text,
	round_count, max_rounds, stall_count, stall_limit, audit_done, tokens_used, elapsed_ms,
	last_progress, blocked_reason, pause_reason, audit_summary, next_round_after,
	created_at, updated_at, completed_at`

func scanGoal(row pgx.Row) (Goal, error) {
	var g Goal
	err := row.Scan(
		&g.ID, &g.Account, &g.BotID, &g.ThreadID, &g.Title, &g.Objective, &g.Criteria, &g.Status,
		&g.CreatedBy, &g.CreatedByBotID, &g.SourceTurnID, &g.SourceRoutineID,
		&g.RoundCount, &g.MaxRounds, &g.StallCount, &g.StallLimit, &g.AuditDone, &g.TokensUsed, &g.ElapsedMs,
		&g.LastProgress, &g.BlockedReason, &g.PauseReason, &g.AuditSummary, &g.NextRoundAfter,
		&g.CreatedAt, &g.UpdatedAt, &g.CompletedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, ErrNotFound
	}
	return g, err
}

func scanGoalEvent(row pgx.CollectableRow) (GoalEvent, error) {
	var ev GoalEvent
	err := row.Scan(&ev.ID, &ev.GoalID, &ev.BotID, &ev.TurnID, &ev.Round, &ev.Kind, &ev.Decision, &ev.MadeProgress, &ev.Reason, &ev.Summary, &ev.CreatedAt)
	return ev, err
}

func deriveGoalTitle(title, objective string) (string, error) {
	t := strings.TrimSpace(title)
	if t == "" {
		first := strings.TrimSpace(strings.Split(strings.TrimSpace(objective), "\n")[0])
		t = oneLineText(first)
	} else {
		t = oneLineText(t)
	}
	if t == "" {
		return "", bad("goal title or objective is required")
	}
	if !utf8Valid(t) {
		return "", bad("goal title must be valid UTF-8")
	}
	t = hidePairing(t)
	runes := []rune(t)
	if len(runes) > maxGoalTitleRunes {
		t = strings.TrimSpace(string(runes[:maxGoalTitleRunes-1])) + "…"
	}
	return t, nil
}

func checkGoalText(name, s string, required bool) (string, error) {
	s = strings.TrimSpace(s)
	if required && s == "" {
		return "", bad("goal %s is required", name)
	}
	if len(s) > maxGoalTextBytes || !utf8Valid(s) {
		return "", bad("goal %s must be valid UTF-8 of at most %d bytes", name, maxGoalTextBytes)
	}
	return hidePairing(s), nil
}

func checkGoalBounds(maxRounds, stallLimit int) (int, int, error) {
	if maxRounds == 0 {
		maxRounds = DefaultGoalMaxRounds
	}
	if maxRounds < 1 || maxRounds > MaxGoalMaxRounds {
		return 0, 0, bad("maxRounds must be between 1 and %d", MaxGoalMaxRounds)
	}
	if stallLimit == 0 {
		stallLimit = DefaultGoalStallLimit
	}
	if stallLimit < 1 || stallLimit > MaxGoalStallLimit {
		return 0, 0, bad("stallLimit must be between 1 and %d", MaxGoalStallLimit)
	}
	return maxRounds, stallLimit, nil
}

func insertGoalEventTx(ctx context.Context, tx pgx.Tx, account int64, goalID, botID, turnID string, round int, kind, decision string, madeProgress bool, reason, summary string, now time.Time) error {
	var turnRef any
	if strings.TrimSpace(turnID) != "" {
		turnRef = strings.TrimSpace(turnID)
	}
	_, err := tx.Exec(ctx, `INSERT INTO bot_goal_events (account_id, goal_id, bot_id, turn_id, round, kind, decision, made_progress, reason, summary, created_at, caller)
		VALUES ($1, $2::uuid, $3::uuid, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		account, goalID, botID, turnRef, round, kind, decision, madeProgress, clipText(reason, maxGoalProgressBytes), clipText(summary, maxGoalProgressBytes), now, audit.Caller(ctx))
	return err
}

func resolveGoalTx(ctx context.Context, tx pgx.Tx, account int64, botID, idOrPrefix string, lock bool) (Goal, error) {
	ref := strings.ToLower(strings.TrimSpace(idOrPrefix))
	if ref == "" {
		return Goal{}, ErrNotFound
	}
	suffix := ""
	if lock {
		suffix = " FOR UPDATE"
	}
	if uuidRe.MatchString(ref) {
		return scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE account_id = $1 AND bot_id = $2::uuid AND id = $3::uuid`+suffix, account, botID, ref))
	}
	// Hex prefix match (allow optional hyphens).
	for _, r := range ref {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || r == '-') {
			return Goal{}, ErrNotFound
		}
	}
	rows, err := tx.Query(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE account_id = $1 AND bot_id = $2::uuid AND id::text LIKE $3 ORDER BY created_at DESC LIMIT 2`+suffix, account, botID, ref+"%")
	if err != nil {
		return Goal{}, err
	}
	defer rows.Close()
	var matches []Goal
	for rows.Next() {
		g, err := scanGoal(rows)
		if err != nil {
			return Goal{}, err
		}
		matches = append(matches, g)
	}
	if err := rows.Err(); err != nil {
		return Goal{}, err
	}
	switch len(matches) {
	case 0:
		return Goal{}, ErrNotFound
	case 1:
		return matches[0], nil
	default:
		return Goal{}, bad("goal prefix %q matches more than one goal; give more characters", idOrPrefix)
	}
}

func enqueueGoalTurnTx(ctx context.Context, tx pgx.Tx, account int64, g Goal, actor string, now time.Time) (string, error) {
	phase := GoalPhaseWork
	if g.Status == GoalAuditing {
		phase = GoalPhaseAudit
	}
	round := g.RoundCount + 1
	var turnID string
	err := tx.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, goal_id, goal_round, goal_phase, created_by, created_at)
		VALUES ($1, $2::uuid, $3::uuid, 'goal', 'foreground', $4::uuid, $5, $6, $7, $8) RETURNING id::text`,
		account, g.BotID, g.ThreadID, g.ID, round, phase, actor, now).Scan(&turnID)
	if err != nil {
		return "", err
	}
	// What the owner said to a round that certainly never started, and the answer the goal waited its
	// turn with (answerGoalTx), are this one's to take.
	if _, err := tx.Exec(ctx, `UPDATE bot_messages SET turn_id = $2::uuid WHERE role = 'user' AND turn_id IN (
		SELECT id FROM bot_turns WHERE goal_id = $1::uuid AND status = 'failed' AND start_failed AND NOT start_uncertain)
		OR goal_id = $1::uuid AND turn_id IS NULL`, g.ID, turnID); err != nil {
		return "", err
	}
	if err := insertGoalEventTx(ctx, tx, account, g.ID, g.BotID, turnID, round, "round_started", "", true, "", fmt.Sprintf("Round %d (%s) queued", round, phase), now); err != nil {
		return "", err
	}
	return turnID, nil
}

// answerGoalTx gives goal g, which waits for the owner, their message m, and the goal goes on with
// it: at once in a round of its own, or, while the bot runs as many goals as it may, first in line after
// those, in the round enqueueGoalTurnTx makes then.
func answerGoalTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, g Goal, m *Message, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE bot_messages SET goal_id = $2::uuid WHERE id = $1`, m.ID, g.ID); err != nil {
		return err
	}
	if err := goalAnsweredTx(ctx, tx, g.ID, *m, now); err != nil {
		return err
	}
	running, err := runningGoalsTx(ctx, tx, b.ID)
	if err != nil {
		return err
	}
	waits := len(running) >= b.goalsAtOnce()
	status, summary := GoalActive, "owner replied"
	if waits {
		status, summary = GoalQueued, "owner replied; waits for goal "+eachGoal(running, " or ", func(r Goal) string { return r.ID[:8] })
	}
	maxRounds := g.MaxRounds
	if g.RoundCount >= maxRounds && maxRounds < MaxGoalMaxRounds { // as resumeGoalTx: it can go on
		maxRounds = min(g.RoundCount+4, MaxGoalMaxRounds)
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_goals SET status = $2, stall_count = 0, blocked_reason = '', pause_reason = '', max_rounds = $3,
		next_round_after = NULL, updated_at = $4 WHERE id = $1::uuid`, g.ID, status, maxRounds, now); err != nil {
		return err
	}
	if err := insertGoalEventTx(ctx, tx, account, g.ID, b.ID, "", g.RoundCount, "resumed", "", true, "", summary, now); err != nil {
		return err
	}
	if waits {
		return postGoalNoticeMessageTx(ctx, tx, account, g, "", fmt.Sprintf("Got it. This goal goes on with your answer as soon as %s is done.",
			eachGoal(running, " or ", func(r Goal) string { return "**" + linkText(r.Title) + "**" })), now.Add(time.Millisecond))
	}
	round := g.RoundCount + 1
	if err := tx.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, trigger_message_id, goal_id, goal_round, goal_phase, created_by, created_at)
		VALUES ($1, $2::uuid, $3::uuid, 'goal', 'foreground', $4, $5::uuid, $6, 'work', $7, $8) RETURNING id::text`,
		account, b.ID, g.ThreadID, m.ID, g.ID, round, m.Author, now).Scan(&m.TurnID); err != nil {
		return err
	}
	if err := insertGoalEventTx(ctx, tx, account, g.ID, b.ID, m.TurnID, round, "round_started", "", true, "", fmt.Sprintf("Round %d (work) queued after owner reply", round), now); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE bot_messages SET turn_id = $2 WHERE id = $1`, m.ID, m.TurnID)
	return err
}

// runningGoalsTx is botID's active and auditing goals, the oldest first.
func runningGoalsTx(ctx context.Context, tx pgx.Tx, botID string) ([]Goal, error) {
	rows, err := tx.Query(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE bot_id = $1::uuid AND status IN ('active', 'auditing') ORDER BY created_at, id`, botID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Goal, error) { return scanGoal(r) })
}

// eachGoal is what say says of each of goals, with sep between.
func eachGoal(goals []Goal, sep string, say func(Goal) string) string {
	out := make([]string, len(goals))
	for i, g := range goals {
		out[i] = say(g)
	}
	return strings.Join(out, sep)
}

func goalNames(goals []Goal) string {
	return eachGoal(goals, "; ", func(g Goal) string { return g.ID[:8] + ": " + g.Title })
}

// promoteNextGoalTx promotes the oldest queued goal of botID to active if the bot runs fewer goals than it
// may, one that waits with the owner's answer first. The caller has the bot's lock.
func promoteNextGoalTx(ctx context.Context, tx pgx.Tx, account int64, botID string, now time.Time) (*Goal, error) {
	b, err := loadBotAny(ctx, tx, account, botID)
	if err != nil {
		return nil, err
	}
	running, err := runningGoalsTx(ctx, tx, botID)
	if err != nil || len(running) >= b.goalsAtOnce() {
		return nil, err
	}
	g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals g
		WHERE account_id = $1 AND bot_id = $2::uuid AND status = 'queued'
		ORDER BY EXISTS (SELECT 1 FROM bot_messages m WHERE m.goal_id = g.id AND m.turn_id IS NULL) DESC, created_at, id LIMIT 1 FOR UPDATE`, account, botID))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_goals SET status = 'active', next_round_after = NULL, updated_at = $2 WHERE id = $1::uuid`, g.ID, now); err != nil {
		return nil, err
	}
	g.Status = GoalActive
	g.NextRoundAfter = nil
	g.UpdatedAt = now
	if err := insertGoalEventTx(ctx, tx, account, g.ID, botID, "", g.RoundCount, "promoted", "", true, "", "Promoted from queue to active", now); err != nil {
		return nil, err
	}
	what := "Started"
	if g.RoundCount > 0 {
		what = "Resumed"
	}
	if err := goalNoteTx(ctx, tx, b, g, what, "", now); err != nil {
		return nil, err
	}
	return &g, nil
}

// promoteGoalsTx promotes as many goals as promoteNextGoalTx finds room for, and answers how many.
func promoteGoalsTx(ctx context.Context, tx pgx.Tx, account int64, botID string, now time.Time) (n int, err error) {
	for {
		g, err := promoteNextGoalTx(ctx, tx, account, botID, now)
		if err != nil || g == nil {
			return n, err
		}
		n++
	}
}

// openGoalThreadTx makes a goal's thread, titled as it is, and unless the caller posts it (opened),
// writes the objective there as what it was asked.
func openGoalThreadTx(ctx context.Context, tx pgx.Tx, b Bot, title, objective, criteria, createdBy, actorName string, opened bool, now time.Time) (string, error) {
	var thread string
	if err := tx.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, created_by, created_at, last_message_at)
		VALUES ($1, $2, $3, $4, $5, $5) RETURNING id::text`, b.Account, b.ID, title, actorName, now).Scan(&thread); err != nil || opened {
		return thread, err
	}
	origin := OriginBot
	switch createdBy {
	case GoalCreatedByOwner:
		origin = OriginOwner
		if !strings.HasPrefix(actorName, ownerActorPrefix) { // an agent's token made it: not the owner's words
			origin = OriginExternalUntrusted
		}
	case GoalCreatedByRoutine:
		origin = OriginRoutine
	}
	if criteria != "" {
		objective += "\n\nFinished when: " + criteria
	}
	_, err := tx.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3, 'user', $4, $5, $6, $7)`, b.Account, b.ID, thread, origin, actorName, hidePairing(objective), now)
	return thread, err
}

// createGoalTx creates a goal inside tx. Caller must hold a lock on bot b.
func createGoalTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, in CreateGoalInput, actorName string, now time.Time) (Goal, error) {
	objective, err := checkGoalText("objective", in.Objective, true)
	if err != nil {
		return Goal{}, err
	}
	title, err := deriveGoalTitle(in.Title, objective)
	if err != nil {
		return Goal{}, err
	}
	criteria, err := checkGoalText("criteria", in.Criteria, false)
	if err != nil {
		return Goal{}, err
	}
	maxRounds, stallLimit, err := checkGoalBounds(in.MaxRounds, in.StallLimit)
	if err != nil {
		return Goal{}, err
	}
	createdBy := strings.TrimSpace(in.CreatedBy)
	if createdBy == "" {
		createdBy = GoalCreatedByOwner
	}
	switch createdBy {
	case GoalCreatedByOwner, GoalCreatedByBot, GoalCreatedByRoutine, GoalCreatedByDelegate:
	default:
		return Goal{}, bad("createdBy must be owner, bot, routine or delegate")
	}
	thread := ""
	if strings.TrimSpace(in.ThreadID) != "" {
		if !uuidRe.MatchString(strings.TrimSpace(in.ThreadID)) {
			return Goal{}, ErrNotFound
		}
		if err := tx.QueryRow(ctx, `SELECT id::text FROM bot_threads WHERE id = $1::uuid AND bot_id = $2::uuid AND account_id = $3 AND archived_at IS NULL`,
			strings.TrimSpace(in.ThreadID), b.ID, account).Scan(&thread); errors.Is(err, pgx.ErrNoRows) {
			return Goal{}, ErrNotFound
		} else if err != nil {
			return Goal{}, err
		}
	}
	if thread == "" { // a thread of its own: it holds up no chat of a bot that runs several turns at once
		if thread, err = openGoalThreadTx(ctx, tx, b, title, objective, criteria, createdBy, actorName, in.opened, now); err != nil {
			return Goal{}, err
		}
	}
	start := true
	if in.Start != nil {
		start = *in.Start
	}
	// those that wait go first
	if start && b.Status == StatusActive {
		if _, err := promoteGoalsTx(ctx, tx, account, b.ID, now); err != nil {
			return Goal{}, err
		}
	}
	running, err := runningGoalsTx(ctx, tx, b.ID)
	if err != nil {
		return Goal{}, err
	}
	var older bool // a paused bot's wait until it goes on
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_goals WHERE bot_id = $1::uuid AND status = 'queued')`, b.ID).Scan(&older); err != nil {
		return Goal{}, err
	}
	status := GoalQueued
	var nextAfter *time.Time
	if start && !older && len(running) < b.goalsAtOnce() {
		status = GoalActive
		if in.SourceTurnID != "" && in.CreatedBy != GoalCreatedByDelegate {
			t := now.Add(goalSelfCreateGap)
			nextAfter = &t
		}
	}
	var createdByBotRef, sourceTurnRef, sourceRoutineRef any
	if strings.TrimSpace(in.CreatedByBotID) != "" {
		createdByBotRef = strings.TrimSpace(in.CreatedByBotID)
	}
	if strings.TrimSpace(in.SourceTurnID) != "" {
		sourceTurnRef = strings.TrimSpace(in.SourceTurnID)
	}
	if strings.TrimSpace(in.SourceRoutineID) != "" {
		sourceRoutineRef = strings.TrimSpace(in.SourceRoutineID)
	}
	g, err := scanGoal(tx.QueryRow(ctx, `INSERT INTO bot_goals (
			account_id, bot_id, thread_id, title, objective, criteria, status,
			created_by, created_by_bot_id, source_turn_id, source_routine_id,
			max_rounds, stall_limit, next_round_after, created_at, updated_at, asked_message_id
		) VALUES (
			$1, $2::uuid, $3::uuid, $4, $5, $6, $7,
			$8, $9, $10, $11,
			$12, $13, $14, $15, $15, nullif($16, 0)
		) RETURNING `+goalColumns,
		account, b.ID, thread, title, objective, criteria, status,
		createdBy, createdByBotRef, sourceTurnRef, sourceRoutineRef,
		maxRounds, stallLimit, nextAfter, now, in.asked))
	if err != nil {
		return Goal{}, err
	}
	if err := insertGoalEventTx(ctx, tx, account, g.ID, b.ID, in.SourceTurnID, 0, "created", "", true, "", fmt.Sprintf("Created (%s): %s", createdBy, title), now); err != nil {
		return Goal{}, err
	}
	if status == GoalActive && !in.replied {
		if err := goalNoteTx(ctx, tx, b, g, "Started", "", now); err != nil {
			return Goal{}, err
		}
	}
	// Enqueue round 1 immediately when starting outside an already-running turn of this bot.
	if status == GoalActive && nextAfter == nil && b.Status == StatusActive {
		if _, err := enqueueGoalTurnTx(ctx, tx, account, g, actorName, now); err != nil {
			return Goal{}, err
		}
	}
	if err := publish(ctx, tx, account, b.ID); err != nil {
		return Goal{}, err
	}
	return g, nil
}

// CreateGoal creates a new goal for the account's bot ref names.
func (s *Store) CreateGoal(ctx context.Context, account int64, actor Actor, botRef string, in CreateGoalInput) (Goal, error) {
	var out Goal
	err := s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, botRef, true)
		if err != nil {
			return err
		}
		if in.CreatedBy == "" {
			in.CreatedBy = GoalCreatedByOwner
		}
		if out, err = createGoalTx(ctx, tx, account, b, in, actor.Name, s.now()); err != nil {
			return err
		}
		return s.useToken(ctx, tx, account, actor, ActionBotMessage, b.ID)
	})
	return out, err
}

// ListGoals lists goals for the account's bot ref names, filtered by statusFilter ("", "all",
// "open", or a specific goal status).
func (s *Store) ListGoals(ctx context.Context, account int64, botRef, statusFilter string, limit int) ([]Goal, error) {
	b, err := loadBot(ctx, s.DB, account, botRef, false)
	if err != nil {
		return nil, err
	}
	return s.listGoalsByBotID(ctx, account, b.ID, statusFilter, limit)
}

func (s *Store) listGoalsByBotID(ctx context.Context, account int64, botID, statusFilter string, limit int) ([]Goal, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	filter := strings.TrimSpace(statusFilter)
	cond := ""
	args := []any{account, botID}
	switch filter {
	case "", "all":
	case "open":
		cond = " AND status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')"
	case GoalQueued, GoalActive, GoalAuditing, GoalNeedsInput, GoalPaused, GoalCompleted, GoalCanceled:
		cond = " AND status = $3"
		args = append(args, filter)
	default:
		return nil, bad("unknown goal status filter %q", filter)
	}
	args = append(args, limit)
	limArg := fmt.Sprintf("$%d", len(args))
	rows, err := s.DB.Query(ctx, `SELECT `+goalColumns+` FROM bot_goals
		WHERE account_id = $1 AND bot_id = $2::uuid`+cond+`
		ORDER BY CASE status
			WHEN 'active' THEN 0
			WHEN 'auditing' THEN 1
			WHEN 'needs_input' THEN 2
			WHEN 'queued' THEN 3
			WHEN 'paused' THEN 4
			ELSE 5
		END,
		CASE WHEN status = 'queued' THEN extract(epoch FROM created_at) ELSE -extract(epoch FROM updated_at) END
		LIMIT `+limArg, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Goal{}
	for rows.Next() {
		g, err := scanGoal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GetGoal reads one goal (by full UUID or unique prefix) and its events (newest first).
func (s *Store) GetGoal(ctx context.Context, account int64, botRef, idOrPrefix string) (Goal, []GoalEvent, error) {
	var g Goal
	var events []GoalEvent
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, botRef, false)
		if err != nil {
			return err
		}
		g, err = resolveGoalTx(ctx, tx, account, b.ID, idOrPrefix, false)
		if err != nil {
			return err
		}
		events, err = loadGoalEventsTx(ctx, tx, g.ID, 100)
		return err
	})
	return g, events, err
}

func loadGoalEventsTx(ctx context.Context, tx pgx.Tx, goalID string, limit int) ([]GoalEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := tx.Query(ctx, `SELECT id, goal_id::text, bot_id::text, turn_id::text, round, kind, decision, made_progress, reason, summary, created_at
		FROM bot_goal_events WHERE goal_id = $1::uuid ORDER BY id DESC LIMIT $2`, goalID, limit)
	if err != nil {
		return nil, err
	}
	ev, err := pgx.CollectRows(rows, scanGoalEvent)
	if err != nil {
		return nil, err
	}
	if ev == nil {
		ev = []GoalEvent{}
	}
	return ev, nil
}

// UpdateGoal updates title, objective, criteria, maxRounds or stallLimit on a goal.
func (s *Store) UpdateGoal(ctx context.Context, account int64, actor Actor, botRef, idOrPrefix string, in UpdateGoalInput) (Goal, error) {
	var out Goal
	err := s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, botRef, true)
		if err != nil {
			return err
		}
		if out, err = updateGoalTx(ctx, tx, account, b.ID, idOrPrefix, in, s.now()); err != nil {
			return err
		}
		return s.useToken(ctx, tx, account, actor, ActionBotMessage, b.ID)
	})
	return out, err
}

func updateGoalTx(ctx context.Context, tx pgx.Tx, account int64, botID, idOrPrefix string, in UpdateGoalInput, now time.Time) (Goal, error) {
	g, err := resolveGoalTx(ctx, tx, account, botID, idOrPrefix, true)
	if err != nil {
		return Goal{}, err
	}
	before := g
	if g.Status == GoalCompleted || g.Status == GoalCanceled {
		return Goal{}, conflict("cannot edit a %s goal", g.Status)
	}
	if in.Objective != nil {
		if g.Objective, err = checkGoalText("objective", *in.Objective, true); err != nil {
			return Goal{}, err
		}
	}
	if in.Title != nil {
		if g.Title, err = deriveGoalTitle(*in.Title, g.Objective); err != nil {
			return Goal{}, err
		}
	}
	if in.Criteria != nil {
		if g.Criteria, err = checkGoalText("criteria", *in.Criteria, false); err != nil {
			return Goal{}, err
		}
	}
	maxR, stallL := g.MaxRounds, g.StallLimit
	if in.MaxRounds != nil {
		maxR = *in.MaxRounds
	}
	if in.StallLimit != nil {
		stallL = *in.StallLimit
	}
	if maxR, stallL, err = checkGoalBounds(maxR, stallL); err != nil {
		return Goal{}, err
	}
	out, err := scanGoal(tx.QueryRow(ctx, `UPDATE bot_goals
		SET title = $2, objective = $3, criteria = $4, max_rounds = $5, stall_limit = $6, updated_at = $7
		WHERE id = $1::uuid RETURNING `+goalColumns,
		g.ID, g.Title, g.Objective, g.Criteria, maxR, stallL, now))
	if err != nil {
		return Goal{}, err
	}
	if err := audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(account), Action: "bot_goal.update", ObjectType: "bot_goal", ObjectID: out.ID,
		Summary: map[string]any{
			"bot_id": botID, "changed_fields": audit.ChangedFields(before, out, "updatedAt"),
			"before": map[string]any{"max_rounds": before.MaxRounds, "stall_limit": before.StallLimit},
			"after":  map[string]any{"max_rounds": out.MaxRounds, "stall_limit": out.StallLimit},
		},
	}); err != nil {
		return Goal{}, err
	}
	return out, publish(ctx, tx, account, botID)
}

func cancelQueuedGoalTurnsTx(ctx context.Context, tx pgx.Tx, goalID, actorName string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', outcome = 'canceled', canceled_by = $2, finished_at = $3
		WHERE goal_id = $1::uuid AND status = 'queued'`, goalID, actorName, now)
	return err
}

// resolveDefaultGoalForActionTx is the goal of botID meant by who names none: one in statuses that works in
// thread (a goal's own; "" for none), else a running one, else the last to change. Between two running goals
// it does not guess.
func resolveDefaultGoalForActionTx(ctx context.Context, tx pgx.Tx, account int64, botID, thread string, statuses []string) (Goal, error) {
	rows, err := tx.Query(ctx, `SELECT `+goalColumns+` FROM bot_goals
		WHERE account_id = $1 AND bot_id = $2::uuid AND status = ANY($3)
		ORDER BY thread_id::text = $4 DESC, CASE status WHEN 'active' THEN 0 WHEN 'auditing' THEN 1 WHEN 'needs_input' THEN 2 WHEN 'paused' THEN 3 ELSE 4 END, updated_at DESC
		LIMIT 2 FOR UPDATE`, account, botID, statuses, thread)
	if err != nil {
		return Goal{}, err
	}
	goals, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Goal, error) { return scanGoal(r) })
	if err != nil {
		return Goal{}, err
	}
	if len(goals) == 0 {
		return Goal{}, ErrNotFound
	}
	runs := func(g Goal) bool { return g.Status == GoalActive || g.Status == GoalAuditing }
	if len(goals) == 2 && runs(goals[0]) && runs(goals[1]) && (goals[0].ThreadID == thread) == (goals[1].ThreadID == thread) {
		running, err := runningGoalsTx(ctx, tx, botID)
		if err != nil {
			return Goal{}, err
		}
		return Goal{}, conflict("%d goals run: say which by its id (%s)", len(running), goalNames(running))
	}
	return goals[0], nil
}

func pauseGoalTx(ctx context.Context, tx pgx.Tx, account int64, botID, thread, idOrPrefix, reason, actorName string, now time.Time) (Goal, error) {
	return pauseGoalForTx(ctx, tx, account, botID, thread, idOrPrefix, "", reason, actorName, now)
}

// pauseGoalForTx is pauseGoalTx of a goal that waits for waitsFor (waitsForTx), unless that is "".
func pauseGoalForTx(ctx context.Context, tx pgx.Tx, account int64, botID, thread, idOrPrefix, waitsFor, reason, actorName string, now time.Time) (Goal, error) {
	if err := lockBot(ctx, tx, botID); err != nil { // before its goals, as whoever starts one does
		return Goal{}, err
	}
	var g Goal
	var err error
	if strings.TrimSpace(idOrPrefix) == "" {
		g, err = resolveDefaultGoalForActionTx(ctx, tx, account, botID, thread, []string{GoalActive, GoalAuditing, GoalNeedsInput, GoalQueued})
	} else {
		g, err = resolveGoalTx(ctx, tx, account, botID, idOrPrefix, true)
	}
	if err != nil {
		return Goal{}, err
	}
	switch g.Status {
	case GoalActive, GoalAuditing, GoalNeedsInput, GoalQueued:
	default:
		return Goal{}, conflict("goal %s is already %s", g.ID[:8], g.Status)
	}
	if err := cancelQueuedGoalTurnsTx(ctx, tx, g.ID, actorName, now); err != nil {
		return Goal{}, err
	}
	decision := ""
	if reason = hidePairing(strings.TrimSpace(reason)); waitsFor != "" {
		decision, reason = waitsForPrefix+waitsFor, cmp.Or(reason, "waits for "+waitsFor)
	}
	reason = cmp.Or(reason, "paused")
	out, err := scanGoal(tx.QueryRow(ctx, `UPDATE bot_goals
		SET status = 'paused', pause_reason = $2, next_round_after = NULL, updated_at = $3
		WHERE id = $1::uuid RETURNING `+goalColumns, g.ID, clipText(reason, 500), now))
	if err != nil {
		return Goal{}, err
	}
	if err := insertGoalEventTx(ctx, tx, account, g.ID, botID, "", g.RoundCount, "paused", decision, true, reason, "Paused: "+reason, now); err != nil {
		return Goal{}, err
	}
	return out, publish(ctx, tx, account, botID)
}

// PauseGoal pauses an active, auditing, needs_input or queued goal.
func (s *Store) PauseGoal(ctx context.Context, account int64, actor Actor, botRef, idOrPrefix, reason string) (Goal, error) {
	var out Goal
	err := s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, botRef, true)
		if err != nil {
			return err
		}
		if out, err = pauseGoalTx(ctx, tx, account, b.ID, "", idOrPrefix, reason, actor.Name, s.now()); err != nil {
			return err
		}
		return s.useToken(ctx, tx, account, actor, ActionBotMessage, b.ID)
	})
	return out, err
}

func resumeGoalTx(ctx context.Context, tx pgx.Tx, account int64, botID, thread, idOrPrefix string, preempt bool, actorName string, now time.Time) (Goal, error) {
	if err := lockBot(ctx, tx, botID); err != nil { // before its goals, as whoever starts one does
		return Goal{}, err
	}
	var g Goal
	var err error
	if strings.TrimSpace(idOrPrefix) == "" {
		g, err = resolveDefaultGoalForActionTx(ctx, tx, account, botID, thread, []string{GoalNeedsInput, GoalPaused, GoalQueued})
	} else {
		g, err = resolveGoalTx(ctx, tx, account, botID, idOrPrefix, true)
	}
	if err != nil {
		return Goal{}, err
	}
	switch g.Status {
	case GoalPaused, GoalNeedsInput, GoalQueued:
	default:
		return Goal{}, conflict("goal %s is %s, not paused, needs_input or queued", g.ID[:8], g.Status)
	}
	b, err := loadBotAny(ctx, tx, account, botID)
	if err != nil {
		return Goal{}, err
	}
	running, err := runningGoalsTx(ctx, tx, botID)
	if err != nil {
		return Goal{}, err
	}
	places := b.goalsAtOnce()
	if len(running) >= places && !preempt {
		if len(running) == 1 {
			return Goal{}, conflict("bot already has a running goal (%s: %s); pause it first or resume with preempt", running[0].ID[:8], running[0].Title)
		}
		return Goal{}, conflict("bot already runs %d goals (%s); pause one first or resume with preempt", len(running), goalNames(running))
	}
	for ; len(running) >= places; running = running[:len(running)-1] { // the newest gives way
		if _, err := pauseGoalTx(ctx, tx, account, botID, "", running[len(running)-1].ID, "preempted by "+g.ID[:8], actorName, now); err != nil {
			return Goal{}, err
		}
	}
	// If the goal hit max_rounds, extend by a small bump or let the owner resume with room?
	// Reset stall_count = 0, clear blocked/pause reasons, set active.
	// If round_count >= max_rounds and pause_reason == 'max_rounds_reached', give +4 rounds (up to MaxGoalMaxRounds)
	// so resuming an exhausted goal actually runs!
	maxRounds := g.MaxRounds
	if g.RoundCount >= maxRounds && maxRounds < MaxGoalMaxRounds {
		maxRounds = min(g.RoundCount+4, MaxGoalMaxRounds)
	}
	out, err := scanGoal(tx.QueryRow(ctx, `UPDATE bot_goals
		SET status = 'active', stall_count = 0, blocked_reason = '', pause_reason = '', max_rounds = $2,
		    next_round_after = NULL, updated_at = $3
		WHERE id = $1::uuid RETURNING `+goalColumns, g.ID, maxRounds, now))
	if err != nil {
		return Goal{}, err
	}
	if err := insertGoalEventTx(ctx, tx, account, g.ID, botID, "", g.RoundCount, "resumed", "", true, "", "Resumed by "+cmp.Or(actorName, "owner"), now); err != nil {
		return Goal{}, err
	}
	return out, publish(ctx, tx, account, botID)
}

// ResumeGoal resumes a paused, needs_input or queued goal.
func (s *Store) ResumeGoal(ctx context.Context, account int64, actor Actor, botRef, idOrPrefix string, preempt bool) (Goal, error) {
	var out Goal
	err := s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, botRef, true)
		if err != nil {
			return err
		}
		if out, err = resumeGoalTx(ctx, tx, account, b.ID, "", idOrPrefix, preempt, actor.Name, s.now()); err != nil {
			return err
		}
		return s.useToken(ctx, tx, account, actor, ActionBotMessage, b.ID)
	})
	return out, err
}

func cancelGoalTx(ctx context.Context, tx pgx.Tx, account int64, botID, thread, idOrPrefix, reason, actorName string, now time.Time) (Goal, error) {
	if err := lockBot(ctx, tx, botID); err != nil { // before its goals, as whoever starts one does
		return Goal{}, err
	}
	var g Goal
	var err error
	if strings.TrimSpace(idOrPrefix) == "" {
		g, err = resolveDefaultGoalForActionTx(ctx, tx, account, botID, thread, []string{GoalActive, GoalAuditing, GoalNeedsInput, GoalPaused, GoalQueued})
	} else {
		g, err = resolveGoalTx(ctx, tx, account, botID, idOrPrefix, true)
	}
	if err != nil {
		return Goal{}, err
	}
	if g.Status == GoalCompleted || g.Status == GoalCanceled {
		return Goal{}, conflict("goal %s is already %s", g.ID[:8], g.Status)
	}
	if err := cancelQueuedGoalTurnsTx(ctx, tx, g.ID, actorName, now); err != nil {
		return Goal{}, err
	}
	reason = cmp.Or(hidePairing(strings.TrimSpace(reason)), "canceled")
	out, err := scanGoal(tx.QueryRow(ctx, `UPDATE bot_goals
		SET status = 'canceled', pause_reason = $2, next_round_after = NULL, updated_at = $3
		WHERE id = $1::uuid RETURNING `+goalColumns, g.ID, clipText(reason, 500), now))
	if err != nil {
		return Goal{}, err
	}
	if err := insertGoalEventTx(ctx, tx, account, g.ID, botID, "", g.RoundCount, "canceled", "", true, reason, "Canceled: "+reason, now); err != nil {
		return Goal{}, err
	}
	if _, err := promoteNextGoalTx(ctx, tx, account, botID, now); err != nil {
		return Goal{}, err
	}
	return out, publish(ctx, tx, account, botID)
}

// CancelGoal cancels an open goal and promotes the next queued goal if any.
func (s *Store) CancelGoal(ctx context.Context, account int64, actor Actor, botRef, idOrPrefix, reason string) (Goal, error) {
	var out Goal
	err := s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, botRef, true)
		if err != nil {
			return err
		}
		if out, err = cancelGoalTx(ctx, tx, account, b.ID, "", idOrPrefix, reason, actor.Name, s.now()); err != nil {
			return err
		}
		return s.useToken(ctx, tx, account, actor, ActionBotMessage, b.ID)
	})
	return out, err
}

// HostGoals lists goals for the bot whose turn host is running.
func (s *Store) HostGoals(ctx context.Context, account int64, host, turnID, statusFilter string, limit int) ([]Goal, error) {
	t, err := s.HostTurn(ctx, account, host, turnID)
	if err != nil {
		return nil, err
	}
	return s.listGoalsByBotID(ctx, account, t.BotID, statusFilter, limit)
}

// HostGetGoal reads one goal and its events for the bot whose turn host is running.
func (s *Store) HostGetGoal(ctx context.Context, account int64, host, turnID, idOrPrefix string) (Goal, []GoalEvent, error) {
	t, err := s.HostTurn(ctx, account, host, turnID)
	if err != nil {
		return Goal{}, nil, err
	}
	return s.GetGoal(ctx, account, t.BotID, idOrPrefix)
}

// HostCreateGoal lets a bot self-create a tracked goal during its turn.
func (s *Store) HostCreateGoal(ctx context.Context, account int64, host, turnID string, in CreateGoalInput) (Goal, error) {
	var out Goal
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		b, err := loadBot(ctx, tx, account, t.BotID, true)
		if err != nil {
			return err
		}
		if t.Kind == KindComms { // a topic's budget counts what it starts
			return forbidden("a topic's turn starts no goal: say in the topic what you would do, or ask the owner there")
		}
		in.CreatedBy = GoalCreatedByBot
		if t.Kind == "routine" || t.RoutineID != nil {
			in.CreatedBy = GoalCreatedByRoutine
		}
		in.CreatedByBotID = b.ID
		in.SourceTurnID = t.ID
		in.asked = t.AskedMessageID
		if t.RoutineID != nil {
			in.SourceRoutineID = *t.RoutineID
		}
		out, err = createGoalTx(ctx, tx, account, b, in, "turn:"+t.ID, now)
		return err
	})
	return out, err
}

// HostUpdateGoal updates a goal of the bot whose turn host is running.
func (s *Store) HostUpdateGoal(ctx context.Context, account int64, host, turnID, idOrPrefix string, in UpdateGoalInput) (Goal, error) {
	var out Goal
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		var err error
		out, err = updateGoalTx(audit.WithActor(ctx, audit.Actor{Kind: audit.ActorBotTurn, ID: turnID}), tx, account, t.BotID, idOrPrefix, in, now)
		return err
	})
	return out, err
}

// PausedGoal is a goal its bot paused, and whether that woke the bot that gave it.
type PausedGoal struct {
	Goal
	GiverWoken bool `json:"giverWoken,omitempty"`
}

// HostPauseGoal pauses a goal of the bot whose turn host is running. waitsFor is the run, routine or time it waits for, if that is
// all there is to say (goal_waits_for.go).
func (s *Store) HostPauseGoal(ctx context.Context, account int64, host, turnID, idOrPrefix, waitsFor, reason string) (PausedGoal, error) {
	reason = hidePairing(reason) // it is told on, too
	var out PausedGoal
	var p *pending
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		waits, err := waitsForTx(ctx, tx, account, t.BotID, waitsFor, now)
		if err != nil {
			return err
		}
		if out.Goal, err = pauseGoalForTx(ctx, tx, account, t.BotID, t.ThreadID, cmp.Or(strings.TrimSpace(idOrPrefix), roundOf(*t)), waits, reason, "turn:"+t.ID, now); err != nil {
			return err
		}
		var told string
		told, p, err = stoppedItselfTx(ctx, tx, account, *t, out.Goal, goalPaused, waits, reason, now)
		out.GiverWoken = told == toldBot
		return err
	})
	if err != nil {
		return PausedGoal{}, err
	}
	s.sendPushes(ctx, addPending(nil, p))
	return out, nil
}

// HostResumeGoal resumes a goal of the bot whose turn host is running.
func (s *Store) HostResumeGoal(ctx context.Context, account int64, host, turnID, idOrPrefix string, preempt bool) (Goal, error) {
	var out Goal
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		var err error
		out, err = resumeGoalTx(ctx, tx, account, t.BotID, t.ThreadID, idOrPrefix, preempt, "turn:"+t.ID, now)
		return err
	})
	return out, err
}

// HostCancelGoal cancels a goal of the bot whose turn host is running.
func (s *Store) HostCancelGoal(ctx context.Context, account int64, host, turnID, idOrPrefix, reason string) (Goal, error) {
	reason = hidePairing(reason)
	var out Goal
	var p *pending
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		var err error
		if out, err = cancelGoalTx(ctx, tx, account, t.BotID, t.ThreadID, cmp.Or(strings.TrimSpace(idOrPrefix), roundOf(*t)), reason, "turn:"+t.ID, now); err != nil {
			return err
		}
		_, p, err = stoppedItselfTx(ctx, tx, account, *t, out, goalCanceled, "", reason, now)
		return err
	})
	if err == nil {
		s.sendPushes(ctx, addPending(nil, p))
	}
	return out, err
}

// CheckpointGoal records a bot's per-round checkpoint decision for its active goal during turnID.
// The state transition (continue, audit, complete, needs_input, stall/max-rounds pause) is applied
// when the turn settles (settleGoalTurnTx).
func (s *Store) CheckpointGoal(ctx context.Context, account int64, host, turnID string, in CheckpointInput) (Goal, error) {
	decision := strings.TrimSpace(in.Decision)
	switch decision {
	case GoalDecisionContinue, GoalDecisionNeedsInput, GoalDecisionAudit, GoalDecisionComplete:
	default:
		return Goal{}, bad("decision must be continue, needs_input, audit or complete, not %q", decision)
	}
	progress, err := checkGoalText("progress", in.Progress, true)
	if err != nil {
		return Goal{}, err
	}
	reason := hidePairing(strings.TrimSpace(in.Reason))
	if len(reason) > maxGoalProgressBytes || !utf8Valid(reason) {
		return Goal{}, bad("reason must be valid UTF-8 of at most %d bytes", maxGoalProgressBytes)
	}
	madeProgress := true
	if in.MadeProgress != nil {
		madeProgress = *in.MadeProgress
	}
	var out Goal
	var refusal error
	_, err = s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		var g Goal
		var gerr error
		switch {
		case strings.TrimSpace(in.GoalID) != "":
			g, gerr = resolveGoalTx(ctx, tx, account, t.BotID, in.GoalID, true)
		case t.GoalID != nil && *t.GoalID != "":
			g, gerr = resolveGoalTx(ctx, tx, account, t.BotID, *t.GoalID, true)
		default:
			g, gerr = turnsOwnGoalTx(ctx, tx, account, *t)
		}
		if gerr != nil {
			return gerr
		}
		if g.Status != GoalActive && g.Status != GoalAuditing {
			return conflict("goal %s is %s and cannot be checkpointed", g.ID[:8], g.Status)
		}
		if err := mayCheckpoint(ctx, tx, *t, g); err != nil {
			return err
		}
		if decision == GoalDecisionNeedsInput {
			b, err := loadBot(ctx, tx, account, t.BotID, false)
			if err != nil {
				return err
			}
			if _, refusal, err = s.gateAskTx(ctx, tx, b, *t, structuredAsk{path: askGoal, name: g.ID, text: reason + "\n" + progress, check: in.Check}, now); err != nil || refusal != nil {
				return err
			}
		}
		criteria := g.Criteria
		if in.Criteria != nil {
			if criteria, err = checkGoalText("criteria", *in.Criteria, false); err != nil {
				return err
			}
		}
		round := t.GoalRound
		if round <= 0 {
			round = g.RoundCount + 1
		}
		out, err = scanGoal(tx.QueryRow(ctx, `UPDATE bot_goals
			SET last_progress = $2, criteria = $3, updated_at = $4
			WHERE id = $1::uuid RETURNING `+goalColumns,
			g.ID, clipText(progress, maxGoalProgressBytes), criteria, now))
		if err != nil {
			return err
		}
		if err := insertGoalEventTx(ctx, tx, account, g.ID, t.BotID, t.ID, round, "checkpoint", decision, madeProgress, reason, progress, now); err != nil {
			return err
		}
		return publish(ctx, tx, account, t.BotID)
	})
	if err == nil && refusal != nil { // committed: nothing was recorded for the goal
		return Goal{}, refusal
	}
	return out, err
}

// roundOf is the goal whose round t is, or "".
func roundOf(t Turn) string {
	if t.GoalID == nil {
		return ""
	}
	return *t.GoalID
}

// turnsOwnGoalTx is the running goal that turn t, no goal's round, checkpoints when it names none: the one it
// made, else the one of its thread, else the only one.
func turnsOwnGoalTx(ctx context.Context, tx pgx.Tx, account int64, t Turn) (Goal, error) {
	rows, err := tx.Query(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE bot_id = $1::uuid AND source_turn_id = $2::uuid AND status IN ('active', 'auditing')
		ORDER BY created_at, id FOR UPDATE`, t.BotID, t.ID)
	if err != nil {
		return Goal{}, err
	}
	made, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Goal, error) { return scanGoal(r) })
	switch {
	case err != nil:
		return Goal{}, err
	case len(made) == 1:
		return made[0], nil
	case len(made) > 1:
		return Goal{}, conflict("this turn made %d goals: say which with its id (%s)", len(made), goalNames(made))
	}
	return resolveDefaultGoalForActionTx(ctx, tx, account, t.BotID, t.ThreadID, []string{GoalActive, GoalAuditing})
}

// mayCheckpoint refuses turn t a checkpoint of goal g that is another turn's to make: a goal's
// round checkpoints its own goal only, and while a goal's round is at work no other turn does.
func mayCheckpoint(ctx context.Context, tx pgx.Tx, t Turn, g Goal) error {
	if t.GoalID != nil {
		if *t.GoalID != g.ID {
			return conflict("this turn is a round of goal %s, not of %s", (*t.GoalID)[:8], g.ID[:8])
		}
		return nil
	}
	var working bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns WHERE goal_id = $1::uuid AND id <> $2::uuid AND status IN ('starting', 'running'))`,
		g.ID, t.ID).Scan(&working); err != nil {
		return err
	}
	if working {
		return conflict("a round of goal %s is at work in its own thread: only that round checkpoints it", g.ID[:8])
	}
	return nil
}

// handleGoalSlashCommand handles `/goal ...` messages in PostMessage without queuing an LLM turn
// for status/list/pause/resume/cancel, and starts/queues a goal for `/goal <objective>`.
// handled is false if text is not a `/goal` slash command.
func (s *Store) handleGoalSlashCommand(ctx context.Context, tx pgx.Tx, account int64, b Bot, thread string, actor Actor, text string, now time.Time) (Message, bool, error) {
	trimmed := strings.TrimSpace(text)
	if !isGoalCommand(text) {
		return Message{}, false, nil
	}
	userMsg := Message{BotID: b.ID, ThreadID: thread, Role: "user", Origin: actor.Origin, Author: actor.Name, Body: text, CreatedAt: now}
	if err := tx.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3, 'user', $4, $5, $6, $7) RETURNING id`,
		account, b.ID, thread, actor.Origin, actor.Name, hidePairing(text), now).Scan(&userMsg.ID); err != nil {
		return Message{}, true, err
	}
	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "/goal"))
	var sub, arg string
	if rest != "" {
		fields := strings.Fields(rest)
		sub = strings.ToLower(fields[0])
		arg = strings.TrimSpace(strings.TrimPrefix(rest, fields[0]))
	}
	var reply string
	own := "" // the thread, when it may be a goal's own
	if thread != b.DefaultThreadID {
		own = thread
	}
	switch sub {
	case "", "status":
		var err error
		if reply, err = formatGoalStatusTx(ctx, tx, account, b.ID); err != nil {
			return Message{}, true, err
		}
	case "list":
		var err error
		if reply, err = formatGoalListTx(ctx, tx, account, b.ID); err != nil {
			return Message{}, true, err
		}
	case "pause":
		g, err := pauseGoalTx(ctx, tx, account, b.ID, own, arg, "paused via /goal", actor.Name, now)
		if err != nil {
			reply = "Could not pause goal: " + err.Error()
		} else {
			reply = fmt.Sprintf("Paused goal `%s` — **%s** (Round %d/%d).", g.ID[:8], g.Title, g.RoundCount, g.MaxRounds)
		}
	case "resume":
		g, err := resumeGoalTx(ctx, tx, account, b.ID, own, arg, false, actor.Name, now)
		if err != nil {
			reply = "Could not resume goal: " + err.Error()
		} else {
			reply = fmt.Sprintf("Resumed goal `%s` — **%s** (Round %d/%d). Queuing next round.", g.ID[:8], g.Title, g.RoundCount, g.MaxRounds)
		}
	case "cancel":
		g, err := cancelGoalTx(ctx, tx, account, b.ID, own, arg, "canceled via /goal", actor.Name, now)
		if err != nil {
			reply = "Could not cancel goal: " + err.Error()
		} else {
			reply = fmt.Sprintf("Canceled goal `%s` — **%s**.", g.ID[:8], g.Title)
		}
	default:
		g, err := createGoalTx(ctx, tx, account, b, CreateGoalInput{
			Objective: rest,
			CreatedBy: GoalCreatedByOwner,
			replied:   thread == b.DefaultThreadID,
			asked:     userMsg.ID,
		}, actor.Name, now)
		if err != nil {
			reply = "Could not create goal: " + err.Error()
		} else if g.Status == GoalQueued {
			reply = fmt.Sprintf("Queued goal `%s` — **%s** (will start automatically after %s). It works in [its own thread](%s).",
				g.ID[:8], g.Title, afterGoals(b), threadURL(b, g.ThreadID))
		} else {
			reply = fmt.Sprintf("Started goal `%s` — **%s** (max %d rounds). Starting Round 1 in [its own thread](%s)%s",
				g.ID[:8], g.Title, g.MaxRounds, threadURL(b, g.ThreadID), chatDuringGoal(b))
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at, asked_message_id)
		VALUES ($1, $2, $3, 'bot', 'bot', 'goal-command', $4, $5, $6)`,
		account, b.ID, thread, hidePairing(reply), now.Add(time.Millisecond), userMsg.ID); err != nil {
		return Message{}, true, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_threads SET last_message_at = $2 WHERE id = $1`, thread, now.Add(time.Millisecond)); err != nil {
		return Message{}, true, err
	}
	if err := s.useToken(ctx, tx, account, actor, ActionBotMessage, b.ID); err != nil {
		return Message{}, true, err
	}
	if err := publish(ctx, tx, account, b.ID); err != nil {
		return Message{}, true, err
	}
	return userMsg, true, nil
}

// afterGoals is what a queued goal of b waits for.
func afterGoals(b Bot) string {
	if b.Status == StatusPaused {
		return "the bot is resumed, when its turn comes"
	}
	if n := b.goalsAtOnce(); n > 1 {
		return fmt.Sprintf("one of its %d active goals finishes", n)
	}
	return "the active goal finishes"
}

func formatDurationShort(ms int64) string {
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
}

func formatTokensShort(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	if n < 1_000_000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
}

func goalCreatorLabel(c string) string {
	switch c {
	case GoalCreatedByOwner:
		return "You"
	case GoalCreatedByBot:
		return "Bot"
	case GoalCreatedByRoutine:
		return "Routine"
	case GoalCreatedByDelegate:
		return "Delegated"
	default:
		return c
	}
}

func formatGoalStatusTx(ctx context.Context, tx pgx.Tx, account int64, botID string) (string, error) {
	rows, err := tx.Query(ctx, `SELECT `+goalColumns+` FROM bot_goals
		WHERE account_id = $1 AND bot_id = $2::uuid AND status IN ('active', 'auditing', 'needs_input', 'queued', 'paused')
		ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'auditing' THEN 1 WHEN 'needs_input' THEN 2 WHEN 'queued' THEN 3 ELSE 4 END, created_at
		LIMIT 10`, account, botID)
	if err != nil {
		return "", err
	}
	goals, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Goal, error) { return scanGoal(r) })
	if err != nil {
		return "", err
	}
	if len(goals) == 0 {
		return "No open goals right now. Start one with `/goal <objective>`.", nil
	}
	var b strings.Builder
	b.WriteString("**Goal Status**\n")
	for _, g := range goals {
		fmt.Fprintf(&b, "\n- **`%s`** %s — **%s** (Round %d/%d · %s · %s tok)",
			g.ID[:8], g.Status, g.Title, g.RoundCount, g.MaxRounds, formatDurationShort(g.ElapsedMs), formatTokensShort(g.TokensUsed))
		if g.Criteria != "" {
			fmt.Fprintf(&b, "\n  Criteria: %s", oneLineText(clipText(g.Criteria, 180)))
		}
		if g.BlockedReason != "" {
			fmt.Fprintf(&b, "\n  Needs input: %s", oneLineText(clipText(g.BlockedReason, 220)))
		} else if g.LastProgress != "" {
			fmt.Fprintf(&b, "\n  Progress: %s", oneLineText(clipText(g.LastProgress, 220)))
		}
	}
	return b.String(), nil
}

func formatGoalListTx(ctx context.Context, tx pgx.Tx, account int64, botID string) (string, error) {
	rows, err := tx.Query(ctx, `SELECT `+goalColumns+` FROM bot_goals
		WHERE account_id = $1 AND bot_id = $2::uuid
		ORDER BY CASE WHEN status IN ('active', 'auditing', 'needs_input', 'queued', 'paused') THEN 0 ELSE 1 END, updated_at DESC
		LIMIT 15`, account, botID)
	if err != nil {
		return "", err
	}
	goals, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Goal, error) { return scanGoal(r) })
	if err != nil {
		return "", err
	}
	if len(goals) == 0 {
		return "No goals yet. Start one with `/goal <objective>`.", nil
	}
	var b strings.Builder
	b.WriteString("**Goals**\n")
	for _, g := range goals {
		fmt.Fprintf(&b, "\n- `%s` [%s · %s] **%s** (Round %d/%d)",
			g.ID[:8], g.Status, goalCreatorLabel(g.CreatedBy), g.Title, g.RoundCount, g.MaxRounds)
	}
	return b.String(), nil
}
