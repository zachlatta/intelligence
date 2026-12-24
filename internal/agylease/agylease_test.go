//go:build linux

package agylease

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

// The test binary stands in for two programs: the provider wrapper (AGYLEASE_TEST=wrapper runs Run
// on its arguments) and agy (a copy of it named agy).
func TestMain(m *testing.M) {
	switch {
	case filepath.Base(os.Args[0]) == "agy":
		os.Exit(fakeAgy())
	case os.Getenv("AGYLEASE_TEST") == "wrapper":
		code, note, ran := run(os.Environ(), os.Args[1:], false)
		if !ran {
			fmt.Println("not kept: " + note)
			os.Exit(99)
		}
		os.Exit(code)
	}
	os.Exit(m.Run())
}

// fakeAgy keeps its login as the real agy 1.6.3 does: it reads its token file once, at the start,
// uses the token until 5 minutes before its end, and then asks oauth2.googleapis.com for another
// with the file's refresh token, or fails if the file had none. Each line on stdin is a turn: one
// or more words, each a request to the model, whose token it prints. It saves a renewed token by
// replacing the file.
func fakeAgy() int {
	gem := filepath.Join(os.Getenv("HOME"), ".gemini")
	if i := slices.Index(os.Args, "--gemini-dir"); i > 0 {
		gem = os.Args[i+1]
	}
	path := filepath.Join(gem, "antigravity-cli", "antigravity-oauth-token")
	var f struct {
		Token struct {
			Access  string    `json:"access_token"`
			Refresh string    `json:"refresh_token"`
			Expiry  time.Time `json:"expiry"`
		} `json:"token"`
	}
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &f) != nil {
		fmt.Println("no login:", err)
		return 3
	}
	roots := x509.NewCertPool()
	pemData, _ := os.ReadFile(os.Getenv("SSL_CERT_FILE"))
	roots.AppendCertsFromPEM(pemData)
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{RootCAs: roots}}, Timeout: 40 * time.Second}
	model := func() string {
		ends := 5 * time.Minute
		if b, err := os.ReadFile(os.Getenv("AGY_ENDS_BELOW")); err == nil {
			ends, _ = time.ParseDuration(string(b))
		}
		if time.Until(f.Token.Expiry) < ends {
			if f.Token.Refresh == "" {
				return "oauth2: token expired and refresh token is not set"
			}
			res, err := hc.PostForm("https://oauth2.googleapis.com/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {f.Token.Refresh}})
			if err != nil {
				return "refresh: " + err.Error()
			}
			defer res.Body.Close()
			var r struct {
				Access string `json:"access_token"`
				In     int    `json:"expires_in"`
			}
			if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&r) != nil {
				return fmt.Sprintf("Authentication expired. Please log back in. (%d)", res.StatusCode)
			}
			f.Token.Access, f.Token.Expiry = r.Access, time.Now().Add(time.Duration(r.In)*time.Second)
			nb, _ := json.Marshal(f)
			if os.WriteFile(path+".new", nb, 0o600) != nil || os.Rename(path+".new", path) != nil {
				return "could not save the token"
			}
		}
		return f.Token.Access
	}
	fmt.Println("ready")
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var out []string
		for _, w := range strings.Fields(in.Text()) {
			switch {
			case w == "env":
				b, _ := json.Marshal(os.Environ())
				out = append(out, string(b))
			case strings.HasPrefix(w, "wait:"): // a tool call in the middle of the turn
				_, _ = http.Get(strings.TrimPrefix(w, "wait:"))
			case strings.HasPrefix(w, "exit"):
				return 7
			case strings.HasPrefix(w, "get:"):
				res, err := hc.Get(strings.TrimPrefix(w, "get:"))
				if err != nil {
					out = append(out, "failed")
					continue
				}
				body, _ := io.ReadAll(res.Body)
				_ = res.Body.Close()
				out = append(out, fmt.Sprintf("%d:%s", res.StatusCode, body))
			default:
				out = append(out, model())
			}
		}
		fmt.Println(strings.Join(out, " | "))
	}
	return 0
}

// box is a devbox: a user's home whose agy login is a link into the leased-credentials directory.
type box struct {
	t         *testing.T
	home      string
	secrets   devboxsecrets.Dir
	bin       string
	extraEnv  []string
	endsBelow string // file: a token with less than this left counts as ended for agy
}

func newBox(t *testing.T) *box {
	t.Helper()
	b := &box{t: t, home: t.TempDir(), endsBelow: filepath.Join(t.TempDir(), "ends-below")}
	b.secrets = devboxsecrets.Dir{Path: t.TempDir(), Home: b.home}
	b.bin = t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(b.bin, "agy")); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(b.home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(app, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(b.secrets.Path, devboxsecrets.AntigravityFile), filepath.Join(app, "antigravity-oauth-token")); err != nil {
		t.Fatal(err)
	}
	return b
}

