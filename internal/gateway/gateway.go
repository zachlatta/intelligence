// Package gateway is `intelligence gateway`, the agent API gateway that runs as its own deployment
// beside the server (deploy/gateway): the one place agents' model API traffic leaves from.
//
// Its HTTP port serves /healthz, the provider reverse proxies (Proxy): /anthropic/* for Claude
// Code, /openai/* for Codex and /google/* for Antigravity, and the secret-injection routes
// (SecretRoutes): /pdw/, /git/<owner>/<repo> and /secrets/<name>/, whose values come from the
// secret broker over its Unix socket. Each request carries a run's igt_ gateway token, checked by
// gatewayauth against the tailnet host it came from; the gateway swaps it for the access token of
// the broker login the Router picks for the session (sticky, quota expiring first, failing over on
// rate limits), read from its sealed row, or for the secret, streams the response back as it
// comes, and records each request in gateway_requests (Recorder). A token whose scope has used
// its token cap is refused on the provider routes and the intercepted hosts (Budgets), and a hard
// revoke of a run's gateway access cuts its streams in flight on every route (Proxy.Cut,
// SecretRoutes.Cut). Its proxy port is the CONNECT proxy (ConnectProxy): general egress for git,
// npm and the rest, with the same token check, counted per run and destination in gateway_egress
// (Egress); with a CA (INTELLIGENCE_GATEWAY_CA) it intercepts TLS for Antigravity's few
// hard-coded Google hosts (Intercept), through the same Router. With a database it beats in
// gateway_heartbeats, and the server alerts when that goes stale (gatewayhealth). Without one the
// proxy port accepts and at once closes connections. On SIGTERM it drains both.
package gateway

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/gatewayhealth"
	"github.com/zachlatta/intelligence/internal/gitproxy"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/subbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// DefaultDrainTimeout is how long a stopping gateway waits for requests in flight: the longest
// agent turn it must not cut.
const DefaultDrainTimeout = 45 * time.Minute

// ErrDrainTimeout: requests were still in flight when the drain timeout passed, so they were cut.
var ErrDrainTimeout = errors.New("gateway: drain timeout passed with requests in flight")

type Config struct {
	// HTTPAddr is the plain-HTTP listen address; tailscale serve terminates TLS in front of it.
	HTTPAddr string
	// ProxyAddr is the listen address of the CONNECT proxy port (a TCP forward in front of it).
	ProxyAddr string
	// DrainTimeout bounds how long a stopping gateway waits for requests in flight.
	DrainTimeout time.Duration
	// Version is reported by /healthz.
	Version string
	// Hub serves the CLIProxyAPI management routes (/v0/management/) T3 Code reads pooled limits
	// from; nil leaves them to Routes (404).
	Hub http.Handler
	// HubKey (INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY) is the hub's management key; empty turns the
	// hub off. HubAccount (INTELLIGENCE_GATEWAY_HUB_ACCOUNT) is the username of the account whose
	// broker logins it serves.
	HubKey     string
	HubAccount string
	// Routes serves every path but /healthz; nil answers 404. Run sets it to the SSH route, which
	// passes everything else to the secret routes, and they to the provider proxy.
	Routes http.Handler
	// Connect serves the proxy port; nil accepts and closes each connection. Run sets it.
	Connect *ConnectProxy
	// ConnectDeny is the CONNECT proxy's deny list.
	ConnectDeny DenyList
	// CAPath (INTELLIGENCE_GATEWAY_CA) is the interception CA's certificate and key, PEM, read at
	// start. Empty: the CONNECT proxy intercepts nothing.
	CAPath string

	// DatabaseURL (DATABASE_URL) is the server's database, as its owner. Empty: no provider routes,
	// only /healthz.
	DatabaseURL string
	// SecretsKey (INTELLIGENCE_SECRETS_KEY) is the server's key, to open the broker's sealed logins.
	SecretsKey string
	// TailscaleSocket is tailscaled's local API socket, for WhoIs.
	TailscaleSocket string
	// TrustForwarded takes the caller from tailscale serve's X-Forwarded-For on loopback connections.
	TrustForwarded bool
	// TrustedForwarders (INTELLIGENCE_GATEWAY_TRUSTED_FORWARDERS) are peers besides loopback read
	// the same way: tailscale serve running in a sidecar container. Nil: loopback only.
	TrustedForwarders *Forwarders
	// HostRunCap and HostBucketRate (INTELLIGENCE_GATEWAY_HOST_RUN_CAP, _HOST_BUCKET_RATE) are the
	// in-flight cap and each login's requests a second for a host-scoped token's host, which every
	// agent on a V1 host shares. Zero: a run's (DefaultRunCap, DefaultBucketRate).
	HostRunCap     int
	HostBucketRate float64
	// GitDir is the private Git server's cache of the repositories that runs push to (internal/gitproxy).
	GitDir string
	// SpoolDir holds request records while the database is unreachable; SpoolMax bounds it in bytes.
	SpoolDir string
	SpoolMax int64
	// BrokerSocket is the secret broker's Unix socket, where the secret routes' values come from.
	BrokerSocket string
	// WebSockets relays Codex's Responses over WebSocket (Proxy.WebSockets). Off by default:
	// upgrades are refused and Codex uses HTTP streaming.
	WebSockets bool
}

