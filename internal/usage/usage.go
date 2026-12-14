// Package usage reads how much of each subscription plan's quota is used, per login, from each
// provider's own meter: every Claude login cswap holds (`cswap list --json`), Codex's subscription
// meter (with the login's own token, falling back to the newest local session reading), Muse
// (`muse usage --json`) and Antigravity (`agy -p /usage`). A host reads them and sends the
// Report up its stream; the server keeps the history.
package usage

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpproxy"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

// Providers.
const (
	Claude      = "claude"
	Codex       = "codex"
	Muse        = "muse"
	Antigravity = "antigravity"
)

// Auth sources: how the host reads and manages a login.
const (
	AuthCswap       = "cswap"
	AuthClaudeCLI   = "claude_cli"
	AuthCodex       = "codex_auth"
	AuthMuse        = "muse_cli"
	AuthAntigravity = "agy_cli"
	// AuthBroker: a devbox's login leased from Intelligence's subscription broker
	// (internal/subbroker): an access token only, refreshed by the broker alone. Claude's leased
	// logins have slots, so plan_host_auth counts a standby one as switchable.
	AuthBroker = "broker"
)

// Window lengths, in seconds.
const (
	Week      = 7 * 24 * 3600
	FiveHours = 5 * 3600
)

type Report struct {
	CollectedAt time.Time `json:"collectedAt"`
	Sources     []Source  `json:"sources"`
}

type Source struct {
	Provider string `json:"provider"`
	Missing  bool   `json:"missing,omitempty"` // the host has no such tool or login: nothing to read
	// Gateway: the host's agents reach this provider through Intelligence's gateway, so its own
	// sign-in is not read (Reader.GatewayProviders); Accounts holds only its leased broker logins.
	Gateway  bool      `json:"gateway,omitempty"`
	Error    string    `json:"error,omitempty"` // the read failed; Accounts is empty
	Accounts []Account `json:"accounts,omitempty"`
}

// Account is one login's plan and how much of each of its quota windows is used.
type Account struct {
	ID         string    `json:"id"`                   // stable within the provider: the login's email, or "default"
	Label      string    `json:"label"`                // what to show for it
	Plan       string    `json:"plan,omitempty"`       // the plan or tier, where the provider says
	Slot       int       `json:"slot,omitempty"`       // cswap's account number on this host; it can change
	Active     bool      `json:"active"`               // the login this host's tool uses now
	AuthSource string    `json:"authSource,omitempty"` // how this host reads/manages the login (cswap, claude_cli, ...)
	ObservedAt time.Time `json:"observedAt"`           // when the provider was read (cswap caches, so not now)
	Note       string    `json:"note,omitempty"`       // a caveat on the reading
	Error      string    `json:"error,omitempty"`      // this login's read failed; Windows is empty
	Windows    []Window  `json:"windows,omitempty"`
	// LoginExpiresAt is when the login's sign-in ends for good, where the tool says (cswap: the
	// refresh token's hard limit, about 30 days for Claude). Past it the provider refuses every turn.
	LoginExpiresAt time.Time `json:"loginExpiresAt,omitzero"`
}

// Window is one quota window: "7d", "5h", or a pool's window such as "fable/7d" or "gemini/5h".
type Window struct {
	ID       string    `json:"id"`
	Seconds  int       `json:"seconds,omitempty"` // its length; 0 unknown
	UsedPct  float64   `json:"usedPct"`
	ResetsAt time.Time `json:"resetsAt,omitzero"` // rounded to the minute: providers jitter it by up to a second
}

// ErrMissing: the tool is not installed on this host.
var ErrMissing = errors.New("not installed")

