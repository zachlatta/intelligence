package web

import (
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// embedSessionCookie is the HttpOnly, Partitioned, SameSite=None cookie for the
// same-origin approval frame embedded inside an MCP Apps review card (such as T3 Code).
// Its Path is restricted to /embed/ so browsers never attach it to main Intelligence routes,
// and its DB session kind ('embed') is refused by main browser routes even if replayed.
const embedSessionCookie = "intelligence_embed_session"

//go:embed mcpapp/embed_proposal.html
var embedProposalHTML string

//go:embed dist/mcp_embed.js
var mcpEmbedJS []byte

var (
	embedProposalTmpl = template.Must(template.New("embed_proposal.html").Parse(embedProposalHTML))
	mcpEmbedScript    = asset("mcp_embed.js", "text/javascript; charset=utf-8", mcpEmbedJS)
)

// embedOrigin returns the normalized browser-facing origin from PUBLIC_URL when configured,
// or "" when unset or invalid. Without an explicit PUBLIC_URL, the MCP App does not frame
// Intelligence and falls back to opening the review link in the browser.
func embedOrigin(cfg Config) string {
	raw := strings.TrimSpace(cfg.PublicURL)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func embedSessionCookieFor(token string, expires time.Time) *http.Cookie {
	return &http.Cookie{
		Name:        embedSessionCookie,
		Value:       token,
		Path:        "/embed/",
		Expires:     expires,
		MaxAge:      int(time.Until(expires).Seconds()),
		HttpOnly:    true,
		Secure:      true,
		SameSite:    http.SameSiteNoneMode,
		Partitioned: true,
	}
}

func clearEmbedSessionCookie() *http.Cookie {
	return &http.Cookie{
		Name:        embedSessionCookie,
		Path:        "/embed/",
		MaxAge:      -1,
		HttpOnly:    true,
		Secure:      true,
		SameSite:    http.SameSiteNoneMode,
		Partitioned: true,
	}
}

// embedCSRFToken derives a per-session, per-scope CSRF token from the raw embed session
// token. Postgres stores only sha256(sessionToken), so a read-only SQL query (including
// via an MCP token) cannot read or compute this value.
func embedCSRFToken(sessionToken, scope string) string {
	mac := hmac.New(sha256.New, []byte(sessionToken))
	_, _ = mac.Write([]byte("intelligence-embed-csrf:v1:"))
	_, _ = mac.Write([]byte(scope))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func validEmbedCSRF(sessionToken, scope, got string) bool {
	if sessionToken == "" || got == "" {
		return false
	}
	return hmac.Equal([]byte(got), []byte(embedCSRFToken(sessionToken, scope)))
}

func refuseEmbedAuthHeader(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "" {
		http.Error(w, "bearer tokens are not accepted for embedded approval", http.StatusUnauthorized)
		return false
	}
	return true
}

func (a *app) embedViewerOf(r *http.Request) (viewer, string, error) {
	c, err := r.Cookie(embedSessionCookie)
	if err != nil {
		return viewer{}, "", accounts.ErrNoSession
	}
	session, err := a.store.EmbedSession(r.Context(), c.Value)
	if err != nil {
		return viewer{}, "", err
	}
	p, err := a.store.Reader(r.Context(), session.Account)
	if err != nil {
		return viewer{}, "", err
	}
	signedInAs(r, session.Account.ID)
	return viewer{acct: session.Account, pool: p, reg: fleet.New(p)}, c.Value, nil
}

func (a *app) mcpEmbedRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /embed/embed.js", mcpEmbedScript)
	mux.HandleFunc("GET /embed/workflow-proposals/{id}", a.embedProposalPage)
	mux.HandleFunc("POST /embed/api/session", a.embedSignIn)
	mux.HandleFunc("DELETE /embed/api/session", a.embedSignOut)
	mux.HandleFunc("POST /embed/form/session", a.embedFormSignIn)
	mux.HandleFunc("POST /embed/form/signout", a.embedFormSignOut)
	for _, action := range []string{"approve", "reject"} {
		mux.HandleFunc("POST /embed/api/workflow-proposals/{id}/"+action, a.embedDecideProposal(action))
		mux.HandleFunc("POST /embed/form/workflow-proposals/{id}/"+action, a.embedFormDecideProposal(action))
	}
}

func embedFormOriginAllowed(r *http.Request) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/x-www-form-urlencoded" {
		return false
	}
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" && mode != "navigate" {
		return false
	}
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" && dest != "iframe" && dest != "document" {
		return false
	}
	if sameOrigin(r) {
		return true
	}
	// In a nested sandbox without allow-same-origin (e.g. allow-scripts allow-forms),
	// browsers send Origin: null and Sec-Fetch-Site: cross-site on native form posts.
	// Named cross-site origins (e.g. https://evil.example) are always refused.
	return r.Header.Get("Origin") == "null"
}

