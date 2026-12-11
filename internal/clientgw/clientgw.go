// Package clientgw points a host's interactive clients (Claude Code, Codex, and T3 Code's Claude
// and Codex instances) at the Agent API gateway with a client gateway token (README, Run
// credentials: a long-lived, named, host-scoped igt_ minted on the account page), so they use the
// account's broker logins instead of the host's own.
//
// It never touches a client's own login (~/.claude, ~/.codex): `intelligence client exec` only
// changes the env and arguments of the process it starts. When the switch is off, no token is
// installed, the token does not allow the provider or the gateway does not answer, the client
// starts on the host's own login as before and the wrapper says why on stderr, so turning it off
// (`intelligence client off`) is the whole rollback and strands no session.
package clientgw

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/sandbox"
)

// TokenEnv holds the client token for Codex's gateway model provider (its env_key).
const TokenEnv = "INTELLIGENCE_CLIENT_GATEWAY_TOKEN"

// EnvSwitch set to off makes exec start the client on the host's own login whatever the config
// says: a per-shell or per-process rollback.
const EnvSwitch = "INTELLIGENCE_CLIENT_GATEWAY"

// Providers are the CLIs exec routes, by binary name.
var Providers = []string{"claude", "codex"}

// Config is the host's client gateway setup (ConfigPath). It holds no secret.
type Config struct {
	// GatewayURL is the gateway's HTTP port, https://<gateway>:<port>.
	GatewayURL string `json:"gateway_url"`
	// Providers are the CLIs to route; the token must allow each.
	Providers []string `json:"providers"`
	// Off sends every client back to the host's own login.
	Off bool `json:"off"`
	// UpdatedAt is when install, on or off last wrote it.
	UpdatedAt time.Time `json:"updated_at"`
}

// ConfigPath is where the config lives for home's user.
func ConfigPath(home string) string {
	return filepath.Join(home, ".config", "intelligence", "client-gateway.json")
}

// TokenPath is where the client token lives for home's user (0600); the one a rotation replaced is
// beside it with a .prev suffix.
func TokenPath(home string) string {
	return filepath.Join(home, ".config", "intelligence", "client-gateway.token")
}

// ReadConfig reads the config at path; a missing one is the zero Config (not set up).
func ReadConfig(path string) (Config, error) {
	var c Config
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// WriteConfig replaces the config at path at once (0600).
func WriteConfig(path string, c Config) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'))
}

// ParseGatewayURL checks raw is the gateway's https origin, with no credentials, path or query.
// Surrounding space and one pair of quotes (as an env file may hold it) are ignored.
func ParseGatewayURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') && raw[len(raw)-1] == raw[0] {
		raw = strings.TrimSpace(raw[1 : len(raw)-1])
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("gateway %q: want https://<gateway>:<port>, with no credentials or path", raw)
	}
	u.Path = ""
	return u.String(), nil
}

// checkToken says whether s is a well-formed igt_ token: the prefix and 32 bytes of unpadded
// URL-safe base64. Its error never holds the token.
func checkToken(s string) error {
	body, ok := strings.CutPrefix(s, "igt_")
	if !ok {
		return errors.New("not a gateway token (want one starting igt_, from the account page's Client gateway tokens)")
	}
	if b, err := base64.RawURLEncoding.Strict().DecodeString(body); err != nil || len(b) != 32 {
		return errors.New("malformed gateway token (want igt_ and 43 URL-safe base64 characters)")
	}
	return nil
}

// ReadToken reads the client token at path. The file must be readable by its owner only, and hold
// one well-formed token (surrounding whitespace allowed).
func ReadToken(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s is readable by others (mode %o): chmod 600 it", path, st.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(data))
	if err := checkToken(tok); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return tok, nil
}

// Fingerprint names a token without revealing it: the first 12 hex digits of its SHA-256.
func Fingerprint(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])[:12]
}

// InstallToken copies the token in src to dst (0600), keeping the token it replaces at dst.prev.
func InstallToken(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	tok := strings.TrimSpace(string(data))
	if err := checkToken(tok); err != nil {
		return fmt.Errorf("%s: %w", src, err)
	}
	if old, err := os.ReadFile(dst); err == nil && strings.TrimSpace(string(old)) != tok {
		if err := writeFileAtomic(dst+".prev", old); err != nil {
			return err
		}
	}
	return writeFileAtomic(dst, []byte(tok+"\n"))
}

