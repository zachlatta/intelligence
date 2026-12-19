package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Presigned MCP App embed tokens authenticate the framed /embed/workflow-proposals/{id} panel
// without cookies or embedded logins (third-party and partitioned cookies are dropped in
// sandboxed MCP App hosts). Each token is HMAC-SHA256 signed with a server-only key, scoped to
// one account and one proposal UUID, expires after defaultEmbedTokenTTL (24h), and is
// invalidated if the account's password changes.

const (
	defaultEmbedTokenTTL = 24 * time.Hour
	embedTokenHeader     = "X-Embed-Token"
)

var (
	errEmbedTokenInvalid = errors.New("invalid embed token")
	errEmbedTokenExpired = errors.New("expired embed token")
)

//go:embed mcpapp/embed_proposal.html
var embedProposalHTML string

//go:embed dist/mcp_embed.js
var mcpEmbedJS []byte

var (
	embedProposalTmpl = template.Must(template.New("embed_proposal.html").Parse(embedProposalHTML))
	mcpEmbedScript    = asset("mcp_embed.js", "text/javascript; charset=utf-8", mcpEmbedJS)
)

func deriveEmbedSignKey(cfg Config) []byte {
	var seed []byte
	switch {
	case len(cfg.EmbedSigningKey) > 0:
		seed = cfg.EmbedSigningKey
	case cfg.Readonly != nil && cfg.Readonly.Config() != nil && cfg.Readonly.Config().ConnConfig != nil && cfg.Readonly.Config().ConnConfig.Password != "":
		seed = []byte(cfg.Readonly.Config().ConnConfig.Password)
	case cfg.DB != nil && cfg.DB.Config() != nil && cfg.DB.Config().ConnConfig != nil && cfg.DB.Config().ConnConfig.Password != "":
		seed = []byte(cfg.DB.Config().ConnConfig.Password)
	default:
		seed = make([]byte, 32)
		_, _ = rand.Read(seed)
	}
	mac := hmac.New(sha256.New, seed)
	_, _ = mac.Write([]byte("intelligence-mcp-embed-signing-key:v1"))
	return mac.Sum(nil)
}

func embedTokenMAC(key []byte, accountID int64, proposalID string, iatMs, expSec int64) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "intelligence-embed:v1:%d:%s:%d:%d", accountID, proposalID, iatMs, expSec)
	return mac.Sum(nil)
}

func (a *app) embedTokenTTL() time.Duration {
	if a.cfg.EmbedTokenTTL > 0 {
		return a.cfg.EmbedTokenTTL
	}
	return defaultEmbedTokenTTL
}

func (a *app) signEmbedToken(accountID int64, proposalID string) string {
	now := a.cfg.Now()
	iatMs := now.UnixMilli()
	expSec := now.Add(a.embedTokenTTL()).Unix()
	sig := embedTokenMAC(a.embedSignKey, accountID, proposalID, iatMs, expSec)
	return fmt.Sprintf("v1.%d.%d.%d.%s", accountID, iatMs, expSec, base64.RawURLEncoding.EncodeToString(sig))
}

func (a *app) embedProposalURL(accountID int64, proposalID string) string {
	origin := embedOrigin(a.cfg)
	if origin == "" || accountID <= 0 || !proposalIDRe.MatchString(proposalID) {
		return ""
	}
	tok := a.signEmbedToken(accountID, proposalID)
	return origin + "/embed/workflow-proposals/" + proposalID + "?token=" + url.QueryEscape(tok)
}

