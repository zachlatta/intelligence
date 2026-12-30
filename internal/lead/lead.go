// Package lead has one server at a time do the work, of all that run on one database.
//
// A deploy starts the new server while the old one still answers. The one that leads holds a
// Postgres advisory lock: it runs the background work (Do), and it is the one the proxy in front
// sends requests to (GET /readyz). The next one waits for the lock, so it leads the moment the old
// one lets go, having stopped its work. The old one goes on answering until the proxy has moved
// over (Handover), and only then closes its listener.
//
// The lock belongs to a connection of its own. When that is lost, the work stops and starts again
// with a new one, and a server that finds another leading by then stands by.
package lead

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	leadKey  = 0x696e74656c6c6561 // "intellea": held by the server that leads
	asideKey = 0x696e74656c617369 // "intelasi": held by one that must migrate alone

	appName = "intelligence-lead"
)

// State is what a server is to the others.
type State int32

const (
	Standby State = iota // another server leads, or none does yet
	Leading
	Aside // it stopped answering for one that must migrate alone, and goes on if that one fails
	Left  // it is shutting down, and another may have taken over
)

func (s State) String() string {
	switch s {
	case Standby:
		return "standby"
	case Leading:
		return "leading"
	case Aside:
		return "aside"
	case Left:
		return "left"
	}
	return "unknown"
}

type Lead struct {
	p    *pgxpool.Pool
	done chan struct{} // closed as Run returns
	next bool          // another server waited as Run ended; read after done

	mu    sync.Mutex
	state State
	conn  *pgx.Conn // TakeOver's, for Run
	work  []func(context.Context)
	aside func(aside bool)

	tick      time.Duration // how often the leader looks after its lock
	stopWait  time.Duration // the longest it waits for its work to end
	settle    time.Duration // after the next one leads, how long the proxy has to see it
	leaveWait time.Duration // after it says it left, how long the proxy has to see that
	nextWait  time.Duration // how long the next server has to take over from one that stops
}

func New(p *pgxpool.Pool) *Lead {
	return &Lead{p: p, done: make(chan struct{}), tick: time.Second, stopWait: 6 * time.Second, settle: time.Second, leaveWait: 2 * time.Second, nextWait: 5 * time.Second}
}

// Do has the leader run work, whose context ends when it leads no longer. Add it before Run.
func (l *Lead) Do(work func(context.Context)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.work = append(l.work, work)
}

// OnAside is called with true once the server has stepped aside and the proxy has moved away, before
// the other one migrates: from then on it must answer nothing, and hold no stream. It is called with
// false when it leads again after all.
func (l *Lead) OnAside(f func(aside bool)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.aside = f
}

func (l *Lead) State() State {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state
}

func (l *Lead) set(s State) {
	l.mu.Lock()
	was := l.state
	l.state = s
	l.mu.Unlock()
	if was != s {
		log.Printf("lead: %v", s)
	}
}

func connect(ctx context.Context, p *pgxpool.Pool) (*pgx.Conn, error) {
	cfg := p.Config().ConnConfig.Copy()
	cfg.Tracer = nil
	for k, v := range map[string]string{"application_name": appName, "statement_timeout": "0", "lock_timeout": "0",
		// a server that vanished without a word gives up its lock within about 25 s
		"tcp_keepalives_idle": "10", "tcp_keepalives_interval": "5", "tcp_keepalives_count": "3"} {
		cfg.RuntimeParams[k] = v
	}
	return pgx.ConnectConfig(ctx, cfg)
}

func closeConn(c *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = c.Close(ctx)
}

