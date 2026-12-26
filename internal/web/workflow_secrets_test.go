package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func dbServerWithSecrets(t *testing.T, box *secretbox.Box) (http.Handler, dbtest.DB) {
	t.Helper()
	d := dbtest.New(t)
	return newServer(t, d, d.Owner, "test", func(c *Config) { c.SecretBox = box }), d
}

func setupRunningWorkflow(t *testing.T, h http.Handler, d dbtest.DB) (hostKey, runID string) {
	t.Helper()
	return setupRunningWorkflowWith(t, h, d, workflow.Step{ID: "do", Kind: workflow.KindStep, Title: "Do the work", Instructions: "work"})
}

// otherAccount signs up "other" with its own host, workflow and running run.
func otherAccount(t *testing.T, h http.Handler, d dbtest.DB) (headers map[string]string, hostKey, runID string) {
	t.Helper()
	signUpRec := call(t, anon(h), http.MethodPost, "/api/accounts", `{"username":"other","password":"correct-horse-battery"}`, sameOriginFetch)
	if signUpRec.Code != http.StatusCreated {
		t.Fatalf("signup other = %d %s", signUpRec.Code, signUpRec.Body.String())
	}
	c := signUpRec.Result().Cookies()[0]
	headers = map[string]string{"Origin": "http://example.com", "Cookie": c.Name + "=" + c.Value}
	enrRec := call(t, anon(h), http.MethodPost, "/api/host-enrollments", `{"host":"other-host"}`, nil)
	if enrRec.Code != http.StatusCreated {
		t.Fatalf("enroll other-host = %d %s", enrRec.Code, enrRec.Body.String())
	}
	var enr struct{ ID, Code, Secret string }
	_ = json.Unmarshal(enrRec.Body.Bytes(), &enr)
	if rec := call(t, anon(h), http.MethodPost, "/api/host-enrollments/claim", fmt.Sprintf(`{"code":%q}`, enr.Code), headers); rec.Code != http.StatusOK {
		t.Fatalf("claim other-host = %d %s", rec.Code, rec.Body.String())
	}
	keyRec := call(t, anon(h), http.MethodPost, "/api/host-enrollments/"+enr.ID+"/key", `{}`, map[string]string{"Authorization": "Bearer " + enr.Secret})
	if keyRec.Code != http.StatusOK {
		t.Fatalf("collect key other-host = %d %s", keyRec.Code, keyRec.Body.String())
	}
	var keyOut struct{ Key string }
	_ = json.Unmarshal(keyRec.Body.Bytes(), &keyOut)
	if _, err := d.Owner.Exec(context.Background(), `INSERT INTO hosts (name, connected, last_seen) VALUES ('other-host', true, now())`); err != nil {
		t.Fatal(err)
	}
	def := workflow.Starting
	def.Trigger = workflow.TriggerManual
	def.Host = "other-host"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do work", Instructions: "work"}}
	wfRec := call(t, anon(h), http.MethodPost, "/api/workflows", wfBody(t, "Other WF", def), headers)
	if wfRec.Code != http.StatusCreated {
		t.Fatalf("create wf for other = %d %s", wfRec.Code, wfRec.Body.String())
	}
	var wfOut struct{ ID string }
	_ = json.Unmarshal(wfRec.Body.Bytes(), &wfOut)
	runRec := call(t, anon(h), http.MethodPost, "/api/workflow-runs", fmt.Sprintf(`{"workflowId":%q,"input":"Test run"}`, wfOut.ID), headers)
	if runRec.Code != http.StatusCreated {
		t.Fatalf("start run for other = %d %s", runRec.Code, runRec.Body.String())
	}
	var runOut struct{ ID string }
	_ = json.Unmarshal(runRec.Body.Bytes(), &runOut)
	if _, err := d.Owner.Exec(context.Background(), `UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-other', workspace_id = 'ws-other' WHERE id = $1`, runOut.ID); err != nil {
		t.Fatal(err)
	}
	return headers, keyOut.Key, runOut.ID
}

