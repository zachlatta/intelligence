package web

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// setupBotWithSession creates a bot (slug, name), starts a turn on host-1, requests and approves
// an agent session with actions for wf, and returns the bot, turn ID, and session token ID.
func setupBotWithSession(t *testing.T, h http.Handler, key1, slug, name, wf string, actions []string, ttl string) (bot.Bot, string, string) {
	t.Helper()
	ts := h.(*testServer)
	body, _ := json.Marshal(map[string]any{
		"slug": slug, "name": name,
		"provider": "claude", "model": "m",
		"bgProvider": "claude", "bgModel": "m",
	})
	rec := call(t, h, http.MethodPost, "/api/bots", string(body), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	var b bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &b)

	rec = call(t, h, http.MethodPost, "/api/bots/"+slug+"/messages", `{"text":"Manage runs."}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("message = %d %s", rec.Code, rec.Body)
	}
	var msg bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &msg)
	if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, msg.TurnID, "host-1", "agent-bot-"+slug); err != nil {
		t.Fatal(err)
	}

	reqBody, _ := json.Marshal(map[string]any{
		"op":         "request",
		"scope":      "workflow",
		"scopeValue": wf,
		"actions":    actions,
		"ttl":        ttl,
		"reason":     "Manage workflow runs",
	})
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+msg.TurnID+"/agent-session", string(reqBody), hostJSON(key1))
	if rec.Code != http.StatusCreated {
		t.Fatalf("request session = %d %s", rec.Code, rec.Body)
	}
	var asked struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &asked)

	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+asked.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve session = %d %s", rec.Code, rec.Body)
	}
	return b, msg.TurnID, asked.ID
}

// launchBotRun launches a run of wf using turn's bot session and returns the run ID.
func launchBotRun(t *testing.T, h http.Handler, key1, turnID, wf, input, idem string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"input": input})
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turnID+"/workflows/"+wf+"/runs", string(body), keyed(hostJSON(key1), idem))
	if rec.Code != http.StatusCreated {
		t.Fatalf("bot launch = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		RunID string `json:"runId"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &out)
	if out.RunID == "" {
		t.Fatalf("empty runId: %s", rec.Body)
	}
	return out.RunID
}

// extractNeedsYouSection returns the HTML inside <section id="waiting-runs" ...>...</section>.
func extractNeedsYouSection(t *testing.T, page string) string {
	t.Helper()
	start := strings.Index(page, `<section id="waiting-runs"`)
	if start < 0 {
		t.Fatal("missing waiting-runs section")
	}
	end := strings.Index(page[start:], `<section id="workflow-map"`)
	if end < 0 {
		t.Fatal("missing workflow-map section after waiting-runs")
	}
	return page[start : start+end]
}

