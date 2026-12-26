package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// A Paseo bot's PDW calls (README, Bots: PDW identity on Paseo). Its agents' pdw CLI is pointed at
// the relay's path for the turn's lane (/bot/<id>/pdw) with a placeholder for a token. The relay
// asks the kernel which agent is calling (PeerAgent), gets a PDW-only gateway token for that agent's
// turn from the server, which refuses any agent but the turn's own, and sends the call through the
// gateway, whose secret broker puts on a PDW token asserting bot:<slug>. No token reaches an agent.

const (
	botPDWTokenTTL  = 4 * time.Hour
	botPDWMintWait  = 10 * time.Second // the server's answer to one mint
	botPDWAgentWait = 8 * time.Second  // until the server knows a turn's agent, just after its start
	botPDWAgentPoll = 250 * time.Millisecond
	// botPDWMaxBody is what the gateway takes on /pdw/. A larger proposal is refused; any other
	// larger call goes with the host's login.
	botPDWMaxBody = 1 << 20
)

var (
	errNotTurnsAgent = errors.New("the turn is another agent's")
	errAgentNotKnown = errors.New("the server does not know the turn's agent yet")
	errTurnOver      = errors.New("the turn has ended")
	errNoAgent       = errors.New("the caller is not the bot's agent")
	errTooLarge      = errors.New("it is over 1 MiB")
	errNoBotName     = errors.New("PDW does not take the bot's name")
)

const notSentTryAgain = "not sent, try again shortly"

// PDWLogin is a pdw CLI login: its config.json.
type PDWLogin struct {
	BaseURL string `json:"base_url"`
	Token   string `json:"token"`
	Client  string `json:"client_name"`
}

// HostPDWLogin reads the host user's own pdw login, each time: a leased one changes.
func HostPDWLogin(home string) func() (PDWLogin, error) {
	return func() (PDWLogin, error) {
		var l PDWLogin
		b, err := os.ReadFile(filepath.Join(home, ".config", "pdw", "config.json"))
		if err != nil {
			return l, errors.New("this host has no pdw login")
		}
		if json.Unmarshal(b, &l) != nil || l.Token == "" {
			return l, errors.New("this host's pdw login is unreadable")
		}
		return l, nil
	}
}

// BotPDW serves the relay's /bot/<id>/pdw/ (gatewayrelay.Relay.BotPDW).
//
// A call it cannot attribute, before anything was sent, goes to PDW with the host's own login, as
// every bot's did before, and so with no principal. It never goes as another bot. An agent asking
// on another's path is refused.
//
// A proposal (secretbroker.PDWProposals) goes out as the bot or not at all: an approval token granted to the
// host's login, and bound to no bot, would approve a nameless one with no person looking. So does
// asking for, claiming or taking back such a token, or the host would be granted it. The refusal
// says what to do (refuseProposal).
type BotPDW struct {
	Gateway *url.URL
	// Enabled is whether a bot's calls are attributed. A bot turned off keeps the relay's path in
	// the env of an agent already running, so its calls go with the host's login at once.
	Enabled func(botID string) bool
	Mint    func(ctx context.Context, turnID, agentID string) (token string, expires time.Time, err error)
	Agent   func(r *http.Request) (agent, why string, err error) // PeerAgent.Agent
	Login   func() (PDWLogin, error)                             // HostPDWLogin
	BotsDir string
	Now     func() time.Time
	Logf    func(format string, args ...any)
	// AgentWait is how long a call waits for the server to know a new turn's agent; 0 is botPDWAgentWait.
	AgentWait time.Duration

	once      sync.Once
	transport *http.Transport
	mu        sync.Mutex
	turns     map[string]botTurnRef  // by lane key
	tokens    map[string]*botPDWMint // by lane key
}

