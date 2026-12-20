package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// start runs the gateway on loopback ephemeral ports and returns the HTTP address, proxy listener and result.
func start(t *testing.T, ctx context.Context, c Config) (httpAddr string, proxy *net.TCPListener, done <-chan error) {
	t.Helper()
	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan error, 1)
	go func() { ch <- Serve(ctx, c, httpLn, proxyLn) }()
	return httpLn.Addr().String(), proxyLn.(*net.TCPListener), ch
}

func TestHealthzAnswers(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	httpAddr, _, done := start(t, ctx, Config{DrainTimeout: time.Second, Version: "abc123"})
	resp, err := http.Get("http://" + httpAddr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), "ok") || !strings.Contains(string(body), "abc123") {
		t.Fatalf("body %q: want ok and the version", body)
	}
	resp, err = http.Get("http://" + httpAddr + "/anthropic/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("stub served %d for a provider path, want 404", resp.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

func TestProxyPortAcceptsThenCloses(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, proxy, done := start(t, ctx, Config{DrainTimeout: time.Second})
	conn, err := net.Dial("tcp", proxy.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := conn.Read(make([]byte, 1))
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("read %d, %v: want the gateway to close the connection (EOF)", n, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	// Another parallel test may have bound the same ephemeral port by now.
	// Check the actual listener. A live one would time out or accept a client.
	_ = proxy.SetDeadline(time.Now())
	if c, err := proxy.Accept(); !errors.Is(err, net.ErrClosed) {
		if c != nil {
			_ = c.Close()
		}
		t.Fatalf("Accept after shutdown: %v, want net.ErrClosed", err)
	}
}

// slowHandler answers /slow only once release is closed, and says on entered when a request is in.
func slowHandler(entered chan<- struct{}, release <-chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/slow" {
			http.NotFound(w, r)
			return
		}
		entered <- struct{}{}
		<-release
		_, _ = io.WriteString(w, "finished")
	})
}

