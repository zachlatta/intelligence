package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

type cliCall struct {
	method, path, auth string
	body               map[string]any
}

// scheduleCLIServer answers the schedule CLI's requests: SQL with a workflow named "Scheduled
// task", and every write with a schedule id.
func scheduleCLIServer(t *testing.T) (*httptest.Server, func() []cliCall, func(string) string) {
	t.Helper()
	return scheduleCLIAs(t, "orchard-helper")
}

func scheduleCLIAs(t *testing.T, wantAgent string) (*httptest.Server, func() []cliCall, func(string) string) {
	t.Helper()
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte("test-host-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls []cliCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		calls = append(calls, cliCall{r.Method, r.URL.Path, r.Header.Get("Authorization"), body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/sql":
			q, _ := body["query"].(string)
			if strings.Contains(q, "FROM workflows") {
				_, _ = w.Write([]byte(`{"columns":[{"name":"id","type":"text"}],"rows":[["11111111-2222-3333-4444-555555555555"]],"rowCount":1}`))
				return
			}
			_, _ = w.Write([]byte(`{"columns":[{"name":"name","type":"text"},{"name":"status","type":"text"}],"rows":[["Daily briefing","active"]],"rowCount":1}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/workflow-schedules":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","status":"pending_approval","nextFireAt":null}`))
		case r.URL.Path == "/api/workflow-proposals":
			if got := r.Header.Get(workflow.AgentHeader); got != wantAgent {
				t.Errorf("caller %q, want %q", got, wantAgent)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"approvalURL":"https://example.test/review","status":"pending"}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	getenv := func(k string) string {
		switch k {
		case "PASEO_AGENT_ID":
			return "orchard-helper"
		case "HOST_SERVER":
			return srv.URL
		case "HOST_KEY_FILE":
			return keyFile
		}
		return ""
	}
	return srv, func() []cliCall { mu.Lock(); defer mu.Unlock(); return append([]cliCall(nil), calls...) }, getenv
}

func TestScheduleCLICreateResolvesTheWorkflowAndSendsTheSpec(t *testing.T) {
	t.Parallel()
	srv, calls, getenv := scheduleCLIServer(t)
	dir := t.TempDir()
	prompt := filepath.Join(dir, "prompt.md")
	if err := os.WriteFile(prompt, []byte("Write the daily briefing.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	code := ScheduleCLI(context.Background(), []string{"create", "--workflow", "Scheduled task", "--name", "Daily briefing",
		"--input", "@" + prompt, "--cron", "0 5 * * *", "--tz", "America/New_York", "--repo", "/w/desk", "--host", "auto",
		"--model", "claude-opus-5-5", "--provider", "claude", "--thinking", "high", "--overlap", "queue", "--catch-up", "2h",
		"--max-runs", "30", "--expires-at", "2027-01-31T00:00:00Z", "--source", "paseo:host-1:0000abcd"},
		getenv, strings.NewReader(""), &out, &errBuf, srv.Client())
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errBuf.String())
	}
	cs := calls()
	if len(cs) != 2 || cs[0].path != "/api/sql" || cs[1].method != http.MethodPost || cs[1].path != "/api/workflow-schedules" || cs[1].auth != "Bearer test-host-key" {
		t.Fatalf("calls %+v", cs)
	}
	b := cs[1].body
	for k, want := range map[string]any{
		"workflowId": "11111111-2222-3333-4444-555555555555", "name": "Daily briefing", "input": "Write the daily briefing.",
		"cron": "0 5 * * *", "timezone": "America/New_York", "repo": "/w/desk", "host": "auto", "provider": "claude",
		"model": "claude-opus-5-5", "thinking": "high", "overlap": "queue", "catchUp": "2h", "maxRuns": float64(30),
		"expiresAt": "2027-01-31T00:00:00Z", "source": "paseo:host-1:0000abcd",
	} {
		if b[k] != want {
			t.Errorf("%s = %#v, want %#v", k, b[k], want)
		}
	}
	if !strings.Contains(out.String(), "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee") || !strings.Contains(out.String(), "approve") {
		t.Errorf("output %q should name the schedule and say it waits for approval", out.String())
	}
}

