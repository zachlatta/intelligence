package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // routines name IANA zones, whatever the image has

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/schedule"
)

// Routine statuses.
const (
	RoutineActive     = "active"
	RoutinePaused     = "paused"
	RoutineAutoPaused = "auto_paused" // failed max_consecutive_failures times in a row; the owner or bot resumes it
	RoutineEnded      = "ended"
)

// Overlap policies: what a slot does while an earlier turn of its routine is unfinished.
const (
	OverlapSkip  = "skip"
	OverlapQueue = "queue"
)

const (
	minEvery             = time.Minute
	maxInstructionsBytes = 64 << 10
	maxGateBytes         = 4096
	fireBatch            = 100
)

// Routine is one bot_routines row; exactly one of Cron, EverySeconds and RunAt is set.
type Routine struct {
	ID                     string     `json:"id"`
	BotID                  string     `json:"botId"`
	Name                   string     `json:"name"`
	Instructions           string     `json:"instructions"`
	Cron                   string     `json:"cron,omitempty"`
	EverySeconds           *int       `json:"everySeconds,omitempty"`
	RunAt                  *time.Time `json:"runAt,omitempty" tstype:"string"`
	TZ                     string     `json:"tz"`
	GateCommand            string     `json:"gateCommand"`
	IsolatedSession        bool       `json:"isolatedSession"`
	OverlapPolicy          string     `json:"overlapPolicy"`
	ModelClass             string     `json:"modelClass"`
	MaxConsecutiveFailures int        `json:"maxConsecutiveFailures"`
	ConsecutiveFailures    int        `json:"consecutiveFailures"`
	PostsToMain            bool       `json:"postsToMain"` // its posts go to the main chat of a bot with OwnerMain, not its background thread
	Status                 string     `json:"status"`
	StatusReason           string     `json:"statusReason"`
	NextAt                 *time.Time `json:"nextAt,omitempty" tstype:"string"`
	CreatedBy              string     `json:"createdBy"`
	CreatedAt              time.Time  `json:"createdAt" tstype:"string"`
	TooLateAfter           *time.Time `json:"tooLateAfter,omitempty" tstype:"string"` // a one-time routine's: from then on it is not run (too_late.go)
	Host                   string     `json:"host,omitempty"`                         // the host it and its gate run on; "" for the bot's own (routine_host.go)
	HostOff                string     `json:"hostOff,omitempty"`                      // why nothing runs there now, in a list a bot asks for (HostRoutines)
}

const routineColumns = `id::text, bot_id::text, name, instructions, coalesce(cron, ''), every_seconds, run_at, tz, gate_command,
	isolated_session, overlap_policy, model_class, max_consecutive_failures, consecutive_failures, status, status_reason, next_at,
	created_by, created_at, posts_to_main, too_late_after, coalesce(host, '')`