type Reader struct {
	Home     string // the user's home: Codex's login, and ~/.local/bin for the tools
	CodexURL string // Codex's subscription meter; default the real one
	HTTP     *http.Client
	Now      func() time.Time
	// Run runs a tool and returns its stdout; ErrMissing when it is not installed. Default: run
	// it from PATH or ~/.local/bin, in Home.
	Run func(ctx context.Context, name string, args ...string) ([]byte, error)
	// RunEnv is Run with env added to the environment (an agy meter with a leased login's HOME).
	// Default: like Run's.
	RunEnv func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)
	// Timeout bounds each provider's read; default 25s.
	Timeout time.Duration
	// BrokerDir is a devbox's leased-credentials directory (devboxsecrets): its Claude logins are
	// the leased ones, and every leased login reads as auth_source 'broker'. "" or no leases:
	// the host's own logins.
	BrokerDir string
	// ProxyEnv is a devbox's agent proxy env (hostclient.AgentProxyEnv): when set, the meters reach
	// the providers through it as the agents do. The Codex meter's default client proxies by it
	// (HTTPS_PROXY, HTTP_PROXY, NO_PROXY), and every tool the reader runs gets it in its env.
	ProxyEnv map[string]string
	// GatewayProviders are the providers whose agents and CLIs on this host run through
	// Intelligence's gateway (clientgw.RoutedProviders), asked at each read: their own sign-ins
	// here are not what the agents use, so they are not read (a Source with Gateway set, holding
	// only leased logins), and an expired one raises nothing. nil: none.
	GatewayProviders func() []string
}

const codexMeter = "https://chatgpt.com/backend-api/wham/usage"

func (r *Reader) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Read reads every provider at once and returns them in a fixed order.
func (r *Reader) Read(ctx context.Context) Report {
	rep := Report{CollectedAt: r.now()}
	timeout := r.Timeout
	if timeout == 0 {
		timeout = 25 * time.Second
	}
	reads := []func(context.Context) Source{r.readClaude, r.readCodex, r.readMuse, r.readAntigravity}
	if r.GatewayProviders != nil {
		gw := r.GatewayProviders()
		for i, p := range []string{Claude, Codex, Muse, Antigravity} {
			if slices.Contains(gw, p) && p != Muse {
				reads[i] = func(ctx context.Context) Source { return r.readGateway(ctx, p) }
			}
		}
	}
	rep.Sources = make([]Source, len(reads))
	var wg sync.WaitGroup
	for i, read := range reads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			rep.Sources[i] = read(ctx)
		}()
	}
	wg.Wait()
	// only a login the host holds a lease of is the broker's; the host's own (cswap's, ~/.codex's,
	// agy's) keep their source, so balancing never takes one for a lease
	if st, ok := r.brokerState(); ok {
		leased := map[string]bool{}
		for _, l := range st.Leases {
			leased[l.Provider+" "+strings.ToLower(l.Login)] = true
		}
		for i := range rep.Sources {
			s := &rep.Sources[i]
			for j := range s.Accounts {
				if leased[s.Provider+" "+strings.ToLower(s.Accounts[j].ID)] {
					s.Accounts[j].AuthSource = AuthBroker
				}
			}
		}
	}
	return rep
}

// readGateway is a gateway-routed provider's source: none of the host's own sign-ins, only the
// broker logins the host holds leases of, read as they would be beside them.
func (r *Reader) readGateway(ctx context.Context, provider string) Source {
	s := Source{Provider: provider}
	switch provider {
	case Claude:
		if leased, ok := r.readBrokerClaude(); ok {
			s.Accounts = leased.Accounts
		}
	case Codex:
		s.Accounts = r.readLeasedCodex(ctx, "")
	case Antigravity:
		s.Accounts = r.readLeasedAntigravity(ctx, false)
	}
	s.Gateway = true
	return s
}

// brokerState is the devbox's leases, if it has any.
func (r *Reader) brokerState() (devboxsecrets.State, bool) {
	if r.BrokerDir == "" {
		return devboxsecrets.State{}, false
	}
	st, ok, err := (devboxsecrets.Dir{Path: r.BrokerDir}).State()
	if err != nil || !ok || len(st.Leases) == 0 {
		return devboxsecrets.State{}, false
	}
	return st, true
}

// brokerNote says where a leased Claude login's usage comes from: a lease holds no refresh token
// and the devbox has no cswap, so the hosts with their own sign-in read the shared meter.
const brokerNote = "leased from the subscription broker; usage is read on the hosts that hold their own sign-in"

