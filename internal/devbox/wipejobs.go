package devbox

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/subbroker"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// WipeBudgeter is a Provider whose Wipe needs a budget other than DefaultWipeTimeout (a Robot
// wipe boots Rescue after a hardware reset: minutes, not seconds).
type WipeBudgeter interface {
	WipeBudget() time.Duration
}

// jobWait is how long a tick waits for the wipe jobs it started before going on, so a fast
// wipe (seconds) still finishes within one tick. Slow ones go on in the background.
const jobWait = 5 * time.Second

// A wipe job wipes one server, records the result (or the crypto_erase_only fallback) and
// cancels the server, all on its own context: a Robot wipe takes minutes and must never share
// a tick's 25 s. There is at most one job per server (keyed provider/id) in this process; ticks
// skip a server whose job is running, so Rescue is not re-armed while a wipe is underway. A
// restart loses the jobs, and the next tick starts them again from the rows.
type reconcileJob struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func jobKey(provider, id string) string { return provider + "/" + id }

// wipeBudget is Reconciler.WipeTimeout if set, else the provider's own budget, else 120 s.
func (r *Reconciler) wipeBudget(prov Provider) time.Duration {
	if r.WipeTimeout > 0 {
		return r.WipeTimeout
	}
	if b, ok := prov.(WipeBudgeter); ok && b.WipeBudget() > 0 {
		return b.WipeBudget()
	}
	return DefaultWipeTimeout
}

// startJob runs fn in the background with a context that ends after timeout, unless a job for
// key is already running. base is the context jobs live under (Run's, so shutdown ends them).
func (r *Reconciler) startJob(base context.Context, key string, timeout time.Duration, fn func(ctx context.Context)) (*reconcileJob, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.jobs == nil {
		r.jobs = map[string]*reconcileJob{}
	}
	if j, ok := r.jobs[key]; ok {
		return j, false
	}
	ctx, cancel := context.WithTimeout(base, timeout)
	j := &reconcileJob{cancel: cancel, done: make(chan struct{})}
	r.jobs[key] = j
	go func() {
		defer func() {
			cancel()
			r.mu.Lock()
			delete(r.jobs, key)
			r.mu.Unlock()
			close(j.done)
		}()
		fn(ctx)
	}()
	return j, true
}

func (r *Reconciler) runningJob(key string) *reconcileJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.jobs[key]
}

// WaitJobs waits for every background wipe job to end.
func (r *Reconciler) WaitJobs() {
	for {
		r.mu.Lock()
		var j *reconcileJob
		for _, v := range r.jobs {
			j = v
			break
		}
		r.mu.Unlock()
		if j == nil {
			return
		}
		<-j.done
	}
}

// awaitJobs waits for jobs to end for up to the job wait, and never more than a third of what
// is left of ctx, so the rest of the tick keeps its time.
func (r *Reconciler) awaitJobs(ctx context.Context, jobs []*reconcileJob) {
	if len(jobs) == 0 {
		return
	}
	wait := jobWait
	if dl, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(dl)/3)
	}
	t := time.NewTimer(max(wait, 0))
	defer t.Stop()
	for _, j := range jobs {
		select {
		case <-j.done:
		case <-t.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (r *Reconciler) jobBase(ctx context.Context) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runCtx != nil {
		return r.runCtx
	}
	return context.WithoutCancel(ctx)
}

// freshCtx is a short context for recording and cancelling after a wipe, whatever became of the
// wipe's own context.
func freshCtx(base context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(base), time.Minute)
}

