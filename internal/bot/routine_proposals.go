package bot

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Proposals for a bot's routines (bot_routine_create, bot_routine_update, bot_routine_delete; README, Proposed
// workflow mutations), and the record of a routine changed without one: by its bot, or with a token.

// routineState is a routine as a proposal keeps it, which bot_routine_state (SQL) writes.
type routineState struct {
	ID                     string `json:"id"`
	BotID                  string `json:"botId"`
	Name                   string `json:"name"`
	Instructions           string `json:"instructions"`
	Cron                   string `json:"cron"`
	EverySeconds           int    `json:"everySeconds"`
	At                     string `json:"at"`
	TZ                     string `json:"tz"`
	GateCommand            string `json:"gateCommand"`
	IsolatedSession        bool   `json:"isolatedSession"`
	OverlapPolicy          string `json:"overlapPolicy"`
	ModelClass             string `json:"modelClass"`
	MaxConsecutiveFailures int    `json:"maxConsecutiveFailures"`
	PostsToMain            bool   `json:"postsToMain"`
	TooLateAfter           string `json:"tooLateAfter"`
	Host                   string `json:"host"`
	Status                 string `json:"status"`
	CreatedAt              string `json:"createdAt,omitempty"`
	CreatedBy              string `json:"createdBy,omitempty"`
	// Where it came from, which bringing it back keeps: the token it was made with, and the owner's message it
	// answers, whose thread a one-time routine reports to.
	CreatedByAgentTokenID string `json:"createdByAgentTokenId,omitempty"`
	AskedMessageID        int64  `json:"askedMessageId,omitempty"`
	Deleted               bool   `json:"deleted,omitempty"`
}

func stateOfRoutine(r Routine) routineState {
	at := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.UTC().Format(time.RFC3339Nano)
	}
	s := routineState{ID: r.ID, BotID: r.BotID, Name: r.Name, Instructions: r.Instructions, Cron: r.Cron, At: at(r.RunAt), TZ: r.TZ,
		GateCommand: r.GateCommand, IsolatedSession: r.IsolatedSession, OverlapPolicy: r.OverlapPolicy, ModelClass: r.ModelClass,
		MaxConsecutiveFailures: r.MaxConsecutiveFailures, PostsToMain: r.PostsToMain, TooLateAfter: at(r.TooLateAfter), Host: r.Host, Status: r.Status}
	if r.EverySeconds != nil {
		s.EverySeconds = *r.EverySeconds
	}
	if r.ID != "" {
		s.CreatedAt, s.CreatedBy = at(&r.CreatedAt), r.CreatedBy
	}
	return s
}

// onto leaves what no one sets as it is: when r runs next, and how it went.
func (s routineState) onto(r *Routine) error {
	var err error
	at := func(v string) *time.Time {
		if v == "" {
			return nil
		}
		t, perr := time.Parse(time.RFC3339Nano, v)
		err = errors.Join(err, perr)
		return &t
	}
	r.Name, r.Instructions, r.Cron, r.TZ, r.GateCommand, r.IsolatedSession = s.Name, s.Instructions, s.Cron, s.TZ, s.GateCommand, s.IsolatedSession
	r.OverlapPolicy, r.ModelClass, r.MaxConsecutiveFailures, r.PostsToMain = s.OverlapPolicy, s.ModelClass, s.MaxConsecutiveFailures, s.PostsToMain
	r.Host, r.Status, r.RunAt, r.TooLateAfter, r.EverySeconds = s.Host, s.Status, at(s.At), at(s.TooLateAfter), nil
	if s.EverySeconds != 0 {
		r.EverySeconds = &s.EverySeconds
	}
	return err
}

