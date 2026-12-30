package web

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The two decisions on the merge queue that only its owner makes: that it may land, which takes their
// password as well as their session, and how a release ends whose push host went away.

const (
	confirmTries  = 5 // wrong passwords an account may give in confirmWindow
	confirmWindow = 15 * time.Minute
)

// confirming has one password checked at a time, so that many at once cannot pass the count together.
var confirming sync.Mutex

// confirmOwner says whether password is that of by, who is signed in; if not, it answers. Each wrong one
// is a row of the audit log, which is also the count, so a restart forgives none.
func (a *app) confirmOwner(w http.ResponseWriter, r *http.Request, by workflow.QueueActor, repo, password string) bool {
	if by.SessionID == "" {
		workflowMessage(w, http.StatusForbidden, "Sign in to confirm this decision.")
		return false
	}
	return a.confirmPassword(w, r, by.Account, by.Username, password, "merge_queue.confirm", "merge_queue", repo)
}

// confirmPassword serializes checks and counts failed attempts for this type of confirmation.
func (a *app) confirmPassword(w http.ResponseWriter, r *http.Request, account int64, username, password, action, kind, id string) bool {
	confirming.Lock()
	defer confirming.Unlock()
	fail := func(err error) bool {
		log.Printf("%s: %v", action, err)
		workflowMessage(w, http.StatusInternalServerError, "Could not check the password. Please try again.")
		return false
	}
	var wrong int
	if err := a.cfg.DB.QueryRow(r.Context(), `SELECT count(*) FROM audit_events WHERE account_id = $1 AND action = $4 AND result = $2 AND created_at > $3`,
		account, audit.ResultRefused, a.cfg.Now().Add(-confirmWindow), action).Scan(&wrong); err != nil {
		return fail(err)
	}
	if wrong >= confirmTries {
		workflowMessage(w, http.StatusTooManyRequests, "Too many tries. Wait 15 minutes.")
		return false
	}
	acct, err := a.store.Authenticate(r.Context(), username, password)
	if err == nil && acct.ID == account {
		return true
	}
	if err != nil && !errors.Is(err, accounts.ErrBadCredentials) {
		return fail(err)
	}
	if watch, ok := r.Context().Value(refusalWatchKey{}).(*refusalWatch); ok {
		watch.recorded = true
	}
	// A caller that hangs up does not take the count with it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	if err := audit.Record(ctx, a.cfg.DB, audit.Entry{CreatedAt: a.cfg.Now(), AccountID: audit.AccountID(account), Actor: audit.ActorFrom(r.Context()),
		Action: action, ObjectType: kind, ObjectID: id, Result: audit.ResultRefused, Summary: map[string]any{"reason": "wrong_password"}}); err != nil {
		return fail(err)
	}
	workflowMessage(w, http.StatusForbidden, "The password was not accepted.")
	return false
}

type resolveStuckRequest struct {
	Why string `json:"why"`
}

// resolveStuckTrain is POST /api/queue/trains/{id}/resolve {"why"?}, behind queueWrite: the owner settles
// a release whose push host went away, by what the protected branch holds.
func (a *app) resolveStuckTrain(by workflow.QueueActor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req resolveStuckRequest
		if decodeWorkflowJSON(w, r, &req) {
			queueAnswer(w, a.wf.ResolveStuckTrain(r.Context(), by, r.PathValue("id"), req.Why))
		}
	}
}
