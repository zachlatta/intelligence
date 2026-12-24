package secretbroker

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/sshaccess"
)

// DefaultSocket is where the broker listens: a Unix socket in a directory shared only with the
// server's and the gateway's containers.
const DefaultSocket = "/run/intelligence-secret-broker/broker.sock"

// Config is `intelligence secret-broker`'s settings, from its environment and flags.
type Config struct {
	DatabaseURL string        // BROKER_DATABASE_URL: as the broker's own role, never the owner
	SealingKey  string        // BROKER_SEALING_KEY: 32 random bytes in base64, never INTELLIGENCE_SECRETS_KEY
	Socket      string        // BROKER_SOCKET: the Unix socket's path
	Vault       *VaultConfig  // BROKER_VAULTWARDEN_*: the static engine; nil when none is set
	GitHub      *GitHubConfig // BROKER_GITHUB_*: the github_app engine; nil when no App is set
	PDW         *PDWConfig    // BROKER_PDW_URL: the pdw engine; nil when unset
	// Release is BROKER_RELEASE_*: the release engine, less its key and its state, which Open gives it;
	// nil when none is set. Its App is one of its own, never BROKER_GITHUB_APP_ID.
	Release    *ReleaseConfig
	SweepEvery time.Duration
}

// ParseConfig reads the broker's environment and flags (fs.Args() are the rest).
func ParseConfig(fs *flag.FlagSet, args []string, getenv func(string) string) (Config, error) {
	c := Config{DatabaseURL: getenv("BROKER_DATABASE_URL"), SealingKey: getenv("BROKER_SEALING_KEY"),
		Socket: getenv("BROKER_SOCKET"), SweepEvery: 30 * time.Second}
	if c.Socket == "" {
		c.Socket = DefaultSocket
	}
	fs.StringVar(&c.Socket, "socket", c.Socket, "Unix socket to listen on; env BROKER_SOCKET")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	switch {
	case strings.TrimSpace(getenv("INTELLIGENCE_SECRETS_KEY")) != "":
		return c, errors.New("INTELLIGENCE_SECRETS_KEY is set: the secret broker must not hold the server's key; give it only BROKER_SEALING_KEY")
	case c.DatabaseURL == "":
		return c, errors.New("BROKER_DATABASE_URL is not set: the broker's own database role (SECRET_BROKER_DATABASE_URL on the server makes it)")
	case !filepath.IsAbs(c.Socket):
		return c, errors.New("BROKER_SOCKET must be an absolute path: the broker listens only on a Unix socket")
	}
	if _, err := secretbox.New(c.SealingKey); err != nil {
		return c, errors.New("BROKER_SEALING_KEY must be 32 random bytes in base64 (openssl rand -base64 32), not INTELLIGENCE_SECRETS_KEY")
	}
	v := VaultConfig{URL: getenv("BROKER_VAULTWARDEN_URL"), Account: getenv("BROKER_VAULTWARDEN_ACCOUNT"),
		Password: getenv("BROKER_VAULTWARDEN_PASSWORD"), Collection: getenv("BROKER_VAULTWARDEN_COLLECTION")}
	if p := getenv("BROKER_VAULTWARDEN_PASSWORD_FILE"); p != "" && v.Password == "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return c, errors.New("BROKER_VAULTWARDEN_PASSWORD_FILE: cannot read it")
		}
		v.Password = strings.TrimRight(string(b), "\r\n")
	}
	if v.URL != "" || v.Account != "" || v.Password != "" {
		if _, err := NewVaultEngine(v); err != nil {
			return c, err
		}
		c.Vault = &v
	}
	g := GitHubConfig{AppID: strings.TrimSpace(getenv("BROKER_GITHUB_APP_ID")), APIURL: strings.TrimSpace(getenv("BROKER_GITHUB_API_URL"))}
	if g.AppID != "" || g.APIURL != "" {
		if _, err := NewGitHubApp(g); err != nil {
			return c, err
		}
		c.GitHub = &g
	}
	if raw := getenv("BROKER_PDW_URL"); strings.TrimSpace(raw) != "" {
		u, err := parsePDWURL(raw)
		if err != nil {
			return c, err
		}
		c.PDW = &PDWConfig{URL: u}
	}
	var err error
	c.Release, err = parseReleaseConfig(getenv, g.AppID)
	return c, err
}

