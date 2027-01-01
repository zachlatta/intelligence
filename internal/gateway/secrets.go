package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/gitproxy"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// The kinds of secret the gateway injects (SecretRequest.Kind), each on its own route.
const (
	SecretPDW   = "pdw"    // /pdw/...: the run's PDW child token
	SecretGit   = "git"    // /git/<owner>/<repo>/...: a GitHub token, smart HTTP only
	SecretProxy = "secret" // /secrets/<name>/...: a catalog proxy secret, by its proxy_rule
)

// SecretRequest is what the gateway asks the secret broker for, for a request whose gateway token
// it verified. The broker checks the token and its routes again itself.
type SecretRequest struct {
	Kind         string
	GatewayToken string
	Host         string // the token's tailnet host, as WhoIs named the caller
	Name         string // SecretProxy: the catalog name
	Repo         string // SecretGit: owner/name, lower case
	Push         bool   // SecretGit: a land (write) token, for git-receive-pack
	ApprovalID   string // SecretProxy: the per_use approval this request uses
	// SecretPDW: the request's method and path as PDW will see them (the broker checks them against
	// the run's PDW access on every call), and the credential PDW just refused (401), if any.
	Method, Path, Rejected string
}

// Secret is a value the broker handed the gateway. It lives in this process's memory only: it is
// never written to disk, logged, recorded or sent back to the container, and it prints as
// "[secret value]".
type Secret struct {
	value        string
	rule         secretbroker.ProxyRule // SecretProxy: where it may go and how it is sent
	expiresAt    time.Time              // zero: unknown
	header       string                 // SecretPDW: the Authorization header PDW takes
	base         *url.URL               // SecretPDW: PDW's origin, from the broker
	credentialID string                 // SecretPDW: the derived credential, named back on a 401
}

func (Secret) String() string   { return "[secret value]" }
func (Secret) GoString() string { return "[secret value]" }

// SecretSource hands the gateway secret values (BrokerSecrets, over the broker's socket).
// Refusals are the broker's: *secretbroker.DeniedError, *secretbroker.PendingError,
// secretbroker.ErrUnauthorized, secretbroker.ErrEngine.
type SecretSource interface {
	Secret(ctx context.Context, req SecretRequest) (Secret, error)
}

// BrokerSecrets is SecretSource over the secret broker's Unix socket.
type BrokerSecrets struct{ Client *secretbroker.Client }

// errBadRule: the broker sent a proxy secret without a rule the gateway can follow.
var errBadRule = errors.New("the secret broker sent no usable proxy rule")

func (b BrokerSecrets) Secret(ctx context.Context, req SecretRequest) (Secret, error) {
	var s Secret
	switch req.Kind {
	case SecretPDW:
		t, err := b.Client.PDW(ctx, secretbroker.PDWRequest{GatewayToken: req.GatewayToken, Host: req.Host,
			Method: req.Method, Path: req.Path, Rejected: req.Rejected})
		if err != nil {
			return Secret{}, err
		}
		base, err := url.Parse(t.BaseURL)
		if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" || base.User != nil {
			return Secret{}, errors.New("the secret broker sent no usable PDW URL")
		}
		s = Secret{value: t.Token.Reveal(), header: t.Authorization(), base: base, credentialID: t.CredentialID, expiresAt: t.ExpiresAt}
	case SecretGit:
		profile := "read"
		if req.Push {
			profile = "land"
		}
		t, err := b.Client.GitHubProxy(ctx, secretbroker.GitHubProxyRequest{GatewayToken: req.GatewayToken, Host: req.Host,
			Repo: "github.com/" + req.Repo, Profile: profile})
		if err != nil {
			return Secret{}, err
		}
		s = Secret{value: t.Token.Reveal(), expiresAt: t.ExpiresAt}
	case SecretProxy:
		l, err := b.Client.Proxy(ctx, secretbroker.ProxyRequest{GatewayToken: req.GatewayToken, Host: req.Host, Name: req.Name, ApprovalID: req.ApprovalID})
		if err != nil {
			return Secret{}, err
		}
		s = Secret{value: l.Value.Reveal(), expiresAt: l.ExpiresAt}
		if json.Unmarshal(l.ProxyRule, &s.rule) != nil || s.rule.Host == "" || strings.Count(s.rule.Header, "{{value}}") != 1 {
			return Secret{}, errBadRule
		}
	default:
		return Secret{}, errors.New("unknown secret kind " + req.Kind)
	}
	if s.value == "" {
		return Secret{}, errors.New("the secret broker sent an empty value")
	}
	return s, nil
}

// LandLeases says whether a run holds a GitHub repository's land lease (DBLandLeases).
type LandLeases interface {
	Holds(ctx context.Context, account int64, run, repo string) (bool, error)
}

// TrainLandLeases says whether a container merge train holds a GitHub repository's land lease
// (DBLandLeases).
type TrainLandLeases interface {
	HoldsTrain(ctx context.Context, account int64, train, repo string) (bool, error)
}