// locked reads whether any session holds the lock key (granted) or waits for it.
func locked(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, key int64, granted bool) (is bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 1
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND classid::bigint = ($1::bigint >> 32) AND objid::bigint = ($1::bigint & 4294967295) AND granted = $2)`, key, granted).Scan(&is)
	return is, err
}

// Other says whether a server leads on p's database.
func Other(ctx context.Context, p *pgxpool.Pool) (bool, error) { return locked(ctx, p, leadKey, true) }

// TakeOver has the server that leads step aside, and returns once it did. Run then leads at once.
// Until then nothing answers: this is for a migration that no other server may run beside.
func (l *Lead) TakeOver(ctx context.Context) error {
	conn, err := connect(ctx, l.p)
	if err != nil {
		return err
	}
	for _, key := range []int64{asideKey, leadKey} {
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", key); err != nil {
			closeConn(conn)
			return fmt.Errorf("the server that answers did not step aside: %w", err)
		}
	}
	l.mu.Lock()
	l.conn = conn
	l.mu.Unlock()
	return nil
}

// Close gives up what TakeOver took, when Run will not follow.
func (l *Lead) Close() {
	l.mu.Lock()
	conn := l.conn
	l.conn = nil
	l.mu.Unlock()
	if conn != nil {
		closeConn(conn)
	}
}

// Run leads whenever no other server does, until ctx ends (SIGTERM). It returns once its work has
// ended and the lock is free. The state stays Leading: Handover changes that.
func (l *Lead) Run(ctx context.Context) {
	defer close(l.done)
	for ctx.Err() == nil {
		conn, err := l.take(ctx)
		if err == nil {
			err = l.term(ctx, conn)
			closeConn(conn)
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("lead: %v", err)
			select {
			case <-ctx.Done():
			case <-time.After(l.tick):
			}
		}
	}
}

// take returns a connection that holds the lead.
func (l *Lead) take(ctx context.Context) (*pgx.Conn, error) {
	l.mu.Lock()
	conn := l.conn
	l.conn = nil
	l.mu.Unlock()
	if conn != nil {
		return conn, nil
	}
	conn, err := connect(ctx, l.p)
	if err != nil {
		return nil, err
	}
	for {
		var got bool
		asked, err := locked(ctx, conn, asideKey, true)
		if err == nil && !asked {
			err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", int64(leadKey)).Scan(&got)
			if err == nil && !got {
				l.set(Standby)
				// waiting for the lock is what tells the leader that there is a next one
				_, err = conn.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(leadKey))
				got = err == nil
			}
		}
		if err != nil {
			closeConn(conn)
			return nil, err
		}
		if got {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			closeConn(conn)
			return nil, ctx.Err()
		case <-time.After(l.tick / 4):
		}
	}
}

// term is one time as leader. It returns when ctx ends, when the lock may be lost (an error), or
// when another server asked it to step aside, with its work ended.
func (l *Lead) term(ctx context.Context, conn *pgx.Conn) error {
	l.mu.Lock()
	work, aside := l.work, l.aside
	l.mu.Unlock()
	if aside != nil {
		aside(false)
	}
	l.set(Leading)
	// after TakeOver: the server that stepped aside may stand by now
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock($1) WHERE EXISTS (SELECT 1 FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory' AND objid::bigint = ($1::bigint & 4294967295))", int64(asideKey)); err != nil {
		return err
	}
	workCtx, stop := context.WithCancel(ctx)
	defer stop()
	var running sync.WaitGroup
	for _, w := range work {
		running.Go(func() { w(workCtx) })
	}
	end := func() {
		stop()
		ended := make(chan struct{})
		go func() { running.Wait(); close(ended) }()
		select {
		case <-ended:
		case <-time.After(l.stopWait):
			log.Printf("lead: some work had not ended %v after it was told to", l.stopWait)
		}
	}
	t := time.NewTicker(l.tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			end()
			// ctx is over, and a query it cut short would have ended the connection
			waiting, err := locked(context.WithoutCancel(ctx), conn, leadKey, false)
			l.next = waiting && err == nil
			return nil
		case <-t.C:
		}
		// not ctx: SIGTERM must not cut this query short, or the next server would lead before the work ended
		asked, err := locked(context.WithoutCancel(ctx), conn, asideKey, true)
		if err != nil {
			end()
			return fmt.Errorf("its lock's connection: %w", err)
		}
		if asked {
			l.set(Aside)
			end()
			select { // for the proxy to see it: a stream that ended sooner would come back here
			case <-ctx.Done():
			case <-time.After(l.leaveWait):
			}
			if aside != nil {
				aside(true)
			}
			return nil
		}
	}
}

// Handover, once Run's context has ended, waits for the next server to lead, if there is one, and
// for the proxy to have moved to it. Then no new request comes, and the listener can close. It says
// whether there was one.
func (l *Lead) Handover() bool {
	<-l.done
	if !l.next {
		l.set(Left)
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), l.nextWait)
	defer cancel()
	for {
		if other, err := Other(ctx, l.p); err == nil && other {
			break
		}
		select {
		case <-ctx.Done():
			log.Print("lead: the next server did not take over in time")
			l.set(Left)
			return false
		case <-time.After(l.tick / 10):
		}
	}
	time.Sleep(l.settle)
	l.set(Left)
	time.Sleep(l.leaveWait)
	return true
}