func (a *app) verifyEmbedToken(ctx context.Context, proposalID, token string) (viewer, error) {
	if !proposalIDRe.MatchString(proposalID) || token == "" || len(a.embedSignKey) == 0 {
		return viewer{}, errEmbedTokenInvalid
	}
	parts := strings.Split(token, ".")
	if len(parts) != 5 || parts[0] != "v1" {
		return viewer{}, errEmbedTokenInvalid
	}
	accountID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || accountID <= 0 {
		return viewer{}, errEmbedTokenInvalid
	}
	iatMs, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || iatMs <= 0 {
		return viewer{}, errEmbedTokenInvalid
	}
	expSec, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil || expSec <= 0 {
		return viewer{}, errEmbedTokenInvalid
	}
	gotSig, err := base64.RawURLEncoding.Strict().DecodeString(parts[4])
	if err != nil || len(gotSig) != sha256.Size {
		return viewer{}, errEmbedTokenInvalid
	}
	wantSig := embedTokenMAC(a.embedSignKey, accountID, proposalID, iatMs, expSec)
	if !hmac.Equal(gotSig, wantSig) {
		return viewer{}, errEmbedTokenInvalid
	}
	if a.cfg.Now().Unix() > expSec {
		return viewer{}, errEmbedTokenExpired
	}
	acct, pwChanged, err := a.store.AccountByID(ctx, accountID)
	if errors.Is(err, accounts.ErrNoSession) {
		return viewer{}, errEmbedTokenInvalid
	}
	if err != nil {
		return viewer{}, err
	}
	if pwChanged.UnixMilli() > iatMs {
		return viewer{}, errEmbedTokenExpired
	}
	p, err := a.store.Reader(ctx, acct)
	if err != nil {
		return viewer{}, err
	}
	return viewer{acct: acct, pool: p, reg: fleet.New(p)}, nil
}

func (a *app) embedViewerFor(r *http.Request, proposalID, token string) (viewer, error) {
	v, err := a.verifyEmbedToken(r.Context(), proposalID, token)
	if err != nil {
		return viewer{}, err
	}
	signedInAs(r, v.acct.ID)
	return v, nil
}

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

func refuseEmbedAuthHeader(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "" {
		http.Error(w, "bearer tokens are not accepted for embedded approval", http.StatusUnauthorized)
		return false
	}
	return true
}

func (a *app) mcpEmbedRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /embed/embed.js", mcpEmbedScript)
	mux.HandleFunc("GET /embed/workflow-proposals/{id}", a.embedProposalPage)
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

func embedRedirectURL(proposalID, token, theme string, extra url.Values) string {
	q := url.Values{}
	for k, vals := range extra {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	if token != "" {
		q.Set("token", token)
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
	case "decide_failed":
		return "Could not record decision. The proposal may have changed or expired."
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
	Token             string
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
	tok := r.URL.Query().Get("token")
	data := embedProposalPageData{
		State:      "invalid",
		Theme:      theme,
		ProposalID: id,
		Error:      embedErrorMessage(r.URL.Query().Get("err")),
	}
	v, err := a.embedViewerFor(r, id, tok)
	switch {
	case errors.Is(err, errEmbedTokenExpired):
		data.State = "expired"
	case errors.Is(err, errEmbedTokenInvalid):
		data.State = "invalid"
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	default:
		data.Username = v.acct.Username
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
			data.State = "ready"
			data.OperationLabel = embedOperationLabel(data.Operation)
			data.Pending = data.Status == "pending"
			if data.Pending {
				data.Token = tok
			}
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

func writeEmbedTokenError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errEmbedTokenExpired):
		http.Error(w, "approval link expired; use Open in Intelligence", http.StatusUnauthorized)
	case errors.Is(err, errEmbedTokenInvalid):
		http.Error(w, "invalid or missing embed token", http.StatusUnauthorized)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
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
		if !requireJSON(w, r) {
			return
		}
		id := r.PathValue("id")
		if !proposalIDRe.MatchString(id) {
			http.Error(w, "invalid proposal id", http.StatusBadRequest)
			return
		}
		v, err := a.embedViewerFor(r, id, r.Header.Get(embedTokenHeader))
		if err != nil {
			writeEmbedTokenError(w, err)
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
		id := r.PathValue("id")
		if !proposalIDRe.MatchString(id) {
			http.Error(w, "invalid proposal id", http.StatusBadRequest)
			return
		}
		tok := r.PostForm.Get("token")
		v, err := a.embedViewerFor(r, id, tok)
		if err != nil {
			writeEmbedTokenError(w, err)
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
			http.Redirect(w, r, embedRedirectURL(id, tok, theme, url.Values{"err": {"decide_failed"}}), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, embedRedirectURL(id, tok, theme, url.Values{"decided": {action}}), http.StatusSeeOther)
	}
}
