package secretbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// The pdw engine mints one PDW child token per run credential with PDW's delegated issuer
// (POST /api/tokens/children, PDW's docs/agents/access-tokens.md, "Delegated issuer"), holds it
// in memory only, and hands it to the gateway's /pdw/ route over the socket, so the token never
// enters a container. The issuer token is the account's sealed root PDWRootName (put-root), and
// PDW enforces every limit on what it mints: agent scope, TTL and idle caps, the name prefix,
// at most 200 live children, and only the principals Zach let the issuer assert.
//
// A child is minted lazily, on the run's first PDW call: scope agent, TTL the run credential's
// remaining life or PDWMaxTTL if sooner, idle PDWIdle, named intelligence-run-<run>-<generation>,
// labelled with the run, its workflow and its host, and asserting workflow:<id> (dropped when PDW
// says the issuer may not assert it: the child then works as a plain agent token, its proposals
// reviewed). It is replaced before it would expire or idle out, and at once when the gateway
// reports PDW refused it, so an agent never sees an expiry. Every child is a derived_credentials
// row (kind pdw_token, upstream_ref PDW's token id); a replaced child, an expired one and every
// child of a revoked run credential is revoked through the issuer by the sweep, with backoff on
// failure until it would have expired anyway.
const (
	// PDWRootName is the sealed root that holds the account's PDW issuer token.
	PDWRootName = "pdw_issuer"
	// PDWChildPrefix starts every child's name; PDW refuses any other.
	PDWChildPrefix = "intelligence-run-"
	// PDWMaxTTL caps a child's life; the run credential's hard expiry caps it further.
	PDWMaxTTL = 8 * time.Hour
	// PDWIdle is a child's idle timeout in PDW.
	PDWIdle = 30 * time.Minute

	pdwRefreshBefore = 10 * time.Minute // replace a child this close to its end
	pdwIdleMargin    = 5 * time.Minute  // PDW records use at most once a minute: replace well before
	pdwMinTTL        = time.Minute      // a run credential closer to its end gets no new child
	pdwIssuerClient  = "intelligence-secret-broker"
	pdwChildrenPath  = "/api/tokens/children"
	pdwRetryFirst    = 30 * time.Second
	pdwRetryMax      = 10 * time.Minute
)

// ErrPDW is PDW's issuer API refusing or failing. Its message is PDW's, never a token.
var ErrPDW = errors.New("PDW's issuer API failed")

type pdwError struct {
	status int
	msg    string
}

func (e *pdwError) Error() string {
	if e.msg == "" {
		return fmt.Sprintf("%v: status %d", ErrPDW, e.status)
	}
	return fmt.Sprintf("%v: status %d: %s", ErrPDW, e.status, e.msg)
}

func (e *pdwError) Unwrap() error { return ErrPDW }

// PDWConfig is where the pdw engine reaches PDW: BROKER_PDW_URL, PDW's HTTPS origin.
type PDWConfig struct {
	URL  string
	HTTP *http.Client
}

// parsePDWURL is PDW's origin: https, or http on loopback (a local PDW), with no path, query or
// credentials.
func parsePDWURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	bad := errors.New("BROKER_PDW_URL must be PDW's origin, like https://pdw.example.com")
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", bad
	}
	switch u.Scheme {
	case "https":
	case "http":
		ip := net.ParseIP(u.Hostname())
		if u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", errors.New("BROKER_PDW_URL must be https (http only on loopback)")
		}
	default:
		return "", bad
	}
	return u.Scheme + "://" + u.Host, nil
}

// PDWEngine mints, holds and revokes PDW child tokens. Children live in memory only: a broker that
// restarts mints new ones and revokes the ones it no longer holds.
type PDWEngine struct {
	base string
	http *http.Client

	mu    sync.Mutex
	slots map[string]*pdwSlot  // by run credential id
	retry map[string]*pdwRetry // failed revocations, by derived credential id
}

type pdwSlot struct {
	mint sync.Mutex // one mint at a time per run credential
	held *pdwHeld   // under PDWEngine.mu
}

type pdwHeld struct {
	credID, tokenID, clientName string
	token                       Value
	expires, lastUsed, written  time.Time
}

type pdwRetry struct {
	next  time.Time
	tries int
	last  string
}