// DBLandLeases reads repo_land_leases as the database owner, with the broker's condition (a live
// lease: not released, not past its expiry), so the gateway refuses a push before it asks the
// broker for a land token the broker would refuse anyway.
type DBLandLeases struct {
	DB  *pgxpool.Pool
	Now func() time.Time
}

func (d *DBLandLeases) Holds(ctx context.Context, account int64, run, repo string) (bool, error) {
	now := time.Now()
	if d.Now != nil {
		now = d.Now()
	}
	if run == "" {
		return false, nil // a host-scoped token never lands
	}
	var held bool
	// The one switch (merge_switch) holds the push of a landing here, at its last moment. A tag is no landing.
	err := d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_leases l
		WHERE account_id = $1 AND repo = 'github.com/' || lower($2) AND run_id = $3::uuid
		  AND released_at IS NULL AND expires_at > $4
		  AND NOT (EXISTS (SELECT 1 FROM merge_switch w WHERE w.account_id = l.account_id AND w.stopped)
			AND EXISTS (SELECT 1 FROM repo_land_requests q WHERE q.lease_id = l.id)))`, account, repo, run, now).Scan(&held)
	return held, err
}

func (d *DBLandLeases) HoldsTrain(ctx context.Context, account int64, train, repo string) (bool, error) {
	now := time.Now()
	if d.Now != nil {
		now = d.Now()
	}
	if train == "" {
		return false, nil
	}
	var held bool
	err := d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_leases l
		WHERE account_id = $1 AND repo = 'github.com/' || lower($2) AND train_id = $3::uuid
		  AND released_at IS NULL AND expires_at > $4
		  AND NOT (EXISTS (SELECT 1 FROM merge_switch w WHERE w.account_id = l.account_id AND w.stopped)
			AND (EXISTS (SELECT 1 FROM repo_merge_trains t WHERE t.id = l.train_id AND t.merge_branch_id IS NOT NULL)
				OR EXISTS (SELECT 1 FROM repo_land_requests q JOIN workflow_runs r ON r.id = q.run_id WHERE q.lease_id = l.id AND r.runtime = 'container'))))`, account, repo, train, now).Scan(&held)
	return held, err
}

// GitHubUpstream is where the /git/ route sends smart-HTTP requests.
const GitHubUpstream = "https://github.com"

// DefaultSecretCacheTTL bounds how long the gateway keeps a GitHub token the broker handed it
// before it asks again (a revoked gateway token is refused before the cache is read). Catalog
// proxy secrets and PDW tokens are not cached (secret).
const DefaultSecretCacheTTL = 5 * time.Minute

// Aliases: a container's /etc/hosts may name the gateway these, so a tool's base URL is
// http://pdw.internal/ rather than <gateway>/pdw/. They are the routes, nothing more.
var secretAliases = map[string]string{"pdw.internal": SecretPDW, "git.internal": SecretGit, "secrets.internal": SecretProxy}

// approvalHeader names the per_use approval a /secrets/ request uses. It never goes upstream.
const approvalHeader = "X-Intelligence-Approval"

// SecretRoutes is the gateway's secret-injection routes (V2, beside the run tokens): the same
// pipeline as the provider proxy (auth → policy → inject → stream → account), for non-LLM
// secrets whose values must never reach a host or a container:
//
//	/pdw/<path>                     the run's PDW child token, to PDW (the broker names it and
//	                                checks each method and path against the run's PDW access)
//	/git/<owner>/<repo>[.git]/...   a GitHub token, git smart HTTP only (info/refs,
//	                                git-upload-pack; git-receive-pack only with the land route
//	                                and the land lease). A run without the land route, which is
//	                                every run's container, pushes to Intelligence's own private Git
//	                                server here instead (Pushes)
//	/secrets/<name>/<path>          a catalog proxy secret, filled into its proxy_rule's header
//	                                template, only to the rule's host, path prefix and methods
//
// The hosts pdw.internal, git.internal and secrets.internal are aliases of the three. Each route
// must be in the gateway token's routes, else 403. Values come from the secret broker over its
// Unix socket and stay in memory; every occurrence of one in a response (headers or body) is
// masked before the container sees it. Each request is a gateway_requests row with provider
// secret:<name>, and never a body. Everything else goes to Next.
type SecretRoutes struct {
	Verifier TokenVerifier
	WhoIs    HostResolver
	Source   SecretSource
	Leases   LandLeases
	Recorder RequestRecorder // nil: no records
	Activity *RunActivity    // each run's requests in flight (the stall watchdog); nil: none
	Next     http.Handler    // every request that is not a secret route; nil: 404

	GitHubUpstream *url.URL                   // nil: GitHubUpstream
	SecretUpstream func(host string) *url.URL // where a rule's host is reached; nil: https://<host>
	// Transport carries upstream requests; nil is a shared one with no proxy that asks for gzip
	// and decodes it, so every response body can be checked for values.
	Transport                  http.RoundTripper
	TrustForwardedFromLoopback bool
	TrustedForwarders          *Forwarders // as Proxy's
	// Pushes takes what runs push (docs/workflows.md, Merging pushed branches): none of it goes on to GitHub. nil: refused.
	Pushes      *gitproxy.Server
	IdleTimeout time.Duration // zero: DefaultIdleTimeout
	CacheTTL    time.Duration // zero: DefaultSecretCacheTTL
	Logf        func(format string, args ...any)
	Now         func() time.Time

	transportOnce sync.Once
	transport     http.RoundTripper
	mu            sync.Mutex
	cache         map[string]cachedSecret
	flights       inFlight // requests in flight by gateway token id (Cut)
}

