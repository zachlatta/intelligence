package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// EgressKey is what gateway_egress counts by, besides the minute: the run (empty for a
// host-scoped token), the calling tailnet host and the destination's TLS SNI (the CONNECT host
// when the client sent none).
type EgressKey struct {
	AccountID int64  `json:"account_id"`
	RunID     string `json:"run_id,omitempty"`
	Host      string `json:"host"`
	SNI       string `json:"host_sni"`
}

// EgressRow is one gateway_egress minute: bytes up (client to destination), bytes down and
// tunnels opened.
type EgressRow struct {
	EgressKey
	Minute      time.Time `json:"minute"`
	BytesUp     int64     `json:"bytes_up"`
	BytesDown   int64     `json:"bytes_down"`
	Connections int64     `json:"connections"`
}

// EgressStore adds rows to what is stored for their minute. Like Store, it drops (and counts)
// rows the database refuses as they are, and fails only when the batch should be tried again.
type EgressStore interface {
	Write(ctx context.Context, rows []EgressRow) (dropped int, err error)
}

// DefaultEgressMaxPending bounds the minute rows an Egress holds while the database is down: one
// per run, destination and minute, so it lasts hours of an outage.
const DefaultEgressMaxPending = 100_000

const egressSpoolPrefix = "gateway_egress-"

type egressSlot struct {
	EgressKey
	minute int64
}

// Egress sums CONNECT traffic per run, destination and minute in memory and adds the sums to
// gateway_egress every FlushEvery. Add never blocks on the database. While it is down, sums keep
// accumulating in memory (bounded by MaxPending rows; past it, new rows are dropped and logged);
// what is still unwritten at exit goes to a spool file in SpoolDir, which the next flush of any
// gateway process sharing the directory adds back.
type Egress struct {
	Store      EgressStore
	SpoolDir   string
	FlushEvery time.Duration // zero: DefaultFlushEvery
	MaxPending int           // zero: DefaultEgressMaxPending
	Now        func() time.Time
	Logf       func(format string, args ...any)

	mu      sync.Mutex
	pending map[egressSlot]*EgressRow
	dropped int64
	failing bool
}

func (e *Egress) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Egress) logf(format string, args ...any) {
	if e.Logf != nil {
		e.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Add counts bytes and connections for k in the current minute.
func (e *Egress) Add(k EgressKey, up, down, conns int64) {
	m := e.now().UTC().Truncate(time.Minute)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.addLocked(EgressRow{EgressKey: k, Minute: m, BytesUp: up, BytesDown: down, Connections: conns})
}

func (e *Egress) addLocked(r EgressRow) {
	slot := egressSlot{r.EgressKey, r.Minute.Unix()}
	if cur, ok := e.pending[slot]; ok {
		cur.BytesUp += r.BytesUp
		cur.BytesDown += r.BytesDown
		cur.Connections += r.Connections
		return
	}
	limit := e.MaxPending
	if limit <= 0 {
		limit = DefaultEgressMaxPending
	}
	if len(e.pending) >= limit {
		e.dropped++
		return
	}
	if e.pending == nil {
		e.pending = map[egressSlot]*EgressRow{}
	}
	e.pending[slot] = &r
}

// take empties the pending sums.
func (e *Egress) take() ([]EgressRow, int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rows := make([]EgressRow, 0, len(e.pending))
	for _, r := range e.pending {
		rows = append(rows, *r)
	}
	e.pending = nil
	dropped := e.dropped
	e.dropped = 0
	return rows, dropped
}

// putBack returns unwritten rows to the pending sums, merged with whatever arrived meanwhile.
func (e *Egress) putBack(rows []EgressRow) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range rows {
		e.addLocked(r)
	}
}

// Run flushes every FlushEvery until ctx ends, then flushes once more and spools what the
// database would not take.
func (e *Egress) Run(ctx context.Context) {
	every := e.FlushEvery
	if every <= 0 {
		every = DefaultFlushEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			e.flush(final)
			cancel()
			if rows, _ := e.take(); len(rows) > 0 {
				e.spool(rows)
			}
			return
		case <-t.C:
			e.flush(ctx)
		}
	}
}

