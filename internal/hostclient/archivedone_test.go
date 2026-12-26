package hostclient

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

const archiveOne = `{"agentId":"one","doneAt":{"epoch":"e1","seq":3}}`

// doneDaemon has agent one, whose transcript ends at seq 3 of epoch e1, beside others.
func doneDaemon(t *testing.T, agents ...map[string]any) (*paseotest.Daemon, *Watcher) {
	t.Helper()
	d := daemon(t)
	d.SetAgents(agents...)
	d.SetTimeline("one", "e1", paseotest.Entry(1, 1, paseotest.Message("user_message", "Look.")),
		paseotest.Entry(2, 3, paseotest.Message("assistant_message", "All clear.")))
	w := watcher(t, d)
	eventually(t, w, "agents", func(s PaseoStatus) bool { return len(s.Agents) == len(agents) })
	return d, w
}

func with(a map[string]any, key string, value any) map[string]any {
	a[key] = value
	return a
}

// archiveDoneNow sends args and returns which agents the daemon was asked to archive, and why one was not.
func archiveDoneNow(t *testing.T, d *paseotest.Daemon, w *Watcher, args string) (archived []string, why string) {
	t.Helper()
	res, err := execute(t, w, ParkAgentsKind, args)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	var r struct {
		NotArchived string `json:"notArchived"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	for _, m := range d.Requests("archive_agent_request") {
		archived = append(archived, m["agentId"].(string))
	}
	return archived, r.NotArchived
}

// The daemon archives a session's children with it, so one request does, and only that session goes.
func TestADoneSessionIsArchived(t *testing.T) {
	t.Parallel()
	d, w := doneDaemon(t, runAgent("one", "w1", "idle"), runAgent("child", "w1", "idle", parentLabel, "one"), runAgent("other", "w1", "idle"))
	if got, why := archiveDoneNow(t, d, w, archiveOne); len(got) != 1 || got[0] != "one" || why != "" {
		t.Fatalf("archived %v (%q), want one alone", got, why)
	}
	// a second command, as after a lost result, does nothing and does not fail
	if got, _ := archiveDoneNow(t, d, w, archiveOne); len(got) != 1 {
		t.Fatalf("archived %v", got)
	}
}

func TestASessionInUseIsNotArchived(t *testing.T) {
	t.Parallel()
	one := func() map[string]any { return runAgent("one", "w1", "idle") }
	child := func(status string) map[string]any { return runAgent("child", "w2", status, parentLabel, "one") }
	work := map[string]any{"count": 1}
	asks := []any{map[string]any{"id": "p1", "name": "Bash"}}
	for name, c := range map[string]struct {
		agents []map[string]any
		why    string
	}{
		"busy":                          {[]map[string]any{runAgent("one", "w1", "running")}, "running"},
		"starting":                      {[]map[string]any{runAgent("one", "w1", "initializing")}, "initializing"},
		"closed, so nothing to free":    {[]map[string]any{runAgent("one", "w1", "closed")}, "closed"},
		"background work":               {[]map[string]any{with(one(), "backgroundWork", work)}, "background"},
		"waits for an agent":            {[]map[string]any{with(one(), "waitingOn", 1)}, "background"},
		"a pending permission":          {[]map[string]any{with(one(), "pendingPermissions", asks)}, "permission"},
		"a busy child":                  {[]map[string]any{one(), child("running")}, "child"},
		"a child with background work":  {[]map[string]any{one(), with(child("idle"), "backgroundWork", work)}, "child"},
		"a child that asks":             {[]map[string]any{one(), with(child("idle"), "pendingPermissions", asks)}, "child"},
		"a busy child of an idle child": {[]map[string]any{one(), child("idle"), runAgent("grandchild", "w1", "running", parentLabel, "child")}, "grandchild"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, w := doneDaemon(t, c.agents...)
			if got, why := archiveDoneNow(t, d, w, archiveOne); len(got) != 0 || !strings.Contains(why, c.why) {
				t.Errorf("archived %v, saying %q; want none, saying %q", got, why, c.why)
			}
			if name == "closed, so nothing to free" && len(d.Requests("fetch_agent_timeline_request")) != 0 {
				t.Error("read a closed agent's timeline, which starts it")
			}
		})
	}
}

// The server names the end of the transcript it has: a session with more to copy stays.
func TestASessionWithMoreToCopyIsNotArchived(t *testing.T) {
	t.Parallel()
	d, w := doneDaemon(t, runAgent("one", "w1", "idle"))
	for _, args := range []string{`{"agentId":"one","doneAt":{"epoch":"e1","seq":2}}`, `{"agentId":"one","doneAt":{"epoch":"e0","seq":3}}`} {
		if got, why := archiveDoneNow(t, d, w, args); len(got) != 0 || !strings.Contains(why, "transcript") {
			t.Errorf("%s archived %v (%q)", args, got, why)
		}
	}
}

// A turn that starts while the host looks is seen before the archive goes out.
func TestASessionThatStartsWorkingDuringTheLookIsNotArchived(t *testing.T) {
	t.Parallel()
	d, w := doneDaemon(t, runAgent("one", "w1", "idle"))
	d.Delay("fetch_agent_timeline_request", 300*time.Millisecond)
	go func() {
		for len(d.Requests("fetch_agent_timeline_request")) == 0 && t.Context().Err() == nil {
			time.Sleep(5 * time.Millisecond)
		}
		d.MoveAgent("one", "running")
	}()
	if got, why := archiveDoneNow(t, d, w, archiveOne); len(got) != 0 || !strings.Contains(why, "running") {
		t.Errorf("archived %v (%q)", got, why)
	}
}

func TestDoneAtTakesOneAgent(t *testing.T) {
	t.Parallel()
	for _, args := range []string{
		`{"workspaceId":"w1","doneAt":{"epoch":"e1","seq":3}}`,
		`{"agentId":"one","workspaceId":"w1","doneAt":{"epoch":"e1","seq":3}}`,
		`{"agentId":"one","agentIds":["two"],"doneAt":{"epoch":"e1","seq":3}}`,
		`{"agentId":"one","waitForAgent":"one","doneAt":{"epoch":"e1","seq":3}}`,
		`{"agentId":"one","doneAt":{"epoch":"","seq":3}}`,
	} {
		if _, err := ParseCommand(ParkAgentsKind, json.RawMessage(args)); err == nil || !strings.Contains(err.Error(), "doneAt needs") {
			t.Errorf("%s: %v", args, err)
		}
	}
	if _, err := ParseCommand(ParkAgentsKind, json.RawMessage(archiveOne)); err != nil {
		t.Error(err)
	}
}
