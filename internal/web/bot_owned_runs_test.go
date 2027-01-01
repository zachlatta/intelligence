package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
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
		alerts := func(what string, want int) {
			t.Helper()
			if n := countRunAskNotifications(t, d, runID); n != want {
				t.Errorf("%s: %d alerts, want %d", what, n, want)
			}
		}
		alerts("after escalation", 1)
		escalate := func(why string) {
			t.Helper()
			if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/escalate", `{"text":"`+why+`"}`, hostJSON(key1)); rec.Code != http.StatusOK {
				t.Fatalf("escalate again = %d %s", rec.Code, rec.Body)
			}
		}
		escalate("Needs Zach's product call.")
		alerts("escalated again in the same words", 1)
		escalate("The release waits on this now.")
		alerts("escalated with news", 2)

		// Each alert names its ask, and that it escalates one, for read-only SQL.
		code, res := sqlPost(t, h, q(`SELECT count(*)::text, count(DISTINCT n.ask_event_id)::text, bool_and(n.ask_escalated)::text
			FROM notification_events n JOIN workflow_run_events e ON e.id = n.ask_event_id AND e.kind = 'ask' WHERE e.run_id = `+sqlString(runID)))
		if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "2" || res.Rows[0][1] != "1" || res.Rows[0][2] != "true" {
			t.Errorf("alerts by ask = %d %+v, want 2 escalations of 1 ask", code, res.Rows)
		}
	})
}

// A run that asks something new after its answer alerts for it: only the same ask is told once.
func TestEachNewAskAlertsOnce(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, agentTokenSignoffWorkflow(t, h, "/w/app"), "Synthetic human task")
	succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
	for n := 1; n <= 2; n++ {
		if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Which colour?"}); code != http.StatusOK {
			t.Fatalf("ask %d = %d %s", n, code, msg)
		}
		if got := countRunAskNotifications(t, d, run); got != n {
			t.Fatalf("after ask %d: %d alerts", n, got)
		}
		if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Blue."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("reply = %d %s", rec.Code, rec.Body)
		}
	}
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
		now := time.Now().UTC() // real: the rows below are backdated from Postgres now()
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

		// Over 12 hours: backdate the ask event and updated_at so both Postgres now() and the Go
		// clock agree >12h have elapsed, run the periodic fallback sweep, and verify Needs you + SQL.
		advance(20 * time.Minute)
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_run_events SET at = now() - interval '13 hours' WHERE run_id = $1 AND kind = 'ask'`, runID); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET updated_at = now() - interval '13 hours' WHERE id = $1`, runID); err != nil {
			t.Fatal(err)
		}
		if err := h.srv.wf.ReconcileBotWaitFallbacks(t.Context()); err != nil {
			t.Fatal(err)
		}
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
		assertSQLFallbackState(t, h, d, runID, "Timeout Bot")
	})

	t.Run("bot_deleted", func(t *testing.T) {
		t.Parallel()
		h, d := dbServer(t)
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
		assertSQLFallbackState(t, h, d, runID, "Deleted Bot")
	})

	t.Run("bot_paused", func(t *testing.T) {
		t.Parallel()
		h, d := dbServer(t)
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
		assertSQLFallbackState(t, h, d, runID, "Paused Bot")
	})

	t.Run("no_active_session_revoked", func(t *testing.T) {
		t.Parallel()
		h, d := dbServer(t)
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
		assertSQLFallbackState(t, h, d, runID, "NoSession Bot")
	})

	t.Run("session_cannot_answer_signoff", func(t *testing.T) {
		t.Parallel()
		h, d := dbServer(t)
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
		assertSQLFallbackState(t, h, d, runID, "LaunchOnly Bot")
	})
}