// mergeBrokerClaude adds the host's own meter (own: cswap) to its leased logins: a leased login
// the host meters gets its windows, and the host's own logins not leased are kept as they are.
func mergeBrokerClaude(leased, own Source) Source {
	if own.Missing || own.Error != "" {
		return leased
	}
	byID := map[string]Account{}
	for _, a := range own.Accounts {
		byID[a.ID] = a
	}
	for i, a := range leased.Accounts {
		if o, ok := byID[a.ID]; ok {
			leased.Accounts[i].Windows, leased.Accounts[i].ObservedAt, leased.Accounts[i].Note = o.Windows, o.ObservedAt, ""
			if a.Plan == "" {
				leased.Accounts[i].Plan = o.Plan
			}
			delete(byID, a.ID)
		}
	}
	for _, a := range own.Accounts {
		if _, ok := byID[a.ID]; ok {
			leased.Accounts = append(leased.Accounts, a)
		}
	}
	return leased
}

// readBrokerClaude is the devbox's leased Claude logins, if it has any.
func (r *Reader) readBrokerClaude() (Source, bool) {
	st, ok := r.brokerState()
	if !ok {
		return Source{}, false
	}
	s := Source{Provider: Claude}
	for _, l := range st.Leases {
		if l.Provider != Claude {
			continue
		}
		id := strings.ToLower(l.Login)
		s.Accounts = append(s.Accounts, Account{ID: id, Label: id, Plan: l.Plan, Slot: l.Slot, Active: l.Login == st.ActiveClaude,
			AuthSource: AuthBroker, ObservedAt: r.now(), Note: brokerNote, LoginExpiresAt: l.LoginExpiresAt})
	}
	if len(s.Accounts) == 0 {
		return Source{}, false
	}
	sort.SliceStable(s.Accounts, func(i, j int) bool { return s.Accounts[i].Slot < s.Accounts[j].Slot })
	return s, true
}

// proxyEnv is ProxyEnv as KEY=value pairs, in a fixed order.
func (r *Reader) proxyEnv() []string {
	out := make([]string, 0, len(r.ProxyEnv))
	for k, v := range r.ProxyEnv {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// run runs a tool (runEnv, with the proxy env, when the host has one).
func (r *Reader) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if len(r.ProxyEnv) > 0 {
		return r.runEnv(ctx, nil, name, args...)
	}
	if r.Run != nil {
		return r.Run(ctx, name, args...)
	}
	path, err := exec.LookPath(name)
	if err != nil && r.Home != "" {
		path, err = exec.LookPath(filepath.Join(r.Home, ".local/bin", name))
	}
	if err != nil {
		return nil, ErrMissing
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = r.Home
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, clip(msg, 300))
		}
		return out, err
	}
	return out, nil
}

// readTool runs a tool and parses its output, or says why it could not.
func (r *Reader) readTool(ctx context.Context, provider string, parse func([]byte, time.Time) Source, name string, args ...string) Source {
	out, err := r.run(ctx, name, args...)
	switch {
	case errors.Is(err, ErrMissing):
		return Source{Provider: provider, Missing: true}
	case err != nil:
		return Source{Provider: provider, Error: fmt.Sprintf("%s: %v", name, err)}
	}
	return parse(out, r.now())
}

func (r *Reader) readClaude(ctx context.Context) Source {
	if s, ok := r.readBrokerClaude(); ok {
		// a long-lived host's cswap still meters the logins it holds: a leased one keeps its usage
		own := r.readTool(ctx, Claude, parseClaude, "cswap", "list", "--json")
		return mergeBrokerClaude(s, own)
	}
	s := r.readTool(ctx, Claude, parseClaude, "cswap", "list", "--json")
	if !s.Missing {
		return s
	}
	// `claude auth status` prints JSON and exits 1 when signed out, so parse valid JSON stdout
	// even on a non-zero exit before treating the exit status as a read failure.
	out, err := r.run(ctx, "claude", "auth", "status")
	if errors.Is(err, ErrMissing) {
		return Source{Provider: Claude, Missing: true}
	}
	if len(bytes.TrimSpace(out)) > 0 {
		if parsed, ok := parseClaudeAuthStatus(out, r.now()); ok {
			return parsed
		}
	}
	if err != nil {
		return Source{Provider: Claude, Error: fmt.Sprintf("claude: %v", err)}
	}
	return Source{Provider: Claude, Error: "claude auth status: unreadable output"}
}

