package secretbroker

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// The github_app engine mints GitHub App installation tokens scoped to one repository, with the
// least permissions a profile needs, and deletes each one upstream when its run credential is
// revoked (or its land lease ends). The App's private key is a sealed root (GitHubAppKeyRoot); the
// broker signs the App's JWT with it for each mint and never hands it out.
//
// A container gets only read tokens, through agent.sock and `intelligence git-credential`
// (GitHubCredential). Land (write) tokens go only to the gateway's /git/ route (GitHubProxy), and
// only while the run holds the repository's land lease.

// GitHubAppKeyRoot is the sealed root that holds the App's private key (PEM), per account:
// `intelligence secret-broker put-root -account N -name github_app_key < app.pem`.
const GitHubAppKeyRoot = "github_app_key"

// githubRefreshBefore: a token with less than this left is not handed out again; a new one is
// minted.
const githubRefreshBefore = 10 * time.Minute

// githubProfiles are the permissions each profile asks for, and all a token may have. Never
// workflows (a pushed workflow could read CI secrets), administration, secrets or actions:write.
var githubProfiles = map[string]map[string]string{
	"read": {"contents": "read", "metadata": "read"},
	"land": {"contents": "write", "metadata": "read"},
}

// ErrGitHub is GitHub failing or refusing a token request; it never carries a token.
var ErrGitHub = errors.New("GitHub did not mint the token")

// GitHubConfig is how the engine reaches GitHub as the App: BROKER_GITHUB_APP_ID and, for GitHub
// Enterprise or tests, BROKER_GITHUB_API_URL (default https://api.github.com).
type GitHubConfig struct {
	AppID  string
	APIURL string
	HTTP   *http.Client
}

// GitHubApp is the github_app engine. It holds no key: each mint opens the account's sealed
// github_app_key root, so a key put again takes effect at once.
type GitHubApp struct {
	appID string
	api   *url.URL
	http  *http.Client
}

var appIDRE = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

// NewGitHubApp checks c and makes the engine. The API must be https (http only on loopback).
func NewGitHubApp(c GitHubConfig) (*GitHubApp, error) {
	if !appIDRE.MatchString(c.AppID) {
		return nil, errors.New("BROKER_GITHUB_APP_ID must be the GitHub App's numeric id")
	}
	raw := c.APIURL
	if raw == "" {
		raw = "https://api.github.com"
	}
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname()))) {
		return nil, errors.New("BROKER_GITHUB_API_URL must be an https URL (http only on loopback)")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &GitHubApp{appID: c.AppID, api: u, http: hc}, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// parseGitHubAppKey reads the App's private key: PKCS#1 (as GitHub hands it out) or PKCS#8 PEM,
// RSA of at least 2048 bits.
func parseGitHubAppKey(b []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, errors.New("the GitHub App key is not PEM")
	}
	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("the GitHub App key is not a PKCS#1 RSA key")
		}
		key = k
	case "PRIVATE KEY":
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		rk, ok := k.(*rsa.PrivateKey)
		if err != nil || !ok {
			return nil, errors.New("the GitHub App key is not a PKCS#8 RSA key")
		}
		key = rk
	default:
		return nil, errors.New("the GitHub App key is not an RSA private key")
	}
	if key.N.BitLen() < 2048 {
		return nil, errors.New("the GitHub App key is shorter than 2048 bits")
	}
	return key, nil
}

// jwt is the App's JWT (RS256): issued a minute back for clock drift, valid nine minutes on,
// under GitHub's ten.
func (a *GitHubApp) jwt(key *rsa.PrivateKey, now time.Time) (string, error) {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	signing := enc(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." +
		enc(map[string]any{"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": a.appID})
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// call sends one API request with bearer auth and decodes a JSON answer into out (when not nil).
// It returns the status; errors never carry auth.
func (a *GitHubApp) call(ctx context.Context, method, path, auth string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.api.String()+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "intelligence-secret-broker")
	req.Header.Set("Authorization", "Bearer "+auth)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%w: %s %s: %v", ErrGitHub, method, path, errors.Unwrap(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if out != nil && resp.StatusCode/100 == 2 {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("%w: %s %s: unreadable answer", ErrGitHub, method, path)
		}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, nil
}

// minted is an installation token as GitHub returned it.
type minted struct {
	token        Value
	expiresAt    time.Time
	installation int64
	permissions  map[string]string
}