func scanRoutine(row pgx.Row) (Routine, error) {
	var r Routine
	err := row.Scan(&r.ID, &r.BotID, &r.Name, &r.Instructions, &r.Cron, &r.EverySeconds, &r.RunAt, &r.TZ, &r.GateCommand,
		&r.IsolatedSession, &r.OverlapPolicy, &r.ModelClass, &r.MaxConsecutiveFailures, &r.ConsecutiveFailures, &r.Status,
		&r.StatusReason, &r.NextAt, &r.CreatedBy, &r.CreatedAt, &r.PostsToMain, &r.TooLateAfter, &r.Host)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// RoutineSpec is a new routine (POST /api/bots/{id}/routines), or with Patch a change to one.
// Every is a Go duration (30m, 2h); At and TooLateAfter are RFC 3339.
type RoutineSpec struct {
	Name                   *string `json:"name"`
	Instructions           *string `json:"instructions"`
	Cron                   *string `json:"cron"`
	Every                  *string `json:"every"`
	At                     *string `json:"at"`
	TooLateAfter           *string `json:"tooLateAfter"` // with at only; "" is no deadline
	TZ                     *string `json:"tz"`
	Host                   *string `json:"host"` // the host it runs on; "" for the bot's own
	GateCommand            *string `json:"gateCommand"`
	IsolatedSession        *bool   `json:"isolatedSession"`
	OverlapPolicy          *string `json:"overlapPolicy"`
	ModelClass             *string `json:"modelClass"`
	MaxConsecutiveFailures *int    `json:"maxConsecutiveFailures"`
	PostsToMain            *bool   `json:"postsToMain"` // the owner's to give, or that of a token with bot_edit
	Status                 *string `json:"status"`      // active or paused, for a change
}

// cadence is when a routine's slots are.
type cadence struct {
	cron   *schedule.Cron
	loc    *time.Location
	every  time.Duration
	anchor time.Time
	at     *time.Time
}

func cadenceOf(r Routine) (cadence, error) {
	switch {
	case r.Cron != "":
		c, err := schedule.ParseCron(r.Cron)
		if err != nil {
			return cadence{}, bad("%v", err)
		}
		loc, err := time.LoadLocation(r.TZ)
		if err != nil {
			return cadence{}, bad("time zone %q: %v", r.TZ, err)
		}
		return cadence{cron: &c, loc: loc}, nil
	case r.EverySeconds != nil:
		return cadence{every: time.Duration(*r.EverySeconds) * time.Second, anchor: r.CreatedAt.Truncate(time.Second)}, nil
	case r.RunAt != nil:
		return cadence{at: r.RunAt}, nil
	}
	return cadence{}, bad("a routine needs a cadence: cron, every or at")
}

// next is the first slot strictly after after, and whether there is one.
func (c cadence) next(after time.Time) (time.Time, bool) {
	switch {
	case c.cron != nil:
		t, ok := c.cron.Next(after, c.loc)
		return t.UTC(), ok
	case c.every > 0:
		if after.Before(c.anchor) {
			return c.anchor, true
		}
		n := after.Sub(c.anchor)/c.every + 1
		return c.anchor.Add(n * c.every).UTC(), true
	case c.at != nil:
		if c.at.After(after) {
			return c.at.UTC(), true
		}
	}
	return time.Time{}, false
}

// apply sets the fields spec gives on r and checks the result.
func (spec RoutineSpec) apply(r *Routine, now time.Time) error {
	var err error
	if spec.Name != nil {
		if r.Name, err = oneLine("name", *spec.Name, maxNameRunes, true); err != nil {
			return err
		}
	}
	if spec.Instructions != nil {
		r.Instructions = strings.TrimSpace(*spec.Instructions)
	}
	if r.Name == "" {
		return bad("name is required")
	}
	if r.Instructions == "" || len(r.Instructions) > maxInstructionsBytes || !utf8Valid(r.Instructions) {
		return bad("instructions are required: UTF-8 text of at most %d bytes", maxInstructionsBytes)
	}
	cadences := 0
	for _, v := range []*string{spec.Cron, spec.Every, spec.At} {
		if v != nil && strings.TrimSpace(*v) != "" {
			cadences++
		}
	}
	if cadences > 1 {
		return bad("give one cadence: cron, every or at")
	}
	if cadences == 1 {
		r.Cron, r.EverySeconds, r.RunAt = "", nil, nil
		switch {
		case spec.Cron != nil && strings.TrimSpace(*spec.Cron) != "":
			r.Cron = strings.TrimSpace(*spec.Cron)
		case spec.Every != nil && strings.TrimSpace(*spec.Every) != "":
			d, err := time.ParseDuration(strings.TrimSpace(*spec.Every))
			if err != nil || d < minEvery || d%time.Second != 0 || d > 366*24*time.Hour {
				return bad("every is a duration from 1m to 366 days in whole seconds (30m, 2h), not %q", *spec.Every)
			}
			secs := int(d / time.Second)
			r.EverySeconds = &secs
		default:
			at, err := time.Parse(time.RFC3339, strings.TrimSpace(*spec.At))
			if err != nil {
				return bad("at is an RFC 3339 time (2026-12-21T09:00:00-05:00), not %q", *spec.At)
			}
			if !at.After(now) {
				return bad("at %s has passed", at.UTC().Format(time.RFC3339))
			}
			at = at.UTC()
			r.RunAt = &at
		}
	}
	if spec.TZ != nil {
		r.TZ = strings.TrimSpace(*spec.TZ)
	}
	if r.TZ == "" {
		r.TZ = "UTC"
	}
	if _, err := time.LoadLocation(r.TZ); err != nil {
		return bad("time zone %q: %v", r.TZ, err)
	}
	if spec.GateCommand != nil {
		r.GateCommand = strings.TrimSpace(*spec.GateCommand)
	}
	if len(r.GateCommand) > maxGateBytes || !utf8Valid(r.GateCommand) {
		return bad("gate command is longer than %d bytes", maxGateBytes)
	}
	if spec.IsolatedSession != nil {
		r.IsolatedSession = *spec.IsolatedSession
	}
	if spec.OverlapPolicy != nil {
		r.OverlapPolicy = strings.TrimSpace(*spec.OverlapPolicy)
	}
	switch r.OverlapPolicy {
	case "":
		r.OverlapPolicy = OverlapSkip
	case OverlapSkip, OverlapQueue:
	default:
		return bad("overlap policy is skip or queue, not %q", r.OverlapPolicy)
	}
	if spec.ModelClass != nil {
		r.ModelClass = strings.TrimSpace(*spec.ModelClass)
	}
	switch r.ModelClass {
	case "":
		r.ModelClass = "background"
	case "background", "foreground":
	default:
		return bad("model class is background or foreground, not %q", r.ModelClass)
	}
	if spec.MaxConsecutiveFailures != nil {
		r.MaxConsecutiveFailures = *spec.MaxConsecutiveFailures
	}
	if r.MaxConsecutiveFailures < 0 || r.MaxConsecutiveFailures > 100 {
		return bad("max consecutive failures is 0 (never pause) to 100")
	}
	if spec.PostsToMain != nil {
		r.PostsToMain = *spec.PostsToMain
	}
	if spec.Host != nil {
		r.Host = strings.TrimSpace(*spec.Host)
	}
	c, err := cadenceOf(*r)
	if err != nil {
		return err
	}
	if _, ok := c.next(now); !ok && (spec.Status == nil || *spec.Status != RoutinePaused) {
		return bad("this cadence never fires again")
	}
	return spec.applyTooLate(r)
}

// activate sets r's next slot after now.
func activate(r *Routine, now time.Time) {
	c, err := cadenceOf(*r)
	if err != nil {
		r.NextAt = nil
		return
	}
	if next, ok := c.next(now); ok {
		r.NextAt = &next
		return
	}
	r.NextAt = nil
	r.Status, r.StatusReason = RoutineEnded, "no slots left"
}

func saveRoutine(ctx context.Context, tx pgx.Tx, r Routine, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_routines SET name = $2, instructions = $3, cron = nullif($4, ''), every_seconds = $5, run_at = $6, tz = $7,
			gate_command = $8, isolated_session = $9, overlap_policy = $10, model_class = $11, max_consecutive_failures = $12,
			consecutive_failures = $13, status = $14, status_reason = $15, next_at = $16, updated_at = $17, posts_to_main = $18, too_late_after = $19, host = nullif($20, '')
		WHERE id = $1`, r.ID, r.Name, r.Instructions, r.Cron, r.EverySeconds, r.RunAt, r.TZ, r.GateCommand, r.IsolatedSession,
		r.OverlapPolicy, r.ModelClass, r.MaxConsecutiveFailures, r.ConsecutiveFailures, r.Status, r.StatusReason, r.NextAt, now, r.PostsToMain, r.TooLateAfter, r.Host)
	return err
}

// saveMovedRoutine is saveRoutine for a routine the server itself may have moved from status was.
func saveMovedRoutine(ctx context.Context, tx pgx.Tx, r Routine, was string, now time.Time) error {
	if err := saveRoutine(ctx, tx, r, now); err != nil {
		return err
	}
	return auditRoutineMove(ctx, tx, r.ID, was, false, now)
}

// auditRoutineMove records that routine id went from status was to the one it has now: as the change
// of the request ctx carries when someone asked for it, else as the server's own. A one-time
// routine's own way through its one run is left out: it ends as its slot fires, and is active again
// while that run is retried, which bot_routine_firings and bot_turns say; its being paused, or let
// go on after that, is recorded like any other's.
func auditRoutineMove(ctx context.Context, tx pgx.Tx, id, was string, asked bool, now time.Time) error {
	r, err := scanRoutine(tx.QueryRow(ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE id = $1`, id))
	if err != nil {
		return err
	}
	paused := func(status string) bool { return status == RoutinePaused || status == RoutineAutoPaused }
	if r.Status == was || r.RunAt != nil && !paused(was) && !paused(r.Status) {
		return nil
	}
	actor, action := audit.Actor{Kind: audit.ActorServer}, "bot_routine.auto_resume"
	switch {
	case asked:
		actor, action = audit.ActorFrom(ctx), "bot_routine.update"
	case paused(r.Status):
		action = "bot_routine.auto_pause"
	case r.Status == RoutineEnded:
		action = "bot_routine.auto_end"
	}
	var account int64
	if err := tx.QueryRow(ctx, `SELECT account_id FROM bot_routines WHERE id = $1`, id).Scan(&account); err != nil {
		return err
	}
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(account), Actor: actor, Action: action, ObjectType: "bot_routine", ObjectID: id,
		Summary: map[string]any{"bot_id": r.BotID, "name": r.Name, "status": r.Status, "before": was, "after": r.Status,
			"changed_fields": []string{"status"}, "failures": r.ConsecutiveFailures},
	})
}

