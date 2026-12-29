package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func sha(c byte) string { return strings.Repeat(string(c), 64) }

// upstream fakes every source. Releases inside the one-day cooldown (cutoff 2024-03-09) exist
// for each, so the test shows they are skipped.
func upstream(t *testing.T, broken map[string]bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	js := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	guard := func(name string, h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if broken[name] {
				http.Error(w, "down", http.StatusBadGateway)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/npm/@getpaseo%2Fcli", guard("paseo", func(w http.ResponseWriter, r *http.Request) {
		js(w, map[string]any{"time": map[string]string{
			"created": "2023-01-01T00:00:00Z", "modified": "2024-03-09T19:15:55Z",
			"0.15.4": "2024-02-01T00:00:00Z", "0.17.5": "2024-03-01T00:00:00Z", "0.18.2": "2024-03-06T06:12:22Z",
			"0.19.0-beta.1": "2024-03-08T14:20:26Z", "0.19.0": "2024-03-09T08:24:58Z", "0.19.1": "2024-03-09T19:15:55Z",
		}})
	}))
	mux.HandleFunc("/npm/@openai%2Fcodex", guard("codex", func(w http.ResponseWriter, r *http.Request) {
		js(w, map[string]any{"time": map[string]string{"0.172.0": "2024-02-20T00:00:00Z", "0.173.0": "2024-03-07T00:00:00Z"}})
	}))
	mux.HandleFunc("/claude/stable", guard("claude", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("2.1.340\n")) }))
	mux.HandleFunc("/claude/2.1.340/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		js(w, map[string]any{"version": "2.1.340", "buildDate": "2024-03-07T21:00:00Z",
			"platforms": map[string]any{"linux-x64": map[string]any{"checksum": sha('c')}}})
	})
	mux.HandleFunc("/go/", guard("go", func(w http.ResponseWriter, r *http.Request) {
		js(w, []any{
			map[string]any{"version": "go1.28rc1", "stable": false, "files": []any{}},
			map[string]any{"version": "go1.27.5", "stable": true, "files": []any{
				map[string]any{"os": "darwin", "arch": "arm64", "kind": "archive", "sha256": sha('0')},
				map[string]any{"os": "linux", "arch": "amd64", "kind": "archive", "sha256": sha('9')},
			}},
		})
	}))
	mux.HandleFunc("/node/index.json", guard("node", func(w http.ResponseWriter, r *http.Request) {
		js(w, []any{
			map[string]any{"version": "v27.0.0", "date": "2024-02-01"},
			map[string]any{"version": "v26.15.0", "date": "2024-03-09"},
			map[string]any{"version": "v26.14.0", "date": "2024-03-06"},
			map[string]any{"version": "v26.13.1", "date": "2024-02-15"},
		})
	}))
	mux.HandleFunc("/node/v26.14.0/SHASUMS256.txt", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sha('1') + "  node-v26.14.0-darwin-arm64.tar.gz\n" + sha('2') + "  node-v26.14.0-linux-x64.tar.xz\n"))
	})
	mux.HandleFunc("/ghapi/repos/oven-sh/bun/releases/latest", guard("bun", func(w http.ResponseWriter, r *http.Request) {
		js(w, map[string]any{"tag_name": "bun-v1.4.6", "published_at": "2024-03-09T12:00:00Z"}) // inside the cooldown
	}))
	mux.HandleFunc("/ghapi/repos/astral-sh/uv/releases/latest", guard("uv", func(w http.ResponseWriter, r *http.Request) {
		js(w, map[string]any{"tag_name": "0.13.12", "published_at": "2024-03-07T22:25:48Z"})
	}))
	mux.HandleFunc("/gh/astral-sh/uv/releases/download/0.13.12/uv-x86_64-unknown-linux-gnu.tar.gz.sha256", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sha('3') + " *uv-x86_64-unknown-linux-gnu.tar.gz\n"))
	})
	mux.HandleFunc("/docker/dists/resolute/stable/binary-amd64/Packages", guard("docker", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("Package: docker-ce\nVersion: 5:29.10.1-1~ubuntu.26.04~resolute\n\n" +
			"Package: docker-ce\nVersion: 5:29.11.0-1~ubuntu.26.04~resolute\n\n" +
			"Package: docker-ce-cli\nVersion: 5:30.0.0-1~ubuntu.26.04~resolute\n\n" +
			"Package: docker-ce\nVersion: 5:29.9.0-1~ubuntu.26.04~resolute\n"))
	}))
	mux.HandleFunc("/tailscale/dists/resolute/main/binary-amd64/Packages", guard("tailscale", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("Package: tailscale\nVersion: 1.104.7\n\nPackage: tailscale\nVersion: 1.106.3\n"))
	}))
	mux.HandleFunc("/chrome/dists/stable/main/binary-amd64/Packages", guard("chrome", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("Package: google-chrome-beta\nVersion: 161.0.8219.4-1\nSHA256: " + sha('4') + "\n\n" +
			"Package: google-chrome-stable\nVersion: 160.0.8190.50-1\nSHA256: " + sha('5') + "\nSHA1: 0\n\n" +
			"Package: google-chrome-unstable\nVersion: 162.0.8222.0-1\nSHA256: " + sha('6') + "\n"))
	}))
	mux.HandleFunc("/auth/token", guard("base", func(w http.ResponseWriter, r *http.Request) { js(w, map[string]string{"token": "t"}) }))
	mux.HandleFunc("/registry/v2/library/ubuntu/manifests/26.04", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer t" || !strings.Contains(r.Header.Get("Accept"), "image.index") {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Docker-Content-Digest", "sha256:"+sha('d'))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func sources(srv *httptest.Server) Sources {
	u := srv.URL
	return Sources{NPM: u + "/npm", ClaudeDist: u + "/claude", GoDL: u + "/go", NodeDist: u + "/node",
		GitHubAPI: u + "/ghapi", GitHubDL: u + "/gh", DockerApt: u + "/docker", TailscaleApt: u + "/tailscale", ChromeApt: u + "/chrome",
		RegistryAuth: u + "/auth", Registry: u + "/registry", HTTP: srv.Client()}
}