// mint asks GitHub for a token to owner/name only, with perms. A token GitHub returns with more
// than asked (another permission, a higher level, another repository) is deleted at once and
// refused.
func (a *GitHubApp) mint(ctx context.Context, key *rsa.PrivateKey, now time.Time, repo string, perms map[string]string) (minted, error) {
	owner, name := githubOwnerName(repo)
	jwt, err := a.jwt(key, now)
	if err != nil {
		return minted{}, err
	}
	var inst struct {
		ID int64 `json:"id"`
	}
	status, err := a.call(ctx, http.MethodGet, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name)+"/installation", jwt, nil, &inst)
	switch {
	case err != nil:
		return minted{}, err
	case status == http.StatusNotFound:
		return minted{}, &DeniedError{Reason: "the GitHub App is not installed on " + repo + " (or cannot see it): install it there, with access to that repository"}
	case status != http.StatusOK || inst.ID <= 0:
		return minted{}, fmt.Errorf("%w: installation lookup for %s answered %d", ErrGitHub, repo, status)
	}
	var out struct {
		Token        string            `json:"token"`
		ExpiresAt    time.Time         `json:"expires_at"`
		Permissions  map[string]string `json:"permissions"`
		Repositories []struct {
			Name string `json:"name"`
		} `json:"repositories"`
	}
	status, err = a.call(ctx, http.MethodPost, "/app/installations/"+strconv.FormatInt(inst.ID, 10)+"/access_tokens", jwt,
		map[string]any{"repositories": []string{name}, "permissions": perms}, &out)
	switch {
	case err != nil:
		return minted{}, err
	case status == http.StatusUnprocessableEntity || status == http.StatusForbidden:
		return minted{}, &DeniedError{Reason: "GitHub refused a token to " + repo + " (" + strconv.Itoa(status) + "): the App's installation may not include that repository or those permissions"}
	case status != http.StatusCreated || out.Token == "" || out.ExpiresAt.IsZero():
		return minted{}, fmt.Errorf("%w: token for %s answered %d", ErrGitHub, repo, status)
	}
	m := minted{token: Value{s: out.Token}, expiresAt: out.ExpiresAt.UTC(), installation: inst.ID, permissions: out.Permissions}
	if tooMuch(out.Permissions, perms) == "" && len(out.Repositories) == 1 && strings.EqualFold(out.Repositories[0].Name, name) {
		return m, nil
	}
	if _, err := a.revoke(ctx, m.token); err != nil {
		return minted{}, fmt.Errorf("%w: GitHub gave a token to %s with more than asked, and deleting it failed: %v", ErrGitHub, repo, err)
	}
	return minted{}, fmt.Errorf("%w: GitHub gave a token to %s with more than asked; it was deleted", ErrGitHub, repo)
}

// tooMuch says what got has beyond asked ("" when nothing): another permission or a higher level.
func tooMuch(got, asked map[string]string) string {
	level := map[string]int{"read": 1, "write": 2, "admin": 3}
	for _, k := range slices.Sorted(maps.Keys(got)) {
		a, ok := asked[k]
		if !ok || level[got[k]] == 0 || level[got[k]] > level[a] {
			return k + ":" + got[k]
		}
	}
	return ""
}

// revoke deletes the token upstream (DELETE /installation/token, with the token itself): ok, or
// already_expired when GitHub no longer takes it.
func (a *GitHubApp) revoke(ctx context.Context, token Value) (string, error) {
	status, err := a.call(ctx, http.MethodDelete, "/installation/token", token.Reveal(), nil, nil)
	switch {
	case err != nil:
		return "", err
	case status == http.StatusNoContent:
		return "ok", nil
	case status == http.StatusUnauthorized:
		return "already_expired", nil
	}
	return "", fmt.Errorf("%w: GitHub answered %d", ErrGitHub, status)
}

var (
	githubOwnerRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,38})$`)
	githubRepoRE  = regexp.MustCompile(`^[a-z0-9._-]{1,100}$`)
)

// normalizeRepo is repo as github.com/<owner>/<name>, lower case, without .git: what tokens,
// grants and leases are keyed by. ok is false for anything else.
func normalizeRepo(repo string) (string, bool) {
	r := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(repo), "/"))
	r = strings.TrimSuffix(r, ".git")
	parts := strings.Split(r, "/")
	if len(parts) != 3 || parts[0] != "github.com" || !githubOwnerRE.MatchString(parts[1]) ||
		!githubRepoRE.MatchString(parts[2]) || parts[2] == "." || parts[2] == ".." {
		return "", false
	}
	return r, true
}

func githubOwnerName(repo string) (string, string) {
	parts := strings.Split(repo, "/")
	return parts[1], parts[2]
}

// GitHubCredentialRequest is a container's request for a read token, which the host agent
// forwards from agent.sock (`intelligence git-credential get`) with the run credential, its host
// and the container's id. There is no write profile: a container never gets one.
type GitHubCredentialRequest struct {
	RunToken    string `json:"run_token"`
	Host        string `json:"host"`
	ContainerID string `json:"container_id"`
	Repo        string `json:"repo"`              // github.com/<owner>/<repo>
	Profile     string `json:"profile,omitempty"` // "" or read
}

// GitHubProxyRequest is the gateway's request for a token to serve its /git/ route: read (clone
// and fetch) with the git route, land (push) with the git and land routes, while the run holds
// the repository's land lease.
type GitHubProxyRequest struct {
	GatewayToken string `json:"gateway_token"`
	Host         string `json:"host"`
	Repo         string `json:"repo"`
	Profile      string `json:"profile"` // read or land
}

// GitHubToken is one installation token, for one repository and profile.
type GitHubToken struct {
	Repo         string    `json:"repo"`
	Profile      string    `json:"profile"`
	Delivery     string    `json:"delivery"` // credential_helper (container) or proxy (gateway)
	Token        Value     `json:"-"`
	CredentialID string    `json:"derived_credential_id"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// GitHubCredential gives a run's container a read token to repo: its run's repository, or one the
// catalog grants it (requested ∩ granted, like any catalog entry).
func (b *Broker) GitHubCredential(ctx context.Context, req GitHubCredentialRequest) (GitHubToken, error) {
	hash, ok := runcreds.HashRunToken(req.RunToken)
	if !ok || req.Host == "" || req.ContainerID == "" {
		return GitHubToken{}, ErrUnauthorized
	}
	repo, ok := normalizeRepo(req.Repo)
	if !ok || (req.Profile != "" && req.Profile != "read") {
		return GitHubToken{}, ErrBadRequest
	}
	rt, err := b.liveGitHubRoot(ctx, `token_hash = $1`, hash)
	if err != nil {
		return GitHubToken{}, err
	}
	if rt.Host != req.Host || rt.ContainerID != req.ContainerID {
		return GitHubToken{}, ErrUnauthorized
	}
	if rt.Owner.ShellID != "" {
		p, err := b.shellPrincipals(ctx, b.DB, rt.AccountID, rt.Owner.ShellID)
		if err != nil {
			return GitHubToken{}, err
		}
		if p.personal {
			return GitHubToken{}, errShellRoot
		}
	}
	return b.githubToken(ctx, rt, repo, "read", "credential_helper")
}