func TestWorkflowSecretAskStoreFetchNeverLeaksValue(t *testing.T) {
	t.Parallel()
	logs := captureServerLog(t)
	box := testSecretBox(t)
	h, d := dbServerWithSecrets(t, box)
	ctx := context.Background()
	hostKey, runID := setupRunningWorkflow(t, h, d)

	// 1. The orchestrator asks for three secrets: a key, a multi-line PEM and a short PIN.
	code, msg := moveAny(t, h, hostKey, runID, map[string]any{
		"move": "ask",
		"note": "I need the Stripe API key, the deploy key and the PIN to finish setup.",
		"secrets": []map[string]any{
			{"name": "Stripe API key", "purpose": "Read invoices from Stripe"},
			{"name": "Deploy key", "purpose": "Push to the mirror", "username": "deployer", "multiline": true},
			{"name": "PIN"},
		},
	})
	if code != http.StatusOK || !strings.Contains(msg, "Asked Zach") || strings.Contains(msg, "not configured") {
		t.Fatalf("ask move = %d %q", code, msg)
	}

	// 2. The ask shows a masked field for each, the PEM as a text area; no Vaultwarden.
	page := call(t, h, http.MethodGet, "/workflow-runs/"+runID, "", nil)
	html := page.Body.String()
	for _, want := range []string{`type="password"`, `autocomplete="new-password"`, `<textarea class="secret-multiline masked"`, `Stripe API key`,
		`Read invoices from Stripe`, `deployer`, `id="store-secrets"`, `wiped when the run ends or after 7 days`} {
		if !strings.Contains(html, want) {
			t.Errorf("run page missing %q", want)
		}
	}
	if strings.Contains(strings.ToLower(html), "vaultwarden") || strings.Contains(html, "not configured") {
		t.Error("run page mentions Vaultwarden or unconfigured storage")
	}

	// 3. The requests are readable through read-only SQL; another account sees none of them.
	sqlCode, sqlRes := sqlPost(t, h, q(`SELECT id::text, name, status, ciphertext IS NULL FROM workflow_run_secrets WHERE run_id = '`+runID+`' ORDER BY position`))
	if sqlCode != http.StatusOK || len(sqlRes.Rows) != 3 || sqlRes.Rows[0][2] != "pending" || sqlRes.Rows[0][3] != true {
		t.Fatalf("SQL secret requests = %d %+v", sqlCode, sqlRes)
	}
	ids := []string{sqlRes.Rows[0][0].(string), sqlRes.Rows[1][0].(string), sqlRes.Rows[2][0].(string)}
	otherHeaders, otherKey, otherRun := otherAccount(t, h, d)
	for _, rel := range []string{"workflow_run_secrets", "workflow_run_secret_fetches"} {
		rec := call(t, anon(h), http.MethodPost, "/api/sql", q(`SELECT * FROM `+rel), otherHeaders)
		var res struct{ Rows [][]any }
		_ = json.Unmarshal(rec.Body.Bytes(), &res)
		if rec.Code != http.StatusOK || len(res.Rows) != 0 {
			t.Fatalf("other account reads %s: %d %+v", rel, rec.Code, res)
		}
	}

	secret1 := "sk_live_NEVER_LEAK_WEB_111111111"
	secret2 := "-----BEGIN TEST BLOB-----\nNEVERLEAKPEMLINE2222222\nNEVERLEAKPEMLINE3333333\n-----END TEST BLOB-----\n"
	pin := "4242"
	values := func(text string) string {
		b, _ := json.Marshal(map[string]any{"secrets": []map[string]string{{"id": ids[0], "value": secret1}, {"id": ids[1], "value": secret2}, {"id": ids[2], "value": pin}}, "text": text})
		return string(b)
	}

	// 4. A value pasted into the reply is refused (and not echoed back); nothing is stored.
	bad := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/secrets", values("Also pasting "+secret1), sameOriginFetch)
	if bad.Code != http.StatusBadRequest || strings.Contains(bad.Body.String(), secret1) {
		t.Fatalf("value in reply = %d %s", bad.Code, bad.Body.String())
	}
	// Another account cannot store into this run, even with its ids.
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+runID+"/secrets", values(""), otherHeaders); rec.Code != http.StatusNotFound {
		t.Fatalf("other account stores into the run = %d %s", rec.Code, rec.Body.String())
	}
	var stored int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_secrets WHERE status <> 'pending'`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("refused stores left %d rows stored (%v)", stored, err)
	}

	// 5. Storing all three, with a note holding the PIN's digits as ordinary text (a short value is
	// not mistaken for a paste), seals them and resumes the run in one go.
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/secrets", values("Use test mode first; door code 4242 is unrelated."), sameOriginFetch)
	if rec.Code != http.StatusNoContent || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST /secrets = %d %s (Cache-Control %q)", rec.Code, rec.Body.String(), rec.Header().Get("Cache-Control"))
	}
	if readRun(t, h, runID)["status"] != workflow.Running {
		t.Fatal("run did not resume after storing")
	}

	// 6. The rows hold only ciphertext, bound to their row: it opens there and nowhere else.
	var sealed, sealed2 []byte
	var expires time.Time
	if err := d.Owner.QueryRow(ctx, `SELECT ciphertext, expires_at FROM workflow_run_secrets WHERE id = $1 AND status = 'stored'`, ids[0]).Scan(&sealed, &expires); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT ciphertext FROM workflow_run_secrets WHERE id = $1`, ids[1]).Scan(&sealed2); err != nil {
		t.Fatal(err)
	}
	var account int64
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM workflow_runs WHERE id = $1`, runID).Scan(&account); err != nil {
		t.Fatal(err)
	}
	if got, err := box.Open(sealed, "intelligence/workflow_run_secrets/v1\x00"+ids[0]+"\x00"+runID+"\x00"+fmt.Sprint(account)); err != nil || string(got) != secret1 {
		t.Fatalf("ciphertext does not open to the value: %v", err)
	}
	if d := time.Until(expires); d < 6*24*time.Hour || d > 7*24*time.Hour+time.Minute {
		t.Errorf("expires in %v, want 7 days", d)
	}
	// Swapping the PEM's ciphertext into the key's row does not give the PEM for the key's name.
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_run_secrets SET ciphertext = $2 WHERE id = $1`, ids[0], sealed2); err != nil {
		t.Fatal(err)
	}
	if code, v, _ := fetchSecretAs(t, h, hostKey, runID, "Stripe API key"); code != http.StatusInternalServerError || v != "" {
		t.Fatalf("swapped ciphertext fetch = %d %q", code, v)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_run_secrets SET ciphertext = $2 WHERE id = $1`, ids[0], sealed); err != nil {
		t.Fatal(err)
	}

	// 7. The orchestrator is told the names and the fetch commands, never the values.
	var cmdText string
	if err := d.Owner.QueryRow(ctx, `SELECT args->>'text' FROM commands WHERE kind = 'send_message' ORDER BY created_at DESC LIMIT 1`).Scan(&cmdText); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"intelligence secret env --run " + runID + " STRIPE_API_KEY='Stripe API key' -- <command>",
		"intelligence secret get --run " + runID + " --to-file <path> 'Deploy key'",
		"(username: deployer)", "Never print, echo, log", "Use test mode first",
	} {
		if !strings.Contains(cmdText, want) {
			t.Errorf("orchestrator message missing %q:\n%s", want, cmdText)
		}
	}
	if strings.Contains(strings.ToLower(cmdText), "vaultwarden") {
		t.Error("orchestrator message mentions Vaultwarden")
	}
	// An agent's stdout is its transcript: the message offers only env and --to-file, and says the
	// scope is the run's host key, which is what FetchSecret checks.
	for _, bad := range []string{"without --to-file", "to a pipe", "this run's agents"} {
		if strings.Contains(cmdText, bad) {
			t.Errorf("orchestrator message says %q:\n%s", bad, cmdText)
		}
	}
	if !strings.Contains(cmdText, "fetchable only with the host key of host-1") {
		t.Errorf("orchestrator message does not say the secrets are scoped to host-1's key:\n%s", cmdText)
	}

	// 8. The run's host fetches each by name (any case) and each fetch is recorded, not the value.
	for name, want := range map[string]string{"stripe api key": secret1, "Deploy key": secret2, "PIN": pin} {
		if code, v, m := fetchSecretAs(t, h, hostKey, runID, name); code != http.StatusOK || v != want {
			t.Fatalf("fetch %q = %d %q", name, code, m)
		}
	}
	var fetches int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_secret_fetches WHERE run_id = $1 AND host = 'host-1'`, runID).Scan(&fetches); err != nil || fetches != 3 {
		t.Fatalf("recorded %d fetches (%v), want 3", fetches, err)
	}
	var fetchEvents int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'secret_fetched'`, runID).Scan(&fetchEvents); err != nil || fetchEvents != 3 {
		t.Fatalf("%d secret_fetched events (%v), want 3", fetchEvents, err)
	}
	// Another account's host cannot fetch this run's secrets, nor can this host fetch another run's.
	if code, v, _ := fetchSecretAs(t, h, otherKey, runID, "Stripe API key"); code != http.StatusNotFound || v != "" {
		t.Fatalf("other account's host fetch = %d %q", code, v)
	}
	if code, _, _ := fetchSecretAs(t, h, hostKey, otherRun, "Stripe API key"); code != http.StatusNotFound {
		t.Fatalf("fetch from another account's run = %d", code)
	}
	// Another host of the same account cannot fetch them either: the key must be the run's host's.
	if code, v, _ := fetchSecretAs(t, h, keyOf(t, h, "host-2"), runID, "Stripe API key"); code != http.StatusNotFound || v != "" {
		t.Fatalf("fetch from another host of the same account = %d %q", code, v)
	}
	if code, _, _ := fetchSecretAs(t, h, "not-a-key", runID, "Stripe API key"); code != http.StatusUnauthorized {
		t.Fatalf("fetch without a host key = %d", code)
	}
	if code, _, m := fetchSecretAs(t, h, hostKey, runID, "Nope"); code != http.StatusBadRequest || !strings.Contains(m, "no secret") {
		t.Fatalf("fetch unknown name = %d %q", code, m)
	}

	// 9. Zach deletes one early from the page: it cannot be fetched again, and another account
	// cannot delete.
	page = call(t, h, http.MethodGet, "/workflow-runs/"+runID, "", nil)
	if !strings.Contains(page.Body.String(), `data-delete-secret="`+ids[0]+`"`) || !strings.Contains(page.Body.String(), "fetched 1 time") {
		t.Error("run page does not list the stored secret with its fetches and a Delete button")
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+runID+"/secrets/"+ids[0]+"/delete", `{}`, otherHeaders); rec.Code != http.StatusNotFound {
		t.Fatalf("other account deletes = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/secrets/"+ids[0]+"/delete", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if code, _, m := fetchSecretAs(t, h, hostKey, runID, "Stripe API key"); code != http.StatusConflict || !strings.Contains(m, "deleted") {
		t.Fatalf("fetch after delete = %d %q", code, m)
	}

	// 10. Past its expiry a secret cannot be fetched and is wiped.
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_run_secrets SET expires_at = now() - interval '1 second' WHERE id = $1`, ids[2]); err != nil {
		t.Fatal(err)
	}
	if code, _, m := fetchSecretAs(t, h, hostKey, runID, "PIN"); code != http.StatusConflict || !strings.Contains(m, "expired") {
		t.Fatalf("fetch after expiry = %d %q", code, m)
	}

	// 11. Everywhere else, the values are nowhere: not in the page, the message, the log, nor any table.
	afterHTML := call(t, h, http.MethodGet, "/workflow-runs/"+runID, "", nil).Body.String()
	capturedLogs := logs()
	assertNoLeak(t, d, runID, map[string]string{"run page HTML": afterHTML, "orchestrator message": cmdText, "server log": capturedLogs},
		secret1, secret2, "NEVERLEAKPEMLINE2222222")

	// 12. The run ending wipes what is left.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body.String())
	}
	var left int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND ciphertext IS NOT NULL`, runID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d ciphertexts left after the run ended (%v)", left, err)
	}
	var reason string
	if err := d.Owner.QueryRow(ctx, `SELECT purge_reason FROM workflow_run_secrets WHERE id = $1`, ids[1]).Scan(&reason); err != nil || reason != "run_ended" {
		t.Fatalf("PEM purge reason = %q (%v)", reason, err)
	}
	if code, _, m := fetchSecretAs(t, h, hostKey, runID, "Deploy key"); code != http.StatusConflict || !strings.Contains(m, "ended") {
		t.Fatalf("fetch after the run ended = %d %q", code, m)
	}
}

func TestWorkflowSecretPurgeExpired(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	hostKey, runID := setupRunningWorkflow(t, h, d)
	moveAny(t, h, hostKey, runID, map[string]any{"move": "ask", "note": "Token?", "secrets": []map[string]string{{"name": "Deploy token"}}})
	id := secretIDs(t, d, runID)[0]
	body, _ := json.Marshal(map[string]any{"secrets": []map[string]string{{"id": id, "value": "tok_EXPIRES_SOON_123"}}})
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/secrets", string(body), sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("store = %d %s", rec.Code, rec.Body.String())
	}
	now := time.Now()
	early := workflow.NewEngine(d.Owner, func() time.Time { return now.Add(time.Hour) })
	if n, err := early.PurgeExpiredSecrets(context.Background()); err != nil || n != 0 {
		t.Fatalf("purged %d an hour in (%v), want 0", n, err)
	}
	late := workflow.NewEngine(d.Owner, func() time.Time { return now.Add(workflow.SecretTTL + time.Minute) })
	if n, err := late.PurgeExpiredSecrets(context.Background()); err != nil || n != 1 {
		t.Fatalf("purged %d past the TTL (%v), want 1", n, err)
	}
	var status, reason string
	var gone bool
	if err := d.Owner.QueryRow(context.Background(), `SELECT status, purge_reason, ciphertext IS NULL FROM workflow_run_secrets WHERE id = $1`, id).Scan(&status, &reason, &gone); err != nil {
		t.Fatal(err)
	}
	if status != "purged" || reason != "expired" || !gone {
		t.Fatalf("after expiry: %s %s wiped=%v", status, reason, gone)
	}
	var ev int
	if err := d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'secret_expired'`, runID).Scan(&ev); err != nil || ev != 1 {
		t.Fatalf("%d secret_expired events (%v)", ev, err)
	}
}

