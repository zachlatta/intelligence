package web

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The session relay's routes (devbox.SessionRelay), each with a host key: a burst devbox offers and sends
// its agents' session files, and the permanent host they go to collects them. Contents are read here and
// not by SQL, which every host key of an account can use: burst_session_chunks holds them sealed.

// sessionRelay is the relay, nil while boxes send their sessions to PDW themselves or nothing can be sealed.
func sessionRelay(cfg Config) *devbox.SessionRelay {
	if cfg.SecretBox == nil || cfg.DevboxPDWIngest != nil {
		return nil
	}
	return &devbox.SessionRelay{DB: cfg.DB, Box: cfg.SecretBox, Now: cfg.Now}
}

func relayResult(w http.ResponseWriter, v any, err error) {
	var refused *devbox.RelayRefusal
	switch {
	case errors.As(err, &refused):
		workflowMessage(w, refused.Status, refused.Msg)
	case err != nil:
		log.Printf("devbox sessions: %v", err)
		workflowMessage(w, http.StatusInternalServerError, "Could not do that with the session files. Please try again.")
	default:
		writeJSON(w, v)
	}
}

// relayJSON is a relay route that takes JSON of at most limit bytes into a T; off is its answer without a relay.
func relayJSON[T any](a *app, limit int64, off any, do func(r *http.Request, account int64, host string, in T) (any, error)) http.HandlerFunc {
	return a.hostWrite(func(acct accounts.Account, host string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var in T
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(&in); err != nil {
				workflowMessage(w, http.StatusBadRequest, "the request could not be read")
				return
			}
			if a.sessions == nil {
				writeJSON(w, off)
				return
			}
			v, err := do(r, acct.ID, host, in)
			relayResult(w, v, err)
		}
	})
}

// offerSessions is POST /api/devbox-sessions/offer {"files": [{"kind", "path", "bytes", "sha256"}], "others", "never", "counted", "ageMs"}, from a
// devbox: which of its session files to send, and how far the others are.
func (a *app) offerSessions() http.HandlerFunc {
	return relayJSON(a, 8<<20, hostclient.SessionOffer{}, func(r *http.Request, account int64, host string, in hostclient.SessionList) (any, error) {
		return a.sessions.Offer(r.Context(), account, host, in)
	})
}

// collectSessions is POST /api/devbox-sessions/collect {}, from a permanent host: the copies that wait for it.
func (a *app) collectSessions() http.HandlerFunc {
	none := map[string]any{"copies": []hostclient.SessionCopy{}}
	return relayJSON(a, 4<<10, none, func(r *http.Request, account int64, host string, _ struct{}) (any, error) {
		copies, err := a.sessions.Collect(r.Context(), account, host)
		if copies == nil {
			return none, err
		}
		return map[string]any{"copies": copies}, err
	})
}

// sessionCollected is POST /api/devbox-sessions/{id}/collected {"bytes", "sha256"}: the host has that copy
// on disk.
func (a *app) sessionCollected() http.HandlerFunc {
	type have struct {
		Bytes  int64  `json:"bytes"`
		SHA256 string `json:"sha256"`
	}
	return relayJSON(a, 4<<10, struct{}{}, func(r *http.Request, account int64, host string, in have) (any, error) {
		return struct{}{}, a.sessions.Collected(r.Context(), account, host, r.PathValue("id"), in.Bytes, in.SHA256)
	})
}

// storeSession is PUT /api/devbox-sessions, from a devbox, with a session file as its body and what it is
// in X-Session-File (hostclient.SessionFile.Header).
func (a *app) storeSession(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	acct, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	f, err := hostclient.ParseSessionFile(r.Header.Get(hostclient.SessionFileHeader))
	if err != nil {
		workflowMessage(w, http.StatusBadRequest, hostclient.SessionFileHeader+" must say what the file is")
		return
	}
	if a.sessions == nil {
		workflowMessage(w, http.StatusConflict, "this server relays no session files")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), handoverTime)
	defer cancel()
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(handoverTime)) // a stalled upload ends too
	relayResult(w, struct{}{}, a.sessions.Store(ctx, acct.ID, host, f, r.Body))
}

// loadSession is GET /api/devbox-sessions/{id}: that copy, for the host its box's sessions go to.
func (a *app) loadSession(w http.ResponseWriter, r *http.Request) {
	acct, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	if a.sessions == nil {
		workflowMessage(w, http.StatusConflict, "this server relays no session files")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), handoverTime)
	defer cancel()
	c, err := a.sessions.Copy(ctx, acct.ID, host, r.PathValue("id"))
	if err != nil {
		relayResult(w, nil, err)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(handoverTime))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(c.Bytes, 10))
	if err := a.sessions.WriteCopy(ctx, acct.ID, host, c, w); err != nil {
		log.Printf("devbox session copy %s: %v", c.ID, err)
		panic(http.ErrAbortHandler) // cut the answer short: half a file must not look whole
	}
}
