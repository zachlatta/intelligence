package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestCredentialAskCreatesPendingCredentialSlot(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	hostKey, runID := setupRunningWorkflow(t, h, d)

	code, msg := moveAny(t, h, hostKey, runID, workflow.Move{
		Move:      "ask",
		Note:      "Need the staging login to continue.",
		BlockedBy: "credential",
	})
	if code != http.StatusOK {
		t.Fatalf("ask --blocked-by credential = %d %s", code, msg)
	}

	var name, purpose, status string
	err := d.Owner.QueryRow(context.Background(),
		`SELECT name, purpose, status FROM workflow_run_secrets WHERE run_id = $1`, runID).
		Scan(&name, &purpose, &status)
	if err != nil {
		t.Fatalf("expected a pending Credential secret slot, query failed: %v", err)
	}
	if name != "Credential" {
		t.Errorf("secret name = %q, want %q", name, "Credential")
	}
	if purpose != "Paste any password, code or secret link here, not in the reply" {
		t.Errorf("secret purpose = %q, want %q", purpose, "Paste any password, code or secret link here, not in the reply")
	}
	if status != "pending" {
		t.Errorf("secret status = %q, want pending", status)
	}

	// Run page shows the password field for Credential.
	page := call(t, h, http.MethodGet, "/workflow-runs/"+runID, "", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("run page = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{`type="password"`, "Credential", "Paste any password, code or secret link here, not in the reply"} {
		if !strings.Contains(body, want) {
			t.Errorf("run page missing %q", want)
		}
	}

	// Blank stays allowed: a plain reply dismisses the optional slot.
	rep := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply", `{"text":"Skip staging for now."}`, nil)
	if rep.Code != http.StatusNoContent {
		t.Fatalf("plain reply with blank Credential slot = %d %s", rep.Code, rep.Body.String())
	}
	if err := d.Owner.QueryRow(context.Background(),
		`SELECT status FROM workflow_run_secrets WHERE run_id = $1`, runID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "dismissed" {
		t.Errorf("after plain reply, status = %q, want dismissed", status)
	}
}

func TestPlainReplyWithSecretURLIsStoredEncryptedAndRedacted(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	hostKey, runID := setupRunningWorkflow(t, h, d)

	code, msg := moveAny(t, h, hostKey, runID, workflow.Move{
		Move: "ask",
		Note: "Can you share the one-time link for this account?",
	})
	if code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}

	secretURL := "https://share.1password.com/s#TestOneTimeShareLinkAbCdEf123456"
	body, _ := json.Marshal(map[string]any{"text": secretURL})
	rep := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply", string(body), nil)
	if rep.Code != http.StatusNoContent {
		t.Fatalf("plain reply with secret URL = %d %s", rep.Code, rep.Body.String())
	}

	// Raw secret URL must never appear in events, commands, run state, or secret metadata.
	assertNoLeak(t, d, runID, nil, secretURL)

	// Reply event is redacted.
	var replyText string
	if err := d.Owner.QueryRow(context.Background(),
		`SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'reply' ORDER BY id DESC LIMIT 1`, runID).
		Scan(&replyText); err != nil {
		t.Fatal(err)
	}
	if replyText != "secret stored as Credential" {
		t.Errorf("reply event text = %q, want %q", replyText, "secret stored as Credential")
	}

	// Secret is stored encrypted as "Credential" and fetchable by the run's host.
	fCode, fVal, fMsg := fetchSecretAs(t, h, hostKey, runID, "Credential")
	if fCode != http.StatusOK {
		t.Fatalf("fetch Credential = %d %s", fCode, fMsg)
	}
	if fVal != secretURL {
		t.Errorf("fetched Credential = %q, want %q", fVal, secretURL)
	}

	// Orchestrator message tells how to fetch Credential without leaking the raw secret.
	var cmdArgs string
	if err := d.Owner.QueryRow(context.Background(),
		`SELECT args::text FROM commands WHERE kind = 'send_message' ORDER BY id DESC LIMIT 1`).
		Scan(&cmdArgs); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cmdArgs, secretURL) {
		t.Fatalf("orchestrator command leaked raw secret URL")
	}
	for _, want := range []string{"Credential", "intelligence secret env", "intelligence secret get --to-file"} {
		if !strings.Contains(cmdArgs, want) {
			t.Errorf("orchestrator command missing %q: %s", want, cmdArgs)
		}
	}
}

func TestPlainReplyOrdinaryTextIsUntouched(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	hostKey, runID := setupRunningWorkflow(t, h, d)

	code, msg := moveAny(t, h, hostKey, runID, workflow.Move{
		Move: "ask",
		Note: "Should we roll this out to all hosts today?",
	})
	if code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}

	ordinary := "Looks good, go ahead and deploy to staging."
	body, _ := json.Marshal(map[string]any{"text": ordinary})
	rep := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply", string(body), nil)
	if rep.Code != http.StatusNoContent {
		t.Fatalf("ordinary reply = %d %s", rep.Code, rep.Body.String())
	}

	var replyText string
	if err := d.Owner.QueryRow(context.Background(),
		`SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'reply' ORDER BY id DESC LIMIT 1`, runID).
		Scan(&replyText); err != nil {
		t.Fatal(err)
	}
	if replyText != ordinary {
		t.Errorf("reply event text = %q, want %q", replyText, ordinary)
	}

	var secretCount int
	if err := d.Owner.QueryRow(context.Background(),
		`SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1`, runID).Scan(&secretCount); err != nil {
		t.Fatal(err)
	}
	if secretCount != 0 {
		t.Errorf("secret count = %d, want 0", secretCount)
	}
}

