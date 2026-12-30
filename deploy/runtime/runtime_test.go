// Package runtimedeploy holds tests for the intelligence-runtime image's scripts and Dockerfile
// (Dockerfile.runner at the repository root). They run the scripts against temporary homes,
// never Docker; deploy/runtime/build covers the image itself.
package runtimedeploy

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const envScript = "rootfs/usr/local/bin/intelligence-runtime-env"

// token is shaped like a gateway token (igt_ and 43 URL-safe base64 characters).
var token = "igt_" + strings.Repeat("Ab0_-", 8) + "xyz"

// runEnv runs the entrypoint with a fresh HOME and env, printing the environment it execs with.
func runEnv(t *testing.T, env ...string) (home, out, errOut string, code int) {
	t.Helper()
	home = t.TempDir()
	cmd := exec.Command("sh", envScript, "env")
	cmd.Env = append([]string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}, env...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return home, o.String(), e.String(), code
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const (
	claudeCreds = ".claude/.credentials.json"
	codexConfig = ".codex/config.toml"
	agyToken    = ".gemini/antigravity-cli/antigravity-oauth-token"
)

// TestRuntimeEnvPointsTheCLIsAtTheGateway: with a gateway and a run token, Claude Code gets the
// gateway's /anthropic and an OAuth-shaped login holding the token (so it keeps its plan), agy
// CLOUD_CODE_URL and a login holding the token, Codex a custom provider reading the token from
// the environment, and everything the CONNECT proxy. Both logins expire with the token.
func TestRuntimeEnvPointsTheCLIsAtTheGateway(t *testing.T) {
	t.Parallel()
	home, out, errOut, code := runEnv(t, "INTELLIGENCE_GATEWAY_URL=https://gw.example:8443/", "INTELLIGENCE_RUN_TOKEN="+token,
		"INTELLIGENCE_GATEWAY_PROXY=gw.example:3128", "INTELLIGENCE_RUN_TOKEN_EXPIRES_AT=1796432523")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{
		"ANTHROPIC_BASE_URL=https://gw.example:8443/anthropic\n",
		"CLOUD_CODE_URL=https://gw.example:8443/google\n",
		"INTELLIGENCE_RUN_TOKEN=" + token + "\n",
		"HTTPS_PROXY=http://run:" + token + "@gw.example:3128\n",
		"https_proxy=http://run:" + token + "@gw.example:3128\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("environment lacks %q:\n%s", want, out)
		}
	}
	cfg := read(t, filepath.Join(home, codexConfig))
	for _, want := range []string{`model_provider = "intelligence"`, `base_url = "https://gw.example:8443/openai/backend-api/codex"`,
		`wire_api = "responses"`, `env_key = "INTELLIGENCE_RUN_TOKEN"`, `check_for_update_on_startup = false`} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config.toml lacks %q:\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, token) {
		t.Error("config.toml holds the token; Codex reads it from the environment")
	}
	if strings.Contains(out, "ANTHROPIC_AUTH_TOKEN") || strings.Contains(out, "ANTHROPIC_API_KEY") {
		t.Errorf("Claude Code got an API-key credential, which drops its plan:\n%s", out)
	}
	agy := read(t, filepath.Join(home, agyToken))
	if !strings.Contains(agy, `"access_token":"`+token+`"`) || !strings.Contains(agy, `"expiry":"2026-12-05T01:02:03Z"`) {
		t.Errorf("agy login = %s", agy)
	}
	var claude struct {
		OAuth struct {
			AccessToken      string `json:"accessToken"`
			ExpiresAt        int64  `json:"expiresAt"`
			SubscriptionType string `json:"subscriptionType"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal([]byte(read(t, filepath.Join(home, claudeCreds))), &claude); err != nil {
		t.Fatal(err)
	}
	if claude.OAuth.AccessToken != token || claude.OAuth.ExpiresAt != 1796432523000 || claude.OAuth.SubscriptionType == "" {
		t.Errorf("claude login = %+v", claude.OAuth)
	}
	for _, f := range []string{claudeCreds, codexConfig, agyToken} {
		st, err := os.Stat(filepath.Join(home, f))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v, want 0600", f, st.Mode().Perm())
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".codex/auth.json")); err == nil {
		t.Error("wrote a Codex auth.json")
	}
}

// TestRuntimeEnvWithoutAGatewayChangesNothing: no gateway variables, no files, no provider env.
func TestRuntimeEnvWithoutAGatewayChangesNothing(t *testing.T) {
	t.Parallel()
	home, out, errOut, code := runEnv(t)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if strings.Contains(out, "ANTHROPIC_") || strings.Contains(out, "PROXY=") {
		t.Errorf("provider environment set without a gateway:\n%s", out)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("wrote %v without a gateway", entries)
	}
}

// TestRuntimeEnvRefusesBadValues: a value that is not what it should be is refused before anything
// is written, so nothing can break out of the TOML or JSON it goes into.
func TestRuntimeEnvRefusesBadValues(t *testing.T) {
	t.Parallel()
	gw := "INTELLIGENCE_GATEWAY_URL=https://gw.example:8443"
	tok := "INTELLIGENCE_RUN_TOKEN=" + token
	for name, env := range map[string][]string{
		"no token":                 {gw},
		"no gateway":               {tok},
		"not a gateway token":      {gw, "INTELLIGENCE_RUN_TOKEN=irt_" + strings.Repeat("a", 43)},
		"a quote in the token":     {gw, `INTELLIGENCE_RUN_TOKEN=igt_a"b`},
		"a quote in the gateway":   {`INTELLIGENCE_GATEWAY_URL=https://gw"x`, tok},
		"not http":                 {"INTELLIGENCE_GATEWAY_URL=file:///etc", tok},
		"a space in the proxy":     {gw, tok, "INTELLIGENCE_GATEWAY_PROXY=gw 3128"},
		"an expiry not in seconds": {gw, tok, "INTELLIGENCE_RUN_TOKEN_EXPIRES_AT=2026-12-05T01:02:03Z"},
		"a newline in the token":   {gw, "INTELLIGENCE_RUN_TOKEN=igt_a\nb"},
		"an expiry not JSON takes": {gw, tok, "INTELLIGENCE_RUN_TOKEN_EXPIRES_AT=01796432523"},
		"userinfo in the gateway":  {"INTELLIGENCE_GATEWAY_URL=https://u:p@gw", tok},
	} {
		home, _, errOut, code := runEnv(t, env...)
		if code != 2 || !strings.Contains(errOut, "intelligence-runtime-env:") {
			t.Errorf("%s: exit %d, %q; want 2 with a reason", name, code, errOut)
		}
		if entries, _ := os.ReadDir(home); len(entries) != 0 {
			t.Errorf("%s: wrote %v", name, entries)
		}
	}
}

