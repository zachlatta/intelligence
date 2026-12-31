package secretbroker

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/pdwcalls"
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
// reviewed). A bot turn's is intelligence-bot-<turn>, labelled with the bot's slug, the turn and
// the host, and asserts bot:<slug>, in a container (by its run credential) or on Paseo (by the
// turn). A Paseo turn's nameless child serves its reads alone: what it proposes goes by its name or
// is refused (pdwcalls.NeedsName). A child is replaced before it would expire or idle out, and at once
// when the gateway reports PDW refused it, so an agent never sees an expiry. Every child is a
// derived_credentials row (kind pdw_token, upstream_ref PDW's token id); a replaced child, an expired one and every
// child of a revoked run credential is revoked through the issuer by the sweep, with backoff on
// failure until it would have expired anyway.
const (
	// PDWRootName is the sealed root that holds the account's PDW issuer token.
	PDWRootName = "pdw_issuer"
	// PDWChildPrefix starts every child's name; PDW refuses any other.
	PDWChildPrefix = "intelligence-run-"
	// PDWBotChildPrefix starts a bot turn's child's name.
	PDWBotChildPrefix = "intelligence-bot-"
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
	slots map[string]*pdwSlot  // by root.key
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
	nameless                    bool // PDW would not take its principal: it asserts none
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
	Token        Value     `json:"-"`
	ClientName   string    `json:"client_name"`
	BaseURL      string    `json:"base_url"` // PDW's origin
	Access       string    `json:"access"`   // read or write: the route must refuse what PDWAllows refuses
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

// pdwToolsAPI is the tool a request on PDW's tools API names ("" for GET /api/tools), or a
// refusal: the /pdw/ route reaches nothing else.
func pdwToolsAPI(method, path string) (string, error) {
	tool, ok := pdwcalls.Tool(method, path)
	if !ok {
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

// PDWBotAllows is PDWAllows for a bot turn: PDW's tools API with write access, and requests for
// approval tokens, so PDW binds what the bot is granted to the bot's own principal.
func PDWBotAllows(method, path string) error {
	if pdwcalls.BotMay(method, path) {
		return nil
	}
	return PDWAllows("write", method, path)
}

// pdwPolicy is what a run or bot turn may do with PDW: the account's pdw catalog entry, requested
// by the run and granted to its workflow, repository or account (requested ∩ granted), with its
// access. Every live bot turn gets full PDW write access (PDW's own review gate and auto-approval
// policies still govern mutations).
type pdwPolicy struct {
	name, access, workflowID string
	botSlug                  string // a bot turn's or a routine gate's bot
	gate                     bool   // a routine gate, which asks for no approval token
}

// allows checks whether pol's access (read or write) allows method and path on PDW's tools API.
func (pol pdwPolicy) allows(method, path string) error {
	if pol.botSlug != "" && !pol.gate {
		return PDWBotAllows(method, path)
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
	if rt.Owner.GateID != "" {
		return b.gatePDWPolicy(ctx, rt, pol)
	}
	if rt.Owner.ShellID != "" {
		return b.shellPDWPolicy(ctx, rt, pol)
	}
	run := rt.Owner.args()
	var asked *string
	var admitted string // read as JSON: "" on a schema that has no admitted_access yet
	err = b.DB.QueryRow(ctx, `SELECT access, coalesce(to_jsonb(secret_requests) ->> 'admitted_access', '') FROM secret_requests
		WHERE run_id = $1::uuid AND name = $2 AND source <> 'repo'`,
		run, pol.name).Scan(&asked, &admitted)
	if errors.Is(err, pgx.ErrNoRows) {
		return pol, &DeniedError{Reason: pol.name + " was not requested by this run's workflow"}
	}
	if err != nil {
		return pol, err
	}
	p, err := b.principals(ctx, b.DB, rt.AccountID, rt.Owner)
	if err != nil {
		return pol, err
	}
	pol.workflowID = p.workflowID
	r, err := b.resolve(ctx, b.DB, rt.AccountID, p, Requested{Name: pol.name})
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
	pol.access = r.access(asked, admitted)
	return pol, nil
}

// botPDWPolicy is a bot turn's PDW reach: every live bot turn gets full PDW write access
// (all PDW tools, while PDW's own review gate and auto-approval policies still govern mutations),
// with no secret_requests or secret_grants row and no per-run approval (a turn has no one to wait
// on). A turn that is not starting or running, or a bot that is archived, reaches nothing.
func (b *Broker) botPDWPolicy(ctx context.Context, rt root, pol pdwPolicy) (pdwPolicy, error) {
	var status string
	var archived bool
	err := b.DB.QueryRow(ctx, `SELECT b.slug, t.status, b.deleted_at IS NOT NULL
		FROM bot_turns t JOIN bots b ON b.id = t.bot_id
		WHERE t.id = $1::uuid AND t.account_id = $2`, rt.Owner.BotTurnID, rt.AccountID).
		Scan(&pol.botSlug, &status, &archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return pol, ErrUnauthorized
	}
	if err != nil {
		return pol, err
	}
	if archived || (status != "starting" && status != "running") {
		return pol, &DeniedError{Reason: "the bot turn has ended, or its bot is archived"}
	}
	pol.access = "write"
	return pol, nil
}

// gatePDWPolicy is a container bot's routine gate's PDW reach: its bot's own, but for approval tokens,
// for as long as its run credential lives (the end of its command revokes that).
func (b *Broker) gatePDWPolicy(ctx context.Context, rt root, pol pdwPolicy) (pdwPolicy, error) {
	var archived bool
	err := b.DB.QueryRow(ctx, `SELECT slug, deleted_at IS NOT NULL FROM bots WHERE id = $1::uuid AND account_id = $2`,
		rt.GateBot, rt.AccountID).Scan(&pol.botSlug, &archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return pol, ErrUnauthorized
	}
	if err != nil {
		return pol, err
	}
	if archived {
		return pol, &DeniedError{Reason: "the gate's bot is archived"}
	}
	pol.access, pol.gate = "write", true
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
	paseo := rt.ID == "" // a Paseo bot turn: only it has no run credential
	tok, err := b.pdwChild(ctx, rt, pol, req.Rejected, paseo && pdwcalls.NeedsName(req.Method, req.Path))
	return tok, deny(pol.name, err)
}

// pdwTTL is a new child's life: the run credential's remaining life, at most PDWMaxTTL.
func pdwTTL(rt root, now time.Time) time.Duration {
	return min(rt.HardExpiresAt.Sub(now), PDWMaxTTL).Truncate(time.Second)
}

// pdwChild is the live child of rt, minted when there is none to use. named wants one that asserts
// its principal: a nameless one held is not used, and PDW is asked for the name again, since it may
// have been allowed meanwhile; refused still, the nameless one stays for the turn's reads.
func (b *Broker) pdwChild(ctx context.Context, rt root, pol pdwPolicy, rejected string, named bool) (PDWToken, error) {
	e := b.PDW
	s := e.slot(rt.key())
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
		case named && h.nameless:
			why = "a proposal needs a principal: replaces " + h.credID
		default:
			why = ""
		}
	}
	if why != "" {
		var err error
		if h, err = b.pdwMint(ctx, rt, pol, now, why, named); err != nil {
			return PDWToken{}, err
		}
		e.hold(s, h)
	}
	if e.touch(h, now) {
		if _, err := b.DB.Exec(ctx, `UPDATE derived_credentials SET last_used_at = $2 WHERE id = $1::uuid`, h.credID, now); err != nil {
			return PDWToken{}, err
		}
	}
	return PDWToken{Token: h.token, ClientName: h.clientName, BaseURL: e.base, Access: pol.access,
		CredentialID: h.credID, TokenID: h.tokenID, ExpiresAt: h.expires}, nil
}

// pdwMint mints a child through the account's issuer and records it, retiring (for the sweep to
// revoke in PDW) every other live child of the run credential: the one it replaces, and any a
// previous broker process held. When PDW will not take the principal, named refuses (noBotName) and
// mints nothing; otherwise the child is minted without one.
func (b *Broker) pdwMint(ctx context.Context, rt root, pol pdwPolicy, now time.Time, why string, named bool) (*pdwHeld, error) {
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
	principal := "workflow:" + pol.workflowID
	req := pdwChildRequest{
		Name: PDWChildPrefix + rt.Owner.RunID + "-" + strconv.Itoa(rt.Generation), Scope: "agent",
		TTL: ttl.String(), IdleTimeout: PDWIdle.String(),
		Labels: map[string]string{"run_id": rt.Owner.RunID, "workflow_id": pol.workflowID, "host": rt.Host},
	}
	// PDW knows a bot's child by its turn; a gate's names its command in the turn's place.
	turn := cmp.Or(rt.Owner.BotTurnID, rt.Owner.GateID)
	if pol.botSlug != "" {
		principal = "bot:" + pol.botSlug
		req.Name = PDWBotChildPrefix + turn
		req.Labels = map[string]string{"bot_id": pol.botSlug, "turn_id": turn, "host": rt.Host}
	}
	if rt.Owner.ShellID != "" {
		// It only reads, so it asserts no principal, in the shape PDW knows a run's child by.
		principal = ""
		shell := "shell-" + rt.Owner.ShellID
		req.Name = PDWChildPrefix + shell
		req.Labels = map[string]string{"run_id": shell, "workflow_id": "shell", "host": rt.Host}
	}
	req.ParentPrincipal = principal
	child, err := b.PDW.mintChild(ctx, issuer, req)
	var pe *pdwError
	if named && errors.As(err, &pe) && (pe.status == http.StatusForbidden || pe.status == http.StatusBadRequest) {
		return nil, noBotName(principal, pe)
	}
	if errors.As(err, &pe) && pe.status == http.StatusForbidden {
		// The issuer may not assert this principal: mint a plain agent child, whose proposals PDW reviews.
		req.ParentPrincipal = ""
		child, err = b.PDW.mintChild(ctx, issuer, req)
	}
	if pol.botSlug != "" && errors.As(err, &pe) && pe.status == http.StatusBadRequest {
		// A PDW from before bot children knows neither their shape nor their principal.
		req.ParentPrincipal, req.Name = "", PDWChildPrefix+"bot-"+turn
		req.Labels = map[string]string{"run_id": "bot-" + turn, "workflow_id": "bot-" + pol.botSlug, "host": rt.Host}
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
	if principal == "" {
		asserted = "no principal (a shell only reads)"
	}
	if req.ParentPrincipal != "" {
		asserted = "principal " + req.ParentPrincipal
	}
	h := &pdwHeld{tokenID: child.ID, clientName: req.Name, token: child.Token, expires: expires, lastUsed: now, nameless: req.ParentPrincipal == ""}
	err = pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE derived_credentials SET revoked_at = $2
			WHERE (run_credential_id = $1::uuid OR bot_turn_id = $3::uuid) AND kind = 'pdw_token' AND revoked_at IS NULL`,
			nullable(rt.ID), now, turnOf(rt)); err != nil {
			return err
		}
		// A run's child does not name bot_turn_id: a broker released before the server has migrated
		// may not write it yet.
		owner, ownerID := "run_credential_id", rt.ID
		if rt.ID == "" {
			owner, ownerID = "bot_turn_id", rt.Owner.BotTurnID
		}
		if err := tx.QueryRow(ctx, `INSERT INTO derived_credentials
			(account_id, `+owner+`, kind, host, upstream_ref, delivery, minted_at, expires_at)
			VALUES ($1, $2::uuid, 'pdw_token', $3, $4, 'proxy', $5, $6) RETURNING id::text`,
			rt.AccountID, ownerID, rt.Host, child.ID, now, expires).Scan(&h.credID); err != nil {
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

// noBotName is the refusal of a Paseo bot's proposal when PDW will not take the bot's name.
func noBotName(principal string, pe *pdwError) error {
	why := "PDW's issuer may not assert " + principal + ": ask the owner to allow it in PDW, then try again"
	if pe.status == http.StatusBadRequest {
		why = "PDW did not accept a token that asserts " + principal + ", as one too old for bots' names does not: ask the owner to update PDW, then try again"
	}
	said := strconv.Itoa(pe.status)
	if pe.msg != "" {
		said += ", " + pe.msg
	}
	return &DeniedError{Reason: why + " (PDW answered " + said + ")", Code: DeniedNoBotName}
}

// turnOf is the turn a derived credential names itself: only one with no run credential does.
func turnOf(rt root) any {
	if rt.ID != "" {
		return nil
	}
	return nullable(rt.Owner.BotTurnID)
}

// sweepPDW finishes PDW children revoked here (a replaced child, an expired one, every child of a
// revoked run credential): each is revoked through the issuer, retried with backoff while PDW or
// the issuer fails, and settled as already_expired once past its own expiry, when PDW refuses it
// anyway. It returns how many it finished.
func (b *Broker) sweepPDW(ctx context.Context, now time.Time) (int, error) {
	rows, err := b.DB.Query(ctx, `SELECT d.id::text, d.account_id, d.upstream_ref, d.expires_at, d.revoked_at >= d.expires_at,
			coalesce(rc.id::text, ''), coalesce(rc.run_id::text, ''), coalesce(d.bot_turn_id::text, ''), d.host, coalesce(rc.container_id, ''),
			coalesce(rc.revoke_reason, ''),
			EXISTS (SELECT 1 FROM bot_turns t WHERE t.id = d.bot_turn_id AND t.status NOT IN ('starting', 'running')),
			coalesce((SELECT c.name FROM secret_catalog c WHERE c.account_id = d.account_id AND c.engine = 'pdw'), 'pdw')
		FROM derived_credentials d
		LEFT JOIN run_credentials rc ON rc.id = d.run_credential_id
		WHERE d.kind = 'pdw_token' AND d.revoked_at IS NOT NULL AND d.revoke_result = ''
		ORDER BY d.revoked_at LIMIT 500`)
	if err != nil {
		return 0, err
	}
	type child struct {
		id, ref, reason, name string
		account               int64
		expires               time.Time
		expired, turnEnded    bool
		root                  root
	}
	todo, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (child, error) {
		var c child
		return c, row.Scan(&c.id, &c.account, &c.ref, &c.expires, &c.expired, &c.root.ID, &c.root.Owner.RunID,
			&c.root.Owner.BotTurnID, &c.root.Host, &c.root.ContainerID, &c.reason, &c.turnEnded, &c.name)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range todo {
		if b.PDW != nil {
			b.PDW.forget(c.root.key(), c.id, c.reason != "" || c.turnEnded)
		}
		detail := "replaced by a newer PDW child"
		switch {
		case c.reason != "":
			detail = "run credential revoked: " + c.reason
		case c.turnEnded:
			detail = "bot turn ended"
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