func (r *Reconciler) processTeardowns(ctx context.Context, now time.Time) error {
	rows, err := r.DB.Query(ctx, `SELECT id, account_id, host_name, provider, provider_instance_id, state,
		hard_expires_at, wiping_started_at, wipe_method, wipe_verified_at
		FROM devbox_instances
		WHERE state IN ('wiping', 'deleting')
		ORDER BY created_at`)
	if err != nil {
		return err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (teardownRow, error) {
		var v teardownRow
		return v, row.Scan(&v.id, &v.accountID, &v.hostName, &v.provider, &v.providerInstanceID, &v.state,
			&v.hardExpiresAt, &v.wipingStartedAt, &v.wipeMethod, &v.wipeVerifiedAt)
	})
	if err != nil {
		return err
	}

	base := r.jobBase(ctx)
	var started []*reconcileJob
	for _, item := range items {
		prov := r.Providers[item.provider]
		if item.providerInstanceID == "" {
			if _, err := r.markDeleted(ctx, item.id, item.hostName, now); err != nil {
				return err
			}
			continue
		}
		if prov == nil {
			_, _ = r.DB.Exec(ctx, `UPDATE devbox_instances SET last_error = $2 WHERE id = $1`,
				item.id, fmt.Sprintf("unknown provider %q", item.provider))
			continue
		}
		key := jobKey(item.provider, item.providerInstanceID)
		budget := r.wipeBudget(prov)
		wipeStart := now
		if item.wipingStartedAt != nil {
			wipeStart = *item.wipingStartedAt
		}
		// The wipe ends at its budget or the hard cap, whichever is first; then the fallback.
		deadline := wipeStart.Add(budget)
		if item.hardExpiresAt.Before(deadline) {
			deadline = item.hardExpiresAt
		}
		expired := !now.Before(deadline)

		if j := r.runningJob(key); j != nil {
			if expired && item.state == "wiping" {
				j.cancel() // the job records crypto_erase_only and cancels the server
				started = append(started, j)
			}
			continue
		}

		switch item.state {
		case "wiping":
			j, ok := r.startJob(base, key, max(deadline.Sub(now), time.Millisecond), func(jctx context.Context) {
				r.teardownJob(jctx, base, prov, item, expired, deadline)
			})
			if ok {
				started = append(started, j)
			}
		case "deleting":
			// A wipe is recorded; only the cancellation is left (it failed before, or a restart).
			if item.wipeMethod == "" || item.wipeVerifiedAt == nil {
				continue
			}
			if derr := prov.Delete(ctx, item.providerInstanceID); derr != nil {
				_, _ = r.DB.Exec(ctx, `UPDATE devbox_instances SET last_error = $2 WHERE id = $1`, item.id, derr.Error())
				continue
			}
			if _, err := r.markDeleted(ctx, item.id, item.hostName, now); err != nil {
				return err
			}
		}
	}
	r.awaitJobs(ctx, started)
	return nil
}

// teardownJob wipes item's server (unless its budget or hard cap has already passed), records
// the result or crypto_erase_only, then cancels the server and marks the row deleted.
func (r *Reconciler) teardownJob(ctx, base context.Context, prov Provider, item teardownRow, expired bool, deadline time.Time) {
	var method string
	var verifiedAt time.Time
	if !expired {
		res, werr := prov.Wipe(ctx, item.providerInstanceID)
		switch {
		case werr == nil:
			method, verifiedAt = res.Method, res.VerifiedAt
			if method == "" {
				method = WipeCryptoEraseOnly
			}
		case base.Err() != nil:
			return // shutting down: the next start picks the row up again
		case ctx.Err() == nil && r.now().Before(deadline):
			// Failed with budget left (Rescue refused, say): the next tick tries again.
			fctx, cancel := freshCtx(base)
			_, _ = r.DB.Exec(fctx, `UPDATE devbox_instances SET last_error = $2 WHERE id = $1`, item.id, werr.Error())
			cancel()
			return
		default:
			log.Printf("devbox wipe %s/%s: %v; recording crypto_erase_only", item.provider, item.providerInstanceID, werr)
		}
	}
	if method == "" {
		// Wipe budget or hard cap reached: cancel anyway so billing never runs past the cap (§4.8).
		method = WipeCryptoEraseOnly
	}
	if verifiedAt.IsZero() {
		verifiedAt = r.now()
	}
	fctx, cancel := freshCtx(base)
	defer cancel()
	recorded, err := retryLocked(fctx, func() (bool, error) { return r.recordWipe(fctx, item.id, method, verifiedAt) })
	if err != nil || !recorded {
		// Not committed (another tick holds the lock, or the row moved on): never Delete
		// without a committed wipe record. The next tick retries.
		if err != nil {
			log.Printf("devbox record wipe %s: %v", item.id, err)
		}
		return
	}
	if derr := prov.Delete(fctx, item.providerInstanceID); derr != nil {
		_, _ = r.DB.Exec(fctx, `UPDATE devbox_instances SET last_error = $2 WHERE id = $1`, item.id, derr.Error())
		return
	}
	if _, err := retryLocked(fctx, func() (bool, error) { return r.markDeleted(fctx, item.id, item.hostName, r.now()) }); err != nil {
		log.Printf("devbox mark deleted %s: %v", item.id, err)
	}
}