// ParseConfig reads the gateway's flags; each falls back to its INTELLIGENCE_GATEWAY_ variable,
// then to its default.
func ParseConfig(args []string, getenv func(string) string, stderr io.Writer) (Config, error) {
	c := Config{HTTPAddr: ":8443", ProxyAddr: ":3128", DrainTimeout: DefaultDrainTimeout,
		DatabaseURL: getenv("DATABASE_URL"), SecretsKey: getenv("INTELLIGENCE_SECRETS_KEY"), CAPath: getenv("INTELLIGENCE_GATEWAY_CA"),
		TailscaleSocket: DefaultTailscaleSocket, TrustForwarded: true,
		GitDir:   filepath.Join(os.TempDir(), "intelligence-gateway-git"),
		SpoolDir: filepath.Join(os.TempDir(), "intelligence-gateway-spool"), SpoolMax: DefaultSpoolMax,
		BrokerSocket: secretbroker.DefaultSocket,
		HubKey:       strings.TrimSpace(getenv("INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY")), HubAccount: strings.TrimSpace(getenv("INTELLIGENCE_GATEWAY_HUB_ACCOUNT"))}
	if v := getenv("INTELLIGENCE_GATEWAY_BROKER_SOCKET"); v != "" {
		c.BrokerSocket = v
	}
	if v := getenv("INTELLIGENCE_GATEWAY_TAILSCALE_SOCKET"); v != "" {
		c.TailscaleSocket = v
	}
	if v := getenv("INTELLIGENCE_GATEWAY_TRUST_FORWARDED"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("INTELLIGENCE_GATEWAY_TRUST_FORWARDED: %w", err)
		}
		c.TrustForwarded = b
	}
	if v := getenv("INTELLIGENCE_GATEWAY_WEBSOCKETS"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("INTELLIGENCE_GATEWAY_WEBSOCKETS: %w", err)
		}
		c.WebSockets = b
	}
	if v := getenv("INTELLIGENCE_GATEWAY_GIT_DIR"); v != "" {
		c.GitDir = v
	}
	if v := getenv("INTELLIGENCE_GATEWAY_SPOOL_DIR"); v != "" {
		c.SpoolDir = v
	}
	if v := getenv("INTELLIGENCE_GATEWAY_SPOOL_MAX_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("INTELLIGENCE_GATEWAY_SPOOL_MAX_BYTES %q: want a positive number of bytes", v)
		}
		c.SpoolMax = n
	}
	if v := getenv("INTELLIGENCE_GATEWAY_HTTP_ADDR"); v != "" {
		c.HTTPAddr = v
	}
	if v := getenv("INTELLIGENCE_GATEWAY_PROXY_ADDR"); v != "" {
		c.ProxyAddr = v
	}
	if v := getenv("INTELLIGENCE_GATEWAY_DRAIN_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("INTELLIGENCE_GATEWAY_DRAIN_TIMEOUT: %w", err)
		}
		c.DrainTimeout = d
	}
	if v := getenv("INTELLIGENCE_GATEWAY_HOST_RUN_CAP"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("INTELLIGENCE_GATEWAY_HOST_RUN_CAP %q: want a positive number of requests", v)
		}
		c.HostRunCap = n
	}
	if v := getenv("INTELLIGENCE_GATEWAY_HOST_BUCKET_RATE"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return Config{}, fmt.Errorf("INTELLIGENCE_GATEWAY_HOST_BUCKET_RATE %q: want a positive number of requests a second", v)
		}
		c.HostBucketRate = f
	}
	deny := getenv("INTELLIGENCE_GATEWAY_CONNECT_DENY")
	forwarders := getenv("INTELLIGENCE_GATEWAY_TRUSTED_FORWARDERS")
	fs := flag.NewFlagSet("intelligence gateway", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.HTTPAddr, "http-addr", c.HTTPAddr, "HTTP listen address (/healthz); env INTELLIGENCE_GATEWAY_HTTP_ADDR")
	fs.StringVar(&c.ProxyAddr, "proxy-addr", c.ProxyAddr, "proxy listen address; env INTELLIGENCE_GATEWAY_PROXY_ADDR")
	fs.DurationVar(&c.DrainTimeout, "drain-timeout", c.DrainTimeout, "how long SIGTERM waits for requests in flight; env INTELLIGENCE_GATEWAY_DRAIN_TIMEOUT")
	fs.StringVar(&c.TailscaleSocket, "tailscale-socket", c.TailscaleSocket, "tailscaled's local API socket, for WhoIs; env INTELLIGENCE_GATEWAY_TAILSCALE_SOCKET")
	fs.BoolVar(&c.TrustForwarded, "trust-forwarded", c.TrustForwarded, "on loopback connections (tailscale serve), take the caller from X-Forwarded-For; env INTELLIGENCE_GATEWAY_TRUST_FORWARDED")
	fs.StringVar(&c.GitDir, "git-dir", c.GitDir, "the cache of the repositories that runs push to; env INTELLIGENCE_GATEWAY_GIT_DIR")
	fs.StringVar(&c.SpoolDir, "spool-dir", c.SpoolDir, "where request records wait while the database is unreachable; env INTELLIGENCE_GATEWAY_SPOOL_DIR")
	fs.BoolVar(&c.WebSockets, "websockets", c.WebSockets, "relay Codex's Responses over WebSocket frame by frame (off: upgrades are refused with 403); env INTELLIGENCE_GATEWAY_WEBSOCKETS")
	fs.Int64Var(&c.SpoolMax, "spool-max-bytes", c.SpoolMax, "the spool's bound; env INTELLIGENCE_GATEWAY_SPOOL_MAX_BYTES")
	fs.StringVar(&c.CAPath, "ca", c.CAPath, "PEM file with the interception CA's certificate and key; empty intercepts nothing; env INTELLIGENCE_GATEWAY_CA")
	fs.StringVar(&c.BrokerSocket, "broker-socket", c.BrokerSocket, "the secret broker's Unix socket, for the secret routes; env INTELLIGENCE_GATEWAY_BROKER_SOCKET")
	fs.StringVar(&deny, "connect-deny", deny, "comma-separated hosts (with their subdomains), IPs and CIDRs the CONNECT proxy refuses; env INTELLIGENCE_GATEWAY_CONNECT_DENY")
	fs.StringVar(&forwarders, "trusted-forwarders", forwarders, "comma-separated addresses, CIDRs and names of tailscale serve sidecars whose X-Forwarded-For and PROXY headers name the caller, besides loopback; env INTELLIGENCE_GATEWAY_TRUSTED_FORWARDERS")
	fs.IntVar(&c.HostRunCap, "host-run-cap", c.HostRunCap, "requests in flight for a host-scoped token's host (0: the run cap); env INTELLIGENCE_GATEWAY_HOST_RUN_CAP")
	fs.Float64Var(&c.HostBucketRate, "host-bucket-rate", c.HostBucketRate, "requests a second on each login for a host-scoped token's host (0: a run's); env INTELLIGENCE_GATEWAY_HOST_BUCKET_RATE")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("intelligence gateway takes no arguments, got %q", fs.Args())
	}
	if c.DrainTimeout < 0 {
		return Config{}, fmt.Errorf("drain timeout %v is negative", c.DrainTimeout)
	}
	if c.SpoolMax <= 0 {
		return Config{}, fmt.Errorf("spool bound %d is not positive", c.SpoolMax)
	}
	if !filepath.IsAbs(c.BrokerSocket) {
		return Config{}, errors.New("the broker socket must be an absolute path")
	}
	if c.HostRunCap < 0 || (c.HostRunCap == 0 && getenv("INTELLIGENCE_GATEWAY_HOST_RUN_CAP") != "") {
		return Config{}, fmt.Errorf("host run cap %d: want a positive number of requests", c.HostRunCap)
	}
	if c.HostBucketRate < 0 || (c.HostBucketRate == 0 && getenv("INTELLIGENCE_GATEWAY_HOST_BUCKET_RATE") != "") {
		return Config{}, fmt.Errorf("host bucket rate %v: want a positive number of requests a second", c.HostBucketRate)
	}
	if err := checkHubConfig(c.HubKey, c.HubAccount); err != nil {
		return Config{}, err
	}
	fw, err := ParseForwarders(forwarders)
	if err != nil {
		return Config{}, err
	}
	c.TrustedForwarders = fw
	denyList, err := ParseDenyList(deny)
	if err != nil {
		return Config{}, err
	}
	c.ConnectDeny = denyList
	return c, nil
}