func normalizeEmbedTheme(raw string) string {
	if raw == "light" || raw == "dark" {
		return raw
	}
	return ""
}

func embedRedirectURL(proposalID, theme string, extra url.Values) string {
	q := url.Values{}
	for k, vals := range extra {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	if t := normalizeEmbedTheme(theme); t != "" {
		q.Set("theme", t)
	}
	path := "/embed/workflow-proposals/" + proposalID
	if enc := q.Encode(); enc != "" {
		return path + "?" + enc
	}
	return path
}

func embedErrorMessage(code string) string {
	switch code {
	case "invalid_credentials":
		return "Invalid username or password."
	case "signin_failed":
		return "Could not sign in. Please try again."
	case "decide_failed":
		return "Could not record decision. The proposal may have changed or expired."
	case "signout_failed":
		return "Could not sign out. Please try again."
	default:
		return ""
	}
}

type embedProposalPageData struct {
	State             string
	Theme             string
	Username          string
	ProposalID        string
	Operation         string
	OperationLabel    string
	WorkflowName      string
	Summary           string
	SummaryBrief      string
	Host              string
	Repo              string
	InputPreview      string
	InputTruncated    bool
	ChangeLabels      []string
	CreateDetails     string
	Status            string
	StartedRunID      string
	Pending           bool
	SecretsConfigured bool
	SecretSlots       []workflow.SecretRequest
	CSRF              string
	LogoutCSRF        string
	Decided           string
	Error             string
}

func embedOperationLabel(op string) string {
	switch op {
	case "run":
		return "Run proposal"
	case "create":
		return "New workflow proposal"
	case "update":
		return "Workflow change proposal"
	case "delete":
		return "Workflow deletion proposal"
	default:
		return "Proposal"
	}
}

func truncateLines(s string, maxLines, maxChars int) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	truncated := false
	lines := strings.Split(s, "\n")
	if len(lines) > maxLines {
		lines = lines[:maxLines]
		truncated = true
	}
	out := strings.Join(lines, "\n")
	if cut, ok := truncateRunes(out, maxChars); ok {
		out = strings.TrimSpace(cut)
		truncated = true
	}
	return out, truncated
}

// truncateRunes cuts s to at most n runes, never inside one, and reports whether it cut.
func truncateRunes(s string, n int) (string, bool) {
	if utf8.RuneCountInString(s) <= n {
		return s, false
	}
	return string([]rune(s)[:n]), true
}

func summaryBrief(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if cut, ok := truncateRunes(s, 120); ok {
		return strings.TrimSpace(cut) + "…"
	}
	return s
}