func lockRoutine(ctx context.Context, tx pgx.Tx, account int64, botID, id string) (Routine, error) {
	id = strings.TrimSpace(id)
	if !uuidRe.MatchString(id) {
		return Routine{}, ErrNotFound
	}
	return scanRoutine(tx.QueryRow(ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE id = $1::uuid AND bot_id = $2 AND account_id = $3 FOR UPDATE`,
		id, botID, account))
}

// buildNewRoutine validates spec for a new routine created by actor at now. A routine runs in a
// session of its own unless asked to share the bot's (spec.IsolatedSession false): its background
// model and its work never take a chat's warm agent's place.
func buildNewRoutine(actor Actor, spec RoutineSpec, now time.Time) (Routine, error) {
	r := Routine{CreatedAt: now.Truncate(time.Second), CreatedBy: actor.Name, MaxConsecutiveFailures: 3, IsolatedSession: true}
	if spec.Name == nil || spec.Instructions == nil {
		return Routine{}, bad("a routine needs a name and instructions")
	}
	if spec.Cron == nil && spec.Every == nil && spec.At == nil {
		return Routine{}, bad("a routine needs a cadence: cron (with tz), every or at")
	}
	if err := spec.apply(&r, now); err != nil {
		return Routine{}, err
	}
	r.Status = RoutineActive
	if spec.Status != nil {
		switch *spec.Status {
		case RoutineActive, RoutinePaused:
			r.Status = *spec.Status
		default:
			return Routine{}, bad("status is active or paused, not %q", *spec.Status)
		}
	}
	if r.Status == RoutineActive {
		activate(&r, now)
	}
	return r, nil
}

// insertRoutine saves new routine r of b, which must be locked: under an id of its own unless r has one.
func insertRoutine(ctx context.Context, tx pgx.Tx, account int64, b Bot, actor Actor, r Routine) (Routine, error) {
	if err := checkRoutineHost(ctx, tx, b, r.Host); err != nil {
		return Routine{}, err
	}
	botID := b.ID
	var tokenRef any
	if actor.TokenID != "" {
		tokenRef = actor.TokenID
	}
	if err := tx.QueryRow(ctx, `INSERT INTO bot_routines (account_id, bot_id, name, instructions, cron, every_seconds, run_at, tz, gate_command,
			isolated_session, overlap_policy, model_class, max_consecutive_failures, status, next_at, created_by, created_by_agent_token_id,
			created_at, updated_at, posts_to_main, too_late_after, host, id)
		VALUES ($1, $2, $3, $4, nullif($5, ''), $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $18, $19, $20, nullif($21, ''), coalesce(nullif($22, '')::uuid, gen_random_uuid())) RETURNING id::text`,
		account, botID, r.Name, r.Instructions, r.Cron, r.EverySeconds, r.RunAt, r.TZ, r.GateCommand, r.IsolatedSession, r.OverlapPolicy,
		r.ModelClass, r.MaxConsecutiveFailures, r.Status, r.NextAt, actor.Name, tokenRef, r.CreatedAt, r.PostsToMain, r.TooLateAfter, r.Host, r.ID).Scan(&r.ID); err != nil {
		return Routine{}, err
	}
	return lockRoutine(ctx, tx, account, botID, r.ID)
}

func applyRoutineUpdate(r *Routine, spec RoutineSpec, now time.Time) error {
	if err := spec.apply(r, now); err != nil {
		return err
	}
	if spec.Status != nil {
		switch *spec.Status {
		case RoutineActive, RoutinePaused:
			r.Status = *spec.Status
		default:
			return bad("status is active or paused, not %q", *spec.Status)
		}
	}
	r.ConsecutiveFailures, r.StatusReason = 0, ""
	r.NextAt = nil
	if r.Status == RoutineActive || r.Status == RoutineEnded && spec.hasCadence() {
		r.Status = RoutineActive
		activate(r, now)
	}
	return nil
}

// CreateRoutine adds a routine to the account's bot ref names. It starts active at once (unless
// spec.Status is paused), whether made by the owner or through an agent approval token.
func (s *Store) CreateRoutine(ctx context.Context, account int64, actor Actor, ref string, spec RoutineSpec) (Routine, error) {
	r, err := buildNewRoutine(actor, spec, s.now())
	if err != nil {
		return Routine{}, err
	}
	var out Routine
	err = s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, true)
		if err != nil {
			return err
		}
		actions, err := s.useTokenWithActions(ctx, tx, account, actor, ActionBotRoutineCreate, b.ID)
		if err != nil {
			return err
		}
		if err := mayChoosePosts(actor, spec, actions); err != nil {
			return err
		}
		if !slices.Contains(actions, "bot_routine_edit") { // which names the primary bot, or all
			if err := tokenMayChange(actor, b, actions); err != nil {
				return err
			}
		}
		if out, err = insertRoutine(ctx, tx, account, b, actor, r); err != nil {
			return err
		}
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  s.now(),
			AccountID:  audit.AccountID(account),
			Action:     "bot_routine.create",
			ObjectType: "bot_routine",
			ObjectID:   out.ID,
			Summary:    map[string]any{"bot_id": b.ID, "bot_slug": b.Slug, "name": out.Name, "status": out.Status},
		}); err != nil {
			return err
		}
		if err := s.recordRoutine(ctx, tx, account, actor, actions, ActionBotRoutineCreate, b, out.ID, nil); err != nil {
			return err
		}
		return publish(ctx, tx, account, b.ID)
	})
	return out, err
}

// UpdateRoutine changes the account's routine id of the bot ref names (owner or token with
// bot_edit). Its failures in a row start over; an active one's next slot is counted again from now.
func (s *Store) UpdateRoutine(ctx context.Context, account int64, actor Actor, ref, id string, spec RoutineSpec) (Routine, error) {
	return s.changeRoutine(ctx, account, actor, ref, id, spec, func(tx pgx.Tx, r *Routine, now time.Time) error {
		return updateRoutineTx(ctx, tx, r, spec, actor, now)
	})
}

// updateRoutineTx applies spec to r. Its run that waits to be tried again goes when spec pauses the
// routine or gives it other times.
func updateRoutineTx(ctx context.Context, tx pgx.Tx, r *Routine, spec RoutineSpec, actor Actor, now time.Time) error {
	was := *r
	if err := applyRoutineUpdate(r, spec, now); err != nil {
		return err
	}
	return settleRoutineTx(ctx, tx, r, was, spec.hasCadence(), actor.Name, now)
}

// settleRoutineTx does what follows from a change from was to r, before r is saved. retimed says whether it
// was given other times.
func settleRoutineTx(ctx context.Context, tx pgx.Tx, r *Routine, was Routine, retimed bool, by string, now time.Time) error {
	if r.Host != was.Host {
		if err := checkNewRoutineHostTx(ctx, tx, *r); err != nil {
			return err
		}
	}
	if r.Host != was.Host || r.GateCommand != was.GateCommand { // a gate still out was sent for what the routine was, though it be that again by the answer
		if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET gate_settles_over = NULL WHERE routine_id = $1 AND status = 'gating'`, r.ID); err != nil {
			return err
		}
	}
	// One left auto-paused keeps pause_alerted_at: a change to it is no new pause to tell of.
	if r.Status != RoutineAutoPaused {
		if err := routineNoticeSource(ctx, tx, r.ID, "", 0); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_routines SET consecutive_gate_errors = 0, gate_error_alerted_at = NULL,
			pause_alerted_at = CASE WHEN $2 THEN pause_alerted_at END
		WHERE id = $1`, r.ID, r.Status == RoutineAutoPaused); err != nil {
		return err
	}
	if _, err := gateAfreshTx(ctx, tx, r.ID); err != nil {
		return err
	}
	if r.Status == RoutinePaused || retimed {
		// A host change clears start_delayed_since, which may be the only sign a run is waiting.
		if err := dropWaitingRunsTx(ctx, tx, r.ID, by, now); err != nil {
			return err
		}
	}
	if r.Host != was.Host {
		return retryOnNewHostTx(ctx, tx, r.ID)
	}
	return nil
}

func (spec RoutineSpec) hasCadence() bool {
	for _, v := range []*string{spec.Cron, spec.Every, spec.At} {
		if v != nil && strings.TrimSpace(*v) != "" {
			return true
		}
	}
	return false
}

// HostRoutines lists the routines of the bot whose turn host is running.
func (s *Store) HostRoutines(ctx context.Context, account int64, host, turnID string) ([]Routine, error) {
	t, err := s.HostTurn(ctx, account, host, turnID)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE account_id = $1 AND bot_id = $2 ORDER BY created_at`, account, t.BotID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Routine{}
	for rows.Next() {
		r, err := scanRoutine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, r := range out {
		if out[i].HostOff, err = routineHostOff(ctx, s.DB, r.ID, s.now()); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// HostCreateRoutine adds a routine to the bot whose turn host is running; it starts active at once.
func (s *Store) HostCreateRoutine(ctx context.Context, account int64, host, turnID string, spec RoutineSpec) (Routine, error) {
	var out Routine
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		b, err := loadBot(ctx, tx, account, t.BotID, true)
		if err != nil {
			return err
		}
		if err := mayPostToMain(spec); err != nil {
			return err
		}
		actor := turnActor(*t)
		r, err := buildNewRoutine(actor, spec, now)
		if err != nil {
			return err
		}
		if out, err = insertRoutine(ctx, tx, account, b, actor, r); err != nil {
			return err
		}
		if out.RunAt != nil && t.AskedMessageID != 0 {
			// what it does later is still what the owner asked for
			if _, err = tx.Exec(ctx, `UPDATE bot_routines SET asked_message_id = $2 WHERE id = $1`, out.ID, t.AskedMessageID); err != nil {
				return err
			}
		}
		if err := recordOwnRoutineTx(ctx, tx, account, *t, b, "bot_routine_create", out.ID, nil, now); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Actor:      audit.Actor{Kind: audit.ActorBotTurn, ID: turnID},
			Action:     "bot_routine.create",
			ObjectType: "bot_routine",
			ObjectID:   out.ID,
			Summary:    map[string]any{"bot_id": t.BotID, "name": out.Name, "status": out.Status},
		})
	})
	return out, err
}

