// Package schedule is workflow schedules: a saved workflow, input and placement the server starts
// as a normal workflow run on a cadence (a cron expression in a time zone, an interval, or once
// at an instant).
//
// A schedule is a trigger, like an email or a voice memo: each slot starts one run through the
// engine's own start path, so a scheduled run queues, is placed, asks, alerts and lands like any
// other, and workflow_runs.schedule_id says which schedule started it. The server fires schedules,
// not a host's daemon, so a schedule outlives any host. Every slot reached is one row of
// workflow_schedule_firings (unique per schedule and slot), written in the transaction that starts
// its run while the schedule's row is locked, so no slot starts two runs, however many server
// instances tick.
package schedule

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // schedules name IANA zones, whatever the image has

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Statuses.
const (
	StatusActive          = "active"
	StatusPaused          = "paused"
	StatusPendingApproval = "pending_approval" // made or changed with a host key: fires only once approved in a browser
	StatusEnded           = "ended"
)

// Overlap policies: what a slot does while a run of its schedule is unfinished.
const (
	OverlapSkip  = "skip"  // record the slot skipped
	OverlapQueue = "queue" // start a run that waits for the live one to finish
	OverlapAllow = "allow" // start a run anyway
)

// Queue priority settings: whether a schedule's runs get scheduled queue priority or wait by normal age.
const (
	QueuePriorityScheduled = "scheduled" // default: ahead of resumed and new runs, obeying capacity checks
	QueuePriorityNormal    = "normal"    // back in line by normal age (for background/audit schedules)
)

// Limits and defaults.
const (
	Interval        = 15 * time.Second // how often the server looks for due slots
	DefaultCatchUp  = time.Hour        // how late a slot may still fire
	MaxCatchUp      = 7 * 24 * time.Hour
	MinEvery        = time.Minute
	MaxInputBytes   = 1 << 20
	maxNameRunes    = 200
	maxHostWhyRunes = 300   // of why a host should change
	maxSlotWalk     = 10000 // slots counted when coalescing late ones
	tickBatch       = 100
)

// Error is a refusal with the HTTP status it answers.
type Error struct {
	Status int
	Msg    string
	Stale  bool        // the schedule changed since the version the caller read (asSeen)
	Code   string      // identifies overlap and EndFromRun refusals
	Reason audit.Words // Msg without what whoever asked wrote (audit.Reason)
}

func (e *Error) Error() string { return e.Msg }

// AuditReason is why, as audit keeps it.
func (e *Error) AuditReason() audit.Words { return e.Reason }

func refusal(status int, format string, a ...any) *Error {
	return &Error{Status: status, Msg: fmt.Sprintf(format, a...), Reason: audit.Reason(format, a...)}
}

// ErrNotFound: no such schedule in the account.
var ErrNotFound = &Error{Status: 404, Msg: "no such schedule in this account"}

func bad(format string, a ...any) error       { return refusal(400, format, a...) }
func forbidden(format string, a ...any) error { return refusal(403, format, a...) }

// ErrUnseen refuses a browser that acts on a schedule waiting for approval and does not name the version it read.
var ErrUnseen = &Error{Status: 400, Msg: "name the version of the schedule you read: reload the page and review it again"}

func conflict(format string, a ...any) error { return refusal(409, format, a...) }

// Actor is who changes a schedule: a signed-in browser (Zach) or a host's key (an agent).
type Actor struct {
	Browser bool
	Name    string // the account's username, or the host's name
}

func (a Actor) label() string {
	if a.Browser {
		return "browser:" + a.Name
	}
	return "host:" + a.Name
}

// Spec is a new schedule (POST /api/workflow-schedules).
type Spec struct {
	WorkflowID    string     `json:"workflowId"`
	Name          string     `json:"name"`
	Input         string     `json:"input"`
	Host          string     `json:"host,omitempty"`       // "" (the workflow's), auto, or a host
	Repo          string     `json:"repo,omitempty"`       // explicit repository for a match-project workflow
	ModelGroup    string     `json:"modelGroup,omitempty"` // orchestrator override: a model group's token, instead of Provider and Model
	Provider      string     `json:"provider,omitempty"`   // orchestrator override, with Model
	Model         string     `json:"model,omitempty"`
	Thinking      string     `json:"thinking,omitempty"`
	Cron          string     `json:"cron,omitempty"`          // one cadence: cron (with timezone), every or at
	Timezone      string     `json:"timezone,omitempty"`      // IANA zone of cron; default UTC
	Every         string     `json:"every,omitempty"`         // a Go duration of at least 1m
	At            *time.Time `json:"at,omitempty"`            // a one-shot instant
	Overlap       string     `json:"overlap,omitempty"`       // skip (default), queue or allow
	QueuePriority string     `json:"queuePriority,omitempty"` // scheduled (default) or normal
	CatchUp       string     `json:"catchUp,omitempty"`       // how late a slot may fire; default 1h
	MaxRuns       *int       `json:"maxRuns,omitempty"`
	ExpiresAt     *time.Time `json:"expiresAt,omitempty"`
	Source        string     `json:"source,omitempty"`     // where it came from, such as paseo:<host>:<id>
	Paused        bool       `json:"paused,omitempty"`     // make it paused
	RunsMayEnd    bool       `json:"runsMayEnd,omitempty"` // its V2 runs may end it (EndFromRun)
}

// Patch changes a schedule (PUT /api/workflow-schedules/{id}): each field given replaces the
// old one. Any of cron, every or at replaces the cadence whole. maxRuns 0 and expiresAt "" clear.
type Patch struct {
	WorkflowID    *string    `json:"workflowId,omitempty"`
	Name          *string    `json:"name,omitempty"`
	Input         *string    `json:"input,omitempty"`
	Host          *string    `json:"host,omitempty"`
	Repo          *string    `json:"repo,omitempty"`
	ModelGroup    *string    `json:"modelGroup,omitempty"` // clears provider, model and thinking, as they clear it
	Provider      *string    `json:"provider,omitempty"`
	Model         *string    `json:"model,omitempty"`
	Thinking      *string    `json:"thinking,omitempty"`
	Cron          *string    `json:"cron,omitempty"`
	Timezone      *string    `json:"timezone,omitempty"`
	Every         *string    `json:"every,omitempty"`
	At            *time.Time `json:"at,omitempty"`
	Overlap       *string    `json:"overlap,omitempty"`
	QueuePriority *string    `json:"queuePriority,omitempty"`
	CatchUp       *string    `json:"catchUp,omitempty"`
	MaxRuns       *int       `json:"maxRuns,omitempty"`
	ExpiresAt     *string    `json:"expiresAt,omitempty"`
	Source        *string    `json:"source,omitempty"`
	RunsMayEnd    *bool      `json:"runsMayEnd,omitempty"`
	Why           *string    `json:"why,omitempty"` // why only the host changes, for the owner who approves it
}

// onlyHost says p changes where its runs go and nothing else.
func (p Patch) onlyHost() bool {
	host := p.Host != nil
	p.Host, p.Why = nil, nil
	return host && p == Patch{}
}

// onlyModel says p changes the model its runs use and nothing else.
func (p Patch) onlyModel() bool {
	if p.ModelGroup == nil && p.Provider == nil && p.Model == nil && p.Thinking == nil {
		return false
	}
	p.ModelGroup, p.Provider, p.Model, p.Thinking = nil, nil, nil, nil
	return p == Patch{}
}

