package clientgw

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Antigravity (agy) through the gateway, as a run's agy is (README, Agent API gateway): its Cloud
// Code RPCs follow CLOUD_CODE_URL to the gateway's /google route, and the few Google hosts it
// reaches outside that (the account's profile, its remote config, its token refresh, telemetry)
// go through the gateway's CONNECT port, which intercepts them with the gateway CA. agy sends the
// access token in its credential file as its bearer, so it runs against an overlay of its
// directory in which only that file differs: a placeholder holding the client token. The host's
// own Antigravity login is never read for its token, changed or sent: agy evicts a credential a
// server rejects, so the real one must never reach the gateway.

// agyTokenFile is the credential file in agy's app data directory.
const agyTokenFile = "antigravity-oauth-token"

// agyDefaultAppData is agy's app data directory under its Gemini directory when none is named.
const agyDefaultAppData = "antigravity-cli"

// placeholderLife is how far ahead the placeholder's expiry is: far enough that agy makes no
// refresh call in a session (one would be answered by the gateway with the client token anyway).
const placeholderLife = 30 * 24 * time.Hour

// CAPath is where the gateway CA's certificate is kept for home's user (public; 0644).
func CAPath(home string) string {
	return filepath.Join(home, ".config", "intelligence", "client-gateway-ca.crt")
}

// overlayRoot is where agy's overlays live for home's user, one per source directory.
func overlayRoot(home string) string {
	return filepath.Join(home, ".local", "share", "intelligence", "client-agy")
}

// overlayKey names the overlay of source: the first 16 hex digits of its SHA-256.
func overlayKey(source string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(source)))
	return hex.EncodeToString(sum[:])[:16]
}

// Overlay is what BuildOverlay makes for one agy start.
type Overlay struct {
	// Home: Path is an overlay of the home directory Source (agy's .gemini under it); otherwise
	// of the Gemini directory Source (T3 Code's --gemini-dir profile).
	Home bool
	// Source is the real directory; Path its overlay.
	Source, Path string
	// AppData is agy's app data directory under the Gemini directory (antigravity-cli, or
	// T3 Code's antigravity-acp), which holds the token file.
	AppData string
	// Roots is the trust bundle written for SSL_CERT_FILE: BaseRoots (or the system's) and CA.
	Roots, BaseRoots, CA string
	// Notes is what BuildOverlay left as it was, and why, for the caller to say on stderr.
	Notes []string
}

// geminiDirFlags and appDataFlags are agy's spellings of those flags.
var (
	geminiDirFlags = []string{"--gemini-dir", "--gemini_dir"}
	appDataFlags   = []string{"--app-data-dir", "--app_data_dir"}
)

// flagValue is the value of the first of names in args (after args[0], up to "--"), as
// "--flag value" or "--flag=value", and where it sits: i the flag's index, eq whether the value is
// in it.
func flagValue(args []string, names []string) (val string, i int, eq bool) {
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		for _, n := range names {
			if a == n && i+1 < len(args) {
				return args[i+1], i, false
			}
			if v, ok := strings.CutPrefix(a, n+"="); ok {
				return v, i, true
			}
		}
	}
	return "", -1, false
}

// hasFlag says whether args (after args[0], up to "--") carry the flag in either form.
func hasFlag(args []string, names ...string) bool {
	_, i, _ := flagValue(args, names)
	if i >= 0 {
		return true
	}
	for _, a := range args[1:] {
		if a == "--" {
			break
		}
		for _, n := range names {
			if a == n {
				return true
			}
		}
	}
	return false
}

