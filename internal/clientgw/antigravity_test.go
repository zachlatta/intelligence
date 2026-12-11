package clientgw

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var agyOn = Config{GatewayURL: "https://gw.example:8443", Providers: []string{"claude", "codex", "antigravity"}, GatewayCA: "/cfg/ca.crt"}

// testCA is a self-signed CA certificate and its key, both PEM.
func testCA(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test gateway CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kd, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})
}

// Interactive agy: the Cloud Code route, the CONNECT proxy for the hosts agy reaches outside it,
// the gateway CA, file token storage, and a private HOME whose only difference from the real one
// is the token file.
func TestRouteAgyInteractive(t *testing.T) {
	t.Parallel()
	env := []string{"HOME=/users-dir/u", "PATH=/bin", "GEMINI_API_KEY=k", "HTTPS_PROXY=http://corp:8080", "SSL_CERT_FILE=/etc/roots.pem"}
	out, args, note, o := RouteWithOverlay(env, []string{"/bin/agy", "-p", "hi"}, agyOn, testToken, ok)
	if note != "" {
		t.Fatalf("note = %q", note)
	}
	if !slices.Equal(args, []string{"/bin/agy", "-p", "hi"}) {
		t.Fatalf("args = %q", args)
	}
	root := filepath.Join("/users-dir/u", ".local", "share", "intelligence", "client-agy", overlayKey("/users-dir/u"))
	want := map[string]string{
		"CLOUD_CODE_URL":                   "https://gw.example:8443/google",
		"HTTPS_PROXY":                      "http://run:" + testToken + "@gw.example:3128",
		"https_proxy":                      "http://run:" + testToken + "@gw.example:3128",
		"NO_PROXY":                         "gw.example," + wantPrivateNoProxy,
		"no_proxy":                         "gw.example," + wantPrivateNoProxy,
		"AGY_CA_CERT":                      "/cfg/ca.crt",
		"SSL_CERT_FILE":                    filepath.Join(root, "roots.pem"),
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "1",
		"HOME":                             filepath.Join(root, "home"),
		"PATH":                             "/bin",
	}
	for k, v := range want {
		if got, _ := envOf(out, k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if _, found := envOf(out, "GEMINI_API_KEY"); found {
		t.Error("GEMINI_API_KEY kept")
	}
	// agy 1.5.29 reads AGY_CLI_FORCE_FILE_TOKEN_STORAGE only; AGY_ACP_FORCE_FILE_STORAGE is T3
	// Code's own variable, which the wrapper neither adds nor claims
	if _, found := envOf(out, "AGY_ACP_FORCE_FILE_STORAGE"); found {
		t.Error("AGY_ACP_FORCE_FILE_STORAGE added")
	}
	if o == nil || !o.Home || o.Source != "/users-dir/u" || o.Path != filepath.Join(root, "home") || o.AppData != "antigravity-cli" ||
		o.Roots != filepath.Join(root, "roots.pem") || o.BaseRoots != "/etc/roots.pem" || o.CA != "/cfg/ca.crt" {
		t.Fatalf("overlay = %+v", o)
	}
}

// wantPrivateNoProxy is what every agy NO_PROXY ends with: loopback, the private and CGNAT ranges and
// .local, which the gateway's CONNECT port refuses, so tools agy starts reach other tailnet and LAN
// hosts directly.
var wantPrivateNoProxy = "localhost,127.0.0.1,::1," + strings.Join([]string{
	netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, 0, 0}), 8).String(),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 16, 0, 0}), 12).String(),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 168, 0, 0}), 16).String(),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10).String(),
}, ",") + ",fc00::/7,fe80::/10,.local"