func TestRefreshMovesEveryPinPastTheCooldown(t *testing.T) {
	t.Parallel()
	env, err := os.ReadFile("../versions.env")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2024, 3, 10, 2, 0, 0, 0, time.UTC)
	got, changes, warnings, err := Refresh(context.Background(), string(env), sources(upstream(t, nil)), "0.17.5", now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	m := parseEnv(got)
	want := map[string]string{
		"APT_SNAPSHOT":      "20240309T000000Z",
		"NPM_BEFORE":        "2024-03-09T00:00:00Z",
		"PASEO_VERSION":     "0.17.5", // the proven version: 0.18.2 is out long enough too, but no machine has proven it
		"CODEX_VERSION":     "0.173.0",
		"CLAUDE_VERSION":    "2.1.340",
		"CLAUDE_SHA256":     sha('c'),
		"GO_VERSION":        "1.27.5",
		"GO_SHA256":         sha('9'),
		"NODE_VERSION":      "26.14.0", // same major, released before the cutoff
		"NODE_SHA256":       sha('2'),
		"UV_VERSION":        "0.13.12",
		"UV_SHA256":         sha('3'),
		"DOCKER_CE_VERSION": "5:29.11.0-1~ubuntu.26.04~resolute",
		"TAILSCALE_VERSION": "1.106.3",
		"CHROME_VERSION":    "160.0.8190.50-1", // the stable channel, not beta or unstable
		"CHROME_SHA256":     sha('5'),
		"BASE_IMAGE":        "ubuntu:26.04@sha256:" + sha('d'),
		// kept: bun's latest is inside the cooldown; key hashes are never refreshed
		"BUN_VERSION":       parseEnv(string(env))["BUN_VERSION"],
		"DOCKER_KEY_SHA256": parseEnv(string(env))["DOCKER_KEY_SHA256"],
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %q, want %q", k, m[k], v)
		}
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "bun") || !strings.Contains(warnings[0], "cooldown") {
		t.Errorf("warnings = %q, want one for bun's cooldown", warnings)
	}
	if !strings.HasPrefix(got, "# Refreshed by deploy/devbox/refreshversions at 2024-03-10T02:00:00Z\n") {
		t.Errorf("no refresh header: %q", got[:80])
	}
	// every comment and key of the original stays, in order
	if strings.Join(envOrder(got), ",") != strings.Join(envOrder(string(env)), ",") {
		t.Errorf("keys reordered or lost")
	}
	if !strings.Contains(got, "# Pinned inputs of the devbox rootfs image.") {
		t.Error("comments lost")
	}
	found := false
	for _, c := range changes {
		if strings.HasPrefix(c, "PASEO_VERSION: ") && strings.HasSuffix(c, "-> 0.17.5") {
			found = true
		}
	}
	if !found && parseEnv(string(env))["PASEO_VERSION"] != "0.17.5" {
		t.Errorf("changes = %q, want the Paseo bump", changes)
	}
}