// mayPostToMain refuses a bot's own turn the choice of what reaches its main chat: the owner says which
// routines they want to read there.
func mayPostToMain(spec RoutineSpec) error {
	if spec.PostsToMain != nil {
		return forbidden("only the owner chooses which routines post to the main chat: they do on the routine's page")
	}
	return nil
}

// HostUpdateRoutine changes or pauses/resumes one routine of the bot whose turn host is running.
func (s *Store) HostUpdateRoutine(ctx context.Context, account int64, host, turnID, id string, spec RoutineSpec) (Routine, error) {
	var out Routine
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		if err := mayPostToMain(spec); err != nil {
			return err
		}
		r, err := lockRoutine(ctx, tx, account, t.BotID, id)
		if err != nil {
			return err
		}
		was := r
		b, before, err := routineBeforeTx(ctx, tx, account, r)
		if err != nil {
			return err
		}
		if err := updateRoutineTx(ctx, tx, &r, spec, turnActor(*t), now); err != nil {
			return err
		}
		if err := saveRoutine(ctx, tx, r, now); err != nil {
			return err
		}
		out, err = lockRoutine(ctx, tx, account, t.BotID, r.ID)
		if err != nil {
			return err
		}
		if err := recordOwnRoutineTx(ctx, tx, account, *t, b, "bot_routine_update", out.ID, before, now); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Actor:      audit.Actor{Kind: audit.ActorBotTurn, ID: turnID},
			Action:     "bot_routine.update",
			ObjectType: "bot_routine",
			ObjectID:   out.ID,
			Summary:    map[string]any{"bot_id": t.BotID, "name": out.Name, "status": out.Status, "changed_fields": changedRoutineFields(was, out)},
		})
	})
	return out, err
}