func TestWorkflowSecretUnconfiguredStoresNothing(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, nil)
	hostKey, runID := setupRunningWorkflow(t, h, d)
	code, msg := moveAny(t, h, hostKey, runID, map[string]any{"move": "ask", "note": "Need API key",
		"secrets": []map[string]string{{"name": "Demo API key", "purpose": "Testing"}}})
	if code != http.StatusOK || !strings.Contains(msg, "not configured") {
		t.Fatalf("ask move = %d %q", code, msg)
	}
	page := call(t, h, http.MethodGet, "/workflow-runs/"+runID, "", nil).Body.String()
	if !strings.Contains(page, "Secret storage is not configured") || !strings.Contains(page, "INTELLIGENCE_SECRETS_KEY") {
		t.Fatal("run page does not say secret storage is not configured")
	}
	id := secretIDs(t, d, runID)[0]
	val := "never-persist-unconfigured-999"
	body, _ := json.Marshal(map[string]any{"secrets": []map[string]string{{"id": id, "value": val}}})
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/secrets", string(body), sameOriginFetch)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), val) {
		t.Fatalf("store unconfigured = %d %s", rec.Code, rec.Body.String())
	}
	if readRun(t, h, runID)["status"] != workflow.Waiting {
		t.Fatal("run should stay waiting when storage is not configured")
	}
	if code, _, _ := fetchSecretAs(t, h, hostKey, runID, "Demo API key"); code != http.StatusServiceUnavailable {
		t.Fatalf("fetch unconfigured = %d", code)
	}
	assertNoLeak(t, d, runID, nil, val)
	// A plain reply still works and dismisses the request.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply", `{"text":"Skip this key for now."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("plain reply = %d %s", rec.Code, rec.Body.String())
	}
	var status string
	if err := d.Owner.QueryRow(context.Background(), `SELECT status FROM workflow_run_secrets WHERE id = $1`, id).Scan(&status); err != nil || status != "dismissed" {
		t.Fatalf("after a plain reply: %q %v", status, err)
	}
}