// NO_PROXY keeps the gateway's own domain (its host less the first label, when that leaves at
// least two labels) and the private ranges off the proxy: only the hosts agy needs intercepted go
// through it.
func TestAgyNoProxy(t *testing.T) {
	t.Parallel()
	for gw, want := range map[string]string{
		"https://gw.tail0000.example.net:8443": "gw.tail0000.example.net,.tail0000.example.net," + wantPrivateNoProxy,
		"https://gw.example:8443":              "gw.example," + wantPrivateNoProxy, // no bare top-level suffix
		"https://gw:8443":                      "gw," + wantPrivateNoProxy,
		"https://[2001:db8::1]:8443":           "2001:db8::1," + wantPrivateNoProxy, // an address has no domain
	} {
		cfg := agyOn
		cfg.GatewayURL = gw
		out, _, note, _ := RouteWithOverlay([]string{"HOME=/users-dir/u"}, []string{"agy"}, cfg, testToken, ok)
		if note != "" {
			t.Fatalf("%s: note %q", gw, note)
		}
		for _, k := range []string{"NO_PROXY", "no_proxy"} {
			if got, _ := envOf(out, k); got != want {
				t.Errorf("%s: %s = %q, want %q", gw, k, got, want)
			}
		}
	}
	// the gateway's own CONNECT port, the one host agy must reach through the proxy, never matches
	if strings.Contains(agyNoProxy("gw.tail0000.example.net"), "googleapis") {
		t.Fatal("NO_PROXY exempts a Google host")
	}
}

// T3 Code's ACP instance names its own profile with --gemini-dir (either form) and app data dir:
// the wrapper points both the flag and GEMINI_HOME at an overlay of that profile.
func TestRouteAgyACPProfile(t *testing.T) {
	t.Parallel()
	for _, in := range [][]string{
		{"agy", "acp", "--gemini-dir", "/t3/profile", "--app-data-dir", "antigravity-acp"},
		{"agy", "acp", "--gemini-dir=/t3/profile", "--app_data_dir=antigravity-acp"},
	} {
		env := []string{"HOME=/users-dir/u", "GEMINI_HOME=/t3/profile"}
		out, args, note, o := RouteWithOverlay(env, in, agyOn, testToken, ok)
		if note != "" || o == nil {
			t.Fatalf("%q: note %q overlay %v", in, note, o)
		}
		gem := filepath.Join("/users-dir/u", ".local", "share", "intelligence", "client-agy", overlayKey("/t3/profile"), "gemini")
		if o.Home || o.Source != "/t3/profile" || o.Path != gem || o.AppData != "antigravity-acp" {
			t.Fatalf("%q: overlay = %+v", in, o)
		}
		if !slices.Contains(args, gem) && !slices.Contains(args, "--gemini-dir="+gem) {
			t.Fatalf("%q: args = %q", in, args)
		}
		if slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "/t3/profile") }) {
			t.Fatalf("%q: original profile left in args %q", in, args)
		}
		if v, _ := envOf(out, "GEMINI_HOME"); v != gem {
			t.Fatalf("GEMINI_HOME = %q", v)
		}
		if v, _ := envOf(out, "HOME"); v != "/users-dir/u" {
			t.Fatalf("HOME = %q", v)
		}
	}
}