// Model is what a schedule's runs' orchestrators start on: a provider and model, or a model group
// (its token); none of them is the workflow's own.
type Model struct {
	ModelGroup string `json:"modelGroup"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	Thinking   string `json:"thinking"`
}

// Text is m in words, with the names of the model groups by token (nil: tokens as they are).
func (m Model) Text(names map[string]string) string {
	switch {
	case m.ModelGroup != "" && names[m.ModelGroup] != "":
		return "model group " + names[m.ModelGroup]
	case m.ModelGroup != "":
		return "model group " + m.ModelGroup
	case m.Provider == "":
		return "the workflow's own model"
	case m.Thinking != "":
		return m.Provider + " · " + m.Model + " · " + m.Thinking + " thinking"
	}
	return m.Provider + " · " + m.Model
}

// apply is m with what p changes. Naming a group drops the fixed model, and naming a provider or
// model drops the group.
func (m Model) apply(p Patch) (Model, error) {
	fixed := false
	for _, f := range []*string{p.Provider, p.Model, p.Thinking} {
		fixed = fixed || f != nil && strings.TrimSpace(*f) != ""
	}
	if p.ModelGroup != nil {
		m.ModelGroup = workflow.GroupRef(*p.ModelGroup)
		if m.ModelGroup != "" {
			if fixed {
				return m, bad("give a modelGroup or a provider, model and thinking, not both")
			}
			return Model{ModelGroup: m.ModelGroup}, nil
		}
	}
	if fixed {
		m.ModelGroup = ""
	}
	for dst, v := range map[*string]*string{&m.Provider: p.Provider, &m.Model: p.Model, &m.Thinking: p.Thinking} {
		if v != nil {
			*dst = strings.TrimSpace(*v)
		}
	}
	return m, nil
}

// ModelChange is a change of only the model that a host key asked for on an approved schedule, which
// fires on with its approved model until a browser approves the change.
type ModelChange struct {
	Model
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// HostChange is a change of only the host that a host key asked for on an approved schedule, which
// fires on where it was approved to until a browser approves the change.
type HostChange struct {
	Host string    `json:"host"` // as Schedule.Host
	Why  string    `json:"why"`
	By   string    `json:"by"`
	At   time.Time `json:"at"`
}

func HostText(host string) string {
	switch host {
	case "":
		return "the machine with the most room"
	case workflow.HostAuto:
		return "any host with room"
	}
	return host
}

// Schedule is a workflow_schedules row; exactly one of Cron, EverySeconds and RunAt is set.
type Schedule struct {
	ID             string     `json:"id"`
	Account        int64      `json:"-"`
	WorkflowID     string     `json:"workflowId"`
	Name           string     `json:"name"`
	Input          string     `json:"input"`
	Host           string     `json:"host"`
	Repo           string     `json:"repo"`
	ModelGroup     string     `json:"modelGroup"`
	Provider       string     `json:"provider"`
	Model          string     `json:"model"`
	Thinking       string     `json:"thinking"`
	Cron           string     `json:"cron"`
	Timezone       string     `json:"timezone"`
	EverySeconds   *int       `json:"everySeconds"`
	RunAt          *time.Time `json:"at"`
	Overlap        string     `json:"overlap"`
	QueuePriority  string     `json:"queuePriority"`
	CatchUpSeconds int        `json:"catchUpSeconds"`
	MaxRuns        *int       `json:"maxRuns"`
	ExpiresAt      *time.Time `json:"expiresAt"`
	Status         string     `json:"status"`
	NextFireAt     *time.Time `json:"nextFireAt"`
	FiredCount     int        `json:"firedCount"`
	LastFiredAt    *time.Time `json:"lastFiredAt"`
	PausedAt       *time.Time `json:"pausedAt"`
	EndedAt        *time.Time `json:"endedAt"`
	EndReason      string     `json:"endReason"`
	CreatedBy      string     `json:"createdBy"`
	UpdatedBy      string     `json:"updatedBy"`
	ApprovedAt     *time.Time `json:"approvedAt"`
	ApprovedBy     string     `json:"approvedBy"`
	Source         string     `json:"source"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
	RunsMayEnd     bool       `json:"runsMayEnd"`
	Revision       int        `json:"revision"` // counted by the database (workflow_schedules_count_revision)
	// PendingModel is a change of its model waiting for approval while it fires on without it.
	PendingModel *ModelChange `json:"pendingModel"`
	// A host change waits independently of a model change.
	PendingHost *HostChange `json:"pendingHost"`
}

// HostChangeVersion names the change of host waiting as it is read now, and the schedule it is a
// change of; "" when none waits. Firing moves updated_at but neither of these.
func (s Schedule) HostChangeVersion() string {
	if s.PendingHost == nil {
		return ""
	}
	b, _ := json.Marshal(s.PendingHost)
	return fmt.Sprintf("%d.%d.%x", s.PendingHost.At.UnixMicro(), s.Revision, sha256.Sum256(b))
}

func (s Schedule) Uses() Model { return Model{s.ModelGroup, s.Provider, s.Model, s.Thinking} }

func (s *Schedule) use(m Model) {
	s.ModelGroup, s.Provider, s.Model, s.Thinking = m.ModelGroup, m.Provider, m.Model, m.Thinking
}

func (s Schedule) Expired(now time.Time) bool {
	return s.ExpiresAt != nil && !s.ExpiresAt.After(now)
}

func (s Schedule) NeedsApproval() bool {
	return s.PendingHost != nil || s.NeedsScheduleOrModelApproval()
}

// NeedsScheduleOrModelApproval identifies the decisions handled by Approve.
// Only ApproveHost and KeepHost can decide a host change.
func (s Schedule) NeedsScheduleOrModelApproval() bool {
	return s.Status == StatusPendingApproval || s.Status == StatusPaused && s.ApprovedAt == nil || s.PendingModel != nil
}

// Version names s as it is read now, for acting on it as seen (asSeen): updated_at in microseconds.
func (s Schedule) Version() string { return strconv.FormatInt(s.UpdatedAt.UnixMicro(), 10) }

const scheduleColumns = `id::text, account_id, workflow_id::text, name, input, host, repo, orchestrator_provider, orchestrator_model,
	orchestrator_thinking, cron, timezone, every_seconds, run_at, overlap, queue_priority, catch_up_seconds, max_runs, expires_at, status,
	next_fire_at, fired_count, last_fired_at, paused_at, ended_at, end_reason, created_by, updated_by, approved_at,
	approved_by, source, created_at, updated_at, runs_may_end, revision,
	orchestrator_model_group, pending_model, pending_host`

func scanSchedule(row pgx.Row) (Schedule, error) {
	var s Schedule
	err := row.Scan(&s.ID, &s.Account, &s.WorkflowID, &s.Name, &s.Input, &s.Host, &s.Repo, &s.Provider, &s.Model,
		&s.Thinking, &s.Cron, &s.Timezone, &s.EverySeconds, &s.RunAt, &s.Overlap, &s.QueuePriority, &s.CatchUpSeconds, &s.MaxRuns, &s.ExpiresAt,
		&s.Status, &s.NextFireAt, &s.FiredCount, &s.LastFiredAt, &s.PausedAt, &s.EndedAt, &s.EndReason, &s.CreatedBy,
		&s.UpdatedBy, &s.ApprovedAt, &s.ApprovedBy, &s.Source, &s.CreatedAt, &s.UpdatedAt, &s.RunsMayEnd, &s.Revision,
		&s.ModelGroup, &s.PendingModel, &s.PendingHost)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, err
}

// Service keeps an account's schedules and fires them.
type Service struct {
	DB     *pgxpool.Pool
	Engine *workflow.Engine
	Now    func() time.Time // default time.Now
	// Started, when set, is called after a tick's transaction started a run (the server kicks
	// its run queue, so the run need not wait for the queue's next pass).
	Started func(context.Context)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// cadence is when a schedule's slots are.
type cadence struct {
	cron   *Cron
	loc    *time.Location
	every  time.Duration
	anchor time.Time // every: slots are anchor + n*every
	at     *time.Time
}

func cadenceOf(s Schedule) (cadence, error) {
	switch {
	case s.Cron != "":
		c, err := ParseCron(s.Cron)
		if err != nil {
			return cadence{}, err
		}
		loc := time.UTC
		if s.Timezone != "" {
			if loc, err = time.LoadLocation(s.Timezone); err != nil {
				return cadence{}, fmt.Errorf("time zone %q: %v", s.Timezone, err)
			}
		}
		return cadence{cron: &c, loc: loc}, nil
	case s.EverySeconds != nil:
		return cadence{every: time.Duration(*s.EverySeconds) * time.Second, anchor: s.CreatedAt.Truncate(time.Second)}, nil
	case s.RunAt != nil:
		return cadence{at: s.RunAt}, nil
	}
	return cadence{}, errors.New("no cadence: give cron, every or at")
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

// first is the slot a schedule made active now fires at next: a one-shot's own instant (even if
// it just passed: the tick then fires or misses it by its catch-up), else the next after now.
func (c cadence) first(now time.Time) (time.Time, bool) {
	if c.at != nil {
		return c.at.UTC(), true
	}
	return c.next(now)
}

// Get reads as the account (RLS), so another account's schedule is ErrNotFound, never forbidden.
func (s *Service) Get(ctx context.Context, account int64, id string) (Schedule, error) {
	if !validID(id) {
		return Schedule{}, ErrNotFound
	}
	return scanSchedule(s.DB.QueryRow(ctx, "SELECT "+scheduleColumns+" FROM workflow_schedules WHERE id = $1 AND account_id = $2", id, account))
}

// Load reads schedule id through q, a pool or transaction that reads as an account (its
// read-only role, whose row-level security keeps other accounts' schedules out).
func Load(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string) (Schedule, error) {
	if !validID(id) {
		return Schedule{}, ErrNotFound
	}
	return scanSchedule(q.QueryRow(ctx, "SELECT "+scheduleColumns+" FROM workflow_schedules WHERE id = $1", id))
}

// Cadence says when s runs, in words where it can: "daily at 05:00", "every 2h", "once at …".
func (s Schedule) Cadence() string {
	return CadenceText(s.Cron, s.EverySeconds, s.RunAt)
}

// CadenceText names common cron shapes in words ("weekdays at 10:00") and falls back to the
// expression; a one-shot instant is RFC 3339 in UTC, for the page to show in the browser's zone.
func CadenceText(cron string, everySeconds *int, at *time.Time) string {
	switch {
	case at != nil:
		return "once at " + at.UTC().Format(time.RFC3339)
	case everySeconds != nil:
		return "every " + EveryText(time.Duration(*everySeconds)*time.Second)
	}
	return CronText(cron)
}

var cronDays = map[string]string{"*": "daily", "1-5": "weekdays", "0,6": "weekends", "6,0": "weekends", "0": "Sundays", "7": "Sundays",
	"1": "Mondays", "2": "Tuesdays", "3": "Wednesdays", "4": "Thursdays", "5": "Fridays", "6": "Saturdays"}

// CronText is a cron expression in words where it is a common shape ("weekdays at 10:00",
// "hourly at :30"), else "cron <expr>".
func CronText(cron string) string {
	f := strings.Fields(cron)
	if len(f) == 5 && f[2] == "*" && f[3] == "*" {
		m, errM := strconv.Atoi(f[0])
		h, errH := strconv.Atoi(f[1])
		okM := errM == nil && strconv.Itoa(m) == f[0]
		okH := errH == nil && strconv.Itoa(h) == f[1]
		switch {
		case okM && f[1] == "*" && f[4] == "*":
			return fmt.Sprintf("hourly at :%02d", m)
		case okM && okH && cronDays[f[4]] != "":
			return fmt.Sprintf("%s at %02d:%02d", cronDays[f[4]], h, m)
		}
	}
	return "cron " + cron
}

// EveryText is an interval without its trailing zero units: "30m", "2h", "1h30m".
func EveryText(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func validID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, r := range id {
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if r != '-' {
				return false
			}
		case (r < '0' || r > '9') && (r < 'a' || r > 'f'):
			return false
		}
	}
	return true
}

func parseDuration(what, text string, min, max time.Duration) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(text))
	if err != nil {
		return 0, bad("%s %q: want a duration such as 30m, 2h or 1h30m", what, text)
	}
	if d < min || (max > 0 && d > max) {
		if max > 0 {
			return 0, bad("%s %s: want between %s and %s", what, text, min, max)
		}
		return 0, bad("%s %s: want at least %s", what, text, min)
	}
	return d, nil
}