// GitHubProxy gives the gateway a token for its /git/ route.
func (b *Broker) GitHubProxy(ctx context.Context, req GitHubProxyRequest) (GitHubToken, error) {
	repo, ok := normalizeRepo(req.Repo)
	if !ok || (req.Profile != "read" && req.Profile != "land") {
		return GitHubToken{}, ErrBadRequest
	}
	hash, ok := runcreds.HashGatewayToken(req.GatewayToken)
	if !ok || req.Host == "" {
		return GitHubToken{}, ErrUnauthorized
	}
	rt, routes, err := b.gatewayGitHubRoot(ctx, hash, req.Host)
	if err != nil {
		return GitHubToken{}, err
	}
	var denied *DeniedError
	switch {
	case !slices.Contains(routes, "git"):
		denied = &DeniedError{Reason: "the gateway token does not allow the git route"}
	case req.Profile == "land" && !slices.Contains(routes, "land"):
		denied = &DeniedError{Reason: "the gateway token does not allow the land route: only the land step pushes"}
	}
	if denied != nil {
		_ = b.audit(ctx, b.DB, event{account: rt.AccountID, kind: "deny", root: rt, name: repo, delivery: "proxy", detail: denied.Reason})
		return GitHubToken{}, denied
	}
	return b.githubToken(ctx, rt, repo, req.Profile, "proxy")
}

func (b *Broker) githubToken(ctx context.Context, rt root, repo, profile, delivery string) (GitHubToken, error) {
	t, err := b.githubAuthorize(ctx, rt, repo, profile, delivery)
	var denied *DeniedError
	if errors.As(err, &denied) {
		_ = b.audit(ctx, b.DB, event{account: rt.AccountID, kind: "deny", root: rt, name: repo, delivery: delivery, detail: profile + ": " + denied.Reason})
	}
	return t, err
}

func githubTokenAAD(account int64, derivedID string) string {
	return "secret_github_tokens:" + strconv.FormatInt(account, 10) + ":" + derivedID
}

func (b *Broker) githubLandLeaseIn(ctx context.Context, q querier, rt root, repo string, now time.Time) (string, error) {
	var id string
	var err error
	if rt.Owner.TrainID != "" {
		err = q.QueryRow(ctx, `SELECT id::text FROM repo_land_leases
			WHERE account_id = $1 AND lower(repo) = lower($2) AND train_id = $3::uuid AND released_at IS NULL AND expires_at > $4`,
			rt.AccountID, repo, rt.Owner.TrainID, now).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", &DeniedError{Reason: "this merge train does not hold the land lease of " + repo + ": a write token is minted only for the land step"}
		}
	} else {
		err = q.QueryRow(ctx, `SELECT id::text FROM repo_land_leases
			WHERE account_id = $1 AND repo = $2 AND run_id = $3::uuid AND released_at IS NULL AND expires_at > $4`,
			rt.AccountID, repo, nullable(rt.Owner.RunID), now).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", &DeniedError{Reason: "this run does not hold the land lease of " + repo + ": a write token is minted only for the land step"}
		}
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

func (b *Broker) recheckLandIn(ctx context.Context, tx pgx.Tx, rt root, repo, wantLease string) error {
	cur, err := b.liveGitHubRootIn(ctx, tx, `id = $1::uuid`, rt.ID)
	if err != nil {
		return err
	}
	if cur.Host != rt.Host || cur.AccountID != rt.AccountID {
		return ErrUnauthorized
	}
	if err := b.githubAllowedIn(ctx, tx, cur, repo); err != nil {
		return err
	}
	leaseID, err := b.githubLandLeaseIn(ctx, tx, cur, repo, b.now())
	if err != nil {
		return err
	}
	if leaseID != wantLease {
		return &DeniedError{Reason: "the land lease of " + repo + " changed while minting the write token"}
	}
	return nil
}

