package hostsweb

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/pdwtokens"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// hostPDW is a made-up PDW: its issuer API, and its tools API for the children it minted.
type hostPDW struct {
	*httptest.Server
	mu     sync.Mutex
	mints  int
	calls  []string // "METHOD path body" of each tools request it took
	refuse bool     // answers every tools request 401, as for a child of a revoked issuer
	header http.Header
}

const hostPDWChild = "pdw_tok_secret"

func newHostPDW(t *testing.T) *hostPDW {
	t.Helper()
	p := &hostPDW{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		auth := r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/tokens/children" && auth == "Bearer intelligence:pdw_issuer01_made-up":
			p.mints++
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": hostPDWChild, "info": map[string]any{"id": "tok", "expires_at": time.Now().Add(24 * time.Hour)}})
		case r.URL.Path == "/api/tools" || strings.HasPrefix(r.URL.Path, "/api/tools/"):
			if p.refuse || !strings.HasSuffix(auth, ":"+hostPDWChild) {
				http.Error(w, "access token tok died with its issuer", http.StatusUnauthorized)
				return
			}
			body, _ := io.ReadAll(r.Body)
			p.calls = append(p.calls, r.Method+" "+r.URL.Path+" "+string(body))
			p.header = r.Header.Clone()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Set-Cookie", "pdw=1")
			if strings.Contains(string(body), "bad sql") {
				w.WriteHeader(http.StatusBadRequest)
			}
			_, _ = io.WriteString(w, `{"ok":true,"data":[{"?column?":1}]}`)
		default:
			http.Error(w, "no", http.StatusForbidden)
		}
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *hostPDW) took() (int, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mints, append([]string(nil), p.calls...)
}

// hostPDWServer is a server with an issuer for pdw, and pdw-box, a devbox it gives PDW access.
func hostPDWServer(t *testing.T, pdw *hostPDW) (h *testServer, d dbtest.DB, sync func(key string) hostclient.LeaseBundle, boxKey string) {
	t.Helper()
	d = dbtest.New(t)
	h = newServer(t, d, d.Owner, "v", func(c *Config) {
		c.SecretBox = testSecretBox(t)
		c.DevboxPDW = &pdwtokens.Config{BaseURL: pdw.URL, IssuerToken: "pdw_issuer01_made-up", TTL: 24 * time.Hour, IdleTimeout: time.Hour}
	})
	boxKey = keyOf(t, h, "pdw-box")
	ownerExec(t, d, `INSERT INTO broker_lease_hosts (account_id, host, kind, providers, lease_hours, enabled, pdw, created_at, updated_at)
		VALUES ($1, 'pdw-box', 'devbox', '{}', 24, true, true, now(), now())`, h.Account.ID)
	return h, d, func(key string) hostclient.LeaseBundle {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/broker/leases/sync", `{}`, map[string]string{"Authorization": "Bearer " + key})
		if rec.Code != http.StatusOK {
			t.Fatalf("sync: %d %s", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), hostPDWChild) {
			t.Fatal("the sync carries PDW's own token, which can write")
		}
		var b hostclient.LeaseBundle
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatal(err)
		}
		return b
	}, boxKey
}

// A host the broker leases to with PDW access gets its own key to the read-only PDW route in its
// lease sync, the same one on each sync; any other host gets none.
func TestBrokerSyncDeliversPDWAccessToLeaseHosts(t *testing.T) {
	t.Parallel()
	pdw := newHostPDW(t)
	h, _, sync, boxKey := hostPDWServer(t, pdw)
	otherKey := keyOf(t, h, "other-host")
	var first string
	for range 2 {
		b := sync(boxKey)
		if b.PDW == nil || !strings.HasPrefix(b.PDW.Token, pdwtokens.KeyPrefix) || b.PDW.BasePath != "/api/host-pdw" || b.PDW.ClientName != "pdw-box" {
			t.Fatal("the lease host got no PDW access")
		}
		if first != "" && first != b.PDW.Token {
			t.Fatal("the key changed between two syncs")
		}
		first = b.PDW.Token
	}
	if n, _ := pdw.took(); n != 1 {
		t.Fatalf("minted %d tokens for two syncs", n)
	}
	if b := sync(otherKey); b.PDW != nil {
		t.Fatal("a host the broker does not lease to got PDW access")
	}
}