// TestRuntimePlaceholdersPassTheSecretScan: the logins the image is built with are placeholders
// the devbox secret scan accepts in SCAN_ALLOW_PLACEHOLDERS mode, as deploy/runtime/build runs it.
func TestRuntimePlaceholdersPassTheSecretScan(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	home, _, errOut, code := runEnv(t, "INTELLIGENCE_RUNTIME_PLACEHOLDERS=1")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name, body string) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	add("etc/machine-id", "")
	for _, f := range []string{claudeCreds, codexConfig, agyToken} {
		body := read(t, filepath.Join(home, f))
		if !strings.Contains(body, "intelligence-runtime-placeholder") && f != codexConfig {
			t.Errorf("%s is not a placeholder: %s", f, body)
		}
		// the CLIs read these logins at start, so the placeholders must parse
		if f != codexConfig && !json.Valid([]byte(body)) {
			t.Errorf("%s is not valid JSON: %s", f, body)
		}
		add("home/runner/"+f, body)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "rootfs.tar")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("python3", "../devbox/image/scan-secrets", p)
	cmd.Env = append(os.Environ(), "SCAN_ALLOW_PLACEHOLDERS=1", "DEVBOX_USER=runner")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("scan-secrets flags the placeholders: %v\n%s", err, out)
	}
}

