package sshaccess

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zachlatta/intelligence/internal/gatewayrelay"
)

func testCA(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMintCertifiesOneSessionAndNothingMore(t *testing.T) {
	t.Parallel()
	ca := testCA(t)
	now := time.Unix(1_800_000_000, 0)
	m, err := Mint(ca, CertSpec{Login: "ops", Principal: "intelligence-target-web", RunID: "run-1", GrantID: "grant-1", Target: "web",
		Command: "uptime", SourceAddress: "192.0.2.10/32", ValidAfter: now, ValidBefore: now.Add(10 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	c := m.Cert
	if c.CertType != ssh.UserCert {
		t.Fatalf("cert type %d", c.CertType)
	}
	if got := strings.Join(c.ValidPrincipals, ","); got != "intelligence-target-web,intelligence-run-run-1" {
		t.Fatalf("principals %q", got)
	}
	if c.ValidAfter != uint64(now.Unix()) || c.ValidBefore != uint64(now.Add(10*time.Minute).Unix()) {
		t.Fatalf("window %d..%d", c.ValidAfter, c.ValidBefore)
	}
	if c.CriticalOptions["force-command"] != "uptime" || c.CriticalOptions["source-address"] != "192.0.2.10/32" {
		t.Fatalf("critical options %v", c.CriticalOptions)
	}
	if len(c.Extensions) != 0 {
		t.Fatalf("extensions %v: want none (no pty, agent, port or X11 forwarding, no user rc)", c.Extensions)
	}
	if !strings.Contains(c.KeyId, "run=run-1") || !strings.Contains(c.KeyId, "grant=grant-1") || !strings.Contains(c.KeyId, "target=web") {
		t.Fatalf("key id %q", c.KeyId)
	}
	checker := ssh.CertChecker{SupportedCriticalOptions: []string{"force-command", "source-address"}, IsUserAuthority: func(k ssh.PublicKey) bool { return bytes.Equal(k.Marshal(), ca.PublicKey().Marshal()) },
		Clock: func() time.Time { return now.Add(time.Minute) }}
	if err := checker.CheckCert("intelligence-target-web", c); err != nil {
		t.Fatalf("the CA's own check: %v", err)
	}
	checker.Clock = func() time.Time { return now.Add(11 * time.Minute) }
	if err := checker.CheckCert("intelligence-target-web", c); err == nil {
		t.Fatal("an expired certificate passed")
	}
	// Two sessions never share a key.
	m2, _ := Mint(ca, CertSpec{Login: "ops", Principal: "p", RunID: "r", Command: "x", ValidAfter: now, ValidBefore: now.Add(time.Minute)})
	if bytes.Equal(m.Cert.Key.Marshal(), m2.Cert.Key.Marshal()) || m.Cert.Serial == m2.Cert.Serial {
		t.Fatal("two mints share a key or serial")
	}
	if s := m.String(); strings.Contains(s, "PRIVATE") {
		t.Fatalf("String prints the key: %q", s)
	}
}

func TestMintRefusesAnEmptyWindowOrMissingFields(t *testing.T) {
	t.Parallel()
	ca := testCA(t)
	now := time.Now()
	for _, spec := range []CertSpec{
		{Principal: "p", RunID: "r", Command: "c", ValidAfter: now, ValidBefore: now.Add(time.Minute)},
		{Login: "l", Principal: "p", RunID: "r", ValidAfter: now, ValidBefore: now.Add(time.Minute)},
		{Login: "l", Principal: "p", RunID: "r", Command: "c", ValidAfter: now, ValidBefore: now},
	} {
		if _, err := Mint(ca, spec); err == nil {
			t.Fatalf("minted %+v", spec)
		}
	}
}

func TestParseMintedRoundTripsAndRefusesAForeignCertificate(t *testing.T) {
	t.Parallel()
	ca := testCA(t)
	now := time.Now()
	spec := CertSpec{Login: "ops", Principal: "p", RunID: "r", Command: "c", ValidAfter: now, ValidBefore: now.Add(time.Minute)}
	a, _ := Mint(ca, spec)
	b, _ := Mint(ca, spec)
	keyA, err := a.PrivateKeyPEM()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseMinted(keyA, a.CertificateLine())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := got.Signer(); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseMinted(keyA, b.CertificateLine()); err == nil {
		t.Fatal("a certificate for another key was accepted")
	}
}

func TestParseHostKeysWantsPlainKeys(t *testing.T) {
	t.Parallel()
	ca := testCA(t)
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ca.PublicKey())))
	keys, err := ParseHostKeys([]string{line + " host-a"})
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys %v err %v", keys, err)
	}
	for _, bad := range [][]string{nil, {"not a key"}} {
		if _, err := ParseHostKeys(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	now := time.Now()
	m, _ := Mint(ca, CertSpec{Login: "l", Principal: "p", RunID: "r", Command: "c", ValidAfter: now, ValidBefore: now.Add(time.Minute)})
	if _, err := ParseHostKeys([]string{m.CertificateLine()}); err == nil {
		t.Fatal("accepted a certificate as a pinned host key")
	}
}

// Wrap keeps the agent's command one word, whatever it holds, and passes stdin and the status.
func TestWrapRunsTheCommandVerbatimUnderSh(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	command := `printf '%s|%s\n' "it's" "$(cat)"; echo '$HOME "q" ` + "`x`" + `' >&2; exit 4`
	cmd := exec.Command("sh", "-c", Wrap(command, time.Minute))
	cmd.Stdin = strings.NewReader("in")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 4 {
		t.Fatalf("err = %v, want exit 4", err)
	}
	if out.String() != "it's|in\n" || errb.String() != "$HOME \"q\" `x`\n" {
		t.Fatalf("stdout %q stderr %q", out.String(), errb.String())
	}
}

func TestQuoteArgsKeepsEachArgumentOneWord(t *testing.T) {
	t.Parallel()
	if got := QuoteArgs([]string{"ls", "-l", "a b", "it's"}); got != `'ls' '-l' 'a b' 'it'\''s'` {
		t.Fatalf("got %s", got)
	}
}

// fakeGateway serves the /ssh/ upgrade with run, refusing with 403 when refuse is set.
func fakeGateway(t *testing.T, refuse bool, sawAuth *atomic.Value, run func(cmd string, stdin io.Reader, stdout, stderr io.Writer) End) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sawAuth != nil {
			sawAuth.Store(r.Header.Get("Authorization"))
		}
		if refuse || !IsUpgrade(r) || !strings.HasPrefix(r.URL.Path, "/ssh/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": "intelligence_forbidden", "message": "no live ssh grant"}})
			return
		}
		cmd, ok := ParseCommand(r.Header)
		if !ok {
			http.Error(w, "no command", http.StatusBadRequest)
			return
		}
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + UpgradeProtocol + "\r\nConnection: Upgrade\r\n\r\n")
		_ = brw.Flush()
		_ = ServeConn(struct {
			io.Reader
			io.Writer
		}{brw, conn}, nil, func(stdin io.Reader, stdout, stderr io.Writer) End {
			return run(cmd, stdin, stdout, stderr)
		})
	}))
}