func TestScheduleCLIActionsAndReads(t *testing.T) {
	t.Parallel()
	srv, calls, getenv := scheduleCLIServer(t)
	id := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	run := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := ScheduleCLI(context.Background(), args, getenv, strings.NewReader("from stdin\n"), &out, &errBuf, srv.Client())
		return code, out.String(), errBuf.String()
	}
	for _, tt := range []struct {
		args         []string
		method, path string
	}{
		{[]string{"update", id, "--every", "2h", "--input", "-"}, http.MethodPut, "/api/workflow-schedules/" + id},
		{[]string{"ls"}, http.MethodPost, "/api/sql"},
		{[]string{"show", id}, http.MethodPost, "/api/sql"},
	} {
		before := len(calls())
		code, _, errText := run(tt.args...)
		if code != 0 {
			t.Errorf("%v: exit %d: %s", tt.args, code, errText)
			continue
		}
		cs := calls()[before:]
		if len(cs) == 0 || cs[0].method != tt.method || cs[0].path != tt.path {
			t.Errorf("%v: calls %+v, want %s %s", tt.args, cs, tt.method, tt.path)
		}
		if tt.args[0] == "update" && (cs[0].body["every"] != "2h" || cs[0].body["input"] != "from stdin" || len(cs[0].body) != 2) {
			t.Errorf("update body %+v: want only every and input", cs[0].body)
		}
	}
	for arg, want := range map[string]bool{"--runs-may-end": true, "--runs-may-end=false": false} {
		if code, _, errText := run("update", id, arg); code != 0 {
			t.Fatalf("update %s: exit %d: %s", arg, code, errText)
		}
		cs := calls()
		if b := cs[len(cs)-1].body; len(b) != 1 || b["runsMayEnd"] != want {
			t.Errorf("update %s sent %+v", arg, b)
		}
	}
	for _, action := range []string{"pause", "resume", "run", "delete"} {
		for _, why := range []string{"", "New forecast"} {
			args := []string{action, id}
			if why != "" {
				args = append(args, "--why", why)
			}
			code, out, errText := run(args...)
			cs := calls()
			c := cs[len(cs)-1]
			if code != 0 || !strings.Contains(out, "https://example.test/review") || !strings.Contains(out, "Nothing changed yet") || c.path != "/api/workflow-proposals" || c.method != "POST" || c.body["scheduleId"] != id || c.body["operation"] != "schedule_"+action || c.body["reason"] != why || c.auth != "Bearer test-host-key" {
				t.Errorf("%s: %d %q %s %+v", action, code, out, errText, c)
			}
		}
	}
	for _, bad := range [][]string{{}, {"pause"}, {"create", "--name", "x"}, {"nope", id}, {"create", "--workflow", "w", "--name", "n", "--input", "i"}} {
		if code, _, _ := run(bad...); code != 2 {
			t.Errorf("%v: exit %d, want 2 (usage)", bad, code)
		}
	}
}

// TestScheduleCLIUpdateTakesAZoneAloneAndSaysWhatItDid: --tz alone moves a cron schedule to
// another zone.
func TestScheduleCLIUpdateTakesAZoneAloneAndSaysWhatItDid(t *testing.T) {
	t.Parallel()
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte("test-host-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile}
	id := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	run := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := ScheduleCLI(context.Background(), args, func(k string) string { return env[k] }, strings.NewReader(""), &out, &errBuf, srv.Client())
		return code, out.String(), errBuf.String()
	}
	code, _, errText := run("update", id, "--tz", "Europe/London")
	if code != 0 {
		t.Fatalf("update --tz alone: exit %d: %s", code, errText)
	}
	mu.Lock()
	last := bodies[len(bodies)-1]
	mu.Unlock()
	if last["timezone"] != "Europe/London" || len(last) != 1 {
		t.Errorf("update --tz body %+v: want only the zone", last)
	}
}

func TestScheduleCLIAsksForAModelGroup(t *testing.T) {
	t.Parallel()
	srv, calls, getenv := scheduleCLIServer(t)
	const id = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	run := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		if code := ScheduleCLI(context.Background(), append([]string{"update", id}, args...), getenv, strings.NewReader(""), &out, &errBuf, srv.Client()); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, errBuf.String())
		}
		return out.String()
	}
	if out := run("--model-group", "everyday_model"); !strings.Contains(out, "keeps firing with its current model") {
		t.Errorf("a change of only the model says %q", out)
	}
	if out := run("--model-group", "everyday_model", "--overlap", "queue"); strings.Contains(out, "keeps firing") {
		t.Errorf("a change of more than the model says %q", out)
	}
	cs := calls()
	if len(cs) != 2 || cs[0].method != http.MethodPut || cs[0].body["modelGroup"] != "everyday_model" || len(cs[0].body) != 1 {
		t.Fatalf("calls %+v", cs)
	}
}

func TestScheduleCLIAsksForAMachine(t *testing.T) {
	t.Parallel()
	srv, calls, getenv := scheduleCLIServer(t)
	const id = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	run := func(args ...string) (int, string) {
		var out, errBuf bytes.Buffer
		code := ScheduleCLI(context.Background(), append([]string{"update", id}, args...), getenv, strings.NewReader(""), &out, &errBuf, srv.Client())
		return code, out.String()
	}
	code, out := run("--host", "", "--why", "It needs no login")
	if code != 0 || !strings.Contains(out, "keeps firing where it does") || !strings.Contains(out, "/schedules#machine-changes") {
		t.Errorf("a change of only the host: exit %d %q", code, out)
	}
	if b := calls()[0].body; len(b) != 2 || b["host"] != "" || b["why"] != "It needs no login" {
		t.Errorf("sent %+v, want no host and why", b)
	}
	if code, out := run("--host", "auto", "--overlap", "queue"); code != 0 || strings.Contains(out, "keeps firing") {
		t.Errorf("a change of more than the host: exit %d %q", code, out)
	}
	for _, bad := range [][]string{{"--why", "x"}, {"--host", "auto", "--name", "n", "--why", "x"}} {
		if code, _ := run(bad...); code != 2 {
			t.Errorf("%v: exit %d, want 2 (usage)", bad, code)
		}
	}
	if n := len(calls()); n != 2 {
		t.Errorf("%d requests, want 2: a refused one sends nothing", n)
	}
}

func TestScheduleCLISession(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]string{"CLAUDE_CODE_SESSION_ID": "claude-session:orchard", "CODEX_THREAD_ID": "codex-session:orchard"} {
		srv, _, base := scheduleCLIAs(t, want)
		env := func(k string) string {
			switch k {
			case "PASEO_AGENT_ID":
				return ""
			case name:
				return "orchard"
			}
			return base(k)
		}
		if code := ScheduleCLI(t.Context(), []string{"delete", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"}, env, nil, io.Discard, io.Discard, srv.Client()); code != 0 {
			t.Fatal(code)
		}
	}
}
