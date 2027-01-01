package web

import (
	"encoding/json"
	"errors"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/boxwire"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// sessionCookie holds a signed-in browser's session token (accounts.Store.StartSession).
const sessionCookie = "intelligence_session"

// pagesDroppedCookie says that a browser has dropped the pages it kept in its HTTP cache (page).
const pagesDroppedCookie = "intelligence_pages"

// viewer is who a request is from: a signed-in account, and what it reads through. Everything
// it reads goes through its own Postgres role, so it sees only its own rows.
type viewer struct {
	acct         accounts.Account
	mcpTokenID   string
	sessionID    string
	device       string
	clientAddr   string
	pool         *pgxpool.Pool   // the account's read-only pool: its pages' or, for a key's or token's SQL, its SQL pool
	reg          *fleet.Registry // reads through pool
	legacyCookie *http.Cookie    // same token and expiry with the current cookie attributes

	sessionExpires  time.Time // of a viewer signed in by the session cookie
	passwordChanged time.Time // of a viewer from a panel address
}

func (v viewer) actor() audit.Actor {
	return audit.Actor{
		Kind:       audit.ActorBrowser,
		ID:         v.acct.Username,
		SessionID:  v.sessionID,
		Device:     v.device,
		ClientAddr: v.clientAddr,
	}
}

// hostCaller is shared by run moves and proposal-only CLI writes. A host key
// identifies its account but never authorizes approval or workflow submission.
func (a *app) hostCaller(w http.ResponseWriter, r *http.Request) (accounts.Account, string, bool) {
	key, _ := bearerOf(r)
	host, acct, err := a.store.HostIdentity(r.Context(), key)
	if err != nil {
		workflowResult(w, "", err)
		return accounts.Account{}, "", false
	}
	if host == "" {
		a.recordRefusal(r, nil, "request.refused", "route", r.Method+" "+r.URL.Path, "bad_host_key")
		workflowMessage(w, http.StatusUnauthorized, "bad or missing host key")
		return accounts.Account{}, "", false
	}
	signedInAs(r, acct.ID)
	actAs(r, acct.ID, audit.Actor{Kind: audit.ActorHostKey, ID: host, ClientAddr: audit.ClientAddr(r)})
	*r = *r.WithContext(workflow.WithCallerAgentID(r.Context(), r.Header.Get(workflow.AgentHeader)))
	return acct, host, true
}

func (a *app) hostWrite(h func(accounts.Account, string) http.HandlerFunc) http.HandlerFunc {
	return a.recordRefused(func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		if !requireJSON(w, r) {
			return
		}
		if acct, host, ok := a.hostCaller(w, r); ok {
			h(acct, host)(w, r)
		}
	})
}

// viewerOf is the account r is signed in as, or accounts.ErrNoSession.
func (a *app) viewerOf(r *http.Request) (viewer, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return viewer{}, accounts.ErrNoSession
	}
	session, err := a.store.Session(r.Context(), c.Value)
	if err != nil {
		return viewer{}, err
	}
	p, err := a.store.Reader(r.Context(), session.Account)
	if err != nil {
		return viewer{}, err
	}
	signedInAs(r, session.Account.ID)
	fromBrowser(r, session.SessionID)
	device := audit.ParseDevice(r.UserAgent())
	if device == "" {
		device = audit.ParseDevice(session.UserAgent)
	}
	clientAddr := audit.ClientAddr(r)
	if clientAddr == "" {
		clientAddr = session.ClientIP
	}
	v := viewer{acct: session.Account, sessionID: session.SessionID, device: device, clientAddr: clientAddr, pool: p, reg: fleet.New(p), sessionExpires: session.ExpiresAt}
	if session.CreatedFromPath == "" && r.Method == http.MethodGet {
		v.legacyCookie = sessionCookieFor(c.Value, session.ExpiresAt)
	}
	return v, nil
}

// framedHere lets only this site's own pages frame w's. A page that sets its own values after it keeps them.
func framedHere(w http.ResponseWriter) {
	setFrameAncestors(w, "'self'")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
}