func TestRefreshKeepsPinsWhoseSourceIsDown(t *testing.T) {
	t.Parallel()
	env, err := os.ReadFile("../versions.env")
	if err != nil {
		t.Fatal(err)
	}
	cur := parseEnv(string(env))
	now := time.Date(2024, 3, 10, 2, 0, 0, 0, time.UTC)
	got, _, warnings, err := Refresh(context.Background(), string(env), sources(upstream(t, map[string]bool{"paseo": true, "chrome": true, "base": true})),
		"0.17.5", now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	m := parseEnv(got)
	if m["PASEO_VERSION"] != "0.17.5" { // comes from the machines, not from npm
		t.Errorf("PASEO_VERSION = %q with npm down, want the proven 0.17.5", m["PASEO_VERSION"])
	}
	if m["BASE_IMAGE"] != cur["BASE_IMAGE"] {
		t.Errorf("a down source changed its pin: base %q", m["BASE_IMAGE"])
	}
	if m["CHROME_VERSION"] == "" || m["CHROME_VERSION"] != cur["CHROME_VERSION"] || m["CHROME_SHA256"] != cur["CHROME_SHA256"] {
		t.Errorf("a down source changed Chrome's pin: %q", m["CHROME_VERSION"])
	}
	if m["CODEX_VERSION"] != "0.173.0" {
		t.Errorf("an up source was not refreshed: codex %q", m["CODEX_VERSION"])
	}
	joined := strings.Join(warnings, "\n")
	for _, w := range []string{"paseo", "chrome", "base image"} {
		if !strings.Contains(joined, w) {
			t.Errorf("warnings %q missing %q", joined, w)
		}
	}
}

// npm install --before cannot install a version published inside the cooldown, and one npm does not
// know cannot be installed at all: the refresh says so instead of pinning another version.
func TestRefreshRefusesAProvenPaseoThatCannotBeInstalled(t *testing.T) {
	t.Parallel()
	now := time.Date(2024, 3, 10, 2, 0, 0, 0, time.UTC)
	for version, why := range map[string]string{
		"0.19.0":        "cooldown", // published after the cutoff's midnight
		"0.18.9":        "npm has no",
		"":              "not a stable version",
		"0.18":          "not a stable version",
		"0.19.0-beta.1": "not a stable version",
	} {
		_, _, _, err := Refresh(context.Background(), "PASEO_VERSION=0.15.4\n", sources(upstream(t, nil)), version, now.Add(-24*time.Hour), now)
		if err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("Paseo %q: %v, want %q", version, err, why)
		}
	}
}

func TestDebUpstreamAndShaFor(t *testing.T) {
	t.Parallel()
	if got := debUpstream("5:29.10.1-1~ubuntu.26.04~resolute"); got != "29.10.1" {
		t.Errorf("debUpstream = %q", got)
	}
	if got := shaFor(sha('a')+"  x.zip\n"+sha('b')+" *y.zip\n", "y.zip"); got != sha('b') {
		t.Errorf("shaFor = %q", got)
	}
}