// ParseBotPDW reads HOST_GATEWAY_BOT_PDW: off (or unset), on for every bot, or bots' ids separated
// by commas. It needs Linux, whose kernel says which agent is calling (PeerAgent).
func ParseBotPDW(v, goos string) (func(botID string) bool, error) {
	none := func(string) bool { return false }
	switch v = strings.TrimSpace(v); v {
	case "", "off":
		return none, nil
	}
	if goos != "linux" {
		return none, errors.New("HOST_GATEWAY_BOT_PDW: only a Linux host can tell its bots apart")
	}
	if v == "on" {
		return func(string) bool { return true }, nil
	}
	ids := map[string]bool{}
	for _, id := range strings.Split(v, ",") {
		if id = strings.TrimSpace(id); !botUUIDRe.MatchString(id) {
			return none, fmt.Errorf("HOST_GATEWAY_BOT_PDW: %q: want on, off or bot ids separated by commas", id)
		}
		ids[id] = true
	}
	return func(botID string) bool { return ids[botID] }, nil
}

type botTurnRef struct{ bot, turn string }

type botPDWMint struct {
	mu              sync.Mutex // one mint at a time per lane
	turn, agent     string
	token           string
	minted, expires time.Time
	failed          time.Time // the server could not be asked: not again for gatewayTokenRetry
}