func assertSQLFallbackState(t *testing.T, h http.Handler, d dbtest.DB, runID, botName string) {
	t.Helper()
	code, res := sqlPost(t, h, q(`SELECT needs_owner, waiting_on, fallback_notice FROM workflow_run_wait_status WHERE run_id = `+sqlString(runID)))
	if code != http.StatusOK || len(res.Rows) != 1 {
		t.Fatalf("workflow_run_wait_status = %d %+v", code, res.Rows)
	}
	if res.Rows[0][0] != true || res.Rows[0][1] != "Zach" {
		t.Errorf("workflow_run_wait_status = %+v, want needs_owner=true waiting_on=Zach", res.Rows[0])
	}
	notice, _ := res.Rows[0][2].(string)
	if !strings.Contains(notice, botName) || !strings.Contains(strings.ToLower(notice), "has not answered") {
		t.Errorf("workflow_run_wait_status.fallback_notice = %q, want %q + has not answered", notice, botName)
	}
	code, act := sqlPost(t, h, q(`SELECT activity_waiting_on FROM workflow_run_activity WHERE run_id = `+sqlString(runID)))
	if code != http.StatusOK || len(act.Rows) != 1 || act.Rows[0][0] != "Zach" {
		t.Errorf("workflow_run_activity.activity_waiting_on = %d %+v, want Zach", code, act.Rows)
	}
	if got := readActivityWaitingOn(t, d, runID); got != "Zach" {
		t.Errorf("workflow_runs.activity_waiting_on = %q, want Zach", got)
	}
}