func TestCredentialAskNoteHeuristicAndNoDuplicateWithExplicitSecret(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	hostKey, runID := setupRunningWorkflow(t, h, d)

	// Note mentioning a sign-in code without --blocked-by or --secret gets a pending Credential slot.
	code, msg := moveAny(t, h, hostKey, runID, workflow.Move{
		Move: "ask",
		Note: "Please share the sign-in code so I can finish verifying.",
	})
	if code != http.StatusOK {
		t.Fatalf("ask with credential note = %d %s", code, msg)
	}
	var count int
	if err := d.Owner.QueryRow(context.Background(),
		`SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND name = 'Credential' AND status = 'pending'`, runID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("pending Credential slots = %d, want 1", count)
	}

	// Dismiss via plain reply, then ask again with an explicit --secret AND --blocked-by credential.
	rep := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply", `{"text":"Try again later."}`, nil)
	if rep.Code != http.StatusNoContent {
		t.Fatalf("plain reply = %d %s", rep.Code, rep.Body.String())
	}

	code, msg = moveAny(t, h, hostKey, runID, workflow.Move{
		Move:      "ask",
		Note:      "Please provide the Stripe API key.",
		BlockedBy: "credential",
		Secrets:   []workflow.SecretRequest{{Name: "Stripe API key", Purpose: "Run billing check"}},
	})
	if code != http.StatusOK {
		t.Fatalf("ask with explicit --secret = %d %s", code, msg)
	}

	// Only the explicit slot should be pending — no extra Credential slot added.
	rows, err := d.Owner.Query(context.Background(),
		`SELECT name FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending' ORDER BY position`, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	if len(names) != 1 || names[0] != "Stripe API key" {
		t.Errorf("pending secret names = %v, want [Stripe API key]", names)
	}
}

func TestPlainReplyWithSecretReusesPendingCredentialSlot(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	hostKey, runID := setupRunningWorkflow(t, h, d)

	code, msg := moveAny(t, h, hostKey, runID, workflow.Move{
		Move:      "ask",
		Note:      "Need a fresh gateway token for host-1.",
		BlockedBy: "credential",
	})
	if code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}

	// Zach pastes an igt_ token into the plain reply box instead of the password field.
	tok := "igt_TestGatewayToken1234567890abcdef"
	body, _ := json.Marshal(map[string]any{"text": tok})
	rep := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply", string(body), nil)
	if rep.Code != http.StatusNoContent {
		t.Fatalf("plain reply with token = %d %s", rep.Code, rep.Body.String())
	}

	assertNoLeak(t, d, runID, nil, tok)

	// Reused the existing Credential row (still only 1 row, status='stored', not dismissed).
	var total, stored int
	if err := d.Owner.QueryRow(context.Background(),
		`SELECT count(*), count(*) FILTER (WHERE status = 'stored' AND name = 'Credential') FROM workflow_run_secrets WHERE run_id = $1`, runID).
		Scan(&total, &stored); err != nil {
		t.Fatal(err)
	}
	if total != 1 || stored != 1 {
		t.Errorf("workflow_run_secrets total=%d stored=%d, want 1 and 1", total, stored)
	}

	// Fetch returns the exact token.
	fCode, fVal, fMsg := fetchSecretAs(t, h, hostKey, runID, "Credential")
	if fCode != http.StatusOK || fVal != tok {
		t.Fatalf("fetch Credential = (%d, %q, %q), want (200, %q)", fCode, fVal, fMsg, tok)
	}

	// Orchestrator message must NOT say Credential was dismissed.
	var cmdArgs string
	if err := d.Owner.QueryRow(context.Background(),
		`SELECT args::text FROM commands WHERE kind = 'send_message' ORDER BY id DESC LIMIT 1`).
		Scan(&cmdArgs); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cmdArgs, "were dismissed") {
		t.Errorf("orchestrator command unexpectedly claimed Credential was dismissed: %s", cmdArgs)
	}
}

func TestPlainReplyWithHighEntropyWordIsRedacted(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	hostKey, runID := setupRunningWorkflow(t, h, d)

	code, msg := moveAny(t, h, hostKey, runID, workflow.Move{
		Move: "ask",
		Note: "Ready for the next step.",
	})
	if code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}

	secretWord := "9fK2mP8xQ4vL7nR1wT6yB3cZ"
	body, _ := json.Marshal(map[string]any{"text": secretWord})
	rep := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply", string(body), nil)
	if rep.Code != http.StatusNoContent {
		t.Fatalf("plain reply with high-entropy word = %d %s", rep.Code, rep.Body.String())
	}

	assertNoLeak(t, d, runID, nil, secretWord)

	fCode, fVal, fMsg := fetchSecretAs(t, h, hostKey, runID, "Credential")
	if fCode != http.StatusOK || fVal != secretWord {
		t.Fatalf("fetch Credential = (%d, %q, %q), want (200, %q)", fCode, fVal, fMsg, secretWord)
	}
}