// check validates s (its fields already normalized) for account at now.
func (s *Service) check(ctx context.Context, q pgx.Tx, account int64, sc *Schedule, now time.Time) error {
	sc.Name = strings.TrimSpace(sc.Name)
	if sc.Name == "" {
		return bad("a schedule needs a name")
	}
	if len([]rune(sc.Name)) > maxNameRunes {
		return bad("name: at most %d characters", maxNameRunes)
	}
	if strings.TrimSpace(sc.Input) == "" {
		return bad("a schedule needs input: what each run should do")
	}
	if len(sc.Input) > MaxInputBytes {
		return bad("input: at most %d bytes", MaxInputBytes)
	}
	if strings.ContainsRune(sc.Input, 0) || strings.ContainsRune(sc.Repo, 0) {
		return bad("input and repo cannot contain a NUL character")
	}
	if err := agenttext.Validate(sc.Input); err != nil {
		return bad("input: %v; keep credentials out of a schedule's input", err)
	}
	if !validID(sc.WorkflowID) {
		return bad("workflow %q is not one of this account's workflows", sc.WorkflowID)
	}
	var ok bool
	if err := q.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM workflows WHERE id = $1 AND account_id = $2 AND deleted_at IS NULL)", sc.WorkflowID, account).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return bad("workflow %s is not one of this account's workflows", sc.WorkflowID)
	}
	if err := s.refuseV1(ctx, q, account, *sc); err != nil {
		return err
	}
	sc.Host = strings.TrimSpace(sc.Host)
	if err := checkHost(ctx, q, account, sc.Host); err != nil {
		return err
	}
	sc.Repo = strings.TrimSpace(sc.Repo)
	sc.Provider, sc.Model, sc.Thinking = strings.TrimSpace(sc.Provider), strings.TrimSpace(sc.Model), strings.TrimSpace(sc.Thinking)
	if (sc.Provider == "") != (sc.Model == "") {
		return bad("an orchestrator override needs both provider and model")
	}
	if sc.Thinking != "" && sc.Provider == "" {
		return bad("thinking needs an orchestrator provider and model")
	}
	if sc.ModelGroup != "" {
		if sc.Provider != "" {
			return bad("give a modelGroup or a provider, model and thinking, not both")
		}
		token, err := workflow.CheckModelGroup(ctx, q, account, "schedule", sc.ModelGroup)
		if err != nil {
			return bad("%v", err)
		}
		sc.ModelGroup = token
	}
	switch sc.Overlap {
	case "":
		sc.Overlap = OverlapSkip
	case OverlapSkip, OverlapQueue, OverlapAllow:
	default:
		return bad("overlap %q: want skip, queue or allow", sc.Overlap)
	}
	sc.QueuePriority = strings.TrimSpace(sc.QueuePriority)
	switch sc.QueuePriority {
	case "":
		sc.QueuePriority = QueuePriorityScheduled
	case QueuePriorityScheduled, QueuePriorityNormal:
	default:
		return bad("queuePriority %q: want %s or %s", sc.QueuePriority, QueuePriorityScheduled, QueuePriorityNormal)
	}
	if sc.CatchUpSeconds < 0 || time.Duration(sc.CatchUpSeconds)*time.Second > MaxCatchUp {
		return bad("catch-up: want between 0 and %s", MaxCatchUp)
	}
	n := 0
	if sc.Cron != "" {
		n++
	}
	if sc.EverySeconds != nil {
		n++
	}
	if sc.RunAt != nil {
		n++
	}
	if n != 1 {
		return bad("give exactly one cadence: cron (with timezone), every or at")
	}
	if sc.Timezone != "" && sc.Cron == "" {
		return bad("timezone goes with cron only")
	}
	if sc.EverySeconds != nil && time.Duration(*sc.EverySeconds)*time.Second < MinEvery {
		return bad("every: at least %s", MinEvery)
	}
	if _, err := cadenceOf(*sc); err != nil {
		return bad("%v", err)
	}
	if sc.MaxRuns != nil && *sc.MaxRuns < 1 {
		return bad("maxRuns: at least 1 (leave it out for no limit)")
	}
	if sc.ExpiresAt != nil && !sc.ExpiresAt.After(now) {
		return bad("expiresAt %s has passed", sc.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return nil
}

// refuseV1 refuses to save, approve or resume sc when V1 is off and its workflow is V1, as no slot of it would
// start a run. To pause or delete it, or turn down a change of it, does not ask here.
func (s *Service) refuseV1(ctx context.Context, q pgx.Tx, account int64, sc Schedule) error {
	why, err := s.Engine.WhyNoScheduleTx(ctx, q, account, sc.WorkflowID)
	if err == nil && why != "" {
		err = bad("%s", why)
	}
	return err
}

// checkHost refuses a host a schedule of account may not name.
func checkHost(ctx context.Context, q pgx.Tx, account int64, host string) error {
	if host == "" || host == workflow.HostAuto {
		return nil
	}
	if !hostclient.ValidName(host) {
		return bad("%q is not a host's name", host)
	}
	var ok bool
	if err := q.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM host_keys WHERE host = $1 AND account_id = $2)", host, account).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return bad("host %s is not one of this account's hosts", host)
	}
	if box, err := workflow.IsDevbox(ctx, q, host); err != nil {
		return err
	} else if box {
		return bad("%v", workflow.ScheduleOnDevbox(host))
	}
	return nil
}

// activate makes sc active from now: its next slot, or ended when it has none left.
func activate(sc *Schedule, now time.Time) {
	sc.Status, sc.PausedAt, sc.EndedAt, sc.EndReason = StatusActive, nil, nil, ""
	c, err := cadenceOf(*sc)
	if err != nil {
		end(sc, now, err.Error())
		return
	}
	next, ok := c.first(now)
	switch {
	case !ok:
		end(sc, now, "no slots left")
	case sc.MaxRuns != nil && sc.FiredCount >= *sc.MaxRuns:
		end(sc, now, fmt.Sprintf("ran its %d runs (maxRuns)", *sc.MaxRuns))
	case sc.ExpiresAt != nil && next.After(*sc.ExpiresAt):
		end(sc, now, "expired at "+sc.ExpiresAt.UTC().Format(time.RFC3339))
	default:
		sc.NextFireAt = &next
	}
}

// isOver reports whether sc has ended by now, and why: ended already, past its expiry or its only slot (and
// that slot's catch-up), or paused with nothing left to resume.
func isOver(sc Schedule, now time.Time) (why string, over bool) {
	switch {
	case sc.Status == StatusEnded:
	case sc.Expired(now):
		end(&sc, now, "expired at "+sc.ExpiresAt.UTC().Format(time.RFC3339))
	case sc.RunAt != nil && now.Sub(*sc.RunAt) > time.Duration(sc.CatchUpSeconds)*time.Second:
		end(&sc, now, "its only slot, "+sc.RunAt.UTC().Format(time.RFC3339)+", has passed")
	case sc.Status == StatusPaused:
		activate(&sc, now)
	}
	return sc.EndReason, sc.Status == StatusEnded
}

func end(sc *Schedule, now time.Time, reason string) {
	sc.PendingModel, sc.PendingHost = nil, nil
	sc.Status, sc.NextFireAt, sc.EndReason = StatusEnded, nil, reason
	sc.EndedAt = &now
}