func (b *BotPDW) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *BotPDW) logf(format string, args ...any) {
	if b.Logf != nil {
		b.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// SetTurn records the turn now running in lane.
func (b *BotPDW) SetTurn(lane botLane, turnID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.turns == nil {
		b.turns = map[string]botTurnRef{}
	}
	b.turns[lane.key()] = botTurnRef{lane.bot, turnID}
}

// Env points an agent's pdw CLI at the relay's path for lane; nil for a bot that is not attributed.
func (b *BotPDW) Env(relay string, lane botLane) map[string]string {
	if b == nil || relay == "" || !b.Enabled(lane.bot) {
		return nil
	}
	return map[string]string{
		"PDW_API_URL":        "http://" + relay + "/bot/" + lane.key() + "/pdw",
		"PDW_SECRET_TOKEN":   GatewayRelayPlaceholder,
		"PDW_CLIENT_NAME":    "intelligence-bot",
		"PDW_NO_AUTO_UPDATE": "1", // it would look for a new CLI at the relay
	}
}

// turnOf is the turn of a lane: the one last started, or after a restart the one its folder names.
func (b *BotPDW) turnOf(key string) (botTurnRef, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t, ok := b.turns[key]; ok {
		return t, true
	}
	bot, turn := laneTurn(b.BotsDir, key)
	return botTurnRef{bot, turn}, turn != ""
}

// laneTurn reads the turn a lane's folder names, and the bot it is under, which a folder that names
// no turn has too; "" for none.
func laneTurn(botsDir, key string) (bot, turn string) {
	if botsDir == "" || !botUUIDRe.MatchString(key) {
		return "", ""
	}
	dirs := []string{filepath.Join(botsDir, key)}
	lanes, _ := filepath.Glob(filepath.Join(botsDir, "*", botLanesDir, "*"))
	for _, dir := range lanes {
		if (botLane{filepath.Base(filepath.Dir(filepath.Dir(dir))), filepath.Base(dir)}).key() == key {
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range dirs {
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		rel, _ := filepath.Rel(botsDir, dir)
		bot, _, _ = strings.Cut(filepath.ToSlash(rel), "/")
		raw, err := os.ReadFile(filepath.Join(dir, botTurnFile))
		if t := strings.TrimSpace(string(raw)); err == nil && botUUIDRe.MatchString(t) {
			return bot, t
		}
	}
	return bot, ""
}

func (b *BotPDW) mintOf(key string) *botPDWMint {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tokens == nil {
		b.tokens = map[string]*botPDWMint{}
	}
	m := b.tokens[key]
	if m == nil {
		m = &botPDWMint{}
		b.tokens[key] = m
	}
	return m
}

// token is agent's gateway token for turn, minted when there is none, it is past half its life, or
// it is refused, the one the gateway just turned down.
func (b *BotPDW) token(ctx context.Context, key, turn, agent, refused string) (string, error) {
	m := b.mintOf(key)
	m.mu.Lock()
	defer m.mu.Unlock()
	now := b.now()
	if m.turn != turn || m.agent != agent {
		m.turn, m.agent, m.token, m.failed = turn, agent, "", time.Time{}
	}
	if m.token != "" && m.token != refused && now.Before(m.minted.Add(m.expires.Sub(m.minted)/2)) {
		return m.token, nil
	}
	if !m.failed.IsZero() && now.Before(m.failed.Add(gatewayTokenRetry)) {
		return "", errors.New("the last mint failed; not asked again yet")
	}
	wait := b.AgentWait
	if wait <= 0 {
		wait = botPDWAgentWait
	}
	for give := time.Now().Add(wait); ; {
		mctx, cancel := context.WithTimeout(ctx, botPDWMintWait)
		tok, exp, err := b.Mint(mctx, turn, agent)
		cancel()
		switch {
		case err == nil && strings.HasPrefix(tok, "igt_") && exp.After(now):
			m.token, m.minted, m.expires, m.failed = tok, now, exp, time.Time{}
			return tok, nil
		case err == nil:
			err = errors.New("the server's answer holds no usable gateway token")
		case errors.Is(err, errAgentNotKnown) && time.Now().Before(give):
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(botPDWAgentPoll):
			}
			continue
		}
		m.token = ""
		if !errors.Is(err, errNotTurnsAgent) && !errors.Is(err, errAgentNotKnown) && !errors.Is(err, errTurnOver) && ctx.Err() == nil {
			m.failed = now
		}
		return "", err
	}
}

func botPDWError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func (b *BotPDW) client() *http.Transport {
	b.once.Do(func() {
		b.transport = &http.Transport{Proxy: nil, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext}
	})
	return b.transport
}

// Serve answers one call on the path of lane key: path is PDW's own (/api/tools/...).
func (b *BotPDW) Serve(w http.ResponseWriter, r *http.Request, key, path string) {
	agent, why, err := b.Agent(r)
	if err != nil {
		if !errors.Is(err, ErrForeignPeer) {
			b.logf("bot pdw: %v", err)
		}
		botPDWError(w, http.StatusForbidden, "forbidden", "only this host's own agents reach PDW here")
		return
	}
	bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if bearer == "" {
		botPDWError(w, http.StatusUnauthorized, "unauthorized", "a pdw call needs its Authorization header")
		return
	}
	turn, known := b.turnOf(key)
	// Only a bot turned on was ever given this path: one whose bot is not known is taken for one.
	as := proposes(path)
	proposal := r.Method == http.MethodPost && as != "" && (turn.bot == "" || b.Enabled(turn.bot))
	if proposal {
		path = as
	} else if !b.noneOfItsOwn(bearer) {
		b.direct(w, r, path, nil) // a credential of its own, such as an approval token
		return
	}
	if proposal && !known {
		b.refuseProposal(w, turn, path, errors.New("this host does not know the turn"))
		return
	}
	if proposal && secretbroker.PDWBotAllows(r.Method, path) != nil {
		botPDWError(w, http.StatusForbidden, "forbidden", "this call was not sent: a bot may only ask for, claim or withdraw an approval token here")
		return
	}
	if !known || !b.Enabled(turn.bot) || secretbroker.PDWBotAllows(r.Method, path) != nil {
		b.direct(w, r, path, nil)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, botPDWMaxBody+1))
	if err != nil {
		botPDWError(w, http.StatusBadRequest, "bad_request", "unreadable request")
		return
	}
	switch {
	case agent == "" && why == whyNoDaemon:
		err = errors.New(why)
	case agent == "":
		err = fmt.Errorf("%w: %s", errNoAgent, why)
	case len(body) > botPDWMaxBody:
		err = errTooLarge
	default:
		var sent bool
		if sent, err = b.attributed(w, r, key, turn.turn, agent, path, body); sent {
			return
		}
		if errors.Is(err, errNotTurnsAgent) {
			b.logf("bot pdw: agent %s refused on the path of bot %s's turn %s", agent, turn.bot, turn.turn)
			botPDWError(w, http.StatusForbidden, "not_your_turn", "this PDW path is another agent's turn: a bot reaches PDW only as itself, from its turn's own agent")
			return
		}
	}
	if proposal {
		b.refuseProposal(w, turn, path, err)
		return
	}
	b.logf("bot pdw: bot %s turn %s: %s %s has no principal: %v", turn.bot, turn.turn, r.Method, path, err)
	b.direct(w, r, path, body)
}

const approvalTokenRequests = "/api/approval-token-requests"

// proposes is the path, of secretbroker.PDWProposals or an approval token request's, that a call on
// path would reach PDW as, "" for none: direct's JoinPath decodes the path once more, so it is what
// that makes of it, cleaned, that counts.
func proposes(path string) string {
	to := pathpkg.Clean((&url.URL{Path: "/"}).JoinPath(path).Path)
	if slices.Contains(secretbroker.PDWProposals, to) || to == approvalTokenRequests || strings.HasPrefix(to, approvalTokenRequests+"/") {
		return to
	}
	return ""
}

// refuseProposal answers a proposal or approval token request, on path, that has no name to go by,
// of which nothing was sent: what passes is to be tried again, and what never will says what to do
// instead.
func (b *BotPDW) refuseProposal(w http.ResponseWriter, turn botTurnRef, path string, err error) {
	what := "proposal"
	if strings.HasPrefix(path, approvalTokenRequests) {
		what = "approval token request"
	}
	b.logf("bot pdw: bot %s turn %s: %s was not sent: %v", turn.bot, turn.turn, path, err)
	what = "this " + what + " was not sent"
	switch {
	case errors.Is(err, errTooLarge):
		botPDWError(w, http.StatusRequestEntityTooLarge, "too_large", what+": "+err.Error()+", the most a bot may send. Trim it, or split it into parts under 1 MiB each")
	case errors.Is(err, errNoAgent):
		botPDWError(w, http.StatusForbidden, "no_agent", what+", since PDW could not be told which bot makes it ("+err.Error()+"): run pdw directly from the bot's own turn, not from a sub-agent, a detached or background process, or a terminal")
	case errors.Is(err, errNoBotName):
		botPDWError(w, http.StatusForbidden, "no_bot_name", what+", since a bot makes it only in its own name: "+err.Error())
	case errors.Is(err, errTurnOver):
		botPDWError(w, http.StatusConflict, "turn_over", what+", since a bot makes it only while its turn runs ("+err.Error()+"): make it in the bot's next turn, before `intelligence bot done`")
	default:
		botPDWError(w, http.StatusServiceUnavailable, "no_identity", notSentTryAgain+": PDW could not be told which bot makes this call ("+err.Error()+")")
	}
}

// noneOfItsOwn is whether a call carries the placeholder, or the host's own login: some agents'
// shells drop variables named like secrets, and pdw then takes the token from the host's config.
func (b *BotPDW) noneOfItsOwn(bearer string) bool {
	tok := bearer[strings.LastIndexByte(bearer, ':')+1:]
	if tok == GatewayRelayPlaceholder {
		return true
	}
	l, err := b.Login()
	return err == nil && tok == l.Token
}

// attributed sends the call through the gateway as agent's turn. sent false is a call that reached
// nothing, with nothing written to w.
func (b *BotPDW) attributed(w http.ResponseWriter, r *http.Request, key, turn, agent, path string, body []byte) (sent bool, err error) {
	refused := ""
	for attempt := 0; ; attempt++ {
		tok, err := b.token(r.Context(), key, turn, agent, refused)
		if err != nil {
			return false, err
		}
		u := b.Gateway.JoinPath("/pdw", path)
		u.RawQuery = r.URL.RawQuery
		req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), bytes.NewReader(body))
		if err != nil {
			return false, err
		}
		pdwHeaders(req.Header, r.Header)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := b.client().RoundTrip(req)
		if err != nil {
			var op *net.OpError
			if errors.As(err, &op) && op.Op == "dial" {
				return false, errors.New("the gateway cannot be reached")
			}
			// It may have arrived: never send it twice.
			b.logf("bot pdw: %s %s: %v", r.Method, path, err)
			botPDWError(w, http.StatusBadGateway, "unreachable", "the gateway did not answer: the call may have reached PDW")
			return true, nil
		}
		if res.Header.Get(gatewayrelay.NotSentHeader) != "" {
			msg, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
			_ = res.Body.Close()
			if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
				refused = tok
				continue
			}
			typ, said := gatewayRefusal(msg)
			if typ == gatewayrelay.NoBotNameError {
				return false, fmt.Errorf("%w: %s", errNoBotName, said)
			}
			err := fmt.Errorf("the gateway refused it: %s %s", res.Status, said)
			if res.StatusCode == http.StatusForbidden { // the broker's word on a turn that is over
				err = fmt.Errorf("%w, or may not reach PDW: %w", errTurnOver, err)
			}
			return false, err
		}
		defer func() { _ = res.Body.Close() }()
		if ct := res.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(res.StatusCode)
		_, _ = io.Copy(w, res.Body)
		return true, nil
	}
}