// Every account can use secrets; each account's are its own.
func TestWorkflowSecretsWorkForEveryAccount(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	headers, otherKey, otherRun := otherAccount(t, h, d)
	if code, msg := moveAny(t, h, otherKey, otherRun, map[string]any{"move": "ask", "note": "Key?",
		"secrets": []map[string]string{{"name": "Other key"}}}); code != http.StatusOK {
		t.Fatalf("other account ask --secret = %d %q", code, msg)
	}
	page := call(t, anon(h), http.MethodGet, "/workflow-runs/"+otherRun, "", map[string]string{"Cookie": headers["Cookie"]}).Body.String()
	if !strings.Contains(page, `id="store-secrets"`) || !strings.Contains(page, `type="password"`) {
		t.Fatal("other account's run page has no secret fields")
	}
	id := secretIDs(t, d, otherRun)[0]
	body, _ := json.Marshal(map[string]any{"secrets": []map[string]string{{"id": id, "value": "other-account-value-1"}}})
	// The first account (signed in by default) cannot store into it.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+otherRun+"/secrets", string(body), sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("first account stores into other's run = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+otherRun+"/secrets", string(body), headers); rec.Code != http.StatusNoContent {
		t.Fatalf("other account stores = %d %s", rec.Code, rec.Body.String())
	}
	if code, v, _ := fetchSecretAs(t, h, otherKey, otherRun, "Other key"); code != http.StatusOK || v != "other-account-value-1" {
		t.Fatalf("other account fetch = %d %q", code, v)
	}
	// The first account's host cannot fetch it.
	sendReport(t, h, wfReport())
	if code, _, _ := fetchSecretAs(t, h, keyOf(t, h, "host-1"), otherRun, "Other key"); code != http.StatusNotFound {
		t.Fatalf("first account's host fetches other's secret = %d", code)
	}
	// Nor read it through SQL.
	_, res := sqlPost(t, h, q(`SELECT id FROM workflow_run_secrets`))
	if len(res.Rows) != 0 {
		t.Fatalf("first account reads other's secrets: %+v", res.Rows)
	}
}