const (
	// routineRemoved is why a turn was canceled with its routine (bot_turns.error).
	routineRemoved = "its routine was removed before it started"
	// routineGone is who canceled one that had to start again after its routine was removed.
	routineGone = "routine:removed"
)

// removeRoutineTx deletes routine id (locked), canceling its turns that have not started: its instructions go
// with it. One already on its way to a host has them, and goes on. It says how many firings went too.
func removeRoutineTx(ctx context.Context, tx pgx.Tx, id, by string, now time.Time) (firings int64, err error) {
	if err := cancelRemovedTx(ctx, tx, `routine_id = $1 AND status = 'queued'`, id, by, now); err != nil {
		return 0, err
	}
	err = tx.QueryRow(ctx, `DELETE FROM bot_routines r WHERE id = $1
		RETURNING (SELECT count(*) FROM bot_routine_firings f WHERE f.routine_id = r.id)`, id).Scan(&firings)
	return firings, err
}

// cancelRemovedTx cancels the turns where (of $1, id) says, as their routine was removed.
func cancelRemovedTx(ctx context.Context, tx pgx.Tx, where, id, by string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', outcome = 'canceled', canceled_by = $2, error = $3, finished_at = $4,
			start_retry_at = NULL WHERE `+where, id, by, routineRemoved, now)
	return err
}

// HostDeleteRoutine deletes one routine of the bot whose turn host is running.
func (s *Store) HostDeleteRoutine(ctx context.Context, account int64, host, turnID, id string) error {
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		r, err := lockRoutine(ctx, tx, account, t.BotID, id)
		if err != nil {
			return err
		}
		b, before, err := routineBeforeTx(ctx, tx, account, r)
		if err != nil {
			return err
		}
		firings, err := removeRoutineTx(ctx, tx, r.ID, turnActor(*t).Name, now)
		if err != nil {
			return err
		}
		if err := recordOwnRoutineTx(ctx, tx, account, *t, b, "bot_routine_delete", r.ID, before, now); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:     now,
			AccountID:     audit.AccountID(account),
			Actor:         audit.Actor{Kind: audit.ActorBotTurn, ID: turnID},
			Action:        "bot_routine.delete",
			ObjectType:    "bot_routine",
			ObjectID:      r.ID,
			Summary:       map[string]any{"bot_id": t.BotID, "name": r.Name},
			DeletedCounts: map[string]int64{"bot_routines": 1, "bot_routine_firings": firings},
		})
	})
	return err
}

func (s *Store) changeRoutine(ctx context.Context, account int64, actor Actor, ref, id string, spec RoutineSpec, fn func(tx pgx.Tx, r *Routine, now time.Time) error) (Routine, error) {
	var out Routine
	err := s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBotShared(ctx, tx, account, ref) // before its routine
		if err != nil {
			return err
		}
		r, err := lockRoutine(ctx, tx, account, b.ID, id)
		if err != nil {
			return err
		}
		now, was := s.now(), r
		_, before, err := routineBeforeTx(ctx, tx, account, r)
		if err != nil {
			return err
		}
		if err := fn(tx, &r, now); err != nil {
			return err
		}
		if err := saveRoutine(ctx, tx, r, now); err != nil {
			return err
		}
		actions, err := s.useTokenWithActions(ctx, tx, account, actor, ActionBotRoutineUpdate, b.ID)
		if err != nil {
			return err
		}
		if err := mayChoosePosts(actor, spec, actions); err != nil {
			return err
		}
		if err := s.recordRoutine(ctx, tx, account, actor, actions, ActionBotRoutineUpdate, b, r.ID, before); err != nil {
			return err
		}
		if err := publish(ctx, tx, account, b.ID); err != nil {
			return err
		}
		out, err = lockRoutine(ctx, tx, account, b.ID, r.ID)
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "bot_routine.update",
			ObjectType: "bot_routine",
			ObjectID:   out.ID,
			Summary:    map[string]any{"bot_id": b.ID, "bot_slug": b.Slug, "name": out.Name, "status": out.Status, "changed_fields": changedRoutineFields(was, out)},
		})
	})
	return out, err
}

// changedRoutineFields names what an update changed, leaving out what follows from it.
func changedRoutineFields(before, after Routine) []string {
	return audit.ChangedFields(before, after, "updatedAt", "nextAt")
}

// DeleteRoutine removes the account's routine id of the bot ref names, with its firings.
func (s *Store) DeleteRoutine(ctx context.Context, account int64, actor Actor, ref, id string) error {
	return s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBotShared(ctx, tx, account, ref) // before its routine
		if err != nil {
			return err
		}
		r, err := lockRoutine(ctx, tx, account, b.ID, id)
		if err != nil {
			return err
		}
		_, before, err := routineBeforeTx(ctx, tx, account, r)
		if err != nil {
			return err
		}
		now := s.now()
		firings, err := removeRoutineTx(ctx, tx, r.ID, actor.Name, now)
		if err != nil {
			return err
		}
		actions, err := s.useTokenWithActions(ctx, tx, account, actor, ActionBotRoutineDelete, b.ID)
		if err != nil {
			return err
		}
		if err := s.recordRoutine(ctx, tx, account, actor, actions, ActionBotRoutineDelete, b, r.ID, before); err != nil {
			return err
		}
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:     now,
			AccountID:     audit.AccountID(account),
			Action:        "bot_routine.delete",
			ObjectType:    "bot_routine",
			ObjectID:      r.ID,
			Summary:       map[string]any{"bot_id": b.ID, "bot_slug": b.Slug, "name": r.Name},
			DeletedCounts: map[string]int64{"bot_routines": 1, "bot_routine_firings": firings},
		}); err != nil {
			return err
		}
		return publish(ctx, tx, account, b.ID)
	})
}

// gateRefused starts the reason of a firing whose gate no host could take.
const gateRefused = "its gate could not run: "

// gateWaits is the reason of a firing whose gate is running.
const gateWaits = "waiting for its gate command"

// botIs starts the reason of a firing whose bot is not active.
const botIs = "the bot is "

// GateSent is a queued gate: its command's id, and the good host that its pass replaces, if any (gateMaySettle).
type GateSent struct {
	Command string
	Over    *string
}

// GateFunc queues routine r's gate command in tx (Engine.gate).
type GateFunc func(ctx context.Context, tx pgx.Tx, account int64, r Routine, now time.Time) (GateSent, error)

// routineBlocked is the thread r's turns post to, and why r's turn cannot be queued now ("" when it
// can): its bot is not active, or (overlap skip) an earlier turn of it is unfinished or, with
// gating, its gate is still running.
func routineBlocked(ctx context.Context, tx pgx.Tx, r Routine, gating bool) (string, string, error) {
	var botStatus, thread string
	if err := tx.QueryRow(ctx, `SELECT b.status, coalesce((SELECT h.id::text FROM bot_threads h WHERE h.bot_id = b.id
			AND (h.is_default OR h.is_background AND b.owner_main AND NOT $2) ORDER BY h.is_background DESC LIMIT 1), '')
		FROM bots b WHERE b.id = $1 AND b.deleted_at IS NULL`, r.BotID, r.PostsToMain).Scan(&botStatus, &thread); err != nil {
		return "", "", err
	}
	if botStatus != StatusActive {
		return thread, botIs + botStatus, nil
	}
	if r.OverlapPolicy != OverlapSkip {
		return thread, "", nil
	}
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns WHERE routine_id = $1 AND status IN ('queued', 'starting', 'running'))
		OR ($2 AND EXISTS (SELECT 1 FROM bot_routine_firings WHERE routine_id = $1 AND status = 'gating'))`, r.ID, gating).Scan(&busy); err != nil {
		return "", "", err
	}
	if busy {
		return thread, "an earlier turn of this routine is unfinished", nil
	}
	return thread, "", nil
}

