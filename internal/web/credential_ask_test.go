package web

import (
	"context"
	"encoding/json"
	"net/http"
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