// Cut ends every secret-route request in flight on the gateway token id at once (a hard revoke:
// gatewayauth.Verifier.OnCut), and returns how many it cut. Their records say "revoked".
func (s *SecretRoutes) Cut(id string) int { return s.flights.cut(id) }

type cachedSecret struct {
	s     Secret
	until time.Time
}

func (s *SecretRoutes) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *SecretRoutes) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (s *SecretRoutes) upstreamTransport() http.RoundTripper {
	s.transportOnce.Do(func() {
		if s.Transport != nil {
			s.transport = s.Transport
			return
		}
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil // the gateway is the egress
		t.DisableCompression = false
		t.ForceAttemptHTTP2 = true
		s.transport = t
	})
	return s.transport
}

// secretRoute is a request's secret route, parsed from its host and path.
type secretRoute struct {
	kind     string
	name     string // SecretProxy: the catalog name; SecretGit: owner/repo, lower case
	push     bool   // SecretGit: git-receive-pack
	path     string // the upstream path, unescaped (SecretGit: under the repository)
	rawPath  string // its escaped form
	rawQuery string
	record   string // gateway_requests.path
}

func (rt secretRoute) provider() string {
	if rt.kind == SecretProxy {
		return "secret:" + rt.name
	}
	return "secret:" + rt.kind
}

// githubRepoRE is a GitHub owner/name, lower-cased, as the broker keys tokens, grants and land
// leases (github.com/<owner>/<name>).
var githubRepoRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}/[a-z0-9._-]{1,100}$`)

func validGitHubRepo(repo string) bool {
	repo = strings.ToLower(repo)
	return githubRepoRE.MatchString(repo) && !strings.HasSuffix(repo, "/.") && !strings.HasSuffix(repo, "/..")
}

// secretNameRE is a catalog name (secret_catalog's check).
var secretNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

// matchSecretRoute finds the request's secret route, by alias host, else by path prefix, and the
// escaped path under it. ok is false when it is not a secret route at all.
func matchSecretRoute(r *http.Request) (kind, rest string, ok bool) {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	path := r.URL.EscapedPath()
	if k, alias := secretAliases[strings.TrimSuffix(strings.ToLower(host), ".")]; alias {
		return k, path, true
	}
	for _, p := range []struct{ prefix, kind string }{{"/pdw", SecretPDW}, {"/git", SecretGit}, {"/secrets", SecretProxy}} {
		if path == p.prefix {
			return p.kind, "", true
		}
		if rest, found := strings.CutPrefix(path, p.prefix+"/"); found {
			return p.kind, "/" + rest, true
		}
	}
	return "", "", false
}

// cleanPath unescapes an escaped request path for upstream, refusing what could step outside a
// prefix: a dot segment, an escaped slash or backslash, a backslash.
func cleanPath(escaped string) (string, bool) {
	if escaped == "" {
		escaped = "/"
	}
	low := strings.ToLower(escaped)
	if !strings.HasPrefix(escaped, "/") || strings.Contains(low, "%2f") || strings.Contains(low, "%5c") || strings.Contains(escaped, "\\") {
		return "", false
	}
	p, err := url.PathUnescape(escaped)
	if err != nil {
		return "", false
	}
	if slices.ContainsFunc(strings.Split(p, "/"), func(seg string) bool { return seg == "." || seg == ".." }) {
		return "", false
	}
	return p, true
}

// parseSecretRoute reads a matched route's target. status is non-zero when the request is
// refused before auth: 404 for a path that names nothing, 403 for a git request that is not smart
// HTTP fetch or push.
func parseSecretRoute(r *http.Request, kind, rest string) (secretRoute, int, string) {
	rt := secretRoute{kind: kind}
	switch kind {
	case SecretPDW:
		p, ok := cleanPath(rest)
		if !ok {
			return rt, http.StatusNotFound, "no such PDW path"
		}
		rt.path, rt.rawPath, rt.rawQuery, rt.record = p, orSlash(rest), r.URL.RawQuery, p
	case SecretProxy:
		seg, after, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
		name, err := url.PathUnescape(seg)
		if err != nil || !secretNameRE.MatchString(name) {
			return rt, http.StatusNotFound, "no secret name in the path: /secrets/<name, with / as %2F>/<path>"
		}
		rt.name = name
		p, ok := cleanPath("/" + after)
		if !ok {
			return rt, http.StatusForbidden, "the path may not hold dot segments or escaped slashes"
		}
		rt.path, rt.rawPath, rt.rawQuery, rt.record = p, "/"+after, r.URL.RawQuery, p
	case SecretGit:
		parts := strings.SplitN(strings.TrimPrefix(rest, "/"), "/", 3)
		if len(parts) < 3 {
			return rt, http.StatusNotFound, "not a repository path: /git/<owner>/<repo>/..."
		}
		repo := parts[0] + "/" + parts[1]
		if len(parts[1]) > 4 && strings.EqualFold(parts[1][len(parts[1])-4:], ".git") {
			repo = parts[0] + "/" + parts[1][:len(parts[1])-4]
		}
		if !validGitHubRepo(repo) {
			return rt, http.StatusNotFound, "not a GitHub repository: /git/<owner>/<repo>/..."
		}
		rt.name = strings.ToLower(repo)
		svc := "/" + parts[2]
		switch {
		case r.Method == http.MethodGet && svc == "/info/refs" && r.URL.Query().Get("service") == "git-upload-pack":
			rt.rawQuery = "service=git-upload-pack"
		case r.Method == http.MethodGet && svc == "/info/refs" && r.URL.Query().Get("service") == "git-receive-pack":
			rt.rawQuery, rt.push = "service=git-receive-pack", true
		case r.Method == http.MethodPost && svc == "/git-upload-pack":
		case r.Method == http.MethodPost && svc == "/git-receive-pack":
			rt.push = true
		default:
			return rt, http.StatusForbidden, "the gateway serves only git smart HTTP fetch and push"
		}
		rt.path = "/" + rt.name + ".git" + svc
		rt.rawPath, rt.record = rt.path, "/"+rt.name+svc
	}
	return rt, 0, ""
}

func orSlash(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

// secretClientToken is the gateway token the client sent: its bearer, a Basic password (or
// user) that is one (git, through a credential helper), else its x-api-key. A bearer of the pdw
// CLI's shape, <client>:<token>, is its token: a container's pdw sends the run's gateway token so.
func secretClientToken(r *http.Request) string {
	if user, pass, ok := r.BasicAuth(); ok {
		if strings.HasPrefix(pass, "igt_") {
			return pass
		}
		return user
	}
	tok := clientToken(r)
	if _, after, ok := strings.Cut(tok, ":"); ok && strings.HasPrefix(after, "igt_") {
		return after
	}
	return tok
}

// secretError is a gateway-made error on a secret route: plain text for git (which prints it),
// else the JSON shape the provider routes use.
func secretError(w http.ResponseWriter, kind string, status int, typ, msg string) {
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "60")
	}
	if kind == SecretGit {
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Basic realm="intelligence gateway"`)
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "intelligence gateway: "+msg+" ("+typ+")\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}})
	_, _ = w.Write(b)
}