// TestBotOwnedRunAskAheadOwnerOnlyPreservedOnPlainAsk (M1): when a plain ask replaces an open
// ask-ahead that had --blocked-by money/destructive/security, the owner-only reason is preserved
// so the run still routes to Zach and appears in Needs you.
func TestBotOwnedRunAskAheadOwnerOnlyPreservedOnPlainAsk(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn, _ := setupBotWithSession(t, h, key1, "ahead-bot", "Ahead Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

	runID := launchBotRun(t, h, key1, turn, wf, "Synthetic ask-ahead task", "idem-ahead")
	succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)

	// Step 0 asks ahead for step 2 (land) with --blocked-by money.
	if code, msg := move(t, h, key1, runID, map[string]string{
		"move":      "ask",
		"forStep":   "land",
		"blockedBy": "money",
		"note":      "Approve $25 spend for synthetic staging?",
	}); code != http.StatusOK {
		t.Fatalf("ask ahead = %d %s", code, msg)
	}
	// Then a plain ask on step 0 carries the open ask-ahead into its note.
	if code, msg := move(t, h, key1, runID, map[string]string{
		"move": "ask",
		"note": "Which synthetic region should we test?",
	}); code != http.StatusOK {
		t.Fatalf("plain ask = %d %s", code, msg)
	}
	succeed(t, host, host.command(), `{}`)

	code, res := sqlPost(t, h, q(`SELECT ask_blocked_by, activity_waiting_on FROM workflow_runs WHERE id = `+sqlString(runID)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "money" || res.Rows[0][1] != "Zach" {
		t.Fatalf("workflow_runs = %d %+v, want ask_blocked_by=money activity_waiting_on=Zach", code, res.Rows)
	}
	page := get(t, h, "/workflows", nil).Body.String()
	if !strings.Contains(extractNeedsYouSection(t, page), runID) {
		t.Errorf("carried money ask missing from Needs you")
	}
	if n := countRunAskNotifications(t, d, runID); n < 1 {
		t.Errorf("workflow_ask notifications = %d, want >= 1", n)
	}
}

// TestBotOwnedRunOtherSurfaces (M2): workflow_graph_nodes, ownerInputRunsSQL ("What needs my
// input" guide), and status/step labels on /workflows and /workflow-runs/{id} all use the same
// owner decision (including fallbacks).
func TestBotOwnedRunOtherSurfaces(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn, _ := setupBotWithSession(t, h, key1, "surface-bot", "Surface Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

	runID := launchBotRun(t, h, key1, turn, wf, "Synthetic surfaces task", "idem-surfaces")
	succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
	if code, msg := move(t, h, key1, runID, map[string]string{"move": "ask", "note": "Need bot reply?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	succeed(t, host, host.command(), `{}`)

	// 1. Workflow map SQL view: state is waiting_bot (not ask/signoff).
	nodes := graphRows(t, h, `SELECT id::text AS id, state FROM workflow_graph_nodes WHERE id = `+sqlString(runID))
	if len(nodes) != 1 || nodes[0]["state"] != "waiting_bot" {
		t.Fatalf("workflow_graph_nodes while bot-handled = %+v, want state=waiting_bot", nodes)
	}

	// 2. "What needs my input" guide query excludes bot-handled run.
	ownerRuns := graphRows(t, h, ownerInputRunsSQL)
	for _, row := range ownerRuns {
		if row["id"] == runID {
			t.Fatalf("ownerInputRunsSQL included bot-handled run: %+v", row)
		}
	}

	// 3. Status label and step label on run page do NOT say "needs you" or "asking you".
	runPage := get(t, h, "/workflow-runs/"+runID, nil).Body.String()
	if strings.Contains(runPage, `>needs you<`) || strings.Contains(runPage, `>asking you<`) {
		t.Errorf("bot-handled run page still shows 'needs you' or 'asking you'")
	}
	if !strings.Contains(runPage, "waiting on Surface Bot") {
		t.Errorf("bot-handled run page does not show 'waiting on Surface Bot'")
	}

	// Pause the bot -> fallback triggers across all three surfaces!
	if rec := call(t, h, http.MethodPut, "/api/bots/surface-bot", `{"status":"paused"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("pause bot = %d %s", rec.Code, rec.Body)
	}

	nodes = graphRows(t, h, `SELECT id::text AS id, state FROM workflow_graph_nodes WHERE id = `+sqlString(runID))
	if len(nodes) != 1 || nodes[0]["state"] != "ask" {
		t.Fatalf("workflow_graph_nodes after fallback = %+v, want state=ask", nodes)
	}
	ownerRuns = graphRows(t, h, ownerInputRunsSQL)
	found := false
	for _, row := range ownerRuns {
		if row["id"] == runID {
			found = true
		}
	}
	if !found {
		t.Errorf("ownerInputRunsSQL missing run after fallback: %+v", ownerRuns)
	}
	runPage = get(t, h, "/workflow-runs/"+runID, nil).Body.String()
	if !strings.Contains(runPage, `>needs you<`) || !strings.Contains(runPage, `>asking you<`) {
		t.Errorf("fallback run page missing 'needs you' or 'asking you'")
	}
}

// TestBotOwnedRunSweepKeepsReportedWait: refreshing who bot-owned runs wait on (the periodic sweep,
// a bot's pause) leaves alone what a running run's orchestrator reported it waits on, which the
// stall watchdog and the wake of claim waiters read; and a run that waits on no one has no notice
// that its bot has not answered.
func TestBotOwnedRunSweepKeepsReportedWait(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn, _ := setupBotWithSession(t, h, key1, "sweep-bot", "Sweep Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")
	runID := launchBotRun(t, h, key1, turn, wf, "Synthetic sweep task", "idem-sweep")
	succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
	if code, msg := move(t, h, key1, runID, map[string]string{"move": "status", "now": "Waiting for review.", "waitingOn": "reviewer"}); code != http.StatusOK {
		t.Fatalf("status = %d %s", code, msg)
	}

	if err := h.(*testServer).srv.wf.ReconcileBotWaitFallbacks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := readActivityWaitingOn(t, d, runID); got != "reviewer" {
		t.Errorf("activity_waiting_on after the sweep = %q, want reviewer", got)
	}
	if rec := call(t, h, http.MethodPut, "/api/bots/sweep-bot", `{"status":"paused"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("pause bot = %d %s", rec.Code, rec.Body)
	}
	if got := readActivityWaitingOn(t, d, runID); got != "reviewer" {
		t.Errorf("activity_waiting_on after the bot's pause = %q, want reviewer", got)
	}
	code, res := sqlPost(t, h, q(`SELECT waiting_on, needs_owner, fallback_reason, fallback_notice FROM workflow_run_wait_status WHERE run_id = `+sqlString(runID)))
	if code != http.StatusOK || len(res.Rows) != 1 {
		t.Fatalf("workflow_run_wait_status = %d %+v", code, res.Rows)
	}
	if r := res.Rows[0]; r[0] != "reviewer" || r[1] != false || r[2] != "" || r[3] != "" {
		t.Errorf("running run's wait status = %+v, want reviewer, false and no fallback", r)
	}
}

// TestBotOwnedRunFailureDoesNotNotifyOwner: a failed run owned by a bot (and not escalated to the
// owner) does not record workflow_failed in notification_events or push to the owner; an
// owner-owned failed run does.
func TestBotOwnedRunFailureDoesNotNotifyOwner(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn, _ := setupBotWithSession(t, h, key1, "fail-bot", "Fail Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

	// 1. Bot-owned run fails -> no workflow_failed notification for the owner.
	botRun := launchBotRun(t, h, key1, turn, wf, "Synthetic bot-owned failing task", "idem-bot-fail")
	succeed(t, host, host.command(), `{"workspaceId":"w-orch-1","agentId":"orch-1"}`)
	if code, msg := move(t, h, key1, botRun, map[string]string{"move": "fail", "why": "synthetic test failure"}); code != http.StatusOK {
		t.Fatalf("fail bot-owned run = %d %s", code, msg)
	}
	takeStop(t, host)
	var botNotifs int
	if err := d.Owner.QueryRow(t.Context(),
		`SELECT count(*) FROM notification_events WHERE kind = 'workflow_failed' AND conversation_id = $1`,
		"workflow-"+botRun).Scan(&botNotifs); err != nil {
		t.Fatal(err)
	}
	if botNotifs != 0 {
		t.Fatalf("workflow_failed notifications for bot-owned run = %d, want 0", botNotifs)
	}

	// 2. Owner-owned run fails -> workflow_failed notification IS recorded for the owner.
	ownerRun := startRun(t, h, wf, "Synthetic owner failing task")
	succeed(t, host, host.command(), `{"workspaceId":"w-orch-2","agentId":"orch-2"}`)
	if code, msg := move(t, h, key1, ownerRun, map[string]string{"move": "fail", "why": "synthetic owner failure"}); code != http.StatusOK {
		t.Fatalf("fail owner-owned run = %d %s", code, msg)
	}
	var ownerNotifs int
	if err := d.Owner.QueryRow(t.Context(),
		`SELECT count(*) FROM notification_events WHERE kind = 'workflow_failed' AND conversation_id = $1`,
		"workflow-"+ownerRun).Scan(&ownerNotifs); err != nil {
		t.Fatal(err)
	}
	if ownerNotifs != 1 {
		t.Fatalf("workflow_failed notifications for owner-owned run = %d, want 1", ownerNotifs)
	}
}

// TestBotAndAgentCancelOwnRuns verifies that a bot (with launch on its session) can cancel runs it
// owns and an agent (with launch on its live token) can cancel runs its token started, with a
// reason, ending as canceled with who+why and no notice, while nobody can cancel another's or the
// owner's runs and tokens without launch are refused.
func TestBotAndAgentCancelOwnRuns(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")

	// Bot A has launch; Bot B has launch; Bot C has only approve,deny,input (no launch).
	_, turnA, _ := setupBotWithSession(t, h, key1, "cancel-bot-a", "Cancel Bot A", wf, []string{"approve", "deny", "input", "launch"}, "7d")
	_, turnB, _ := setupBotWithSession(t, h, key1, "cancel-bot-b", "Cancel Bot B", wf, []string{"approve", "deny", "input", "launch"}, "7d")
	_, turnC, _ := setupBotWithSession(t, h, key1, "cancel-bot-c", "Cancel Bot C", wf, []string{"approve", "deny", "input"}, "7d")

	// Bot A launches a run and parks it at sign-off (or running).
	botARun := launchBotRun(t, h, key1, turnA, wf, "Synthetic bot A task", "idem-cancel-a")
	succeed(t, host, host.command(), `{"workspaceId":"w-bot-a","agentId":"orch-bot-a"}`)
	// Owner launches a run.
	ownerRun := startRun(t, h, wf, "Synthetic owner task")
	succeed(t, host, host.command(), `{"workspaceId":"w-owner","agentId":"orch-owner"}`)

	// A supplied drop needs a reason.
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turnA+"/runs/"+botARun+"/cancel", `{"dropped_because":"   "}`, hostJSON(key1)); rec.Code != http.StatusBadRequest {
		t.Fatalf("blank reason cancel = %d %s, want 400", rec.Code, rec.Body.String())
	}
	// Bot B cannot cancel Bot A's run -> 403.
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turnB+"/runs/"+botARun+"/cancel", `{"text":"Not mine"}`, hostJSON(key1)); rec.Code != http.StatusForbidden {
		t.Fatalf("bot B cancel bot A run = %d %s, want 403", rec.Code, rec.Body.String())
	}
	// Bot A cannot cancel owner's run -> 403.
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turnA+"/runs/"+ownerRun+"/cancel", `{"text":"Stopping owner run"}`, hostJSON(key1)); rec.Code != http.StatusForbidden {
		t.Fatalf("bot A cancel owner run = %d %s, want 403", rec.Code, rec.Body.String())
	}
	// Bot C (no launch) cannot cancel even if it owns a run -> 403.
	var botCID string
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text FROM bots WHERE slug = 'cancel-bot-c'`).Scan(&botCID); err != nil {
		t.Fatal(err)
	}
	botCRun := startRun(t, h, wf, "Synthetic bot C task")
	succeed(t, host, host.command(), `{"workspaceId":"w-bot-c","agentId":"orch-bot-c"}`)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET owner_bot_id = $2, owner_bot_slug = 'cancel-bot-c' WHERE id = $1`, botCRun, botCID); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turnC+"/runs/"+botCRun+"/cancel", `{"text":"Stopping without launch"}`, hostJSON(key1)); rec.Code != http.StatusForbidden {
		t.Fatalf("bot C without launch cancel = %d %s, want 403", rec.Code, rec.Body.String())
	}

	// Bot A cancels its own run with a reason -> 200, status canceled, cancel event has who+why, no notice.
	reasonA := "Superseded by newer synthetic plan"
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turnA+"/runs/"+botARun+"/cancel", `{"text":"`+reasonA+`"}`, hostJSON(key1))
	if rec.Code != http.StatusOK {
		t.Fatalf("bot A cancel own run = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var status, evText, evActor, evTok string
	if err := d.Owner.QueryRow(t.Context(), `SELECT status FROM workflow_runs WHERE id = $1`, botARun).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "canceled" {
		t.Fatalf("bot A run status = %q, want canceled", status)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT text, actor_agent_id, coalesce(agent_token_id::text, '') FROM workflow_run_events WHERE run_id = $1 AND kind = 'cancel' ORDER BY id DESC LIMIT 1`, botARun).Scan(&evText, &evActor, &evTok); err != nil {
		t.Fatal(err)
	}
	if evText != reasonA || evActor != "bot:cancel-bot-a" || evTok == "" {
		t.Fatalf("cancel event = text=%q actor=%q tok=%q", evText, evActor, evTok)
	}
	var notifs int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM notification_events WHERE conversation_id = $1`, "workflow-"+botARun).Scan(&notifs); err != nil {
		t.Fatal(err)
	}
	if notifs != 0 {
		t.Fatalf("notifications for bot-canceled run = %d, want 0", notifs)
	}
	// Already canceled -> 409.
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turnA+"/runs/"+botARun+"/cancel", `{"text":"Again"}`, hostJSON(key1)); rec.Code != http.StatusConflict {
		t.Fatalf("repeat cancel = %d %s, want 409", rec.Code, rec.Body.String())
	}
	// Run page renders the bot's display name and reason, with raw IDs in a tooltip.
	page := get(t, h, "/workflow-runs/"+botARun, nil).Body.String()
	wantSpan := `Canceled by <span title="bot:cancel-bot-a · token ` + short(evTok) + `">Cancel Bot A</span>: ` + reasonA
	if !strings.Contains(page, wantSpan) {
		t.Errorf("run page missing human-readable bot cancel span %q", wantSpan)
	}

	// Agent approval token with launch: launches its own run, can cancel it, cannot cancel owner's or bot's.
	askRec := call(t, anon(h), http.MethodPost, "/api/agent-tokens",
		`{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch","input"],"ttl":"1h","reason":"synthetic agent launch"}`, hostJSON(key1))
	if askRec.Code != http.StatusCreated {
		t.Fatalf("request agent token = %d %s", askRec.Code, askRec.Body.String())
	}
	var asked struct {
		ID          string `json:"id"`
		ClaimSecret string `json:"claimSecret"`
	}
	if err := json.Unmarshal(askRec.Body.Bytes(), &asked); err != nil {
		t.Fatal(err)
	}
	if r := call(t, h, http.MethodPost, "/api/agent-tokens/"+asked.ID+"/approve", `{}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("approve agent token = %d %s", r.Code, r.Body.String())
	}
	claimRec := call(t, anon(h), http.MethodPost, "/api/agent-tokens/"+asked.ID+"/claim", `{"claimSecret":"`+asked.ClaimSecret+`"}`, hostJSON(key1))
	if claimRec.Code != http.StatusOK {
		t.Fatalf("claim agent token = %d %s", claimRec.Code, claimRec.Body.String())
	}
	var claimed struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(claimRec.Body.Bytes(), &claimed); err != nil {
		t.Fatal(err)
	}
	agentHdr := map[string]string{"Authorization": "Bearer " + claimed.Token, "Content-Type": "application/json", "X-Paseo-Agent-Id": "agent-synth-1"}

	launchHdr := map[string]string{"Authorization": "Bearer " + claimed.Token, "Content-Type": "application/json", "X-Paseo-Agent-Id": "agent-synth-1", "Idempotency-Key": "idem-agent-cancel-1"}
	launchRec := call(t, anon(h), http.MethodPost, "/api/agent-token/workflows/"+wf+"/runs", `{"input":"Synthetic agent run","repo":"/w/app"}`, launchHdr)
	if launchRec.Code != http.StatusCreated {
		t.Fatalf("agent launch = %d %s", launchRec.Code, launchRec.Body.String())
	}
	var launched struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal(launchRec.Body.Bytes(), &launched); err != nil {
		t.Fatal(err)
	}
	succeed(t, host, host.command(), `{"workspaceId":"w-agent","agentId":"orch-agent"}`)

	// Agent cannot cancel owner's run or Bot C's run -> 403.
	if r := call(t, anon(h), http.MethodPost, "/api/agent-token/runs/"+ownerRun+"/cancel", `{"text":"Nope"}`, agentHdr); r.Code != http.StatusForbidden {
		t.Fatalf("agent cancel owner run = %d %s, want 403", r.Code, r.Body.String())
	}
	if r := call(t, anon(h), http.MethodPost, "/api/agent-token/runs/"+botCRun+"/cancel", `{"text":"Nope"}`, agentHdr); r.Code != http.StatusForbidden {
		t.Fatalf("agent cancel bot run = %d %s, want 403", r.Code, r.Body.String())
	}

	// Agent cancels its own launched run with a reason -> 200, status canceled, who+why recorded, no notice.
	reasonAgent := "No longer needed after synthetic check"
	cancelRec := call(t, anon(h), http.MethodPost, "/api/agent-token/runs/"+launched.RunID+"/cancel", `{"text":"`+reasonAgent+`"}`, agentHdr)
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("agent cancel own run = %d %s, want 200", cancelRec.Code, cancelRec.Body.String())
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT status FROM workflow_runs WHERE id = $1`, launched.RunID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "canceled" {
		t.Fatalf("agent run status = %q, want canceled", status)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT text, actor_agent_id, coalesce(agent_token_id::text, '') FROM workflow_run_events WHERE run_id = $1 AND kind = 'cancel' ORDER BY id DESC LIMIT 1`, launched.RunID).Scan(&evText, &evActor, &evTok); err != nil {
		t.Fatal(err)
	}
	if evText != reasonAgent || evActor != "agent-synth-1" || evTok != asked.ID {
		t.Fatalf("agent cancel event = text=%q actor=%q tok=%q", evText, evActor, evTok)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM notification_events WHERE conversation_id = $1`, "workflow-"+launched.RunID).Scan(&notifs); err != nil {
		t.Fatal(err)
	}
	if notifs != 0 {
		t.Fatalf("notifications for agent-canceled run = %d, want 0", notifs)
	}
	// Run page renders the agent's title when known, with raw IDs in the tooltip.
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agents (host, id, workspace_id, title, provider, model, status, created_at, updated_at)
		SELECT 'host-1', 'agent-synth-1', id, 'Release Planner', 'claude', 'claude-opus-5-5', 'running', now(), now()
		FROM workspaces WHERE host = 'host-1' LIMIT 1
		ON CONFLICT (host, id) DO UPDATE SET title = EXCLUDED.title`); err != nil {
		t.Fatal(err)
	}
	agentPage := get(t, h, "/workflow-runs/"+launched.RunID, nil).Body.String()
	wantAgentSpan := `Canceled by <span title="agent-synth-1 · token ` + short(asked.ID) + `">Release Planner</span>: ` + reasonAgent
	if !strings.Contains(agentPage, wantAgentSpan) {
		t.Errorf("run page missing human-readable agent cancel span %q", wantAgentSpan)
	}
}

// TestRetryTurnWithResumePermission checks that POST /api/bots/{id}/turns/{tid}/retry with
// {"resume": true} refuses agent tokens lacking bot_edit (403, leaving the bot paused and no retry
// queued) while allowing the owner and a token with bot_edit + input/launch.
func TestRetryTurnWithResumePermission(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")

	// Create a bot, post a message, fail its turn, and pause the bot.
	bRec := call(t, h, http.MethodPost, "/api/bots",
		`{"slug":"resume-perm-bot","name":"Resume Perm Bot","role":"Test","host":"host-1","provider":"claude","model":"claude-opus-5-5"}`, sameOriginFetch)
	if bRec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", bRec.Code, bRec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(bRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	mRec := call(t, h, http.MethodPost, "/api/bots/"+created.ID+"/messages", `{"text":"Synthetic check"}`, sameOriginFetch)
	if mRec.Code != http.StatusCreated {
		t.Fatalf("post message = %d %s", mRec.Code, mRec.Body.String())
	}
	var msg struct {
		TurnID string `json:"turnId"`
	}
	if err := json.Unmarshal(mRec.Body.Bytes(), &msg); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = 'synthetic fail', finished_at = now() WHERE id = $1`, msg.TurnID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE bots SET status = 'paused' WHERE id = $1`, created.ID); err != nil {
		t.Fatal(err)
	}

	mintToken := func(actions string) string {
		t.Helper()
		ask := call(t, anon(h), http.MethodPost, "/api/agent-tokens",
			`{"scope":"all","actions":`+actions+`,"ttl":"1h","reason":"synthetic resume test"}`, hostJSON(key1))
		if ask.Code != http.StatusCreated {
			t.Fatalf("request token = %d %s", ask.Code, ask.Body.String())
		}
		var a struct {
			ID          string `json:"id"`
			ClaimSecret string `json:"claimSecret"`
		}
		if err := json.Unmarshal(ask.Body.Bytes(), &a); err != nil {
			t.Fatal(err)
		}
		if r := call(t, h, http.MethodPost, "/api/agent-tokens/"+a.ID+"/approve", `{}`, sameOriginFetch); r.Code != http.StatusOK {
			t.Fatalf("approve token = %d %s", r.Code, r.Body.String())
		}
		cl := call(t, anon(h), http.MethodPost, "/api/agent-tokens/"+a.ID+"/claim", `{"claimSecret":"`+a.ClaimSecret+`"}`, hostJSON(key1))
		if cl.Code != http.StatusOK {
			t.Fatalf("claim token = %d %s", cl.Code, cl.Body.String())
		}
		var c struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(cl.Body.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		return c.Token
	}

	// Token with only input (no bot_edit) -> 403, bot stays paused, no retry queued.
	inputOnly := mintToken(`["input"]`)
	rec := call(t, anon(h), http.MethodPost, "/api/bots/"+created.ID+"/turns/"+msg.TurnID+"/retry",
		`{"resume":true}`, map[string]string{"Authorization": "Bearer " + inputOnly, "Content-Type": "application/json", "X-Paseo-Agent-Id": "agent-1"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("input-only token resume+retry = %d %s, want 403", rec.Code, rec.Body.String())
	}
	var st string
	var turns int
	if err := d.Owner.QueryRow(t.Context(), `SELECT status FROM bots WHERE id = $1`, created.ID).Scan(&st); err != nil || st != "paused" {
		t.Fatalf("bot status after refused resume = %q (%v), want paused", st, err)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM bot_turns WHERE bot_id = $1`, created.ID).Scan(&turns); err != nil || turns != 1 {
		t.Fatalf("turns after refused resume = %d (%v), want 1", turns, err)
	}

	// Token with input + bot_edit -> 200, bot becomes active, retry queued.
	withEdit := mintToken(`["input","bot_edit"]`)
	rec = call(t, anon(h), http.MethodPost, "/api/bots/"+created.ID+"/turns/"+msg.TurnID+"/retry",
		`{"resume":true}`, map[string]string{"Authorization": "Bearer " + withEdit, "Content-Type": "application/json", "X-Paseo-Agent-Id": "agent-1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("bot_edit token resume+retry = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT status FROM bots WHERE id = $1`, created.ID).Scan(&st); err != nil || st != "active" {
		t.Fatalf("bot status after allowed resume = %q (%v), want active", st, err)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM bot_turns WHERE bot_id = $1`, created.ID).Scan(&turns); err != nil || turns != 2 {
		t.Fatalf("turns after allowed resume = %d (%v), want 2", turns, err)
	}

	// The resume, but not the retry, is a change on the proposal record, and can be undone.
	var prop, was, is string
	if err := d.Owner.QueryRow(t.Context(), `SELECT p.id::text, p.before_state->>'status', p.after_state->>'status' FROM workflow_proposals p
		JOIN audit u ON u.action = 'grant.use' AND u.request_id = p.id AND u.permission = 'bot_update'
		WHERE p.bot_id = $1 AND p.operation = 'bot_update' AND p.auto_approved_action = 'bot_edit'`, created.ID).Scan(&prop, &was, &is); err != nil || was != "paused" || is != "active" {
		t.Fatalf("record of the resume = %q to %q (%v), want paused to active", was, is, err)
	}
	if r := call(t, h, http.MethodPost, "/api/workflow-proposals/"+prop+"/undo", `{}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("undo = %d %s", r.Code, r.Body.String())
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT status FROM bots WHERE id = $1`, created.ID).Scan(&st); err != nil || st != "paused" {
		t.Fatalf("bot status after undo = %q (%v), want paused", st, err)
	}
}

// TestReplyToRunRejectsStaleAskEventID verifies that POST /api/workflow-runs/{id}/reply with
// askEventId refuses (409) when the run has moved on to a newer ask, while accepting the matching
// askEventId or an omitted askEventId (as the run's own page sends).
func TestReplyToRunRejectsStaleAskEventID(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")

	runID := startRun(t, h, wf, "Synthetic stale-ask test")
	succeed(t, host, host.command(), `{"workspaceId":"w-stale","agentId":"orch-stale"}`)

	// First ask.
	if code, msg := move(t, h, key1, runID, map[string]string{"move": "ask", "note": "First synthetic question?"}); code != http.StatusOK {
		t.Fatalf("first ask = %d %s", code, msg)
	}
	succeed(t, host, host.command(), `{}`)
	var ask1 int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT max(id) FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, runID).Scan(&ask1); err != nil || ask1 == 0 {
		t.Fatalf("ask1 = %d (%v)", ask1, err)
	}

	// Answered elsewhere (omitting askEventId), then the run asks a second question.
	if r := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply", `{"text":"First answer"}`, sameOriginFetch); r.Code != http.StatusNoContent {
		t.Fatalf("first reply = %d %s", r.Code, r.Body.String())
	}
	succeed(t, host, host.command(), `{}`)
	if code, msg := move(t, h, key1, runID, map[string]string{"move": "ask", "note": "Second synthetic question?"}); code != http.StatusOK {
		t.Fatalf("second ask = %d %s", code, msg)
	}
	succeed(t, host, host.command(), `{}`)
	var ask2 int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT max(id) FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, runID).Scan(&ask2); err != nil || ask2 <= ask1 {
		t.Fatalf("ask2 = %d (ask1=%d, %v)", ask2, ask1, err)
	}

	// Submitting an answer bound to stale ask1 -> 409 with the plain sentence, leaving ask2 waiting.
	staleRec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply",
		fmt.Sprintf(`{"text":"Late answer to ask 1","askEventId":%d}`, ask1), sameOriginFetch)
	if staleRec.Code != http.StatusConflict || !strings.Contains(staleRec.Body.String(), "This question was answered. Here is the new one.") {
		t.Fatalf("stale ask reply = %d %s, want 409 with plain message", staleRec.Code, staleRec.Body.String())
	}
	var st string
	if err := d.Owner.QueryRow(t.Context(), `SELECT status FROM workflow_runs WHERE id = $1`, runID).Scan(&st); err != nil || st != "waiting" {
		t.Fatalf("run status after stale reply = %q (%v), want waiting", st, err)
	}

	// Submitting an answer bound to current ask2 -> 204.
	okRec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply",
		fmt.Sprintf(`{"text":"Answer to ask 2","askEventId":%d}`, ask2), sameOriginFetch)
	if okRec.Code != http.StatusNoContent {
		t.Fatalf("matching ask2 reply = %d %s, want 204", okRec.Code, okRec.Body.String())
	}
}