func (b *Broker) githubAuthorize(ctx context.Context, rt root, repo, profile, delivery string) (GitHubToken, error) {
	if b.GitHub == nil {
		return GitHubToken{}, ErrEngine
	}
	if err := b.githubAllowed(ctx, rt, repo); err != nil {
		return GitHubToken{}, err
	}
	now := b.now()
	var lease *string
	if profile == "land" {
		id, err := b.githubLandLeaseIn(ctx, b.DB, rt, repo, now)
		if err != nil {
			return GitHubToken{}, err
		}
		lease = &id
	}
	t := GitHubToken{Repo: repo, Profile: profile, Delivery: delivery}
	// A live token with more than ten minutes left is handed out again.
	var sealed []byte
	err := b.DB.QueryRow(ctx, `SELECT d.id::text, d.expires_at, t.sealed
		FROM derived_credentials d JOIN secret_github_tokens t ON t.derived_credential_id = d.id
		WHERE d.run_credential_id = $1::uuid AND d.kind = 'github_installation' AND d.revoked_at IS NULL AND d.delivery = $2
		  AND t.repo = $3 AND t.profile = $4 AND t.sealed IS NOT NULL AND d.expires_at > $5
		  AND t.land_lease_id IS NOT DISTINCT FROM $6::uuid
		ORDER BY d.minted_at DESC LIMIT 1`, rt.ID, delivery, repo, profile, now.Add(githubRefreshBefore), lease).
		Scan(&t.CredentialID, &t.ExpiresAt, &sealed)
	switch {
	case err == nil:
		plain, err := b.Box.Open(sealed, githubTokenAAD(rt.AccountID, t.CredentialID))
		if err != nil {
			return GitHubToken{}, errors.New("a sealed GitHub token does not open with BROKER_SEALING_KEY")
		}
		t.Token = Value{s: string(plain)}
		err = pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
			if profile == "land" && lease != nil {
				if err := b.recheckLandIn(ctx, tx, rt, repo, *lease); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE derived_credentials SET last_used_at = $2 WHERE id = $1::uuid`, t.CredentialID, now); err != nil {
				return err
			}
			return b.audit(ctx, tx, event{account: rt.AccountID, kind: "fetch", root: rt, derived: t.CredentialID, name: repo, delivery: delivery, detail: profile})
		})
		if err != nil {
			return GitHubToken{}, err
		}
		return t, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return GitHubToken{}, err
	}
	pemKey, err := b.Root(ctx, rt.AccountID, GitHubAppKeyRoot)
	if errors.Is(err, ErrNotFound) {
		return GitHubToken{}, fmt.Errorf("%w: no GitHub App key is sealed for this account (put-root -name %s)", ErrEngine, GitHubAppKeyRoot)
	}
	if err != nil {
		return GitHubToken{}, err
	}
	key, err := parseGitHubAppKey([]byte(pemKey.Reveal()))
	if err != nil {
		return GitHubToken{}, fmt.Errorf("%w: %v", ErrEngine, err)
	}
	perms := githubProfiles[profile]
	m, err := b.GitHub.mint(ctx, key, now, repo, perms)
	if err != nil {
		return GitHubToken{}, err
	}
	t.Token, t.ExpiresAt = m.token, m.expiresAt.Truncate(time.Microsecond)
	permsJSON, err := json.Marshal(m.permissions)
	if err != nil {
		return GitHubToken{}, err
	}
	err = pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		// Re-verify the root credential, queue/train authorization, and live land lease inside the
		// commit tx after the slow GitHub mint call; any failure rolls back and triggers immediate
		// upstream token revocation below.
		if profile == "land" && lease != nil {
			if err := b.recheckLandIn(ctx, tx, rt, repo, *lease); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO derived_credentials
			(account_id, run_credential_id, kind, host, upstream_ref, delivery, minted_at, expires_at)
			VALUES ($1, $2::uuid, 'github_installation', $3, $4, $5, $6, $7) RETURNING id::text`,
			rt.AccountID, rt.ID, rt.Host, repo, delivery, now, t.ExpiresAt).Scan(&t.CredentialID); err != nil {
			return err
		}
		sealed, err := b.Box.Seal([]byte(m.token.Reveal()), githubTokenAAD(rt.AccountID, t.CredentialID))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO secret_github_tokens
			(derived_credential_id, account_id, repo, profile, installation_id, permissions, land_lease_id, sealed, minted_at, expires_at)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7::uuid, $8, $9, $10)`,
			t.CredentialID, rt.AccountID, repo, profile, m.installation, permsJSON, lease, sealed, now, t.ExpiresAt); err != nil {
			return err
		}
		detail := profile + " (" + permString(m.permissions) + "), installation " + strconv.FormatInt(m.installation, 10)
		if err := b.audit(ctx, tx, event{account: rt.AccountID, kind: "mint", root: rt, derived: t.CredentialID, name: repo, delivery: delivery, detail: detail}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE derived_credentials SET last_used_at = $2 WHERE id = $1::uuid`, t.CredentialID, now); err != nil {
			return err
		}
		return b.audit(ctx, tx, event{account: rt.AccountID, kind: "fetch", root: rt, derived: t.CredentialID, name: repo, delivery: delivery, detail: profile})
	})
	if err != nil {
		// Not recorded, so nothing would revoke it: delete it now.
		_, _ = b.GitHub.revoke(context.WithoutCancel(ctx), m.token)
		return GitHubToken{}, err
	}
	return t, nil
}

func permString(p map[string]string) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(p)) {
		parts = append(parts, k+":"+p[k])
	}
	return strings.Join(parts, ", ")
}

// githubAllowed is whether rt's run or container merge train may reach repo: for a train, only its
// own releasing container train on a confirmed, unstopped land queue (never the secret catalog);
// for a run, its own repository (workflow_runs.repo_url), or a github_app catalog entry named repo
// that the run requested and was granted, approved when its approval is per_run.
func (b *Broker) githubAllowed(ctx context.Context, rt root, repo string) error {
	return b.githubAllowedIn(ctx, b.DB, rt, repo)
}