// passTime ends every token with less than an hour left, in place of waiting for it.
func (b *box) passTime() {
	if err := os.WriteFile(b.endsBelow, []byte("1h"), 0o600); err != nil {
		b.t.Error(err)
	}
}

// lease has the host's lease sync write token, good for left, as the broker's newest.
func (b *box) lease(token string, left time.Duration) {
	b.t.Helper()
	file, _ := json.Marshal(map[string]any{"auth_method": "consumer", "id_token_email": "agy@example.com",
		"token": map[string]any{"access_token": token, "refresh_token": "", "token_type": "Bearer", "expiry": time.Now().Add(left).UTC().Format(time.RFC3339Nano)}})
	if _, err := b.secrets.Apply([]devboxsecrets.Lease{{Provider: "antigravity", Login: "agy@example.com", File: file}}, time.Now()); err != nil {
		b.t.Fatal(err)
	}
}

// agent is one running agy, started as Paseo starts it: through the wrapper, or not.
type agent struct {
	t   *testing.T
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Scanner
}

func (b *box) start(wrapped bool) *agent {
	b.t.Helper()
	agy := filepath.Join(b.bin, "agy")
	cmd := exec.Command(agy, "acp")
	if wrapped {
		self, _ := os.Executable()
		cmd = exec.Command(self, agy, "acp")
	}
	cmd.Env = append([]string{"HOME=" + b.home, "PATH=" + os.Getenv("PATH"), "AGYLEASE_TEST=wrapper", "AGY_ENDS_BELOW=" + b.endsBelow, "NO_PROXY=127.0.0.1", "TMPDIR=" + b.t.TempDir()}, b.extraEnv...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		b.t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		b.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		b.t.Fatal(err)
	}
	a := &agent{t: b.t, cmd: cmd, in: in, out: bufio.NewScanner(out)}
	a.out.Buffer(nil, 1<<20)
	b.t.Cleanup(func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if got := a.line(); got != "ready" {
		b.t.Fatalf("agy started with %q", got)
	}
	return a
}

func (a *agent) line() string {
	a.t.Helper()
	if !a.out.Scan() {
		a.t.Fatalf("agy ended: %v", a.out.Err())
	}
	return a.out.Text()
}

// turn is a message the Paseo daemon hands the running agent: a parent's `paseo send` does exactly
// this, with nothing of the host client's before it.
func (a *agent) turn(words string) string {
	a.t.Helper()
	if _, err := io.WriteString(a.in, words+"\n"); err != nil {
		a.t.Fatal(err)
	}
	return a.line()
}

// The incident and its fix. An idle sub-agent's token ends while the broker's next one is already on
// the devbox; then its parent resumes it with `paseo send`, which goes to the Paseo daemon and never
// to the host client, so nothing reloads it. On its own agy fails; kept, it carries on.
func TestAParentResumesAnAgentAfterItsTokenChanged(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.lease("tok-1", 30*time.Minute)
	bare, kept := b.start(false), b.start(true)
	if got := kept.turn("go"); got != "tok-1" {
		t.Fatalf("first turn = %q", got)
	}
	b.lease("tok-2", 2*time.Hour) // the broker refreshed, and the host synced it
	b.passTime()
	if got := bare.turn("resumed"); !strings.Contains(got, "token expired and refresh token is not set") {
		t.Fatalf("an agy on its own = %q: the test no longer shows the incident", got)
	}
	if got := kept.turn("resumed"); got != "tok-2" {
		t.Errorf("resumed by its parent = %q, want the new token", got)
	}
}

// A token that ends in the middle of a turn is renewed between two of the turn's requests.
func TestATokenChangesInTheMiddleOfATurn(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.lease("tok-1", 30*time.Minute)
	a := b.start(true)
	tool := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		b.lease("tok-2", 2*time.Hour)
		b.passTime()
	}))
	defer tool.Close()
	if got := a.turn("think wait:" + tool.URL + " think"); got != "tok-1 | tok-2" {
		t.Errorf("turn = %q, want tok-1 then tok-2", got)
	}
}