// flush adds spooled rows back, then writes everything pending; on failure it keeps it pending.
func (e *Egress) flush(ctx context.Context) {
	e.unspool()
	rows, dropped := e.take()
	if dropped > 0 {
		e.logf("gateway: egress accounting holds its bound of rows: dropped %d counts", dropped)
	}
	if len(rows) == 0 {
		return
	}
	refused, err := e.Store.Write(ctx, rows)
	if err != nil {
		if !e.failing {
			e.logf("gateway: cannot write egress counts, keeping them until the database is back: %v", err)
		}
		e.failing = true
		e.putBack(rows)
		return
	}
	if e.failing {
		e.logf("gateway: writing egress counts again")
	}
	e.failing = false
	if refused > 0 {
		e.logf("gateway: dropped %d egress rows the database refused", refused)
	}
}

// spool writes rows to a new file, named so a concurrent process never reads it half written.
func (e *Egress) spool(rows []EgressRow) {
	var buf bytes.Buffer
	for _, r := range rows {
		line, err := json.Marshal(r)
		if err != nil {
			continue
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	err := os.MkdirAll(e.SpoolDir, 0o700)
	if err == nil {
		name := fmt.Sprintf("%s%d-%d.jsonl", egressSpoolPrefix, os.Getpid(), time.Now().UnixNano())
		tmp := filepath.Join(e.SpoolDir, "."+name+".tmp")
		if err = os.WriteFile(tmp, buf.Bytes(), 0o600); err == nil {
			err = os.Rename(tmp, filepath.Join(e.SpoolDir, name))
		}
	}
	if err != nil {
		e.logf("gateway: dropped %d egress rows: spool: %v", len(rows), err)
		return
	}
	e.logf("gateway: spooled %d egress rows for the next start", len(rows))
}

// unspool adds every spool file's rows to the pending sums and removes the file.
func (e *Egress) unspool() {
	if e.SpoolDir == "" {
		return
	}
	files, _ := filepath.Glob(filepath.Join(e.SpoolDir, egressSpoolPrefix+"*.jsonl"))
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if err := os.Remove(path); err != nil {
			continue // another process took it
		}
		var rows []EgressRow
		sc := bufio.NewScanner(bytes.NewReader(data))
		for sc.Scan() {
			var r EgressRow
			if json.Unmarshal(sc.Bytes(), &r) == nil {
				rows = append(rows, r)
			}
		}
		e.putBack(rows)
	}
}

// EgressDBStore adds egress rows to gateway_egress as the database owner.
type EgressDBStore struct {
	DB *pgxpool.Pool
}

const upsertEgress = `INSERT INTO gateway_egress (account_id, run_id, host, host_sni, minute, bytes_up, bytes_down, connections)
	VALUES ($1, nullif($2, '')::uuid, $3, $4, $5, $6, $7, $8)
	ON CONFLICT (account_id, run_id, host, host_sni, minute) DO UPDATE SET
		bytes_up = gateway_egress.bytes_up + EXCLUDED.bytes_up,
		bytes_down = gateway_egress.bytes_down + EXCLUDED.bytes_down,
		connections = gateway_egress.connections + EXCLUDED.connections`

func egressArgs(r EgressRow) []any {
	return []any{r.AccountID, r.RunID, r.Host, r.SNI, r.Minute, max(r.BytesUp, 0), max(r.BytesDown, 0), max(r.Connections, 0)}
}

func (s *EgressDBStore) Write(ctx context.Context, rows []EgressRow) (int, error) {
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b := &pgx.Batch{}
		for _, r := range rows {
			b.Queue(upsertEgress, egressArgs(r)...)
		}
		return tx.SendBatch(ctx, b).Close()
	})
	if err == nil || !refused(err) {
		return 0, err
	}
	// Some row is refused (its run or account is gone): write row by row, each under a
	// savepoint, and drop the refused ones.
	dropped := 0
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		dropped = 0
		for _, r := range rows {
			err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
				_, err := sp.Exec(ctx, upsertEgress, egressArgs(r)...)
				return err
			})
			if refused(err) {
				dropped++
				continue
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return dropped, nil
}