func (b *Broker) githubAllowedIn(ctx context.Context, q querier, rt root, repo string) error {
	if rt.Owner.TrainID != "" {
		var ok bool
		err := q.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1
			FROM repo_merge_trains t
			JOIN repo_queue_settings s ON s.account_id = t.account_id AND lower(s.repo) = lower(t.repo)
			WHERE t.id = $1::uuid
			  AND t.account_id = $2
			  AND t.state = 'releasing'
			  AND t.runtime = 'container'
			  AND t.host = $3
			  AND lower(t.repo) = lower($4)
			  AND s.mode = 'land'
			  AND s.file_mode = 'land'
			  AND NOT s.stopped
			  AND s.land_confirmed_at IS NOT NULL
			  AND s.land_confirmed_write = s.updated_at
			  AND s.land_seal IS NOT NULL
			  AND s.land_binding IS NOT NULL
		) OR EXISTS ( -- the merge of a branch that a run pushed, which needs no setup of its repository
			SELECT 1 FROM repo_merge_trains t
			WHERE t.id = $1::uuid AND t.account_id = $2 AND t.state = 'merging' AND t.runtime = 'container' AND t.merge_branch_id IS NOT NULL
			  AND t.host = $3 AND lower(t.repo) = lower($4)
			  AND NOT EXISTS (SELECT 1 FROM merge_switch w WHERE w.account_id = t.account_id AND w.stopped)
		)`, rt.Owner.TrainID, rt.AccountID, rt.Host, repo).Scan(&ok)
		if err != nil {
			return err
		}
		if !ok {
			return &DeniedError{Reason: "this merge train is not authorised to access " + repo + ": it must be a releasing container train on this host for a confirmed, unstopped land queue"}
		}
		return nil
	}
	if rt.Owner.ShellID != "" {
		return b.shellGitHub(ctx, q, rt, repo)
	}
	if rt.Owner.RunID != "" {
		var own string
		if err := q.QueryRow(ctx, `SELECT coalesce(repo_url, '') FROM workflow_runs WHERE id = $1::uuid AND account_id = $2`,
			rt.Owner.RunID, rt.AccountID).Scan(&own); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if n, ok := normalizeRepo(own); ok && n == repo {
			return nil
		}
	}
	var engine string
	err := q.QueryRow(ctx, `SELECT engine FROM secret_catalog WHERE account_id = $1 AND name = $2`, rt.AccountID, repo).Scan(&engine)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && engine != "github_app") {
		return &DeniedError{Reason: repo + " is not granted to this run: it is not the run's repository, and the secret catalog does not list it (add it as a github_app entry and grant it)"}
	}
	if err != nil {
		return err
	}
	run := rt.Owner.args()
	var requested *string
	err = q.QueryRow(ctx, `SELECT delivery FROM secret_requests
		WHERE run_id = $1::uuid AND name = $2 AND source <> 'repo'`, // a repository's file never asks for another
		run, repo).Scan(&requested)
	if errors.Is(err, pgx.ErrNoRows) {
		return &DeniedError{Reason: repo + " is not granted to this run: it was not requested by this run's workflow"}
	}
	if err != nil {
		return err
	}
	p, err := b.principals(ctx, q, rt.AccountID, rt.Owner)
	if err != nil {
		return err
	}
	r, err := b.resolve(ctx, q, rt.AccountID, p, Requested{Name: repo})
	if err != nil {
		return err
	}
	switch r.approval {
	case "none":
		return nil
	case "per_run":
		id, status, err := b.runApproval(ctx, q, rt.AccountID, rt.Owner, r.ID, "", "")
		if err != nil {
			return err
		}
		switch status {
		case "approved":
			return nil
		case "pending":
			return &PendingError{ApprovalID: id, Scope: "per_run"}
		}
		return &DeniedError{Reason: repo + " was denied for this run"}
	}
	return &DeniedError{Reason: repo + " is granted per_use, which a repository cannot be: grant it with approval none or per_run"}
}

// sweepGitHub finishes installation tokens: those past their expiry, those of a land lease that
// ended, and those of a revoked run credential (the cascade revokes them in the database) are
// deleted upstream, with a revoke event. A failed delete keeps the sealed token and is tried
// again on the next sweep until the token expires on its own. It returns how many tokens it
// finished or first failed.
func (b *Broker) sweepGitHub(ctx context.Context, now time.Time) (int, error) {
	// Past their expiry; of a land lease that ended; of a root revoked while they were minted.
	if _, err := b.DB.Exec(ctx, `UPDATE derived_credentials SET revoked_at = expires_at
		WHERE kind = 'github_installation' AND revoked_at IS NULL AND expires_at <= $1`, now); err != nil {
		return 0, err
	}
	if _, err := b.DB.Exec(ctx, `UPDATE derived_credentials d SET revoked_at = $1
		FROM secret_github_tokens t LEFT JOIN repo_land_leases l ON l.id = t.land_lease_id
		WHERE t.derived_credential_id = d.id AND d.revoked_at IS NULL AND t.profile = 'land'
		  AND (l.id IS NULL OR l.released_at IS NOT NULL OR l.expires_at <= $1)`, now); err != nil {
		return 0, err
	}
	if _, err := b.DB.Exec(ctx, `UPDATE derived_credentials d SET revoked_at = rc.revoked_at
		FROM run_credentials rc
		WHERE rc.id = d.run_credential_id AND rc.revoked_at IS NOT NULL
		  AND d.kind = 'github_installation' AND d.revoked_at IS NULL`); err != nil {
		return 0, err
	}
	rows, err := b.DB.Query(ctx, `SELECT d.id::text, d.account_id, d.delivery, d.expires_at, d.revoke_result, t.sealed, t.repo, t.profile,
			rc.id::text, coalesce(rc.run_id::text, ''), rc.host, rc.container_id,
			coalesce(rc.revoke_reason, '')
		FROM derived_credentials d
		JOIN secret_github_tokens t ON t.derived_credential_id = d.id
		JOIN run_credentials rc ON rc.id = d.run_credential_id
		WHERE d.kind = 'github_installation' AND d.revoked_at IS NOT NULL
		  AND (d.revoke_result = '' OR (d.revoke_result LIKE 'failed:%' AND t.sealed IS NOT NULL))
		ORDER BY d.revoked_at LIMIT 500`)
	if err != nil {
		return 0, err
	}
	type todo struct {
		id, delivery, prev, repo, profile, reason string
		account                                   int64
		expires                                   time.Time
		sealed                                    []byte
		root                                      root
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (todo, error) {
		var d todo
		return d, row.Scan(&d.id, &d.account, &d.delivery, &d.expires, &d.prev, &d.sealed, &d.repo, &d.profile,
			&d.root.ID, &d.root.Owner.RunID, &d.root.Host, &d.root.ContainerID, &d.reason)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, d := range list {
		why := "token expired"
		switch {
		case d.reason != "":
			why = "run credential revoked: " + d.reason
		case d.profile == "land" && now.Before(d.expires):
			why = "land lease ended"
		}
		result, clear := "already_expired", true
		switch {
		case !now.Before(d.expires) || d.sealed == nil:
		case b.GitHub == nil:
			result, clear = "failed:no github_app engine to delete it with", false
		default:
			plain, err := b.Box.Open(d.sealed, githubTokenAAD(d.account, d.id))
			if err != nil {
				result = "failed:the sealed token does not open with BROKER_SEALING_KEY"
				break
			}
			r, err := b.GitHub.revoke(ctx, Value{s: string(plain)})
			if err != nil {
				result, clear = "failed:"+strings.TrimPrefix(err.Error(), ErrGitHub.Error()+": "), false
			} else {
				result = r
			}
		}
		changed := d.prev == "" || !strings.HasPrefix(result, "failed:")
		if !changed {
			continue
		}
		err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE derived_credentials SET revoke_result = $2 WHERE id = $1::uuid AND revoke_result = $3`, d.id, result, d.prev)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			if clear {
				if _, err := tx.Exec(ctx, `UPDATE secret_github_tokens SET sealed = NULL WHERE derived_credential_id = $1::uuid`, d.id); err != nil {
					return err
				}
			}
			n++
			detail := why + ": deleted upstream"
			switch {
			case result == "already_expired":
				detail = why + ": already expired upstream"
			case strings.HasPrefix(result, "failed:"):
				detail = why + ": delete " + result + " (tried again until it expires)"
			}
			return b.audit(ctx, tx, event{account: d.account, kind: "revoke", root: d.root, derived: d.id, name: d.repo, delivery: d.delivery, detail: d.profile + " token, " + detail})
		})
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// GitHubCheckRepoRequest asks the broker to inspect a repository using the account's github_app
// installation (BROKER_GITHUB_APP_ID + sealed github_app_key): installation permissions, branch
// protection rules, tip SHA, and /.intelligence/queue.txt + /.intelligence/release.json on Branch.
type GitHubCheckRepoRequest struct {
	AccountID int64  `json:"account_id"`
	Repo      string `json:"repo"`             // github.com/<owner>/<name>
	Branch    string `json:"branch,omitempty"` // "": repository's default branch
	// History asks for the branch's newest commits and nothing else of the repository's setup.
	History bool `json:"history,omitempty"`
}