// Nothing of the login reaches the disk or outlives its lease, agy's state stays on disk, and what
// agy is told is only what it needs.
func TestTheTokenStaysInRAMAndGoesWithTheLease(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.lease("tok-1", time.Hour)
	b.extraEnv = []string{"HTTP_PROXY=http://192.0.2.1:9"}
	a := b.start(true)
	if got := a.turn("go"); got != "tok-1" {
		t.Fatalf("turn = %q", got)
	}
	holds := func(root, word string) (at []string) {
		_ = filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() {
				if data, _ := os.ReadFile(p); bytes.Contains(data, []byte(word)) {
					at = append(at, p)
				}
			}
			return nil
		})
		return at
	}
	if at := holds(b.home, "tok-1"); len(at) != 0 {
		t.Errorf("the token is on disk: %v", at)
	}
	if st, err := os.Lstat(filepath.Join(b.home, ".gemini", "antigravity-cli", "antigravity-oauth-token")); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Error("agy replaced the devbox's link to its lease")
	}
	overlay := filepath.Join(b.secrets.Path, "agy-live")
	if len(holds(overlay, "tok-1")) != 1 {
		t.Error("agy's own save is not in the RAM directory: the test shows nothing")
	}
	if target, err := os.Readlink(filepath.Join(overlay, "agy@example.com", "gemini", "antigravity-cli", "conversations")); err != nil ||
		target != filepath.Join(b.home, ".gemini", "antigravity-cli", "conversations") {
		t.Errorf("conversations -> %q, %v; want the home's, on disk", target, err)
	}

	var env []string
	if err := json.Unmarshal([]byte(a.turn("env")), &env); err != nil {
		t.Fatal(err)
	}
	for _, kv := range env {
		if strings.Contains(kv, "tok-1") {
			t.Errorf("the token is in agy's environment")
		}
	}
	if !slices.Contains(env, "HOME="+b.home) || !slices.Contains(env, "HTTP_PROXY=http://192.0.2.1:9") {
		t.Errorf("the rest of the environment changed: %q", env)
	}

	b.lease("tok-2", time.Hour) // another sync keeps the agent's directory
	if _, err := os.Stat(overlay); err != nil {
		t.Errorf("a sync removed a running agent's directory: %v", err)
	}
	if _, err := b.secrets.Apply(nil, time.Now()); err != nil { // revoked, as at teardown
		t.Fatal(err)
	}
	if at := holds(b.secrets.Path, "tok-"); len(at) != 0 {
		t.Errorf("tokens outlive the lease: %v", at)
	}
}

// Once the lease is gone a refresh is refused.
func TestARevokedLeaseIsNotAnswered(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.lease("tok-1", 30*time.Minute)
	a := b.start(true)
	if got := a.turn("go"); got != "tok-1" {
		t.Fatalf("turn = %q", got)
	}
	if _, err := b.secrets.Apply(nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	b.passTime()
	if got := a.turn("go"); !strings.Contains(got, "Authentication expired") {
		t.Errorf("turn on a revoked lease = %q", got)
	}
}

func proxyRequest(t *testing.T, relay, user, target string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	c, err := net.Dial("tcp", relay)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	auth := ""
	if user != "" {
		auth = "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user)) + "\r\n"
	}
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", target, target, auth)
	br := bufio.NewReader(c)
	res, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return c, br, res.StatusCode
}

// The relay answers its own agent only, for one kind of request to one host, and passes everything
// else on untouched: through the agents' proxy when there is one.
func TestRelayAnswersOnlyItsAgentsRefresh(t *testing.T) {
	t.Parallel()
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	var asked []string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Method+" "+r.Host+" "+r.Header.Get("Proxy-Authorization"))
		mu.Unlock()
		if strings.HasPrefix(r.Host, "refused.") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		out, err := net.Dial("tcp", echo.Addr().String())
		if err != nil {
			return
		}
		c, _, _ := w.(http.Hijacker).Hijack()
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(out, c); _ = out.(*net.TCPConn).CloseWrite() }()
		_, _ = io.Copy(c, out)
		_ = c.Close()
	}))
	defer upstream.Close()
	up, _ := url.Parse(upstream.URL)
	r, err := startRelay(func() (string, time.Time, error) { return "tok-1", time.Now().Add(time.Hour), nil }, up)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	u, _ := url.Parse(r.URL())
	user := u.User.String()

	for _, who := range []string{"", "agy:wrong"} {
		if _, _, code := proxyRequest(t, u.Host, who, "oauth2.googleapis.com:443"); code != http.StatusProxyAuthRequired {
			t.Errorf("as %q: %d, want 407", who, code)
		}
	}
	c, br, code := proxyRequest(t, u.Host, user, "example.com:443")
	if code != 200 {
		t.Fatalf("a tunnel: %d", code)
	}
	_, _ = io.WriteString(c, "hello")
	_ = c.(*net.TCPConn).CloseWrite()
	if got, _ := io.ReadAll(br); string(got) != "hello" {
		t.Errorf("through the tunnel = %q", got)
	}
	if _, _, code := proxyRequest(t, u.Host, user, "refused.example.com:443"); code != http.StatusForbidden {
		t.Errorf("a host the upstream proxy refuses: %d, want its 403", code)
	}
	mu.Lock()
	if !slices.Equal(asked, []string{"CONNECT example.com:443 ", "CONNECT refused.example.com:443 "}) {
		t.Errorf("upstream was asked %q", asked)
	}
	mu.Unlock()

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(r.CAPEM()) {
		t.Fatal("no CA")
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u), TLSClientConfig: &tls.Config{RootCAs: roots}}}
	ask := func(path string, form url.Values) (int, string) {
		t.Helper()
		res, err := hc.PostForm("https://oauth2.googleapis.com"+path, form)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	ours := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {devboxsecrets.AgyPlaceholder}}
	if code, body := ask("/token", ours); code != 200 || !strings.Contains(body, `"tok-1"`) {
		t.Errorf("refresh = %d %s", code, body)
	}
	for name, form := range map[string]url.Values{
		"someone else's refresh": {"grant_type": {"refresh_token"}, "refresh_token": {"another"}},
		"another grant":          {"grant_type": {"authorization_code"}, "refresh_token": {devboxsecrets.AgyPlaceholder}},
	} {
		if code, body := ask("/token", form); code != http.StatusForbidden || strings.Contains(body, "tok-1") {
			t.Errorf("%s = %d %s, want 403", name, code, body)
		}
	}
	if code, _ := ask("/revoke", ours); code != http.StatusForbidden {
		t.Errorf("/revoke = %d, want 403", code)
	}

	// Its CA vouches for that one host and no other, whoever trusts it.
	for _, cert := range r.ca.Certificate {
		ca, err := x509.ParseCertificate(cert)
		if err != nil || !ca.PermittedDNSDomainsCritical || !slices.Equal(ca.PermittedDNSDomains, []string{"oauth2.googleapis.com"}) || ca.MaxPathLen != 0 {
			t.Errorf("CA constraints: %+v, %v", ca, err)
		}
	}
}