// parseReleaseConfig reads BROKER_RELEASE_*: all of it, or nil when none is set.
func parseReleaseConfig(getenv func(string) string, otherApp string) (*ReleaseConfig, error) {
	set, missing := 0, []string{}
	get := func(name string) string {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			missing = append(missing, name)
		} else {
			set++
		}
		return v
	}
	c := ReleaseConfig{AppID: get("BROKER_RELEASE_APP_ID"), OtherAppID: otherApp, Repo: get("BROKER_RELEASE_REPO"), Branch: get("BROKER_RELEASE_BRANCH")}
	account, keys := get("BROKER_RELEASE_ACCOUNT"), get("BROKER_RELEASE_HOST_KEYS")
	if set == 0 {
		return nil, nil
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the release engine needs all of its settings: %s not set", strings.Join(missing, ", "))
	}
	var err error
	if c.Account, err = strconv.ParseInt(account, 10, 64); err != nil {
		return nil, errors.New("BROKER_RELEASE_ACCOUNT must be the account's number")
	}
	if c.HostKeys, err = ParseReleaseHostKeys(keys); err != nil {
		return nil, fmt.Errorf("BROKER_RELEASE_HOST_KEYS: %w", err)
	}
	check := c
	check.Key = func(context.Context) (Value, error) { return Value{}, ErrNotFound }
	check.State = func(context.Context, string) (ReleaseState, error) { return ReleaseState{}, ErrNotFound }
	if _, err := NewReleaseEngine(check); err != nil {
		return nil, fmt.Errorf("BROKER_RELEASE_*: %w", err)
	}
	return &c, nil
}

// ParseReleaseHostKeys reads host=<public key in base64>, by comma (intelligence release-keys prints it).
func ParseReleaseHostKeys(raw string) (map[string]ed25519.PublicKey, error) {
	keys := map[string]ed25519.PublicKey{}
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		host, value, _ := strings.Cut(part, "=")
		key, err := base64.StdEncoding.DecodeString(value)
		if err != nil || len(key) != ed25519.PublicKeySize || !hostclient.ValidName(host) {
			return nil, errors.New("want <host>=<Ed25519 public key in base64>, by comma")
		}
		if keys[host] != nil {
			return nil, fmt.Errorf("host %s is named twice", host)
		}
		keys[host] = key
	}
	if len(keys) == 0 {
		return nil, errors.New("no host is named")
	}
	return keys, nil
}

// Run is `intelligence secret-broker`: with no subcommand (or serve) it serves on its socket until
// ctx ends; put-root seals stdin as an account's upstream root credential.
func Run(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stderr io.Writer, version string) error {
	sub := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("intelligence secret-broker "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var account int64
	var name string
	if sub == "put-root" {
		fs.Int64Var(&account, "account", 0, "the account the root belongs to")
		fs.StringVar(&name, "name", "", "the root's name, like github_app_key or pdw_issuer")
	} else if sub != "serve" {
		return fmt.Errorf("unknown secret-broker command %q: want serve or put-root", sub)
	}
	c, err := ParseConfig(fs, args, getenv)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("intelligence secret-broker %s takes no arguments, got %q", sub, fs.Args())
	}
	b, closeDB, err := Open(ctx, c)
	if err != nil {
		return err
	}
	defer closeDB()
	b.Version = version
	if sub == "put-root" {
		if account <= 0 || name == "" {
			return errors.New("put-root needs -account and -name, and the value on stdin")
		}
		value, err := io.ReadAll(io.LimitReader(stdin, 64<<10))
		if err != nil {
			return err
		}
		if err := b.PutRoot(ctx, account, name, []byte(strings.TrimRight(string(value), "\r\n"))); err != nil {
			return fmt.Errorf("put-root: %w", err)
		}
		_, _ = fmt.Fprintf(stderr, "sealed root %s for account %d\n", name, account)
		return nil
	}
	ln, err := Listen(c.Socket)
	if err != nil {
		return err
	}
	engine := "no static engine (BROKER_VAULTWARDEN_* unset)"
	if c.Vault != nil {
		engine = "static engine on " + c.Vault.URL
	}
	if c.GitHub != nil {
		engine += "; github_app engine for App " + c.GitHub.AppID
	} else {
		engine += "; no github_app engine (BROKER_GITHUB_APP_ID unset)"
	}
	if c.PDW != nil {
		engine += "; pdw engine on " + c.PDW.URL + " (issuer: each account's root " + PDWRootName + ")"
	} else {
		engine += "; no pdw engine (BROKER_PDW_URL unset)"
	}
	if c.Release != nil {
		engine += "; release engine for App " + c.Release.AppID
	} else {
		engine += "; no release engine (BROKER_RELEASE_APP_ID unset)"
	}
	log.Printf("intelligence secret-broker %s listening on %s; %s", version, c.Socket, engine)
	sweep, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); b.Run(sweep, c.SweepEvery, log.Printf) }()
	err = Serve(ctx, b, ln, version)
	stop()
	<-done
	return err
}