// GitHubCommit is one commit of a branch's history, newest first in GitHubRepoCheck.History.
type GitHubCommit struct {
	SHA         string    `json:"sha"`
	Parents     []string  `json:"parents,omitempty"`
	Title       string    `json:"title,omitempty"` // the first line of its message
	CommittedAt time.Time `json:"committed_at"`
}

// githubHistory is how many commits a branch's history is read back.
const githubHistory = 100

// GitHubRepoFile is one configuration file read from the repository's branch.
type GitHubRepoFile struct {
	Found   bool   `json:"found"`
	Content string `json:"content,omitempty"`
	SHA     string `json:"sha,omitempty"`
	Error   string `json:"error,omitempty"`
}

// GitHubRepoCheck is the result of inspecting a repository's GitHub App installation, branch
// protection rules, and queue/release config files. Never carries a token.
type GitHubRepoCheck struct {
	OK          bool              `json:"ok"`
	Code        string            `json:"code,omitempty"`
	Reason      string            `json:"reason,omitempty"`
	AppID       string            `json:"app_id,omitempty"`
	Repo        string            `json:"repo"`
	Branch      string            `json:"branch,omitempty"`
	BaseSHA     string            `json:"base_sha,omitempty"`
	Permissions map[string]string `json:"permissions,omitempty"`
	Rules       []string          `json:"rules,omitempty"`
	Bypass      string            `json:"bypass,omitempty"`
	QueueFile   GitHubRepoFile    `json:"queue_file"`
	ReleaseFile GitHubRepoFile    `json:"release_file"`
	History     []GitHubCommit    `json:"history,omitempty"` // of a request for it
	Revoked     bool              `json:"revoked"`           // a short-lived read-only token was minted and deleted
}

const maxGitHubRepoFileBytes = 64 << 10

func validGitHubBranch(branch string) bool {
	return releaseBranchRE.MatchString(branch) &&
		!strings.Contains(branch, "..") &&
		!strings.Contains(branch, "//") &&
		!strings.HasSuffix(branch, "/") &&
		!strings.HasSuffix(branch, ".") &&
		!strings.HasSuffix(branch, ".lock")
}