func TestInferredCredentialSlotDoesNotBlockBotSignoffApproval(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		note string
	}{
		{
			name: "intelligence_password_description",
			note: "Submissions require your Intelligence password. Ready to approve and land?",
		},
		{
			name: "smart_plug_vault_password_description",
			note: "The desk smart plug now requires a vault password without rebooting or losing power. Ready to ship?",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !workflow.AskNeedsCredentialSlot("", tc.note) {
				t.Fatalf("test precondition failed: AskNeedsCredentialSlot(%q) = false", tc.note)
			}
			h, d := dbServerWithSecrets(t, testSecretBox(t))
			host := sendReport(t, h, wfReport())
			key1 := keyOf(t, h, "host-1")
			wf := agentTokenSignoffWorkflow(t, h, "/w/app")
			_, turn, _ := setupBotWithSession(t, h, key1, "review-bot", "Review Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")
			_, token := mintMCP(t, h)

			runID := launchBotRun(t, h, key1, turn, wf, "Synthetic signoff wording task", "idem-"+tc.name)
			succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
			if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
				t.Fatalf("next = %d %s", code, msg)
			}
			if code, msg := moveAny(t, h, key1, runID, workflow.Move{Move: "ask", Note: tc.note}); code != http.StatusOK {
				t.Fatalf("ask = %d %s", code, msg)
			}
			succeed(t, host, host.command(), `{}`)

			// ask_blocked_by must NOT be "credential".
			var askBlockedBy string
			if err := d.Owner.QueryRow(t.Context(), `SELECT ask_blocked_by FROM workflow_runs WHERE id = $1`, runID).Scan(&askBlockedBy); err != nil {
				t.Fatal(err)
			}
			if askBlockedBy != "" {
				t.Errorf("ask_blocked_by = %q, want empty", askBlockedBy)
			}

			// Wait status stays owned by the bot, not escalated to Zach.
			code, res := sqlPost(t, h, q(`SELECT escalated, needs_owner, waiting_on FROM workflow_run_wait_status WHERE run_id = `+sqlString(runID)))
			if code != http.StatusOK || len(res.Rows) != 1 {
				t.Fatalf("workflow_run_wait_status = %d %+v", code, res.Rows)
			}
			if res.Rows[0][0] != false || res.Rows[0][1] != false || res.Rows[0][2] != "Review Bot" {
				t.Errorf("workflow_run_wait_status = %+v, want [false, false, Review Bot]", res.Rows[0])
			}
			if got := readActivityWaitingOn(t, d, runID); got != "Review Bot" {
				t.Errorf("activity_waiting_on = %q, want Review Bot", got)
			}
			if n := countRunAskNotifications(t, d, runID); n != 0 {
				t.Errorf("workflow_ask notifications = %d, want 0", n)
			}
			page := get(t, h, "/workflows", nil).Body.String()
			if strings.Contains(extractNeedsYouSection(t, page), runID) {
				t.Errorf("bot-owned run with guessed Credential slot appeared in Zach's Needs you")
			}

			// Workflow map shows waiting_bot, not secret.
			nodes := graphRows(t, h, `SELECT state, ask_kind FROM workflow_graph_nodes WHERE id = `+sqlString(runID))
			if len(nodes) != 1 || nodes[0]["state"] != "waiting_bot" {
				t.Errorf("workflow_graph_nodes = %+v, want state=waiting_bot", nodes)
			}

			// show_signoff must NOT list the guessed Credential slot in secretsPending.
			shown := showSignoff(t, h, token, runID)
			if len(shown.SecretsPending) != 0 {
				t.Errorf("show_signoff.secretsPending = %v, want empty", shown.SecretsPending)
			}

			// The optional Credential slot is still present for the browser UI.
			var pendingCount int
			if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND name = 'Credential' AND status = 'pending'`, runID).Scan(&pendingCount); err != nil {
				t.Fatal(err)
			}
			if pendingCount != 1 {
				t.Errorf("pending optional Credential slots = %d, want 1", pendingCount)
			}

			// The owning bot can approve without 409.
			rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/approve", `{"text":"Looks good, approved."}`, hostJSON(key1))
			if rec.Code != http.StatusOK {
				t.Fatalf("bot approve = %d %s, want 200", rec.Code, rec.Body.String())
			}

			// Unused guessed slot is cleanly dismissed with no bogus secrets_dismissed noise.
			if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending'`, runID).Scan(&pendingCount); err != nil {
				t.Fatal(err)
			}
			if pendingCount != 0 {
				t.Errorf("pending secrets after bot approve = %d, want 0", pendingCount)
			}
			var dismissedEvents int
			if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'secrets_dismissed'`, runID).Scan(&dismissedEvents); err != nil {
				t.Fatal(err)
			}
			if dismissedEvents != 0 {
				t.Errorf("secrets_dismissed events = %d, want 0", dismissedEvents)
			}
			var cmdArgs string
			if err := d.Owner.QueryRow(t.Context(), `SELECT args::text FROM commands WHERE kind = 'send_message' ORDER BY id DESC LIMIT 1`).Scan(&cmdArgs); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(cmdArgs, "were dismissed") {
				t.Errorf("orchestrator command unexpectedly claimed guessed Credential slot was dismissed: %s", cmdArgs)
			}
		})
	}
}

func TestExplicitSecretAndBlockedByCredentialStillRefuseBotApproval(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		move       workflow.Move
		wantSecret string
	}{
		{
			name: "explicit_secret",
			move: workflow.Move{
				Move:    "ask",
				Note:    "Need the deploy token to sign off and publish.",
				Secrets: []workflow.SecretRequest{{Name: "Deploy token", Purpose: "Publish the release"}},
			},
			wantSecret: "Deploy token",
		},
		{
			name: "blocked_by_credential",
			move: workflow.Move{
				Move:      "ask",
				Note:      "Blocked on a staging login before landing.",
				BlockedBy: "credential",
			},
			wantSecret: "Credential",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServerWithSecrets(t, testSecretBox(t))
			host := sendReport(t, h, wfReport())
			key1 := keyOf(t, h, "host-1")
			wf := agentTokenSignoffWorkflow(t, h, "/w/app")
			_, turn, _ := setupBotWithSession(t, h, key1, "sec-bot", "Sec Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")
			_, token := mintMCP(t, h)

			runID := launchBotRun(t, h, key1, turn, wf, "Synthetic credential task", "idem-"+tc.name)
			succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
			if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
				t.Fatalf("next = %d %s", code, msg)
			}
			if code, msg := moveAny(t, h, key1, runID, tc.move); code != http.StatusOK {
				t.Fatalf("ask = %d %s", code, msg)
			}
			succeed(t, host, host.command(), `{}`)

			var askBlockedBy string
			if err := d.Owner.QueryRow(t.Context(), `SELECT ask_blocked_by FROM workflow_runs WHERE id = $1`, runID).Scan(&askBlockedBy); err != nil {
				t.Fatal(err)
			}
			if askBlockedBy != "credential" {
				t.Errorf("ask_blocked_by = %q, want credential", askBlockedBy)
			}

			code, res := sqlPost(t, h, q(`SELECT escalated, needs_owner, waiting_on FROM workflow_run_wait_status WHERE run_id = `+sqlString(runID)))
			if code != http.StatusOK || len(res.Rows) != 1 {
				t.Fatalf("workflow_run_wait_status = %d %+v", code, res.Rows)
			}
			if res.Rows[0][0] != true || res.Rows[0][1] != true || res.Rows[0][2] != "Zach" {
				t.Errorf("workflow_run_wait_status = %+v, want [true, true, Zach]", res.Rows[0])
			}
			if got := readActivityWaitingOn(t, d, runID); got != "Zach" {
				t.Errorf("activity_waiting_on = %q, want Zach", got)
			}
			page := get(t, h, "/workflows", nil).Body.String()
			if !strings.Contains(extractNeedsYouSection(t, page), runID) {
				t.Errorf("explicit credential ask missing from Zach's Needs you")
			}

			shown := showSignoff(t, h, token, runID)
			if len(shown.SecretsPending) != 1 || shown.SecretsPending[0] != tc.wantSecret {
				t.Errorf("show_signoff.secretsPending = %v, want [%s]", shown.SecretsPending, tc.wantSecret)
			}

			// Bot approval MUST be refused with 409.
			rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/approve", `{"text":"Approving"}`, hostJSON(key1))
			if rec.Code != http.StatusConflict {
				t.Fatalf("bot approve on explicit credential ask = %d %s, want 409", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestInferredCredentialSlotStillSealsPlainReplySecret(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	hostKey, runID := setupRunningWorkflow(t, h, d)

	code, msg := moveAny(t, h, hostKey, runID, workflow.Move{
		Move: "ask",
		Note: "Submissions require your Intelligence password. Please reply if you want to provide one.",
	})
	if code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}

	var askBlockedBy string
	if err := d.Owner.QueryRow(t.Context(), `SELECT ask_blocked_by FROM workflow_runs WHERE id = $1`, runID).Scan(&askBlockedBy); err != nil {
		t.Fatal(err)
	}
	if askBlockedBy != "" {
		t.Errorf("ask_blocked_by = %q, want empty", askBlockedBy)
	}

	secretVal := "aB3$kL9!mN2@pQ7#rS5%tV8^"
	body, _ := json.Marshal(map[string]any{"text": secretVal})
	rep := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply", string(body), nil)
	if rep.Code != http.StatusNoContent {
		t.Fatalf("plain reply with secret = %d %s", rep.Code, rep.Body.String())
	}

	assertNoLeak(t, d, runID, nil, secretVal)

	var replyText string
	if err := d.Owner.QueryRow(t.Context(),
		`SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'reply' ORDER BY id DESC LIMIT 1`, runID).Scan(&replyText); err != nil {
		t.Fatal(err)
	}
	if replyText != workflow.RedactedSecretReplyText {
		t.Errorf("reply event text = %q, want %q", replyText, workflow.RedactedSecretReplyText)
	}

	fCode, fVal, fMsg := fetchSecretAs(t, h, hostKey, runID, "Credential")
	if fCode != http.StatusOK || fVal != secretVal {
		t.Fatalf("fetch Credential = (%d, %q, %q), want (200, %q)", fCode, fVal, fMsg, secretVal)
	}
}

func TestAskAheadInferredCredentialSlotDoesNotEscalateOrBlockBot(t *testing.T) {
	t.Parallel()

	t.Run("inferred_ahead_carried_to_signoff", func(t *testing.T) {
		t.Parallel()
		h, d := dbServerWithSecrets(t, testSecretBox(t))
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		_, turn, _ := setupBotWithSession(t, h, key1, "ahead-cred-bot", "Ahead Cred Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

		runID := launchBotRun(t, h, key1, turn, wf, "Synthetic ahead inferred task", "idem-ahead-inferred")
		succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)

		// Ask ahead on step 0 with password-mentioning text (no --secret, no --blocked-by).
		if code, msg := moveAny(t, h, key1, runID, workflow.Move{
			Move:    "ask",
			ForStep: "land",
			Note:    "Landing notes that submissions require your Intelligence password.",
		}); code != http.StatusOK {
			t.Fatalf("ask ahead = %d %s", code, msg)
		}
		var askBlockedBy string
		if err := d.Owner.QueryRow(t.Context(), `SELECT ask_blocked_by FROM workflow_runs WHERE id = $1`, runID).Scan(&askBlockedBy); err != nil {
			t.Fatal(err)
		}
		if askBlockedBy != "" {
			t.Errorf("after ask-ahead ask_blocked_by = %q, want empty", askBlockedBy)
		}

		// Advance to sign-off step and ask (carrying the open ask-ahead).
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
			t.Fatalf("next = %d %s", code, msg)
		}
		if code, msg := moveAny(t, h, key1, runID, workflow.Move{Move: "ask", Note: "Ready to approve?"}); code != http.StatusOK {
			t.Fatalf("signoff ask = %d %s", code, msg)
		}
		succeed(t, host, host.command(), `{}`)

		if err := d.Owner.QueryRow(t.Context(), `SELECT ask_blocked_by FROM workflow_runs WHERE id = $1`, runID).Scan(&askBlockedBy); err != nil {
			t.Fatal(err)
		}
		if askBlockedBy != "" {
			t.Errorf("after carrying ask-ahead ask_blocked_by = %q, want empty", askBlockedBy)
		}
		code, res := sqlPost(t, h, q(`SELECT escalated, needs_owner, waiting_on FROM workflow_run_wait_status WHERE run_id = `+sqlString(runID)))
		if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != false || res.Rows[0][1] != false || res.Rows[0][2] != "Ahead Cred Bot" {
			t.Errorf("workflow_run_wait_status = %d %+v, want [false, false, Ahead Cred Bot]", code, res.Rows)
		}

		// Owning bot can approve cleanly without 409.
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/approve", `{"text":"Approved."}`, hostJSON(key1))
		if rec.Code != http.StatusOK {
			t.Fatalf("bot approve with carried inferred slot = %d %s, want 200", rec.Code, rec.Body.String())
		}
		var pending int
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending'`, runID).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if pending != 0 {
			t.Errorf("pending secrets after approve = %d, want 0", pending)
		}
	})

	t.Run("inferred_ahead_reaches_target_step", func(t *testing.T) {
		t.Parallel()
		h, d := dbServerWithSecrets(t, testSecretBox(t))
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		_, turn, _ := setupBotWithSession(t, h, key1, "ahead-reach-bot", "Ahead Reach Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

		runID := launchBotRun(t, h, key1, turn, wf, "Synthetic ahead reach task", "idem-ahead-reach")
		succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)

		if code, msg := moveAny(t, h, key1, runID, workflow.Move{
			Move:    "ask",
			ForStep: "signoff",
			Note:    "The desk smart plug now requires a vault password without rebooting or losing power.",
		}); code != http.StatusOK {
			t.Fatalf("ask ahead = %d %s", code, msg)
		}
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
			t.Fatalf("next to signoff = %d %s", code, msg)
		}
		succeed(t, host, host.command(), `{}`)

		code, res := sqlPost(t, h, q(`SELECT escalated, needs_owner, waiting_on FROM workflow_run_wait_status WHERE run_id = `+sqlString(runID)))
		if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != false || res.Rows[0][1] != false || res.Rows[0][2] != "Ahead Reach Bot" {
			t.Errorf("workflow_run_wait_status = %d %+v, want [false, false, Ahead Reach Bot]", code, res.Rows)
		}
		if n := countRunAskNotifications(t, d, runID); n != 0 {
			t.Errorf("workflow_ask notifications = %d, want 0", n)
		}
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/approve", `{"text":"Approved."}`, hostJSON(key1))
		if rec.Code != http.StatusOK {
			t.Fatalf("bot approve when ask-ahead reached signoff = %d %s, want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("explicit_secret_ahead_carried_to_signoff_still_blocks_bot", func(t *testing.T) {
		t.Parallel()
		h, d := dbServerWithSecrets(t, testSecretBox(t))
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		_, turn, _ := setupBotWithSession(t, h, key1, "ahead-exp-bot", "Ahead Exp Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

		runID := launchBotRun(t, h, key1, turn, wf, "Synthetic ahead explicit task", "idem-ahead-exp")
		succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)

		if code, msg := moveAny(t, h, key1, runID, workflow.Move{
			Move:    "ask",
			ForStep: "land",
			Note:    "Landing needs a registry token.",
			Secrets: []workflow.SecretRequest{{Name: "Registry token", Purpose: "Push image"}},
		}); code != http.StatusOK {
			t.Fatalf("ask ahead = %d %s", code, msg)
		}
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
			t.Fatalf("next = %d %s", code, msg)
		}
		if code, msg := moveAny(t, h, key1, runID, workflow.Move{Move: "ask", Note: "Ready to sign off?"}); code != http.StatusOK {
			t.Fatalf("signoff ask = %d %s", code, msg)
		}
		succeed(t, host, host.command(), `{}`)

		var askBlockedBy string
		if err := d.Owner.QueryRow(t.Context(), `SELECT ask_blocked_by FROM workflow_runs WHERE id = $1`, runID).Scan(&askBlockedBy); err != nil {
			t.Fatal(err)
		}
		if askBlockedBy != "credential" {
			t.Errorf("ask_blocked_by = %q, want credential", askBlockedBy)
		}
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/approve", `{"text":"Approving"}`, hostJSON(key1))
		if rec.Code != http.StatusConflict {
			t.Fatalf("bot approve with carried explicit secret = %d %s, want 409", rec.Code, rec.Body.String())
		}
	})

	t.Run("inferred_ahead_superseded_by_explicit_secret", func(t *testing.T) {
		t.Parallel()
		h, d := dbServerWithSecrets(t, testSecretBox(t))
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		_, turn, _ := setupBotWithSession(t, h, key1, "ahead-sup-bot", "Ahead Sup Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

		runID := launchBotRun(t, h, key1, turn, wf, "Synthetic ahead supersede task", "idem-ahead-sup")
		succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)

		if code, msg := moveAny(t, h, key1, runID, workflow.Move{
			Move:    "ask",
			ForStep: "land",
			Note:    "Landing notes that submissions require your Intelligence password.",
		}); code != http.StatusOK {
			t.Fatalf("ask ahead = %d %s", code, msg)
		}
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
			t.Fatalf("next = %d %s", code, msg)
		}
		if code, msg := moveAny(t, h, key1, runID, workflow.Move{
			Move:    "ask",
			Note:    "Also need the Stripe API key.",
			Secrets: []workflow.SecretRequest{{Name: "Stripe API key", Purpose: "Run live check"}},
		}); code != http.StatusOK {
			t.Fatalf("signoff ask = %d %s", code, msg)
		}
		succeed(t, host, host.command(), `{}`)

		rows, err := d.Owner.Query(t.Context(), `SELECT name FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending' ORDER BY position`, runID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var names []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			names = append(names, n)
		}
		if len(names) != 1 || names[0] != "Stripe API key" {
			t.Errorf("pending secret names = %v, want [Stripe API key]", names)
		}
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/approve", `{"text":"Approving"}`, hostJSON(key1))
		if rec.Code != http.StatusConflict {
			t.Fatalf("bot approve with explicit secret = %d %s, want 409", rec.Code, rec.Body.String())
		}
	})

	t.Run("inferred_ahead_upgraded_by_blocked_by_credential", func(t *testing.T) {
		t.Parallel()
		h, d := dbServerWithSecrets(t, testSecretBox(t))
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		_, turn, _ := setupBotWithSession(t, h, key1, "ahead-upg-bot", "Ahead Upg Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

		runID := launchBotRun(t, h, key1, turn, wf, "Synthetic ahead upgrade task", "idem-ahead-upg")
		succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)

		if code, msg := moveAny(t, h, key1, runID, workflow.Move{
			Move:    "ask",
			ForStep: "land",
			Note:    "Landing notes that submissions require your Intelligence password.",
		}); code != http.StatusOK {
			t.Fatalf("ask ahead = %d %s", code, msg)
		}
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
			t.Fatalf("next = %d %s", code, msg)
		}
		if code, msg := moveAny(t, h, key1, runID, workflow.Move{
			Move:      "ask",
			Note:      "Actually blocked on staging login now.",
			BlockedBy: "credential",
		}); code != http.StatusOK {
			t.Fatalf("signoff ask = %d %s", code, msg)
		}
		succeed(t, host, host.command(), `{}`)

		var count int
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending' AND NOT inferred`, runID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("explicit pending Credential slots = %d, want 1", count)
		}
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/approve", `{"text":"Approving"}`, hostJSON(key1))
		if rec.Code != http.StatusConflict {
			t.Fatalf("bot approve after --blocked-by credential upgrade = %d %s, want 409", rec.Code, rec.Body.String())
		}
	})
}