func parseClaudeAuthStatus(raw []byte, now time.Time) (Source, bool) {
	var payload struct {
		LoggedIn            bool   `json:"loggedIn"`
		AuthMethod          string `json:"authMethod"`
		Email               string `json:"email"`
		SubscriptionType    string `json:"subscriptionType"`
		PlanTier            string `json:"planTier"`
		LoginExpiresAt      string `json:"loginExpiresAt"`
		StoredClaudeAiLogin bool   `json:"storedClaudeAiLogin"`
	}
	s := Source{Provider: Claude}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return s, false
	}
	email := strings.ToLower(strings.TrimSpace(payload.Email))
	if !payload.LoggedIn {
		if !payload.StoredClaudeAiLogin {
			s.Missing = true
			return s, true
		}
		if email != "" {
			s.Accounts = []Account{{
				ID:         email,
				Label:      email,
				Active:     true,
				AuthSource: AuthClaudeCLI,
				ObservedAt: now,
				Error:      "claude auth status: not logged in",
			}}
			return s, true
		}
		s.Error = "claude auth status: not logged in"
		return s, true
	}
	if email == "" {
		s.Missing = true
		return s, true
	}
	acct := Account{
		ID:         email,
		Label:      email,
		Plan:       or(payload.SubscriptionType, payload.PlanTier),
		Active:     true,
		AuthSource: AuthClaudeCLI,
		ObservedAt: now,
	}
	if t, ok := parseTime(payload.LoginExpiresAt); ok {
		acct.LoginExpiresAt = t.UTC()
	}
	s.Accounts = []Account{acct}
	return s, true
}

func (r *Reader) readMuse(ctx context.Context) Source {
	return r.readTool(ctx, Muse, parseMuse, "muse", "usage", "--json")
}

// readAntigravity runs a read-only slash command in print mode: no agent turn, no quota spent.
var agyUsageArgs = []string{"-p", "/usage", "--output-format", "json"}

// readAntigravity reads agy's meter: the host's own sign-in as "default", and each leased login
// under its own name, by agy run with that login's HOME (devboxsecrets keeps one per login). A
// host whose ~/.gemini token is only a link (a devbox's, to its lease) has no sign-in of its own.
func (r *Reader) readAntigravity(ctx context.Context) Source {
	var leased []devboxsecrets.LeaseInfo
	if st, ok := r.brokerState(); ok {
		for _, l := range st.Leases {
			if l.Provider == Antigravity && l.LoginDir != "" {
				leased = append(leased, l)
			}
		}
	}
	if len(leased) == 0 {
		return r.readTool(ctx, Antigravity, parseAntigravity, "agy", agyUsageArgs...)
	}
	s := Source{Provider: Antigravity}
	own := filepath.Join(r.Home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if st, err := os.Lstat(own); err == nil && st.Mode().IsRegular() {
		o := r.readTool(ctx, Antigravity, parseAntigravity, "agy", agyUsageArgs...)
		s.Accounts, s.Error = append(s.Accounts, o.Accounts...), o.Error
	}
	s.Accounts = append(s.Accounts, r.readLeased(ctx, leased, len(s.Accounts) > 0)...)
	return s
}

// readLeasedAntigravity meters each leased Antigravity login, by agy run with its HOME; hasActive:
// another login is already the active one.
func (r *Reader) readLeasedAntigravity(ctx context.Context, hasActive bool) []Account {
	st, ok := r.brokerState()
	if !ok {
		return nil
	}
	var leased []devboxsecrets.LeaseInfo
	for _, l := range st.Leases {
		if l.Provider == Antigravity && l.LoginDir != "" {
			leased = append(leased, l)
		}
	}
	return r.readLeased(ctx, leased, hasActive)
}

// readLeased meters each of leased (Antigravity logins) under its own name; at most one is active,
// and none when hasActive.
func (r *Reader) readLeased(ctx context.Context, leased []devboxsecrets.LeaseInfo, hasActive bool) []Account {
	var out []Account
	for _, l := range leased {
		login := strings.ToLower(l.Login)
		home := filepath.Join(r.BrokerDir, l.LoginDir, "home")
		raw, err := r.runEnv(ctx, []string{"HOME=" + home}, "agy", agyUsageArgs...)
		var accts []Account
		if err == nil {
			p := parseAntigravity(raw, r.now())
			accts, err = p.Accounts, errorOf(p.Error)
		}
		if err != nil || len(accts) == 0 {
			msg := "agy: no usage"
			if err != nil {
				msg = "agy: " + err.Error()
			}
			out = append(out, Account{ID: login, Label: login, AuthSource: AuthBroker, ObservedAt: r.now(), Error: msg})
			continue
		}
		for _, a := range accts {
			a.ID, a.Label, a.AuthSource = login, login, AuthBroker
			a.Active = !hasActive
			hasActive = true
			out = append(out, a)
		}
	}
	return out
}

func errorOf(msg string) error {
	if msg == "" {
		return nil
	}
	return errors.New(msg)
}

// runEnv runs a tool with env (and the proxy env, if any) added to its environment.
func (r *Reader) runEnv(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	env = append(r.proxyEnv(), env...)
	if r.RunEnv != nil {
		return r.RunEnv(ctx, env, name, args...)
	}
	path, err := exec.LookPath(name)
	if err != nil && r.Home != "" {
		path, err = exec.LookPath(filepath.Join(r.Home, ".local/bin", name))
	}
	if err != nil {
		return nil, ErrMissing
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir, cmd.Env = r.Home, append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, clip(msg, 300))
		}
	}
	return out, err
}