// queueRoutineTurn queues r's turn, with what its gate said, unless routineBlocked says why not: in the
// bot's main chat, or its background thread with OwnerMain, unless r posts to the main chat. One made for
// something the owner asked for reports to them. It returns the turn, or "" and why.
func queueRoutineTurn(ctx context.Context, tx pgx.Tx, account int64, r Routine, by string, now time.Time, gateSummary string, gateData any) (string, string, error) {
	thread, reason, err := routineBlocked(ctx, tx, r, false)
	if err != nil || reason != "" {
		return "", reason, err
	}
	var turn string
	err = tx.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, created_by, created_at, gate_summary, gate_data, reports)
		VALUES ($1, $2, $3, 'routine', $4, $5, $6, $7, $8, $9, (SELECT asked_message_id IS NOT NULL FROM bot_routines WHERE id = $5)) RETURNING id::text`, account, r.BotID, thread, r.ModelClass, r.ID, by, now,
		gateSummary, gateData).Scan(&turn)
	return turn, "", err
}

// fire records one firing of r (locked) for slot (nil: run by hand) and, unless it is skipped,
// queues its turn on the bot's default thread. A scheduled slot of a routine with a gate command,
// when gate is set, queues the gate instead (status gating): Engine.gated queues the turn only
// if the gate says to. It returns the turn, or "" and why none.
func fire(ctx context.Context, tx pgx.Tx, account int64, r Routine, kind string, slot *time.Time, by string, now time.Time, gate GateFunc) (string, string, error) {
	_, reason, err := routineBlocked(ctx, tx, r, true)
	if err != nil {
		return "", "", err
	}
	status, turn := "skipped", ""
	var gateCmd any
	var gateOver *string
	said := "" // the firing's reason, when it says more than what is returned
	off, err := routineHostOff(ctx, tx, r.ID, now)
	if err != nil {
		return "", "", err
	}
	switch {
	case strings.HasPrefix(reason, botIs):
		// a paused bot's gate is not failing: it does not run
		if _, err := gateAfreshTx(ctx, tx, r.ID); err != nil {
			return "", "", err
		}
	case reason != "":
		if off != "" {
			reason += "; " + off
		}
	case gate != nil && r.GateCommand != "" && kind == "scheduled":
		sent, err := gate(ctx, tx, account, r, now)
		var refused *Error
		switch {
		case errors.As(err, &refused):
			reason = gateRefused + refused.Msg
		case err != nil:
			return "", "", err
		default:
			status, gateCmd, gateOver, reason = "gating", sent.Command, sent.Over, gateWaits
			if off != "" {
				said = gateWaits + "; " + off
			}
		}
	default:
		if turn, reason, err = queueRoutineTurn(ctx, tx, account, r, by, now, "", nil); err != nil {
			return "", "", err
		}
		if turn != "" {
			status = "fired"
		}
	}
	var turnRef any
	if turn != "" {
		turnRef = turn
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bot_routine_firings (account_id, bot_id, routine_id, kind, slot, status, reason, turn_id, fired_by, at, gate_command_id, gate_settles_over)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`, account, r.BotID, r.ID, kind, slot, status, cmp.Or(said, reason), turnRef, by, now, gateCmd, gateOver); err != nil {
		return "", "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_routines SET last_fired_at = $2 WHERE id = $1`, r.ID, now); err != nil {
		return "", "", err
	}
	return turn, reason, nil
}