const (
	errApprovalPending = "intelligence_approval_pending"
	errNotConfigured   = "intelligence_not_configured"

	shellApproval = ". The owner decides on the Shells page (/shells) in Intelligence"
)

func (s *SecretRoutes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	kind, rest, ok := matchSecretRoute(r)
	if !ok {
		if s.Next == nil {
			http.NotFound(w, r)
			return
		}
		s.Next.ServeHTTP(w, r)
		return
	}
	start := s.now()
	rt, status, msg := parseSecretRoute(r, kind, rest)
	if status != 0 {
		typ := errForbidden
		if status == http.StatusNotFound {
			typ = "intelligence_not_found"
		}
		secretError(w, kind, status, typ, msg)
		return
	}
	ctx := r.Context()
	tok := secretClientToken(r)
	grant, host, ref := authenticate(ctx, r, tok, s.WhoIs, s.Verifier, s.TrustForwardedFromLoopback, s.TrustedForwarders, s.logf)
	if ref != nil {
		w.Header().Set(gatewayrelay.NotSentHeader, "1")
		secretError(w, kind, ref.status, ref.typ, ref.msg)
		s.logf("gateway: %s %s %s host=%q refused %d: %s", rt.provider(), r.Method, rt.record, host, ref.status, ref.msg)
		return
	}

	enableFullDuplex(w)
	// A hard revoke of the token cuts the request wherever it is (Cut).
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	r = r.WithContext(ctx)
	defer s.flights.track(grant.CredentialID, cancel)()
	defer s.Activity.Begin(grant.AccountID, grant.RunID)()

	rec := Record{AccountID: grant.AccountID, RunID: grant.RunID, BotID: grant.BotID, BotTurnID: grant.BotTurnID,
		RoutineID: grant.RoutineID, CredentialID: grant.CredentialID, Host: host,
		Provider: rt.provider(), Path: rt.record, StartedAt: start}
	defer func() { finishRecord(s.Recorder, s.logf, &rec, start, s.now()) }()
	refuse := func(status int, typ, msg string) {
		rec.Status, rec.ErrorType = status, typ
		w.Header().Set(gatewayrelay.NotSentHeader, "1")
		secretError(w, kind, status, typ, msg)
	}

	req := SecretRequest{Kind: kind, GatewayToken: tok, Host: host, Name: rt.name}
	switch kind {
	case SecretPDW:
		if !grant.AllowsPDW() {
			refuse(http.StatusForbidden, errForbidden, "this gateway token does not allow the pdw route")
			return
		}
		req.Name, req.Method, req.Path = "", r.Method, rt.path
	case SecretGit:
		req.Name, req.Repo, req.Push = "", rt.name, rt.push
		if !grant.AllowsGit(false) {
			refuse(http.StatusForbidden, errForbidden, "this gateway token does not allow the git route")
			return
		}
		if rt.push && !grant.AllowsGit(true) && grant.RunID != "" && grant.TrainID == "" && s.Pushes != nil {
			s.takePush(w, r, rt, grant, req, &rec, start, refuse)
			return
		}
		if rt.push {
			if !grant.AllowsGit(true) {
				refuse(http.StatusForbidden, errForbidden, "push needs the land route: this gateway token can only fetch")
				return
			}
			held := false
			if s.Leases != nil {
				var err error
				if grant.TrainID != "" {
					if tl, ok := s.Leases.(TrainLandLeases); ok {
						held, err = tl.HoldsTrain(ctx, grant.AccountID, grant.TrainID, rt.name)
					}
				} else {
					held, err = s.Leases.Holds(ctx, grant.AccountID, grant.RunID, rt.name)
				}
				if err != nil {
					s.logf("gateway: land lease of %s: %v", rt.name, err)
					refuse(http.StatusServiceUnavailable, errUnavailable, "the gateway cannot check the land lease right now")
					return
				}
			}
			if !held {
				refuse(http.StatusForbidden, errForbidden, "push refused: this run does not hold the land lease of "+rt.name+", or merging is switched off")
				return
			}
		}
	case SecretProxy:
		if !grant.AllowsSecret(rt.name) {
			refuse(http.StatusForbidden, errForbidden, "this gateway token does not allow the secrets/"+rt.name+" route")
			return
		}
		req.ApprovalID = strings.TrimSpace(r.Header.Get(approvalHeader))
	}

	// A PDW request is replayed once if PDW refuses the token (401): the broker replaces it.
	var body []byte
	if kind == SecretPDW && r.Body != nil && r.Body != http.NoBody {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxPDWBody+1))
		switch {
		case err != nil:
			refuse(http.StatusBadRequest, "intelligence_bad_request", "the gateway could not read the request body")
			return
		case len(b) > maxPDWBody:
			refuse(http.StatusRequestEntityTooLarge, "intelligence_bad_request", "a PDW request body is at most 1 MiB")
			return
		}
		body = b
	}
	for attempt := 0; ; attempt++ {
		sec, err := s.secret(ctx, grant.CredentialID, req)
		if err != nil {
			status, typ, msg := s.brokerRefusal(rt, err)
			if typ == errApprovalPending && grant.RunID == "" {
				msg += shellApproval // only a run and a shell session wait for one
			}
			refuse(status, typ, msg)
			return
		}
		up, ref := s.upstreamFor(r, rt, sec)
		if ref != nil {
			refuse(ref.status, ref.typ, ref.msg)
			return
		}
		if !s.forward(w, r, kind, up, body, kind == SecretPDW && attempt == 0, &rec, start) {
			return
		}
		req.Rejected = sec.credentialID // PDW refused the token, so did nothing: still not sent
	}
}