func gatewayRefusal(body []byte) (typ, msg string) {
	var out struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &out)
	return out.Error.Type, out.Error.Message
}

// pdwHeaders copies what PDW reads of a call, and none of its credentials.
func pdwHeaders(to, from http.Header) {
	for _, name := range []string{"Content-Type", "Accept", "User-Agent", "X-Trace-Id"} {
		if v := from.Get(name); v != "" {
			to.Set(name, v)
		}
	}
}

// direct sends the call to PDW itself: with the host's login in place of the placeholder, or with
// the credential of its own that it carries. body, when not nil, is what was read of r's already.
func (b *BotPDW) direct(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	l, err := b.Login()
	if err != nil {
		botPDWError(w, http.StatusServiceUnavailable, "no_login", err.Error())
		return
	}
	base, err := url.Parse(l.BaseURL)
	ip := net.ParseIP(hostOf(base))
	if err != nil || base.Host == "" || base.Scheme != "https" && (base.Scheme != "http" || ip == nil || !ip.IsLoopback()) {
		botPDWError(w, http.StatusServiceUnavailable, "no_login", "this host's pdw login names no PDW to reach")
		return
	}
	if base.Path == "" {
		base.Path = "/" // or JoinPath makes a relative one
	}
	var rest io.Reader = r.Body
	if body != nil {
		rest = io.MultiReader(bytes.NewReader(body), r.Body)
	}
	r.Body = io.NopCloser(rest)
	(&httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			u := base.JoinPath(path)
			u.RawQuery = pr.In.URL.RawQuery
			pr.Out.URL, pr.Out.Host = u, u.Host
			auth := pr.In.Header.Get("Authorization")
			pr.Out.Header = http.Header{}
			pdwHeaders(pr.Out.Header, pr.In.Header)
			if strings.HasSuffix(auth, ":"+GatewayRelayPlaceholder) || auth == "Bearer "+GatewayRelayPlaceholder {
				auth = "Bearer " + l.Client + ":" + l.Token
			}
			pr.Out.Header.Set("Authorization", auth)
		},
		Transport:     b.client(),
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				b.logf("bot pdw: %s %s with the host's login: %v", r.Method, path, err)
			}
			botPDWError(w, http.StatusBadGateway, "unreachable", "PDW did not answer")
		},
	}).ServeHTTP(w, r)
}

func hostOf(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.Hostname()
}

// MintBotTurnPDWToken mints a PDW-only gateway token for a Paseo bot turn on this host, for the
// agent this host saw calling (POST /api/v2/bot-turns/{id}/gateway-tokens with the host key).
func MintBotTurnPDWToken(client *http.Client, server string, keys *Keys) func(context.Context, string, string) (string, time.Time, error) {
	mint := botTurnTokenMinter(client, server, keys)
	return func(ctx context.Context, turnID, agentID string) (string, time.Time, error) {
		tok, exp, status, err := mint(ctx, turnID, map[string]any{"routes": []string{"pdw"}, "agent_id": agentID,
			"ttl_seconds": int64(botPDWTokenTTL / time.Second)})
		switch status {
		case http.StatusForbidden:
			return "", time.Time{}, errNotTurnsAgent
		case http.StatusConflict:
			return "", time.Time{}, errTurnOver
		case http.StatusTooEarly:
			return "", time.Time{}, errAgentNotKnown
		}
		return tok, exp, err
	}
}
