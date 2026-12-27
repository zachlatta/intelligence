package runner

import (
	"context"
	"errors"
	"net/http"
	"slices"
)

// postSetup uses the requester's current credential once. Renewal can revoke
// that credential while the request is in flight, even before the replacement
// reaches the host. Wait for renewal to finish before treating a refusal as final.
func (a api) postSetup(ctx context.Context, r *run, path string, in, out any) error {
	// Detach cancels the requester's context before giving up its place in
	// the manager. Removal can start earlier, while the run is still listed.
	if r.removed.Load() {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	root := r.currentRoot()
	err := a.post(ctx, path, root, in, out)
	var refused *APIError
	if errors.As(err, &refused) && (refused.Status == http.StatusUnauthorized || refused.Status == http.StatusForbidden) {
		r.mu.Lock()
		rotated := root != r.currentRoot()
		r.mu.Unlock()
		if rotated {
			return errSetupWait
		}
	}
	return err
}

// setupStatus reports a local decision only. In particular a busy host must not
// call the start route to report that someone else has its build lock.
func (a api) setupStatus(ctx context.Context, r *run, status string) error {
	err := a.postSetup(ctx, r, ownerPath(r.st.RunID)+"/environment/setup-status",
		map[string]string{"container_id": r.st.Container, "status": status}, nil)
	if err != nil && canRetrySetup(err) {
		return errors.Join(errSetupWait, err)
	}
	return err
}

// A refusal from the server ends this requester's wait. Transport failures,
// rate limits and temporary server errors leave the next tick in place.
func canRetrySetup(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return !errors.Is(err, context.Canceled)
	}
	return apiErr.Status >= http.StatusInternalServerError || apiErr.Status == http.StatusRequestTimeout || apiErr.Status == http.StatusTooManyRequests
}

func (m *Manager) deferSetupForDisk(ctx context.Context, r *run) {
	if canRetrySetup(m.api.setupStatus(ctx, r, "disk")) {
		m.waitForSetup(r)
	}
}

// Keep the requesting runs, never their logins. One goroutine per repository
// tries them in order. A replacement requester uses its own current credential.
func (m *Manager) waitForSetup(r *run) {
	id := r.copy.id
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bg.Err() != nil || m.runs[r.st.RunID] != r || r.removed.Load() {
		return
	}
	if m.setupWaits == nil {
		m.setupWaits = make(map[copyID][]*run)
	}
	pending := m.setupWaits[id]
	if slices.Contains(pending, r) {
		return
	}
	m.setupWaits[id] = append(pending, r)
	if len(pending) == 0 {
		m.setupDone.Go(func() { m.retrySetups(id) })
	}
}

// nextSetup drops completed and detached requesters. Retiring the waiter and
// accepting a new request use the same lock so an arriving run cannot be lost.
func (m *Manager) nextSetup(id copyID, completed *run) *run {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := slices.DeleteFunc(m.setupWaits[id], func(r *run) bool {
		return r == completed || r.removed.Load() || m.runs[r.st.RunID] != r
	})
	if len(pending) == 0 || m.bg.Err() != nil {
		delete(m.setupWaits, id)
		return nil
	}
	m.setupWaits[id] = pending
	return pending[0]
}

func (m *Manager) retrySetups(id copyID) {
	tick := m.cfg.SetupRetryAfter()
	r := m.nextSetup(id, nil)
	for r != nil {
		select {
		case <-m.bg.Done():
			m.nextSetup(id, nil)
			return
		case <-r.copy.ctx.Done():
			r = m.nextSetup(id, r)
			continue // keep the original tick for the next requester
		case <-tick:
		}
		// Drop any departed followers even when the first run keeps waiting.
		r = m.nextSetup(id, nil)
		// A terminal result belongs to one requester. A successor can find
		// the fresh copy, or make its own ask if access was lost.
		for r != nil {
			ctx := r.copy.ctx
			if m.setupRunHere(r) && m.retrySavedSetup(ctx, r) && ctx.Err() == nil {
				break
			}
			r = m.nextSetup(id, r)
		}
		if r != nil {
			tick = m.cfg.SetupRetryAfter()
		}
	}
}

func (m *Manager) setupRunHere(r *run) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bg.Err() == nil && !r.removed.Load() && m.runs[r.st.RunID] == r
}

func (m *Manager) retrySavedSetup(ctx context.Context, r *run) bool {
	if err := m.refreshSetupRepo(ctx, r); err != nil {
		switch {
		case ctx.Err() != nil:
			return false
		case errors.Is(err, errSetupWait):
			return true
		case errors.Is(err, errDiskLow):
			return canRetrySetup(m.api.setupStatus(ctx, r, "disk"))
		case !canRetrySetup(err):
			return false // the run or repository login is no longer available
		default:
			m.cfg.Logf("runner: refreshing the repository for a saved setup: %v", err)
			return canRetrySetup(m.api.setupStatus(ctx, r, "error"))
		}
	}
	return m.setupRunHere(r) && m.askSetup(ctx, r)
}

// Resolve HEAD with the run's current credential on every retry. The login is
// scoped to this fetch. askSetup reads the refreshed commit and computes its key.
func (m *Manager) refreshSetupRepo(ctx context.Context, r *run) error {
	auth, cancel := context.WithTimeout(ctx, loginCheckTimeout)
	login, tip, err := m.runLogin(auth, r, r.copy.id)
	cancel()
	if err != nil {
		return err
	}
	fill, stop := context.WithTimeout(ctx, fillCopyTimeout)
	defer stop()
	return m.saved.refreshRepo(fill, r.copy.id, login, tip, "", m.cfg.gitConfig)
}