// Every way of not routing agy starts it on its own login and builds no overlay; a preset
// CLOUD_CODE_URL that is the gateway's own is removed then, and any other preset endpoint is left.
func TestRouteAgyFallsBack(t *testing.T) {
	t.Parallel()
	noCA := agyOn
	noCA.GatewayCA = ""
	noAgy := agyOn
	noAgy.Providers = []string{"claude", "codex"}
	off := agyOn
	off.Off = true
	down := func(string) error { return errors.New("refused") }
	ours := "CLOUD_CODE_URL=https://gw.example:8443/google/"
	cases := []struct {
		name  string
		env   []string
		args  []string
		cfg   Config
		probe func(string) error
		note  string
		keep  bool // env unchanged (no gateway preset to remove)
	}{
		{"no CA", []string{"HOME=/h"}, []string{"agy"}, noCA, ok, "gateway CA", true},
		{"not allowed", []string{"HOME=/h"}, []string{"agy"}, noAgy, ok, "does not allow antigravity", true},
		{"down", []string{"HOME=/h", ours}, []string{"agy"}, agyOn, down, "does not answer", false},
		{"off", []string{"HOME=/h", ours}, []string{"agy"}, off, ok, "is off", false},
		{"leased", []string{"HOME=/h", "INTELLIGENCE_CREDENTIALS_DIR=/run/x"}, []string{"agy"}, agyOn, ok, "broker login", true},
		{"other endpoint", []string{"HOME=/h", "CLOUD_CODE_URL=http://127.0.0.1:9/google"}, []string{"agy"}, agyOn, ok, "already set", true},
		{"endpoint flag", []string{"HOME=/h"}, []string{"agy", "--cloud_code_endpoint", "https://x.example"}, agyOn, ok, "already set", true},
		{"no HOME", []string{"PATH=/bin"}, []string{"agy"}, agyOn, ok, "HOME", true},
		// an app data directory outside the overlay's Gemini directory would have agy read the
		// real token file (absolute, ..) or get the placeholder written through a linked parent
		// into the real directory (nested)
		{"absolute app data", []string{"HOME=/h"}, []string{"agy", "--app-data-dir", "/h/.gemini/antigravity-cli"}, agyOn, ok, "app data directory", true},
		{"parent app data", []string{"HOME=/h"}, []string{"agy", "--app_data_dir=../x"}, agyOn, ok, "app data directory", true},
		{"nested app data", []string{"HOME=/h"}, []string{"agy", "--app-data-dir", "a/b"}, agyOn, ok, "app data directory", true},
	}
	for _, c := range cases {
		out, args, note, o := RouteWithOverlay(c.env, c.args, c.cfg, testToken, c.probe)
		if o != nil || !slices.Equal(args, c.args) {
			t.Errorf("%s: routed (overlay %v, args %q)", c.name, o, args)
		}
		if !strings.Contains(note, c.note) {
			t.Errorf("%s: note = %q", c.name, note)
		}
		if c.keep && !slices.Equal(out, c.env) {
			t.Errorf("%s: env changed: %q", c.name, out)
		}
		if !c.keep {
			if _, found := envOf(out, "CLOUD_CODE_URL"); found {
				t.Errorf("%s: kept the gateway's CLOUD_CODE_URL", c.name)
			}
		}
		if strings.Contains(note, testToken) || slices.ContainsFunc(out, func(kv string) bool { return strings.Contains(kv, testToken) }) {
			t.Errorf("%s: the token is in the fallback", c.name)
		}
	}
	// the gateway's own CLOUD_CODE_URL preset is routed like an unset one
	if _, _, note, o := RouteWithOverlay([]string{"HOME=/h", ours}, []string{"agy"}, agyOn, testToken, ok); note != "" || o == nil {
		t.Fatalf("gateway preset: note %q", note)
	}
}

