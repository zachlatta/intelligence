package audit

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RefusalLimiter bounds how many refused attempts are written to audit_events, so repeated ones
// cannot fill a table nobody can delete from: per caller, and per account. Callers who are not
// signed in have a limit of their own on each account (and one between them on none), so neither
// their flood nor another account's hides what an account's own callers were refused.
type RefusalLimiter struct {
	mu                  sync.Mutex
	burst, scopeBurst   int
	refill, scopeRefill time.Duration
	maxKeys             int
	now                 func() time.Time
	callers             map[string]*tokenBucket
	scopes              map[string]*tokenBucket
}

type tokenBucket struct {
	tokens   float64
	lastTime time.Time
	leftOut  int64 // refusals not written since the last one that was
}

// DefaultRefusalLimiter allows each caller 10 refusals at once and 6 a minute after that, and each
// account 100 at once and one a minute after that, and as much again for callers not signed in: at
// most 1,440 rows a day of either however long it goes on.
func DefaultRefusalLimiter(now func() time.Time) *RefusalLimiter {
	return NewRefusalLimiter(10, 10*time.Second, 100, time.Minute, 4096, now)
}

// NewRefusalLimiter allows burst refusals at once per caller, one more every refill, and scopeBurst
// and scopeRefill likewise per account. It remembers at most maxKeys callers.
func NewRefusalLimiter(burst int, refill time.Duration, scopeBurst int, scopeRefill time.Duration, maxKeys int, now func() time.Time) *RefusalLimiter {
	if now == nil {
		now = time.Now
	}
	return &RefusalLimiter{burst: burst, refill: refill, scopeBurst: scopeBurst, scopeRefill: scopeRefill, maxKeys: maxKeys, now: now,
		callers: map[string]*tokenBucket{}, scopes: map[string]*tokenBucket{}}
}

// allow reports whether a refusal of caller in scope may be written now, and how many of the
// scope's were left out since the last one written.
func (l *RefusalLimiter) allow(scope, caller string) (ok bool, leftOut int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	s := l.scopes[scope]
	if s == nil { // accounts are few: never evicted
		s = &tokenBucket{tokens: float64(l.scopeBurst), lastTime: now}
		l.scopes[scope] = s
	}
	key := scope + " " + caller
	c := l.callers[key]
	if c == nil {
		if len(l.callers) >= l.maxKeys {
			l.evictOldest()
		}
		c = &tokenBucket{tokens: float64(l.burst), lastTime: now}
		l.callers[key] = c
	}
	c.fill(now, l.burst, l.refill)
	s.fill(now, l.scopeBurst, l.scopeRefill)
	if c.tokens < 1 || s.tokens < 1 {
		s.leftOut++
		return false, 0
	}
	c.tokens--
	s.tokens--
	leftOut, s.leftOut = s.leftOut, 0
	return true, leftOut
}

// missed counts n refusals of scope as left out after all: the row that was to say so failed.
func (l *RefusalLimiter) missed(scope string, n int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s := l.scopes[scope]; s != nil {
		s.leftOut += n
	}
}

func (b *tokenBucket) fill(now time.Time, burst int, every time.Duration) {
	if now.After(b.lastTime) {
		b.tokens = min(float64(burst), b.tokens+float64(now.Sub(b.lastTime))/float64(every))
		b.lastTime = now
	}
}

func (l *RefusalLimiter) evictOldest() {
	var oldest string
	var at time.Time
	for k, b := range l.callers {
		if oldest == "" || b.lastTime.Before(at) {
			oldest, at = k, b.lastTime
		}
	}
	delete(l.callers, oldest)
}

// RecordRefusal writes a refused attempt of caller to audit_events, if limiter allows it, and
// reports whether it did. A row that follows some left out says how many (left_out_before).
func RecordRefusal(ctx context.Context, db *pgxpool.Pool, limiter *RefusalLimiter, caller string, e Entry) (bool, error) {
	scope := ""
	if e.AccountID != nil {
		scope = strconv.FormatInt(*e.AccountID, 10)
	}
	if e.Actor.Kind == ActorAnonymous {
		scope += " anonymous"
	}
	ok, leftOut := limiter.allow(scope, caller)
	if !ok {
		return false, nil
	}
	e.Result = ResultRefused
	if leftOut > 0 {
		summary := map[string]any{"left_out_before": leftOut}
		for k, v := range e.Summary {
			summary[k] = v
		}
		e.Summary = summary
	}
	if err := Record(ctx, db, e); err != nil {
		limiter.missed(scope, leftOut+1)
		return false, err
	}
	return true, nil
}