// Storing secrets on a human sign-off step goes through the same reply path as a plain reply:
// "approve" records signoff_approved, and the run's reply event keeps the summary, not the fetch commands.
func TestWorkflowSecretSubmitApprovesSignoff(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	hostKey, runID := setupRunningWorkflowWith(t, h, d, workflow.Step{ID: "signoff", Kind: workflow.KindSignoff,
		Title: "Human sign-off", Instructions: "Ask for approval.", RequireHumanSignoff: true})
	ctx := context.Background()
	if code, msg := moveAny(t, h, hostKey, runID, map[string]any{"move": "ask", "note": "Approve and give me the deploy token.",
		"secrets": []map[string]string{{"name": "Deploy token"}}}); code != http.StatusOK {
		t.Fatalf("ask move = %d %q", code, msg)
	}
	id := secretIDs(t, d, runID)[0]
	body, _ := json.Marshal(map[string]any{"secrets": []map[string]string{{"id": id, "value": "tok_NEVER_LEAK_SIGNOFF"}}, "approve": true})
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/secrets", string(body), sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /secrets approve = %d %s", rec.Code, rec.Body.String())
	}
	var approved, reply, cmdText string
	if err := d.Owner.QueryRow(ctx, `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'signoff_approved'`, runID).Scan(&approved); err != nil {
		t.Fatalf("no signoff_approved event: %v", err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'reply'`, runID).Scan(&reply); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(reply, `Stored 1 secret(s) in Intelligence: "Deploy token"`) || strings.Contains(reply, "intelligence secret") || approved != reply {
		t.Errorf("reply event %q, signoff_approved %q: want the stored summary", reply, approved)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT args->>'text' FROM commands WHERE kind = 'send_message' ORDER BY created_at DESC LIMIT 1`).Scan(&cmdText); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmdText, "explicitly approved") || !strings.Contains(cmdText, "intelligence secret env --run "+runID) || strings.Contains(cmdText, "tok_NEVER_LEAK_SIGNOFF") {
		t.Errorf("orchestrator message = %q", cmdText)
	}
	assertNoLeak(t, d, runID, map[string]string{"orchestrator message": cmdText}, "tok_NEVER_LEAK_SIGNOFF")
}