// routeAgy is env and args for agy through the gateway, and the overlay to build first. why is
// set (and the rest unset) when agy cannot be routed for a reason Route has not checked.
func routeAgy(env, args []string, cfg Config, tok string) (outEnv, outArgs []string, o *Overlay, why string) {
	home := envValue(env, "HOME")
	if home == "" || !filepath.IsAbs(home) {
		return nil, nil, nil, "HOME is not an absolute path, so there is nowhere to keep agy's overlay"
	}
	if cfg.GatewayCA == "" {
		return nil, nil, nil, "no gateway CA is installed (`intelligence client install --gateway-ca <file>`), and agy needs it for the hosts it reaches outside the Cloud Code route"
	}
	u, err := url.Parse(cfg.GatewayURL)
	if err != nil {
		return nil, nil, nil, "the gateway URL does not parse"
	}
	gwHost := u.Hostname()
	proxy := cfg.Proxy
	if proxy == "" {
		proxy = gwHost + ":3128"
	}
	proxyURL := (&url.URL{Scheme: "http", User: url.UserPassword("run", tok), Host: proxy}).String()
	noProxy := agyNoProxy(gwHost)

	root := ""
	appData := agyDefaultAppData
	if v, _, _ := flagValue(args, appDataFlags); v != "" {
		appData = v
	}
	if !filepath.IsLocal(appData) || filepath.Base(appData) != appData {
		// absolute or .. would have agy read the real token file; nested, the placeholder would be
		// written through the linked parent into the real directory
		return nil, nil, nil, "agy's app data directory " + appData + " is not one name under its Gemini directory, so the overlay cannot hold its token file"
	}
	o = &Overlay{AppData: appData, CA: cfg.GatewayCA, BaseRoots: envValue(env, "SSL_CERT_FILE")}
	add := map[string]string{}
	outArgs = args
	gem, gi, geq := flagValue(args, geminiDirFlags)
	if gem == "" {
		gem = envValue(env, "GEMINI_HOME")
	}
	switch {
	case gem != "":
		if !filepath.IsAbs(gem) {
			return nil, nil, nil, "agy's Gemini directory " + gem + " is not an absolute path"
		}
		root = filepath.Join(overlayRoot(home), overlayKey(gem))
		o.Source, o.Path = filepath.Clean(gem), filepath.Join(root, "gemini")
		add["GEMINI_HOME"] = o.Path
		if gi >= 0 {
			outArgs = append([]string(nil), args...)
			if geq {
				name, _, _ := strings.Cut(args[gi], "=")
				outArgs[gi] = name + "=" + o.Path
			} else {
				outArgs[gi+1] = o.Path
			}
		}
	default:
		root = filepath.Join(overlayRoot(home), overlayKey(home))
		o.Home, o.Source, o.Path = true, filepath.Clean(home), filepath.Join(root, "home")
		add["HOME"] = o.Path
	}
	o.Roots = filepath.Join(root, "roots.pem")
	for k, v := range map[string]string{
		"CLOUD_CODE_URL": cfg.GatewayURL + "/google",
		"HTTPS_PROXY":    proxyURL, "https_proxy": proxyURL,
		"NO_PROXY": noProxy, "no_proxy": noProxy,
		"AGY_CA_CERT":   cfg.GatewayCA,
		"SSL_CERT_FILE": o.Roots,
		// the file in the overlay, never a keychain or keyring login (agy 1.5.29's variable; T3
		// Code sets its own AGY_ACP_FORCE_FILE_STORAGE, which agy does not read, for agy acp)
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "1",
	} {
		add[k] = v
	}
	return gatewayEnv(env, add), outArgs, o, ""
}

// privateNoProxy is loopback, the private and CGNAT ranges and .local: addresses the gateway's
// CONNECT port refuses, so the tools an agy session starts (curl, git, ssh helpers, this CLI) reach
// other tailnet and LAN hosts directly rather than through a proxy that would answer 403.
var privateNoProxy = []string{"localhost", "127.0.0.1", "::1",
	v4Prefix(10, 0, 8), v4Prefix(172, 16, 12), v4Prefix(192, 168, 16), // RFC 1918
	v4Prefix(100, 64, 10), // CGNAT (RFC 6598): the tailnet's addresses
	"fc00::/7", "fe80::/10", ".local"}

// v4Prefix is the IPv4 range a.b.0.0/bits, written out (built, so no private address sits in the
// source).
func v4Prefix(a, b byte, bits int) string {
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{a, b, 0, 0}), bits).String()
}

// agyNoProxy is agy's NO_PROXY: the gateway's host, its domain (the host less its first label,
// when at least two labels remain, such as the tailnet's), and privateNoProxy. Only the Google
// hosts agy needs intercepted, and the rest of the internet, go through the CONNECT port.
func agyNoProxy(gwHost string) string {
	parts := []string{gwHost}
	if net.ParseIP(gwHost) == nil {
		if _, domain, ok := strings.Cut(gwHost, "."); ok && strings.Count(domain, ".") >= 1 {
			parts = append(parts, "."+domain)
		}
	}
	return strings.Join(append(parts, privateNoProxy...), ",")
}

// systemRoots are where a host's trust bundle may be, first found wins.
var systemRoots = []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/ssl/certs/ca-bundle.crt",
	"/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem"}