// routineStateTx is bot_routine_state of routine id, or "null" when it is gone.
func routineStateTx(ctx context.Context, tx pgx.Tx, id string) ([]byte, error) {
	var state []byte
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT bot_routine_state(r) FROM bot_routines r WHERE r.id = $1), 'null')`, id).Scan(&state)
	return state, err
}

// startAnew has r, whose settings changed, go on from now: without its failures, and with its next slot.
func startAnew(r *Routine, now time.Time) error {
	r.ConsecutiveFailures, r.StatusReason, r.NextAt = 0, "", nil
	if r.Status != RoutineActive {
		return nil
	}
	if activate(r, now); r.Status != RoutineActive || r.tooLateAt(now) {
		return conflict("the time this routine would run has passed; propose it again with a later one")
	}
	return nil
}

// PrepareRoutineProposalTx validates a bot_routine_* proposal for the bot ref names and is that bot's id and
// the routine's state before and after.
func (s *Store) PrepareRoutineProposalTx(ctx context.Context, tx pgx.Tx, account int64, op, ref, routineID string, raw json.RawMessage) (string, []byte, []byte, error) {
	botID, before, proposed, err := s.prepareRoutineTx(ctx, tx, account, op, ref, routineID, raw)
	return botID, before, proposed, toWorkflowErr(err)
}

func (s *Store) prepareRoutineTx(ctx context.Context, tx pgx.Tx, account int64, op, ref, routineID string, raw json.RawMessage) (string, []byte, []byte, error) {
	b, err := loadBot(ctx, tx, account, ref, true)
	if err != nil {
		return "", nil, nil, err
	}
	now := s.now()
	var spec RoutineSpec
	if op != "bot_routine_delete" {
		if err := decodeStrictJSON(raw, &spec); err != nil {
			return "", nil, nil, err
		}
	}
	if op == "bot_routine_create" {
		r, err := buildNewRoutine(Actor{}, spec, now)
		if err != nil {
			return "", nil, nil, err
		}
		if err := checkRoutineHost(ctx, tx, b, r.Host); err != nil {
			return "", nil, nil, err
		}
		r.BotID = b.ID
		proposed, err := json.Marshal(stateOfRoutine(r))
		return b.ID, []byte("null"), proposed, err
	}
	r, err := lockRoutine(ctx, tx, account, b.ID, routineID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			err = bad("%s has no routine %q: routineId is a bot_routines.id of that bot", b.Slug, routineID)
		}
		return "", nil, nil, err
	}
	before, err := routineStateTx(ctx, tx, r.ID)
	if err != nil {
		return "", nil, nil, err
	}
	next := stateOfRoutine(r)
	if op == "bot_routine_delete" {
		next.Deleted = true
	} else {
		was, host := next, r.Host
		if err := applyRoutineUpdate(&r, spec, now); err != nil {
			return "", nil, nil, err
		}
		if next = stateOfRoutine(r); next == was {
			return "", nil, nil, bad("this changes nothing about the routine %q", r.Name)
		}
		if r.Host != host {
			if err := checkRoutineHost(ctx, tx, b, r.Host); err != nil {
				return "", nil, nil, err
			}
		}
	}
	proposed, err := json.Marshal(next)
	return b.ID, before, proposed, err
}

// lockSameRoutineTx is bot b and its routine, both locked, and whether the routine is still as state says.
func lockSameRoutineTx(ctx context.Context, tx pgx.Tx, account int64, botID string, state []byte) (Bot, Routine, bool, error) {
	b, err := loadBot(ctx, tx, account, botID, true)
	if errors.Is(err, ErrNotFound) {
		return b, Routine{}, false, nil
	}
	if err != nil {
		return b, Routine{}, false, err
	}
	var was routineState
	if err := json.Unmarshal(state, &was); err != nil {
		return b, Routine{}, false, err
	}
	r, err := lockRoutine(ctx, tx, account, b.ID, was.ID)
	if errors.Is(err, ErrNotFound) {
		return b, r, false, nil
	}
	if err != nil {
		return b, r, false, err
	}
	var same bool
	err = tx.QueryRow(ctx, `SELECT bot_routine_state(r) = $2::jsonb FROM bot_routines r WHERE r.id = $1`, r.ID, state).Scan(&same)
	return b, r, same, err
}

func routineFreshTx(ctx context.Context, tx pgx.Tx, account int64, op, botID string, before []byte) (bool, error) {
	if op == "bot_routine_create" {
		_, err := loadBot(ctx, tx, account, botID, true)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	_, _, same, err := lockSameRoutineTx(ctx, tx, account, botID, before)
	return same, err
}

// auditRoutineChange records what a proposal did to routine r of b, as the request ctx carries.
func auditRoutineChange(ctx context.Context, tx pgx.Tx, b Bot, action string, r Routine, was *Routine, deleted map[string]int64, now time.Time) error {
	summary := map[string]any{"bot_id": b.ID, "bot_slug": b.Slug, "name": r.Name, "status": r.Status}
	if was != nil {
		summary["changed_fields"] = changedRoutineFields(*was, r)
	}
	return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: now, AccountID: audit.AccountID(b.Account), Action: action, ObjectType: "bot_routine", ObjectID: r.ID,
		Summary: summary, DeletedCounts: deleted})
}

// addRoutineTx makes routine s of b, under its id if it has one.
func addRoutineTx(ctx context.Context, tx pgx.Tx, b Bot, s routineState, by string, now time.Time) (Routine, error) {
	r := Routine{ID: s.ID, CreatedAt: now.Truncate(time.Second)}
	if s.CreatedAt != "" { // an interval counts from it
		t, err := time.Parse(time.RFC3339Nano, s.CreatedAt)
		if err != nil {
			return r, err
		}
		r.CreatedAt, by = t, s.CreatedBy
	}
	if err := s.onto(&r); err != nil {
		return r, err
	}
	if err := startAnew(&r, now); err != nil {
		return r, err
	}
	r, err := insertRoutine(ctx, tx, b.Account, b, Actor{Name: by}, r)
	if err != nil {
		return r, err
	}
	// one that is back is not removed any more, for the request it answers and for its next deletion
	if _, err := tx.Exec(ctx, `DELETE FROM bot_request_removed_routines WHERE id = $1`, r.ID); err != nil {
		return r, err
	}
	// a new one made in a turn answers what that turn was asked (as HostCreateRoutine has it)
	if _, err := tx.Exec(ctx, `UPDATE bot_routines r SET
			created_by_agent_token_id = (SELECT k.id FROM agent_approval_tokens k WHERE k.id::text = $2),
			asked_message_id = (SELECT m.id FROM bot_messages m WHERE m.bot_id = r.bot_id AND m.id = coalesce(nullif($3::bigint, 0),
				(SELECT t.asked_message_id FROM bot_turns t WHERE t.id::text = $4 AND r.run_at IS NOT NULL)))
		WHERE r.id = $1`, r.ID, cmp.Or(s.CreatedByAgentTokenID, workflow.PreapprovedBy(ctx)), s.AskedMessageID, workflow.RoutineTurnOf(ctx)); err != nil {
		return r, err
	}
	if err := auditRoutineChange(ctx, tx, b, "bot_routine.create", r, nil, nil, now); err != nil {
		return r, err
	}
	return r, publish(ctx, tx, b.Account, b.ID)
}

// setRoutineTx gives r of b, locked, the settings s, as an edit of the owner's does.
func setRoutineTx(ctx context.Context, tx pgx.Tx, b Bot, r Routine, s routineState, by string, now time.Time) error {
	was, old := r, stateOfRoutine(r)
	if err := s.onto(&r); err != nil {
		return err
	}
	if err := startAnew(&r, now); err != nil {
		return err
	}
	is := stateOfRoutine(r) // not s: SQL writes the same time in other digits
	retimed := is.Cron != old.Cron || is.EverySeconds != old.EverySeconds || is.At != old.At || is.TZ != old.TZ
	if err := settleRoutineTx(ctx, tx, &r, was, retimed, by, now); err != nil {
		return err
	}
	if err := saveRoutine(ctx, tx, r, now); err != nil {
		return err
	}
	if err := auditRoutineChange(ctx, tx, b, "bot_routine.update", r, &was, nil, now); err != nil {
		return err
	}
	return publish(ctx, tx, b.Account, b.ID)
}

func dropRoutineTx(ctx context.Context, tx pgx.Tx, b Bot, r Routine, by string, now time.Time) error {
	firings, err := removeRoutineTx(ctx, tx, r.ID, by, now)
	if err != nil {
		return err
	}
	if err := auditRoutineChange(ctx, tx, b, "bot_routine.delete", r, nil, map[string]int64{"bot_routines": 1, "bot_routine_firings": firings}, now); err != nil {
		return err
	}
	return publish(ctx, tx, b.Account, b.ID)
}

// deletedState is state, of a routine that is gone.
func deletedState(state []byte) ([]byte, error) {
	var s routineState
	if err := json.Unmarshal(state, &s); err != nil {
		return nil, err
	}
	s.Deleted = true
	return json.Marshal(s)
}

func applyRoutineProposalTx(ctx context.Context, tx pgx.Tx, account int64, actor Actor, op, botID string, before, proposed []byte, now time.Time) (after []byte, stale bool, err error) {
	var will routineState
	if err := json.Unmarshal(proposed, &will); err != nil {
		return nil, false, err
	}
	if op == "bot_routine_create" {
		b, err := loadBot(ctx, tx, account, botID, true)
		if errors.Is(err, ErrNotFound) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		r, err := addRoutineTx(ctx, tx, b, will, actor.Name, now)
		if err != nil {
			return nil, false, err
		}
		after, err = routineStateTx(ctx, tx, r.ID)
		return after, false, err
	}
	b, r, same, err := lockSameRoutineTx(ctx, tx, account, botID, before)
	if err != nil || !same {
		return nil, err == nil, err
	}
	if op == "bot_routine_delete" {
		if err := dropRoutineTx(ctx, tx, b, r, actor.Name, now); err != nil {
			return nil, false, err
		}
		after, err = deletedState(before)
		return after, false, err
	}
	if err := setRoutineTx(ctx, tx, b, r, will, actor.Name, now); err != nil {
		return nil, false, err
	}
	after, err = routineStateTx(ctx, tx, r.ID)
	return after, false, err
}

func undoRoutineProposalTx(ctx context.Context, tx pgx.Tx, account int64, actor Actor, op, botID string, before, after []byte, now time.Time) ([]byte, error) {
	if op == "bot_routine_delete" {
		b, err := loadBot(ctx, tx, account, botID, true)
		if errors.Is(err, ErrNotFound) {
			return nil, conflict("its bot is archived; cannot undo")
		}
		if err != nil {
			return nil, err
		}
		var was routineState
		if err := json.Unmarshal(before, &was); err != nil {
			return nil, err
		}
		r, err := addRoutineTx(ctx, tx, b, was, actor.Name, now)
		if err != nil {
			return nil, err
		}
		return routineStateTx(ctx, tx, r.ID)
	}
	b, r, same, err := lockSameRoutineTx(ctx, tx, account, botID, after)
	if err != nil {
		return nil, err
	}
	if !same {
		return nil, conflict("routine changed after approval; cannot undo")
	}
	if op == "bot_routine_create" {
		if err := dropRoutineTx(ctx, tx, b, r, actor.Name, now); err != nil {
			return nil, err
		}
		return deletedState(after)
	}
	var was routineState
	if err := json.Unmarshal(before, &was); err != nil {
		return nil, err
	}
	if err := setRoutineTx(ctx, tx, b, r, was, actor.Name, now); err != nil {
		return nil, err
	}
	return routineStateTx(ctx, tx, r.ID)
}

// routineBeforeTx is the bot of routine r and the routine's state, before a change that is recorded after it.
func routineBeforeTx(ctx context.Context, tx pgx.Tx, account int64, r Routine) (Bot, []byte, error) {
	b, err := loadBot(ctx, tx, account, r.BotID, false)
	if err != nil {
		return b, nil, err
	}
	state, err := routineStateTx(ctx, tx, r.ID)
	return b, state, err
}

// routineRecordTx is what op did to routine id of b, which was before, for its record: false when nothing changed.
func routineRecordTx(ctx context.Context, tx pgx.Tx, b Bot, op, id string, before []byte) (was, after []byte, summary string, changed bool, err error) {
	if after, err = routineStateTx(ctx, tx, id); err != nil {
		return nil, nil, "", false, err
	}
	if was = before; before == nil {
		was = []byte("null")
	}
	if op == ActionBotRoutineDelete {
		if after, err = deletedState(before); err != nil {
			return nil, nil, "", false, err
		}
	}
	var a, z routineState
	err = errors.Join(json.Unmarshal(was, &a), json.Unmarshal(after, &z))
	return was, after, routineSummary(op, a, z, b.Name), !bytes.Equal(was, after), err
}

// routineSummary says in a sentence what op did to a routine of the bot named bot.
func routineSummary(op string, was, is routineState, bot string) string {
	did := "Change"
	rest := was
	rest.Status = is.Status
	switch {
	case op == "bot_routine_create":
		did = "Add"
	case op == "bot_routine_delete":
		did = "Delete"
	case rest == is && is.Status == RoutinePaused:
		did = "Pause"
	case rest == is && is.Status == RoutineActive:
		did = "Resume"
	}
	return did + " the routine “" + is.Name + "” of " + bot
}

// recordOwnRoutineTx records what turn t of b did to one of b's own routines, which every bot may.
func recordOwnRoutineTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, b Bot, op, id string, before []byte, now time.Time) error {
	was, after, summary, changed, err := routineRecordTx(ctx, tx, b, op, id, before)
	if err != nil || !changed {
		return err
	}
	return workflow.RecordOwnRoutineTx(ctx, tx, workflow.OwnRoutineChange{Account: account, Operation: op, Summary: summary, BotID: b.ID, BotSlug: b.Slug,
		Host: t.Host, TurnID: t.ID, AgentID: t.AgentID, Before: was, After: after, At: now})
}

// recordRoutine is recordDirect for a change to routine id of b, which was before: what (op) as its own proposal, so it
// is shown and undone as any. What changed nothing leaves only the use of the token.
func (s *Store) recordRoutine(ctx context.Context, tx pgx.Tx, account int64, actor Actor, actions []string, what string, b Bot, id string, before []byte) error {
	if actor.TokenID == "" {
		return nil
	}
	was, after, summary, changed, err := routineRecordTx(ctx, tx, b, what, id, before)
	if err != nil {
		return err
	}
	if !changed {
		return s.recordUse(ctx, tx, account, actor, what, b.ID)
	}
	return workflow.RecordDirectWriteTx(ctx, tx, s.now(), workflow.DirectWrite{Account: account, TokenID: actor.TokenID, AgentID: actor.AgentID,
		Grant: heldGrant(actions, what), Operation: what, Summary: summary, BotID: b.ID, Before: was, Proposed: after, After: after,
		Use: s.tokenUse(account, actor, what, b.ID)})
}