// The overlay links everything of the source but the token file, which is a placeholder holding
// the client token; the real token file is never read for its secret, changed or linked.
func TestBuildOverlayHome(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	cli := filepath.Join(home, ".gemini", "antigravity-cli")
	for _, d := range []string{cli, filepath.Join(home, ".gemini", "config"), filepath.Join(home, ".ssh")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	realTok := `{"token":{"access_token":"real-access","refresh_token":"real-refresh"},"auth_method":"consumer","id_token_email":"someone@example.com"}`
	for p, b := range map[string]string{
		filepath.Join(cli, "antigravity-oauth-token"): realTok,
		filepath.Join(cli, "settings.json"):           "{}",
		filepath.Join(home, ".gitconfig"):             "[user]",
	} {
		if err := os.WriteFile(p, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	certPEM, _ := testCA(t)
	ca := filepath.Join(dir, "ca.crt")
	base := filepath.Join(dir, "base.pem")
	if err := os.WriteFile(ca, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base, []byte("BASE ROOTS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "overlay")
	o := &Overlay{Home: true, Source: home, Path: filepath.Join(root, "home"), AppData: "antigravity-cli",
		Roots: filepath.Join(root, "roots.pem"), BaseRoots: base, CA: ca}
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	for range 2 { // idempotent
		if err := BuildOverlay(o, testToken, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{".gitconfig", ".ssh"} {
		if target, err := os.Readlink(filepath.Join(o.Path, n)); err != nil || target != filepath.Join(home, n) {
			t.Errorf("%s: link %q %v", n, target, err)
		}
	}
	if target, err := os.Readlink(filepath.Join(o.Path, ".gemini", "config")); err != nil || target != filepath.Join(home, ".gemini", "config") {
		t.Errorf(".gemini/config: %q %v", target, err)
	}
	if target, err := os.Readlink(filepath.Join(o.Path, ".gemini", "antigravity-cli", "settings.json")); err != nil || target != filepath.Join(cli, "settings.json") {
		t.Errorf("settings.json: %q %v", target, err)
	}
	ph := filepath.Join(o.Path, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	st, err := os.Lstat(ph)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
		t.Fatalf("placeholder %v %v", st, err)
	}
	var p struct {
		Token struct {
			AccessToken  string    `json:"access_token"`
			RefreshToken string    `json:"refresh_token"`
			TokenType    string    `json:"token_type"`
			Expiry       time.Time `json:"expiry"`
		} `json:"token"`
		AuthMethod string `json:"auth_method"`
		Email      string `json:"id_token_email"`
	}
	b, _ := os.ReadFile(ph)
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if p.Token.AccessToken != testToken || p.Token.RefreshToken != "" || p.Token.TokenType != "Bearer" || !p.Token.Expiry.After(now.Add(24*time.Hour)) ||
		p.AuthMethod != "consumer" || p.Email != "someone@example.com" {
		t.Fatalf("placeholder = %+v", p)
	}
	if strings.Contains(string(b), "real-") {
		t.Fatal("placeholder carries the real login's tokens")
	}
	if got, _ := os.ReadFile(filepath.Join(cli, "antigravity-oauth-token")); string(got) != realTok {
		t.Fatal("the real token file changed")
	}
	roots, _ := os.ReadFile(o.Roots)
	if !bytes.HasPrefix(roots, []byte("BASE ROOTS\n")) || !bytes.Contains(roots, certPEM) {
		t.Fatalf("roots = %q", roots)
	}
	// agy evicts a rejected credential: that removes only the placeholder, and the next start
	// writes it again
	if err := os.Remove(ph); err != nil {
		t.Fatal(err)
	}
	if err := BuildOverlay(o, otherToken, now); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(ph); !strings.Contains(string(b), otherToken) {
		t.Fatal("placeholder not rewritten with the current token")
	}
}

// T3 Code's profile: the overlay is of the profile directory, with its app data directory
// (antigravity-acp) holding the placeholder.
func TestBuildOverlayGeminiDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	prof := filepath.Join(dir, "profile")
	acp := filepath.Join(prof, "antigravity-acp")
	if err := os.MkdirAll(filepath.Join(acp, "conversations"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(prof, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acp, "antigravity-oauth-token"), []byte(`{"auth_method":"consumer"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	certPEM, _ := testCA(t)
	ca := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(ca, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	o := &Overlay{Source: prof, Path: filepath.Join(dir, "ov", "gemini"), AppData: "antigravity-acp", Roots: filepath.Join(dir, "ov", "roots.pem"), CA: ca}
	if err := BuildOverlay(o, testToken, time.Now()); err != nil {
		t.Fatal(err)
	}
	if target, _ := os.Readlink(filepath.Join(o.Path, "config")); target != filepath.Join(prof, "config") {
		t.Errorf("config link %q", target)
	}
	if target, _ := os.Readlink(filepath.Join(o.Path, "antigravity-acp", "conversations")); target != filepath.Join(acp, "conversations") {
		t.Errorf("conversations link %q", target)
	}
	if b, err := os.ReadFile(filepath.Join(o.Path, "antigravity-acp", "antigravity-oauth-token")); err != nil || !strings.Contains(string(b), testToken) {
		t.Fatalf("placeholder %v", err)
	}
	if roots, _ := os.ReadFile(o.Roots); !bytes.Contains(roots, certPEM) {
		t.Fatal("roots lack the CA")
	}
}

// install --gateway-ca takes the gateway CA's certificate only: a file with a private key (the
// gateway's own CA PEM holds both) or anything not a CA certificate is refused.
func TestInstallGatewayCA(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	tok := filepath.Join(home, "tok")
	if err := os.WriteFile(tok, []byte(testToken), 0o600); err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM := testCA(t)
	withKey := filepath.Join(home, "ca-and-key.pem")
	certOnly := filepath.Join(home, "ca.crt")
	junk := filepath.Join(home, "junk.pem")
	_ = os.WriteFile(withKey, append(append([]byte{}, certPEM...), keyPEM...), 0o600)
	_ = os.WriteFile(certOnly, certPEM, 0o644)
	_ = os.WriteFile(junk, []byte("not a cert"), 0o644)
	run := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := CLI(context.Background(), args, getenv, &out, &errb, ok)
		return code, out.String() + errb.String()
	}
	for _, bad := range []string{withKey, junk} {
		if code, msg := run("install", "--token-file", tok, "--gateway", "https://gw.example", "--gateway-ca", bad); code == 0 {
			t.Errorf("installed %s: %s", bad, msg)
		}
	}
	if _, err := os.Stat(CAPath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused CA was written")
	}
	if code, msg := run("install", "--token-file", tok, "--gateway", "https://gw.example", "--gateway-ca", certOnly); code != 0 {
		t.Fatalf("install = %d %s", code, msg)
	}
	cfg, _ := ReadConfig(ConfigPath(home))
	if cfg.GatewayCA != CAPath(home) || !slices.Equal(cfg.Providers, []string{"claude", "codex", "antigravity"}) {
		t.Fatalf("config = %+v", cfg)
	}
	if b, _ := os.ReadFile(CAPath(home)); !bytes.Equal(b, certPEM) {
		t.Fatal("CA not installed as given")
	}
	if code, msg := run("status"); code != 0 || !strings.Contains(msg, "test gateway CA") {
		t.Fatalf("status = %d %q", code, msg)
	}
	// agy is a provider name too, kept as antigravity
	if code, _ := run("install", "--token-file", tok, "--gateway", "https://gw.example", "--providers", "claude,agy"); code != 0 {
		t.Fatal("--providers claude,agy refused")
	}
	if cfg, _ := ReadConfig(ConfigPath(home)); !slices.Equal(cfg.Providers, []string{"claude", "antigravity"}) || cfg.GatewayCA != CAPath(home) {
		t.Fatalf("config = %+v", cfg)
	}
}

// T3 Code takes an Antigravity binary only when it is named agy: the shim is written under that
// name too.
func TestShimAgyNamedCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths, err := WriteShims(filepath.Join(dir, "shims"), "/opt/intelligence", map[string]string{"agy": "/bin/agy"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "shims", "agy-via-intelligence"), filepath.Join(dir, "shims", "named", "agy")}
	if !slices.Equal(paths, want) {
		t.Fatalf("paths = %q", paths)
	}
	for _, p := range want {
		b, err := os.ReadFile(p)
		if err != nil || !strings.Contains(string(b), `client exec -- '/bin/agy' "$@"`) {
			t.Fatalf("%s: %q %v", p, b, err)
		}
	}
}