// TestInferredCredentialSlotDoesNotBlockInlineSignoffPanel: the owner's inline sign-off panel shows
// an inferred Credential slot as an optional masked password field (no "The agent asks for" banner,
// no required attribute, no withoutSecrets checkbox), so approving without filling it stays one tap
// while a short 12-character password entered in the masked field is sealed and never saved in
// plain text. Pasting a high-entropy secret into the plain text box still seals into the slot too.
func TestInferredCredentialSlotDoesNotBlockInlineSignoffPanel(t *testing.T) {
	t.Parallel()
	const (
		shortPassword = "ShortPass12!"
		secretVal     = "aB3$kL9!mN2@pQ7#rS5%tV8^"
	)
	if workflow.LooksLikeSecretReply(shortPassword) {
		t.Fatalf("test precondition failed: LooksLikeSecretReply(%q) = true, want false for 12-char password", shortPassword)
	}
	for _, tc := range []struct {
		name       string
		action     string
		secret     string
		text       string
		wantStatus string
		wantVal    string
	}{
		{name: "approve_blank_one_tap", action: "approve", wantStatus: "dismissed"},
		{name: "short_password_sealed_approve", action: "approve", secret: shortPassword, wantStatus: "stored", wantVal: shortPassword},
		{name: "short_password_sealed_reply", action: "reply", secret: shortPassword, wantStatus: "stored", wantVal: shortPassword},
		{name: "reply_high_entropy_plain_text_sealed", action: "reply", text: secretVal, wantStatus: "stored", wantVal: secretVal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServerWithPublicURL(t, "https://intel.example.test", func(c *Config) { c.SecretBox = testSecretBox(t) })
			key, run := setupRunningWorkflowWith(t, h, d, workflow.Step{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask.", RequireHumanSignoff: true})
			_, token := mintMCP(t, h)
			if code, msg := moveAny(t, h, key, run, workflow.Move{Move: "ask", Note: "Submissions require your Intelligence password. Ready to approve and land?"}); code != http.StatusOK {
				t.Fatalf("ask = %d %s", code, msg)
			}
			ids := secretIDs(t, d, run)
			if len(ids) != 1 {
				t.Fatalf("guessed slots = %v, want one", ids)
			}
			shown := showSignoff(t, h, token, run)
			if shown.EmbedURL == "" || len(shown.SecretsPending) != 0 {
				t.Fatalf("show_signoff = %+v, want an embedURL and no secrets", shown)
			}
			page, version := signoffPanel(t, h, shown.EmbedURL)
			for _, no := range []string{"The agent asks for", `name="withoutSecrets"`} {
				if strings.Contains(page, no) {
					t.Errorf("panel for a guessed slot has %q", no)
				}
			}
			wantField := `type="password" id="secret-` + ids[0] + `" name="secret:` + ids[0] + `"`
			if !strings.Contains(page, wantField) {
				t.Fatalf("panel for a guessed slot missing optional masked field %q", wantField)
			}
			if idx := strings.Index(page, wantField); idx >= 0 {
				end := strings.IndexByte(page[idx:], '>')
				if end > 0 && strings.Contains(page[idx:idx+end], "required") {
					t.Errorf("optional guessed secret field must not have required attribute: %s", page[idx:idx+end+1])
				}
			}

			form := url.Values{"token": {extractEmbedToken(t, shown.EmbedURL)}, "version": {version}, "password": {testPassword}}
			if tc.secret != "" {
				form.Set("secret:"+ids[0], tc.secret)
			}
			if tc.text != "" {
				form.Set("text", tc.text)
			}
			rec := call(t, anon(h), "POST", "/embed/form/signoffs/"+run+"/"+tc.action, form.Encode(), opaqueForm)
			if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || !strings.Contains(loc, "decided="+tc.action) {
				t.Fatalf("%s = %d %s, want decided=%s", tc.action, rec.Code, loc, tc.action)
			}
			var status string
			if err := d.Owner.QueryRow(t.Context(), `SELECT status FROM workflow_run_secrets WHERE id = $1`, ids[0]).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status != tc.wantStatus {
				t.Errorf("guessed slot after %s is %s, want %s", tc.name, status, tc.wantStatus)
			}
			if tc.wantVal != "" {
				assertNoLeak(t, d, run, nil, tc.wantVal)
				if code, got, msg := fetchSecretAs(t, h, key, run, "Credential"); code != http.StatusOK || got != tc.wantVal {
					t.Errorf("fetch Credential = (%d, %q, %q), want %q", code, got, msg, tc.wantVal)
				}
			}
		})
	}
}

// TestInferredCredentialSlotStaysOutOfBulkReplyForShortPasswords verifies that a waiting run with a
// guessed optional Credential slot is kept out of bulk reply (both in /workflows and in
// POST /api/workflow-runs/replies) so a short 12-character password cannot be sent as plain text
// there and Zach is directed to the run page's masked Credential field instead.
func TestInferredCredentialSlotStaysOutOfBulkReplyForShortPasswords(t *testing.T) {
	t.Parallel()
	const shortPassword = "ShortPass12!"
	if workflow.LooksLikeSecretReply(shortPassword) {
		t.Fatalf("test precondition failed: LooksLikeSecretReply(%q) = true, want false", shortPassword)
	}
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	key, plain := setupRunningWorkflow(t, h, d)
	_, guessed := setupRunningWorkflow(t, h, d)

	if code, msg := moveAny(t, h, key, plain, workflow.Move{Move: "ask", Note: "Deploy by hand?"}); code != http.StatusOK {
		t.Fatalf("plain ask = %d %s", code, msg)
	}
	if code, msg := moveAny(t, h, key, guessed, workflow.Move{Move: "ask", Note: "Submissions require your Intelligence password. Please reply."}); code != http.StatusOK {
		t.Fatalf("guessed ask = %d %s", code, msg)
	}

	// Overview leaves the guessed-Credential run out of the bulk reply panel.
	page := get(t, h, "/workflows", nil).Body.String()
	if strings.Contains(page, `data-bulk-run="`+guessed+`"`) {
		t.Errorf("bulk reply panel unexpectedly listed run with guessed Credential slot")
	}

	// Bulk reply API refuses the guessed-Credential run with needs_individual and never stores the
	// short password in plain text.
	body, _ := json.Marshal(bulkReplyRequest{Replies: []bulkReplyItem{
		{RunID: plain, Text: "Yes"},
		{RunID: guessed, Text: shortPassword},
	}})
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/replies", string(body), sameOriginFetch)
	var res bulkReplyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); rec.Code != http.StatusOK || err != nil || len(res.Results) != 2 {
		t.Fatalf("bulk reply = %d %s (%v)", rec.Code, rec.Body, err)
	}
	if res.Results[0].Status != "sent" {
		t.Errorf("plain run result = %+v, want sent", res.Results[0])
	}
	if res.Results[1].Status != "needs_individual" || !strings.Contains(res.Results[1].Message, "secrets") {
		t.Errorf("guessed run result = %+v, want needs_individual mentioning secrets", res.Results[1])
	}
	if r := readRun(t, h, guessed); r["status"] != workflow.Waiting {
		t.Errorf("guessed run status = %v, want waiting", r["status"])
	}
	assertNoLeak(t, d, guessed, nil, shortPassword)
}