// takePush has the private Git server take a run's push. GitHub is only read for it, with the run's own read token.
func (s *SecretRoutes) takePush(w http.ResponseWriter, r *http.Request, rt secretRoute, grant gatewayauth.Grant, req SecretRequest, rec *Record, start time.Time,
	refuse func(int, string, string)) {
	req.Push = false
	sec, err := s.secret(r.Context(), grant.CredentialID, req)
	if err != nil {
		status, typ, msg := s.brokerRefusal(rt, err)
		refuse(status, typ, msg)
		return
	}
	up := s.GitHubUpstream
	if up == nil {
		up = &url.URL{Scheme: "https", Host: strings.TrimPrefix(GitHubUpstream, "https://")}
	}
	from := gitproxy.Remote{URL: strings.TrimSuffix(up.String(), "/") + "/" + rt.name + ".git",
		Authorization: "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+sec.value))}
	repo := "github.com/" + rt.name
	rec.Status = http.StatusOK
	if r.Method == http.MethodGet {
		s.Pushes.Refs(w, r, grant.AccountID, grant.RunID, repo, from)
	} else {
		s.Pushes.Receive(w, r, grant.AccountID, grant.RunID, repo, from)
	}
	ttfb := int(s.now().Sub(start).Milliseconds())
	rec.TTFB = &ttfb
}

// maxPDWBody bounds a /pdw/ request body, which the gateway holds to replay once: PDW's tools
// API takes small JSON.
const maxPDWBody = 1 << 20

// upstream is where a secret route's request goes and how the secret is put on it.
type upstream struct {
	target     *url.URL
	hostHeader string // "": the target's host
	inject     func(http.Header)
	needles    [][]byte // every spelling of the value a response could carry
}

// upstreamFor builds the upstream request's target and injection for sec, refusing a /secrets/
// request its proxy_rule does not allow.
func (s *SecretRoutes) upstreamFor(r *http.Request, rt secretRoute, sec Secret) (upstream, *httpRefusal) {
	u := upstream{needles: valueForms(sec.value)}
	switch rt.kind {
	case SecretPDW:
		u.target = joinUpstream(sec.base, rt)
		u.inject = func(h http.Header) { h.Set("Authorization", sec.header) }
		u.needles = append(u.needles, []byte(sec.header), []byte(strings.TrimPrefix(sec.header, "Bearer ")))
	case SecretGit:
		up := s.GitHubUpstream
		if up == nil {
			up = &url.URL{Scheme: "https", Host: strings.TrimPrefix(GitHubUpstream, "https://")}
		}
		u.target = joinUpstream(up, rt)
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + sec.value))
		u.inject = func(h http.Header) { h.Set("Authorization", "Basic "+basic) }
		u.needles = append(u.needles, []byte(basic))
	case SecretProxy:
		rule := sec.rule
		if len(rule.Methods) > 0 && !slices.Contains(rule.Methods, r.Method) {
			return u, &httpRefusal{http.StatusForbidden, errForbidden, rt.name + " may not be used with " + r.Method}
		}
		if !underPrefix(rt.path, rule.PathPrefix) {
			return u, &httpRefusal{http.StatusForbidden, errForbidden, rt.name + " may be used only under " + rule.PathPrefix}
		}
		up := &url.URL{Scheme: "https", Host: rule.Host}
		if s.SecretUpstream != nil {
			up = s.SecretUpstream(rule.Host)
		}
		u.target = joinUpstream(up, rt)
		name, tmpl, _ := strings.Cut(rule.Header, ":")
		name = strings.TrimSpace(name)
		filled := strings.Replace(strings.TrimSpace(tmpl), "{{value}}", sec.value, 1)
		u.inject = func(h http.Header) { h.Del(name); h.Set(name, filled) }
		u.needles = append(u.needles, []byte(filled))
		u.hostHeader = rule.Host
	}
	return u, nil
}

