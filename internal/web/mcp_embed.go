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
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/bot"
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

//go:embed mcpapp/embed_schedule.html
var embedScheduleHTML string

var (
	// Both panels share embed_proposal.html's head and styles ({{template "embedhead"}}).
	embedProposalTmpl = template.Must(template.New("embed_proposal.html").Parse(embedProposalHTML))
	embedScheduleTmpl = template.Must(template.Must(embedProposalTmpl.Clone()).New("embed_schedule.html").Parse(embedScheduleHTML))
	mcpEmbedScript    = asset("mcp_embed.js", "text/javascript; charset=utf-8", mcpEmbedJS)
)

// deriveEmbedSignKey is the key embed links are signed with, from Config.EmbedSigningKey or else a
// database password. Changing the setting or the version in the label ends every link handed out before.
func deriveEmbedSignKey(cfg Config) []byte {
	return deriveServerKey(cfg, "intelligence-mcp-embed-signing-key:v2")
}

// deriveServerKey is the server's key for the one use label names.
func deriveServerKey(cfg Config, label string) []byte {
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
	_, _ = mac.Write([]byte(label))
	return mac.Sum(nil)
}

// What a presigned embed token is for. The scope is part of what is signed, so a proposal's token
// never opens a schedule's panel, nor a schedule's a proposal's (nor either an agent token
// request's, embedScopeAgentToken, or a run's sign-off, embedScopeSignoff).
const (
	embedScopeProposal = "proposal"
	embedScopeSchedule = "schedule"
)

func embedTokenMAC(key []byte, scope string, accountID int64, id string, iatMs, expSec int64) []byte {
	mac := hmac.New(sha256.New, key)
	if scope == embedScopeProposal {
		// Proposal tokens were the first kind, and name no scope.
		_, _ = fmt.Fprintf(mac, "intelligence-embed:v1:%d:%s:%d:%d", accountID, id, iatMs, expSec)
	} else {
		_, _ = fmt.Fprintf(mac, "intelligence-embed:%s:v1:%d:%s:%d:%d", scope, accountID, id, iatMs, expSec)
	}
	return mac.Sum(nil)
}

func (a *app) embedTokenTTL() time.Duration {
	if a.cfg.EmbedTokenTTL > 0 {
		return a.cfg.EmbedTokenTTL
	}
	return defaultEmbedTokenTTL
}

func (a *app) signEmbedToken(scope string, accountID int64, id string) string {
	now := a.cfg.Now()
	iatMs := now.UnixMilli()
	expSec := now.Add(a.embedTokenTTL()).Unix()
	sig := embedTokenMAC(a.embedSignKey, scope, accountID, id, iatMs, expSec)
	return fmt.Sprintf("v1.%d.%d.%d.%s", accountID, iatMs, expSec, base64.RawURLEncoding.EncodeToString(sig))
}

// panelToken binds the caller identifier and kind into the signature. No cookie or MCP credential
// goes in the address. The MCP and Bots keys can be rotated independently.
func (a *app) panelToken(r *http.Request, scope string, account int64, id string) string {
	actor := audit.ActorFrom(r.Context())
	kind, caller, key, ttl := "m1", actor.ID, a.embedSignKey, a.embedTokenTTL()
	if actor.Kind == audit.ActorBrowser && actor.SessionID != "" {
		kind, caller, key, ttl = "b1", actor.SessionID, a.botsSignKey, 24*time.Hour
	} else if actor.Kind != audit.ActorMCP {
		return a.signEmbedToken(scope, account, id)
	}
	now := a.cfg.Now()
	issued, expires := now.UnixMicro(), now.Add(ttl).Unix()
	sig := embedTokenMAC(key, kind+":"+caller+":"+scope, account, id, issued, expires)
	return fmt.Sprintf("%s.%d.%d.%d.%s.%s", kind, account, issued, expires, caller, base64.RawURLEncoding.EncodeToString(sig))
}