// Create makes a schedule. A browser's is active (or paused, if asked) at once; a host key's
// waits for approval in a browser.
func (s *Service) Create(ctx context.Context, account int64, actor Actor, spec Spec) (string, error) {
	now := s.now()
	sc := Schedule{
		WorkflowID: strings.TrimSpace(spec.WorkflowID), Name: spec.Name, Input: spec.Input, Host: spec.Host, Repo: spec.Repo,
		ModelGroup: workflow.GroupRef(spec.ModelGroup), Provider: spec.Provider, Model: spec.Model, Thinking: spec.Thinking, Cron: strings.TrimSpace(spec.Cron),
		Timezone: strings.TrimSpace(spec.Timezone), RunAt: spec.At, Overlap: strings.TrimSpace(spec.Overlap),
		QueuePriority:  strings.TrimSpace(spec.QueuePriority),
		CatchUpSeconds: int(DefaultCatchUp / time.Second), MaxRuns: spec.MaxRuns, ExpiresAt: spec.ExpiresAt,
		Source: strings.TrimSpace(spec.Source), CreatedBy: actor.label(), UpdatedBy: actor.label(), CreatedAt: now,
		RunsMayEnd: spec.RunsMayEnd,
	}
	if strings.TrimSpace(spec.Every) != "" {
		d, err := parseDuration("every", spec.Every, MinEvery, 0)
		if err != nil {
			return "", err
		}
		secs := int(d / time.Second)
		sc.EverySeconds = &secs
	}
	if strings.TrimSpace(spec.CatchUp) != "" {
		d, err := parseDuration("catchUp", spec.CatchUp, 0, MaxCatchUp)
		if err != nil {
			return "", err
		}
		sc.CatchUpSeconds = int(d / time.Second)
	}
	if sc.RunAt != nil && sc.RunAt.Before(now.Add(-time.Minute)) {
		return "", bad("at %s has passed", sc.RunAt.UTC().Format(time.RFC3339))
	}
	var id string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := s.check(ctx, tx, account, &sc, now); err != nil {
			return err
		}
		switch {
		case !actor.Browser && spec.Paused:
			// Staged: it waits for a browser's approval and stays paused after it, until resumed.
			sc.Status, sc.PausedAt = StatusPaused, &now
		case !actor.Browser:
			sc.Status = StatusPendingApproval
		case spec.Paused:
			sc.Status, sc.PausedAt = StatusPaused, &now
			sc.ApprovedAt, sc.ApprovedBy = &now, actor.Name
		default:
			activate(&sc, now)
			sc.ApprovedAt, sc.ApprovedBy = &now, actor.Name
		}
		if err := tx.QueryRow(ctx, `INSERT INTO workflow_schedules (account_id, workflow_id, name, input, host, repo, orchestrator_provider,
			orchestrator_model, orchestrator_thinking, cron, timezone, every_seconds, run_at, overlap, queue_priority, catch_up_seconds, max_runs, expires_at,
			status, next_fire_at, paused_at, ended_at, end_reason, created_by, updated_by, approved_at, approved_by, source, created_at, updated_at, runs_may_end, orchestrator_model_group)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $24, $25, $26, $27, $28, $28, $29, $30)
			RETURNING id::text`,
			account, sc.WorkflowID, sc.Name, sc.Input, sc.Host, sc.Repo, sc.Provider, sc.Model, sc.Thinking, sc.Cron, sc.Timezone,
			sc.EverySeconds, sc.RunAt, sc.Overlap, sc.QueuePriority, sc.CatchUpSeconds, sc.MaxRuns, sc.ExpiresAt, sc.Status, sc.NextFireAt, sc.PausedAt,
			sc.EndedAt, sc.EndReason, sc.CreatedBy, sc.ApprovedAt, sc.ApprovedBy, sc.Source, now, sc.RunsMayEnd, sc.ModelGroup).Scan(&id); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "workflow_schedule.create",
			ObjectType: "workflow_schedule",
			ObjectID:   id,
			Summary: map[string]any{
				"name":         sc.Name,
				"workflow_id":  sc.WorkflowID,
				"status":       sc.Status,
				"cadence":      sc.Cadence(),
				"runs_may_end": sc.RunsMayEnd,
			},
		})
	})
	return id, err
}

// locked reads the account's schedule id for update in tx. It and fire lock the row FOR NO KEY
// UPDATE: they start a run, which waits for its host's queue, and whoever holds that queue may need
// the schedule FOR KEY SHARE (workflow's lockQueue).
func locked(ctx context.Context, tx pgx.Tx, account int64, id string) (Schedule, error) {
	if !validID(id) {
		return Schedule{}, ErrNotFound
	}
	return scanSchedule(tx.QueryRow(ctx, "SELECT "+scheduleColumns+" FROM workflow_schedules WHERE id = $1 AND account_id = $2 FOR NO KEY UPDATE", id, account))
}