// errLeaseEnded: the broker answered with a lease that has already ended by the gateway's clock.
var errLeaseEnded = errors.New("the secret broker sent a lease that has ended")

// secret is the value for req. A /git/ token comes from the in-memory cache while it is fresh,
// else from the broker. A catalog proxy secret (/secrets/) and PDW are asked of the broker on
// every request, and never kept: each request needs the broker's current authority (the run's
// request, a live grant, the delivery, the run's or this use's approval, a live run credential and
// gateway token), so a revoked or expired grant stops the very next request, and a broker that
// cannot answer refuses it (fail closed). A value already fetched or a lease still live is never a
// stand-in for that decision.
func (s *SecretRoutes) secret(ctx context.Context, credential string, req SecretRequest) (Secret, error) {
	// PDW checks each method and path against the run's access, and answers from its own memory
	// once the child is minted. A delivery that used a per_use approval is one delivery.
	// A git push never uses the in-memory cache so every push hits the broker live and re-checks
	// the live lease and queue state.
	cacheable := req.Kind == SecretGit && !req.Push && req.ApprovalID == ""
	key := credential + "\x00" + req.Kind + "\x00" + req.Name + "\x00" + req.Repo
	if req.Push {
		key += "\x00push"
	}
	now := s.now()
	if cacheable {
		s.mu.Lock()
		c, ok := s.cache[key]
		s.mu.Unlock()
		if ok && now.Before(c.until) {
			return c.s, nil
		}
	}
	sec, err := s.Source.Secret(ctx, req)
	// The clock is read again: the broker's answer may have been slow, and a lease that ended
	// while it answered (at its deadline exactly, or past it) is not used.
	if err == nil && req.Kind == SecretProxy && !sec.expiresAt.IsZero() && !s.now().Before(sec.expiresAt) {
		return Secret{}, errLeaseEnded
	}
	if err != nil || !cacheable {
		return sec, err
	}
	ttl := s.CacheTTL
	if ttl <= 0 {
		ttl = DefaultSecretCacheTTL
	}
	until := now.Add(ttl)
	if !sec.expiresAt.IsZero() && sec.expiresAt.Add(-30*time.Second).Before(until) {
		until = sec.expiresAt.Add(-30 * time.Second)
	}
	if now.Before(until) {
		s.mu.Lock()
		if s.cache == nil {
			s.cache = map[string]cachedSecret{}
		}
		for k, c := range s.cache {
			if !now.Before(c.until) {
				delete(s.cache, k)
			}
		}
		s.cache[key] = cachedSecret{s: sec, until: until}
		s.mu.Unlock()
	}
	return sec, nil
}