// The route passes a box's PDW reads on with the server's own PDW token, and nothing else: no write
// tool, no other path, no other credential, and nothing at all once the box is torn down.
func TestHostPDWRouteIsReadOnlyAndEndsWithTheBox(t *testing.T) {
	t.Parallel()
	pdw := newHostPDW(t)
	h, d, sync, boxKey := hostPDWServer(t, pdw)
	key := sync(boxKey).PDW.Token
	ask := func(method, path, key, body string) *httptest.ResponseRecorder {
		t.Helper()
		return call(t, anon(h), method, "/api/host-pdw"+path, body, map[string]string{"Authorization": "Bearer pdw-box:" + key, "X-Trace-ID": "trace-1", "Cookie": "a=b"})
	}
	rec := ask(http.MethodPost, "/api/tools/sql", key, `{"sql":"SELECT 1"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) || rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("SELECT 1: %d %s", rec.Code, rec.Body)
	}
	if pdw.header.Get("X-Trace-ID") != "trace-1" || pdw.header.Get("Cookie") != "" {
		t.Errorf("PDW got trace %q and a cookie %v", pdw.header.Get("X-Trace-ID"), pdw.header.Get("Cookie") != "")
	}
	if rec := ask(http.MethodPost, "/api/tools/sql", key, `{"sql":"bad sql"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("PDW's own error came back as %d", rec.Code)
	}
	if rec := ask(http.MethodGet, "/api/tools", key, ""); rec.Code != http.StatusOK {
		t.Errorf("the tool list: %d", rec.Code)
	}
	if rec := ask(http.MethodPost, "/api/tools/skills__skill_read", key, `{}`); rec.Code != http.StatusOK {
		t.Errorf("reading a skill: %d", rec.Code)
	}
	_, before := pdw.took()
	for _, tool := range []string{"propose_mutation", "notify", "feed_push", "connection_call", "intelligence__propose_mutation", "a_tool_pdw_adds_later"} {
		if rec := ask(http.MethodPost, "/api/tools/"+tool, key, `{}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"read_only"`) {
			t.Errorf("%s: %d %s", tool, rec.Code, rec.Body)
		}
	}
	for _, path := range []string{"/api/tokens/children", "/api/mutations/approval-tokens/requests", "/api/tools/sql/../notify", "/api/tools/sql%2f..%2fnotify"} {
		if rec := ask(http.MethodPost, path, key, `{}`); rec.Code < 300 {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	for name, bad := range map[string]string{"no key": "", "the host's key": boxKey, "PDW's token": hostPDWChild} {
		if rec := ask(http.MethodPost, "/api/tools/sql", bad, `{}`); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	if err := pgx.BeginFunc(t.Context(), d.Owner, func(tx pgx.Tx) error {
		_, err := subbroker.RevokeHostTx(t.Context(), tx, "pdw-box", "teardown", time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if rec := ask(http.MethodPost, "/api/tools/sql", key, `{"sql":"SELECT 1"}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("after teardown: %d", rec.Code)
	}
	if _, after := pdw.took(); len(after) != len(before) {
		t.Errorf("refused requests reached PDW: %v", after[len(before):])
	}
}

// When PDW refuses the server's token (its issuer was replaced), the caller is told to try again and
// the host's next sync gets a new one.
func TestHostPDWRouteReplacesARefusedToken(t *testing.T) {
	t.Parallel()
	pdw := newHostPDW(t)
	h, _, sync, boxKey := hostPDWServer(t, pdw)
	key := sync(boxKey).PDW.Token
	pdw.mu.Lock()
	pdw.refuse = true
	pdw.mu.Unlock()
	rec := call(t, anon(h), http.MethodPost, "/api/host-pdw/api/tools/sql", `{}`, map[string]string{"Authorization": "Bearer pdw-box:" + key})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "try again") {
		t.Fatalf("a refused token: %d %s", rec.Code, rec.Body)
	}
	sync(boxKey)
	if n, _ := pdw.took(); n != 2 {
		t.Fatalf("minted %d, want a replacement", n)
	}
}

// The whole way with the real pdw CLI, where there is one: a host's lease sync writes and links its
// config, pdw sql reads through the route, a write tool is refused, and after the box's teardown and
// its next sync pdw is signed out.
func TestHostPDWWithTheRealCLI(t *testing.T) {
	t.Parallel()
	cli := pdwCLI()
	if cli == "" {
		t.Skip("no pdw CLI (INTELLIGENCE_TEST_PDW_CLI or PATH)")
	}
	up := newHostPDW(t)
	h, d, _, boxKey := hostPDWServer(t, up)
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	home, keyFile := t.TempDir(), filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte(boxKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &hostclient.LeaseSync{Dir: devboxsecrets.Dir{Path: t.TempDir()}, PDWHome: home, Logf: t.Logf,
		FetchBundle: hostclient.FetchLeaseBundle(srv.Client(), srv.URL, &hostclient.Keys{File: keyFile, Server: srv.URL, Host: "pdw-box"}, nil, nil)}
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), cli, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "PDW_NO_AUTO_UPDATE=1"}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if out, err := run("sql", "SELECT 1"); err != nil {
		t.Fatalf("pdw sql: %v\n%s", err, out)
	}
	if _, calls := up.took(); len(calls) != 1 || !strings.Contains(calls[0], "SELECT 1") {
		t.Fatalf("PDW took %v", calls)
	}
	if out, err := run("call", "notify", "--data", `{}`); err == nil || !strings.Contains(out, "read-only") {
		t.Fatalf("a write tool: %v\n%s", err, out)
	}
	if err := pgx.BeginFunc(t.Context(), d.Owner, func(tx pgx.Tx) error {
		_, err := subbroker.RevokeHostTx(t.Context(), tx, "pdw-box", "teardown", time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if out, err := run("sql", "SELECT 1"); err == nil {
		t.Fatalf("after teardown pdw still reads:\n%s", out)
	}
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if out, err := run("sql", "SELECT 1"); err == nil || !strings.Contains(out, "not configured") {
		t.Fatalf("after the next sync: %v\n%s", err, out)
	}
}

// Without an issuer the route is there and says so.
func TestHostPDWRouteWithoutAnIssuer(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithSecrets(t, testSecretBox(t))
	rec := call(t, anon(h), http.MethodPost, "/api/host-pdw/api/tools/sql", `{}`, map[string]string{"Authorization": "Bearer x:" + pdwtokens.KeyPrefix + "x"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// POST /api/broker/hosts: "pdw" turns a host's PDW access on with its providers kept, and the
// Plans page's {host, providers} keeps it on.
func TestLeaseHostRouteKeepsOmittedSettings(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	keyOf(t, h, "linux-1")
	read := func() string {
		t.Helper()
		var s string
		if err := d.Owner.QueryRow(t.Context(), `SELECT array_to_string(providers, ',') || ' ' || pdw::text FROM broker_lease_hosts WHERE host = 'linux-1'`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, step := range []struct{ body, want string }{
		{`{"host":"linux-1","providers":["claude","codex","antigravity"]}`, "claude,codex,antigravity false"},
		{`{"host":"linux-1","pdw":true}`, "claude,codex,antigravity true"},
		{`{"host":"linux-1","providers":["claude","antigravity"]}`, "claude,antigravity true"},
	} {
		rec := call(t, h, http.MethodPost, "/api/broker/hosts", step.body, sameOriginFetch)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", step.body, rec.Code, rec.Body)
		}
		if got := read(); got != step.want {
			t.Fatalf("after %s: %q, want %q", step.body, got, step.want)
		}
	}
}