// NewPDWEngine is the pdw engine against PDW at c.URL.
func NewPDWEngine(c PDWConfig) *PDWEngine {
	h := c.HTTP
	if h == nil {
		h = &http.Client{Timeout: 30 * time.Second}
	}
	return &PDWEngine{base: strings.TrimRight(c.URL, "/"), http: h, slots: map[string]*pdwSlot{}, retry: map[string]*pdwRetry{}}
}

func (e *PDWEngine) slot(rootID string) *pdwSlot {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.slots[rootID]
	if s == nil {
		s = &pdwSlot{}
		e.slots[rootID] = s
	}
	return s
}

func (e *PDWEngine) heldIn(s *pdwSlot) *pdwHeld {
	e.mu.Lock()
	defer e.mu.Unlock()
	return s.held
}

func (e *PDWEngine) hold(s *pdwSlot, h *pdwHeld) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s.held = h
}

// forget drops a child the broker no longer hands out, and the run credential's slot when the
// credential is gone.
func (e *PDWEngine) forget(rootID, credID string, rootGone bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if s := e.slots[rootID]; s != nil && s.held != nil && s.held.credID == credID {
		s.held = nil
	}
	if rootGone {
		delete(e.slots, rootID)
	}
}

// touch records a use and reports whether last_used_at is due a write (once a minute).
func (e *PDWEngine) touch(h *pdwHeld, now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	h.lastUsed = now
	if now.Sub(h.written) < time.Minute {
		return false
	}
	h.written = now
	return true
}

func (e *PDWEngine) due(credID string, now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.retry[credID]
	return r == nil || !now.Before(r.next)
}

func (e *PDWEngine) failed(credID string, now time.Time, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.retry[credID]
	if r == nil {
		r = &pdwRetry{}
		e.retry[credID] = r
	}
	wait := pdwRetryFirst << min(r.tries, 10)
	r.tries++
	r.next, r.last = now.Add(min(wait, pdwRetryMax)), err.Error()
}

func (e *PDWEngine) settled(credID string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	last := ""
	if r := e.retry[credID]; r != nil {
		last = r.last
	}
	delete(e.retry, credID)
	return last
}

// pdwChildRequest is POST /api/tokens/children's body, exactly: PDW refuses unknown fields.
type pdwChildRequest struct {
	Name            string            `json:"name"`
	Scope           string            `json:"scope"`
	TTL             string            `json:"ttl"`
	IdleTimeout     string            `json:"idle_timeout"`
	ParentPrincipal string            `json:"parent_principal,omitempty"`
	Labels          map[string]string `json:"labels"`
}

type pdwChild struct {
	ID        string
	Token     Value
	ExpiresAt time.Time
}

func (e *PDWEngine) call(ctx context.Context, issuer Value, method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	// PDW's static bearer is "<client>:<token>"; the client names the caller in PDW's logs.
	req.Header.Set("Authorization", "Bearer "+pdwIssuerClient+":"+issuer.Reveal())
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL is PDW's origin and path; the error is enough without it
		}
		return 0, nil, fmt.Errorf("%w: %v", ErrPDW, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: reading the response: %v", ErrPDW, err)
	}
	return resp.StatusCode, out, nil
}

// pdwMessage is PDW's plain-text error, one line, when it carries nothing like a credential.
func pdwMessage(body []byte, issuer Value) string {
	msg, _, _ := strings.Cut(strings.TrimSpace(string(body)), "\n")
	if len(msg) > 300 {
		msg = msg[:300]
	}
	if msg == "" || agenttext.Validate(msg) != nil || strings.Contains(msg, issuer.Reveal()) {
		return ""
	}
	return msg
}

