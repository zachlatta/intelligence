// Package timing records how long the server takes to answer each HTTP request (http_requests),
// and how long each page takes to load (page_loads) and each bot's chat to open
// (bot_chat_openings) in the browser, and prunes them after Retention.
//
// Requests are recorded without slowing them: Request queues a row without blocking, dropping it
// (and counting it, Dropped) when the queue is full, and Run writes the queue in batches.
package timing

import (
	"context"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
)

// Retention is how long timing rows are kept.
const Retention = 30 * 24 * time.Hour

// PruneEvery is how often Run prunes rows older than Retention (and once when it starts).
const PruneEvery = 24 * time.Hour

// FlushEvery is how often the server writes queued requests.
const FlushEvery = time.Second

// QueueSize is how many requests the server queues between flushes before dropping them.
const QueueSize = 10000

// Request is one answered HTTP request. Route is the mux pattern that served it, not the path.
type Request struct {
	At        time.Time
	AccountID int64 // 0: no one signed in
	Method    string
	Route     string
	Status    int
	Duration  time.Duration
	// ResponseID is the id a page's response carried, which its browser reports back
	// (PageLoad.ResponseID); "" for anything but a page.
	ResponseID string
}

// PageLoad is one page's navigation timing, as its browser reported it.
type PageLoad struct {
	At                 time.Time
	AccountID          int64
	Client             string
	Route              string
	NavigationType     string
	TTFBMS             float64
	DOMContentLoadedMS float64
	LoadMS             float64
	DurationMS         float64
	WorkerStartMS      *float64
	ConnectMS          *float64
	ServerWaitMS       *float64

	// What the wait was for, where known ("" and nil are stored as NULL).
	ResponseID  string // Request.ResponseID of the response the page came from
	Protocol    string // of the browser's connection: h2, http/1.1
	Device      string // audit.ParseDevice's name, never the raw user agent
	StreamBytes *int64 // written to the browser's live streams during the wait
	Probes      []Probe
	HostPings   map[string]*float64 // round trip per host in ms; nil: no answer yet
}

// Probe is a request the page before sent while this one loaded. SentMS and BackMS are from this
// page's start on the browser's clock; ServerAtMS is Unix milliseconds on the server's. Those that
// never came are nil.
type Probe struct {
	SentMS     float64  `json:"sentMs"`
	ServerAtMS *float64 `json:"serverAtMs"`
	BackMS     *float64 `json:"backMs"`
}

// Recorder queues requests and writes them to http_requests.
type Recorder struct {
	db      *pgxpool.Pool
	queue   chan Request
	dropped atomic.Int64
}

// New is a recorder writing to db that queues up to size requests between flushes.
func New(db *pgxpool.Pool, size int) *Recorder {
	return &Recorder{db: db, queue: make(chan Request, size)}
}

// Request queues req for the next flush, or drops it when the queue is full. It never blocks.
func (r *Recorder) Request(req Request) {
	select {
	case r.queue <- req:
	default:
		r.dropped.Add(1)
	}
}

// Dropped is how many requests were dropped because the queue was full.
func (r *Recorder) Dropped() int64 { return r.dropped.Load() }

// Flush writes what is queued, at most one queue's worth, in one COPY.
func (r *Recorder) Flush(ctx context.Context) error {
	var rows [][]any
	for len(rows) < cap(r.queue) { // at most one queue's worth, so a busy server still returns
		select {
		case req := <-r.queue:
			var acct any
			if req.AccountID != 0 {
				acct = req.AccountID
			}
			rows = append(rows, []any{req.At, acct, req.Method, req.Route, req.Status, ms(req.Duration), orNull(req.ResponseID)})
			continue
		default:
		}
		break
	}
	if len(rows) == 0 {
		return nil
	}
	_, err := r.db.CopyFrom(ctx, pgx.Identifier{"http_requests"},
		[]string{"at", "account_id", "method", "route", "status", "duration_ms", "response_id"}, pgx.CopyFromRows(rows))
	if err != nil {
		return fmt.Errorf("record %d requests: %w", len(rows), err)
	}
	return nil
}

// Run flushes every flushEvery and prunes rows older than Retention when it starts and every
// PruneEvery, until ctx ends; then it writes what is still queued and returns.
func (r *Recorder) Run(ctx context.Context, flushEvery time.Duration) {
	if _, err := Prune(ctx, r.db, time.Now()); err != nil && ctx.Err() == nil {
		log.Printf("timing: %v", err)
	}
	flush := time.NewTicker(flushEvery)
	defer flush.Stop()
	prune := time.NewTicker(PruneEvery)
	defer prune.Stop()
	var reported int64
	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := r.Flush(final); err != nil {
				log.Printf("timing: %v", err)
			}
			return
		case <-flush.C:
			if err := r.Flush(ctx); err != nil && ctx.Err() == nil {
				log.Printf("timing: %v", err)
			}
			if d := r.Dropped(); d != reported {
				log.Printf("timing: %d requests dropped so far (queue full)", d)
				reported = d
			}
		case <-prune.C:
			if _, err := Prune(ctx, r.db, time.Now()); err != nil && ctx.Err() == nil {
				log.Printf("timing: %v", err)
			}
		}
	}
}

// RecordPageLoad writes p synchronously: page loads are few, and the beacon hears if it failed.
func RecordPageLoad(ctx context.Context, db *pgxpool.Pool, p PageLoad) error {
	var probes, pings any // an empty slice or map would be stored as JSON, not NULL
	if len(p.Probes) > 0 {
		probes = p.Probes
	}
	if len(p.HostPings) > 0 {
		pings = p.HostPings
	}
	_, err := db.Exec(ctx, `INSERT INTO page_loads (at, account_id, route, navigation_type, ttfb_ms, dom_content_loaded_ms, load_ms, duration_ms, worker_start_ms, connect_ms, server_wait_ms, client,
			response_id, protocol, device, stream_bytes, probes, host_pings)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)`,
		p.At, p.AccountID, p.Route, p.NavigationType, p.TTFBMS, p.DOMContentLoadedMS, p.LoadMS, p.DurationMS,
		p.WorkerStartMS, p.ConnectMS, p.ServerWaitMS, p.Client,
		orNull(p.ResponseID), orNull(p.Protocol), orNull(p.Device), p.StreamBytes, probes, pings)
	if err != nil {
		return fmt.Errorf("record page load: %w", err)
	}
	return nil
}

// Prune deletes timing rows from before now minus Retention, and returns how many.
func Prune(ctx context.Context, db *pgxpool.Pool, now time.Time) (int64, error) {
	before := now.Add(-Retention)
	var n int64
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) (err error) {
		n, err = audit.PruneTx(ctx, tx, "server_cleanup.prune_request_timings", map[string]any{"older_than": before.UTC()}, map[string]string{
			"http_requests":     `DELETE FROM http_requests WHERE at < $1 RETURNING account_id`,
			"page_loads":        `DELETE FROM page_loads WHERE at < $1 RETURNING account_id`,
			"bot_chat_openings": `DELETE FROM bot_chat_openings WHERE at < $1 RETURNING account_id`,
		}, before)
		return err
	})
	return n, err
}

func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