// RunRoutine fires the account's routine id of the bot ref names now, by hand.
func (s *Store) RunRoutine(ctx context.Context, account int64, actor Actor, ref, id string) (string, error) {
	var turn string
	err := s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBotShared(ctx, tx, account, ref) // before its routine
		if err != nil {
			return err
		}
		r, err := lockRoutine(ctx, tx, account, b.ID, id)
		if err != nil {
			return err
		}
		var reason string
		if turn, reason, err = fire(ctx, tx, account, r, "manual", nil, actor.Name, s.now(), nil); err != nil {
			return err
		}
		if turn == "" {
			return conflict("routine %s did not run: %s", r.ID, reason)
		}
		if err := s.useToken(ctx, tx, account, actor, ActionBotRoutineRun, b.ID); err != nil {
			return err
		}
		return publish(ctx, tx, account, b.ID)
	})
	return turn, err
}

// FireDue fires every account's active routines whose next slot has come, once per slot (a slot
// missed while the server was down fires once, as the newest), and moves each to its next slot;
// a one-time routine ends (one whose run waits to be tried again stays as it is, and one whose
// gate no host could take is tried again: gateRetryTx). One past its TooLateAfter is not fired but
// expired, with its bot woken (expireDue). It returns how many slots it fired, skipped or expired.
func (s *Store) FireDue(ctx context.Context) (int, error) {
	now := s.now()
	n, expireErr := s.expireDue(ctx, now)
	for {
		done := 0
		var pushes []pending
		err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			missed := map[string][]expired{} // by bot
			rows, err := tx.Query(ctx, `SELECT `+routineColumns+`, account_id FROM bot_routines
				WHERE status = 'active' AND (next_at IS NULL OR next_at <= $1 AND NOT `+pastTooLate("bot_routines", "$1")+`)
				  AND NOT (next_at IS NULL AND run_at IS NOT NULL AND EXISTS (SELECT 1 FROM bot_turns t
					WHERE t.routine_id = bot_routines.id AND t.status IN ('queued', 'starting', 'running')))
				ORDER BY next_at NULLS FIRST LIMIT $2 FOR UPDATE SKIP LOCKED`, now, fireBatch)
			if err != nil {
				return err
			}
			type due struct {
				r       Routine
				account int64
			}
			var list []due
			for rows.Next() {
				var d due
				err := rows.Scan(&d.r.ID, &d.r.BotID, &d.r.Name, &d.r.Instructions, &d.r.Cron, &d.r.EverySeconds, &d.r.RunAt, &d.r.TZ,
					&d.r.GateCommand, &d.r.IsolatedSession, &d.r.OverlapPolicy, &d.r.ModelClass, &d.r.MaxConsecutiveFailures,
					&d.r.ConsecutiveFailures, &d.r.Status, &d.r.StatusReason, &d.r.NextAt, &d.r.CreatedBy, &d.r.CreatedAt, &d.r.PostsToMain, &d.r.TooLateAfter, &d.r.Host, &d.account)
				if err != nil {
					rows.Close()
					return err
				}
				list = append(list, d)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for _, d := range list {
				r := d.r
				c, err := cadenceOf(r)
				if err != nil {
					r.Status, r.StatusReason, r.NextAt = RoutinePaused, fmt.Sprintf("bad cadence: %v", err), nil
					if err := saveMovedRoutine(ctx, tx, r, d.r.Status, now); err != nil {
						return err
					}
					continue
				}
				if r.NextAt == nil {
					activate(&r, now)
					if err := saveMovedRoutine(ctx, tx, r, d.r.Status, now); err != nil {
						return err
					}
					if err := publish(ctx, tx, d.account, r.BotID); err != nil {
						return err
					}
					continue
				}
				// the newest slot that has come: earlier missed ones coalesce into it
				slot := *r.NextAt
				for i := 0; i < 10000; i++ {
					nx, ok := c.next(slot)
					if !ok || nx.After(now) {
						break
					}
					slot = nx
				}
				var seen bool
				var turn, reason string
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_routine_firings WHERE routine_id = $1 AND kind = 'scheduled' AND slot = $2)`,
					r.ID, slot).Scan(&seen); err != nil {
					return err
				}
				if !seen {
					if turn, reason, err = fire(ctx, tx, d.account, r, "scheduled", &slot, "scheduler", now, s.Gate); err != nil {
						return err
					}
					n++
				}
				if nx, ok := c.next(slot); ok && c.at == nil {
					r.NextAt = &nx
				} else {
					r.NextAt, r.Status, r.StatusReason = nil, RoutineEnded, "fired its one time"
					if turn == "" && reason != "" && reason != gateWaits {
						r.StatusReason = "its one time was skipped: " + reason
					}
				}
				if err := saveMovedRoutine(ctx, tx, r, d.r.Status, now); err != nil {
					return err
				}
				if strings.HasPrefix(reason, gateRefused) {
					p, x, err := gateRetryTx(ctx, tx, d.account, r.ID, now)
					if err != nil {
						return err
					}
					if x != nil {
						missed[r.BotID] = append(missed[r.BotID], *x)
					}
					pushes = addPending(pushes, p)
				}
				if err := publish(ctx, tx, d.account, r.BotID); err != nil {
					return err
				}
			}
			for _, bot := range slices.Sorted(maps.Keys(missed)) {
				if err := wakeForExpiredTx(ctx, tx, missed[bot][0].account, bot, missed[bot], now); err != nil {
					return err
				}
			}
			done = len(list)
			return nil
		})
		if err != nil {
			return n, errors.Join(expireErr, err)
		}
		s.sendPushes(ctx, pushes)
		if done < fireBatch {
			return n, expireErr
		}
	}
}