func (e *PDWEngine) mintChild(ctx context.Context, issuer Value, req pdwChildRequest) (pdwChild, error) {
	status, body, err := e.call(ctx, issuer, http.MethodPost, pdwChildrenPath, req)
	if err != nil {
		return pdwChild{}, err
	}
	if status != http.StatusCreated {
		return pdwChild{}, &pdwError{status: status, msg: pdwMessage(body, issuer)}
	}
	var out struct {
		Token string `json:"token"`
		Info  struct {
			ID        string     `json:"id"`
			ExpiresAt *time.Time `json:"expires_at"`
		} `json:"info"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" || out.Info.ID == "" || len(out.Info.ID) > 128 {
		return pdwChild{}, &pdwError{status: status, msg: "the mint response has no token or id"}
	}
	c := pdwChild{ID: out.Info.ID, Token: Value{s: out.Token}}
	if out.Info.ExpiresAt != nil {
		c.ExpiresAt = *out.Info.ExpiresAt
	}
	return c, nil
}

// errPDWNoChild is PDW's 404: the issuer has no such child (one minted by an earlier issuer, which
// took its children with it when it was revoked).
var errPDWNoChild = &pdwError{status: http.StatusNotFound, msg: "the issuer has no such child"}

func (e *PDWEngine) revokeChild(ctx context.Context, issuer Value, id string) error {
	status, body, err := e.call(ctx, issuer, http.MethodDelete, pdwChildrenPath+"/"+url.PathEscape(id), nil)
	switch {
	case err != nil:
		return err
	case status == http.StatusOK || status == http.StatusNoContent:
		return nil
	case status == http.StatusNotFound:
		return errPDWNoChild
	}
	return &pdwError{status: status, msg: pdwMessage(body, issuer)}
}

// PDWRequest is the gateway's request for the PDW token of the run behind a gateway token, for one
// request on its /pdw/ route: Method and Path are the request's, as PDW will see them (the path
// after /pdw, unescaped: /api/tools/sql). Host is the gateway token's source host, as the gateway
// saw it. Rejected names the derived credential PDW just refused (401): the broker replaces it,
// and the gateway retries with the new token.
type PDWRequest struct {
	GatewayToken string `json:"gateway_token"`
	Host         string `json:"host"`
	Method       string `json:"method"`
	Path         string `json:"path"`
	Rejected     string `json:"rejected_credential_id,omitempty"`
}

// PDWToken is a run's PDW child token for the gateway to inject. Keep Token in memory only.
type PDWToken struct {
	Token      Value  `json:"-"`
	ClientName string `json:"client_name"`
	BaseURL    string `json:"base_url"` // PDW's origin
	Access     string `json:"access"`   // read or write: the route must refuse what PDWAllows refuses
	// Capabilities is a bot turn's capability profile (Access "capabilities"): the route must
	// refuse what PDWAllowsCapabilities refuses. Nil for a workflow run.
	Capabilities []string  `json:"capabilities,omitempty"`
	CredentialID string    `json:"derived_credential_id"`
	TokenID      string    `json:"token_id"` // PDW's id for the child
	ExpiresAt    time.Time `json:"expires_at"`
}

// Authorization is the header the gateway sends PDW in place of the container's: PDW's static
// bearer, "<client>:<token>".
func (t PDWToken) Authorization() string {
	return "Bearer " + t.ClientName + ":" + t.Token.Reveal()
}

// pdwReadTools are PDW's tools that read and write nothing (PDW's app/internal/server
// tools_readonly.go, tools_readme.go, tools_scripts.go, tools_objects.go, the feed's reads and
// propose_mutation_help). Read access reaches only these; a tool PDW adds later is refused until
// it is listed here. PDW also proxies its connections' tools as <connection>__<tool>; read access
// reaches only the few named below, each a read, never connection_call or any other connection
// tool: the skills library's reads (an agent's startup reads its skills this way) and
// Intelligence's reads, in its guide's order: readme (the SQL guide), schema_overview and
// describe_table (fixed catalog queries), then query, all run as Intelligence's read-only role
// (internal/web/mcp.go). Its other tools (proposals, model picks, workflow inputs, the show_
// cards) are refused. Each name is exact: no prefix reaches anything.
var pdwReadTools = []string{
	"connections", "context", "describe_table", "feed_events", "feed_get", "feed_history", "feed_list",
	"feed_stats", "get_object", "propose_mutation_help", "query", "readme", "run", "schema_overview",
	"search", "sql",
	"skills__skill_read", "skills__skill_file", "skills__skill_search", "skills__skill_list",
	"intelligence__readme", "intelligence__schema_overview", "intelligence__describe_table", "intelligence__query",
}

var pdwToolRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// PDW capabilities (README, Secret broker (V2), PDW capabilities) are composable profiles of PDW
// tools, for a principal that must reach less than write (every tool) but more than read: a bot
// (bots.pdw_capabilities). Each capability names its tools exactly, like pdwReadTools: no prefix
// reaches anything, and a tool PDW adds later is refused until a capability lists it. An unknown
// capability reaches nothing. skills_write, the fleet-wide shared skill library's writes, is in
// no default and reaches nothing unless it is granted on its own.
const (
	CapPDWRead            = "pdw_read"             // PDW's own read tools and Intelligence's read tools
	CapSkillsRead         = "skills_read"          // the shared skill library's reads
	CapPDWProposeMutation = "pdw_propose_mutation" // propose and withdraw a reviewed mutation
	CapPDWNotify          = "pdw_notify"           // notify
	CapPDWFeedPush        = "pdw_feed_push"        // feed_push, feed_update
	CapZRLBotEmail        = "zrl_bot_email"        // the agents' mailbox: read it, reply in a thread
	CapSkillsWrite        = "skills_write"         // the shared skill library's writes: never by default
)

// pdwCapabilityTools are each capability's tools, by their exact names in PDW's tools API.
var pdwCapabilityTools = map[string][]string{
	// PDW's own reads (pdwReadTools' first part) and Intelligence's read-only guide and query.
	CapPDWRead: {"connections", "context", "describe_table", "feed_events", "feed_get", "feed_history", "feed_list",
		"feed_stats", "get_object", "propose_mutation_help", "query", "readme", "run", "schema_overview", "search", "sql",
		"intelligence__readme", "intelligence__schema_overview", "intelligence__describe_table", "intelligence__query"},
	CapSkillsRead: {"skills__skill_list", "skills__skill_search", "skills__skill_read", "skills__skill_file",
		"skills__knowledge_search", "skills__skill_history", "skills__skill_stats"},
	// PDW's own proposals, which still go through its review gate and auto-approval policies.
	CapPDWProposeMutation: {"propose_mutation", "withdraw_mutation"},
	CapPDWNotify:          {"notify"},
	CapPDWFeedPush:        {"feed_push", "feed_update"},
	// Reads of the mailbox and replies in a thread: no new mail, forward, filter, label or delete.
	CapZRLBotEmail: {"zrl_bot_email_control__get_mailbox_info", "zrl_bot_email_control__search_messages",
		"zrl_bot_email_control__search_threads", "zrl_bot_email_control__get_message", "zrl_bot_email_control__get_thread",
		"zrl_bot_email_control__get_attachment", "zrl_bot_email_control__list_labels", "zrl_bot_email_control__list_drafts",
		"zrl_bot_email_control__get_draft", "zrl_bot_email_control__check_style", "zrl_bot_email_control__reply_to_message",
		"zrl_bot_email_control__create_reply_draft"},
	CapSkillsWrite: {"skills__skill_write", "skills__skill_edit", "skills__skill_delete", "skills__skill_reindex"},
}

// PDWCapabilities are the capabilities the broker knows, sorted.
var PDWCapabilities = slices.Sorted(maps.Keys(pdwCapabilityTools))

// ParsePDWCapabilities checks caps (trimmed): every one a known capability (PDWCapabilities). It
// returns them deduplicated and sorted, never nil.
func ParsePDWCapabilities(caps []string) ([]string, error) {
	out := []string{}
	for _, c := range caps {
		c = strings.TrimSpace(c)
		if _, ok := pdwCapabilityTools[c]; !ok {
			return nil, fmt.Errorf("unknown PDW capability %q: one of %s", c, strings.Join(PDWCapabilities, ", "))
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out, nil
}

// IntersectPDWCapabilities is the capabilities in both a and b, sorted: a bot turn's are those it
// started with that its bot still has, so narrowing a bot reaches a running turn and widening one
// waits for its next.
func IntersectPDWCapabilities(a, b []string) []string {
	out := []string{}
	for _, c := range a {
		if slices.Contains(b, c) && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
}

// pdwToolsAPI is the tool a request on PDW's tools API names ("" for GET /api/tools), or a
// refusal: the /pdw/ route reaches nothing else.
func pdwToolsAPI(method, path string) (string, error) {
	if path == "/api/tools" && method == http.MethodGet {
		return "", nil
	}
	tool, ok := strings.CutPrefix(path, "/api/tools/")
	if !ok || !pdwToolRE.MatchString(tool) || method != http.MethodPost {
		return "", &DeniedError{Reason: "the /pdw/ route reaches only PDW's tools API: GET /api/tools and POST /api/tools/<tool>"}
	}
	return tool, nil
}

// PDWAllows is what the /pdw/ route lets through for a run with access (read or write): PDW's
// tools API only (GET /api/tools, POST /api/tools/<tool>, all an agent-scope token reaches), and
// with read access only the tools in pdwReadTools: no propose_mutation, withdraw_mutation,
// feed_push, feed_update, notify, connection_call or anything else that writes. The broker checks
// it on every PDWToken call; a gateway that keeps a token must check it on every request too.
func PDWAllows(access, method, path string) error {
	if access != "read" && access != "write" {
		return &DeniedError{Reason: "no PDW access"}
	}
	tool, err := pdwToolsAPI(method, path)
	if err != nil || tool == "" {
		return err
	}
	if access == "read" && !slices.Contains(pdwReadTools, tool) {
		return &DeniedError{Reason: "this run's PDW access is read: " + tool + " is not one of PDW's read tools"}
	}
	return nil
}

// PDWAllowsCapabilities is PDWAllows for a capability profile: PDW's tools API only, GET
// /api/tools with any known capability, and POST /api/tools/<tool> only when one of caps lists
// tool. Unknown capabilities count for nothing; no capability reaches nothing.
func PDWAllowsCapabilities(caps []string, method, path string) error {
	known := slices.ContainsFunc(caps, func(c string) bool { _, ok := pdwCapabilityTools[c]; return ok })
	if !known {
		return &DeniedError{Reason: "no PDW capability"}
	}
	tool, err := pdwToolsAPI(method, path)
	if err != nil || tool == "" {
		return err
	}
	for _, c := range caps {
		if slices.Contains(pdwCapabilityTools[c], tool) {
			return nil
		}
	}
	need := ""
	for c, tools := range pdwCapabilityTools {
		if slices.Contains(tools, tool) {
			need = "; it needs the " + c + " capability"
		}
	}
	return &DeniedError{Reason: "PDW capabilities " + strings.Join(caps, ", ") + " do not reach " + tool + need}
}

// pdwPolicy is what a run may do with PDW: the account's pdw catalog entry, requested by the run
// and granted to its workflow, repository or account (requested ∩ granted), with its access. For
// a bot turn it is the bot's capability profile instead (caps, access "capabilities").
type pdwPolicy struct {
	name, access, workflowID string
	botID                    string   // a bot turn's bot
	caps                     []string // a bot turn's PDW capabilities; nil for a run
}

// allows is PDWAllows or PDWAllowsCapabilities, as pol is a run's or a bot turn's.
func (pol pdwPolicy) allows(method, path string) error {
	if pol.botID != "" {
		return PDWAllowsCapabilities(pol.caps, method, path)
	}
	return PDWAllows(pol.access, method, path)
}

func (b *Broker) pdwPolicy(ctx context.Context, rt root) (pdwPolicy, error) {
	pol := pdwPolicy{name: "pdw"}
	err := b.DB.QueryRow(ctx, `SELECT name FROM secret_catalog WHERE account_id = $1 AND engine = 'pdw'`, rt.AccountID).Scan(&pol.name)
	if errors.Is(err, pgx.ErrNoRows) {
		return pol, &DeniedError{Reason: "PDW is not in this account's secret catalog"}
	}
	if err != nil {
		return pol, err
	}
	if rt.Owner.BotTurnID != "" {
		return b.botPDWPolicy(ctx, rt, pol)
	}
	run := rt.Owner.args()
	var asked *string
	err = b.DB.QueryRow(ctx, `SELECT access FROM secret_requests
		WHERE run_id = $1::uuid AND name = $2`,
		run, pol.name).Scan(&asked)
	if errors.Is(err, pgx.ErrNoRows) {
		return pol, &DeniedError{Reason: pol.name + " was not requested by this run's workflow or repository"}
	}
	if err != nil {
		return pol, err
	}
	p, err := b.principals(ctx, b.DB, rt.AccountID, rt.Owner)
	if err != nil {
		return pol, err
	}
	pol.workflowID = p.workflowID
	r, err := b.resolve(ctx, b.DB, rt.AccountID, p, pol.name, "")
	if err != nil {
		return pol, err
	}
	if r.delivery != "proxy" {
		return pol, &DeniedError{Reason: pol.name + " is granted as " + r.delivery + ": PDW goes only through the gateway's /pdw/ route"}
	}
	switch r.approval {
	case "per_run":
		id, status, err := b.runApproval(ctx, b.DB, rt.AccountID, rt.Owner, r.ID, "", "")
		if err != nil {
			return pol, err
		}
		switch status {
		case "pending":
			return pol, &PendingError{ApprovalID: id, Scope: "per_run"}
		case "denied":
			return pol, &DeniedError{Reason: pol.name + " was denied for this run"}
		}
	case "per_use":
		return pol, &DeniedError{Reason: pol.name + " is granted per_use, but one PDW token serves many requests: grant it none or per_run"}
	}
	pol.access = effectiveAccess(r.grant.Access, asked)
	return pol, nil
}

// botPDWPolicy is a container bot turn's PDW reach: the capabilities the turn started with that
// its bot still has (IntersectPDWCapabilities), so the owner narrowing the bot reaches a running
// turn at once and widening it waits for the next. The bot's pdw_capabilities, which only its
// owner widens past the read-only default, are its grant: no secret_requests or secret_grants
// row, and no per-run approval (a turn has no one to wait on). A turn that is not starting or
// running, or a bot that is archived, reaches nothing.
func (b *Broker) botPDWPolicy(ctx context.Context, rt root, pol pdwPolicy) (pdwPolicy, error) {
	var status string
	var archived bool
	var turnCaps, botCaps []byte
	err := b.DB.QueryRow(ctx, `SELECT t.bot_id::text, t.status, t.pdw_capabilities, b.pdw_capabilities, b.deleted_at IS NOT NULL
		FROM bot_turns t JOIN bots b ON b.id = t.bot_id
		WHERE t.id = $1::uuid AND t.account_id = $2`, rt.Owner.BotTurnID, rt.AccountID).
		Scan(&pol.botID, &status, &turnCaps, &botCaps, &archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return pol, ErrUnauthorized
	}
	if err != nil {
		return pol, err
	}
	if archived || (status != "starting" && status != "running") {
		return pol, &DeniedError{Reason: "the bot turn has ended, or its bot is archived"}
	}
	var fromTurn, fromBot []string
	if json.Unmarshal(turnCaps, &fromTurn) != nil || json.Unmarshal(botCaps, &fromBot) != nil {
		return pol, &DeniedError{Reason: "the bot's PDW capabilities are unreadable"}
	}
	pol.access = "capabilities"
	pol.caps = IntersectPDWCapabilities(fromTurn, fromBot)
	return pol, nil
}

// PDWToken gives the gateway the PDW child token of the run behind req's gateway token, minting it
// on the run's first call and replacing it before it expires or idles out. The gateway token must
// be live, from its host, derived from a live run credential and allow the route pdw; the run must
// have requested PDW and been granted it; and the request must be one its access allows
// (PDWAllows). Refusals are deny events; a mint is a mint event.
func (b *Broker) PDWToken(ctx context.Context, req PDWRequest) (PDWToken, error) {
	hash, ok := runcreds.HashGatewayToken(req.GatewayToken)
	if !ok || req.Host == "" {
		return PDWToken{}, ErrUnauthorized
	}
	if len(req.Method) > 16 || len(req.Path) > 1024 || (req.Rejected != "" && !isUUID(req.Rejected)) {
		return PDWToken{}, ErrBadRequest
	}
	rt, routes, err := b.gatewayAnyRootIn(ctx, b.DB, hash, req.Host)
	if err != nil {
		return PDWToken{}, err
	}
	deny := func(name string, err error) error {
		var denied *DeniedError
		if errors.As(err, &denied) {
			_ = b.audit(ctx, b.DB, event{account: rt.AccountID, kind: "deny", root: rt, name: name, delivery: "proxy", detail: denied.Reason})
		}
		return err
	}
	if !slices.Contains(routes, "pdw") {
		return PDWToken{}, deny("pdw", &DeniedError{Reason: "the gateway token does not allow the pdw route"})
	}
	pol, err := b.pdwPolicy(ctx, rt)
	if err != nil {
		return PDWToken{}, deny(pol.name, err)
	}
	if err := pol.allows(req.Method, req.Path); err != nil {
		return PDWToken{}, deny(pol.name, err)
	}
	if b.PDW == nil {
		return PDWToken{}, ErrEngine
	}
	return b.pdwChild(ctx, rt, pol, req.Rejected)
}

// pdwTTL is a new child's life: the run credential's remaining life, at most PDWMaxTTL.
func pdwTTL(rt root, now time.Time) time.Duration {
	return min(rt.HardExpiresAt.Sub(now), PDWMaxTTL).Truncate(time.Second)
}

func (b *Broker) pdwChild(ctx context.Context, rt root, pol pdwPolicy, rejected string) (PDWToken, error) {
	e := b.PDW
	s := e.slot(rt.ID)
	s.mint.Lock()
	defer s.mint.Unlock()
	now := b.now()
	h := e.heldIn(s)
	why := "first call"
	if h != nil {
		var live bool
		err := b.DB.QueryRow(ctx, `SELECT revoked_at IS NULL FROM derived_credentials WHERE id = $1::uuid`, h.credID).Scan(&live)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return PDWToken{}, err
		}
		e.mu.Lock()
		lastUsed := h.lastUsed
		e.mu.Unlock()
		switch {
		case !live:
			why = "the last child was revoked"
		case rejected == h.credID:
			why = "PDW refused " + h.credID
		case now.Sub(lastUsed) >= PDWIdle-pdwIdleMargin:
			why = "idle: replaces " + h.credID
		case h.expires.Sub(now) < pdwRefreshBefore && now.Add(pdwTTL(rt, now)).After(h.expires):
			why = "refresh before expiry: replaces " + h.credID
		default:
			why = ""
		}
	}
	if why != "" {
		var err error
		if h, err = b.pdwMint(ctx, rt, pol, now, why); err != nil {
			return PDWToken{}, err
		}
		e.hold(s, h)
	}
	if e.touch(h, now) {
		if _, err := b.DB.Exec(ctx, `UPDATE derived_credentials SET last_used_at = $2 WHERE id = $1::uuid`, h.credID, now); err != nil {
			return PDWToken{}, err
		}
	}
	return PDWToken{Token: h.token, ClientName: h.clientName, BaseURL: e.base, Access: pol.access, Capabilities: pol.caps,
		CredentialID: h.credID, TokenID: h.tokenID, ExpiresAt: h.expires}, nil
}

// pdwMint mints a child through the account's issuer and records it, retiring (for the sweep to
// revoke in PDW) every other live child of the run credential: the one it replaces, and any a
// previous broker process held.
func (b *Broker) pdwMint(ctx context.Context, rt root, pol pdwPolicy, now time.Time, why string) (*pdwHeld, error) {
	issuer, err := b.Root(ctx, rt.AccountID, PDWRootName)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrEngine
	}
	if err != nil {
		return nil, err
	}
	ttl := pdwTTL(rt, now)
	if ttl < pdwMinTTL {
		return nil, ErrUnauthorized
	}
	id, workflow := rt.Owner.RunID, pol.workflowID
	principal := "workflow:" + workflow
	if pol.botID != "" {
		// A bot turn: its child is the bot's, labelled with the turn as its run, and asserts
		// bot:<id> so a PDW mutation policy grant can name the bot itself.
		id, workflow, principal = "bot-"+rt.Owner.BotTurnID, "bot-"+pol.botID, "bot:"+pol.botID
	}
	req := pdwChildRequest{
		Name: PDWChildPrefix + id + "-" + strconv.Itoa(rt.Generation), Scope: "agent",
		TTL: ttl.String(), IdleTimeout: PDWIdle.String(), ParentPrincipal: principal,
		Labels: map[string]string{"run_id": id, "workflow_id": workflow, "host": rt.Host},
	}
	child, err := b.PDW.mintChild(ctx, issuer, req)
	var pe *pdwError
	if errors.As(err, &pe) && (pe.status == http.StatusForbidden || pol.botID != "" && pe.status == http.StatusBadRequest) {
		// The issuer may not assert this principal (or, for bot:<id>, this PDW does not know the
		// spelling yet): mint a plain agent child, whose proposals PDW reviews.
		req.ParentPrincipal = ""
		child, err = b.PDW.mintChild(ctx, issuer, req)
	}
	if err != nil {
		return nil, err
	}
	expires := child.ExpiresAt.UTC().Truncate(time.Microsecond)
	if child.ExpiresAt.IsZero() {
		expires = now.Add(ttl)
	}
	asserted := "no principal (the issuer may not assert " + principal + ")"
	if req.ParentPrincipal != "" {
		asserted = "principal " + req.ParentPrincipal
	}
	h := &pdwHeld{tokenID: child.ID, clientName: req.Name, token: child.Token, expires: expires, lastUsed: now}
	err = pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE derived_credentials SET revoked_at = $2
			WHERE run_credential_id = $1::uuid AND kind = 'pdw_token' AND revoked_at IS NULL`, rt.ID, now); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO derived_credentials
			(account_id, run_credential_id, kind, host, upstream_ref, delivery, minted_at, expires_at)
			VALUES ($1, $2::uuid, 'pdw_token', $3, $4, 'proxy', $5, $6) RETURNING id::text`,
			rt.AccountID, rt.ID, rt.Host, child.ID, now, expires).Scan(&h.credID); err != nil {
			return err
		}
		return b.audit(ctx, tx, event{account: rt.AccountID, kind: "mint", root: rt, derived: h.credID, name: pol.name, delivery: "proxy",
			detail: fmt.Sprintf("PDW child %s (%s), %s, ttl %s, idle %s: %s", child.ID, req.Name, asserted, ttl, PDWIdle, why)})
	})
	if err != nil {
		// Unrecorded, so unrevokable later: revoke it now.
		if rerr := b.PDW.revokeChild(context.WithoutCancel(ctx), issuer, child.ID); rerr != nil {
			log.Printf("secret broker: revoking unrecorded PDW child %s: %v", child.ID, rerr)
		}
		return nil, err
	}
	return h, nil
}

// sweepPDW finishes PDW children revoked here (a replaced child, an expired one, every child of a
// revoked run credential): each is revoked through the issuer, retried with backoff while PDW or
// the issuer fails, and settled as already_expired once past its own expiry, when PDW refuses it
// anyway. It returns how many it finished.
func (b *Broker) sweepPDW(ctx context.Context, now time.Time) (int, error) {
	rows, err := b.DB.Query(ctx, `SELECT d.id::text, d.account_id, d.upstream_ref, d.expires_at, d.revoked_at >= d.expires_at,
			rc.id::text, coalesce(rc.run_id::text, ''), rc.host, rc.container_id,
			rc.revoke_reason,
			coalesce((SELECT c.name FROM secret_catalog c WHERE c.account_id = d.account_id AND c.engine = 'pdw'), 'pdw')
		FROM derived_credentials d
		JOIN run_credentials rc ON rc.id = d.run_credential_id
		WHERE d.kind = 'pdw_token' AND d.revoked_at IS NOT NULL AND d.revoke_result = ''
		ORDER BY d.revoked_at LIMIT 500`)
	if err != nil {
		return 0, err
	}
	type child struct {
		id, ref, reason, name string
		account               int64
		expires               time.Time
		expired               bool
		root                  root
	}
	todo, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (child, error) {
		var c child
		return c, row.Scan(&c.id, &c.account, &c.ref, &c.expires, &c.expired, &c.root.ID, &c.root.Owner.RunID,
			&c.root.Host, &c.root.ContainerID, &c.reason, &c.name)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range todo {
		if b.PDW != nil {
			b.PDW.forget(c.root.ID, c.id, c.reason != "")
		}
		detail := "replaced by a newer PDW child"
		switch {
		case c.reason != "":
			detail = "run credential revoked: " + c.reason
		case c.expired:
			detail = "lease expired"
		}
		var result string
		switch {
		case !now.Before(c.expires):
			result = "already_expired"
			if b.PDW != nil {
				if last := b.PDW.settled(c.id); last != "" {
					detail += "; the issuer's revoke kept failing (" + last + ") until the child expired"
				}
			}
		case b.PDW == nil || !b.PDW.due(c.id, now):
			continue
		default:
			issuer, err := b.Root(ctx, c.account, PDWRootName)
			if err == nil {
				err = b.PDW.revokeChild(ctx, issuer, c.ref)
			}
			switch {
			case err == nil:
				result = "ok"
			case errors.Is(err, errPDWNoChild):
				result = "already_expired"
				detail += "; the issuer has no such child (it died with an earlier issuer)"
			case ctx.Err() != nil:
				return n, ctx.Err()
			default:
				b.PDW.failed(c.id, now, err)
				log.Printf("secret broker: revoking PDW child %s through the issuer: %v (will retry)", c.ref, err)
				continue
			}
			b.PDW.settled(c.id)
		}
		detail = "PDW child " + c.ref + ": " + detail
		err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE derived_credentials SET revoke_result = $2 WHERE id = $1::uuid AND revoke_result = ''`, c.id, result)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			n++
			return b.audit(ctx, tx, event{account: c.account, kind: "revoke", root: c.root, derived: c.id, name: c.name, delivery: "proxy", detail: detail})
		})
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