// writeFileAtomic replaces path with data (0600), making its directory 0700 if missing.
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".client-gateway-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if err := errors.Join(werr, cerr, os.Chmod(tmp, 0o600)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func envValue(env []string, key string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// Route is env and args for the client CLI args[0] pointed at the gateway with tok. Claude Code
// gets ANTHROPIC_BASE_URL (the gateway's /anthropic route) and ANTHROPIC_AUTH_TOKEN; Codex gets
// the gateway's /openai route as a custom model provider whose env_key (TokenEnv) holds the token.
// Every other credential variable (sandbox.OverrideEnv) is dropped so none overrides the token.
//
// ANTHROPIC_BASE_URL already set to the gateway's own /anthropic route (T3 Code's instance
// environment sets it so T3 Code knows the instance's endpoint) is routed like an unset one. Set
// to anything else (a Paseo run agent's relay, another endpoint), claude is started unchanged.
//
// Otherwise the client starts on the host's own login, with a note saying why (no note for a CLI
// Route does not know): the switch off (cfg.Off or EnvSwitch=off), no setup or token, a provider
// the setup does not allow, an agent bound to a leased broker login, or a gateway probe that does
// not pass. Only the gateway's own ANTHROPIC_BASE_URL is then removed, since Claude Code would
// send the host's own login there and be refused, with an igt_ ANTHROPIC_AUTH_TOKEN beside it.
func Route(env, args []string, cfg Config, tok string, probe func(gatewayURL string) error) (outEnv, outArgs []string, note string) {
	if len(args) == 0 {
		return env, args, ""
	}
	name := filepath.Base(args[0])
	if !slices.Contains(Providers, name) {
		return env, args, ""
	}
	preset := envValue(env, "ANTHROPIC_BASE_URL")
	gatewayBase := name == "claude" && preset != "" && cfg.GatewayURL != "" && sameURL(preset, cfg.GatewayURL+"/anthropic")
	local := func(why string) ([]string, []string, string) {
		why += ": starting " + name + " on this host's own login"
		if !gatewayBase {
			return env, args, why
		}
		out := without(env, "ANTHROPIC_BASE_URL")
		if strings.HasPrefix(envValue(out, "ANTHROPIC_AUTH_TOKEN"), "igt_") {
			// a gateway token meant for the gateway never goes to Anthropic
			out = without(out, "ANTHROPIC_AUTH_TOKEN")
		}
		return out, args, why + " (the gateway's ANTHROPIC_BASE_URL removed)"
	}
	switch {
	case cfg.Off || strings.EqualFold(envValue(env, EnvSwitch), "off"):
		return local("the client gateway is off (`intelligence client on` turns it back on)")
	case cfg.GatewayURL == "":
		return local("the client gateway is not set up (`intelligence client install`)")
	case tok == "":
		return local("no client gateway token is installed")
	case !slices.Contains(cfg.Providers, name):
		return local("the client gateway setup does not allow " + name)
	case envValue(env, "INTELLIGENCE_CREDENTIALS_DIR") != "":
		return local("this agent is bound to a leased broker login")
	case name == "claude" && preset != "" && !gatewayBase:
		return env, args, "ANTHROPIC_BASE_URL is already set (a gateway relay or another endpoint): starting claude unchanged"
	}
	if err := probe(cfg.GatewayURL); err != nil {
		return local(fmt.Sprintf("the gateway does not answer (%v)", err))
	}
	add := map[string]string{}
	outArgs = args
	switch name {
	case "claude":
		add["ANTHROPIC_BASE_URL"] = cfg.GatewayURL + "/anthropic"
		add["ANTHROPIC_AUTH_TOKEN"] = tok
	case "codex":
		base := cfg.GatewayURL + "/openai/backend-api/codex"
		outArgs = append([]string{args[0],
			"-c", `model_providers.intelligence={name="Intelligence gateway",base_url="` + base + `",wire_api="responses",env_key="` + TokenEnv + `"}`,
			"-c", `model_provider="intelligence"`}, args[1:]...)
		add[TokenEnv] = tok
		// steers only Codex's built-in provider; dropped so nothing suggests another endpoint
		add["OPENAI_BASE_URL"] = ""
	}
	outEnv = make([]string, 0, len(env)+len(add))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := add[k]; ok || slices.Contains(sandbox.OverrideEnv, k) {
			continue
		}
		outEnv = append(outEnv, kv)
	}
	for _, k := range slices.Sorted(maps.Keys(add)) {
		if add[k] != "" {
			outEnv = append(outEnv, k+"="+add[k])
		}
	}
	return outEnv, outArgs, ""
}

// without is env less key.
func without(env []string, key string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != key {
			out = append(out, kv)
		}
	}
	return out
}

// sameURL says whether a and b name the same URL, ignoring surrounding space, a trailing slash
// and the case of the scheme and host.
func sameURL(a, b string) bool {
	norm := func(s string) string {
		u, err := url.Parse(strings.TrimSpace(s))
		if err != nil {
			return strings.TrimSpace(s)
		}
		u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
		u.Path = strings.TrimSuffix(u.Path, "/")
		return u.String()
	}
	return norm(a) == norm(b)
}

// ProbeTimeout bounds the gateway check before each client start.
const ProbeTimeout = 3 * time.Second

// Probe asks the gateway's /healthz (no credential) and wants a 200 within ProbeTimeout.
var Probe = probeWith(&http.Client{Timeout: ProbeTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})

func probeWith(c *http.Client) func(string) error {
	return func(gatewayURL string) error {
		resp, err := c.Get(gatewayURL + "/healthz")
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("/healthz answered %d", resp.StatusCode)
		}
		return nil
	}
}

// ShimSuffix names a shim: <cli>-via-intelligence.
const ShimSuffix = "-via-intelligence"

// WriteShims writes, in dir, one executable per CLI (name -> absolute path of the real binary)
// that runs it through `intelligence client exec` by absolute paths, for a client that takes a
// binary path and no extra arguments (T3 Code's provider instances). It returns their paths,
// sorted.
func WriteShims(dir, intelligence string, clis map[string]string) ([]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	var paths []string
	for _, name := range slices.Sorted(maps.Keys(clis)) {
		p := filepath.Join(dir, name+ShimSuffix)
		body := "#!/bin/sh\n" +
			"# Written by `intelligence client shim`: runs " + name + " through Intelligence's gateway with this\n" +
			"# host's client gateway token. `intelligence client off` sends it back to this host's own login.\n" +
			"exec " + shellQuote(intelligence) + " client exec -- " + shellQuote(clis[name]) + " \"$@\"\n"
		f, err := os.CreateTemp(dir, ".shim-*")
		if err != nil {
			return nil, err
		}
		tmp := f.Name()
		_, werr := f.WriteString(body)
		cerr := f.Close()
		if err := errors.Join(werr, cerr, os.Chmod(tmp, 0o755), os.Rename(tmp, p)); err != nil {
			_ = os.Remove(tmp)
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