// GitHubCheckRepo inspects a repository's GitHub App installation permissions (requiring
// contents:write and forbidding workflows), branch protection rules (deletion, non_fast_forward),
// branch tip SHA, and /.intelligence/queue.txt + /.intelligence/release.json via a short-lived
// read-only installation token that is always revoked before returning. Works for both public and
// private repositories with zero BROKER_RELEASE_* environment variables.
func (b *Broker) GitHubCheckRepo(ctx context.Context, req GitHubCheckRepoRequest) (out GitHubRepoCheck, err error) {
	if req.AccountID <= 0 {
		return GitHubRepoCheck{}, ErrBadRequest
	}
	repo, ok := normalizeRepo(req.Repo)
	if !ok {
		return GitHubRepoCheck{}, ErrBadRequest
	}
	if req.Branch != "" && !validGitHubBranch(req.Branch) {
		return GitHubRepoCheck{}, ErrBadRequest
	}
	if b.GitHub == nil {
		return GitHubRepoCheck{}, ErrEngine
	}

	out = GitHubRepoCheck{AppID: b.GitHub.appID, Repo: repo, Branch: req.Branch}
	fail := func(code, reason string) (GitHubRepoCheck, error) {
		out.OK, out.Code, out.Reason = false, code, reason
		return out, nil
	}

	pemKey, err := b.Root(ctx, req.AccountID, GitHubAppKeyRoot)
	if errors.Is(err, ErrNotFound) {
		return fail(codeNoKey, "The GitHub App's key is missing.")
	}
	if err != nil {
		return fail(codeBadKey, "The GitHub App's key cannot be read.")
	}
	key, err := parseGitHubAppKey([]byte(pemKey.Reveal()))
	if err != nil {
		return fail(codeBadKey, "The GitHub App's key cannot be read.")
	}

	now := b.now()
	jwt, err := b.GitHub.jwt(key, now)
	if err != nil {
		return fail(codeBadKey, "The GitHub App's key cannot be read.")
	}
	owner, name := githubOwnerName(repo)
	var inst struct {
		ID          int64             `json:"id"`
		AppID       json.Number       `json:"app_id"`
		Suspended   *string           `json:"suspended_at"`
		Permissions map[string]string `json:"permissions"`
	}
	status, err := b.GitHub.call(ctx, http.MethodGet, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name)+"/installation", jwt, nil, &inst)
	out.Permissions = inst.Permissions
	switch {
	case status == http.StatusNotFound:
		return fail(codeNotInstalled, "The GitHub App is not installed on the repository.")
	case err != nil || status != http.StatusOK || inst.ID <= 0:
		return fail(codeGitHubDown, "GitHub did not answer as expected.")
	case inst.AppID.String() != "" && inst.AppID.String() != b.GitHub.appID:
		return fail(codeWrongApp, "The installation belongs to another GitHub App.")
	case inst.Suspended != nil:
		return fail(codeSuspended, "The GitHub App's installation is suspended.")
	case inst.Permissions["contents"] != "write":
		return fail(codeNoWrite, "The GitHub App lacks write access to the repository's contents.")
	case inst.Permissions["workflows"] != "":
		return fail(codeWorkflows, "The GitHub App may change workflow files, which it must not.")
	}

	// Mint a single-repo read-only token and always delete it before returning.
	m, err := b.GitHub.mint(ctx, key, now, repo, githubProfiles["read"])
	if err != nil {
		var denied *DeniedError
		if errors.As(err, &denied) {
			return fail(codeNoToken, denied.Reason)
		}
		return fail(codeNoToken, "GitHub gave no read token to check the repository.")
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		for try := range 3 {
			if try > 0 {
				select {
				case <-rctx.Done():
				case <-time.After(time.Duration(try) * 200 * time.Millisecond):
				}
			}
			one, stop := context.WithTimeout(rctx, 5*time.Second)
			_, rerr := b.GitHub.revoke(one, m.token)
			stop()
			if rerr == nil {
				out.Revoked = true
				return
			}
		}
	}()

	get := func(path string, dst any) (int, error) {
		return b.GitHub.call(ctx, http.MethodGet, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name)+path, m.token.Reveal(), nil, dst)
	}

	branch := req.Branch
	if branch == "" {
		var meta struct {
			DefaultBranch string `json:"default_branch"`
		}
		status, err := get("", &meta)
		if err != nil || status != http.StatusOK {
			return fail(codeGitHubDown, "GitHub did not answer as expected.")
		}
		branch = meta.DefaultBranch
		if branch == "" {
			branch = "main"
		}
		if !validGitHubBranch(branch) {
			return fail(codeGitHubDown, "GitHub returned an invalid default branch name.")
		}
	}
	out.Branch = branch

	escapedBranch := url.PathEscape(branch)
	var at struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	status, err = get("/branches/"+escapedBranch, &at)
	switch {
	case err == nil && status == http.StatusNotFound:
		return fail("branch_not_found", "The branch "+branch+" was not found on GitHub.")
	case err != nil || status != http.StatusOK || !oidRE.MatchString(at.Commit.SHA):
		return fail(codeGitHubDown, "GitHub did not answer as expected.")
	}
	out.BaseSHA = at.Commit.SHA
	if req.History {
		if out.History, err = readGitHubHistory(get, out.BaseSHA); err != nil {
			return fail(codeGitHubDown, "GitHub did not answer as expected.")
		}
		out.OK = true
		return out, nil
	}

	// Read .intelligence/queue.txt and .intelligence/release.json at the exact BaseSHA.
	out.QueueFile = b.readGitHubFile(get, ".intelligence/queue.txt", out.BaseSHA)
	out.ReleaseFile = b.readGitHubFile(get, ".intelligence/release.json", out.BaseSHA)

	// Check branch protection / rules (deletion + non_fast_forward, no blocking rules, no App bypass).
	code := b.checkGitHubBranchRules(get, escapedBranch, &out)
	if code != "" {
		reason := releaseReasons[code]
		if code == codeCanBypass {
			reason = "The GitHub App can get past the branch's rules, which it must not."
		}
		return fail(code, reason)
	}
	out.OK = true
	return out, nil
}