// checkHubConfig refuses a hub management key that is weak, is a run or gateway token, or names no
// account. Errors never show the key.
func checkHubConfig(key, account string) error {
	switch {
	case key == "":
		return nil
	case strings.HasPrefix(key, runcreds.GatewayPrefix), strings.HasPrefix(key, runcreds.RunPrefix):
		return errors.New("INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY is a run or gateway token: make a key of its own (openssl rand -hex 32)")
	case len(key) < MinHubKeyLength:
		return fmt.Errorf("INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY is %d characters: want at least %d (openssl rand -hex 32)", len(key), MinHubKeyLength)
	case account == "":
		return errors.New("INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY is set without INTELLIGENCE_GATEWAY_HUB_ACCOUNT, the username whose broker logins the hub serves")
	}
	return nil
}

// Run is `intelligence gateway`: it listens on the configured addresses and serves until ctx ends
// (SIGTERM), then drains.
func Run(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer, version string) error {
	c, err := ParseConfig(args, getenv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil // -h printed the flags
	}
	if err != nil {
		return err
	}
	c.Version = version
	httpLn, err := net.Listen("tcp", c.HTTPAddr)
	if err != nil {
		return err
	}
	proxyLn, err := net.Listen("tcp", c.ProxyAddr)
	if err != nil {
		_ = httpLn.Close()
		return err
	}
	log.Printf("intelligence gateway %s listening on %s (HTTP) and %s (proxy); drain timeout %v", version, httpLn.Addr(), proxyLn.Addr(), c.DrainTimeout)
	if c.DatabaseURL == "" {
		log.Printf("intelligence gateway: no DATABASE_URL, so no provider routes: /healthz only")
		return Serve(ctx, c, httpLn, proxyLn)
	}
	var ca *CA
	if c.CAPath != "" {
		if ca, err = LoadCA(c.CAPath); err != nil {
			_, _ = httpLn.Close(), proxyLn.Close()
			return err
		}
	}
	box, err := secretbox.New(c.SecretsKey)
	if err != nil {
		_, _ = httpLn.Close(), proxyLn.Close()
		return fmt.Errorf("the gateway opens the broker's logins: %w", err)
	}
	pool, err := db.OpenPool(ctx, c.DatabaseURL)
	if err != nil {
		_, _ = httpLn.Close(), proxyLn.Close()
		return err
	}
	defer pool.Close()
	verifier := &gatewayauth.Verifier{DB: pool}
	logins := &Logins{DB: pool, Box: box}
	// A 401 asks the broker's own refresh (under its advisory lock) for the login, never the
	// gateway's: the broker library is the only code that spends a refresh token.
	router := &Router{DB: pool, Box: box, HostRunCap: c.HostRunCap, HostBucketRate: c.HostBucketRate,
		Refresher: &subbroker.Broker{DB: pool, Box: box, Endpoints: subbroker.DefaultEndpoints(getenv)}}
	recorder := &Recorder{Store: &DBStore{DB: pool}, SpoolDir: c.SpoolDir, SpoolMax: c.SpoolMax}
	egress := &Egress{Store: &EgressDBStore{DB: pool}, SpoolDir: c.SpoolDir}
	whois := &TailscaleWhoIs{Socket: c.TailscaleSocket}
	budgets := &Budgets{DB: pool}
	// Each run's requests in flight and its last one, for the stall watchdog (gateway_run_activity).
	activity := &RunActivity{}
	proxy := &Proxy{
		Providers:                  []*Provider{Anthropic(nil), OpenAI(nil), Google(nil)},
		Verifier:                   verifier,
		WhoIs:                      whois,
		Logins:                     logins,
		Router:                     router,
		Recorder:                   recorder,
		Budgets:                    budgets,
		Activity:                   activity,
		TrustForwardedFromLoopback: c.TrustForwarded,
		TrustedForwarders:          c.TrustedForwarders,
		WebSockets:                 c.WebSockets,
	}
	if err := os.MkdirAll(c.GitDir, 0o700); err != nil {
		_, _ = httpLn.Close(), proxyLn.Close()
		return fmt.Errorf("the private Git server's cache: %w", err)
	}
	merges := workflow.NewEngine(pool, nil)
	merges.SecretBox = box
	secrets := &SecretRoutes{
		Verifier:                   verifier,
		WhoIs:                      whois,
		Source:                     BrokerSecrets{Client: secretbroker.NewClient(c.BrokerSocket)},
		Leases:                     &DBLandLeases{DB: pool},
		Recorder:                   recorder,
		Activity:                   activity,
		TrustForwardedFromLoopback: c.TrustForwarded,
		TrustedForwarders:          c.TrustedForwarders,
		Next:                       proxy,
		Pushes:                     &gitproxy.Server{Dir: c.GitDir, Rules: workflow.MergeGate{E: merges}},
	}
	// SSH sessions to administration targets, under the run's SSH grants (README, SSH access (V2)).
	sshGrants := &DBSSHGrants{DB: pool}
	sshRoute := &SSHRoute{
		Verifier:                   verifier,
		WhoIs:                      whois,
		Source:                     secretbroker.NewClient(c.BrokerSocket),
		Grants:                     sshGrants,
		Log:                        &DBSSHSessions{DB: pool},
		Activity:                   activity,
		TrustForwardedFromLoopback: c.TrustForwarded,
		TrustedForwarders:          c.TrustedForwarders,
		Next:                       secrets,
	}
	c.Routes = sshRoute
	hub := &Hub{DB: pool, Box: box, Key: c.HubKey, Router: router, Refresher: router.Refresher, WhoIs: whois,
		TrustForwardedFromLoopback: c.TrustForwarded, TrustedForwarders: c.TrustedForwarders}
	if c.HubKey != "" {
		if err := pool.QueryRow(ctx, `SELECT id FROM accounts WHERE username = $1`, c.HubAccount).Scan(&hub.AccountID); err != nil {
			_, _ = httpLn.Close(), proxyLn.Close()
			return fmt.Errorf("INTELLIGENCE_GATEWAY_HUB_ACCOUNT %q: %w", c.HubAccount, err)
		}
		log.Printf("intelligence gateway: serving the T3 Code hub (/v0/management/) for account %q", c.HubAccount)
	}
	c.Hub = hub
	intercepted := interceptedProxy(proxy)
	// A hard revoke of a run's gateway access cuts its streams in flight, on every route.
	verifier.OnCut = func(id string) {
		proxy.Cut(id)
		secrets.Cut(id)
		intercepted.Cut(id)
		sshRoute.Cut(id)
	}
	if c.TrustForwarded && c.TrustedForwarders != nil {
		log.Printf("intelligence gateway: callers named by tailscale serve on loopback and on %v", c.TrustedForwarders)
	}
	c.Connect = &ConnectProxy{
		Verifier:                       verifier,
		WhoIs:                          whois,
		Egress:                         egress,
		Activity:                       activity,
		Deny:                           c.ConnectDeny,
		TrustProxyProtocolFromLoopback: c.TrustForwarded,
		TrustedForwarders:              c.TrustedForwarders,
	}
	if ca != nil {
		c.Connect.Local = (&Intercept{CA: ca, Proxy: intercepted}).Local
		log.Printf("intelligence gateway: intercepting TLS for antigravity's hard-coded Google hosts with %v", ca)
	} else {
		log.Printf("intelligence gateway: no INTELLIGENCE_GATEWAY_CA, so the CONNECT proxy intercepts nothing")
	}
	// The listeners and the recorder outlive ctx (SIGTERM) until the drain is over, so the last
	// streams are still checked against revocations and recorded.
	bg, stop := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	for _, run := range []func(context.Context){
		func(c context.Context) { _ = verifier.Run(c) },
		func(c context.Context) { _ = logins.Run(c) },
		router.Run,
		recorder.Run,
		// Each Claude broker login's week, read on a timer: gateway-routed hosts run no cswap, and
		// an idle login sends no quota headers (ClaudeMeter).
		(&ClaudeMeter{DB: pool, Box: box, Refresher: router.Refresher}).Run,
		egress.Run,
		// The server alerts when this beat goes stale (gatewayhealth.Watcher).
		func(c context.Context) { gatewayhealth.RunHeartbeat(c, pool, instanceName(), version, nil) },
		// The stall watchdog reads each run's streams in flight and last call (run_liveness_at).
		func(c context.Context) { activity.Run(c, pool, instanceName(), nil) },
		// A revoked SSH grant (or its run's end, or its target's removal) ends its open sessions.
		func(c context.Context) { sshGrants.Run(c, func(g string) { sshRoute.Revoke(g) }) },
	} {
		wg.Add(1)
		go func() { defer wg.Done(); run(bg) }()
	}
	err = Serve(ctx, c, httpLn, proxyLn)
	stop()
	wg.Wait()
	return err
}