func parseClaude(raw []byte, now time.Time) Source {
	type win struct {
		Pct      *float64 `json:"pct"`
		ResetsAt string   `json:"resetsAt"`
		Name     string   `json:"name"`
	}
	var payload struct {
		Accounts []struct {
			Number         int    `json:"number"`
			Email          string `json:"email"`
			Active         bool   `json:"active"`
			Org            string `json:"organizationUuid"`
			UsageStatus    string `json:"usageStatus"`
			UsageFetchedAt string `json:"usageFetchedAt"`
			LoginExpiresAt string `json:"loginExpiresAt"`
			Usage          *struct {
				SevenDay *win  `json:"sevenDay"`
				FiveHour *win  `json:"fiveHour"`
				Scoped   []win `json:"scoped"`
			} `json:"usage"`
		} `json:"accounts"`
	}
	s := Source{Provider: Claude}
	if err := json.Unmarshal(raw, &payload); err != nil {
		s.Error = "cswap list: unreadable output: " + err.Error()
		return s
	}
	if len(payload.Accounts) == 0 {
		s.Error = "cswap list: no logins"
		return s
	}
	emails := map[string]int{}
	for _, a := range payload.Accounts {
		emails[strings.ToLower(a.Email)]++
	}
	for _, a := range payload.Accounts {
		email := strings.ToLower(strings.TrimSpace(a.Email))
		acct := Account{ID: email, Label: email, Slot: a.Number, Active: a.Active, AuthSource: AuthCswap, ObservedAt: now}
		switch {
		case email == "":
			acct.ID, acct.Label = fmt.Sprintf("slot-%d", a.Number), fmt.Sprintf("Claude #%d", a.Number)
		case emails[email] > 1: // one email in two organizations: two logins, two plans
			acct.ID = email + "#" + hash(a.Org)[:8]
		}
		if t, ok := parseTime(a.UsageFetchedAt); ok {
			acct.ObservedAt = t
		}
		if t, ok := parseTime(a.LoginExpiresAt); ok {
			acct.LoginExpiresAt = t.UTC()
		}
		add := func(id string, seconds int, w *win) {
			if w != nil && w.Pct != nil {
				acct.Windows = append(acct.Windows, Window{ID: id, Seconds: seconds, UsedPct: *w.Pct, ResetsAt: resetTime(w.ResetsAt)})
			}
		}
		if a.UsageStatus != "ok" || a.Usage == nil {
			acct.Error = "cswap usage status: " + or(a.UsageStatus, "unknown")
		} else {
			add("7d", Week, a.Usage.SevenDay)
			add("5h", FiveHours, a.Usage.FiveHour)
			for _, w := range a.Usage.Scoped {
				add(slug(w.Name)+"/7d", Week, &w)
			}
		}
		s.Accounts = append(s.Accounts, acct)
	}
	sort.SliceStable(s.Accounts, func(i, j int) bool { return s.Accounts[i].Slot < s.Accounts[j].Slot })
	return s
}