// TestSIGTERMWaitsForAnInFlightRequest sends the test process a real SIGTERM.
// Not parallel: the signal is process-wide.
func TestSIGTERMWaitsForAnInFlightRequest(t *testing.T) {
	// the same wiring as main: SIGTERM cancels the context Serve runs under
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	entered, release := make(chan struct{}, 1), make(chan struct{})
	httpAddr, _, done := start(t, ctx, Config{DrainTimeout: time.Minute, Routes: slowHandler(entered, release)})

	type result struct {
		body string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://" + httpAddr + "/slow")
		if err != nil {
			got <- result{err: err}
			return
		}
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		got <- result{string(b), err}
	}()
	<-entered
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
	// draining: new connections are refused, the in-flight request and Serve both wait
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", httpAddr, time.Second)
		if err != nil {
			break
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatal("gateway still accepts new connections while draining")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("Serve returned (%v) with a request in flight", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	r := <-got
	if r.err != nil || r.body != "finished" {
		t.Fatalf("in-flight request got %q, %v: want it to finish", r.body, r.err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the in-flight request finished")
	}
}

func TestDrainTimeoutCutsARequestThatOutlastsIt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered, release := make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	httpAddr, _, done := start(t, ctx, Config{DrainTimeout: 100 * time.Millisecond, Routes: slowHandler(entered, release)})
	go func() {
		resp, err := http.Get("http://" + httpAddr + "/slow")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-entered
	began := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrDrainTimeout) {
			t.Fatalf("Serve: %v, want ErrDrainTimeout", err)
		}
		if waited := time.Since(began); waited < 100*time.Millisecond {
			t.Fatalf("returned after %v, before the drain timeout", waited)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve outlived its drain timeout")
	}
}

func TestParseFlags(t *testing.T) {
	t.Parallel()
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	var stderr bytes.Buffer

	c, err := ParseConfig(nil, getenv, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":8443" || c.ProxyAddr != ":3128" || c.DrainTimeout != 45*time.Minute {
		t.Fatalf("defaults %+v: want :8443, :3128, 45m", c)
	}
	if c.TailscaleSocket != "/var/run/tailscale/tailscaled.sock" || !c.TrustForwarded || c.SpoolDir == "" || c.SpoolMax != 64<<20 {
		t.Fatalf("defaults %+v: want tailscaled's socket, trusted forwarding, a spool dir and 64 MiB", c)
	}
	if c.DatabaseURL != "" || c.SecretsKey != "" {
		t.Fatalf("defaults %+v: no database or key without their variables", c)
	}

	env["INTELLIGENCE_GATEWAY_DRAIN_TIMEOUT"] = "10m"
	env["INTELLIGENCE_GATEWAY_HTTP_ADDR"] = "127.0.0.1:9000"
	c, err = ParseConfig(nil, getenv, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if c.DrainTimeout != 10*time.Minute || c.HTTPAddr != "127.0.0.1:9000" {
		t.Fatalf("env %+v: want 10m and 127.0.0.1:9000", c)
	}

	// a flag wins over its env variable
	c, err = ParseConfig([]string{"-drain-timeout", "90s", "-http-addr", ":1", "-proxy-addr", ":2"}, getenv, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if c.DrainTimeout != 90*time.Second || c.HTTPAddr != ":1" || c.ProxyAddr != ":2" {
		t.Fatalf("flags %+v: want 90s, :1, :2", c)
	}

	env["DATABASE_URL"] = "postgres://gateway@db/intelligence"
	env["INTELLIGENCE_SECRETS_KEY"] = "a-key"
	env["INTELLIGENCE_GATEWAY_TAILSCALE_SOCKET"] = "/run/ts.sock"
	env["INTELLIGENCE_GATEWAY_TRUST_FORWARDED"] = "false"
	env["INTELLIGENCE_GATEWAY_SPOOL_DIR"] = "/data/spool"
	env["INTELLIGENCE_GATEWAY_SPOOL_MAX_BYTES"] = "1048576"
	c, err = ParseConfig(nil, getenv, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if c.DatabaseURL != env["DATABASE_URL"] || c.SecretsKey != "a-key" || c.TailscaleSocket != "/run/ts.sock" || c.TrustForwarded ||
		c.SpoolDir != "/data/spool" || c.SpoolMax != 1<<20 {
		t.Fatalf("env %+v", c)
	}
	c, err = ParseConfig([]string{"-trust-forwarded=true", "-spool-dir", "/s", "-tailscale-socket", "/t.sock", "-spool-max-bytes", "10"}, getenv, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if !c.TrustForwarded || c.SpoolDir != "/s" || c.TailscaleSocket != "/t.sock" || c.SpoolMax != 10 {
		t.Fatalf("flags %+v", c)
	}
	for _, k := range []string{"DATABASE_URL", "INTELLIGENCE_SECRETS_KEY", "INTELLIGENCE_GATEWAY_TAILSCALE_SOCKET", "INTELLIGENCE_GATEWAY_TRUST_FORWARDED",
		"INTELLIGENCE_GATEWAY_SPOOL_DIR", "INTELLIGENCE_GATEWAY_SPOOL_MAX_BYTES"} {
		delete(env, k)
	}
	for k, v := range map[string]string{"INTELLIGENCE_GATEWAY_TRUST_FORWARDED": "maybe", "INTELLIGENCE_GATEWAY_SPOOL_MAX_BYTES": "-1"} {
		env[k] = v
		if _, err := ParseConfig(nil, getenv, &stderr); err == nil {
			t.Errorf("ParseConfig accepted %s=%s", k, v)
		}
		delete(env, k)
	}

	// The secret routes' values come from the broker's socket: its default path unless set.
	c, err = ParseConfig(nil, getenv, &stderr)
	if err != nil || c.BrokerSocket != "/run/intelligence-secret-broker/broker.sock" {
		t.Fatalf("broker socket default %+v %v", c, err)
	}
	env["INTELLIGENCE_GATEWAY_BROKER_SOCKET"] = "/run/b/broker.sock"
	if c, err = ParseConfig(nil, getenv, &stderr); err != nil || c.BrokerSocket != "/run/b/broker.sock" {
		t.Fatalf("broker socket env %+v %v", c, err)
	}
	if c, err = ParseConfig([]string{"-broker-socket", "/s.sock"}, getenv, &stderr); err != nil || c.BrokerSocket != "/s.sock" {
		t.Fatalf("broker socket flag %+v %v", c, err)
	}
	if _, err := ParseConfig([]string{"-broker-socket", "relative.sock"}, getenv, &stderr); err == nil {
		t.Error("ParseConfig accepted a relative broker socket")
	}
	delete(env, "INTELLIGENCE_GATEWAY_BROKER_SOCKET")

	for _, bad := range [][]string{{"-drain-timeout", "-1s"}, {"-drain-timeout", "soon"}, {"extra"}} {
		if _, err := ParseConfig(bad, getenv, &stderr); err == nil {
			t.Errorf("ParseConfig(%q) accepted", bad)
		}
	}
	env["INTELLIGENCE_GATEWAY_DRAIN_TIMEOUT"] = "never"
	if _, err := ParseConfig(nil, getenv, &stderr); err == nil {
		t.Error("ParseConfig accepted a bad INTELLIGENCE_GATEWAY_DRAIN_TIMEOUT")
	}
	delete(env, "INTELLIGENCE_GATEWAY_DRAIN_TIMEOUT")
}

func TestParseConnectDenyList(t *testing.T) {
	t.Parallel()
	env := map[string]string{"INTELLIGENCE_GATEWAY_CONNECT_DENY": "blocked.example.com,198.51.100.0/24"}
	getenv := func(k string) string { return env[k] }
	var stderr bytes.Buffer
	c, err := ParseConfig(nil, getenv, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if !c.ConnectDeny.DeniesHost("x.blocked.example.com") || !c.ConnectDeny.DeniesAddr(netip.MustParseAddr("198.51.100.4")) {
		t.Errorf("deny list from env: %v", c.ConnectDeny)
	}
	c, err = ParseConfig([]string{"-connect-deny", "other.example.com"}, getenv, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if c.ConnectDeny.DeniesHost("blocked.example.com") || !c.ConnectDeny.DeniesHost("other.example.com") {
		t.Errorf("a flag wins over its env variable: %v", c.ConnectDeny)
	}
	if _, err := ParseConfig([]string{"-connect-deny", "not a host"}, getenv, &stderr); err == nil {
		t.Error("ParseConfig accepted a bad deny list")
	}
	if c, _ := ParseConfig(nil, func(string) string { return "" }, &stderr); !c.ConnectDeny.Empty() {
		t.Errorf("default deny list %v, want empty", c.ConnectDeny)
	}
}

// With a CONNECT proxy configured, the proxy port serves it, and a stop drains its tunnels too.
func TestServeRunsTheConnectProxyAndDrainsIt(t *testing.T) {
	t.Parallel()
	h := &connectHarness{dns: newFakeDNS("example.com"), whois: &fakeWhoIs{host: "host-a"}, token: newGatewayToken(t)}
	verifier := &fakeVerifier{grants: map[string]gatewayauth.Grant{h.token: {AccountID: 1, Host: "host-a"}}}
	cp := &ConnectProxy{Verifier: verifier, WhoIs: h.whois, Resolve: h.dns.resolve, AllowPrivate: true, Logf: t.Logf}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, proxy, done := start(t, ctx, Config{DrainTimeout: 200 * time.Millisecond, Connect: cp})
	h.addr = proxy.Addr().String()
	if resp, _, _ := h.connect(t, "example.com:443", ""); resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("unauthenticated CONNECT: %d, want 407", resp.StatusCode)
	}
	// A tunnel that keeps sending outlasts the drain timeout and is cut.
	up, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = up.Close() }()
	go func() {
		c, err := up.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		for {
			if _, err := c.Write([]byte("x")); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	_, port, _ := net.SplitHostPort(up.Addr().String())
	if resp, _, _ := h.connect(t, "example.com:"+port, basic("run", h.token)); resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT: %d", resp.StatusCode)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrDrainTimeout) {
			t.Fatalf("Serve: %v, want ErrDrainTimeout for the tunnel it cut", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve outlived its drain timeout")
	}
}

func TestParseGatewayCAPath(t *testing.T) {
	t.Parallel()
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	var stderr bytes.Buffer
	c, err := ParseConfig(nil, getenv, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if c.CAPath != "" {
		t.Errorf("default CA path %q, want none (no interception)", c.CAPath)
	}
	env["INTELLIGENCE_GATEWAY_CA"] = "/run/secrets/gateway-ca.pem"
	if c, err = ParseConfig(nil, getenv, &stderr); err != nil || c.CAPath != "/run/secrets/gateway-ca.pem" {
		t.Errorf("env: %q, %v", c.CAPath, err)
	}
	if c, err = ParseConfig([]string{"-ca", "/other.pem"}, getenv, &stderr); err != nil || c.CAPath != "/other.pem" {
		t.Errorf("flag: %q, %v", c.CAPath, err)
	}
}

// The deployment flags: tailscale serve in a sidecar container (trusted forwarders) and a V1
// host's shared token (the host scope's in-flight cap and token bucket).
func TestParseForwardersAndHostScopeFlags(t *testing.T) {
	t.Parallel()
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	var stderr bytes.Buffer
	c, err := ParseConfig(nil, getenv, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if c.TrustedForwarders != nil || c.HostRunCap != 0 || c.HostBucketRate != 0 {
		t.Fatalf("defaults: %v %d %v, want none (loopback only, the run's limits)", c.TrustedForwarders, c.HostRunCap, c.HostBucketRate)
	}
	env["INTELLIGENCE_GATEWAY_TRUSTED_FORWARDERS"] = "gw-sidecar, 198.51.100.0/24"
	env["INTELLIGENCE_GATEWAY_HOST_RUN_CAP"] = "32"
	env["INTELLIGENCE_GATEWAY_HOST_BUCKET_RATE"] = "8.5"
	c, err = ParseConfig(nil, getenv, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if c.TrustedForwarders.String() != "gw-sidecar,198.51.100.0/24" || c.HostRunCap != 32 || c.HostBucketRate != 8.5 {
		t.Fatalf("env: %v %d %v", c.TrustedForwarders, c.HostRunCap, c.HostBucketRate)
	}
	c, err = ParseConfig([]string{"-trusted-forwarders", "192.0.2.4", "-host-run-cap", "16", "-host-bucket-rate", "4"}, getenv, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if c.TrustedForwarders.String() != "192.0.2.4/32" || c.HostRunCap != 16 || c.HostBucketRate != 4 {
		t.Fatalf("flags: %v %d %v", c.TrustedForwarders, c.HostRunCap, c.HostBucketRate)
	}
	for k, v := range map[string]string{
		"INTELLIGENCE_GATEWAY_TRUSTED_FORWARDERS": "http://gw",
		"INTELLIGENCE_GATEWAY_HOST_RUN_CAP":       "0",
		"INTELLIGENCE_GATEWAY_HOST_BUCKET_RATE":   "-1",
	} {
		env := map[string]string{k: v}
		if _, err := ParseConfig(nil, func(k string) string { return env[k] }, &stderr); err == nil {
			t.Errorf("%s=%q: no error", k, v)
		}
	}
}