// Open connects as the broker's role, checks it is that role and no more
// (db.CheckSecretBrokerRole), and makes the broker. The returned func closes the pool.
func Open(ctx context.Context, c Config) (*Broker, func(), error) {
	box, err := secretbox.New(c.SealingKey)
	if err != nil {
		return nil, nil, errors.New("BROKER_SEALING_KEY must be 32 random bytes in base64")
	}
	p, err := pgxpool.New(ctx, c.DatabaseURL)
	if err != nil {
		return nil, nil, errors.New("BROKER_DATABASE_URL: cannot parse it")
	}
	if err := db.CheckSecretBrokerRole(ctx, p); err != nil {
		p.Close()
		return nil, nil, fmt.Errorf("BROKER_DATABASE_URL: %w", err)
	}
	b := &Broker{DB: p, Box: box}
	if c.Vault != nil {
		e, err := NewVaultEngine(*c.Vault)
		if err != nil {
			p.Close()
			return nil, nil, err
		}
		b.Static = e
	}
	if c.GitHub != nil {
		g, err := NewGitHubApp(*c.GitHub)
		if err != nil {
			p.Close()
			return nil, nil, err
		}
		b.GitHub = g
	}
	if c.PDW != nil {
		b.PDW = NewPDWEngine(*c.PDW)
	}
	if c.Release != nil {
		r := *c.Release
		r.Key, r.State = b.ReleaseKey(r.Account), ReleaseStates(p, r.Account, r.Repo, r.Branch)
		if b.Release, err = NewReleaseEngine(r); err != nil {
			p.Close()
			return nil, nil, err
		}
	}
	return b, p.Close, nil
}

// Listen listens on the Unix socket path, readable and writable by its owner and group only. A
// stale socket from a previous run is replaced; any other file there is refused.
func Listen(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o660); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// Serve answers the broker's API on ln until ctx ends.
func Serve(ctx context.Context, b *Broker, ln net.Listener, version string) error {
	srv := &http.Server{Handler: Handler(b, version), ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
		return nil
	case err := <-served:
		return err
	}
}

// leaseJSON is a lease on the wire: the one place a value is written out.
type leaseJSON struct {
	Name         string          `json:"name"`
	Value        string          `json:"value"`
	Delivery     string          `json:"delivery"`
	CredentialID string          `json:"derived_credential_id"`
	ExpiresAt    time.Time       `json:"expires_at"`
	ProxyRule    json.RawMessage `json:"proxy_rule,omitempty"`
}