// retryLocked retries fn (a write under pg_try_advisory_xact_lock) a few times while it reports
// nothing done, since a tick holds the lock for a moment every 30 s.
func retryLocked(ctx context.Context, fn func() (bool, error)) (bool, error) {
	for i := 0; ; i++ {
		ok, err := fn()
		if err != nil || ok || i >= 4 {
			return ok, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// orphanJob wipes (best effort, within the budget) and cancels one orphaned server, records
// the wipe on its row if it has one, and alerts.
type orphanJob struct {
	provName, providerID, hostName, orphanKind string
	hasRow, needsWipe                          bool
	rowID, state                               string
	accountID                                  int64
}

func (r *Reconciler) runOrphanJob(ctx, base context.Context, prov Provider, o orphanJob) {
	method, verifiedAt := WipeCryptoEraseOnly, time.Time{}
	if o.needsWipe {
		res, werr := prov.Wipe(ctx, o.providerID)
		if werr != nil && base.Err() != nil {
			return
		}
		if werr == nil {
			if res.Method != "" {
				method = res.Method
			}
			verifiedAt = res.VerifiedAt
		} else {
			log.Printf("devbox orphan wipe %s/%s: %v", o.provName, o.providerID, werr)
		}
	}
	if verifiedAt.IsZero() {
		verifiedAt = r.now()
	}
	fctx, cancel := freshCtx(base)
	defer cancel()
	if o.hasRow && o.needsWipe {
		recorded, err := retryLocked(fctx, func() (bool, error) { return r.recordOrphanWipe(fctx, o.rowID, method, verifiedAt) })
		if err != nil || !recorded {
			return
		}
	}
	if derr := prov.Delete(fctx, o.providerID); derr != nil {
		log.Printf("devbox orphan delete %s/%s: %v", o.provName, o.providerID, derr)
		return
	}
	if o.hasRow {
		// Its number may be another customer's next (lateDelivery).
		if _, err := r.DB.Exec(fctx, `UPDATE devbox_instances SET order_adopted_at = NULL WHERE id = $1`, o.rowID); err != nil {
			log.Printf("devbox orphan forget %s: %v", o.rowID, err)
		}
	}
	if o.hasRow && o.state != "deleted" {
		_, err := retryLocked(fctx, func() (bool, error) {
			var done bool
			err := pgx.BeginFunc(fctx, r.DB, func(tx pgx.Tx) error {
				var locked bool
				if err := tx.QueryRow(fctx, `SELECT pg_try_advisory_xact_lock($1)`, LockKey).Scan(&locked); err != nil || !locked {
					return err
				}
				if _, err := tx.Exec(fctx, `DELETE FROM host_keys WHERE host = $1`, o.hostName); err != nil {
					return err
				}
				if _, err := subbroker.RevokeHostTx(fctx, tx, o.hostName, "teardown", r.now()); err != nil {
					return err
				}
				if _, err := tx.Exec(fctx, `UPDATE hosts SET draining = true WHERE name = $1`, o.hostName); err != nil {
					return err
				}
				if _, err := tx.Exec(fctx, `UPDATE devbox_instances
					SET state = 'deleted', deleted_at = $2,
					    delete_reason = CASE WHEN delete_reason = '' THEN 'orphan' ELSE delete_reason END
					WHERE id = $1`, o.rowID, r.now()); err != nil {
					return err
				}
				done = true
				return nil
			})
			return done, err
		})
		if err != nil {
			log.Printf("devbox orphan mark deleted %s: %v", o.rowID, err)
		}
	}
	alertAcct := o.accountID
	if alertAcct == 0 {
		alertAcct = r.AlertAccountID
	}
	if alertAcct > 0 {
		label := o.hostName
		if label == "" {
			label = o.providerID
		}
		r.sendPushes(fctx, []pushItem{{accountID: alertAcct, msg: webpush.Message{
			Title: fmt.Sprintf("Orphan devbox %s swept", label),
			Body:  fmt.Sprintf("Deleted %s/%s (%s).", o.provName, o.providerID, o.orphanKind),
			URL:   "/hosts#devboxes",
			Tag:   "devbox-orphan-" + o.providerID,
		}}})
	}
}