// A plain reply to an ask for secrets dismisses them, and says so: the orchestrator's resume
// prompt names every dismissed secret and tells it to ask again, and the run records a
// secrets_dismissed event naming them (never a value).
func TestWorkflowPlainReplyTellsOrchestratorSecretsWereDismissed(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	hostKey, runID := setupRunningWorkflow(t, h, d)
	ctx := context.Background()
	if code, msg := moveAny(t, h, hostKey, runID, map[string]any{"move": "ask", "note": "Mint the two client gateway tokens, then say done.",
		"secrets": []map[string]string{{"name": "Gateway token alpha"}, {"name": "Gateway token beta"}}}); code != http.StatusOK {
		t.Fatalf("ask move = %d %q", code, msg)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply", `{"text":"done, minted both"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("plain reply = %d %s", rec.Code, rec.Body.String())
	}
	if readRun(t, h, runID)["status"] != workflow.Running {
		t.Fatal("run did not resume after the plain reply")
	}
	var cmdText string
	if err := d.Owner.QueryRow(ctx, `SELECT args->>'text' FROM commands WHERE kind = 'send_message' ORDER BY created_at DESC LIMIT 1`).Scan(&cmdText); err != nil {
		t.Fatal(err)
	}
	want := `Zach replied without providing the requested secret(s) "Gateway token alpha", "Gateway token beta"; they were dismissed. Ask again with --secret if you still need them.`
	if !strings.Contains(cmdText, "done, minted both") || !strings.Contains(cmdText, want) {
		t.Errorf("orchestrator message = %q, want it to contain %q", cmdText, want)
	}
	var events []string
	rows, err := d.Owner.Query(ctx, `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'secrets_dismissed'`, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		events = append(events, s)
	}
	if len(events) != 1 || events[0] != `Dismissed 2 requested secret(s) without values: "Gateway token alpha", "Gateway token beta"` {
		t.Errorf("secrets_dismissed events = %q", events)
	}
	var pending int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND (status <> 'dismissed' OR ciphertext IS NOT NULL)`, runID).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("%d secret rows not dismissed (%v)", pending, err)
	}
	page := call(t, h, http.MethodGet, "/workflow-runs/"+runID, "", nil).Body.String()
	if !strings.Contains(page, "Dismissed 2 requested secret(s) without values") {
		t.Error("run page does not show the secrets_dismissed event")
	}
	// A reply with no pending secrets says nothing about them.
	if code, msg := moveAny(t, h, hostKey, runID, map[string]any{"move": "ask", "note": "Anything else?"}); code != http.StatusOK {
		t.Fatalf("second ask = %d %q", code, msg)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/reply", `{"text":"no"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("second reply = %d %s", rec.Code, rec.Body.String())
	}
	if err := d.Owner.QueryRow(ctx, `SELECT args->>'text' FROM commands WHERE kind = 'send_message' ORDER BY created_at DESC LIMIT 1`).Scan(&cmdText); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cmdText, "without providing") {
		t.Errorf("second orchestrator message mentions dismissed secrets: %q", cmdText)
	}
}

const inputSecret = "aB3$kL9!mN2@pQ7#rS5%tV8^"

// inputRig is a run, and everyone who can send it more input.
type inputRig struct {
	t                  *testing.T
	h                  http.Handler
	d                  dbtest.DB
	host               *rawHost
	key, wf, turn, run string
	mcp, api, token    string
}

func newInputRig(t *testing.T, box *secretbox.Box) *inputRig {
	t.Helper()
	h, d := dbServerWithSecrets(t, box)
	g := &inputRig{t: t, h: h, d: d, host: sendReport(t, h, wfReport()), key: keyOf(t, h, "host-1")}
	def := workflow.Starting
	def.APITrigger = true
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	g.wf = createWorkflow(t, h, def)
	_, g.turn, _ = setupBotWithSession(t, h, g.key, "input-bot", "Input Bot", g.wf, []string{"input"}, "7d")
	_, g.token = issueAgentToken(t, h, g.key, `{"scope":"all","actions":["input"],"ttl":"1h"}`)
	_, g.api = issueAPIKey(t, h, g.wf, "caller")
	ts := h.(*testServer)
	mcp, err := ts.store.CreateMCPToken(t.Context(), ts.acct)
	if err != nil {
		t.Fatal(err)
	}
	g.mcp = mcp.Token
	g.run = startRun(t, h, g.wf, "Add a weekly restore drill")
	return g
}