// extractNeedsYouTabCount returns the integer badge count on the Needs you runs tab.
func extractNeedsYouTabCount(t *testing.T, page string) int {
	t.Helper()
	m := regexp.MustCompile(`data-run-count="waiting">([0-9]+)<`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("missing Needs you tab count in page")
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func countRunAskNotifications(t *testing.T, d dbtest.DB, runID string) int {
	t.Helper()
	var n int
	if err := d.Owner.QueryRow(t.Context(),
		`SELECT count(*) FROM notification_events WHERE kind = 'workflow_ask' AND conversation_id = $1`,
		"workflow-"+runID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func readActivityWaitingOn(t *testing.T, d dbtest.DB, runID string) string {
	t.Helper()
	var waiting string
	if err := d.Owner.QueryRow(t.Context(), `SELECT activity_waiting_on FROM workflow_runs WHERE id = $1`, runID).Scan(&waiting); err != nil {
		t.Fatal(err)
	}
	return waiting
}

// TestBotOwnedRunSignoffWaitsOnBotAndNotNeedsYou: a bot-owned run (both launched via bot session
// and proposed by the bot) reaching sign-off sets activity_waiting_on to the bot's display name,
// stays out of Zach's Needs you list, counts, and notifications, while Zach can still see and
// answer it on the run page.
func TestBotOwnedRunSignoffWaitsOnBotAndNotNeedsYou(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	b, turn, _ := setupBotWithSession(t, h, key1, "release-bot", "Release Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

	// 1. Run launched by the bot's session.
	runID := launchBotRun(t, h, key1, turn, wf, "Ship the synthetic release", "idem-1")
	succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)

	// Owner columns are recorded on workflow_runs.
	code, res := sqlPost(t, h, q(`SELECT owner_bot_id::text, owner_bot_slug FROM workflow_runs WHERE id = `+sqlString(runID)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != b.ID || res.Rows[0][1] != "release-bot" {
		t.Fatalf("owner columns = %d %+v, want (%s, release-bot)", code, res.Rows, b.ID)
	}

	// Move to sign-off step (step 1) and ask for sign-off.
	if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
		t.Fatalf("next = %d %s", code, msg)
	}
	if got := readActivityWaitingOn(t, d, runID); got != "Release Bot" {
		t.Errorf("activity_waiting_on on signoff step = %q, want %q", got, "Release Bot")
	}
	if code, msg := move(t, h, key1, runID, map[string]string{"move": "ask", "note": "Ready for sign-off?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	succeed(t, host, host.command(), `{}`)
	if got := readActivityWaitingOn(t, d, runID); got != "Release Bot" {
		t.Errorf("activity_waiting_on after ask = %q, want %q", got, "Release Bot")
	}
	// A status move while waiting also keeps the bot's display name.
	if code, msg := move(t, h, key1, runID, map[string]string{"move": "status", "now": "Waiting on sign-off."}); code != http.StatusOK {
		t.Fatalf("status = %d %s", code, msg)
	}
	if got := readActivityWaitingOn(t, d, runID); got != "Release Bot" {
		t.Errorf("activity_waiting_on after status move = %q, want %q", got, "Release Bot")
	}

	// Absent from Zach's Needs you list, tab count, tab list, and notifications.
	page := get(t, h, "/workflows", nil).Body.String()
	needs := extractNeedsYouSection(t, page)
	if strings.Contains(needs, runID) {
		t.Errorf("bot-owned run appeared in Zach's Needs you section:\n%s", needs)
	}
	if n := extractNeedsYouTabCount(t, page); n != 0 {
		t.Errorf("Needs you tab count = %d, want 0", n)
	}
	tabPage := get(t, h, "/workflows?status=waiting", nil).Body.String()
	if strings.Contains(tabPage[strings.Index(tabPage, `id="runs"`):], runID) {
		t.Errorf("bot-owned run appeared in Needs you tab list")
	}
	if n := countRunAskNotifications(t, d, runID); n != 0 {
		t.Errorf("workflow_ask notifications for Zach = %d, want 0", n)
	}

	// Zach can still see and answer it on the run page.
	runPage := get(t, h, "/workflow-runs/"+runID, nil).Body.String()
	if !strings.Contains(runPage, "Ready for sign-off?") || !strings.Contains(runPage, `id="approve-signoff"`) {
		t.Errorf("run page does not let Zach see and answer the ask")
	}

	// 2. Run proposed by the bot and approved by Zach also records the bot as owner.
	propBody, _ := json.Marshal(map[string]any{
		"operation":  "run",
		"workflowId": wf,
		"summary":    "Proposed synthetic task",
		"input":      "Run the synthetic check",
		"proposedBy": "bot:release-bot",
	})
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(propBody), hostJSON(key1))
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body)
	}
	var prop struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &prop)
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+prop.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
		t.Fatalf("approve proposal = %d %s", rec.Code, rec.Body)
	}
	var propRunID string
	if err := d.Owner.QueryRow(t.Context(), `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, prop.ID).Scan(&propRunID); err != nil {
		t.Fatal(err)
	}
	succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
	code, res = sqlPost(t, h, q(`SELECT owner_bot_id::text, owner_bot_slug FROM workflow_runs WHERE id = `+sqlString(propRunID)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != b.ID || res.Rows[0][1] != "release-bot" {
		t.Fatalf("proposed run owner columns = %d %+v, want (%s, release-bot)", code, res.Rows, b.ID)
	}
	if code, msg := move(t, h, key1, propRunID, map[string]string{"move": "ask", "note": "Need confirmation?"}); code != http.StatusOK {
		t.Fatalf("proposed run ask = %d %s", code, msg)
	}
	if got := readActivityWaitingOn(t, d, propRunID); got != "Release Bot" {
		t.Errorf("proposed run activity_waiting_on = %q, want %q", got, "Release Bot")
	}
}

// TestBotOwnedRunEscalationsGoToZach: asks with --blocked-by credential, money, destructive, or
// security, or asks explicitly escalated by the bot, go to Zach (activity_waiting_on = "Zach",
// present in Needs you and notifications).
func TestBotOwnedRunEscalationsGoToZach(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn, _ := setupBotWithSession(t, h, key1, "ops-bot", "Ops Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

	for _, reason := range []string{"credential", "money", "destructive", "security"} {
		t.Run("blocked_by_"+reason, func(t *testing.T) {
			runID := launchBotRun(t, h, key1, turn, wf, "Task needing "+reason, "idem-"+reason)
			succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)

			if code, msg := move(t, h, key1, runID, map[string]string{
				"move":      "ask",
				"note":      "Blocked on " + reason + "?",
				"blockedBy": reason,
			}); code != http.StatusOK {
				t.Fatalf("ask (%s) = %d %s", reason, code, msg)
			}
			// Drain the park command enqueued by ask so the next subtest's start command is next.
			succeed(t, host, host.command(), `{}`)
			if got := readActivityWaitingOn(t, d, runID); got != "Zach" {
				t.Errorf("activity_waiting_on (%s) = %q, want %q", reason, got, "Zach")
			}
			page := get(t, h, "/workflows", nil).Body.String()
			needs := extractNeedsYouSection(t, page)
			if !strings.Contains(needs, runID) {
				t.Errorf("escalated (%s) run missing from Needs you:\n%s", reason, needs)
			}
			if n := countRunAskNotifications(t, d, runID); n < 1 {
				t.Errorf("workflow_ask notifications (%s) = %d, want >= 1", reason, n)
			}
		})
	}

	t.Run("explicit_escalation", func(t *testing.T) {
		runID := launchBotRun(t, h, key1, turn, wf, "Task to escalate explicitly", "idem-escalate")
		succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)

		if code, msg := move(t, h, key1, runID, map[string]string{"move": "ask", "note": "Should we rename the package?"}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		if got := readActivityWaitingOn(t, d, runID); got != "Ops Bot" {
			t.Fatalf("before escalation activity_waiting_on = %q, want Ops Bot", got)
		}
		beforeNotifs := countRunAskNotifications(t, d, runID)
		if beforeNotifs != 0 {
			t.Fatalf("before escalation notifications = %d, want 0", beforeNotifs)
		}

		// Bot explicitly escalates to Zach.
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/escalate",
			`{"text":"Needs Zach's product call."}`, hostJSON(key1))
		if rec.Code != http.StatusOK {
			t.Fatalf("escalate = %d %s", rec.Code, rec.Body)
		}
		if got := readActivityWaitingOn(t, d, runID); got != "Zach" {
			t.Errorf("after escalation activity_waiting_on = %q, want Zach", got)
		}
		page := get(t, h, "/workflows", nil).Body.String()
		needs := extractNeedsYouSection(t, page)
		if !strings.Contains(needs, runID) {
			t.Errorf("explicitly escalated run missing from Needs you:\n%s", needs)
		}
		if n := countRunAskNotifications(t, d, runID); n < 1 {
			t.Errorf("after escalation notifications = %d, want >= 1", n)
		}
	})
}

// TestZachOwnedRunUnchanged: a run started by Zach has no bot owner, waits on "Zach", appears in
// Needs you, and notifies Zach as before.
func TestZachOwnedRunUnchanged(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")

	runID := startRun(t, h, wf, "Synthetic human task")
	succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)

	code, res := sqlPost(t, h, q(`SELECT owner_bot_id, owner_bot_slug FROM workflow_runs WHERE id = `+sqlString(runID)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != nil || res.Rows[0][1] != "" {
		t.Fatalf("Zach run owner columns = %d %+v, want (nil, '')", code, res.Rows)
	}

	if code, msg := move(t, h, key1, runID, map[string]string{"move": "ask", "note": "Human question?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	if got := readActivityWaitingOn(t, d, runID); got != "Zach" {
		t.Errorf("activity_waiting_on = %q, want Zach", got)
	}
	page := get(t, h, "/workflows", nil).Body.String()
	needs := extractNeedsYouSection(t, page)
	if !strings.Contains(needs, runID) {
		t.Errorf("Zach-owned run missing from Needs you:\n%s", needs)
	}
	if n := extractNeedsYouTabCount(t, page); n != 1 {
		t.Errorf("Needs you tab count = %d, want 1", n)
	}
	if n := countRunAskNotifications(t, d, runID); n < 1 {
		t.Errorf("workflow_ask notifications = %d, want >= 1", n)
	}
}

// TestBotOwnedRunSafetyFallbacks: a bot-owned run never gets lost by hiding it. If it has waited
// more than 12 hours, or its bot is deleted, paused, or has no active session that can answer it,
// it goes back into Zach's Needs you list, saying which bot has not answered.
func TestBotOwnedRunSafetyFallbacks(t *testing.T) {
	t.Parallel()

	t.Run("waited_more_than_12_hours", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			mu.Lock()
			now = now.Add(d)
			mu.Unlock()
		}

		d := dbtest.New(t)
		h := newServer(t, d, d.Owner, "v", func(c *Config) {
			c.QueueInterval = time.Hour
			c.Now = clock
		})
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		_, turn, _ := setupBotWithSession(t, h, key1, "timeout-bot", "Timeout Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

		runID := launchBotRun(t, h, key1, turn, wf, "Synthetic timeout task", "idem-timeout")
		succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "ask", "note": "Waiting on bot?"}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}

		// Under 12 hours: hidden from Needs you.
		advance(11*time.Hour + 50*time.Minute)
		page := get(t, h, "/workflows", nil).Body.String()
		if strings.Contains(extractNeedsYouSection(t, page), runID) {
			t.Fatalf("run appeared in Needs you before 12h")
		}
		if n := extractNeedsYouTabCount(t, page); n != 0 {
			t.Fatalf("Needs you tab count before 12h = %d, want 0", n)
		}

		// Over 12 hours: back in Needs you, naming the bot.
		advance(20 * time.Minute)
		page = get(t, h, "/workflows", nil).Body.String()
		needs := extractNeedsYouSection(t, page)
		if !strings.Contains(needs, runID) {
			t.Errorf("run missing from Needs you after >12h:\n%s", needs)
		}
		if !strings.Contains(needs, "Timeout Bot") || !strings.Contains(strings.ToLower(needs), "has not answered") {
			t.Errorf("Needs you after >12h does not say Timeout Bot has not answered:\n%s", needs)
		}
		if n := extractNeedsYouTabCount(t, page); n != 1 {
			t.Errorf("Needs you tab count after >12h = %d, want 1", n)
		}
	})

	t.Run("bot_deleted", func(t *testing.T) {
		t.Parallel()
		h, _ := dbServer(t)
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		_, turn, _ := setupBotWithSession(t, h, key1, "deleted-bot", "Deleted Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

		runID := launchBotRun(t, h, key1, turn, wf, "Synthetic deleted bot task", "idem-del")
		succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "ask", "note": "Waiting on deleted bot?"}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		if strings.Contains(extractNeedsYouSection(t, get(t, h, "/workflows", nil).Body.String()), runID) {
			t.Fatal("run appeared in Needs you before bot deletion")
		}

		if rec := call(t, h, http.MethodDelete, "/api/bots/deleted-bot", "", sameOriginFetch); rec.Code != http.StatusNoContent && rec.Code != http.StatusOK {
			t.Fatalf("delete bot = %d %s", rec.Code, rec.Body)
		}

		page := get(t, h, "/workflows", nil).Body.String()
		needs := extractNeedsYouSection(t, page)
		if !strings.Contains(needs, runID) {
			t.Errorf("run missing from Needs you after bot deleted:\n%s", needs)
		}
		if !strings.Contains(needs, "Deleted Bot") || !strings.Contains(strings.ToLower(needs), "has not answered") {
			t.Errorf("Needs you after bot deleted does not say Deleted Bot has not answered:\n%s", needs)
		}
		if n := extractNeedsYouTabCount(t, page); n != 1 {
			t.Errorf("Needs you tab count after bot deleted = %d, want 1", n)
		}
	})

	t.Run("bot_paused", func(t *testing.T) {
		t.Parallel()
		h, _ := dbServer(t)
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		_, turn, _ := setupBotWithSession(t, h, key1, "paused-bot", "Paused Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

		runID := launchBotRun(t, h, key1, turn, wf, "Synthetic paused bot task", "idem-pause")
		succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "ask", "note": "Waiting on paused bot?"}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		if strings.Contains(extractNeedsYouSection(t, get(t, h, "/workflows", nil).Body.String()), runID) {
			t.Fatal("run appeared in Needs you before bot paused")
		}

		if rec := call(t, h, http.MethodPut, "/api/bots/paused-bot", `{"status":"paused"}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("pause bot = %d %s", rec.Code, rec.Body)
		}

		page := get(t, h, "/workflows", nil).Body.String()
		needs := extractNeedsYouSection(t, page)
		if !strings.Contains(needs, runID) {
			t.Errorf("run missing from Needs you after bot paused:\n%s", needs)
		}
		if !strings.Contains(needs, "Paused Bot") || !strings.Contains(strings.ToLower(needs), "has not answered") {
			t.Errorf("Needs you after bot paused does not say Paused Bot has not answered:\n%s", needs)
		}
		if n := extractNeedsYouTabCount(t, page); n != 1 {
			t.Errorf("Needs you tab count after bot paused = %d, want 1", n)
		}
	})

	t.Run("no_active_session_revoked", func(t *testing.T) {
		t.Parallel()
		h, _ := dbServer(t)
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		_, turn, sessionID := setupBotWithSession(t, h, key1, "nosession-bot", "NoSession Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

		runID := launchBotRun(t, h, key1, turn, wf, "Synthetic revoked session task", "idem-revoke")
		succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "ask", "note": "Waiting on session?"}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		if strings.Contains(extractNeedsYouSection(t, get(t, h, "/workflows", nil).Body.String()), runID) {
			t.Fatal("run appeared in Needs you while session active")
		}

		if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+sessionID+"/revoke", `{"reason":"revoked in test"}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("revoke session = %d %s", rec.Code, rec.Body)
		}

		page := get(t, h, "/workflows", nil).Body.String()
		needs := extractNeedsYouSection(t, page)
		if !strings.Contains(needs, runID) {
			t.Errorf("run missing from Needs you after session revoked:\n%s", needs)
		}
		if !strings.Contains(needs, "NoSession Bot") || !strings.Contains(strings.ToLower(needs), "has not answered") {
			t.Errorf("Needs you after session revoked does not say NoSession Bot has not answered:\n%s", needs)
		}
		if n := extractNeedsYouTabCount(t, page); n != 1 {
			t.Errorf("Needs you tab count after session revoked = %d, want 1", n)
		}
	})

	t.Run("session_cannot_answer_signoff", func(t *testing.T) {
		t.Parallel()
		h, _ := dbServer(t)
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		// Session only allows launch (no approve / input): cannot answer asks or sign-offs.
		_, turn, _ := setupBotWithSession(t, h, key1, "launchonly-bot", "LaunchOnly Bot", wf, []string{"launch"}, "7d")

		runID := launchBotRun(t, h, key1, turn, wf, "Synthetic launch-only task", "idem-launchonly")
		succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
			t.Fatalf("next = %d %s", code, msg)
		}
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "ask", "note": "Sign off?"}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}

		page := get(t, h, "/workflows", nil).Body.String()
		needs := extractNeedsYouSection(t, page)
		if !strings.Contains(needs, runID) {
			t.Errorf("run missing from Needs you when session lacks approve:\n%s", needs)
		}
		if !strings.Contains(needs, "LaunchOnly Bot") || !strings.Contains(strings.ToLower(needs), "has not answered") {
			t.Errorf("Needs you does not say LaunchOnly Bot has not answered:\n%s", needs)
		}
		if n := extractNeedsYouTabCount(t, page); n != 1 {
			t.Errorf("Needs you tab count = %d, want 1", n)
		}
	})
}

var _ = workflow.Waiting
