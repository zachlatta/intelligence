// Package gateway is `intelligence gateway`, the agent API gateway that runs as its own deployment
// beside the server (deploy/gateway). For now it is a stub: it answers /healthz on its HTTP port,
// accepts and at once closes connections on its proxy port, and drains on SIGTERM, so its
// deployment can land before the provider proxies do.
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
	"sync"
	"time"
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
	// Routes serves every path but /healthz; nil answers 404. Tests use it for slow requests.
	Routes http.Handler
}

// ParseConfig reads the gateway's flags; each falls back to its INTELLIGENCE_GATEWAY_ variable,
// then to its default.
func ParseConfig(args []string, getenv func(string) string, stderr io.Writer) (Config, error) {
	c := Config{HTTPAddr: ":8443", ProxyAddr: ":3128", DrainTimeout: DefaultDrainTimeout}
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
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("intelligence gateway takes no arguments, got %q", fs.Args())
	}
	if c.DrainTimeout < 0 {
		return Config{}, fmt.Errorf("drain timeout %v is negative", c.DrainTimeout)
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
	return Serve(ctx, c, httpLn, proxyLn)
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
	if err := srv.Shutdown(drain); err != nil {
		_ = srv.Close()
		if errors.Is(err, context.DeadlineExceeded) {
			return ErrDrainTimeout
		}
		return err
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

// closeEach accepts connections on the proxy port and closes each at once: the stub proxies
// nothing yet. It returns when ln is closed.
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
