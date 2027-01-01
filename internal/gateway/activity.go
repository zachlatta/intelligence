package gateway

import (
	"context"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RunActivityEvery is how often the gateway writes its runs' activity: to the stall watchdog a request
// is open until two minutes after it was last seen so (run_liveness_at).
const RunActivityEvery = 30 * time.Second

// activityTries is how many flushes in a row may find a run's container taken by another transaction, or no
// container, before what they had to say of the run is let go.
const activityTries = 4

// RunActivity is a liveness signal for the V2 stall watchdog (README, Run container liveness):
// each run's requests in flight through this gateway process (provider streams, WebSocket
// sessions, secret-route calls) and when the run last started or finished one or moved bytes
// through a CONNECT tunnel (an intercepted one counts by its requests). Flush writes it to the
// container the run has (containers.gateway_open_at and gateway_called_at). A nil *RunActivity
// tracks nothing; requests with no run (a session's or a V1 host's token) and calls refused over the
// run's token cap are not tracked.
type RunActivity struct {
	Now func() time.Time // nil: time.Now

	mu   sync.Mutex
	runs map[string]*runActivity
}

type runActivity struct {
	account  int64
	inFlight int
	last     time.Time
	dirty    bool
	missed   int // flushes in a row that could not write it
}

// activityRow is one run's activity as a flush writes it.
type activityRow struct {
	RunID    string
	Account  int64
	InFlight int
	Last     time.Time
	Missed   int
}

func (a *RunActivity) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// note changes run's in-flight count by delta and marks it active now.
func (a *RunActivity) note(account int64, run string, delta int) {
	if a == nil || run == "" {
		return
	}
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runs == nil {
		a.runs = map[string]*runActivity{}
	}
	e := a.runs[run]
	if e == nil {
		e = &runActivity{account: account}
		a.runs[run] = e
	}
	e.inFlight = max(0, e.inFlight+delta)
	if now.After(e.last) {
		e.last = now
	}
	e.dirty = true
}

// Begin counts a request of run in flight until the returned func is called.
func (a *RunActivity) Begin(account int64, run string) (end func()) {
	if a == nil || run == "" {
		return func() {}
	}
	a.note(account, run, 1)
	var once sync.Once
	return func() { once.Do(func() { a.note(account, run, -1) }) }
}

// Touch marks run active now (bytes through one of its tunnels).
func (a *RunActivity) Touch(account int64, run string) { a.note(account, run, 0) }

// Len is how many runs the tracker holds.
func (a *RunActivity) Len() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.runs)
}

// peek is every run the tracker holds, as a flush would write it.
func (a *RunActivity) peek() []activityRow {
	a.mu.Lock()
	defer a.mu.Unlock()
	rows := make([]activityRow, 0, len(a.runs))
	for id, e := range a.runs {
		rows = append(rows, activityRow{RunID: id, Account: e.account, InFlight: e.inFlight, Last: e.last})
	}
	return rows
}

// take returns the runs a flush must write (changed since the last, or with requests open) and
// forgets the runs with nothing open.
func (a *RunActivity) take() []activityRow {
	a.mu.Lock()
	defer a.mu.Unlock()
	var rows []activityRow
	for id, e := range a.runs {
		if e.dirty || e.inFlight > 0 {
			rows = append(rows, activityRow{RunID: id, Account: e.account, InFlight: e.inFlight, Last: e.last, Missed: e.missed})
		}
		e.dirty, e.missed = false, 0
		if e.inFlight == 0 {
			delete(a.runs, id)
		}
	}
	return rows
}

// restore puts back rows a flush did not write, so the next one writes them.
func (a *RunActivity) restore(rows []activityRow) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runs == nil {
		a.runs = map[string]*runActivity{}
	}
	for _, r := range rows {
		e := a.runs[r.RunID]
		if e == nil {
			e = &runActivity{account: r.Account}
			a.runs[r.RunID] = e
		}
		if r.Last.After(e.last) {
			e.last = r.Last
		}
		e.dirty, e.missed = true, r.Missed
	}
}

// Flush writes the runs that changed or have requests open, stamped now, to the containers they have. A run
// whose container another transaction holds is left for the next flush: this one waits for nobody, nor do two
// gateways for each other.
func (a *RunActivity) Flush(ctx context.Context, db *pgxpool.Pool) error {
	if a == nil {
		return nil
	}
	rows := a.take()
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, len(rows))
	inFlight := make([]int32, len(rows))
	last := make([]time.Time, len(rows))
	for i, r := range rows {
		ids[i], inFlight[i], last[i] = r.RunID, int32(min(r.InFlight, 1<<30)), r.Last
	}
	wrote, err := db.Query(ctx, `WITH x AS (SELECT * FROM unnest($1::uuid[], $2::integer[], $3::timestamptz[]) AS x(run_id, in_flight, last)),
		mine AS (SELECT c.id, x.in_flight, x.last FROM containers c JOIN x ON x.run_id = c.run_id WHERE c.current
			ORDER BY c.id FOR NO KEY UPDATE OF c SKIP LOCKED)
		UPDATE containers c SET gateway_open_at = CASE WHEN m.in_flight > 0 THEN greatest(c.gateway_open_at, $4) ELSE c.gateway_open_at END,
			gateway_called_at = greatest(c.gateway_called_at, m.last)
		FROM mine m WHERE c.id = m.id RETURNING c.run_id::text`, ids, inFlight, last, a.now())
	var written []string
	if err == nil {
		written, err = pgx.CollectRows(wrote, pgx.RowTo[string])
	}
	if err != nil {
		a.restore(rows)
		return err
	}
	rows = slices.DeleteFunc(rows, func(r activityRow) bool { return slices.Contains(written, r.RunID) || r.Missed+1 >= activityTries })
	for i := range rows {
		rows[i].Missed++
	}
	a.restore(rows)
	return nil
}

// Run flushes every RunActivityEvery until ctx ends, then once more, logging failures.
func (a *RunActivity) Run(ctx context.Context, db *pgxpool.Pool, logf func(string, ...any)) {
	if logf == nil {
		logf = log.Printf
	}
	t := time.NewTicker(RunActivityEvery)
	defer t.Stop()
	for {
		done := false
		select {
		case <-ctx.Done():
			done = true
		case <-t.C:
		}
		bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if err := a.Flush(bounded, db); err != nil {
			logf("gateway run activity: %v", err)
		}
		cancel()
		if done {
			return
		}
	}
}