// page serves h to a signed-in browser, and sends any other to sign in, then back.
func (a *app) page(h func(v viewer) http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		framedHere(w)
		v, err := a.viewerOf(r)
		if errors.Is(err, accounts.ErrNoSession) {
			next := r.URL.Path
			if r.URL.RawQuery != "" {
				next += "?" + r.URL.RawQuery
			}
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, "/login?next="+url.QueryEscape(next), http.StatusSeeOther)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// A page the browser kept would be shown on going back however old it is, with the scripts of
		// today. So none is kept, and those kept from before this was sent are dropped, once.
		w.Header().Set("Cache-Control", "no-store")
		if _, err := r.Cookie(pagesDroppedCookie); err != nil {
			w.Header().Set("Clear-Site-Data", `"cache"`)
			http.SetCookie(w, &http.Cookie{Name: pagesDroppedCookie, Value: "1", Path: "/", MaxAge: 400 * 24 * 60 * 60,
				HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
		}
		if v.legacyCookie != nil {
			// A direct visit can still carry an old Strict cookie. Reissue it
			// with the original expiry so subsequent external links work.
			http.SetCookie(w, v.legacyCookie)
		}
		a.issuePanelProof(w, r, v)
		response := a.answersWithPage(w, r, v)
		h(v)(w, r)
		if navigated(r) {
			a.waits.pingHosts(response, v.acct.ID)
		}
	}
}

// read serves h to a signed-in account, and refuses any other with 401.
func (a *app) read(h func(v viewer) http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, ok := a.signedIn(w, r)
		if ok {
			h(v)(w, r)
		}
	}
}

// readSQL is readOrHost, also accepting a narrow read-only SQL token (isql_) on /api/sql only.
// The token runs queries through the account's own read-only Postgres role (RLS enforced, writes
// refused) and is never accepted by any other route. A session reads only for this site's own pages
// (sameOrigin), and never as a navigation: an answer is data for a script, not a page to open.
// A session's queries are a page's own, so they keep to the pages' pool; a key's or token's use the
// SQL pool, where a heavy one keeps no page waiting.
func (a *app) readSQL(h func(v viewer) http.HandlerFunc) http.HandlerFunc {
	session := a.read(h)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		tok, ok := bearerOf(r)
		if !ok {
			if !sameOrigin(r) || strings.EqualFold(r.Header.Get("Sec-Fetch-Mode"), "navigate") {
				sqlError(w, http.StatusForbidden, "a signed-in session reads SQL only from this site's own pages")
				return
			}
			session(w, r)
			return
		}
		var acct accounts.Account
		if r.Header.Get(boxwire.ReadHeader) != "" {
			account, host, valid := a.hostCaller(w, r)
			if !valid || !a.permitBox(w, r, box.Actor{Account: account.ID, Host: host}) {
				return
			}
			acct = account
		} else if strings.HasPrefix(tok, accounts.SQLReadTokenPrefix) {
			var err error
			acct, _, err = a.store.AuthenticateSQLReadToken(r.Context(), tok)
			if err != nil {
				if errors.Is(err, accounts.ErrNoSession) || errors.Is(err, accounts.ErrKeyRevoked) {
					workflowMessage(w, http.StatusUnauthorized, "bad, expired or revoked SQL token")
					return
				}
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			signedInAs(r, acct.ID)
		} else {
			var hostOK bool
			acct, _, hostOK = a.hostCaller(w, r)
			if !hostOK {
				return
			}
		}
		p, err := a.store.SQLReader(r.Context(), acct)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		h(viewer{acct: acct, pool: p, reg: fleet.New(p)})(w, r)
	}
}

// write serves h to a signed-in account's same-origin JSON request (or bodiless one, for a
// DELETE), and refuses any other. JSON is required because another site cannot send it without
// the server's leave.
func (a *app) write(h func(v viewer) http.HandlerFunc) http.HandlerFunc {
	return a.recordRefused(a.writeBody(h))
}

func (a *app) writeBody(h func(v viewer) http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		v, ok := a.signedIn(w, r)
		if !ok {
			return
		}
		if (r.Method != http.MethodDelete || r.ContentLength > 0) && !requireJSON(w, r) {
			return
		}
		h(v)(w, r)
	}
}