func save(ctx context.Context, tx pgx.Tx, sc Schedule, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE workflow_schedules SET workflow_id = $2, name = $3, input = $4, host = $5, repo = $6,
		orchestrator_provider = $7, orchestrator_model = $8, orchestrator_thinking = $9, cron = $10, timezone = $11, every_seconds = $12,
		run_at = $13, overlap = $14, queue_priority = $15, catch_up_seconds = $16, max_runs = $17, expires_at = $18, status = $19, next_fire_at = $20,
		paused_at = $21, ended_at = $22, end_reason = $23, updated_by = $24, approved_at = $25, approved_by = $26, source = $27,
		fired_count = $28, last_fired_at = $29, updated_at = $30, runs_may_end = $31,
		orchestrator_model_group = $32, pending_model = $33, pending_host = $34
		WHERE id = $1`,
		sc.ID, sc.WorkflowID, sc.Name, sc.Input, sc.Host, sc.Repo, sc.Provider, sc.Model, sc.Thinking, sc.Cron, sc.Timezone,
		sc.EverySeconds, sc.RunAt, sc.Overlap, sc.QueuePriority, sc.CatchUpSeconds, sc.MaxRuns, sc.ExpiresAt, sc.Status, sc.NextFireAt,
		sc.PausedAt, sc.EndedAt, sc.EndReason, sc.UpdatedBy, sc.ApprovedAt, sc.ApprovedBy, sc.Source, sc.FiredCount,
		sc.LastFiredAt, now, sc.RunsMayEnd, sc.ModelGroup, sc.PendingModel, sc.PendingHost)
	return err
}

// change runs fn on the account's schedule id, locked, and saves what it leaves.
func (s *Service) change(ctx context.Context, account int64, id string, fn func(tx pgx.Tx, sc *Schedule, now time.Time) error) error {
	now := s.now()
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sc, err := locked(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if err := fn(tx, &sc, now); err != nil {
			return err
		}
		return save(ctx, tx, sc, now)
	})
}

// Update applies p. A browser's change keeps the schedule's status (an active one's next slot
// is worked out again); a host key's sends it back for approval, firing nothing until then. But a
// host key's change of only the model or only the host, on a schedule that was approved, waits beside
// it (PendingModel, PendingHost) while it fires on as approved, so such a change misses no slot.
func (s *Service) Update(ctx context.Context, account int64, actor Actor, id string, p Patch) error {
	if p.Why != nil && !p.onlyHost() {
		return bad("why goes with a change of only the host")
	}
	return s.change(ctx, account, id, func(tx pgx.Tx, sc *Schedule, now time.Time) error {
		before := *sc
		approved := sc.ApprovedAt != nil && (sc.Status == StatusActive || sc.Status == StatusPaused)
		if !actor.Browser && approved && p.onlyHost() {
			return s.askHost(ctx, tx, account, actor, sc, p, now)
		}
		if !actor.Browser && approved && p.onlyModel() {
			return s.askModel(ctx, tx, account, actor, sc, p, now)
		}
		if sc.PendingHost != nil && !actor.Browser {
			sc.Host, sc.PendingHost = sc.PendingHost.Host, nil // all of it waits for approval now
		}
		if sc.PendingModel != nil && !actor.Browser {
			// All of it waits for approval now, the model asked for before too.
			sc.use(sc.PendingModel.Model)
			sc.PendingModel = nil
		}
		if err := s.patch(sc, p, now); err != nil {
			return err
		}
		if err := s.check(ctx, tx, account, sc, now); err != nil {
			return err
		}
		sc.UpdatedBy = actor.label()
		switch {
		case !actor.Browser:
			sc.Status, sc.NextFireAt, sc.ApprovedAt, sc.ApprovedBy = StatusPendingApproval, nil, nil, ""
			sc.PausedAt, sc.EndedAt, sc.EndReason = nil, nil, ""
		case sc.Status == StatusActive:
			activate(sc, now)
		}
		return auditUpdate(ctx, tx, account, before, *sc, now)
	})
}

// patch gives sc the fields of p, unchecked but for what cannot be read.
func (*Service) patch(sc *Schedule, p Patch, now time.Time) error {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = *v
		}
	}
	set(&sc.WorkflowID, p.WorkflowID)
	set(&sc.Name, p.Name)
	set(&sc.Input, p.Input)
	was := sc.Host
	set(&sc.Host, p.Host)
	if strings.TrimSpace(sc.Host) != was {
		sc.PendingHost = nil // the owner chose a host since
	}
	set(&sc.Repo, p.Repo)
	uses, err := sc.Uses().apply(p)
	if err != nil {
		return err
	}
	if uses != sc.Uses() {
		sc.PendingModel = nil // the owner chose a model since
	}
	sc.use(uses)
	set(&sc.Overlap, p.Overlap)
	set(&sc.QueuePriority, p.QueuePriority)
	set(&sc.Source, p.Source)
	if p.RunsMayEnd != nil {
		sc.RunsMayEnd = *p.RunsMayEnd
	}
	if p.Cron != nil || p.Every != nil || p.At != nil {
		// A new cron keeps the zone the schedule had (a cron one's); only leaving cron clears it.
		zone := sc.Timezone
		sc.Cron, sc.Timezone, sc.EverySeconds, sc.RunAt = "", "", nil, nil
		if p.Cron != nil {
			sc.Cron = strings.TrimSpace(*p.Cron)
			if sc.Cron != "" {
				sc.Timezone = zone
			}
		}
		if p.Every != nil && strings.TrimSpace(*p.Every) != "" {
			d, err := parseDuration("every", *p.Every, MinEvery, 0)
			if err != nil {
				return err
			}
			secs := int(d / time.Second)
			sc.EverySeconds = &secs
		}
		if p.At != nil {
			if p.At.Before(now.Add(-time.Minute)) {
				return bad("at %s has passed", p.At.UTC().Format(time.RFC3339))
			}
			sc.RunAt = p.At
		}
	}
	if p.Timezone != nil {
		sc.Timezone = strings.TrimSpace(*p.Timezone)
	}
	if p.CatchUp != nil {
		d, err := parseDuration("catchUp", *p.CatchUp, 0, MaxCatchUp)
		if err != nil {
			return err
		}
		sc.CatchUpSeconds = int(d / time.Second)
	}
	if p.MaxRuns != nil {
		sc.MaxRuns = p.MaxRuns
		if *p.MaxRuns == 0 {
			sc.MaxRuns = nil
		}
	}
	if p.ExpiresAt != nil {
		sc.ExpiresAt = nil
		if strings.TrimSpace(*p.ExpiresAt) != "" {
			t, err := time.Parse(time.RFC3339, strings.TrimSpace(*p.ExpiresAt))
			if err != nil {
				return bad("expiresAt %q: want RFC 3339, such as 2027-01-31T00:00:00Z", *p.ExpiresAt)
			}
			sc.ExpiresAt = &t
		}
	}
	return nil
}

// askModel keeps the model p asks for as sc's change waiting for approval; one back to what sc uses
// already ends the wait.
func (s *Service) askModel(ctx context.Context, tx pgx.Tx, account int64, actor Actor, sc *Schedule, p Patch, now time.Time) error {
	before := sc.PendingModel
	base := sc.Uses()
	if before != nil {
		base = before.Model
	}
	want, err := base.apply(p)
	if err != nil {
		return err
	}
	changed := *sc
	changed.use(want)
	if err := s.check(ctx, tx, account, &changed, now); err != nil {
		return err
	}
	want = changed.Uses()
	sc.PendingModel = nil
	if want != sc.Uses() {
		sc.PendingModel = &ModelChange{Model: want, By: actor.label(), At: now.Truncate(time.Microsecond)} // as updated_at keeps it
	}
	return s.auditModel(ctx, tx, *sc, "workflow_schedule.ask_model", sc.Uses(), want, now)
}

func (s *Service) auditModel(ctx context.Context, tx pgx.Tx, sc Schedule, action string, from, to Model, now time.Time) error {
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(sc.Account), Action: action, ObjectType: "workflow_schedule", ObjectID: sc.ID,
		Summary: map[string]any{"name": sc.Name, "before": from.Text(nil), "after": to.Text(nil)},
	})
}

// KeepModel drops the change of model waiting for approval: the schedule stays as approved. Anyone may.
func (s *Service) KeepModel(ctx context.Context, account int64, actor Actor, id string) error {
	return s.keepModel(ctx, account, actor, id, func(Schedule) error { return nil })
}

// keepModel is KeepModel where check allows it of the schedule as it is, locked.
func (s *Service) keepModel(ctx context.Context, account int64, actor Actor, id string, check func(Schedule) error) error {
	return s.change(ctx, account, id, func(tx pgx.Tx, sc *Schedule, now time.Time) error {
		if err := check(*sc); err != nil {
			return err
		}
		if sc.PendingModel == nil {
			return nil
		}
		asked := sc.PendingModel.Model
		sc.PendingModel, sc.UpdatedBy = nil, actor.label()
		return s.auditModel(ctx, tx, *sc, "workflow_schedule.keep_model", asked, sc.Uses(), now)
	})
}

// askHost keeps the host p asks for as sc's change waiting for approval; the one it has ends the wait.
func (s *Service) askHost(ctx context.Context, tx pgx.Tx, account int64, actor Actor, sc *Schedule, p Patch, now time.Time) error {
	host, why := strings.TrimSpace(*p.Host), ""
	if p.Why != nil {
		why = strings.TrimSpace(*p.Why)
	}
	if len([]rune(why)) > maxHostWhyRunes {
		return bad("why: at most %d characters", maxHostWhyRunes)
	}
	if strings.ContainsRune(why, 0) {
		return bad("why cannot contain a NUL character")
	}
	if err := agenttext.Validate(why); err != nil {
		return bad("why: %v", err)
	}
	if err := s.refuseV1(ctx, tx, account, *sc); err != nil {
		return err
	}
	if err := checkHost(ctx, tx, account, host); err != nil {
		return err
	}
	sc.PendingHost = nil
	if host != sc.Host {
		sc.PendingHost = &HostChange{Host: host, Why: why, By: actor.label(), At: now.Truncate(time.Microsecond)}
	}
	return s.auditHost(ctx, tx, *sc, "workflow_schedule.ask_host", sc.Host, host, now)
}

func (s *Service) auditHost(ctx context.Context, tx pgx.Tx, sc Schedule, action, from, to string, now time.Time) error {
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(sc.Account), Action: action, ObjectType: "workflow_schedule", ObjectID: sc.ID,
		Summary: map[string]any{"name": sc.Name, "before": HostText(from), "after": HostText(to)},
	})
}

// ApproveHost moves the schedule to the host asked for, from its next slot, and KeepHost turns that
// down. Only a browser does either, naming the change it read (HostChangeVersion): one asked for, or a
// schedule changed, since is refused (412, Stale).
func (s *Service) ApproveHost(ctx context.Context, account int64, actor Actor, id, version string) error {
	return s.decideHost(ctx, account, actor, id, version, func(tx pgx.Tx, sc *Schedule, asked string, now time.Time) error {
		// Checked again: it may be gone since, and V1 off.
		if err := s.refuseV1(ctx, tx, account, *sc); err != nil {
			return err
		}
		if err := checkHost(ctx, tx, account, asked); err != nil {
			return err
		}
		from := sc.Host
		sc.Host, sc.ApprovedAt, sc.ApprovedBy = asked, &now, actor.Name
		return s.auditHost(ctx, tx, *sc, "workflow_schedule.approve_host", from, asked, now)
	})
}

// KeepHost: see ApproveHost.
func (s *Service) KeepHost(ctx context.Context, account int64, actor Actor, id, version string) error {
	return s.decideHost(ctx, account, actor, id, version, func(tx pgx.Tx, sc *Schedule, asked string, now time.Time) error {
		return s.auditHost(ctx, tx, *sc, "workflow_schedule.keep_host", asked, sc.Host, now)
	})
}

func (s *Service) decideHost(ctx context.Context, account int64, actor Actor, id, version string,
	fn func(tx pgx.Tx, sc *Schedule, asked string, now time.Time) error) error {
	if !actor.Browser {
		return forbidden("only a signed-in browser decides a schedule's change of host")
	}
	if version == "" {
		return ErrUnseen
	}
	return s.change(ctx, account, id, func(tx pgx.Tx, sc *Schedule, _ time.Time) error {
		now := s.now()
		if _, over := isOver(*sc, now); over || sc.PendingHost == nil || version != sc.HostChangeVersion() {
			return &Error{Status: 412, Msg: fmt.Sprintf("schedule %s changed since you read it; review it again", sc.Name), Stale: true}
		}
		asked := sc.PendingHost.Host
		sc.PendingHost, sc.UpdatedBy = nil, actor.label()
		return fn(tx, sc, asked, now)
	})
}

// auditState is what of sc its audit rows show. Its input and source are only ever named.
func auditState(sc Schedule) map[string]any {
	return map[string]any{
		"name": sc.Name, "workflow_id": sc.WorkflowID, "status": sc.Status, "cadence": sc.Cadence(), "host": sc.Host, "repo": sc.Repo,
		"model_group": sc.ModelGroup, "provider": sc.Provider, "model": sc.Model, "thinking": sc.Thinking, "overlap": sc.Overlap, "queue_priority": sc.QueuePriority,
		"catch_up_seconds": sc.CatchUpSeconds, "max_runs": sc.MaxRuns, "expires_at": sc.ExpiresAt, "runs_may_end": sc.RunsMayEnd,
	}
}

// saveEnded saves sc, which the scheduler itself just ended, and audits it.
func saveEnded(ctx context.Context, tx pgx.Tx, sc Schedule, now time.Time) error {
	if err := audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(sc.Account), Actor: audit.Actor{Kind: audit.ActorServer},
		Action: "workflow_schedule.auto_end", ObjectType: "workflow_schedule", ObjectID: sc.ID,
		Summary: map[string]any{"name": sc.Name, "workflow_id": sc.WorkflowID, "reason": sc.EndReason, "before": StatusActive, "after": sc.Status},
	}); err != nil {
		return err
	}
	return save(ctx, tx, sc, now)
}

func proposeInstead(action string) error {
	return forbidden("Only the owner can do this in a browser. Propose schedule_%s with scheduleId and summary at POST /api/workflow-proposals or use the latest intelligence schedule %s <id>.", action, action)
}

// Pause stops a schedule firing until it is resumed.
func (s *Service) Pause(ctx context.Context, account int64, actor Actor, id string) error {
	if !actor.Browser {
		return proposeInstead("pause")
	}
	return s.change(ctx, account, id, func(tx pgx.Tx, sc *Schedule, now time.Time) error {
		return pauseTx(ctx, tx, sc, actor, now, nil)
	})
}

func actionSummary(details map[string]any, name, before, after string) map[string]any {
	if details == nil {
		details = map[string]any{}
	}
	details["name"], details["before"], details["after"] = name, before, after
	return details
}

func pauseTx(ctx context.Context, tx pgx.Tx, sc *Schedule, actor Actor, now time.Time, details map[string]any) error {
	switch sc.Status {
	case StatusEnded:
		return conflict("schedule %s has ended (%s)", sc.Name, sc.EndReason)
	case StatusPaused:
		return nil
	}
	beforeStatus := sc.Status
	sc.Status, sc.NextFireAt, sc.PausedAt, sc.UpdatedBy = StatusPaused, nil, &now, actor.label()
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt:  now,
		AccountID:  audit.AccountID(sc.Account),
		Action:     "workflow_schedule.pause",
		ObjectType: "workflow_schedule",
		ObjectID:   sc.ID,
		Summary:    actionSummary(details, sc.Name, beforeStatus, sc.Status),
	})
}

// asSeen refuses to act on s when it changed since seen, the updated_at of the version the caller read
// (412, Stale), so a click on an old view never does what was not read. A change of model waits on a
// schedule that goes on firing, which moves updated_at: it is refused only when the change was asked for
// since. seen is nil for a caller that names no version, which a browser must for a schedule never approved.
func (s *Schedule) asSeen(actor Actor, seen *time.Time) error {
	if seen == nil {
		if actor.Browser && s.ApprovedAt == nil {
			return ErrUnseen
		}
		return nil
	}
	if !s.UpdatedAt.Equal(*seen) && (s.PendingModel == nil || s.PendingModel.At.After(*seen)) {
		return &Error{Status: 412, Msg: fmt.Sprintf("schedule %s changed since you read it; review it again", s.Name), Stale: true}
	}
	return nil
}

// Resume starts the next slot and can approve a schedule the owner has reviewed.
func (s *Service) Resume(ctx context.Context, account int64, actor Actor, id string, seen *time.Time) error {
	if !actor.Browser {
		return proposeInstead("resume")
	}
	return s.change(ctx, account, id, func(tx pgx.Tx, sc *Schedule, now time.Time) error {
		return s.resumeTx(ctx, tx, sc, actor, now, seen, nil)
	})
}

func (s *Service) resumeTx(ctx context.Context, tx pgx.Tx, sc *Schedule, actor Actor, now time.Time, seen *time.Time, details map[string]any) error {
	if err := sc.asSeen(actor, seen); err != nil {
		return err
	}
	if sc.Status == StatusActive {
		return nil
	}
	if err := s.refuseV1(ctx, tx, sc.Account, *sc); err != nil {
		return err
	}
	beforeStatus := sc.Status
	grantedApproval := sc.ApprovedAt == nil
	if grantedApproval {
		sc.ApprovedAt, sc.ApprovedBy = &now, actor.Name
	}
	activate(sc, now)
	sc.UpdatedBy = actor.label()
	if sc.Status == StatusEnded {
		return conflict("schedule %s cannot resume: %s; change its bounds first", sc.Name, sc.EndReason)
	}
	summary := actionSummary(details, sc.Name, beforeStatus, sc.Status)
	summary["granted_approval"] = grantedApproval
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt:  now,
		AccountID:  audit.AccountID(sc.Account),
		Action:     "workflow_schedule.resume",
		ObjectType: "workflow_schedule",
		ObjectID:   sc.ID,
		Summary:    summary,
	})
}

// Approve lets a schedule a host key made or changed fire. Only a browser approves (or the
// owner's click in a presigned MCP Apps panel, which the web layer passes as the browser).
func (s *Service) Approve(ctx context.Context, account int64, actor Actor, id string) error {
	return s.approve(ctx, account, actor, id, nil)
}

// ApproveSeen approves the schedule only as the approver saw it: seen is the updated_at of the
// version they read, and one changed since is refused (asSeen).
func (s *Service) ApproveSeen(ctx context.Context, account int64, actor Actor, id string, seen time.Time) error {
	return s.approve(ctx, account, actor, id, &seen)
}

// Shown is a schedule as its reader saw it, for a decision on exactly that.
type Shown struct {
	UpdatedAt time.Time
	Revision  int
	Status    string
	Pending   *ModelChange // the change of model that waited, if one did
}

// is says whether s is still what was shown: the same revision, status and waiting model, last written then.
// Only a schedule whose new model waits may have been written since, by a firing, which changes none of these.
func (s Schedule) is(shown Shown) bool {
	if s.Revision != shown.Revision || s.Status != shown.Status || (s.PendingModel == nil) != (shown.Pending == nil) {
		return false
	}
	if s.PendingModel == nil {
		return s.UpdatedAt.Equal(shown.UpdatedAt)
	}
	now, then := *s.PendingModel, *shown.Pending
	return now.Model == then.Model && now.By == then.By && now.At.Equal(then.At) &&
		!shown.UpdatedAt.Before(then.At) && !shown.UpdatedAt.After(s.UpdatedAt)
}

// ApproveShown approves the schedule, or its waiting change of model, exactly as it was shown: refused (412,
// Stale) when it changed since, (409) when it does not wait.
func (s *Service) ApproveShown(ctx context.Context, account int64, actor Actor, id string, shown Shown) error {
	return s.approveChecked(ctx, account, actor, id, func(sc Schedule) error {
		if !sc.NeedsScheduleOrModelApproval() {
			return conflict("schedule %s does not wait for approval any more", sc.Name)
		}
		if sc.Expired(s.now()) || !sc.is(shown) {
			return changedSince(sc)
		}
		return nil
	})
}

// KeepModelShown is KeepModel for exactly the waiting change of model that was shown: refused (409) when none
// waits any more, (412, Stale) when it or the schedule changed since.
func (s *Service) KeepModelShown(ctx context.Context, account int64, actor Actor, id string, shown Shown) error {
	return s.keepModel(ctx, account, actor, id, func(sc Schedule) error {
		if sc.PendingModel == nil {
			return conflict("schedule %s has no new model waiting any more", sc.Name)
		}
		if sc.Expired(s.now()) || !sc.is(shown) {
			return changedSince(sc)
		}
		return nil
	})
}

// neverApproved is true of a schedule (s) whose whole history is on record, with no approval in it: a host's
// change sends an approved one back for approval as if it were new. SCHEDULE_SQL
// (internal/web/ts/mcp_app.ts) reads the same.
const neverApproved = `s.status IN ('pending_approval','paused') AND s.approved_at IS NULL AND s.pending_model IS NULL AND s.fired_count = 0
	AND NOT EXISTS (SELECT 1 FROM workflow_schedule_firings f WHERE f.schedule_id = s.id)
	AND EXISTS (SELECT 1 FROM audit e WHERE e.account_id = s.account_id AND e.object_kind = 'workflow_schedule' AND e.object_id = s.id::text
		AND e.action = 'workflow_schedule.create' AND e.actor_kind <> 'browser')
	AND NOT EXISTS (SELECT 1 FROM audit e WHERE e.account_id = s.account_id AND e.object_kind = 'workflow_schedule' AND e.object_id = s.id::text
		AND e.result = 'done' AND e.action IN ('workflow_schedule.approve', 'workflow_schedule.approve_model', 'workflow_schedule.resume'))`

// DeleteNeverApproved deletes the schedule exactly as it was shown, only while it waits for its first
// approval: one that changed since (412, Stale), or that was ever approved (409), stays.
func (s *Service) DeleteNeverApproved(ctx context.Context, account int64, actor Actor, id string, shown Shown) error {
	if !actor.Browser {
		return forbidden("only a signed-in browser turns down a schedule")
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sc, err := locked(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if !sc.UpdatedAt.Equal(shown.UpdatedAt) || !sc.is(shown) {
			return changedSince(sc)
		}
		var never bool
		if err := tx.QueryRow(ctx, `SELECT `+neverApproved+` FROM workflow_schedules s WHERE s.id = $1`, sc.ID).Scan(&never); err != nil {
			return err
		}
		if !never {
			return conflict("schedule %s is not one that waits for its first approval; open it in Intelligence", sc.Name)
		}
		return s.deleteTx(ctx, tx, account, id, nil)
	})
}

// NeverApproved reports whether the first approval can still be declined.
func (s *Service) NeverApproved(ctx context.Context, account int64, id string) (bool, error) {
	var ok bool
	err := s.DB.QueryRow(ctx, "SELECT "+neverApproved+" FROM workflow_schedules s WHERE s.account_id=$1 AND s.id=$2", account, id).Scan(&ok)
	return ok, err
}

func changedSince(sc Schedule) error {
	return &Error{Status: 412, Msg: fmt.Sprintf("schedule %s changed since you read it; review it again", sc.Name), Stale: true}
}

func (s *Service) approve(ctx context.Context, account int64, actor Actor, id string, seen *time.Time) error {
	return s.approveChecked(ctx, account, actor, id, func(sc Schedule) error {
		if seen == nil {
			return nil
		}
		return sc.asSeen(actor, seen)
	})
}

func (s *Service) approveChecked(ctx context.Context, account int64, actor Actor, id string, check func(Schedule) error) error {
	if !actor.Browser {
		return forbidden("only a signed-in browser approves a schedule")
	}
	return s.change(ctx, account, id, func(tx pgx.Tx, sc *Schedule, now time.Time) error {
		if err := check(*sc); err != nil {
			return err
		}
		if err := s.refuseV1(ctx, tx, account, *sc); err != nil {
			return err
		}
		beforeStatus := sc.Status
		if sc.PendingModel != nil {
			// Checked again: its group may be gone since.
			from := sc.Uses()
			sc.use(sc.PendingModel.Model)
			sc.PendingModel, sc.UpdatedBy = nil, actor.label()
			if sc.ModelGroup != "" {
				if _, err := workflow.CheckModelGroup(ctx, tx, account, "schedule", sc.ModelGroup); err != nil {
					return conflict("%v", err)
				}
			}
			sc.ApprovedAt, sc.ApprovedBy = &now, actor.Name
			return s.auditModel(ctx, tx, *sc, "workflow_schedule.approve_model", from, sc.Uses(), now)
		}
		if sc.Status != StatusPendingApproval {
			// A paused one (a host made it paused, or paused it while it waited) stays paused.
			if sc.ApprovedAt == nil {
				sc.ApprovedAt, sc.ApprovedBy, sc.UpdatedBy = &now, actor.Name, actor.label()
				return audit.RecordTx(ctx, tx, audit.Entry{
					CreatedAt:  now,
					AccountID:  audit.AccountID(account),
					Action:     "workflow_schedule.approve",
					ObjectType: "workflow_schedule",
					ObjectID:   sc.ID,
					Summary:    map[string]any{"name": sc.Name, "before": beforeStatus, "after": sc.Status},
				})
			}
			return nil
		}
		sc.ApprovedAt, sc.ApprovedBy, sc.UpdatedBy = &now, actor.Name, actor.label()
		activate(sc, now)
		if sc.Status == StatusEnded {
			return conflict("schedule %s has no slots left: %s", sc.Name, sc.EndReason)
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "workflow_schedule.approve",
			ObjectType: "workflow_schedule",
			ObjectID:   sc.ID,
			Summary:    map[string]any{"name": sc.Name, "before": beforeStatus, "after": sc.Status},
		})
	})
}

// Delete removes a schedule and its firings; its runs stay.
func (s *Service) Delete(ctx context.Context, account int64, actor Actor, id string) error {
	if !actor.Browser {
		return proposeInstead("delete")
	}
	if !validID(id) {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error { return s.deleteTx(ctx, tx, account, id, nil) })
}

func (s *Service) deleteTx(ctx context.Context, tx pgx.Tx, account int64, id string, details map[string]any) error {
	now := s.now()
	var name, workflowID string
	var waiting bool
	var firings int64 // they go with it
	err := tx.QueryRow(ctx, `DELETE FROM workflow_schedules s WHERE id = $1 AND account_id = $2
			RETURNING name, workflow_id::text, (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id), `+neverApproved, id, account).
		Scan(&name, &workflowID, &firings, &waiting)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if details == nil {
		details = map[string]any{}
	}
	details["name"], details["workflow_id"] = name, workflowID
	details["waiting"] = waiting
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(account), Action: "workflow_schedule.delete",
		ObjectType:    "workflow_schedule",
		ObjectID:      id,
		Summary:       details,
		DeletedCounts: map[string]int64{"workflow_schedules": 1, "workflow_schedule_firings": firings},
	})
}

// RunNow starts a run of the schedule now, outside its cadence (a manual firing that moves no
// slot and counts toward no maxRuns). Overlap skip refuses (409) while a run of it is unfinished.
func (s *Service) RunNow(ctx context.Context, account int64, actor Actor, id string, seen *time.Time) (run string, err error) {
	if !actor.Browser {
		return "", proposeInstead("run")
	}
	err = s.Engine.CheckingRepository(ctx, func(ctx context.Context) (err error) {
		run, err = s.runNow(ctx, account, actor, id, seen)
		return err
	})
	return run, err
}

func (s *Service) runNow(ctx context.Context, account int64, actor Actor, id string, seen *time.Time) (string, error) {
	now := s.now()
	var run string
	var refused error
	txCtx, flush := s.Engine.CollectPushes(ctx)
	err := pgx.BeginFunc(txCtx, s.DB, func(tx pgx.Tx) error {
		sc, err := locked(txCtx, tx, account, id)
		if err != nil {
			return err
		}
		run, refused, err = s.runNowTx(txCtx, tx, sc, actor, seen, now)
		return err
	})
	if err != nil {
		return "", err
	}
	flush()
	s.Engine.AfterScheduledStarts(ctx)
	if refused != nil {
		return "", bad("%v", refused)
	}
	return run, nil
}

func (s *Service) runNowTx(ctx context.Context, tx pgx.Tx, sc Schedule, actor Actor, seen *time.Time, now time.Time) (string, error, error) {
	if err := sc.asSeen(actor, seen); err != nil {
		return "", nil, err
	}
	live, err := liveRuns(ctx, tx, sc.ID)
	if err != nil {
		return "", nil, err
	}
	var deps []string
	if len(live) > 0 {
		switch sc.Overlap {
		case OverlapSkip:
			return "", nil, &Error{Status: 409, Code: "overlap_skip", Msg: fmt.Sprintf("run %s of schedule %s is still %s (overlap skip): wait for it, or set overlap to queue or allow", live[0].id, sc.Name, live[0].status)}
		case OverlapQueue:
			deps = []string{live[0].id}
		}
	}
	return s.start(ctx, tx, sc, now, now, "manual", actor.label(), deps, "Run now by "+actor.label())
}

type liveRun struct{ id, status string }

func liveRuns(ctx context.Context, tx pgx.Tx, schedule string) ([]liveRun, error) {
	rows, err := tx.Query(ctx, `SELECT id::text, status FROM workflow_runs WHERE schedule_id = $1
		AND status NOT IN ('succeeded', 'failed', 'canceled') ORDER BY created_at DESC, id`, schedule)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (liveRun, error) {
		var l liveRun
		return l, r.Scan(&l.id, &l.status)
	})
}

// runInput is what a scheduled run is told: the schedule's input, then where it came from and how
// the schedule is ended. A V1 run has its host's key and deletes it. A V2 run has only EndFromRun,
// if the owner allows it and a slot (not run now) started the run; the schedule's own input may
// still say delete, from before, so a V2 run is told what that means there.
func runInput(sc Schedule, slot time.Time, kind string, v2 bool) string {
	zone := time.UTC
	if sc.Timezone != "" {
		if loc, err := time.LoadLocation(sc.Timezone); err == nil {
			zone = loc
		}
	}
	text := strings.TrimRight(sc.Input, "\n") + fmt.Sprintf("\n\n---\nScheduled run of “%s” (Intelligence schedule %s), slot %s. ",
		sc.Name, sc.ID, slot.In(zone).Format(time.RFC3339))
	switch {
	case !v2:
		return text + "To request deletion, run intelligence schedule delete " + sc.ID + ". The schedule continues until the owner approves. Include the proposal link in your result and do not claim the schedule ended."
	case kind != "scheduled":
		return text + "It was started by hand (run now), so it cannot end, pause or delete the schedule. " +
			"If anything above says to, do not try: say in your result that the schedule's owner can, at /schedules/" + sc.ID
	case !sc.RunsMayEnd:
		return text + "It runs unattended on a schedule. The schedule's owner has not allowed its runs to end it. " +
			"If anything above says to end, pause or delete it, do not try: say in your result that it should end, " +
			"and that the owner can end it, or allow its runs to, at /schedules/" + sc.ID
	}
	return text + "It runs unattended on a schedule; to end the schedule, run: intelligence schedule end " + sc.ID + " --why '<reason>'. " +
		"That stops its later slots and keeps this run, the schedule and its history. This run cannot delete or pause a schedule: " +
		"if anything above says to delete or pause this one when the work is done, run that end command instead. " +
		"The schedule has ended only when the command says so; if it is refused or not known, say in your result that the schedule still runs."
}

// start starts sc's run in a savepoint of tx and records its firing. A refusal by the engine is
// recorded as the firing's outcome and returned as refused (err nil); any other error aborts.
func (s *Service) start(ctx context.Context, tx pgx.Tx, sc Schedule, slot, now time.Time, kind, actor string, deps []string, note string) (run string, refused error, err error) {
	spCtx, commitPushes := s.Engine.CollectPushes(ctx)
	err = pgx.BeginFunc(spCtx, tx, func(sp pgx.Tx) error {
		var startErr error
		run, startErr = s.Engine.StartScheduledRunTx(spCtx, sp, sc.Account, workflow.ScheduledRun{
			ScheduleID: sc.ID, QueuePriority: sc.QueuePriority, WorkflowID: sc.WorkflowID, Title: sc.Name, Host: sc.Host, Repo: sc.Repo,
			Automatic: kind == "scheduled",
			Input:     func(v2 bool) string { return runInput(sc, slot, kind, v2) },
			Override:  workflow.OrchestratorOverride{Group: sc.ModelGroup, Provider: sc.Provider, Model: sc.Model, Thinking: sc.Thinking},
			DependsOn: deps, RequestedAt: slot,
		})
		return startErr
	})
	outcome, reason := "started", note
	var runID *string
	if err != nil {
		var refusal *workflow.Refusal
		if !errors.As(err, &refusal) && !errors.Is(err, workflow.ErrNotFound) {
			return "", nil, err
		}
		refused = err
		outcome, reason, run = "refused", refusalText(refused), ""
	} else {
		commitPushes()
		runID = &run
	}
	_, err = tx.Exec(ctx, `INSERT INTO workflow_schedule_firings (schedule_id, account_id, slot, kind, outcome, run_id, reason, actor, created_at, schedule_revision)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, sc.ID, sc.Account, slot, kind, outcome, runID, reason, actor, now, sc.Revision)
	return run, refused, err
}