// BuildOverlay makes o for one agy start: every entry of the source linked in but the app data
// directory's token file (and, for a home, .gemini and the app data directory, made as
// directories down to it), the placeholder written there with tok, and the trust bundle. Entries
// already there are kept, so what agy wrote in the overlay stays, but for the stateDirs of a Gemini
// directory's overlay, which are kept in the source (shareState). What that left alone is in
// o.Notes, and is no error.
func BuildOverlay(o *Overlay, tok string, now time.Time) error {
	gem, gemSrc := o.Path, o.Source
	if o.Home {
		if err := linkExcept(o.Path, o.Source, ".gemini"); err != nil {
			return err
		}
		gem, gemSrc = filepath.Join(o.Path, ".gemini"), filepath.Join(o.Source, ".gemini")
	}
	if err := linkExcept(gem, gemSrc, o.AppData); err != nil {
		return err
	}
	app, appSrc := filepath.Join(gem, o.AppData), filepath.Join(gemSrc, o.AppData)
	if !o.Home {
		o.shareState(app, appSrc)
	}
	if err := linkExcept(app, appSrc, agyTokenFile); err != nil {
		return err
	}
	ph, err := placeholder(filepath.Join(appSrc, agyTokenFile), tok, now)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(app, agyTokenFile), ph, 0o600); err != nil {
		return err
	}
	return writeRoots(o)
}

// linkExcept makes dir (0700) and links into it every entry of src but except (and its .lock),
// skipping names dir already has. A missing src links nothing.
func linkExcept(dir, src, except string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	es, err := os.ReadDir(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range es {
		n := e.Name()
		if n == except || n == except+".lock" {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, n)); err == nil {
			continue
		}
		if err := os.Symlink(filepath.Join(src, n), filepath.Join(dir, n)); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

// placeholder is agy's credential file holding tok as its access token, with no refresh token and
// an expiry placeholderLife ahead. It keeps the real file's auth_method and id_token_email (what
// agy shows as the account), never its tokens; with no real file, auth_method is consumer.
func placeholder(real, tok string, now time.Time) ([]byte, error) {
	meta := struct {
		AuthMethod string `json:"auth_method"`
		Email      string `json:"id_token_email"`
	}{AuthMethod: "consumer"}
	if b, err := os.ReadFile(real); err == nil {
		_ = json.Unmarshal(b, &meta)
		if meta.AuthMethod == "" {
			meta.AuthMethod = "consumer"
		}
	}
	return json.Marshal(map[string]any{
		"token": map[string]any{
			"access_token":  tok,
			"token_type":    "Bearer",
			"refresh_token": "",
			"expiry":        now.Add(placeholderLife).UTC().Format(time.RFC3339),
			"expires_in":    int64(placeholderLife / time.Second),
		},
		"auth_method":    meta.AuthMethod,
		"id_token_email": meta.Email,
	})
}

// writeRoots writes o.Roots: the base bundle (o.BaseRoots, else the system's) and the gateway CA.
func writeRoots(o *Overlay) error {
	ca, err := os.ReadFile(o.CA)
	if err != nil {
		return fmt.Errorf("gateway CA: %w", err)
	}
	var buf bytes.Buffer
	bases := systemRoots
	if o.BaseRoots != "" {
		bases = []string{o.BaseRoots}
	}
	for _, b := range bases {
		if data, err := os.ReadFile(b); err == nil {
			buf.Write(data)
			if !bytes.HasSuffix(data, []byte("\n")) {
				buf.WriteByte('\n')
			}
			break
		}
	}
	buf.Write(ca)
	return writeFileAtomic(o.Roots, buf.Bytes(), 0o644)
}

// CheckCA says whether data is one or more PEM CA certificates and nothing else: never a private
// key, which the gateway's own CA file holds beside its certificate. It returns the first
// certificate's subject.
func CheckCA(data []byte) (string, error) {
	return checkCA(data)
}

// checkCA says whether data is one or more PEM CA certificates and nothing else: never a private
// key, which the gateway's own CA file holds beside its certificate. It returns the first
// certificate's subject.
func checkCA(data []byte) (string, error) {
	var subject string
	rest := bytes.TrimSpace(data)
	for len(rest) > 0 {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			return "", errors.New("not a PEM certificate")
		}
		if b.Type != "CERTIFICATE" {
			return "", fmt.Errorf("holds a %s block: give the gateway CA's certificate only, never its key", b.Type)
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return "", fmt.Errorf("certificate: %w", err)
		}
		if !c.IsCA {
			return "", errors.New("the certificate is not a CA")
		}
		if subject == "" {
			subject = c.Subject.CommonName
		}
		rest = bytes.TrimSpace(rest)
	}
	if subject == "" {
		return "", errors.New("no certificate")
	}
	return subject, nil
}

// InstallCA copies the gateway CA certificate in src to dst (0644), after checkCA. It returns the
// certificate's subject.
func InstallCA(src, dst string) (string, error) {
	data, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	subject, err := checkCA(data)
	if err != nil {
		return "", fmt.Errorf("%s: %w", src, err)
	}
	return subject, writeFileAtomic(dst, data, 0o644)
}
