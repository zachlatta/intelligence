// Package gateway is `intelligence gateway`, the agent API gateway that runs as its own deployment
// beside the server (deploy/gateway): the one place agents' model API traffic leaves from.
//
// Its HTTP port serves /healthz and the provider reverse proxies (Proxy): /anthropic/* for Claude
// Code and /openai/* for Codex. Each request carries a run's igt_ gateway token, checked by
// gatewayauth against the tailnet host it came from; the gateway swaps it for the broker login's
// access token, read from its sealed row (Logins), streams the response back as it comes, and
// records usage in gateway_requests (Recorder). The proxy port accepts and at once closes connections until the
// CONNECT proxy lands. On SIGTERM it drains.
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
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/secretbox"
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
	// Routes serves every path but /healthz; nil answers 404. Run sets it to the provider proxy.
	Routes http.Handler

	// DatabaseURL (DATABASE_URL) is the server's database, as its owner. Empty: no provider routes,
	// only /healthz.
	DatabaseURL string
	// SecretsKey (INTELLIGENCE_SECRETS_KEY) is the server's key, to open the broker's sealed logins.
	SecretsKey string
	// TailscaleSocket is tailscaled's local API socket, for WhoIs.
	TailscaleSocket string
	// TrustForwarded takes the caller from tailscale serve's X-Forwarded-For on loopback connections.
	TrustForwarded bool
	// SpoolDir holds request records while the database is unreachable; SpoolMax bounds it in bytes.
	SpoolDir string
	SpoolMax int64
	// WebSockets relays Codex's Responses over WebSocket (Proxy.WebSockets). Off by default:
	// upgrades are refused and Codex uses HTTP streaming.
	WebSockets bool
}

// ParseConfig reads the gateway's flags; each falls back to its INTELLIGENCE_GATEWAY_ variable,
// then to its default.
func ParseConfig(args []string, getenv func(string) string, stderr io.Writer) (Config, error) {
	c := Config{HTTPAddr: ":8443", ProxyAddr: ":3128", DrainTimeout: DefaultDrainTimeout,
		DatabaseURL: getenv("DATABASE_URL"), SecretsKey: getenv("INTELLIGENCE_SECRETS_KEY"),
		TailscaleSocket: DefaultTailscaleSocket, TrustForwarded: true,
		SpoolDir: filepath.Join(os.TempDir(), "intelligence-gateway-spool"), SpoolMax: DefaultSpoolMax}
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
	fs := flag.NewFlagSet("intelligence gateway", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.HTTPAddr, "http-addr", c.HTTPAddr, "HTTP listen address (/healthz); env INTELLIGENCE_GATEWAY_HTTP_ADDR")
	fs.StringVar(&c.ProxyAddr, "proxy-addr", c.ProxyAddr, "proxy listen address; env INTELLIGENCE_GATEWAY_PROXY_ADDR")
	fs.DurationVar(&c.DrainTimeout, "drain-timeout", c.DrainTimeout, "how long SIGTERM waits for requests in flight; env INTELLIGENCE_GATEWAY_DRAIN_TIMEOUT")
	fs.StringVar(&c.TailscaleSocket, "tailscale-socket", c.TailscaleSocket, "tailscaled's local API socket, for WhoIs; env INTELLIGENCE_GATEWAY_TAILSCALE_SOCKET")
	fs.BoolVar(&c.TrustForwarded, "trust-forwarded", c.TrustForwarded, "on loopback connections (tailscale serve), take the caller from X-Forwarded-For; env INTELLIGENCE_GATEWAY_TRUST_FORWARDED")
	fs.StringVar(&c.SpoolDir, "spool-dir", c.SpoolDir, "where request records wait while the database is unreachable; env INTELLIGENCE_GATEWAY_SPOOL_DIR")
	fs.BoolVar(&c.WebSockets, "websockets", c.WebSockets, "relay Codex's Responses over WebSocket frame by frame (off: upgrades are refused with 403); env INTELLIGENCE_GATEWAY_WEBSOCKETS")
	fs.Int64Var(&c.SpoolMax, "spool-max-bytes", c.SpoolMax, "the spool's bound; env INTELLIGENCE_GATEWAY_SPOOL_MAX_BYTES")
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
	return c, nil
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
	recorder := &Recorder{Store: &DBStore{DB: pool}, SpoolDir: c.SpoolDir, SpoolMax: c.SpoolMax}
	c.Routes = &Proxy{
		Providers:                  []*Provider{Anthropic(nil), OpenAI(nil)},
		Verifier:                   verifier,
		WhoIs:                      &TailscaleWhoIs{Socket: c.TailscaleSocket},
		Logins:                     logins,
		Recorder:                   recorder,
		TrustForwardedFromLoopback: c.TrustForwarded,
		WebSockets:                 c.WebSockets,
	}
	// The listeners and the recorder outlive ctx (SIGTERM) until the drain is over, so the last
	// streams are still checked against revocations and recorded.
	bg, stop := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	for _, run := range []func(context.Context){
		func(c context.Context) { _ = verifier.Run(c) },
		func(c context.Context) { _ = logins.Run(c) },
		recorder.Run,
	} {
		wg.Add(1)
		go func() { defer wg.Done(); run(bg) }()
	}
	err = Serve(ctx, c, httpLn, proxyLn)
	stop()
	wg.Wait()
	return err
}

// Serve serves on the two listeners until ctx ends. Then it stops accepting on both and waits up
// to c.DrainTimeout for requests in flight; any still open then are cut, and it returns
// ErrDrainTimeout. It takes ownership of both listeners.
func Serve(ctx context.Context, c Config, httpLn, proxyLn net.Listener) error {
	srv := &http.Server{Handler: handler(c), ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(httpLn) }()

	var proxyWG sync.WaitGroup
	proxyWG.Add(1)
	go func() { defer proxyWG.Done(); closeEach(ctx, proxyLn) }()

	var err error
	select {
	case <-ctx.Done():
	case err = <-served:
		// the HTTP listener failed on its own: stop the proxy port too
	}
	_ = proxyLn.Close()
	proxyWG.Wait()
	if err != nil {
		return err
	}

	log.Printf("intelligence gateway draining: waiting up to %v for requests in flight", c.DrainTimeout)
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.DrainTimeout)
	defer cancel()
	// Shutdown does not wait for hijacked connections (WebSocket sessions): the routes' Drain
	// does, within the same timeout, and cuts what is left after it.
	sessions, _ := c.Routes.(interface{ Drain(context.Context) error })
	if err := srv.Shutdown(drain); err != nil {
		_ = srv.Close()
		if sessions != nil {
			_ = sessions.Drain(drain)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return ErrDrainTimeout
		}
		return err
	}
	if sessions != nil {
		if err := sessions.Drain(drain); err != nil {
			return ErrDrainTimeout
		}
	}
	if err := <-served; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	log.Printf("intelligence gateway drained")
	return nil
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
	mux.Handle("/", rest)
	return mux
}

// closeEach accepts connections on the proxy port and closes each at once: the CONNECT proxy is
// not built yet. It returns when ln is closed.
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