// TestDockerfileRunner: the image builds from the devbox pins (no version typed in the
// Dockerfile), trusts the gateway CA through the system bundle, turns updaters and nonessential
// traffic off, runs as uid 1000, and bakes no intelligence binary and no login but placeholders.
// It has the Postgres server, with no cluster and no service, so make test's
// scripts/with-test-postgres can run a private one inside a run container, which has no Docker.
// It has the tools repositories' own tests and checks call: Go, a JDK (java and javac), pdftoppm,
// tesseract, heif-convert, rsync, zsh, shellcheck and a full browser (Chrome, also as chromium),
// checked against its pin and with its own update source off.
func TestDockerfileRunner(t *testing.T) {
	t.Parallel()
	df := read(t, filepath.Join("..", "..", "Dockerfile.runner"))
	for _, want := range []string{
		"COPY versions.env /usr/share/intelligence-runtime/versions.env",
		". /usr/share/intelligence-runtime/versions.env",
		`sha256sum -c`,
		"update-ca-certificates",
		"DISABLE_AUTOUPDATER=1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_TELEMETRY=1",
		"NO_PROXY=localhost,127.0.0.1",
		"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
		"NODE_EXTRA_CA_CERTS=/etc/ssl/certs/ca-certificates.crt",
		"INTELLIGENCE_RUNTIME_PLACEHOLDERS=1",
		"USER 1000:1000\nRUN --network=none --mount=type=tmpfs,target=/tmp",
		"test -d \"$(node -p 'require(\"node:module\").getCompileCacheDir()')\"",
		"NODE_COMPILE_CACHE=/opt/paseo-cache",
		"paseo daemon start --home",
		"paseo daemon stop --home",
		"chmod -R a=rX /opt/paseo-cache",
		"USER 1000:1000",
		`ENTRYPOINT ["/usr/local/bin/intelligence-runtime-env"]`,
		" postgresql-18 ",
		" poppler-utils ", // pdftoppm
		" tesseract-ocr ",
		" libheif-examples ",        // heif-convert
		" libheif-plugin-libde265 ", // its HEVC decoder
		" openjdk-21-jdk-headless ", // java and javac
		" rsync ",
		" zsh ",
		" shellcheck ",
		"https://go.dev/dl/go${GO_VERSION}",
		"COPY tools/go.mod tools/go.sum /tmp/tools/",
		"go build -mod=readonly -trimpath -ldflags='-s -w' -o /usr/local/bin/golangci-lint github.com/golangci/golangci-lint/v2/cmd/golangci-lint",
		"go build -mod=readonly -trimpath -ldflags='-s -w' -o /usr/local/bin/nilaway go.uber.org/nilaway/cmd/nilaway",
		"GOTOOLCHAIN=local",
		"google-chrome-stable_${CHROME_VERSION}_amd64.deb",
		`echo "$CHROME_SHA256  /tmp/chrome.deb" | sha256sum -c -`,
		`repo_add_once="false"`,
		"ln -s google-chrome-stable /usr/bin/chromium",
		"create_main_cluster = false",
		// ssl-cert (postgresql-common's) makes a private key at install; the test server needs none
		"rm -f /etc/ssl/private/ssl-cert-snakeoil.key /etc/ssl/certs/ssl-cert-snakeoil.pem",
	} {
		if !strings.Contains(df, want) {
			t.Errorf("Dockerfile.runner lacks %q", want)
		}
	}
	// versions come from versions.env, never typed into the Dockerfile
	if m := regexp.MustCompile(`@\d+\.\d+\.\d+|\bv\d+\.\d+\.\d+`).FindString(df); m != "" {
		t.Errorf("Dockerfile.runner pins %q itself; pins belong in deploy/devbox/versions.env", m)
	}
	for _, banned := range []string{"auth.json", ".credentials.json", "/usr/local/bin/intelligence\n", "PRIVATE KEY"} {
		if strings.Contains(df, banned) {
			t.Errorf("Dockerfile.runner mentions %q", banned)
		}
	}
	// the build sources the same pins it records
	build := read(t, "build")
	if !strings.Contains(build, "deploy/devbox/versions.env") || !strings.Contains(build, "SCAN_ALLOW_PLACEHOLDERS=1") {
		t.Error("deploy/runtime/build does not build from the devbox pins or scan with placeholders allowed")
	}
	if !strings.Contains(build, `"$repo/tools/go.mod"`) || !strings.Contains(build, `"$repo/tools/go.sum"`) {
		t.Error("deploy/runtime/build does not copy tools/go.mod and tools/go.sum into the build context")
	}
	if !strings.Contains(build, "golangci-lint --version") || !strings.Contains(build, "nilaway -V=full") {
		t.Error("deploy/runtime/build does not verify the baked golangci-lint and nilaway binaries")
	}
	if !strings.Contains(build, "chromium --version") || !strings.Contains(build, `"${CHROME_VERSION%-*}"`) {
		t.Error("deploy/runtime/build does not check that the built image's chromium is the pinned one")
	}
	if !strings.Contains(build, `<"$repo/deploy/devbox/image/check-ocr-heic"`) {
		t.Error("deploy/runtime/build does not run check-ocr-heic in the built image")
	}
	readme := read(t, "README.md")
	for _, want := range []string{"`chromium`", "`golangci-lint`", "`nilaway`"} {
		if !strings.Contains(readme, want) {
			t.Errorf("README.md does not name %s", want)
		}
	}
}

func TestRuntimeScriptsPassShellcheck(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("shellcheck"); err != nil {
		t.Skip("no shellcheck")
	}
	cmd := exec.Command("shellcheck", "-x", "deploy/runtime/build", "deploy/runtime/rebuild", "deploy/runtime/registry-login", "deploy/runtime/"+envScript)
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("shellcheck: %v\n%s", err, out)
	}
}
