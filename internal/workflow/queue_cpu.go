package workflow

import (
	"context"
	"log"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// workflowCPU is what a workflow's runs are measured to use (workflow_cpu_estimate): the p95 and the mean,
// across its runs, of the cores each used on average.
type workflowCPU struct {
	cores, mean float64
	runs        int64
}

// workflowCPUCache is a disposable derived copy. Postgres holds the source, so losing it
// only makes the next capacity check read the estimates directly.
type workflowCPUCache struct {
	mu         sync.Mutex
	refreshing bool
	tried      time.Time // when the newest refresh began, whether or not it succeeded
	at         time.Time // when values were read
	values     map[string]workflowCPU
}

// refreshWorkflowCPU runs before any queue transaction. Concurrent passes and moves
// can keep using the last complete snapshot while this one reads the history. One that
// fails is not tried again before the next is due: it can take all of its ten seconds,
// and every pass would wait for it.
func (e *Engine) refreshWorkflowCPU(ctx context.Context) {
	c := &e.cpu
	now := e.Now()
	c.mu.Lock()
	if c.refreshing || (!c.tried.IsZero() && now.Sub(c.tried) < 30*time.Second) {
		c.mu.Unlock()
		return
	}
	c.refreshing, c.tried = true, now
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	values := make(map[string]workflowCPU)
	rows, err := e.p.Query(ctx, "SELECT workflow_id::text, p95_cores, mean_cores, observed_runs FROM workflow_cpu_estimate")
	if err == nil {
		var id string
		var v workflowCPU
		_, err = pgx.ForEachRow(rows, []any{&id, &v.cores, &v.mean, &v.runs}, func() error {
			values[id] = v
			return nil
		})
	}

	c.mu.Lock()
	c.refreshing = false
	if err == nil {
		c.values, c.at = values, now
	}
	c.mu.Unlock()
	if err != nil {
		logf := e.Logf
		if logf == nil {
			logf = log.Printf
		}
		logf("workflow queue: refresh CPU estimates: %v", err)
	}
}

// workflowCores always reads the host's unfinished workflows live. A workflow with
// too few samples is known, while one absent at refresh time needs a direct read.
func (e *Engine) workflowCores(ctx context.Context, tx pgx.Tx, host, workflowID string) (map[string]workflowCPU, error) {
	rows, err := tx.Query(ctx, `SELECT workflow_id::text FROM workflow_runs WHERE host = $1 AND finished_at IS NULL
		UNION SELECT $2::text WHERE $2 <> ''`, host, workflowID)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}

	c := &e.cpu
	c.mu.Lock()
	values, at := c.values, c.at
	c.mu.Unlock()
	if e.Now().Sub(at) > 5*time.Minute {
		values = nil
	}
	cores := make(map[string]workflowCPU)
	var missing []string
	for _, id := range ids {
		if v, ok := values[id]; !ok {
			missing = append(missing, id)
		} else if v.runs >= minCPURuns {
			cores[id] = v
		}
	}
	if len(missing) > 0 {
		direct, err := loadCoresOnce(ctx, tx, missing)
		if err != nil {
			return nil, err
		}
		maps.Copy(cores, direct)
	}
	return cores, nil
}

type cpuReadsKey struct{}

// withCPUReads makes ctx, of one transaction, remember the estimates it reads directly: one that chooses
// among hosts checks each of them, and then the one it chose, holding all their queue locks.
func withCPUReads(ctx context.Context) context.Context {
	if ctx.Value(cpuReadsKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, cpuReadsKey{}, map[string]workflowCPU{})
}

// loadCoresOnce is loadWorkflowCores, without those that ctx remembers (withCPUReads).
func loadCoresOnce(ctx context.Context, tx pgx.Tx, ids []string) (map[string]workflowCPU, error) {
	read, ok := ctx.Value(cpuReadsKey{}).(map[string]workflowCPU)
	if !ok {
		return loadWorkflowCores(ctx, tx, ids)
	}
	unread := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { _, ok := read[id]; return ok })
	if len(unread) > 0 {
		direct, err := loadWorkflowCores(ctx, tx, unread)
		if err != nil {
			return nil, err
		}
		for _, id := range unread {
			read[id] = direct[id] // no runs, unless it has enough
		}
	}
	cores := make(map[string]workflowCPU)
	for _, id := range ids {
		if v := read[id]; v.runs >= minCPURuns {
			cores[id] = v
		}
	}
	return cores, nil
}