// readCodex reads Codex's subscription meter with the login's own token, sent only to the meter.
// When the meter cannot be read it falls back to the newest reading in the local sessions.
func (r *Reader) readCodex(ctx context.Context) Source {
	s := Source{Provider: Codex}
	b, err := os.ReadFile(filepath.Join(r.Home, ".codex/auth.json"))
	if errors.Is(err, os.ErrNotExist) {
		s.Missing = true
		return s
	}
	if err != nil {
		s.Error = "codex login: " + err.Error()
		return s
	}
	var auth struct {
		Tokens struct {
			Access  string `json:"access_token"`
			Account string `json:"account_id"`
			IDToken string `json:"id_token"`
		} `json:"tokens"`
	}
	if json.Unmarshal(b, &auth) != nil || auth.Tokens.Access == "" {
		s.Missing = true // signed in with an API key, or not at all: no subscription to read
		return s
	}
	acct, err := r.codexMeter(ctx, auth.Tokens.Access, auth.Tokens.Account)
	if err == nil {
		s.Accounts = append([]Account{acct}, r.readLeasedCodex(ctx, acct.ID)...)
		return s
	}
	local, ok := newestCodexSessionReading(r.Home)
	if !ok {
		s.Error = "codex meter: " + err.Error()
		return s
	}
	email, plan := idTokenClaims(auth.Tokens.IDToken)
	local.ID, local.Label, local.Plan, local.AuthSource = codexID(email, auth.Tokens.Account), or(email, "Codex"), or(plan, local.Plan), AuthCodex
	local.Note = "live meter unavailable (" + err.Error() + "); last local session reading"
	s.Accounts = []Account{local}
	return s
}

// readLeasedCodex meters every leased Codex login but skip (the one ~/.codex holds), each with its
// own leased token, sent only to the meter. A login whose meter cannot be read is left out.
func (r *Reader) readLeasedCodex(ctx context.Context, skip string) []Account {
	st, ok := r.brokerState()
	if !ok {
		return nil
	}
	var out []Account
	for _, l := range st.Leases {
		if l.Provider != Codex || l.LoginDir == "" || strings.EqualFold(l.Login, skip) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(r.BrokerDir, l.LoginDir, "auth.json"))
		if err != nil {
			continue
		}
		var auth struct {
			Tokens struct {
				Access  string `json:"access_token"`
				Account string `json:"account_id"`
			} `json:"tokens"`
		}
		if json.Unmarshal(b, &auth) != nil || auth.Tokens.Access == "" {
			continue
		}
		if a, err := r.codexMeter(ctx, auth.Tokens.Access, auth.Tokens.Account); err == nil && !strings.EqualFold(a.ID, skip) {
			a.Active = false
			out = append(out, a)
		}
	}
	return out
}

// transport is the meters' HTTP transport: through the proxy ProxyEnv names, if any (by its
// NO_PROXY), else the default (the process's own proxy settings).
func (r *Reader) transport() http.RoundTripper {
	if len(r.ProxyEnv) == 0 {
		return http.DefaultTransport
	}
	proxy := (&httpproxy.Config{HTTPSProxy: r.ProxyEnv["HTTPS_PROXY"], HTTPProxy: r.ProxyEnv["HTTP_PROXY"],
		NoProxy: r.ProxyEnv["NO_PROXY"]}).ProxyFunc()
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = func(req *http.Request) (*url.URL, error) { return proxy(req.URL) }
	return t
}