// TestInferredCredentialSlotKeepsNeedsYouReviewForOwner verifies that a non-sign-off ask whose
// text mentions a password (creating an inferred optional Credential slot) keeps
// needs_you.action = 'review' on an owner-owned run (directing Zach to the run page's masked field
// instead of an unmasked plain textarea in /bots Needs you), while a bot-owned run with only a
// guessed slot stays absent from needs_you.
func TestInferredCredentialSlotKeepsNeedsYouReviewForOwner(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	host := sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn, _ := setupBotWithSession(t, h, key1, "ny-bot", "NY Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

	const note = "Submissions require your Intelligence password. Please reply."

	// 1. Owner-owned run on a non-sign-off step (step 0) -> needs_you has action = 'review'.
	ownerRun := startRun(t, h, wf, "Owner non-signoff password ask")
	succeed(t, host, host.command(), `{"workspaceId":"w-owner-ny","agentId":"orch-owner-ny"}`)
	if code, msg := moveAny(t, h, key1, ownerRun, workflow.Move{Move: "ask", Note: note}); code != http.StatusOK {
		t.Fatalf("owner ask = %d %s", code, msg)
	}
	succeed(t, host, host.command(), `{}`)

	code, res := sqlPost(t, h, q(`SELECT action FROM needs_you WHERE kind = 'run' AND id = `+sqlString(ownerRun)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "review" {
		t.Fatalf("owner needs_you.action = %d %+v, want [['review']]", code, res.Rows)
	}

	// 2. Bot-owned run on a non-sign-off step (step 0) with only a guessed slot -> absent from needs_you.
	botRun := launchBotRun(t, h, key1, turn, wf, "Bot non-signoff password ask", "idem-bot-ny")
	succeed(t, host, host.command(), `{"workspaceId":"w-bot-ny","agentId":"orch-bot-ny"}`)
	if code, msg := moveAny(t, h, key1, botRun, workflow.Move{Move: "ask", Note: note}); code != http.StatusOK {
		t.Fatalf("bot ask = %d %s", code, msg)
	}
	succeed(t, host, host.command(), `{}`)

	if n := countRows(t, d, `SELECT count(*) FROM needs_you WHERE kind = 'run' AND id = $1`, botRun); n != 0 {
		t.Errorf("bot-owned run with only guessed Credential slot in needs_you = %d, want 0", n)
	}
}

// TestInferredCredentialSlotAllowsBotSignoffApprovalWithHold verifies that a sign-off whose text
// mentions a password (creating an inferred optional Credential slot) allows the owning bot to
// approve with --hold (and releases or breaks cleanly while keeping ownership with the bot),
// whereas an explicit --secret or --blocked-by credential with --hold still refuses the bot (409).
func TestInferredCredentialSlotAllowsBotSignoffApprovalWithHold(t *testing.T) {
	t.Parallel()

	t.Run("inferred_slot_bot_approve_with_hold_and_release", func(t *testing.T) {
		t.Parallel()
		h, d := dbServerWithSecrets(t, testSecretBox(t))
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		_, turn, _ := setupBotWithSession(t, h, key1, "hold-bot", "Hold Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

		otherID := launchBotRun(t, h, key1, turn, wf, "Upstream synthetic change", "idem-hold-other")
		succeed(t, host, host.command(), `{"workspaceId":"w-other","agentId":"orch-other"}`)

		runID := launchBotRun(t, h, key1, turn, wf, "Dependent synthetic change", "idem-hold-dep")
		succeed(t, host, host.command(), `{"workspaceId":"w-dep","agentId":"orch-dep"}`)
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
			t.Fatalf("next = %d %s", code, msg)
		}
		note := "Submissions require your Intelligence password. Ready to approve and land?"
		if code, msg := moveAny(t, h, key1, runID, workflow.Move{Move: "ask", Note: note}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		succeed(t, host, host.command(), `{}`)

		// Bot approves with a hold on otherID -> 200 OK (not 409).
		holdBody, _ := json.Marshal(map[string]string{
			"text": "Approved after upstream lands.",
			"hold": "land after run " + otherID + " lands",
		})
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/approve", string(holdBody), hostJSON(key1))
		if rec.Code != http.StatusOK {
			t.Fatalf("bot approve with hold = %d %s, want 200", rec.Code, rec.Body.String())
		}

		var holdState string
		if err := d.Owner.QueryRow(t.Context(), `SELECT hold_state FROM signoff_changes WHERE run_id = $1 AND hold_kind = 'lands' ORDER BY id DESC LIMIT 1`, runID).Scan(&holdState); err != nil {
			t.Fatal(err)
		}
		if holdState != "waiting" {
			t.Fatalf("hold_state = %q, want waiting", holdState)
		}

		// Held run waits on the other run, not on Zach, and leaves no pending inferred slot behind.
		code, res := sqlPost(t, h, q(`SELECT escalated, needs_owner, waiting_on FROM workflow_run_wait_status WHERE run_id = `+sqlString(runID)))
		if code != http.StatusOK || len(res.Rows) != 1 {
			t.Fatalf("workflow_run_wait_status = %d %+v", code, res.Rows)
		}
		waitingOn, _ := res.Rows[0][2].(string)
		if res.Rows[0][0] != false || res.Rows[0][1] != false || !strings.Contains(waitingOn, "run "+otherID[:8]) {
			t.Errorf("workflow_run_wait_status while held = %+v, want [false, false, run %s...]", res.Rows[0], otherID[:8])
		}
		if n := countRows(t, d, `SELECT count(*) FROM needs_you WHERE id = $1`, runID); n != 0 {
			t.Errorf("held run in needs_you = %d, want 0", n)
		}
		if n := countRows(t, d, `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending'`, runID); n != 0 {
			t.Errorf("pending secrets while held = %d, want 0", n)
		}
		if n := countRows(t, d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'secrets_dismissed'`, runID); n != 0 {
			t.Errorf("secrets_dismissed events = %d, want 0", n)
		}

		// Once otherID finishes (lands), the hold releases and runID resumes cleanly.
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (run_id, account_id, kind, text, at) VALUES ($1, (SELECT account_id FROM workflow_runs WHERE id = $1), 'landed', 'landed', now())`, otherID); err != nil {
			t.Fatal(err)
		}
		if err := h.(*testServer).srv.wf.ReconcileHolds(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := d.Owner.QueryRow(t.Context(), `SELECT hold_state FROM signoff_changes WHERE run_id = $1 AND hold_kind = 'lands' ORDER BY id DESC LIMIT 1`, runID).Scan(&holdState); err != nil {
			t.Fatal(err)
		}
		if holdState != "released" {
			t.Fatalf("hold_state after upstream landed = %q, want released", holdState)
		}
		if st := runStatus(t, h, runID); st != workflow.Running {
			t.Errorf("run status after hold released = %q, want running", st)
		}
		var cmdArgs string
		if err := d.Owner.QueryRow(t.Context(), `SELECT args::text FROM commands WHERE kind = 'send_message' AND args->>'agentId' = 'orch-dep' ORDER BY id DESC LIMIT 1`).Scan(&cmdArgs); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(cmdArgs, "The hold is over") || strings.Contains(cmdArgs, "were dismissed") {
			t.Errorf("orchestrator prompt after hold release = %s", cmdArgs)
		}
	})

	t.Run("inferred_slot_bot_approve_with_hold_broken_stays_with_bot", func(t *testing.T) {
		t.Parallel()
		h, d := dbServerWithSecrets(t, testSecretBox(t))
		host := sendReport(t, h, wfReport())
		key1 := keyOf(t, h, "host-1")
		wf := agentTokenSignoffWorkflow(t, h, "/w/app")
		_, turn, _ := setupBotWithSession(t, h, key1, "hold-brk-bot", "Hold Brk Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

		otherID := launchBotRun(t, h, key1, turn, wf, "Upstream failing change", "idem-hold-fail-other")
		succeed(t, host, host.command(), `{"workspaceId":"w-fother","agentId":"orch-fother"}`)

		runID := launchBotRun(t, h, key1, turn, wf, "Dependent change", "idem-hold-fail-dep")
		succeed(t, host, host.command(), `{"workspaceId":"w-fdep","agentId":"orch-fdep"}`)
		if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
			t.Fatalf("next = %d %s", code, msg)
		}
		note := "The desk smart plug now requires a vault password without rebooting or losing power. Ready to ship?"
		if code, msg := moveAny(t, h, key1, runID, workflow.Move{Move: "ask", Note: note}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		succeed(t, host, host.command(), `{}`)

		holdBody, _ := json.Marshal(map[string]string{
			"text": "Approved with hold.",
			"hold": "land after run " + otherID + " lands",
		})
		if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/approve", string(holdBody), hostJSON(key1)); rec.Code != http.StatusOK {
			t.Fatalf("bot approve with hold = %d %s, want 200", rec.Code, rec.Body.String())
		}

		// Upstream fails -> hold breaks and asks again; run stays with its owning bot (not Zach).
		if code, msg := move(t, h, key1, otherID, map[string]string{"move": "fail", "why": "synthetic upstream failure"}); code != http.StatusOK {
			t.Fatalf("fail upstream = %d %s", code, msg)
		}
		var holdState string
		if err := d.Owner.QueryRow(t.Context(), `SELECT hold_state FROM signoff_changes WHERE run_id = $1 AND hold_kind = 'lands' ORDER BY id DESC LIMIT 1`, runID).Scan(&holdState); err != nil {
			t.Fatal(err)
		}
		if holdState != "broken" {
			t.Fatalf("hold_state after upstream failed = %q, want broken", holdState)
		}
		code, res := sqlPost(t, h, q(`SELECT escalated, needs_owner, waiting_on FROM workflow_run_wait_status WHERE run_id = `+sqlString(runID)))
		if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != false || res.Rows[0][1] != false || res.Rows[0][2] != "Hold Brk Bot" {
			t.Errorf("workflow_run_wait_status after broken hold = %d %+v, want [false, false, Hold Brk Bot]", code, res.Rows)
		}
		// Owning bot can re-approve cleanly without 409.
		if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/approve", `{"text":"Approved now."}`, hostJSON(key1)); rec.Code != http.StatusOK {
			t.Fatalf("bot re-approve after broken hold = %d %s, want 200", rec.Code, rec.Body.String())
		}
	})

	for _, tc := range []struct {
		name string
		move workflow.Move
	}{
		{
			name: "explicit_secret_with_hold_still_refuses_bot",
			move: workflow.Move{
				Move:    "ask",
				Note:    "Need the deploy token to sign off.",
				Secrets: []workflow.SecretRequest{{Name: "Deploy token", Purpose: "Push release"}},
			},
		},
		{
			name: "blocked_by_credential_with_hold_still_refuses_bot",
			move: workflow.Move{
				Move:      "ask",
				Note:      "Blocked on a staging login before landing.",
				BlockedBy: "credential",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, _ := dbServerWithSecrets(t, testSecretBox(t))
			host := sendReport(t, h, wfReport())
			key1 := keyOf(t, h, "host-1")
			wf := agentTokenSignoffWorkflow(t, h, "/w/app")
			_, turn, _ := setupBotWithSession(t, h, key1, "hold-sec-bot", "Hold Sec Bot", wf, []string{"approve", "deny", "input", "launch"}, "7d")

			otherID := launchBotRun(t, h, key1, turn, wf, "Upstream change", "idem-"+tc.name+"-other")
			succeed(t, host, host.command(), `{"workspaceId":"w-sother","agentId":"orch-sother"}`)

			runID := launchBotRun(t, h, key1, turn, wf, "Secret-blocked change", "idem-"+tc.name)
			succeed(t, host, host.command(), `{"workspaceId":"w-sdep","agentId":"orch-sdep"}`)
			if code, msg := move(t, h, key1, runID, map[string]string{"move": "next", "summary": "Built."}); code != http.StatusOK {
				t.Fatalf("next = %d %s", code, msg)
			}
			if code, msg := moveAny(t, h, key1, runID, tc.move); code != http.StatusOK {
				t.Fatalf("ask = %d %s", code, msg)
			}
			succeed(t, host, host.command(), `{}`)

			holdBody, _ := json.Marshal(map[string]string{
				"text": "Approved with hold.",
				"hold": "land after run " + otherID + " lands",
			})
			rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+runID+"/approve", string(holdBody), hostJSON(key1))
			if rec.Code != http.StatusConflict {
				t.Fatalf("bot approve with hold on %s = %d %s, want 409", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}