// browserWrite is write for what only the account's owner may change, never a bot, a token or a host
// (the spend limits): the request must come from a page of this site in a browser. It refuses any
// request with an Authorization header, whatever cookie is beside it, and one that does not say
// it is same-origin, which write lets through.
func (a *app) browserWrite(h func(v viewer) http.HandlerFunc) http.HandlerFunc {
	next := a.writeBody(h)
	return a.recordRefused(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "only the account's owner can change this, signed in in a browser: a token or key cannot", http.StatusForbidden)
			return
		}
		site := r.Header.Get("Sec-Fetch-Site")
		if site != "same-origin" && (site != "" || r.Header.Get("Origin") == "") {
			http.Error(w, "change this from a page of this site, in a browser", http.StatusForbidden)
			return
		}
		next(w, r)
	})
}

func (a *app) signedIn(w http.ResponseWriter, r *http.Request) (viewer, bool) {
	v, err := a.viewerOf(r)
	if errors.Is(err, accounts.ErrNoSession) {
		http.Error(w, "sign in first: POST /api/session", http.StatusUnauthorized)
		return v, false
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return v, false
	}
	actAs(r, v.acct.ID, v.actor())
	a.issuePanelProof(w, r, v)
	return v, true
}

// sameOrigin refuses a browser request another origin started, including a sibling site.
// Sec-Fetch-Site, which the browser sets, decides when present: behind a proxy the Host seen here need not be the one the
// browser used. Without it, Origin (if any) must name this host.
func sameOrigin(r *http.Request) bool {
	if s := r.Header.Get("Sec-Fetch-Site"); s != "" {
		return s == "same-origin" || s == "none"
	}
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil {
			return false
		}
		return u.Host != "" && (u.Host == r.Host || u.Host == r.Header.Get("X-Forwarded-Host"))
	}
	return true
}

func sessionCookieFor(token string, expires time.Time) *http.Cookie {
	// Lax sends the cookie on top-level GET navigations, including links in email.
	return &http.Cookie{Name: sessionCookie, Value: token, Path: "/", Expires: expires,
		MaxAge: int(time.Until(expires).Seconds()), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode}
}

func (a *app) startBrowserSession(w http.ResponseWriter, r *http.Request, acct accounts.Account, sourcePath string) bool {
	token, expires, err := a.store.StartSession(r.Context(), acct, accounts.SessionMetadata{
		UserAgent:       r.UserAgent(),
		CreatedFromPath: sourcePath,
		ClientIP:        audit.ClientAddr(r),
	})
	if err != nil {
		accountError(w, err)
		return false
	}
	http.SetCookie(w, sessionCookieFor(token, expires))
	return true
}

func requireJSON(w http.ResponseWriter, r *http.Request) bool {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		if strings.HasPrefix(r.URL.Path, "/api/workflow-api/") || r.URL.Path == "/api/bot-alerts" {
			apiError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		} else {
			http.Error(w, "send JSON", http.StatusUnsupportedMediaType)
		}
		return false
	}
	return true
}

// decode reads a small JSON body into v, answering the request itself when it cannot.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