func (g *inputRig) start() {
	g.t.Helper()
	succeed(g.t, g.host, g.host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
}

// inputSenders is who can send a run more input, and how the orchestrator is told of each.
var inputSenders = map[string]string{
	"browser":     "Zach sent",
	"host key":    `agent agent-helper on host "host-1"`,
	"MCP token":   "MCP token ",
	"API key":     `API key "caller"`,
	"agent token": "agent agent-helper with Zach's agent approval token",
	"bot session": "agent bot:input-bot with Zach's agent approval token",
}

// send has sender send text to the run: the answer's status and body.
func (g *inputRig) send(sender, text string) (int, string) {
	g.t.Helper()
	body, path := mustJSON(g.t, map[string]string{"text": text}), "/api/workflow-runs/"+g.run+"/input"
	var rec *httptest.ResponseRecorder
	switch sender {
	case "browser":
		rec = call(g.t, g.h, http.MethodPost, path, body, sameOriginFetch)
	case "host key":
		rec = call(g.t, anon(g.h), http.MethodPost, path, body, hostJSON(g.key))
	case "API key":
		rec = callAPI(g.t, g.h, http.MethodPost, "/api/workflow-api/runs/"+g.run+"/input", g.api, body)
	case "agent token":
		rec = call(g.t, anon(g.h), http.MethodPost, "/api/agent-token/runs/"+g.run+"/input", body, tokenJSON(g.token))
	case "bot session":
		rec = call(g.t, anon(g.h), http.MethodPost, "/api/bot-turns/"+g.turn+"/runs/"+g.run+"/input", body, hostJSON(g.key))
	case "MCP token":
		failed, text := mcpCall(g.t, g.h, g.mcp, "workflow_input", map[string]string{"runId": g.run, "text": text})
		if failed {
			return http.StatusBadRequest, text
		}
		return http.StatusOK, text
	}
	return rec.Code, rec.Body.String()
}

// wantSealed checks that text, what the orchestrator gets, names the sender and how to fetch the secret
// called name, that the host can fetch it, and that nothing else holds it.
func (g *inputRig) wantSealed(sender, text, name, value string) {
	g.t.Helper()
	for _, want := range []string{inputSenders[sender], "looked like a secret", `"` + name + `"`, "intelligence secret env --run " + g.run, "Never print"} {
		if !strings.Contains(text, want) {
			g.t.Errorf("%s: the orchestrator's message lacks %q: %s", sender, want, text)
		}
	}
	if sender != "browser" && strings.Contains(text, "Zach sent") {
		g.t.Errorf("%s: the message says it is Zach's: %s", sender, text)
	}
	if code, got, msg := fetchSecretAs(g.t, g.h, g.key, g.run, name); code != http.StatusOK || got != value {
		g.t.Errorf("%s: fetching %s = %d %s", sender, name, code, msg)
	}
	assertNoLeak(g.t, g.d, g.run, map[string]string{"the orchestrator's message": text}, inputSecret)
}

// TestInputThatLooksLikeASecretIsSealed: whoever sends a working run more input that looks like a secret, it is
// stored as one: no event and no command to the host holds it, the orchestrator is told who sent it and how
// to fetch it, and the sender that the words did not go as text. Other input goes as it is.
func TestInputThatLooksLikeASecretIsSealed(t *testing.T) {
	t.Parallel()
	for sender := range inputSenders {
		t.Run(sender, func(t *testing.T) {
			t.Parallel()
			logs := captureServerLog(t)
			g := newInputRig(t, testSecretBox(t))
			g.start()
			value := "The staging login is " + inputSecret
			code, answer := g.send(sender, value)
			if code/100 != 2 {
				t.Fatalf("input = %d %s", code, answer)
			}
			if sender != "browser" && !strings.Contains(strings.ReplaceAll(answer, `\"`, `"`), `"storedAsSecret":true`) {
				t.Errorf("the answer does not say it was stored as a secret: %s", answer)
			}
			cmd := g.host.command()
			g.wantSealed(sender, commandText(t, cmd), "Input credential", value)
			assertNoLeak(t, g.d, g.run, map[string]string{"the answer": answer, "the log": logs(),
				"the run page": get(t, g.h, "/workflow-runs/"+g.run, nil).Body.String()}, inputSecret)
			succeed(t, g.host, cmd, `{}`)

			const plain = "Please keep docs/plan-2026.md as it is."
			if code, answer := g.send(sender, plain); code/100 != 2 || strings.Contains(strings.ReplaceAll(answer, `\"`, `"`), `"storedAsSecret":true`) {
				t.Fatalf("plain input = %d %s", code, answer)
			}
			if text := commandText(t, g.host.command()); !strings.Contains(text, plain) {
				t.Errorf("plain input arrived as %s", text)
			}
		})
	}
}

// TestSealedInputToAQueuedRun: input sent before the orchestrator starts reaches it the same way, each secret
// under a name of its own.
func TestSealedInputToAQueuedRun(t *testing.T) {
	t.Parallel()
	g := newInputRig(t, testSecretBox(t))
	first, second := "First "+inputSecret, "Second "+inputSecret
	for sender, text := range map[string]string{"host key": first, "browser": "Mind the tests."} {
		if code, answer := g.send(sender, text); code/100 != 2 {
			t.Fatalf("input = %d %s", code, answer)
		}
	}
	if code, answer := g.send("agent token", second); code != http.StatusOK {
		t.Fatalf("input = %d %s", code, answer)
	}
	start := g.host.command()
	if s := string(start.Args); strings.Contains(s, "Zach attached") || strings.Contains(s, "Input credential") {
		t.Errorf("the orchestrator's start speaks of the secrets: %s", s)
	}
	succeed(t, g.host, start, `{"workspaceId":"w-run","agentId":"orch-1"}`)
	text := commandText(t, nextMessage(t, g.host))
	g.wantSealed("host key", text, "Input credential", first)
	g.wantSealed("agent token", text, "Input credential 2", second)
	if !strings.Contains(text, "Mind the tests.") {
		t.Errorf("the plain input is missing: %s", text)
	}
}

// TestSealedInputLeavesTheOpenAsk: input answers no question, so the secret asked for ahead stays asked for.
func TestSealedInputLeavesTheOpenAsk(t *testing.T) {
	t.Parallel()
	g := newInputRig(t, testSecretBox(t))
	g.start()
	if code, msg := moveAny(t, g.h, g.key, g.run, workflow.Move{Move: "ask", ForStep: workflow.Starting.Steps[1].ID, Note: "I need the login.", BlockedBy: "credential"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	if code, answer := g.send("host key", inputSecret); code != http.StatusOK {
		t.Fatalf("input = %d %s", code, answer)
	}
	g.wantSealed("host key", commandText(t, nextMessage(t, g.host)), "Input credential", inputSecret)
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND name = 'Credential' AND status = 'pending'`, g.run); n != 1 {
		t.Errorf("%d secrets asked for, want the one", n)
	}
}

// TestSealedInputGoesAgainWithItsSender: a message that did not arrive goes again with the next one, and still
// says who sent it and how to fetch it.
func TestSealedInputGoesAgainWithItsSender(t *testing.T) {
	t.Parallel()
	g := newInputRig(t, testSecretBox(t))
	g.start()
	if code, answer := g.send("bot session", inputSecret); code != http.StatusOK {
		t.Fatalf("input = %d %s", code, answer)
	}
	failCommand(t, g.host, g.host.command(), "not connected to the Paseo daemon")
	if code, answer := g.send("browser", "Carry on."); code != http.StatusNoContent {
		t.Fatalf("input = %d %s", code, answer)
	}
	g.wantSealed("bot session", commandText(t, nextMessage(t, g.host)), "Input credential", inputSecret)
}

// TestSealedInputNamesItsFiles: the files sent with input that is stored as a secret still reach the orchestrator.
func TestSealedInputNamesItsFiles(t *testing.T) {
	t.Parallel()
	g := newInputRig(t, testSecretBox(t))
	g.start()
	body := mustJSON(t, map[string]any{"text": inputSecret, "attachments": []workflow.APIAttachment{{Name: "note.txt", Data: []byte("Mind the tests.")}}})
	if rec := callAPI(t, g.h, http.MethodPost, "/api/workflow-api/runs/"+g.run+"/input", g.api, body); rec.Code != http.StatusOK {
		t.Fatalf("input = %d %s", rec.Code, rec.Body)
	}
	var id string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT id::text FROM attachments WHERE name = 'note.txt'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	text := commandText(t, nextMessage(t, g.host))
	if !strings.Contains(text, "Attached to it:\nFile (note.txt;") || !strings.Contains(text, id) {
		t.Errorf("the orchestrator's message does not name the file %s: %s", id, text)
	}
	g.wantSealed("API key", text, "Input credential", inputSecret+"\n\n[attachment:"+id+"]")
}

// TestSecretInputIsRefusedWhenItCannotBeSealed: with no secret storage, or past a secret's size, the input is
// refused with where a secret goes, and nothing keeps it.
func TestSecretInputIsRefusedWhenItCannotBeSealed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		box  *secretbox.Box
		text string
	}{
		"no storage": {nil, inputSecret},
		"too long":   {testSecretBox(t), inputSecret + strings.Repeat(" word", 14<<10)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newInputRig(t, tc.box)
			g.start()
			for sender := range inputSenders {
				code, answer := g.send(sender, tc.text)
				if code != http.StatusBadRequest || !strings.Contains(answer, "looks like a secret") || !strings.Contains(answer, "secret field") {
					t.Errorf("%s: input = %d %s, want 400 with where a secret goes", sender, code, answer)
				}
				assertNoLeak(t, g.d, g.run, map[string]string{"the answer": answer}, inputSecret)
			}
			if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'input'`, g.run); n != 0 {
				t.Errorf("%d inputs recorded, want none", n)
			}
			if code, answer := g.send("browser", "Mind the tests."); code != http.StatusNoContent {
				t.Errorf("plain input = %d %s", code, answer)
			}
		})
	}
}