func echoRun(cmd string, stdin io.Reader, stdout, stderr io.Writer) End {
	b, _ := io.ReadAll(stdin)
	_, _ = io.WriteString(stdout, cmd+":"+strings.ToUpper(string(b)))
	_, _ = io.WriteString(stderr, "warn")
	return End{Ended: EndExit, ExitStatus: 3}
}

func TestExecCarriesStdioAndTheEndOverTheUpgrade(t *testing.T) {
	t.Parallel()
	gw := fakeGateway(t, false, nil, echoRun)
	defer gw.Close()
	var out, errb bytes.Buffer
	big := strings.Repeat("x", 3*MaxFrame+7)
	end, err := Exec(context.Background(), gw.URL+"/ssh/web", "uptime", strings.NewReader(big), &out, &errb)
	if err != nil {
		t.Fatal(err)
	}
	if end.Ended != EndExit || end.ExitStatus != 3 {
		t.Fatalf("end %+v", end)
	}
	if out.String() != "uptime:"+strings.ToUpper(big) || errb.String() != "warn" {
		t.Fatalf("stdout %d bytes, stderr %q", out.Len(), errb.String())
	}
}

func TestExecReportsARefusalWithItsMessage(t *testing.T) {
	t.Parallel()
	gw := fakeGateway(t, true, nil, echoRun)
	defer gw.Close()
	_, err := Exec(context.Background(), gw.URL+"/ssh/web", "uptime", nil, nil, nil)
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusForbidden || e.Message != "no live ssh grant" {
		t.Fatalf("err = %v", err)
	}
}

// The container's relay carries the upgrade to the gateway and adds the run's token: the agent
// never holds one.
func TestExecThroughTheRunsRelay(t *testing.T) {
	t.Parallel()
	var auth atomic.Value
	gw := fakeGateway(t, false, &auth, echoRun)
	defer gw.Close()
	gwURL, _ := url.Parse(gw.URL)
	relay := httptest.NewServer(&gatewayrelay.Relay{Gateway: gwURL, Token: func(context.Context) (string, error) { return "igt_relaytoken", nil }})
	defer relay.Close()
	var out bytes.Buffer
	end, err := Exec(context.Background(), relay.URL+"/ssh/web", "df -h", strings.NewReader("in"), &out, nil)
	if err != nil {
		t.Fatal(err)
	}
	if end.ExitStatus != 3 || out.String() != "df -h:IN" {
		t.Fatalf("end %+v stdout %q", end, out.String())
	}
	if got, _ := auth.Load().(string); got != "Bearer igt_relaytoken" {
		t.Fatalf("the gateway saw Authorization %q", got)
	}
}

// When the agent goes away mid-session the gateway's side hears it (clientGone), so it can end
// the remote command.
func TestServeConnTellsWhenTheAgentGoes(t *testing.T) {
	t.Parallel()
	gone := make(chan struct{})
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, brw, _ := http.NewResponseController(w).Hijack()
		defer func() { _ = conn.Close() }()
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + UpgradeProtocol + "\r\nConnection: Upgrade\r\n\r\n")
		_ = brw.Flush()
		ctx, cancel := context.WithCancel(context.Background())
		_ = ServeConn(struct {
			io.Reader
			io.Writer
		}{brw, conn}, cancel, func(io.Reader, io.Writer, io.Writer) End {
			<-ctx.Done()
			close(gone)
			return End{Ended: EndClientGone}
		})
	}))
	defer gw.Close()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	pr, _ := io.Pipe() // stdin that never ends
	go func() { _, err := Exec(ctx, gw.URL+"/ssh/web", "sleep 300", pr, nil, nil); errc <- err }()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway's side never heard the agent go")
	}
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