func (a *app) embedProposalURL(r *http.Request, accountID int64, proposalID string) string {
	origin := embedOrigin(a.cfg)
	if origin == "" || accountID <= 0 || !proposalIDRe.MatchString(proposalID) {
		return ""
	}
	tok := a.panelToken(r, embedScopeProposal, accountID, proposalID)
	return origin + "/embed/workflow-proposals/" + proposalID + "?token=" + url.QueryEscape(tok)
}

func (a *app) verifyEmbedToken(ctx context.Context, scope, id, token string) (viewer, error) {
	if !proposalIDRe.MatchString(id) || token == "" || len(a.embedSignKey) == 0 {
		return viewer{}, errEmbedTokenInvalid
	}
	parts := strings.Split(token, ".")
	key := a.embedSignKey
	var session, mcp string
	switch {
	case len(parts) == 6 && (parts[0] == "b1" || parts[0] == "m1") && proposalIDRe.MatchString(parts[4]):
		scope = parts[0] + ":" + parts[4] + ":" + scope
		if parts[0] == "b1" {
			session, key = parts[4], a.botsSignKey
		} else {
			mcp = parts[4]
		}
	case len(parts) == 5 && parts[0] == "v1": // existing MCP addresses
	default:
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
	gotSig, err := base64.RawURLEncoding.Strict().DecodeString(parts[len(parts)-1])
	if err != nil || len(gotSig) != sha256.Size {
		return viewer{}, errEmbedTokenInvalid
	}
	wantSig := embedTokenMAC(key, scope, accountID, id, iatMs, expSec)
	if !hmac.Equal(gotSig, wantSig) {
		return viewer{}, errEmbedTokenInvalid
	}
	if a.cfg.Now().Unix() >= expSec {
		return viewer{}, errEmbedTokenExpired
	}
	acct, pwChanged, err := a.store.AccountByID(ctx, accountID)
	if errors.Is(err, accounts.ErrNoSession) {
		return viewer{}, errEmbedTokenInvalid
	}
	if err != nil {
		return viewer{}, err
	}
	issued := time.UnixMicro(iatMs)
	if parts[0] == "v1" {
		issued = time.UnixMilli(iatMs).Add(time.Millisecond - time.Nanosecond)
	}
	if session != "" {
		var live bool
		if err := a.cfg.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM credentials WHERE account_id=$1 AND id=$2 AND kind='session' AND revoked_at IS NULL AND expires_at>$3)`, accountID, session, a.cfg.Now()).Scan(&live); err != nil {
			return viewer{}, err
		}
		if !live {
			return viewer{}, errEmbedTokenExpired
		}
	}
	if pwChanged.After(issued) {
		return viewer{}, errEmbedTokenExpired
	}
	p, err := a.store.Reader(ctx, acct)
	if err != nil {
		return viewer{}, err
	}
	return viewer{acct: acct, sessionID: session, mcpTokenID: mcp, passwordChanged: pwChanged, pool: p, reg: fleet.New(p)}, nil
}

func (a *app) embedViewerFor(r *http.Request, scope, id, token string) (viewer, error) {
	v, err := a.verifyEmbedToken(r.Context(), scope, id, token)
	if err != nil {
		if r.Method == http.MethodPost {
			a.recordRefusal(r, nil, "approval_link.use", "route", r.Method+" "+r.URL.Path, "invalid_link")
		}
		return viewer{}, err
	}
	signedInAs(r, v.acct.ID)
	if v.sessionID != "" && strings.HasPrefix(r.URL.Path, "/embed/api/") {
		return viewer{}, errEmbedTokenInvalid
	}
	actor := anonymousCaller(r)
	actor.Kind, actor.ID, actor.Device = audit.ActorBrowser, v.acct.Username, strings.TrimSpace(actor.Device+" (approval link)")
	actor.Via, actor.SessionID, actor.MCPTokenID = "mcp_card", v.sessionID, v.mcpTokenID
	if v.sessionID != "" {
		actor.Via = audit.ViaBotsChat
	}
	actAs(r, v.acct.ID, actor)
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
	if hasHeader(r.Header, "Authorization") {
		http.Error(w, "bearer tokens are not accepted for embedded approval", http.StatusUnauthorized)
		return false
	}
	return true
}

func (a *app) mcpEmbedRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /embed/embed.js", mcpEmbedScript)
	for _, kind := range []string{"devbox", "standing_input", "run_access"} {
		mux.HandleFunc("GET /embed/"+kind+"/{id}", a.requestPanel(kind))
		mux.HandleFunc("POST /embed/form/"+kind+"/{id}/{action}", a.requestPanel(kind))
	}
	mux.HandleFunc("GET /embed/workflow-proposals/{id}", a.embedProposalPage)
	for _, action := range []string{"approve", "reject"} {
		mux.HandleFunc("POST /embed/api/workflow-proposals/{id}/"+action, a.embedDecideProposal(action))
		mux.HandleFunc("POST /embed/form/workflow-proposals/{id}/"+action, a.embedFormDecideProposal(action))
	}
	mux.HandleFunc("POST /embed/form/workflow-proposals/{id}/undo", a.embedFormDecideProposal("undo"))
	mux.HandleFunc("GET /embed/bot-groups/{id}", a.embedGroup)
	mux.HandleFunc("POST /embed/form/bot-groups/{id}/{action}", a.embedGroup)
	mux.HandleFunc("GET /embed/workflow-schedules/{id}", a.embedSchedulePage)
	mux.HandleFunc("POST /embed/api/workflow-schedules/{id}/approve", a.embedApproveSchedule)
	mux.HandleFunc("POST /embed/form/workflow-schedules/{id}/{action}", a.embedFormApproveSchedule)
	// An agent token request's panel decides only by native form post, like the other panels.
	mux.HandleFunc("GET /embed/agent-tokens/{id}", a.embedAgentTokenPage)
	for _, action := range []string{"approve", "deny", "revoke"} {
		mux.HandleFunc("POST /embed/form/agent-tokens/{id}/"+action, a.embedFormDecideAgentToken(action))
	}
	// A run's sign-off panel decides only by native form: Approve
	// sign-off, or Reply, which never approves. A question's replies, or sends one of its choices.
	mux.HandleFunc("GET /embed/signoffs/{id}", a.embedSignoffPage)
	for _, action := range []string{workflow.SignoffInlineApprove, workflow.SignoffInlineReply} {
		mux.HandleFunc("POST /embed/form/signoffs/{id}/"+action, a.embedFormDecideSignoff(action))
	}
	mux.HandleFunc("POST /embed/form/signoffs/{id}/choice/{key}", a.embedFormDecideSignoff(workflow.SignoffInlineReply))
}

func (a *app) embedFormOriginAllowed(r *http.Request) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/x-www-form-urlencoded" {
		return false
	}
	mode := r.Header.Get("Sec-Fetch-Mode")
	if mode != "" && mode != "navigate" {
		return false
	}
	// Chromium sends Sec-Fetch-Dest: empty (with Sec-Fetch-Mode: navigate) on native form POSTs
	// inside nested iframes such as /embed/agent-tokens/{id} framed inside /bots/{slug}.
	// Scripted fetch()/XHR calls never send Sec-Fetch-Mode: navigate, so they remain refused above.
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" && dest != "iframe" && dest != "document" && !(dest == "empty" && mode == "navigate") {
		return false
	}
	if sameOrigin(r) {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "null" {
		// In a nested sandbox without allow-same-origin (e.g. allow-scripts allow-forms),
		// browsers send Origin: null and Sec-Fetch-Site: cross-site on native form posts.
		return true
	}
	// When an /embed/* panel is nested inside a cross-origin or sandboxed ancestor (or when
	// /bots/{slug} is accessed on a different hostname than PUBLIC_URL), browsers send
	// Sec-Fetch-Site: cross-site (or same-site) from the ancestor chain even though Origin is
	// Intelligence's own origin. Allow only Intelligence's exact origin; refuse all others.
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	normalized := u.Scheme + "://" + u.Host
	if pub := embedOrigin(a.cfg); pub != "" {
		if normalized == pub {
			return true
		}
		if pu, err := url.Parse(pub); err == nil && pu.Host == u.Host {
			return false
		}
	}
	if u.Host == r.Host {
		return true
	}
	if xfh := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); xfh != "" && u.Host == xfh {
		return true
	}
	return false
}

func normalizeEmbedTheme(raw string) string {
	if raw == "light" || raw == "dark" {
		return raw
	}
	return ""
}

// embedRedirectURL is the panel at path ("/embed/workflow-proposals/{id}" or
// "/embed/workflow-schedules/{id}") with its token, theme and extra query.
func embedRedirectURL(path, token, theme string, extra url.Values) string {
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
	if enc := q.Encode(); enc != "" {
		return path + "?" + enc
	}
	return path
}

// keepCompact adds compact=1 to q when the panel that posted r is the compact one (a bot's chat).
func keepCompact(r *http.Request, q url.Values) url.Values {
	if r.PostForm.Get("compact") == "1" {
		q.Set("compact", "1")
	}
	return q
}

func embedErrorMessage(code string) string {
	switch code {
	case "schedule_overlap":
		return "A run of this schedule is still active (overlap skip). Wait for it to finish before trying again. No new run started."
	case "decide_failed":
		return "Could not record decision. The proposal may have changed or expired. Nothing was recorded. Any note you typed was not kept: enter it again."
	case "proposal_changed":
		return "This proposal was edited since you opened it. Review the updated revision above before approving."
	case "schedule_changed":
		return "This schedule changed since you read it. Review it again above, then approve."
	case "approve_failed":
		return "Could not approve. The schedule may have ended or been deleted."
	default:
		return ""
	}
}

type embedProposalPageData struct {
	panelControls
	Compact           bool
	State             string
	Theme             string
	Username          string
	ProposalID        string
	Revision          int
	Operation         string
	OperationLabel    string
	Noun              string // what it is about
	WorkflowName      string
	Summary           string
	Host              string
	Repo              string
	InputPreview      string
	InputTruncated    bool
	ChangeLabels      []string
	BotEffects        []needsYouBotChange
	Reason            string
	AskerLine         string
	Schedule          *scheduleActionReview
	CreateDetails     string
	Items             []proposalItem // of a workflow_update or schedule_update
	ComesBack         []string       // of a bot_unarchive proposal
	StaysEnded        []string
	Post              *bot.PostSnapshot // of a channel_post proposal
	Status            string
	StartedRunID      string
	CanUndo           bool
	Pending           bool
	HostWarning       string
	SecretsConfigured bool
	SecretSlots       []workflow.SecretRequest
	Token             string
	Decided           string
	Error             string
}

func panelCanUndo(operation string) bool {
	return operation != "run" && operation != workflow.ChannelPost && operation != "schedule_run" && operation != "schedule_delete"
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
	case workflow.OpWorkflowUpdate:
		return "Change of several workflows"
	case workflow.OpScheduleUpdate:
		return "Change of several schedules"
	case "bot_create":
		return "New bot proposal"
	case "bot_update":
		return "Bot change proposal"
	case "bot_delete":
		return "Bot deletion proposal"
	case "bot_unarchive":
		return "Bring back an archived bot"
	case workflow.ChannelPost:
		return "Message for Channels"
	case "bot_routine_create":
		return "New routine proposal"
	case "bot_routine_update":
		return "Routine change proposal"
	case "bot_routine_delete":
		return "Routine deletion proposal"
	case "model_group_create":
		return "New model group proposal"
	case "model_group_update":
		return "Model group change proposal"
	case "model_group_delete":
		return "Model group deletion proposal"
	case "plan_update":
		return "Provider plan proposal"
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

// setEmbedPageHeaders are a framed panel's: never cached or referred, scripts and posts only to
// Intelligence itself, and no X-Frame-Options (the MCP App card frames it).
func setEmbedPageHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; form-action 'self'; base-uri 'none'")
}

func (a *app) embedProposalPage(w http.ResponseWriter, r *http.Request) {
	setEmbedPageHeaders(w)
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
		Compact:    r.URL.Query().Get("compact") == "1",
		State:      "invalid",
		Theme:      theme,
		ProposalID: id,
		Error:      embedErrorMessage(r.URL.Query().Get("err")),
	}
	v, err := a.embedViewerFor(r, embedScopeProposal, id, tok)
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
			inputText, botSlug, botName                 string
			askerKind, askerName, askerHost             string
			beforeJSON, proposedJSON, slotsJSON, effRaw []byte
		)
		qErr := v.pool.QueryRow(r.Context(), `SELECT p.operation, p.effective_status, coalesce(p.started_run_id::text, ''),
				p.summary, p.input, p.host, p.repo,
				coalesce(nullif(p.bot_name, ''), p.proposed_state->>'name', p.before_state->>'name', w.name, ''),
				p.bot_slug, p.bot_name,
				p.before_state, p.proposed_state, p.secret_slots, p.revision,
				p.reason, pa.asker_kind, pa.asker_name, pa.asker_host,
				proposal_setting_effects(p.operation, p.before_state, p.proposed_state)
			FROM workflow_proposal_status p
			CROSS JOIN LATERAL proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id) pa
			LEFT JOIN workflows w ON w.id = p.workflow_id
			WHERE p.id = $1`, id).
			Scan(&data.Operation, &data.Status, &data.StartedRunID,
				&data.Summary, &inputText, &data.Host, &data.Repo,
				&data.WorkflowName, &botSlug, &botName, &beforeJSON, &proposedJSON, &slotsJSON, &data.Revision,
				&data.Reason, &askerKind, &askerName, &askerHost, &effRaw)
		switch {
		case errors.Is(qErr, pgx.ErrNoRows):
			data.State = "not-found"
		case qErr != nil:
			http.Error(w, qErr.Error(), http.StatusInternalServerError)
			return
		default:
			switch askerKind {
			case "bot":
				data.AskerLine = "Asked by " + askerName
			case "run":
				data.AskerLine = "Asked by run: " + askerName
			case "agent":
				data.AskerLine = "Asked by " + askerName
				if askerHost != "" {
					data.AskerLine += " · " + askerHost
				}
			case "claimed":
				data.AskerLine = "Claimed asker (not verified): " + askerName
				if askerHost != "" {
					data.AskerLine += " · " + askerHost
				}
			default:
				data.AskerLine = "The asker did not say who it is"
				if askerHost != "" {
					data.AskerLine += " · " + askerHost
				}
			}
			if len(effRaw) > 0 && string(effRaw) != "[]" {
				if err := json.Unmarshal(effRaw, &data.BotEffects); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			}
			data.State = "ready"
			data.OperationLabel = embedOperationLabel(data.Operation)
			data.Pending = data.Status == "pending"
			data.CanUndo = v.sessionID != "" && data.Status == "applied" && panelCanUndo(data.Operation)
			var decisions []string
			switch {
			case data.CanUndo:
				decisions = []string{"undo"}
			case data.Pending:
				decisions = []string{"approve", "reject"}
			}
			data.panelControls = a.controls(r, v, "workflow-proposals", id, strconv.Itoa(data.Revision), decisions...)
			if len(decisions) > 0 && !data.NeedsProof {
				data.Token = tok
			}
			switch r.URL.Query().Get("decided") {
			case "undo":
				if data.Status == "undone" {
					data.Decided = "undo"
				}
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
			data.Noun = workflow.ProposalNoun(data.Operation)
			if data.Operation == workflow.ChannelPost {
				data.Post = &bot.PostSnapshot{}
				if err := json.Unmarshal(proposedJSON, data.Post); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				data.WorkflowName = "#" + data.Post.Channel
				break
			}
			if workflow.IsScheduleAction(data.Operation) {
				review, err := reviewScheduleAction(data.Operation, beforeJSON, proposedJSON)
				if err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				data.Schedule = review
				data.OperationLabel = review.Title + " · schedule"
				data.AskerLine = "Asked by " + review.AskedBy
				if askerHost != "" {
					data.AskerLine += " · " + askerHost
				}
				break
			}
			if workflow.IsSettingsOperation(data.Operation) {
				break // its changes (BotEffects) say it all
			}
			if workflow.IsBotOperation(data.Operation) {
				if botSlug != "" && data.WorkflowName != "" {
					data.WorkflowName = data.WorkflowName + " (" + botSlug + ")"
				} else if botSlug != "" {
					data.WorkflowName = botSlug
				}
				if workflow.IsRoutineOperation(data.Operation) {
					var was, will map[string]any
					if err := errors.Join(json.Unmarshal(beforeJSON, &was), json.Unmarshal(proposedJSON, &will)); err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					data.WorkflowName += ": " + routineName(was, will)
					break
				}
				var beforeBot, proposedBot *bot.BotSnapshot
				if len(beforeJSON) > 0 && string(beforeJSON) != "null" {
					var s bot.BotSnapshot
					if json.Unmarshal(beforeJSON, &s) == nil {
						beforeBot = &s
					}
				}
				if len(proposedJSON) > 0 && string(proposedJSON) != "null" {
					var s bot.BotSnapshot
					if json.Unmarshal(proposedJSON, &s) == nil {
						proposedBot = &s
					}
				}
				switch data.Operation {
				case "bot_update":
					for _, ch := range botProposalChanges(beforeBot, proposedBot) {
						data.ChangeLabels = append(data.ChangeLabels, ch.Label)
					}
				case "bot_create":
					if proposedBot != nil {
						var parts []string
						if proposedBot.PreferModel {
							parts = append(parts, "Model: "+proposedBot.Provider+"/"+proposedBot.Model, "Backup model group: "+proposedBot.ModelGroup)
						} else if proposedBot.ModelGroup != "" {
							parts = append(parts, "Model group: "+proposedBot.ModelGroup)
						} else if proposedBot.Provider != "" && proposedBot.Model != "" {
							parts = append(parts, "Model: "+proposedBot.Provider+"/"+proposedBot.Model)
						}
						if proposedBot.Runtime != "" {
							parts = append(parts, "Runtime: "+proposedBot.Runtime)
						}
						if proposedBot.Primary {
							parts = append(parts, "Primary bot")
						}
						if proposedBot.OwnerMain {
							parts = append(parts, "Main chat: only you and the bot")
						} else {
							parts = append(parts, "Main chat: everyone")
						}
						data.CreateDetails = strings.Join(parts, " · ")
					}
				case "bot_delete":
					if beforeBot != nil {
						data.CreateDetails = "Archives bot " + beforeBot.Slug + " and ends its active turns and routines."
					}
				case "bot_unarchive":
					if proposedBot != nil {
						data.ComesBack, data.StaysEnded = proposedBot.ComesBack, proposedBot.StaysEnded
					}
				}
				break
			}
			if workflow.IsGroupOperation(data.Operation) {
				if _, data.Items, err = groupProposalItems(data.Operation, beforeJSON, proposedJSON); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				break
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
				data.HostWarning = a.proposalHostWarning(r.Context(), workflow.ProposalRequest{Operation: data.Operation, Host: data.Host})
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
					if proposedState.Definition.Resources != nil {
						parts = append(parts, "Container: "+proposedState.Definition.ResourcesText())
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

// A signed external link identifies a proposal, but only the owner decides a schedule
// action. Bots already checked its browser session and single-use form proof.
func (a *app) confirmScheduleDecision(w http.ResponseWriter, r *http.Request, v viewer, id string) bool {
	if v.sessionID != "" {
		return true
	}
	var op string
	if err := a.cfg.DB.QueryRow(r.Context(), "SELECT operation FROM workflow_proposals WHERE account_id=$1 AND id=$2", v.acct.ID, id).Scan(&op); err != nil {
		http.Error(w, "Could not find this proposal.", http.StatusNotFound)
		return false
	}
	if !workflow.IsScheduleAction(op) {
		return true
	}
	password := r.PostForm.Get("password")
	if password == "" || strings.Contains(r.PostForm.Get("reason"), password) {
		http.Error(w, "Confirm with your password in the schedule review panel.", http.StatusForbidden)
		return false
	}
	return a.confirmPassword(w, r, v.acct.ID, v.acct.Username, password, "workflow_proposal.confirm", "workflow_proposal", id)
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
		v, err := a.embedViewerFor(r, embedScopeProposal, id, r.Header.Get(embedTokenHeader))
		if err != nil {
			writeEmbedTokenError(w, err)
			return
		}
		var body decideProposalRequest
		if !decodePanelJSON(w, r, &body) {
			return
		}
		if body.Revision <= 0 {
			http.Error(w, "revision required", http.StatusConflict)
			return
		}
		if !a.confirmScheduleDecision(w, r, v, id) {
			return
		}
		if err := a.decideShownProposal(r, v, id, action, body); err != nil {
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
	if !panelFields(r) {
		http.Error(w, "This panel does not recognize a field. Review the request again.", http.StatusBadRequest)
		return false
	}
	return true
}

func decodePanelJSON(w http.ResponseWriter, r *http.Request, body any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWorkflow))
	dec.DisallowUnknownFields()
	if dec.Decode(body) != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "expected one decision with known fields", http.StatusBadRequest)
		return false
	}
	return true
}

// formLines is a posted text area's text with the LF line ends it was typed with: a browser posts CRLF.
func formLines(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// embedFormSecrets is the secret fields filled in on a posted panel form: secret:<name> is a value.
func embedFormSecrets(r *http.Request) []workflow.LaunchSecretSubmission {
	var out []workflow.LaunchSecretSubmission
	for key, vals := range r.PostForm {
		name, ok := strings.CutPrefix(key, "secret:")
		if ok && name != "" && len(vals) > 0 && vals[0] != "" {
			out = append(out, workflow.LaunchSecretSubmission{Name: name, Value: formLines(vals[0])})
		}
	}
	return out
}

func (a *app) embedFormDecideProposal(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !refuseEmbedAuthHeader(w, r) {
			return
		}
		if !a.embedFormOriginAllowed(r) {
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
		v, err := a.embedViewerFor(r, embedScopeProposal, id, tok)
		if err != nil {
			writeEmbedTokenError(w, err)
			return
		}
		theme := r.PostForm.Get("theme")
		if action == "undo" && v.sessionID == "" {
			http.Error(w, "undo requires Bots", http.StatusForbidden)
			return
		}
		if !a.usePanelAction(w, r, v, "workflow-proposals", id, r.PostForm.Get("revision"), action) {
			return
		}
		rev, err := strconv.Atoi(r.PostForm.Get("revision"))
		if err != nil || rev <= 0 {
			panelConflict(w, r)
			return
		}
		body := decideProposalRequest{Revision: rev, Reason: strings.TrimSpace(r.PostForm.Get("reason")), Secrets: embedFormSecrets(r), AcceptNoLogins: r.PostForm.Get("acceptNoLogins") == "true"}
		if !a.confirmScheduleDecision(w, r, v, id) {
			return
		}
		if err := a.decideShownProposal(r, v, id, action, body); err != nil {
			var ref *workflow.Refusal
			errCode := "decide_failed"
			if errors.As(err, &ref) && ref.Conflict {
				if !ref.ScheduleOverlap {
					panelConflict(w, r)
					return
				}
				// Keep user input and internal errors out of redirect URLs.
				errCode = "schedule_overlap"
			}
			http.Redirect(w, r, embedRedirectURL("/embed/workflow-proposals/"+id, tok, theme, keepCompact(r, url.Values{"err": {errCode}})), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, embedRedirectURL("/embed/workflow-proposals/"+id, tok, theme, keepCompact(r, url.Values{"decided": {action}})), http.StatusSeeOther)
	}
}
