package grimm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestParallelAntigravityHiresReturnImmediatelyWithoutHostExecution(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.ready()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != AgentPath || req.Method != http.MethodPost {
			http.NotFound(w, req)
			return
		}
		var c Call
		if err := json.NewDecoder(req.Body).Decode(&c); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		out, err := r.s.AgentCall(req.Context(), nil, r.acct, "host-1", req.Header.Get(AgentHeader), c)
		if err != nil {
			status := http.StatusInternalServerError
			var ge *Error
			if errors.As(err, &ge) {
				status = ge.Status
			}
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"message": out})
	}))
	defer srv.Close()

	dir := t.TempDir()
	keyFile := filepath.Join(dir, "host.key")
	if err := os.WriteFile(keyFile, []byte("synthetic-host-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"HOME":           dir,
		"HOST_SERVER":    srv.URL,
		"HOST_KEY_FILE":  keyFile,
		"PASEO_AGENT_ID": "mgr",
	}

	const n = 5
	type result struct {
		name     string
		code     int
		stdout   string
		stderr   string
		duration time.Duration
	}
	results := make([]result, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		name := fmt.Sprintf("worker-%d", i+1)
		wg.Add(1)
		go func(idx int, workerName string) {
			defer wg.Done()
			<-start
			t0 := time.Now()
			var out, errb bytes.Buffer
			code := CLI(
				t.Context(),
				[]string{"ctl", "hire", "--role", "researcher", "--name", workerName, "--provider", "antigravity", "-"},
				func(k string) string { return env[k] },
				strings.NewReader(fmt.Sprintf("Inspect synthetic fixture %d.\n", idx+1)),
				&out,
				&errb,
				srv.Client(),
			)
			results[idx] = result{
				name:     workerName,
				code:     code,
				stdout:   strings.TrimSpace(out.String()),
				stderr:   strings.TrimSpace(errb.String()),
				duration: time.Since(t0),
			}
		}(i, name)
	}

	wallStart := time.Now()
	close(start)
	wg.Wait()
	wall := time.Since(wallStart)

	if wall > 5*time.Second {
		t.Fatalf("parallel antigravity hires took %v, want fast enqueue-only return", wall)
	}
	for _, res := range results {
		if res.code != 0 {
			t.Fatalf("hire %s exited %d: stderr=%q stdout=%q", res.name, res.code, res.stderr, res.stdout)
		}
		wantPrefix := fmt.Sprintf("hired %s (researcher) on antigravity/gemini-4-neon-medium", res.name)
		if !strings.HasPrefix(res.stdout, wantPrefix) {
			t.Errorf("hire %s stdout = %q, want prefix %q", res.name, res.stdout, wantPrefix)
		}
	}

	// No host consumed the commands: all create_agent commands must still be queued,
	// proving ctl hire returned without waiting on host/Paseo/agy creation.
	cmds := r.commands()
	if len(cmds) != n {
		t.Fatalf("queued commands = %d, want %d: %+v", len(cmds), n, cmds)
	}
	seenWorkers := map[string]bool{}
	for _, c := range cmds {
		if c.Kind != hostclient.CreateAgentKind {
			t.Errorf("command %s kind = %q, want %q", c.ID, c.Kind, hostclient.CreateAgentKind)
		}
		if c.Args["provider"] != "antigravity" || c.Args["model"] != "gemini-4-neon-medium" {
			t.Errorf("command %s provider/model = %v/%v, want antigravity/gemini-4-neon-medium", c.ID, c.Args["provider"], c.Args["model"])
		}
		labels, _ := c.Args["labels"].(map[string]any)
		wname, _ := labels[NameLabel].(string)
		seenWorkers[wname] = true
	}
	if len(seenWorkers) != n {
		t.Errorf("distinct hired workers in queued commands = %d, want %d (%v)", len(seenWorkers), n, seenWorkers)
	}
	if got := r.one(`SELECT count(*) FROM grimm_workers WHERE status = 'starting' AND provider = 'antigravity'`); got != int64(n) {
		t.Errorf("starting antigravity workers = %v, want %d", got, n)
	}
}

func TestParallelUnnamedAntigravityHiresAssignUniqueNamesAndEnforceCap(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	sessID := r.ready()
	if err := r.s.UpdateSession(t.Context(), r.acct, sessID, SessionUpdate{MaxWorkers: new(3)}); err != nil {
		t.Fatal(err)
	}
	// Drain the cap-change steer command so we only inspect hire commands below.
	_ = r.take(hostclient.SendMessageKind)

	const attempts = 5
	type result struct {
		out string
		err error
	}
	results := make([]result, attempts)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range attempts {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			out, err := r.s.AgentCall(t.Context(), nil, r.acct, "host-1", "mgr", Call{
				Verb:     "hire",
				Role:     "researcher",
				Provider: "antigravity",
				Text:     fmt.Sprintf("Parallel synthetic task %d", idx+1),
			})
			results[idx] = result{out: out, err: err}
		}(i)
	}

	wallStart := time.Now()
	close(start)
	wg.Wait()
	if wall := time.Since(wallStart); wall > 5*time.Second {
		t.Fatalf("parallel unnamed hires took %v, want fast return", wall)
	}

	succeeded := 0
	capErrors := 0
	names := map[string]bool{}
	for _, res := range results {
		if res.err == nil {
			succeeded++
			fields := strings.Fields(res.out)
			if len(fields) < 2 || fields[0] != "hired" {
				t.Fatalf("unexpected hire output %q", res.out)
			}
			names[fields[1]] = true
			continue
		}
		var ge *Error
		if !errors.As(res.err, &ge) || ge.Status != http.StatusConflict || !strings.Contains(ge.Msg, "live-worker cap reached") {
			t.Fatalf("unexpected hire error: %v", res.err)
		}
		capErrors++
	}
	if succeeded != 3 || capErrors != 2 {
		t.Fatalf("succeeded=%d capErrors=%d, want 3 and 2", succeeded, capErrors)
	}
	if len(names) != 3 {
		t.Fatalf("distinct worker names = %d (%v), want 3", len(names), names)
	}
	if cmds := r.commands(); len(cmds) != 3 {
		t.Fatalf("queued create_agent commands = %d, want 3", len(cmds))
	}
}