// interceptedProxy is the Proxy that serves the CONNECT interception's requests: served like the
// provider routes', with their own upstream connections (verified against the system's roots),
// never the client's tunnel, and through p's Router, so session affinity, failover, the in-flight
// cap and the token buckets apply to them as to the provider routes; and p's verifier, recorder
// and budgets. It has its own requests in flight (Cut) and no providers: Intercept names the
// host's.
func interceptedProxy(p *Proxy) *Proxy {
	return &Proxy{Verifier: p.Verifier, Logins: p.Logins, Router: p.Router, Recorder: p.Recorder, Budgets: p.Budgets, Activity: p.Activity,
		Transport: p.Transport, IdleTimeout: p.IdleTimeout, Logf: p.Logf, Now: p.Now}
}

// instanceName names this gateway process in gateway_heartbeats: its hostname (the container's).
func instanceName() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "gateway"
}

// Serve serves on the two listeners until ctx ends. Then it stops accepting on both and waits up
// to c.DrainTimeout for requests and tunnels in flight; any still open then are cut, and it
// returns ErrDrainTimeout. It takes ownership of both listeners.
func Serve(ctx context.Context, c Config, httpLn, proxyLn net.Listener) error {
	srv := &http.Server{Handler: handler(c), ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(httpLn) }()

	var proxyWG sync.WaitGroup
	proxyWG.Add(1)
	go func() {
		defer proxyWG.Done()
		if c.Connect != nil {
			_ = c.Connect.Serve(proxyLn)
			return
		}
		closeEach(ctx, proxyLn)
	}()

	var err error
	select {
	case <-ctx.Done():
	case err = <-served:
		// the HTTP listener failed on its own: stop the proxy port too
	}
	log.Printf("intelligence gateway draining: waiting up to %v for requests in flight", c.DrainTimeout)
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.DrainTimeout)
	defer cancel()
	// The proxy port drains beside the HTTP port, under the same deadline.
	connectDone := make(chan error, 1)
	go func() {
		var cerr error
		if c.Connect != nil {
			cerr = c.Connect.Shutdown(drain) // closes the listener, so its Serve returns
		}
		_ = proxyLn.Close()
		proxyWG.Wait()
		connectDone <- cerr
	}()
	// Shutdown does not wait for hijacked connections (WebSocket sessions): the routes' Drain
	// does, under the same deadline, and cuts what is left after it.
	sessions, _ := c.Routes.(SessionDrainer)
	if err != nil {
		cancel() // the HTTP port failed: cut the tunnels rather than drain them
		if sessions != nil {
			_ = sessions.Drain(drain)
		}
		if cerr := <-connectDone; cerr != nil && !errors.Is(cerr, context.Canceled) {
			return errors.Join(err, cerr)
		}
		return err
	}

	httpErr := srv.Shutdown(drain)
	if httpErr != nil {
		_ = srv.Close()
	} else if serr := <-served; serr != nil && !errors.Is(serr, http.ErrServerClosed) {
		httpErr = serr
	}
	var sessionErr error
	if sessions != nil {
		sessionErr = sessions.Drain(drain)
	}
	connectErr := <-connectDone
	switch {
	case errors.Is(httpErr, context.DeadlineExceeded), errors.Is(connectErr, context.DeadlineExceeded),
		errors.Is(sessionErr, context.DeadlineExceeded):
		return ErrDrainTimeout
	case httpErr != nil:
		return httpErr
	}
	log.Printf("intelligence gateway drained")
	return nil
}

// SessionDrainer is routes that hold connections http.Server.Shutdown does not wait for
// (WebSocket sessions, which are hijacked): Drain waits for them until ctx ends, then cuts them
// and returns ctx's error.
type SessionDrainer interface {
	Drain(ctx context.Context) error
}

func handler(c Config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintf(w, "ok %s\n", c.Version)
	})
	rest := c.Routes
	if rest == nil {
		rest = http.NotFoundHandler()
	}
	if c.Hub != nil {
		mux.Handle("/v0/management/", c.Hub)
	}
	mux.Handle("/", rest)
	return mux
}

// closeEach accepts connections on the proxy port and closes each at once: with no database the
// CONNECT proxy cannot check tokens. It returns when ln is closed.
func closeEach(ctx context.Context, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return
			}
			// a transient failure such as too many open files: back off, as net/http does
			time.Sleep(50 * time.Millisecond)
			continue
		}
		_ = conn.Close()
	}
}
