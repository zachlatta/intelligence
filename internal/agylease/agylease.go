// Package agylease keeps an Antigravity agent signed in for as long as its host leases the login.
//
// A leased login (internal/subbroker) is a 1-hour access token with no refresh token, which the
// host rewrites in a RAM directory as the broker renews it. Claude and Codex read their file again;
// agy reads it once, at its start, and an `agy acp` lives as long as its agent. From 5 minutes
// before its token ends every turn then fails ("oauth2: token expired and refresh token is not
// set"), whoever sent it: the server, or a parent agent's `paseo send`, which only the Paseo daemon
// sees.
//
// agy does renew a token in place when it has a refresh token. So the provider wrapper
// (`intelligence sandbox exec`) stays agy's parent and gives it a placeholder one, and answers the
// refresh itself with the access token leased now. Nothing else of agy's traffic is read: a relay on
// loopback tunnels it, through the agents' own proxy if they have one.
package agylease

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

// oauthHost is where agy renews its token, the one host the relay answers for.
const oauthHost = "oauth2.googleapis.com"

// Run runs a provider CLI (args, args[0] the binary) on its host's leased Antigravity login, kept
// signed in, and returns its exit code. ran is false for any other start, which goes on as before;
// note then says why an agent that has a lease could not be kept.
func Run(env, args []string) (code int, note string, ran bool) { return run(env, args, true) }

func run(env, args []string, requireRAM bool) (code int, note string, ran bool) {
	if len(args) < 2 || args[1] != "acp" || !slices.Contains([]string{"agy", "antigravity"}, filepath.Base(args[0])) {
		return 0, "", false
	}
	// pointed at the gateway, or at a directory of its own: not on the host's lease
	if value(env, "CLOUD_CODE_URL") != "" || slices.ContainsFunc(args, func(a string) bool {
		a = strings.ReplaceAll(a, "_", "-")
		return strings.HasPrefix(a, "--gemini-dir") || strings.HasPrefix(a, "--app-data-dir") || strings.HasPrefix(a, "--cloud-code-endpoint")
	}) {
		return 0, "", false
	}
	dir, login, ok := leaseOf(env)
	if !ok {
		return 0, "", false
	}
	dir.RequireRAM = requireRAM
	fail := func(err error) (int, string, bool) {
		return 0, fmt.Sprintf("agy will stop when its leased token ends: %v", err), false
	}
	upstream, err := upstreamProxy(env)
	if err != nil {
		return fail(err)
	}
	home, err := realHome(env)
	if err != nil {
		return fail(err)
	}
	gemini, err := dir.AgyDir(login, filepath.Join(home, ".gemini"))
	if err != nil {
		return fail(err)
	}
	relay, err := startRelay(func() (string, time.Time, error) { return leasedToken(dir, login) }, upstream)
	if err != nil {
		return fail(err)
	}
	defer relay.Close()
	roots, err := writeRoots(value(env, "SSL_CERT_FILE"), relay.CAPEM())
	if err != nil {
		return fail(err)
	}
	defer os.Remove(roots)
	env = with(env, map[string]string{"HTTPS_PROXY": relay.URL(), "https_proxy": relay.URL(), "SSL_CERT_FILE": roots,
		// the file in that directory, never a keyring's login
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "1"})
	args = append(slices.Clone(args), "--gemini-dir", gemini)
	code, err = supervise(env, args)
	if err != nil {
		return fail(err)
	}
	return code, "", true
}

func value(env []string, key string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

func with(env []string, set map[string]string) []string {
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		_, ok := set[k]
		return ok
	})
	for k, v := range set {
		out = append(out, k+"="+v)
	}
	return out
}

