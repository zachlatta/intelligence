package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
)

// environment check reads a file offline and prints what a run would start with, or the line that
// is wrong; it needs no key, server or repository.
func TestEnvironmentCheck(t *testing.T) {
	t.Chdir(t.TempDir())
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := runEnvironment(t.Context(), args, func(string) string { return "" }, &out, &errb)
		return code, out.String(), errb.String()
	}
	if code, _, errText := run("check"); code != 1 || !strings.Contains(errText, ".intelligence/environment.yaml") {
		t.Fatalf("no file: %d %q", code, errText)
	}
	if err := os.MkdirAll(".intelligence", 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	image := "docker.io/library/postgres@sha256:" + strings.Repeat("a", 64)
	write(filepath.Join(".intelligence", "environment.yaml"), "version: 1\nservices: [{name: postgres, image: "+image+"}]\nsecrets: [{name: maps-key, why: live maps}]\n")
	code, out, errText := run("check")
	if code != 0 || errText != "" {
		t.Fatalf("%d %q", code, errText)
	}
	for _, want := range []string{".intelligence/environment.yaml is valid", image, "Secrets it asks for (each reaches a run only once the owner registers and grants it", "maps-key: live maps"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	write("other.yaml", "version: 1\nservcies: []\n")
	if code, out, errText := run("check", "other.yaml"); code != 1 || out != "" || !strings.Contains(errText, `other.yaml: line 2: unknown key "servcies"`) {
		t.Fatalf("a bad file: %d %q %q", code, out, errText)
	}
	for _, args := range [][]string{nil, {"start"}, {"check", "a", "b"}, {"check", "--help"}} {
		if code, _, errText := run(args...); code != 2 || !strings.Contains(errText, "usage: intelligence environment check [file]") {
			t.Errorf("%v: %d %q", args, code, errText)
		}
	}
}

// environment try asks the run's host, through the agent socket, to try HEAD or the commit named, prints
// what it says as it goes, and exits 0 only for a pass.
func TestEnvironmentTry(t *testing.T) {
	dir, err := os.MkdirTemp("", "try") // a socket's path is short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Chdir(dir)
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "-q", "--allow-empty", "-m", "first"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	head, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.TrimSpace(string(head))
	l, err := net.Listen("unix", filepath.Join(dir, "sock"))
	if err != nil {
		t.Fatal(err)
	}
	var updates []runner.TryUpdate
	refuse := ""
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Commit string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.URL.Path != runner.TryRoute || in.Commit != commit {
			t.Errorf("asked %s for %q (%v)", r.URL.Path, in.Commit, err)
		}
		if refuse != "" {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": refuse})
			return
		}
		for _, u := range updates {
			_ = json.NewEncoder(w).Encode(u)
		}
	}))
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	sock := filepath.Join(dir, "sock")
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := runEnvironment(t.Context(), append([]string{"try"}, args...), func(k string) string {
			if k == runner.EnvAgentSock {
				return sock
			}
			return ""
		}, &out, &out)
		return code, out.String()
	}
	check := func(what string, wantCode int, want string, args ...string) {
		t.Helper()
		if code, out := run(args...); code != wantCode || !strings.Contains(out, want) {
			t.Errorf("%s: exit %d\n%s", what, code, out)
		}
	}
	line := runner.TryUpdate{Line: "  setup     3.1s"}
	updates = []runner.TryUpdate{line, {Result: &runner.TryResult{Result: runner.TryPassed, Commit: commit}}}
	check("a pass", 0, "  setup     3.1s\nPASSED: "+commit[:12])
	updates[1].Result = &runner.TryResult{Result: runner.TryFailed, Commit: commit, Error: "setup command `x` failed (exit 7):\nno table"}
	check("a failure", 1, "FAILED: setup command `x` failed (exit 7):\nno table", commit[:10])
	updates[1].Result = &runner.TryResult{Result: runner.TryRefused, Commit: commit, Error: "no room now, try again later"}
	check("no room", 3, "NOT TRIED (refused): no room now")
	updates = updates[:1]
	check("cut off", 3, "run the same command again")
	refuse = "a try of 0123 is running"
	check("busy", 3, refuse)
	check("no commit", 3, "nowhere is not a commit here", "nowhere")
	check("an option", 2, "usage:", "--all")
	sock = ""
	check("no V2 run", 3, "only inside a V2 run")
}