// Whatever cannot be kept starts as before, and says why when there is a lease to keep.
func TestRunLeavesOtherStartsAlone(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.lease("tok-1", time.Hour)
	home := "HOME=" + b.home
	agy := filepath.Join(b.bin, "agy")
	plain := t.TempDir()
	for name, tc := range map[string]struct {
		env, args []string
		note      string
	}{
		"another CLI":           {[]string{home}, []string{"claude", "acp"}, ""},
		"not an agent":          {[]string{home}, []string{agy, "models"}, ""},
		"no lease":              {[]string{"HOME=" + plain}, []string{agy, "acp"}, ""},
		"on the gateway":        {[]string{home, "CLOUD_CODE_URL=https://gateway.example.com/google"}, []string{agy, "acp"}, ""},
		"its own directory":     {[]string{home}, []string{agy, "acp", "--gemini-dir", plain}, ""},
		"a proxy it cannot use": {[]string{home, "HTTPS_PROXY=socks5://192.0.2.1:9"}, []string{agy, "acp"}, "proxy"},
		"refreshes past it":     {[]string{home, "NO_PROXY=.googleapis.com"}, []string{agy, "acp"}, "NO_PROXY"},
	} {
		if _, note, ran := run(tc.env, tc.args, false); ran || (note == "") != (tc.note == "") || !strings.Contains(note, tc.note) {
			t.Errorf("%s: ran %v, note %q, want not run and %q", name, ran, note, tc.note)
		}
	}
	if _, note, ran := run([]string{home}, []string{agy, "acp"}, true); ran || !strings.Contains(note, "RAM") {
		t.Skipf("the test's directory is itself RAM-backed: %v %q", ran, note)
	}
}

// The wrapper is transparent: agy's exit code is its own, a signal reaches agy, and agy does not
// outlive it.
func TestTheWrapperEndsWithAgy(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.lease("tok-1", time.Hour)
	a := b.start(true)
	if _, err := io.WriteString(a.in, "exit\n"); err != nil {
		t.Fatal(err)
	}
	if err := a.cmd.Wait(); a.cmd.ProcessState.ExitCode() != 7 {
		t.Errorf("exit = %v, want agy's 7", err)
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		a := b.start(true)
		if err := a.cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
		// agy holds the other end of its stdout until it ends
		done := make(chan struct{})
		go func() {
			for a.out.Scan() {
			}
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Errorf("agy outlived its wrapper's %v", sig)
		}
	}
}