// readGitHubHistory is the newest commits of the history that ends at tip.
func readGitHubHistory(get func(path string, dst any) (int, error), tip string) ([]GitHubCommit, error) {
	var list []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message   string `json:"message"`
			Committer struct {
				Date time.Time `json:"date"`
			} `json:"committer"`
		} `json:"commit"`
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}
	status, err := get(fmt.Sprintf("/commits?sha=%s&per_page=%d", tip, githubHistory), &list)
	if err != nil || status != http.StatusOK || len(list) == 0 || list[0].SHA != tip {
		return nil, errors.Join(ErrGitHub, err)
	}
	out := make([]GitHubCommit, 0, len(list))
	for _, c := range list {
		if !oidRE.MatchString(c.SHA) {
			return nil, ErrGitHub
		}
		title, _, _ := strings.Cut(c.Commit.Message, "\n")
		if r := []rune(title); len(r) > 200 {
			title = string(r[:200])
		}
		g := GitHubCommit{SHA: c.SHA, Title: title, CommittedAt: c.Commit.Committer.Date}
		for _, p := range c.Parents {
			g.Parents = append(g.Parents, p.SHA)
		}
		out = append(out, g)
	}
	return out, nil
}

func (b *Broker) readGitHubFile(get func(path string, dst any) (int, error), filePath, ref string) GitHubRepoFile {
	var body struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Size     int    `json:"size"`
		SHA      string `json:"sha"`
		Content  string `json:"content"`
	}
	status, err := get("/contents/"+filePath+"?ref="+url.QueryEscape(ref), &body)
	switch {
	case err != nil:
		return GitHubRepoFile{Error: "could not read " + filePath + " from GitHub"}
	case status == http.StatusNotFound:
		return GitHubRepoFile{Found: false}
	case status != http.StatusOK:
		return GitHubRepoFile{Error: fmt.Sprintf("GitHub answered %d for %s", status, filePath)}
	case body.Type != "file":
		return GitHubRepoFile{Found: false, Error: filePath + " is not a regular file"}
	case body.Size > maxGitHubRepoFileBytes:
		return GitHubRepoFile{Found: true, SHA: body.SHA, Error: filePath + " is larger than 64 KiB"}
	case body.Encoding != "base64":
		return GitHubRepoFile{Found: true, SHA: body.SHA, Error: "unsupported encoding for " + filePath}
	}
	decoded, err := base64.StdEncoding.DecodeString(body.Content)
	if err != nil {
		return GitHubRepoFile{Found: true, SHA: body.SHA, Error: "could not decode " + filePath}
	}
	if len(decoded) > maxGitHubRepoFileBytes {
		return GitHubRepoFile{Found: true, SHA: body.SHA, Error: filePath + " is larger than 64 KiB"}
	}
	return GitHubRepoFile{Found: true, Content: string(decoded), SHA: body.SHA}
}

func (b *Broker) checkGitHubBranchRules(get func(path string, dst any) (int, error), escapedBranch string, out *GitHubRepoCheck) string {
	var rules []struct {
		Type    string `json:"type"`
		Ruleset int64  `json:"ruleset_id"`
	}
	status, err := get(fmt.Sprintf("/rules/branches/%s?per_page=%d", escapedBranch, releaseRulesPage), &rules)
	if err != nil || status != http.StatusOK || len(rules) >= releaseRulesPage {
		return codeRulesUnread
	}
	sets := map[int64]bool{}
	hasUnscoped := false
	for _, r := range rules {
		out.Rules = append(out.Rules, r.Type)
		if r.Ruleset > 0 {
			sets[r.Ruleset] = true
		} else {
			hasUnscoped = true
		}
	}
	slices.Sort(out.Rules)
	out.Rules = slices.Compact(out.Rules)
	for _, kind := range out.Rules {
		if !slices.Contains(releaseNeeds, kind) && !slices.Contains(releaseHarmless, kind) {
			return codeRulesBlock
		}
	}
	for _, need := range releaseNeeds {
		if !slices.Contains(out.Rules, need) {
			return codeRulesMissing
		}
	}
	bypass := ReleaseBypassNever
	if hasUnscoped {
		bypass = ReleaseBypassUnknown
	}
	for _, id := range slices.Sorted(maps.Keys(sets)) {
		var set struct {
			Bypass *string `json:"current_user_can_bypass"`
		}
		status, err := get(fmt.Sprintf("/rulesets/%d", id), &set)
		switch {
		case err == nil && (status == http.StatusForbidden || status == http.StatusNotFound):
			bypass = ReleaseBypassUnknown
		case err != nil || status != http.StatusOK:
			return codeRulesUnread
		case set.Bypass == nil:
			bypass = ReleaseBypassUnknown
		case *set.Bypass != "never":
			out.Bypass = ReleaseBypassCan
			return codeCanBypass
		}
	}
	out.Bypass = bypass
	return ""
}