// brokerRefusal turns the broker's answer into the gateway's: never with a value in it.
func (s *SecretRoutes) brokerRefusal(rt secretRoute, err error) (int, string, string) {
	var (
		denied  *secretbroker.DeniedError
		pending *secretbroker.PendingError
	)
	switch {
	case errors.As(err, &pending):
		return http.StatusForbidden, errApprovalPending, rt.provider() + " waits for approval " + pending.ApprovalID +
			" (" + pending.Scope + "); once approved, retry with the header " + approvalHeader + ": " + pending.ApprovalID
	case errors.As(err, &denied) && denied.Code == secretbroker.DeniedNoBotName:
		return http.StatusForbidden, gatewayrelay.NoBotNameError, denied.Reason
	case errors.As(err, &denied):
		return http.StatusForbidden, errForbidden, "the secret broker refused: " + denied.Reason
	case errors.Is(err, secretbroker.ErrUnauthorized):
		return http.StatusUnauthorized, errUnauthorized, "the secret broker did not accept this gateway token"
	case errors.Is(err, secretbroker.ErrBadRequest):
		return http.StatusBadRequest, "intelligence_bad_request", "the secret broker refused the request as malformed (an " + approvalHeader + " must be an approval id)"
	case errors.Is(err, secretbroker.ErrEngine):
		return http.StatusServiceUnavailable, errNotConfigured, "the secret broker cannot mint " + rt.provider() + " yet: its engine is not configured"
	}
	s.logf("gateway: %s from the secret broker: %v", rt.provider(), err)
	return http.StatusServiceUnavailable, errUnavailable, "the gateway cannot reach the secret broker right now"
}

// joinUpstream is base with the route's path under its own path, and the route's query.
func joinUpstream(base *url.URL, rt secretRoute) *url.URL {
	u := *base
	u.Path = strings.TrimSuffix(base.Path, "/") + rt.path
	u.RawPath = ""
	if base.RawPath != "" || rt.rawPath != rt.path {
		u.RawPath = strings.TrimSuffix(base.EscapedPath(), "/") + rt.rawPath
	}
	u.RawQuery = rt.rawQuery
	return &u
}

// underPrefix is whether path is prefix itself or below it, segment by segment: /v1 holds /v1 and
// /v1/x, not /v10. An empty prefix holds everything.
func underPrefix(path, prefix string) bool {
	if prefix == "" || prefix == "/" {
		return true
	}
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(path, prefix)
	}
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// valueForms are the spellings of a value a response could carry it in.
func valueForms(v string) [][]byte {
	forms := [][]byte{[]byte(v), []byte(base64.StdEncoding.EncodeToString([]byte(v))), []byte(base64.RawURLEncoding.EncodeToString([]byte(v)))}
	if q := url.QueryEscape(v); q != v {
		forms = append(forms, []byte(q))
	}
	return forms
}

// errEncoded: the upstream answered with an encoding the gateway cannot check for values.
var errEncoded = errors.New("upstream response encoding cannot be checked")

// errRetryToken: the upstream refused the injected token (401) and the request is to be sent again
// with a new one. Nothing was written to the client.
var errRetryToken = errors.New("upstream refused the token; retry")

// forward sends the request to up.target with the secret injected, and streams the response back
// with every occurrence of the value masked. body, when not nil, is the request body, held so it
// can be sent again. With retry401 set, an upstream 401 is not passed on: forward writes nothing
// and returns true, for the caller to retry with a new token.
func (s *SecretRoutes) forward(w http.ResponseWriter, r *http.Request, kind string, up upstream, body []byte, retry401 bool,
	rec *Record, start time.Time) (retry bool) {
	target, hostHeader, inject, needles := up.target, up.hostHeader, up.inject, up.needles
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	idle := s.IdleTimeout
	if idle <= 0 {
		idle = DefaultIdleTimeout
	}
	timer := time.AfterFunc(idle, func() { cancel(errIdle) })
	defer timer.Stop()

	in := r.WithContext(ctx)
	var sent atomic.Int64
	switch {
	case body != nil:
		in.Body = &countingBody{ReadCloser: io.NopCloser(bytes.NewReader(body)), n: &sent}
		in.ContentLength = int64(len(body))
	case r.Body != nil && r.Body != http.NoBody:
		in.Body = &countingBody{ReadCloser: r.Body, n: &sent}
	}
	var resp *redactor
	defer func() {
		rec.BytesUp = sent.Load()
		if resp == nil {
			return
		}
		rec.BytesDown = resp.n.Load()
		eof := resp.eof.Load()
		if !eof && rec.ErrorType == "" {
			switch {
			case errors.Is(context.Cause(ctx), errCut):
				rec.ErrorType = "revoked"
			case errors.Is(context.Cause(ctx), errIdle):
				rec.ErrorType = "upstream_idle"
			case r.Context().Err() != nil:
				rec.ErrorType = "client_closed"
			default:
				rec.ErrorType = "stream_cut"
			}
		}
	}()

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL = target
			out.Host = hostHeader
			stripClientHeaders(out.Header)
			out.Header.Del(approvalHeader)
			// The transport asks for gzip and decodes it, so the body can be checked.
			out.Header.Del("Accept-Encoding")
			inject(out.Header)
		},
		Transport:     s.upstreamTransport(),
		FlushInterval: -1,
		ModifyResponse: func(res *http.Response) error {
			ttfb := int(s.now().Sub(start).Milliseconds())
			rec.TTFB = &ttfb
			rec.Status = res.StatusCode
			if retry401 && res.StatusCode == http.StatusUnauthorized {
				return errRetryToken
			}
			if ce := res.Header.Get("Content-Encoding"); ce != "" && !strings.EqualFold(ce, "identity") {
				return errEncoded
			}
			res.Header.Del("Set-Cookie")
			res.Header.Del(gatewayrelay.NotSentHeader) // the gateway's word alone
			maskHeader(res.Header, needles)
			res.Trailer = nil
			resp = newRedactor(res.Body, needles)
			resp.timer, resp.idle = timer, idle
			res.Body = resp
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			switch {
			case errors.Is(err, errRetryToken):
				retry = true
			case errors.Is(context.Cause(ctx), errCut):
				rec.ErrorType, rec.Status = "revoked", http.StatusUnauthorized
				secretError(w, kind, http.StatusUnauthorized, errUnauthorized, "the gateway token was revoked")
			case r.Context().Err() != nil:
				rec.ErrorType = "client_closed"
			case errors.Is(context.Cause(ctx), errIdle):
				rec.ErrorType, rec.Status = "upstream_idle", http.StatusGatewayTimeout
				secretError(w, kind, http.StatusGatewayTimeout, errUpstreamUnreachable, "the upstream sent nothing for "+idle.String())
			case errors.Is(err, errEncoded):
				rec.ErrorType, rec.Status = "upstream_encoding", http.StatusBadGateway
				secretError(w, kind, http.StatusBadGateway, errUpstreamUnreachable, "the upstream sent a body encoding the gateway cannot check")
			default:
				// The error can name the upstream URL, never the value: it is in a header.
				s.logf("gateway: %s upstream: %v", rec.Provider, err)
				rec.ErrorType, rec.Status = "upstream_unreachable", http.StatusBadGateway
				secretError(w, kind, http.StatusBadGateway, errUpstreamUnreachable, "the gateway could not reach the upstream")
			}
		},
		ErrorLog: log.New(logWriter{s.logf}, "gateway: ", 0),
	}
	rp.ServeHTTP(w, in)
	return retry
}