func (a *app) embedProposalPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; form-action 'self'; base-uri 'none'")
	if !refuseEmbedAuthHeader(w, r) {
		return
	}
	id := r.PathValue("id")
	if !proposalIDRe.MatchString(id) {
		http.Error(w, "invalid proposal id", http.StatusBadRequest)
		return
	}
	theme := normalizeEmbedTheme(r.URL.Query().Get("theme"))
	data := embedProposalPageData{
		State:      "signed-out",
		Theme:      theme,
		ProposalID: id,
		Error:      embedErrorMessage(r.URL.Query().Get("err")),
	}
	v, tok, err := a.embedViewerOf(r)
	if err != nil && !errors.Is(err, accounts.ErrNoSession) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err == nil {
		data.Username = v.acct.Username
		data.LogoutCSRF = embedCSRFToken(tok, "session:logout")
		var (
			inputText                           string
			beforeJSON, proposedJSON, slotsJSON []byte
		)
		qErr := v.pool.QueryRow(r.Context(), `SELECT p.operation, p.effective_status, coalesce(p.started_run_id::text, ''),
				p.summary, p.input, p.host, p.repo,
				coalesce(p.proposed_state->>'name', p.before_state->>'name', w.name, ''),
				p.before_state, p.proposed_state, p.secret_slots
			FROM workflow_proposal_status p
			LEFT JOIN workflows w ON w.id = p.workflow_id
			WHERE p.id = $1`, id).
			Scan(&data.Operation, &data.Status, &data.StartedRunID,
				&data.Summary, &inputText, &data.Host, &data.Repo,
				&data.WorkflowName, &beforeJSON, &proposedJSON, &slotsJSON)
		switch {
		case errors.Is(qErr, pgx.ErrNoRows):
			data.State = "not-found"
		case qErr != nil:
			http.Error(w, qErr.Error(), http.StatusInternalServerError)
			return
		default:
			data.State = "signed-in"
			data.OperationLabel = embedOperationLabel(data.Operation)
			data.SummaryBrief = summaryBrief(data.Summary)
			data.Pending = data.Status == "pending"
			switch r.URL.Query().Get("decided") {
			case "approve":
				if data.Status == "applied" {
					data.Decided = "approve"
				}
			case "reject":
				if data.Status == "rejected" {
					data.Decided = "reject"
				}
			}
			data.SecretsConfigured = a.cfg.SecretBox != nil
			data.CSRF = embedCSRFToken(tok, "proposal:"+id)
			if len(slotsJSON) > 0 {
				_ = json.Unmarshal(slotsJSON, &data.SecretSlots)
			}
			var beforeState, proposedState *workflow.WorkflowState
			if len(beforeJSON) > 0 {
				var s workflow.WorkflowState
				if json.Unmarshal(beforeJSON, &s) == nil {
					beforeState = &s
				}
			}
			if len(proposedJSON) > 0 {
				var s workflow.WorkflowState
				if json.Unmarshal(proposedJSON, &s) == nil {
					proposedState = &s
				}
			}
			switch data.Operation {
			case "run":
				if data.Host == "" && beforeState != nil {
					data.Host = beforeState.Definition.Host
				}
				data.InputPreview, data.InputTruncated = truncateLines(inputText, 10, 800)
			case "update":
				for _, ch := range proposalChanges(beforeState, proposedState) {
					data.ChangeLabels = append(data.ChangeLabels, ch.Label)
				}
			case "create":
				if proposedState != nil {
					var parts []string
					if proposedState.Definition.Host != "" {
						parts = append(parts, "Host: "+proposedState.Definition.Host)
					}
					if proposedState.Definition.Trigger != "" {
						parts = append(parts, "Trigger: "+proposedState.Definition.Trigger)
					}
					if len(proposedState.Definition.Steps) > 0 {
						titles := make([]string, 0, len(proposedState.Definition.Steps))
						for _, st := range proposedState.Definition.Steps {
							titles = append(titles, st.Title)
						}
						parts = append(parts, "Steps: "+strings.Join(titles, " → "))
					}
					data.CreateDetails = strings.Join(parts, " · ")
				}
			}
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = embedProposalTmpl.Execute(w, data)
}

func (a *app) embedSignIn(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !refuseEmbedAuthHeader(w, r) {
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if !requireJSON(w, r) {
		return
	}
	var req struct{ Username, Password string }
	if !decode(w, r, &req) {
		return
	}
	acct, err := a.store.Authenticate(r.Context(), req.Username, req.Password)
	if err != nil {
		accountError(w, err)
		return
	}
	tok, expires, err := a.store.StartEmbedSession(r.Context(), acct, accounts.SessionMetadata{
		UserAgent:       r.UserAgent(),
		CreatedFromPath: "/embed",
	})
	if err != nil {
		accountError(w, err)
		return
	}
	http.SetCookie(w, embedSessionCookieFor(tok, expires))
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) embedSignOut(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !refuseEmbedAuthHeader(w, r) {
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	_, tok, err := a.embedViewerOf(r)
	if errors.Is(err, accounts.ErrNoSession) {
		http.Error(w, "not signed in", http.StatusUnauthorized)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !validEmbedCSRF(tok, "session:logout", r.Header.Get("X-CSRF-Token")) {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	if err := a.store.EndSession(r.Context(), tok); err != nil {
		accountError(w, err)
		return
	}
	http.SetCookie(w, clearEmbedSessionCookie())
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) embedDecideProposal(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !refuseEmbedAuthHeader(w, r) {
			return
		}
		if !sameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		v, tok, err := a.embedViewerOf(r)
		if errors.Is(err, accounts.ErrNoSession) {
			http.Error(w, "sign in first", http.StatusUnauthorized)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !requireJSON(w, r) {
			return
		}
		id := r.PathValue("id")
		if !proposalIDRe.MatchString(id) {
			http.Error(w, "invalid proposal id", http.StatusBadRequest)
			return
		}
		if !validEmbedCSRF(tok, "proposal:"+id, r.Header.Get("X-CSRF-Token")) {
			http.Error(w, "invalid CSRF token", http.StatusForbidden)
			return
		}
		var body decideProposalRequest
		if !decodeJSON(w, r, &body) {
			return
		}
		if err := a.wf.DecideWithSecrets(r.Context(), v.acct.ID, v.acct.Username, id, action, body.Reason, body.Secrets); err != nil {
			workflowError(w, err)
			return
		}
		writeJSON(w, decideProposalResponse{Decision: action})
	}
}

func parseEmbedForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form body", http.StatusBadRequest)
		return false
	}
	return true
}

func (a *app) embedFormSignIn(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !refuseEmbedAuthHeader(w, r) {
		return
	}
	if !embedFormOriginAllowed(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if !parseEmbedForm(w, r) {
		return
	}
	proposalID := r.PostForm.Get("proposal_id")
	if !proposalIDRe.MatchString(proposalID) {
		http.Error(w, "invalid proposal id", http.StatusBadRequest)
		return
	}
	theme := r.PostForm.Get("theme")
	acct, err := a.store.Authenticate(r.Context(), r.PostForm.Get("username"), r.PostForm.Get("password"))
	if err != nil {
		code := "signin_failed"
		if errors.Is(err, accounts.ErrBadCredentials) {
			code = "invalid_credentials"
		}
		http.Redirect(w, r, embedRedirectURL(proposalID, theme, url.Values{"err": {code}}), http.StatusSeeOther)
		return
	}
	tok, expires, err := a.store.StartEmbedSession(r.Context(), acct, accounts.SessionMetadata{
		UserAgent:       r.UserAgent(),
		CreatedFromPath: "/embed",
	})
	if err != nil {
		http.Redirect(w, r, embedRedirectURL(proposalID, theme, url.Values{"err": {"signin_failed"}}), http.StatusSeeOther)
		return
	}
	http.SetCookie(w, embedSessionCookieFor(tok, expires))
	http.Redirect(w, r, embedRedirectURL(proposalID, theme, url.Values{"signed_in": {"1"}}), http.StatusSeeOther)
}

func (a *app) embedFormSignOut(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !refuseEmbedAuthHeader(w, r) {
		return
	}
	if !embedFormOriginAllowed(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if !parseEmbedForm(w, r) {
		return
	}
	proposalID := r.PostForm.Get("proposal_id")
	if !proposalIDRe.MatchString(proposalID) {
		http.Error(w, "invalid proposal id", http.StatusBadRequest)
		return
	}
	theme := r.PostForm.Get("theme")
	_, tok, err := a.embedViewerOf(r)
	if errors.Is(err, accounts.ErrNoSession) {
		http.Error(w, "not signed in", http.StatusUnauthorized)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !validEmbedCSRF(tok, "session:logout", r.PostForm.Get("csrf_token")) {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	if err := a.store.EndSession(r.Context(), tok); err != nil {
		http.Redirect(w, r, embedRedirectURL(proposalID, theme, url.Values{"err": {"signout_failed"}}), http.StatusSeeOther)
		return
	}
	http.SetCookie(w, clearEmbedSessionCookie())
	http.Redirect(w, r, embedRedirectURL(proposalID, theme, nil), http.StatusSeeOther)
}

func (a *app) embedFormDecideProposal(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !refuseEmbedAuthHeader(w, r) {
			return
		}
		if !embedFormOriginAllowed(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		if !parseEmbedForm(w, r) {
			return
		}
		v, tok, err := a.embedViewerOf(r)
		if errors.Is(err, accounts.ErrNoSession) {
			http.Error(w, "sign in first", http.StatusUnauthorized)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		id := r.PathValue("id")
		if !proposalIDRe.MatchString(id) {
			http.Error(w, "invalid proposal id", http.StatusBadRequest)
			return
		}
		if !validEmbedCSRF(tok, "proposal:"+id, r.PostForm.Get("csrf_token")) {
			http.Error(w, "invalid CSRF token", http.StatusForbidden)
			return
		}
		theme := r.PostForm.Get("theme")
		var reason string
		var secrets []workflow.LaunchSecretSubmission
		if action == "reject" {
			reason = strings.TrimSpace(r.PostForm.Get("reason"))
		} else {
			for key, vals := range r.PostForm {
				if !strings.HasPrefix(key, "secret:") || len(vals) == 0 || vals[0] == "" {
					continue
				}
				name := strings.TrimPrefix(key, "secret:")
				if name != "" {
					secrets = append(secrets, workflow.LaunchSecretSubmission{Name: name, Value: vals[0]})
				}
			}
		}
		if err := a.wf.DecideWithSecrets(r.Context(), v.acct.ID, v.acct.Username, id, action, reason, secrets); err != nil {
			http.Redirect(w, r, embedRedirectURL(id, theme, url.Values{"err": {"decide_failed"}}), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, embedRedirectURL(id, theme, url.Values{"decided": {action}}), http.StatusSeeOther)
	}
}