// TestSecretReplyNamesWhoSentIt: the message about a sealed reply says who replied.
func TestSecretReplyNamesWhoSentIt(t *testing.T) {
	t.Parallel()
	for _, sender := range []string{"browser", "API key"} {
		t.Run(sender, func(t *testing.T) {
			t.Parallel()
			g := newInputRig(t, testSecretBox(t))
			g.start()
			if code, msg := moveAny(t, g.h, g.key, g.run, workflow.Move{Move: "ask", Note: "Which one?"}); code != http.StatusOK {
				t.Fatalf("ask = %d %s", code, msg)
			}
			body, _ := json.Marshal(map[string]string{"text": inputSecret})
			who := "Zach replied with a value"
			if sender == "browser" {
				if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+g.run+"/reply", string(body), sameOriginFetch); rec.Code != http.StatusNoContent {
					t.Fatalf("reply = %d %s", rec.Code, rec.Body)
				}
			} else {
				who = `API key "caller" (not Zach directly) replied with a value`
				if rec := callAPI(t, g.h, http.MethodPost, "/api/workflow-api/runs/"+g.run+"/reply", g.api, string(body)); rec.Code != http.StatusOK {
					t.Fatalf("reply = %d %s", rec.Code, rec.Body)
				}
			}
			if text := commandText(t, nextMessage(t, g.host)); !strings.Contains(text, who) {
				t.Errorf("message = %s, want %q", text, who)
			}
		})
	}
}