func (r *Reader) codexMeter(ctx context.Context, token, account string) (Account, error) {
	url := r.CodexURL
	if url == "" {
		url = codexMeter
	}
	client := r.HTTP
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second, Transport: r.transport(),
			// never send the token anywhere but the meter
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Account{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("ChatGPT-Account-Id", account)
	res, err := client.Do(req)
	if err != nil {
		return Account{}, errors.New("unreachable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Account{}, errors.New(res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return Account{}, err
	}
	return parseCodexMeter(body, r.now())
}

func parseCodexMeter(body []byte, now time.Time) (Account, error) {
	type win struct {
		Used    *float64 `json:"used_percent"`
		Seconds int      `json:"limit_window_seconds"`
		Reset   int64    `json:"reset_at"`
	}
	var d struct {
		AccountID string `json:"account_id"`
		Email     string `json:"email"`
		Plan      string `json:"plan_type"`
		Rate      struct {
			Primary   *win `json:"primary_window"`
			Secondary *win `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return Account{}, fmt.Errorf("unreadable meter: %w", err)
	}
	email := strings.ToLower(strings.TrimSpace(d.Email))
	a := Account{ID: codexID(email, d.AccountID), Label: or(email, "Codex"), Plan: d.Plan, Active: true, AuthSource: AuthCodex, ObservedAt: now}
	for _, w := range []*win{d.Rate.Primary, d.Rate.Secondary} {
		if w == nil || w.Used == nil {
			continue
		}
		a.Windows = append(a.Windows, Window{ID: windowID(w.Seconds), Seconds: w.Seconds, UsedPct: *w.Used, ResetsAt: unixReset(w.Reset)})
	}
	if len(a.Windows) == 0 {
		return Account{}, errors.New("meter has no windows")
	}
	return a, nil
}

func codexID(email, account string) string {
	if email != "" {
		return email
	}
	return "account-" + hash(account)[:12]
}

// newestCodexSessionReading is the last rate-limit reading in the newest Codex session file.
func newestCodexSessionReading(home string) (Account, bool) {
	paths, _ := filepath.Glob(filepath.Join(home, ".codex/sessions/*/*/*/*.jsonl"))
	var newest string
	var newestMod time.Time
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && st.ModTime().After(newestMod) {
			newest, newestMod = p, st.ModTime()
		}
	}
	if newest == "" {
		return Account{}, false
	}
	f, err := os.Open(newest)
	if err != nil {
		return Account{}, false
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > 4<<20 { // the last 4 MB is plenty
		_, _ = f.Seek(st.Size()-4<<20, io.SeekStart)
	}
	type win struct {
		Used    *float64 `json:"used_percent"`
		Minutes int      `json:"window_minutes"`
		Reset   int64    `json:"resets_at"`
	}
	type line struct {
		Timestamp string `json:"timestamp"`
		Payload   struct {
			RateLimits *struct {
				Primary   *win   `json:"primary"`
				Secondary *win   `json:"secondary"`
				Plan      string `json:"plan_type"`
			} `json:"rate_limits"`
		} `json:"payload"`
	}
	var last *line
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		if !bytes.Contains(sc.Bytes(), []byte(`"rate_limits"`)) {
			continue
		}
		var l line
		if json.Unmarshal(sc.Bytes(), &l) == nil && l.Payload.RateLimits != nil && l.Payload.RateLimits.Primary != nil {
			last = &l
		}
	}
	if last == nil {
		return Account{}, false
	}
	t, ok := parseTime(last.Timestamp)
	if !ok {
		return Account{}, false
	}
	a := Account{Active: true, ObservedAt: t, Plan: last.Payload.RateLimits.Plan}
	for _, w := range []*win{last.Payload.RateLimits.Primary, last.Payload.RateLimits.Secondary} {
		if w == nil || w.Used == nil {
			continue
		}
		a.Windows = append(a.Windows, Window{ID: windowID(w.Minutes * 60), Seconds: w.Minutes * 60, UsedPct: *w.Used, ResetsAt: unixReset(w.Reset)})
	}
	return a, len(a.Windows) > 0
}

// idTokenClaims reads the email and plan from Codex's id_token. It is not verified: it only
// names the login the local session reading belongs to.
func idTokenClaims(tok string) (email, plan string) {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return "", ""
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return "", ""
	}
	var c struct {
		Email string `json:"email"`
		Auth  struct {
			Plan string `json:"chatgpt_plan_type"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(b, &c) != nil {
		return "", ""
	}
	return strings.ToLower(c.Email), c.Auth.Plan
}

func parseMuse(raw []byte, now time.Time) Source {
	type win struct {
		ResetsAtMs  int64    `json:"resetsAtMs"`
		UsedPercent *float64 `json:"usedPercent"`
	}
	var payload struct {
		Reason    string `json:"reason"`
		Hint      string `json:"hint"`
		Allowance *struct {
			AsOfMs int64  `json:"asOfMs"`
			Tier   string `json:"tier"`
			Weekly *win   `json:"weekly"`
			Window *win   `json:"window"`
		} `json:"allowance"`
	}
	s := Source{Provider: Muse}
	if err := json.Unmarshal(raw, &payload); err != nil {
		s.Error = "muse usage: unreadable output: " + err.Error()
		return s
	}
	acct := Account{ID: "default", Label: "Muse", Active: true, AuthSource: AuthMuse, ObservedAt: now}
	if payload.Allowance == nil {
		// Before the first use in a new window an active subscription reports no usage at all.
		// That is not a reading: nothing is stored as used or left.
		if payload.Reason == "server_sent_no_usage" {
			acct.Note = "no usage reported yet in this window"
			s.Accounts = []Account{acct}
			return s
		}
		s.Error = "muse usage: " + or(payload.Reason, payload.Hint, "no allowance")
		return s
	}
	al := payload.Allowance
	acct.Plan = al.Tier
	if al.AsOfMs > 0 {
		acct.ObservedAt = time.UnixMilli(al.AsOfMs).UTC()
	}
	for _, w := range []struct {
		id      string
		seconds int
		w       *win
	}{{"7d", Week, al.Weekly}, {"5h", FiveHours, al.Window}} {
		if w.w == nil || w.w.UsedPercent == nil {
			continue
		}
		var reset time.Time
		if w.w.ResetsAtMs > 0 {
			reset = time.UnixMilli(w.w.ResetsAtMs).UTC().Round(time.Minute)
		}
		acct.Windows = append(acct.Windows, Window{ID: w.id, Seconds: w.seconds, UsedPct: *w.w.UsedPercent, ResetsAt: reset})
	}
	s.Accounts = []Account{acct}
	return s
}

func parseAntigravity(raw []byte, now time.Time) Source {
	var payload struct {
		Status  string `json:"status"`
		Command struct {
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						Window    string   `json:"window"`
						Remaining *float64 `json:"remaining_fraction"`
						ResetTime string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	s := Source{Provider: Antigravity}
	if err := json.Unmarshal(raw, &payload); err != nil {
		s.Error = "agy /usage: unreadable output: " + err.Error()
		return s
	}
	if payload.Status != "SUCCESS" {
		s.Error = "agy /usage: status " + or(payload.Status, "missing")
		return s
	}
	acct := Account{ID: "default", Label: "Antigravity", Active: true, AuthSource: AuthAntigravity, ObservedAt: now}
	for _, g := range payload.Command.Data.Groups {
		pool := slug(strings.TrimSuffix(strings.ToLower(g.Name), " models"))
		for _, b := range g.Buckets {
			if b.Remaining == nil {
				continue
			}
			id, seconds := b.Window, 0
			switch b.Window {
			case "weekly":
				id, seconds = "7d", Week
			case "5h":
				seconds = FiveHours
			}
			used := roundTo((1-*b.Remaining)*100, 2)
			reset := resetTime(b.ResetTime)
			if reset.IsZero() && used == 0 && seconds > 0 {
				reset = now.UTC().Add(time.Duration(seconds) * time.Second).Round(time.Minute)
			}
			acct.Windows = append(acct.Windows, Window{ID: pool + "/" + id, Seconds: seconds, UsedPct: used, ResetsAt: reset})
		}
	}
	if len(acct.Windows) == 0 {
		s.Error = "agy /usage: no quota buckets"
		return s
	}
	s.Accounts = []Account{acct}
	return s
}

func windowID(seconds int) string {
	switch {
	case seconds == Week:
		return "7d"
	case seconds > 0 && seconds%86400 == 0:
		return fmt.Sprintf("%dd", seconds/86400)
	case seconds > 0 && seconds%3600 == 0:
		return fmt.Sprintf("%dh", seconds/3600)
	case seconds > 0:
		return fmt.Sprintf("%ds", seconds)
	}
	return "window"
}

func parseTime(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func resetTime(s string) time.Time {
	t, ok := parseTime(s)
	if !ok || t.Unix() <= 0 {
		return time.Time{}
	}
	return t.Round(time.Minute)
}

func unixReset(sec int64) time.Time {
	if sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC().Round(time.Minute)
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// slug makes a pool name an id: "Claude and GPT" -> "claude-gpt".
func slug(s string) string {
	s = strings.ReplaceAll(strings.ToLower(s), " and ", " ")
	return strings.Trim(nonSlug.ReplaceAllString(s, "-"), "-")
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func roundTo(f float64, places int) float64 {
	p := 1.0
	for range places {
		p *= 10
	}
	return float64(int64(f*p+0.5)) / p
}

func or(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
