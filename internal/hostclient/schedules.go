package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// Schedules of the host's own daemon. Recurring work runs as workflow schedules, so the server keeps
// only what shows that none of these runs, and can have one paused or deleted. The daemon pushes
// nothing when a schedule changes, so the host lists them on every status read (and after each
// schedule command) and sends them up the stream when they changed.

// ScheduleReport is the daemon's schedules at one moment. With Error, the daemon could not list
// them (one too old to have schedules) and Schedules is nil: the server keeps what it had.
type ScheduleReport struct {
	CollectedAt time.Time  `json:"collectedAt"`
	Error       string     `json:"error,omitempty"`
	Schedules   []Schedule `json:"schedules"`
}

// Schedule is one of the daemon's schedules. An older host sends more of each, which nothing reads.
type Schedule struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`             // active, paused, completed
	Provider  string    `json:"provider,omitempty"` // "" for one that runs in an existing agent
	NextRunAt time.Time `json:"nextRunAt,omitzero"`
}

// errNoDaemon: the host has no connection to its daemon, so it has nothing to say about schedules.
var errNoDaemon = errors.New("not connected to the Paseo daemon")

// ScheduleSync sends the daemon's schedules to the server when they change.
type ScheduleSync struct {
	List func(ctx context.Context) ([]paseo.Schedule, error)
	Send func(ctx context.Context, r ScheduleReport) error

	mu   sync.Mutex
	sent string // the report the server has, as JSON without its time; "" before the first
}

// Reset forgets what the server has (a new stream), so the next Sync sends the schedules again.
func (s *ScheduleSync) Reset() {
	s.mu.Lock()
	s.sent = ""
	s.mu.Unlock()
}

// Sync lists the schedules and sends them if they changed since the server last stored them.
func (s *ScheduleSync) Sync(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.List(ctx)
	if errors.Is(err, errNoDaemon) {
		return nil
	}
	rep := ScheduleReport{Schedules: []Schedule{}}
	if err != nil {
		rep = ScheduleReport{Error: err.Error()}
	}
	for _, p := range list {
		rep.Schedules = append(rep.Schedules, Schedule{ID: p.ID, Name: p.Name, Status: p.Status, Provider: p.Target.Config.Provider, NextRunAt: p.NextRunAt})
	}
	slices.SortFunc(rep.Schedules, func(a, b Schedule) int { return strings.Compare(a.ID, b.ID) })
	b, err := json.Marshal(rep)
	if err != nil || string(b) == s.sent {
		return err
	}
	rep.CollectedAt = time.Now()
	if err := s.Send(ctx, rep); err != nil {
		return err
	}
	s.sent = string(b)
	return nil
}

func (w *Watcher) Schedules(ctx context.Context) ([]paseo.Schedule, error) {
	c := w.current()
	if c == nil {
		return nil, errNoDaemon
	}
	return c.Schedules(ctx)
}

func (w *Watcher) current() *paseo.Client {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.client
}

// The schedule command kinds. Each only stops one: pause_schedule is also what turning a provider off
// sends, and nothing starts or changes one.
const (
	PauseScheduleKind  = "pause_schedule"
	DeleteScheduleKind = "delete_schedule"
)

// ScheduleArgs name the schedule to pause or delete.
type ScheduleArgs struct {
	ScheduleID string `json:"scheduleId"`
}

func executeSchedule(ctx context.Context, c *paseo.Client, kind string, a ScheduleArgs) error {
	if kind == PauseScheduleKind {
		return c.PauseSchedule(ctx, a.ScheduleID)
	}
	err := c.DeleteSchedule(ctx, a.ScheduleID)
	if paseo.IsScheduleNotFound(err) {
		return nil // already gone: a repeat of a delete that ran
	}
	return err
}