// accountError answers with err: a person's mistake as 4xx, anything else as 500.
func accountError(w http.ResponseWriter, err error) {
	var bad *accounts.BadInputError
	switch {
	case errors.As(err, &bad):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, accounts.ErrBadCredentials), errors.Is(err, accounts.ErrNoSession):
		http.Error(w, err.Error(), http.StatusUnauthorized)
	case errors.Is(err, accounts.ErrTaken), errors.Is(err, accounts.ErrHostTaken):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, accounts.ErrNoSuchCode), errors.Is(err, accounts.ErrNoSuchEnrollment), errors.Is(err, accounts.ErrNoSuchHost), errors.Is(err, accounts.ErrNoSuchSession):
		http.Error(w, err.Error(), http.StatusNotFound)
	default:
		log.Printf("accounts: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// signUp is POST /api/accounts {"username", "password"}: it makes an account and signs the browser in.
func (a *app) signUp(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if !requireJSON(w, r) {
		return
	}
	var req struct{ Username, Password, Next string }
	if !decode(w, r, &req) {
		return
	}
	ctx := audit.WithActor(r.Context(), audit.Actor{
		Kind:       audit.ActorBrowser,
		ID:         strings.ToLower(strings.TrimSpace(req.Username)),
		Device:     audit.ParseDevice(r.UserAgent()),
		ClientAddr: audit.ClientAddr(r),
	})
	acct, err := a.store.Create(ctx, req.Username, req.Password)
	if err != nil {
		if errors.Is(err, accounts.ErrTaken) {
			a.recordRefusal(r, nil, "account.create", "account", "", "username_taken")
		}
		accountError(w, err)
		return
	}
	if !a.startBrowserSession(w, r, acct, a.sessionSourcePath(req.Next)) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(acct)
}

// signIn is POST /api/session {"username", "password"}.
func (a *app) signIn(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		a.recordRefusal(r, nil, "session.sign_in", "session", "", "cross_site")
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if !requireJSON(w, r) {
		return
	}
	var req struct{ Username, Password, Next string }
	if !decode(w, r, &req) {
		return
	}
	acct, err := a.store.SignIn(r.Context(), req.Username, req.Password, audit.ClientAddr(r))
	if err != nil {
		var wait *accounts.TooManyAttemptsError
		switch {
		case errors.As(err, &wait):
			a.recordRefusedSignIn(r, req.Username, "too_many_attempts", "too_many_attempts")
			w.Header().Set("Retry-After", strconv.Itoa(wait.Seconds()))
			http.Error(w, err.Error(), http.StatusTooManyRequests)
			return
		case errors.Is(err, accounts.ErrBadCredentials):
			a.recordFailedSignIn(r, req.Username)
		}
		accountError(w, err)
		return
	}
	if !a.startBrowserSession(w, r, acct, a.sessionSourcePath(req.Next)) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// signOut is DELETE /api/session.
func (a *app) signOut(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		ctx := audit.WithActor(r.Context(), audit.Actor{
			Kind:       audit.ActorBrowser,
			Device:     audit.ParseDevice(r.UserAgent()),
			ClientAddr: audit.ClientAddr(r),
		})
		if err := a.store.EndSession(ctx, c.Value); err != nil {
			accountError(w, err)
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true,
		SameSite: http.SameSiteLaxMode})
	clearPanelProof(w)
	w.WriteHeader(http.StatusNoContent)
}

// revokeSession is DELETE /api/sessions/{id}: revokes one browser session of the account by its
// non-secret UUID.
func (a *app) revokeSession(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := a.store.RevokeSession(r.Context(), v.acct.ID, id); err != nil {
			if errors.Is(err, accounts.ErrNoSuchSession) {
				a.recordRefusal(r, audit.AccountID(v.acct.ID), "session.revoke", "session", id, "not_found")
			}
			accountError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// changePassword is PUT /api/account/password {"current", "password"}. Every session of the
// account ends; this browser gets a new one.
func (a *app) changePassword(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Current, Password string }
		if !decode(w, r, &req) {
			return
		}
		if err := a.store.ChangePassword(r.Context(), v.acct.ID, req.Current, req.Password); err != nil {
			if errors.Is(err, accounts.ErrBadCredentials) {
				a.recordRefusal(r, audit.AccountID(v.acct.ID), "account.password_change", "account", "", "bad_credentials")
			}
			accountError(w, err)
			return
		}
		clearPanelProof(w)
		if !a.startBrowserSession(w, r, v.acct, "/account") {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// Header.Get cannot distinguish an empty value from absence.
func hasHeader(h http.Header, name string) bool {
	for k := range h {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// panelStream sends signed addresses only to the browser session that opened it.
func (a *app) panelStream(h func(viewer) http.HandlerFunc) http.HandlerFunc {
	read := a.read(h)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if hasHeader(r.Header, "Authorization") {
			http.Error(w, "browser session required", http.StatusUnauthorized)
			return
		}
		read(w, r)
	}
}