// pdwJSON is a PDW token on the wire: the one place a child token is written out.
type pdwJSON struct {
	Token        string    `json:"token"`
	ClientName   string    `json:"client_name"`
	BaseURL      string    `json:"base_url"`
	Access       string    `json:"access"`
	CredentialID string    `json:"derived_credential_id"`
	TokenID      string    `json:"token_id"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type evaluateJSON struct {
	AccountID int64       `json:"account_id"`
	Owner     Owner       `json:"owner"`
	Requested []Requested `json:"requested"`
}

type errorJSON struct {
	Error      string `json:"error"`
	Code       string `json:"code,omitempty"`   // a DeniedError's
	Status     string `json:"status,omitempty"` // pending
	ApprovalID string `json:"approval_id,omitempty"`
	Scope      string `json:"scope,omitempty"`
}

// Handler is the broker's API. Only the server and the gateway reach it, over the socket:
//
//	GET  /healthz
//	POST /v1/evaluate {account_id, owner: {run_id}, requested: [{name, delivery, source, why}]}
//	POST /v1/fetch    FetchRequest → a lease (exec_env, tmpfs_file)
//	POST /v1/proxy    ProxyRequest → a proxy lease, with its rule, for the gateway
//	POST /v1/github/credential GitHubCredentialRequest → a read token, for a container (agent.sock)
//	POST /v1/github/proxy      GitHubProxyRequest → a read or land token, for the gateway's /git/ route
//	POST /v1/github/check-repo GitHubCheckRepoRequest → GitHubRepoCheck (installation, branch rules, queue/release files)
//	POST /v1/github/access     {account_id, repo} → whether the App reaches repo; mints nothing
//	POST /v1/pdw      PDWRequest → the run's PDW child token, for the gateway's /pdw/ route
//	POST /v1/ssh      SSHRequest → one SSH session's key and certificate, for the gateway's /ssh/ route
//	POST /v1/release/push, /v1/release/check and /v1/release/branch (ReleaseEngine.Handler)
//
// A refusal is 401 (credential), 403 (policy), 202 with approval_id (waiting for approval), 503
// (engine not configured) or 502 (PDW's issuer failed).
func Handler(b *Broker, version string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintf(w, "ok %s\n", version)
	})
	mux.HandleFunc("POST /v1/evaluate", func(w http.ResponseWriter, r *http.Request) {
		var in evaluateJSON
		if !decodeBody(w, r, &in) {
			return
		}
		ds, err := b.Evaluate(r.Context(), in.AccountID, in.Owner, in.Requested)
		if err != nil {
			writeError(w, err)
			return
		}
		if ds == nil {
			ds = []Decision{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"decisions": ds})
	})
	mux.HandleFunc("POST /v1/fetch", func(w http.ResponseWriter, r *http.Request) {
		var in FetchRequest
		if !decodeBody(w, r, &in) {
			return
		}
		l, err := b.Fetch(r.Context(), in)
		writeLease(w, l, err)
	})
	mux.HandleFunc("POST /v1/proxy", func(w http.ResponseWriter, r *http.Request) {
		var in ProxyRequest
		if !decodeBody(w, r, &in) {
			return
		}
		l, err := b.Proxy(r.Context(), in)
		writeLease(w, l, err)
	})
	mux.HandleFunc("POST /v1/github/credential", func(w http.ResponseWriter, r *http.Request) {
		var in GitHubCredentialRequest
		if !decodeBody(w, r, &in) {
			return
		}
		t, err := b.GitHubCredential(r.Context(), in)
		writeGitHubToken(w, t, err)
	})
	mux.HandleFunc("POST /v1/github/proxy", func(w http.ResponseWriter, r *http.Request) {
		var in GitHubProxyRequest
		if !decodeBody(w, r, &in) {
			return
		}
		t, err := b.GitHubProxy(r.Context(), in)
		writeGitHubToken(w, t, err)
	})
	mux.HandleFunc("POST /v1/github/check-repo", func(w http.ResponseWriter, r *http.Request) {
		var in GitHubCheckRepoRequest
		if !decodeBody(w, r, &in) {
			return
		}
		res, err := b.GitHubCheckRepo(r.Context(), in)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("POST /v1/github/access", func(w http.ResponseWriter, r *http.Request) {
		var in githubAccessJSON
		if !decodeBody(w, r, &in) {
			return
		}
		out, err := b.GitHubAccess(r.Context(), in.AccountID, in.Repo)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /v1/pdw", func(w http.ResponseWriter, r *http.Request) {
		var in PDWRequest
		if !decodeBody(w, r, &in) {
			return
		}
		t, err := b.PDWToken(r.Context(), in)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, pdwJSON{Token: t.Token.Reveal(), ClientName: t.ClientName, BaseURL: t.BaseURL, Access: t.Access,
			CredentialID: t.CredentialID, TokenID: t.TokenID, ExpiresAt: t.ExpiresAt})
	})
	mux.HandleFunc("POST /v1/ssh", func(w http.ResponseWriter, r *http.Request) {
		var in SSHRequest
		if !decodeBody(w, r, &in) {
			return
		}
		s, err := b.SSHSession(r.Context(), in)
		if err != nil {
			writeError(w, err)
			return
		}
		key, err := s.Key.PrivateKeyPEM()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, sshJSON{GrantID: s.GrantID, TargetID: s.TargetID, RunID: s.RunID, AccountID: s.AccountID,
			CredentialID: s.CredentialID, Addr: s.Addr, Login: s.Login, HostKeys: s.HostKeys, Command: s.Command, Pinned: s.Pinned, ExpiresAt: s.ExpiresAt,
			PrivateKey: string(key), Certificate: s.Key.CertificateLine()})
	})
	mux.Handle("POST /v1/release/", b.Release.Handler()) // no engine: every answer is not_configured
	return mux
}

// sshJSON is one SSH session on the wire, the one place its key is written out.
type sshJSON struct {
	GrantID      string    `json:"grant_id"`
	TargetID     string    `json:"target_id"`
	RunID        string    `json:"run_id"`
	AccountID    int64     `json:"account_id"`
	CredentialID string    `json:"derived_credential_id"`
	Addr         string    `json:"addr"`
	Login        string    `json:"login"`
	HostKeys     []string  `json:"host_keys"`
	Command      string    `json:"command"`
	Pinned       bool      `json:"pinned"`
	ExpiresAt    time.Time `json:"expires_at"`
	PrivateKey   string    `json:"private_key"`
	Certificate  string    `json:"certificate"`
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, errorJSON{Error: "bad request: send the JSON this route takes"})
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeLease(w http.ResponseWriter, l Lease, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, leaseJSON{Name: l.Name, Value: l.Value.Reveal(), Delivery: l.Delivery,
		CredentialID: l.CredentialID, ExpiresAt: l.ExpiresAt, ProxyRule: l.ProxyRule})
}

// githubTokenJSON is a GitHub token on the wire: the one place one is written out.
type githubTokenJSON struct {
	Repo         string    `json:"repo"`
	Profile      string    `json:"profile"`
	Delivery     string    `json:"delivery"`
	Token        string    `json:"token"`
	CredentialID string    `json:"derived_credential_id"`
	ExpiresAt    time.Time `json:"expires_at"`
}

func writeGitHubToken(w http.ResponseWriter, t GitHubToken, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, githubTokenJSON{Repo: t.Repo, Profile: t.Profile, Delivery: t.Delivery, Token: t.Token.Reveal(),
		CredentialID: t.CredentialID, ExpiresAt: t.ExpiresAt})
}

func writeError(w http.ResponseWriter, err error) {
	var (
		denied  *DeniedError
		pending *PendingError
	)
	switch {
	case errors.As(err, &pending):
		writeJSON(w, http.StatusAccepted, errorJSON{Error: err.Error(), Status: "pending", ApprovalID: pending.ApprovalID, Scope: pending.Scope})
	case errors.As(err, &denied):
		writeJSON(w, http.StatusForbidden, errorJSON{Error: err.Error(), Code: denied.Code})
	case errors.Is(err, ErrUnauthorized):
		writeJSON(w, http.StatusUnauthorized, errorJSON{Error: err.Error()})
	case errors.Is(err, ErrBadRequest):
		writeJSON(w, http.StatusBadRequest, errorJSON{Error: err.Error()})
	case errors.Is(err, ErrNotFound):
		writeJSON(w, http.StatusNotFound, errorJSON{Error: err.Error()})
	case errors.Is(err, ErrEngine):
		writeJSON(w, http.StatusServiceUnavailable, errorJSON{Error: err.Error()})
	case errors.Is(err, ErrVaultItem), errors.Is(err, ErrVaultAccount), errors.Is(err, ErrVaultLocked), errors.Is(err, ErrVaultSignIn),
		errors.Is(err, ErrGitHub),
		errors.Is(err, ErrPDW):
		writeJSON(w, http.StatusBadGateway, errorJSON{Error: err.Error()})
	default:
		log.Printf("secret broker: %v", err) // database and network errors: never a value
		writeJSON(w, http.StatusInternalServerError, errorJSON{Error: "secret broker failed; see its log"})
	}
}

// Client is how the server and the gateway call the broker over its socket.
type Client struct {
	http *http.Client
}

// NewClient talks to the broker on the Unix socket path.
func NewClient(path string) *Client {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}
	return &Client{http: &http.Client{Transport: tr, Timeout: 2 * time.Minute}}
}

func (c *Client) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://secret-broker"+path, strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("secret broker: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
	}
	var e errorJSON
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e)
	switch resp.StatusCode {
	case http.StatusAccepted:
		return &PendingError{ApprovalID: e.ApprovalID, Scope: e.Scope}
	case http.StatusForbidden:
		return &DeniedError{Reason: strings.TrimPrefix(e.Error, "secret refused: "), Code: e.Code}
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusBadRequest:
		return ErrBadRequest
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusServiceUnavailable:
		return ErrEngine
	case http.StatusBadGateway:
		if path == "/v1/pdw" {
			return fmt.Errorf("%w (%s)", ErrPDW, e.Error)
		}
	}
	return fmt.Errorf("secret broker: %d %s", resp.StatusCode, e.Error)
}

// Evaluate is Broker.Evaluate over the socket; the server calls it at a run's admission.
func (c *Client) Evaluate(ctx context.Context, account int64, o Owner, reqs []Requested) ([]Decision, error) {
	var out struct {
		Decisions []Decision `json:"decisions"`
	}
	err := c.post(ctx, "/v1/evaluate", evaluateJSON{AccountID: account, Owner: o, Requested: reqs}, &out)
	return out.Decisions, err
}

// Fetch is Broker.Fetch over the socket: a 202 comes back as a *PendingError, a 403 as a
// *DeniedError.
func (c *Client) Fetch(ctx context.Context, req FetchRequest) (Lease, error) {
	return c.lease(ctx, "/v1/fetch", req)
}

// Proxy is Broker.Proxy over the socket, for the gateway. Keep the value in memory only.
func (c *Client) Proxy(ctx context.Context, req ProxyRequest) (Lease, error) {
	return c.lease(ctx, "/v1/proxy", req)
}

func (c *Client) lease(ctx context.Context, path string, req any) (Lease, error) {
	var l leaseJSON
	if err := c.post(ctx, path, req, &l); err != nil {
		return Lease{}, err
	}
	return Lease{Name: l.Name, Value: Value{s: l.Value}, Delivery: l.Delivery, CredentialID: l.CredentialID,
		ExpiresAt: l.ExpiresAt, ProxyRule: l.ProxyRule}, nil
}

// GitHubCredential is Broker.GitHubCredential over the socket: a container's read token.
func (c *Client) GitHubCredential(ctx context.Context, req GitHubCredentialRequest) (GitHubToken, error) {
	return c.githubToken(ctx, "/v1/github/credential", req)
}

// GitHubProxy is Broker.GitHubProxy over the socket, for the gateway's /git/ route. Keep the token
// in memory only.
func (c *Client) GitHubProxy(ctx context.Context, req GitHubProxyRequest) (GitHubToken, error) {
	return c.githubToken(ctx, "/v1/github/proxy", req)
}

// GitHubCheckRepo is Broker.GitHubCheckRepo over the socket: inspects the repository's GitHub App
// installation, branch rules, and queue/release configuration files.
func (c *Client) GitHubCheckRepo(ctx context.Context, req GitHubCheckRepoRequest) (GitHubRepoCheck, error) {
	var out GitHubRepoCheck
	err := c.post(ctx, "/v1/github/check-repo", req, &out)
	return out, err
}

func (c *Client) githubToken(ctx context.Context, path string, req any) (GitHubToken, error) {
	var t githubTokenJSON
	if err := c.post(ctx, path, req, &t); err != nil {
		return GitHubToken{}, err
	}
	return GitHubToken{Repo: t.Repo, Profile: t.Profile, Delivery: t.Delivery, Token: Value{s: t.Token},
		CredentialID: t.CredentialID, ExpiresAt: t.ExpiresAt}, nil
}

// PDW is Broker.PDWToken over the socket, for the gateway's /pdw/ route: call it for each request
// (it answers from memory once the run's child is minted), with the request's method and path, and
// again with Rejected set when PDW answers 401, then retry with the token it returns. Keep the
// token in memory only.
func (c *Client) PDW(ctx context.Context, req PDWRequest) (PDWToken, error) {
	var t pdwJSON
	if err := c.post(ctx, "/v1/pdw", req, &t); err != nil {
		return PDWToken{}, err
	}
	return PDWToken{Token: Value{s: t.Token}, ClientName: t.ClientName, BaseURL: t.BaseURL, Access: t.Access,
		CredentialID: t.CredentialID, TokenID: t.TokenID, ExpiresAt: t.ExpiresAt}, nil
}

// SSH is Broker.SSHSession over the socket, for the gateway's /ssh/ route: one session's key and
// certificate. Keep them in memory only.
func (c *Client) SSH(ctx context.Context, req SSHRequest) (SSHSession, error) {
	var t sshJSON
	if err := c.post(ctx, "/v1/ssh", req, &t); err != nil {
		return SSHSession{}, err
	}
	key, err := sshaccess.ParseMinted([]byte(t.PrivateKey), t.Certificate)
	if err != nil {
		return SSHSession{}, fmt.Errorf("secret broker: %w", err)
	}
	return SSHSession{GrantID: t.GrantID, TargetID: t.TargetID, RunID: t.RunID, AccountID: t.AccountID, CredentialID: t.CredentialID,
		Addr: t.Addr, Login: t.Login, HostKeys: t.HostKeys, Command: t.Command, Pinned: t.Pinned, ExpiresAt: t.ExpiresAt, Key: key}, nil
}

// Healthy is whether the broker answers its health check.
func (c *Client) Healthy(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://secret-broker/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("secret broker: status " + strconv.Itoa(resp.StatusCode))
	}
	return nil
}
