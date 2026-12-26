package web

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Who a request acts as, for the audit log (README, State): each way of signing in attaches it
// (actAs), the change it makes records it, and an attempt that is refused is recorded here.

type actingAccountKey struct{}

// actAs marks r, in place, as made by actor of account: every change made in its context is
// recorded as actor's.
func actAs(r *http.Request, account int64, actor audit.Actor) {
	ctx := context.WithValue(r.Context(), actingAccountKey{}, account)
	*r = *r.WithContext(audit.WithActor(ctx, actor))
}

// anonymousCaller is a request nobody has been named for: what it said it was, and its address.
func anonymousCaller(r *http.Request) audit.Actor {
	return audit.Actor{Kind: audit.ActorAnonymous, Device: audit.ParseDevice(r.UserAgent()), ClientAddr: audit.ClientAddr(r)}
}

// refusalWatch sees what a request is answered with, and whether its refusal is recorded already.
type refusalWatch struct {
	http.ResponseWriter
	status   int
	recorded bool
}

type refusalWatchKey struct{}

func (w *refusalWatch) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *refusalWatch) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// recordRefused serves h and records its request in the audit log when it is refused: not signed
// in, from another site, not the caller's to change, or not possible as things stand. A request
// that is only malformed changes nothing and is not one. h may record it itself, with more to say.
func (a *app) recordRefused(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		watch := &refusalWatch{ResponseWriter: w}
		*r = *r.WithContext(context.WithValue(r.Context(), refusalWatchKey{}, watch))
		h(watch, r)
		if watch.recorded {
			return
		}
		switch watch.status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict,
			http.StatusGone, http.StatusPreconditionFailed, http.StatusLocked:
			var account *int64
			if id, ok := r.Context().Value(actingAccountKey{}).(int64); ok {
				account = audit.AccountID(id)
			}
			a.recordRefusal(r, account, "request.refused", "route", r.Method+" "+r.URL.Path, strings.ToLower(http.StatusText(watch.status)))
		}
	}
}

// recordRefusal records that r's caller was refused action on an object, and why, in a few fixed
// words. Repeated ones are left out (audit.RefusalLimiter).
func (a *app) recordRefusal(r *http.Request, account *int64, action, objectType, objectID, reason string) {
	actor := audit.ActorFrom(r.Context())
	if actor.Kind == audit.ActorServer {
		actor = anonymousCaller(r)
	}
	a.recordRefusalOf(r, account, actor, action, objectType, objectID, reason)
}

func (a *app) recordRefusalOf(r *http.Request, account *int64, actor audit.Actor, action, objectType, objectID, reason string) {
	if watch, ok := r.Context().Value(refusalWatchKey{}).(*refusalWatch); ok {
		watch.recorded = true
	}
	if a.cfg.DB == nil {
		return
	}
	caller := strings.Join([]string{action, actor.Kind, actor.ID, actor.ClientAddr}, " ")
	// a caller that hangs up does not take the record of its attempt with it
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	if _, err := audit.RecordRefusal(ctx, a.cfg.DB, a.refusals, caller, audit.Entry{
		CreatedAt: a.cfg.Now(), AccountID: account, Actor: actor, Action: action, ObjectType: objectType, ObjectID: objectID,
		Summary: map[string]any{"reason": reason},
	}); err != nil {
		log.Printf("audit: %v", err)
	}
}

// recordFailedSignIn records a wrong password for username, on that account's log when there is
// one. A username nobody has is left out: people type passwords there.
func (a *app) recordFailedSignIn(r *http.Request, username string) {
	a.recordRefusedSignIn(r, username, "bad_credentials", "unknown_username")
}

// recordRefusedSignIn is recordFailedSignIn for reason, or for unknown when nobody has username.
func (a *app) recordRefusedSignIn(r *http.Request, username, reason, unknown string) {
	actor := anonymousCaller(r)
	id, found, err := a.store.LookupAccountID(r.Context(), username)
	if err != nil || !found {
		a.recordRefusalOf(r, nil, actor, "session.sign_in", "session", "", unknown)
		return
	}
	actor.ID = strings.ToLower(strings.TrimSpace(username))
	a.recordRefusalOf(r, audit.AccountID(id), actor, "session.sign_in", "session", "", reason)
}

// refusalReason is why a request about workflows or tokens was refused, never its message, which
// may repeat what was sent.
func refusalReason(err error) string {
	var ref *workflow.Refusal
	switch {
	case errors.Is(err, workflow.ErrNotFound), errors.Is(err, accounts.ErrNoSuchCode), errors.Is(err, accounts.ErrNoSuchEnrollment):
		return "not_found"
	case errors.Is(err, accounts.ErrHostTaken):
		return "host_taken"
	case errors.As(err, &ref) && ref.Forbidden:
		return "forbidden"
	case errors.As(err, &ref) && ref.Conflict:
		return "conflict"
	}
	return "invalid"
}
