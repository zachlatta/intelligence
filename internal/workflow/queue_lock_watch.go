package workflow

import (
	"context"
	"log"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// slowQueueLock is how long a transaction may wait for a host's queue lock, or hold it, unremarked.
const slowQueueLock = 500 * time.Millisecond

// QueueLockWatch logs each transaction that waited long for a host's queue lock (lockQueue) or held
// one long: which one, how long, and its slowest step. Every move, launch and answer on a host waits
// for that lock, so one slow read under it slows them all, and http_requests shows only the waiting.
// It is the tracer of the pool the engine writes with, so it sees every path that waits for the lock.
// A lock taken by tryLockQueue, which never waits, is not one it knows.
type QueueLockWatch struct {
	Slow time.Duration        // 0: slowQueueLock
	Logf func(string, ...any) // nil: log.Printf
}

// queueLockHold is what one connection's transaction has done with queue locks. The connection keeps
// it (pgconn's CustomData), and one goroutine uses a connection at a time.
type queueLockHold struct {
	by    string    // the engine function that took the first lock
	hosts []string  // whose locks it holds, none outside such a transaction
	since time.Time // when it got the first

	sql        string    // the statement under way, "" between statements
	host       string    // whose lock it asks for, when it is lockQueue's
	at         time.Time // when it started, or the last one ended
	statements int
	slowest    time.Duration
	slowestIs  string
}

const queueLockHoldKey = "workflow queue lock"

func (q *QueueLockWatch) TraceQueryStart(ctx context.Context, conn *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	h, _ := conn.PgConn().CustomData()[queueLockHoldKey].(*queueLockHold)
	asks := d.SQL == lockQueueSQL
	if h == nil {
		if !asks {
			return ctx
		}
		h = &queueLockHold{}
		conn.PgConn().CustomData()[queueLockHoldKey] = h
	}
	now := time.Now()
	if len(h.hosts) > 0 {
		h.step(now.Sub(h.at), "work between statements, before: "+d.SQL)
	} else if !asks {
		return ctx
	} else {
		*h = queueLockHold{by: queueLockCaller()}
	}
	if asks {
		h.host, _ = d.Args[0].(string)
	}
	h.sql, h.at = d.SQL, now
	return ctx
}

func (q *QueueLockWatch) TraceQueryEnd(_ context.Context, conn *pgx.Conn, d pgx.TraceQueryEndData) {
	h, _ := conn.PgConn().CustomData()[queueLockHoldKey].(*queueLockHold)
	if h == nil || h.sql == "" {
		return
	}
	now := time.Now()
	sql, took := h.sql, now.Sub(h.at)
	h.sql, h.at = "", now
	if sql == lockQueueSQL {
		if took >= q.slow() {
			q.logf("workflow queue lock: %s waited %dms for %s's", h.by, took.Milliseconds(), h.host)
		}
		if len(h.hosts) > 0 {
			h.step(took, "waiting for "+h.host+"'s queue lock")
		}
		if d.Err == nil && !slices.Contains(h.hosts, h.host) {
			if len(h.hosts) == 0 {
				h.since = now
			}
			h.hosts = append(h.hosts, h.host)
		}
	} else {
		h.statements++
		h.step(took, sql)
	}
	// The locks go with the transaction, or with its connection.
	if len(h.hosts) > 0 && (sql == "commit" || sql == "rollback" || conn.IsClosed()) {
		if held := now.Sub(h.since); held >= q.slow() {
			q.logf("workflow queue lock: %s held %s's for %dms (%d statements); slowest step, %dms: %.200s", h.by, strings.Join(h.hosts, "'s and "),
				held.Milliseconds(), h.statements, h.slowest.Milliseconds(), strings.Join(strings.Fields(h.slowestIs), " "))
		}
		h.hosts = nil
	}
}

func (h *queueLockHold) step(took time.Duration, what string) {
	if took > h.slowest {
		h.slowest, h.slowestIs = took, what
	}
}

func (q *QueueLockWatch) slow() time.Duration {
	if q.Slow > 0 {
		return q.Slow
	}
	return slowQueueLock
}

func (q *QueueLockWatch) logf(format string, args ...any) {
	if q.Logf != nil {
		q.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// queueLockCaller names the engine function asking for a queue lock: the nearest caller in this
// package that is not one of the lock's own helpers.
func queueLockCaller() string {
	const pkg = "github.com/zachlatta/intelligence/internal/workflow."
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for more := true; more; {
		var f runtime.Frame
		f, more = frames.Next()
		name, ok := strings.CutPrefix(f.Function, pkg)
		if !ok {
			continue
		}
		name, _, _ = strings.Cut(strings.TrimPrefix(name, "(*Engine)."), ".func")
		switch name {
		case "(*QueueLockWatch).TraceQueryStart", "lockQueue", "lockQueues", "lockReleaseQueues", "lockQueueAndRun":
		default:
			return name
		}
	}
	return "a transaction"
}