func refusalText(err error) string {
	if errors.Is(err, workflow.ErrNotFound) {
		return "its workflow is gone (deleted)"
	}
	return err.Error()
}

// Tick fires every due slot of every account's active schedules, each in its own transaction.
func (s *Service) Tick(ctx context.Context) error {
	now := s.now()
	rows, err := s.DB.Query(ctx, `SELECT id::text FROM workflow_schedules WHERE status = 'active' AND next_fire_at <= $1
		ORDER BY next_fire_at LIMIT $2`, now, tickBatch)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if err := s.Engine.CheckingRepository(ctx, func(ctx context.Context) error { return s.fire(ctx, id, now) }); err != nil {
			errs = append(errs, fmt.Errorf("schedule %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// fire handles schedule id's due slot at now, if another instance has not.
func (s *Service) fire(ctx context.Context, id string, now time.Time) error {
	started := false
	txCtx, flush := s.Engine.CollectPushes(ctx)
	err := pgx.BeginFunc(txCtx, s.DB, func(tx pgx.Tx) error {
		sc, err := scanSchedule(tx.QueryRow(txCtx, "SELECT "+scheduleColumns+` FROM workflow_schedules
			WHERE id = $1 AND status = 'active' AND next_fire_at <= $2 FOR NO KEY UPDATE SKIP LOCKED`, id, now))
		if errors.Is(err, ErrNotFound) {
			return nil // another instance has it, or it changed
		}
		if err != nil {
			return err
		}
		c, err := cadenceOf(sc)
		if err != nil {
			end(&sc, now, err.Error())
			return saveEnded(txCtx, tx, sc, now)
		}
		first := sc.NextFireAt.UTC()
		if sc.ExpiresAt != nil && first.After(*sc.ExpiresAt) {
			end(&sc, now, "expired at "+sc.ExpiresAt.UTC().Format(time.RFC3339))
			return saveEnded(txCtx, tx, sc, now)
		}
		// Coalesce the slots that came due since: the newest one is the one that fires.
		slot, count := first, 1
		for count < maxSlotWalk {
			n, ok := c.next(slot)
			if !ok || n.After(now) || (sc.ExpiresAt != nil && n.After(*sc.ExpiresAt)) {
				break
			}
			slot, count = n, count+1
		}
		var done bool
		if err := tx.QueryRow(txCtx, "SELECT EXISTS (SELECT 1 FROM workflow_schedule_firings WHERE schedule_id = $1 AND slot = $2 AND kind = 'scheduled')", sc.ID, slot).Scan(&done); err != nil {
			return err
		}
		catchUp := time.Duration(sc.CatchUpSeconds) * time.Second
		switch {
		case done:
			// Already handled (a slot reached again after a change): only move on.
		case now.Sub(slot) > catchUp:
			reason := fmt.Sprintf("%s late, more than its catch-up of %s: not run", humanDuration(now.Sub(slot)), humanDuration(catchUp))
			if count > 1 {
				reason = fmt.Sprintf("%d slots from %s to %s were missed; the newest was %s", count, first.Format(time.RFC3339), slot.Format(time.RFC3339), reason)
			}
			if _, err := tx.Exec(txCtx, `INSERT INTO workflow_schedule_firings (schedule_id, account_id, slot, kind, outcome, reason, actor, created_at)
				VALUES ($1, $2, $3, 'scheduled', 'missed', $4, 'scheduler', $5)`, sc.ID, sc.Account, slot, reason, now); err != nil {
				return err
			}
		default:
			note := ""
			if count > 1 {
				note = fmt.Sprintf("%d earlier slots since %s came due while the server was not firing; they ran as this one", count-1, first.Format(time.RFC3339))
			}
			live, err := liveRuns(txCtx, tx, sc.ID)
			if err != nil {
				return err
			}
			var deps []string
			if len(live) > 0 {
				switch sc.Overlap {
				case OverlapSkip:
					if _, err := tx.Exec(txCtx, `INSERT INTO workflow_schedule_firings (schedule_id, account_id, slot, kind, outcome, run_id, reason, actor, created_at)
						VALUES ($1, $2, $3, 'scheduled', 'skipped', NULL, $4, 'scheduler', $5)`, sc.ID, sc.Account, slot,
						fmt.Sprintf("run %s is still %s (overlap skip)", live[0].id, live[0].status), now); err != nil {
						return err
					}
					return s.advance(txCtx, tx, &sc, c, slot, now)
				case OverlapQueue:
					deps = []string{live[0].id}
					note = strings.TrimSpace(note + fmt.Sprintf(" Waits for run %s to finish (overlap queue).", live[0].id))
				}
			}
			run, refused, err := s.start(txCtx, tx, sc, slot, now, "scheduled", "scheduler", deps, note)
			if err != nil {
				return err
			}
			if refused != nil && errors.Is(refused, workflow.ErrNotFound) {
				end(&sc, now, "its workflow was deleted")
				return saveEnded(txCtx, tx, sc, now)
			}
			if run != "" {
				started = true
				sc.FiredCount++
				sc.LastFiredAt = &now
			}
		}
		return s.advance(txCtx, tx, &sc, c, slot, now)
	})
	if err != nil {
		return err
	}
	flush()
	if started {
		s.Engine.AfterScheduledStarts(ctx)
		if s.Started != nil {
			s.Started(ctx)
		}
	}
	return nil
}

// advance moves sc past slot to its next slot, or ends it, and saves it.
func (s *Service) advance(ctx context.Context, tx pgx.Tx, sc *Schedule, c cadence, slot, now time.Time) error {
	next, ok := c.next(slot)
	switch {
	case sc.MaxRuns != nil && sc.FiredCount >= *sc.MaxRuns:
		end(sc, now, fmt.Sprintf("ran its %d runs (maxRuns)", *sc.MaxRuns))
	case !ok && c.at != nil:
		end(sc, now, "one-shot slot reached")
	case !ok:
		end(sc, now, "no slots left")
	case sc.ExpiresAt != nil && next.After(*sc.ExpiresAt):
		end(sc, now, "expired at "+sc.ExpiresAt.UTC().Format(time.RFC3339))
	default:
		sc.NextFireAt = &next
	}
	if sc.Status == StatusEnded {
		return saveEnded(ctx, tx, *sc, now)
	}
	return save(ctx, tx, *sc, now)
}

// CatchUpText is the catch-up window as a duration the form and the API take back: "1h", "90m",
// "1h30m", "168h".
func (s Schedule) CatchUpText() string {
	d := time.Duration(s.CatchUpSeconds) * time.Second
	switch {
	case d == 0:
		return "0s"
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	case d < time.Hour && d%time.Minute == 0:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d%time.Minute == 0:
		return fmt.Sprintf("%dh%dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
	}
	return fmt.Sprintf("%ds", s.CatchUpSeconds)
}

func humanDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return d.Round(time.Second).String()
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 48*time.Hour:
		h, m := int(d/time.Hour), int(d%time.Hour/time.Minute)
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, m)
	}
	return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
}

// Run fires due slots every interval (Interval when zero) until ctx ends.
func (s *Service) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = Interval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	var last string
	for {
		if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			if msg := err.Error(); msg != last {
				log.Printf("workflow schedules: %v", err)
				last = msg
			}
		} else {
			last = ""
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