// leaseOf is the leased login agy would read with env: the one its agent is bound to, else the one
// its home's token file is a link to (a devbox's image).
func leaseOf(env []string) (devboxsecrets.Dir, string, bool) {
	file := ""
	if d := value(env, "INTELLIGENCE_CREDENTIALS_DIR"); d != "" {
		file = filepath.Join(d, devboxsecrets.CredentialFile("antigravity"))
	} else if home := value(env, "HOME"); home != "" {
		file = filepath.Join(home, ".gemini", "antigravity-cli", devboxsecrets.CredentialFile("antigravity"))
	}
	file, err := filepath.EvalSymlinks(file)
	if err != nil {
		return devboxsecrets.Dir{}, "", false
	}
	for root := filepath.Dir(file); root != filepath.Dir(root); root = filepath.Dir(root) {
		dir := devboxsecrets.Dir{Path: root}
		st, ok, err := dir.State()
		if err != nil || !ok {
			continue
		}
		rel, _ := filepath.Rel(root, file)
		for _, l := range st.Leases {
			if l.Provider == "antigravity" && (l.File == rel || l.LoginDir != "" && strings.HasPrefix(rel, l.LoginDir+string(filepath.Separator))) {
				return dir, l.Login, true
			}
		}
		return devboxsecrets.Dir{}, "", false
	}
	return devboxsecrets.Dir{}, "", false
}

// realHome is the user's own home, where agy's state is kept: a bound agent's HOME is a directory of
// links in RAM.
func realHome(env []string) (string, error) {
	home := value(env, "HOME")
	if value(env, "INTELLIGENCE_CREDENTIALS_DIR") != "" {
		u, err := user.Current()
		if err != nil {
			return "", err
		}
		home = u.HomeDir
	}
	if !filepath.IsAbs(home) {
		return "", errors.New("HOME is not an absolute path")
	}
	return home, nil
}

// upstreamProxy is the proxy agy's requests go through now, nil for none.
func upstreamProxy(env []string) (*url.URL, error) {
	first := func(keys ...string) string {
		for _, k := range keys {
			if v := value(env, k); v != "" {
				return v
			}
		}
		return ""
	}
	raw, no := first("HTTPS_PROXY", "https_proxy"), first("NO_PROXY", "no_proxy")
	// the relay is reached as a proxy, so a bypass for the token host would go around it
	via, err := (&httpproxy.Config{HTTPSProxy: "http://192.0.2.1:1", NoProxy: no}).ProxyFunc()(&url.URL{Scheme: "https", Host: oauthHost})
	if err != nil || via == nil {
		return nil, errors.New("NO_PROXY sends its token refresh past any proxy")
	}
	if raw == "" {
		return nil, nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return nil, errors.New("its proxy is not an http:// one") // the URL may hold a password
	}
	return u, nil
}

// errNoLease: the host does not hold the login any more.
var errNoLease = errors.New("the login is no longer leased to this host")

// leasedToken is the access token the host holds for login now, and its end.
func leasedToken(dir devboxsecrets.Dir, login string) (string, time.Time, error) {
	d, err := dir.CredentialDir("antigravity", login)
	if err != nil {
		return "", time.Time{}, errNoLease
	}
	b, err := os.ReadFile(filepath.Join(d, devboxsecrets.CredentialFile("antigravity")))
	if err != nil {
		return "", time.Time{}, errNoLease
	}
	type token struct {
		Access string    `json:"access_token"`
		Expiry time.Time `json:"expiry"`
	}
	var f struct {
		token
		Token *token `json:"token"`
	}
	if json.Unmarshal(b, &f) != nil {
		return "", time.Time{}, errors.New("the leased credential file is unreadable")
	}
	t := f.token
	if f.Token != nil {
		t = *f.Token
	}
	if t.Access == "" {
		return "", time.Time{}, errors.New("the leased credential file holds no token")
	}
	return t.Access, t.Expiry, nil
}

var systemRoots = []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/ssl/certs/ca-bundle.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem"}

// writeRoots writes the trust bundle agy starts with: base (else the system's) and the relay's CA.
// It is public, and outside the RAM directory, so that tools agy started can still read it if the
// lease ends under them.
func writeRoots(base string, ca []byte) (path string, err error) {
	from := systemRoots
	if base != "" {
		from = []string{base}
	}
	var bundle []byte
	for _, p := range from {
		if b, err := os.ReadFile(p); err == nil {
			bundle = append(b, '\n')
			break
		}
	}
	if len(bundle) == 0 {
		return "", errors.New("found no system certificates to add the relay's to")
	}
	f, err := os.CreateTemp("", "intelligence-agy-roots-*.pem")
	if err != nil {
		return "", err
	}
	_, werr := f.Write(append(bundle, ca...))
	if err := errors.Join(werr, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