// maskHeader masks every value form in the response's header values.
func maskHeader(h http.Header, needles [][]byte) {
	for _, vs := range h {
		for i, v := range vs {
			b := []byte(v)
			if maskAll(b, needles) {
				vs[i] = string(b) // vs shares h[k]'s backing array
			}
		}
	}
}

// maskAll overwrites each occurrence of a needle in b with '*', in place, and says whether it did.
func maskAll(b []byte, needles [][]byte) bool {
	masked := false
	for _, n := range needles {
		if len(n) == 0 {
			continue
		}
		for off := 0; off < len(b); {
			i := bytes.Index(b[off:], n)
			if i < 0 {
				break
			}
			for j := off + i; j < off+i+len(n); j++ {
				b[j] = '*'
			}
			masked = true
			off += i + len(n)
		}
	}
	return masked
}

// redactor is a response body as the container is sent it: each occurrence of a needle is
// masked with '*' of the same length (so Content-Length still holds), even across reads. It holds
// back only a tail that could start a needle, so a stream's events go out as they come.
type redactor struct {
	src     io.ReadCloser
	needles [][]byte
	buf     []byte
	pending []byte // read, masked, but possibly the start of a needle
	out     []byte // ready for the client
	err     error
	n       atomic.Int64
	eof     atomic.Bool
	timer   *time.Timer
	idle    time.Duration
}

func newRedactor(src io.ReadCloser, needles [][]byte) *redactor {
	return &redactor{src: src, needles: needles, buf: make([]byte, 32<<10)}
}

func (r *redactor) Read(p []byte) (int, error) {
	for len(r.out) == 0 {
		if r.err != nil {
			if len(r.pending) > 0 {
				r.out, r.pending = r.pending, nil
				continue
			}
			if errors.Is(r.err, io.EOF) {
				r.eof.Store(true)
			}
			return 0, r.err
		}
		n, err := r.src.Read(r.buf)
		if n > 0 && r.timer != nil {
			r.timer.Reset(r.idle)
		}
		r.err = err
		r.pending = append(r.pending, r.buf[:n]...)
		maskAll(r.pending, r.needles)
		if r.err != nil {
			continue
		}
		hold := r.heldTail()
		ready := len(r.pending) - hold
		r.out = append([]byte(nil), r.pending[:ready]...)
		r.pending = append(r.pending[:0], r.pending[ready:]...)
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	r.n.Add(int64(n))
	return n, nil
}

// heldTail is the length of the longest tail of pending that is a proper start of a needle.
func (r *redactor) heldTail() int {
	best := 0
	for _, nd := range r.needles {
		for k := min(len(nd)-1, len(r.pending)); k > best; k-- {
			if bytes.Equal(r.pending[len(r.pending)-k:], nd[:k]) {
				best = k
				break
			}
		}
	}
	return best
}

func (r *redactor) Close() error { return r.src.Close() }

// Drain waits for Next's WebSocket sessions (SessionDrainer), if it holds any.
func (s *SecretRoutes) Drain(ctx context.Context) error {
	if d, ok := s.Next.(SessionDrainer); ok {
		return d.Drain(ctx)
	}
	return nil
}
