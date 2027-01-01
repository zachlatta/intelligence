package web

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/timing"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestAuditEndToEndHostRemovalTodayCase exercises the primary scenario: a host with saved agent
// chats and a broker_lease_hosts entry is removed in a signed-in browser, and one documented SQL
// query against audit_log returns who removed it, when, which browser session, device, client IP,
// which host, and how many saved chats went with it.
func TestAuditEndToEndHostRemovalTodayCase(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.SecretBox = testSecretBox(t) })

	// Create a real user and sign in from Chrome on Mac with a known client IP.
	signUpHeaders := map[string]string{
		"Sec-Fetch-Site":  "same-origin",
		"User-Agent":      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		"X-Forwarded-For": "203.0.113.55",
	}
	rec := call(t, anon(h), http.MethodPost, "/api/accounts", `{"username":"alice","password":"correct-horse-battery-staple"}`, signUpHeaders)
	if rec.Code != http.StatusCreated {
		t.Fatalf("sign up: %d %s", rec.Code, rec.Body)
	}
	var aliceAcct struct{ ID int64 }
	if err := json.Unmarshal(rec.Body.Bytes(), &aliceAcct); err != nil {
		t.Fatal(err)
	}
	aliceCookies := rec.Result().Cookies()

	// Enroll & claim host-alpha, collect its key, report workspaces/agents, save 2 transcripts,
	// and register host-alpha in broker_lease_hosts.
	enrollRec := call(t, anon(h), http.MethodPost, "/api/host-enrollments", `{"host":"host-alpha"}`, nil)
	if enrollRec.Code != http.StatusCreated {
		t.Fatalf("enroll: %d %s", enrollRec.Code, enrollRec.Body)
	}
	var enr struct{ ID, Code, Secret string }
	if err := json.Unmarshal(enrollRec.Body.Bytes(), &enr); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/host-enrollments/claim", `{"code":"`+enr.Code+`"}`, signUpHeaders, aliceCookies...); rec.Code != http.StatusOK {
		t.Fatalf("claim: %d %s", rec.Code, rec.Body)
	}
	keyRec := call(t, anon(h), http.MethodPost, "/api/host-enrollments/"+enr.ID+"/key", "", map[string]string{
		"Authorization":   "Bearer " + enr.Secret,
		"X-Forwarded-For": "198.51.100.12",
	})
	if keyRec.Code != http.StatusOK {
		t.Fatalf("collect key: %d %s", keyRec.Code, keyRec.Body)
	}
	// Seed hosts with 3 schedules of its own, 2 saved transcripts and a broker_lease_hosts entry.
	ctx := t.Context()
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen, engine_schedules) VALUES ('host-alpha', now(), '[{"id": "s1"}, {"id": "s2"}, {"id": "s3"}]')`); err != nil {
		t.Fatal(err)
	}
	for _, agentID := range []string{"agent-chat-1", "agent-chat-2"} {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-alpha', $1, 'e1', now())`, agentID); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, at, item)
			VALUES ('host-alpha', $1, 0, 1, now(), '{"kind":"user_message","text":"private chat"}'::jsonb)`, agentID); err != nil {
			t.Fatal(err)
		}
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/broker/hosts", `{"host":"host-alpha","providers":["claude"]}`, signUpHeaders, aliceCookies...); rec.Code != http.StatusOK {
		t.Fatalf("set broker lease host: %d %s", rec.Code, rec.Body)
	}

	// Capture Alice's non-secret session UUID before removal.
	var wantSessionID string
	if err := d.Owner.QueryRow(ctx, `SELECT id::text FROM sessions WHERE account_id = $1`, aliceAcct.ID).Scan(&wantSessionID); err != nil {
		t.Fatalf("lookup session id: %v", err)
	}

	// Remove host-alpha from Chrome on Mac.
	if rec := call(t, anon(h), http.MethodDelete, "/api/hosts/host-alpha", "", signUpHeaders, aliceCookies...); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/hosts/host-alpha: %d %s", rec.Code, rec.Body)
	}

	// Verify broker_lease_hosts row was removed in the same transaction.
	var remainingLeaseHosts int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM broker_lease_hosts WHERE host = 'host-alpha'`).Scan(&remainingLeaseHosts); err != nil {
		t.Fatal(err)
	}
	if remainingLeaseHosts != 0 {
		t.Fatalf("broker_lease_hosts remaining = %d, want 0", remainingLeaseHosts)
	}

	// The README's first example query, as documented, says who, when, from where, which host and
	// how many saved chats went with it.
	rec = call(t, anon(h), http.MethodPost, "/api/sql", q(documentedAuditQuery(t, "../../README.md", 0, "host-alpha")), signUpHeaders, aliceCookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("SQL query: %d %s", rec.Code, rec.Body)
	}
	var res sqlResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	removal := map[string]any{}
	seen := []string{}
	for _, row := range res.Rows {
		named := map[string]any{}
		for i, c := range res.Columns {
			named[c.Name] = row[i]
		}
		action := fmt.Sprint(named["action"])
		seen = append(seen, action)
		if action == "host.remove" {
			removal = named
		}
	}
	for column, want := range map[string]any{
		"actor_kind": "browser", "actor_id": "alice", "object_id": "host-alpha", "result": "done",
		"session_id": wantSessionID, "device": "Chrome on Mac", "client_addr": "203.0.113.55",
	} {
		if removal[column] != want {
			t.Errorf("%s = %v, want %v", column, removal[column], want)
		}
	}
	at, err := time.Parse(time.RFC3339Nano, fmt.Sprint(removal["created_at"]))
	if err != nil || time.Since(at).Abs() > time.Minute {
		t.Errorf("created_at = %v (%v), want now", removal["created_at"], err)
	}
	counts, _ := json.Marshal(removal["deleted_counts"])
	for _, want := range []string{`"transcripts":2`, `"schedules":3`, `"broker_lease_hosts":1`, `"host_keys":1`} {
		if !strings.Contains(strings.ReplaceAll(strings.ReplaceAll(string(counts), " ", ""), `\"`, `"`), want) {
			t.Errorf("deleted_counts = %s, want %s", counts, want)
		}
	}
	for _, want := range []string{"host.claim", "host_key.create", "broker_lease_host.set", "host_key.revoke"} {
		if !slices.Contains(seen, want) {
			t.Errorf("the host's history %v lacks %s", seen, want)
		}
	}
}

// documentedAuditQuery is the nth example query on audit_log in a document agents or people read,
// asked about host.
func documentedAuditQuery(t *testing.T, path string, n int, host string) string {
	t.Helper()
	doc, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var queries []string
	for _, block := range strings.Split(string(doc), "```sql\n")[1:] {
		query, _, _ := strings.Cut(block, "```")
		if strings.Contains(query, "FROM audit_log") {
			queries = append(queries, query)
		}
	}
	if len(queries) != 3 {
		t.Fatalf("%s has %d example queries on audit_log, want 3", path, len(queries))
	}
	return strings.ReplaceAll(queries[n], "example-host", host)
}

// TestDocumentedAuditQueriesRun runs every example query README and the MCP readme give agents.
func TestDocumentedAuditQueriesRun(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	for _, path := range []string{"../../README.md", "mcp_readme.md"} {
		for n := range 3 {
			if code, body := sqlPost(t, h, q(documentedAuditQuery(t, path, n, "host-1"))); code != http.StatusOK {
				t.Errorf("%s, query %d: %d %s", path, n+1, code, body.Error)
			}
		}
	}
}

// failAudits has d refuse every insert into audit_events until the test ends.
func failAudits(t *testing.T, d dbtest.DB) {
	t.Helper()
	if _, err := d.Owner.Exec(t.Context(), `CREATE FUNCTION fail_audit_insert() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'simulated audit failure'; END $$;
		CREATE TRIGGER fail_audit_insert BEFORE INSERT ON audit_events FOR EACH ROW EXECUTE FUNCTION fail_audit_insert()`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Owner.Exec(context.Background(), `DROP TRIGGER IF EXISTS fail_audit_insert ON audit_events; DROP FUNCTION IF EXISTS fail_audit_insert()`)
	})
}

// TestAuditTransactionalRollbackOnInsertFailure proves that when inserting into audit_events
// fails, the enclosing state-changing transaction rolls back and the change does not happen.
func TestAuditTransactionalRollbackOnInsertFailure(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()

	sendReport(t, h, sampleReport) // host-1
	if _, err := ts.d.Owner.Exec(ctx, `INSERT INTO broker_lease_hosts (account_id, host, kind, providers, lease_hours, enabled, created_at, updated_at)
		VALUES ($1, 'host-1', 'host', ARRAY['claude'], 24, true, now(), now())`, ts.acct.ID); err != nil {
		t.Fatal(err)
	}

	failAudits(t, ts.d)

	// Attempt to remove host-1: must fail and roll back host_keys, hosts, and broker_lease_hosts.
	if rec := call(t, h, http.MethodDelete, "/api/hosts/host-1", "", sameOriginFetch); rec.Code != http.StatusInternalServerError {
		t.Fatalf("DELETE /api/hosts/host-1 with failing audit = %d %s, want 500", rec.Code, rec.Body)
	}
	var hasKey, hasHost, hasBrokerHost bool
	_ = ts.d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM host_keys WHERE host = 'host-1')`).Scan(&hasKey)
	_ = ts.d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hosts WHERE name = 'host-1')`).Scan(&hasHost)
	_ = ts.d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM broker_lease_hosts WHERE host = 'host-1')`).Scan(&hasBrokerHost)
	if !hasKey || !hasHost || !hasBrokerHost {
		t.Fatalf("host removal was not rolled back on audit failure: key=%v host=%v brokerHost=%v", hasKey, hasHost, hasBrokerHost)
	}

	// Attempt to create a workflow: must fail and roll back workflows table.
	wfBody := `{"name":"Rollback WF","description":"","definition":{"trigger":"task","host":"host-1","project":{"mode":"fixed","directory":"/w/app"},"orchestrator":{"provider":"claude","model":"opus","instructions":"go"},"steps":[{"id":"s1","kind":"step","title":"Do","instructions":"work"}]}}`
	if rec := call(t, h, http.MethodPost, "/api/workflows", wfBody, sameOriginFetch); rec.Code < 500 {
		t.Fatalf("POST /api/workflows with failing audit = %d %s, want 5xx", rec.Code, rec.Body)
	}
	var wfCount int
	_ = ts.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflows WHERE name = 'Rollback WF'`).Scan(&wfCount)
	if wfCount != 0 {
		t.Fatalf("workflow committed despite audit failure: count=%d", wfCount)
	}
}

// TestAuditRecordsRefusedAttemptsUpToALimit: a refused attempt is recorded with who tried and
// why, and a repeated one stops being recorded.
func TestAuditRecordsRefusedAttemptsUpToALimit(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	now := time.Now().UTC() // stands still, so no refusal is allowed for time passing
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = func() time.Time { return now } })
	ctx := t.Context()
	phone := map[string]string{
		"Sec-Fetch-Site":  "same-origin",
		"User-Agent":      "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 Version/18.1 Mobile Safari/604.1",
		"X-Forwarded-For": "198.51.100.77",
	}
	row := func(where string, args ...any) (n int, last string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, `SELECT count(*), coalesce(max(concat_ws('|', account_id, actor_kind, actor_id, action, object_type, object_id, device, client_addr, summary->>'reason')), '')
			FROM audit_events WHERE result = 'refused' AND `+where, args...).Scan(&n, &last); err != nil {
			t.Fatal(err)
		}
		return n, last
	}

	for i := range 15 {
		want := http.StatusUnauthorized
		if i >= 5 { // from then on the address has to wait
			want = http.StatusTooManyRequests
		}
		if rec := call(t, anon(h), http.MethodPost, "/api/session", `{"username":"`+h.acct.Username+`","password":"wrong-password-123456"}`, phone); rec.Code != want {
			t.Fatalf("bad sign-in %d = %d, want %d", i, rec.Code, want)
		}
	}
	want := fmt.Sprintf("%d|anonymous|%s|session.sign_in|session||Safari on iPhone|198.51.100.77|too_many_attempts", h.acct.ID, h.acct.Username)
	if n, got := row("action = 'session.sign_in'"); n != 10 || got != want {
		t.Fatalf("%d refused sign-ins recorded, the last %q; want 10 of %q", n, got, want)
	}

	// Someone types a password into the username field: it is not kept.
	phone["X-Forwarded-For"] = "198.51.100.78"
	call(t, anon(h), http.MethodPost, "/api/session", `{"username":"typed-my-password-here","password":"x"}`, phone)
	if n, got := row("summary->>'reason' = 'unknown_username'"); n != 1 || strings.Contains(got, "typed-my-password") {
		t.Fatalf("sign-in with an unknown username recorded %d times, as %q", n, got)
	}

	for name, c := range map[string]struct {
		h             http.Handler
		method, path  string
		body          string
		header        map[string]string
		code          int
		where, wanted string
	}{
		"a host of nobody": {h, "DELETE", "/api/hosts/not-mine", "", sameOriginFetch, 404, "object_id = 'not-mine'",
			fmt.Sprintf("%d|browser|%s|host.remove|host|not-mine", h.acct.ID, h.acct.Username)},
		"a workflow of nobody": {h, "DELETE", "/api/workflows/00000000-0000-4000-8000-000000000009", "", sameOriginFetch, 404, "action = 'request.refused' AND object_id LIKE '%/api/workflows/%'",
			fmt.Sprintf("%d|browser|%s|request.refused|route|DELETE /api/workflows/00000000-0000-4000-8000-000000000009", h.acct.ID, h.acct.Username)},
		"no session": {anon(h), "DELETE", "/api/hosts/host-7", "", sameOriginFetch, 401, "object_id = 'DELETE /api/hosts/host-7'",
			"anonymous||request.refused|route|DELETE /api/hosts/host-7"},
		"another site": {h, "DELETE", "/api/hosts/host-8", "", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403, "object_id = 'DELETE /api/hosts/host-8'",
			"anonymous||request.refused|route|DELETE /api/hosts/host-8"},
		"a bad host key": {anon(h), "POST", "/api/agent-tokens", "{}", map[string]string{"Authorization": "Bearer ibk_not-a-key"}, 401, "object_id = 'POST /api/agent-tokens'",
			"anonymous||request.refused|route|POST /api/agent-tokens"},
	} {
		if rec := call(t, c.h, c.method, c.path, c.body, c.header); rec.Code != c.code {
			t.Errorf("%s: %d %s, want %d", name, rec.Code, rec.Body, c.code)
		}
		if n, got := row(c.where); n != 1 || !strings.HasPrefix(got, c.wanted) {
			t.Errorf("%s: recorded %d times, as %q; want once as %q", name, n, got, c.wanted)
		}
	}

	// A malformed request changes nothing and is not an attempt.
	call(t, h, http.MethodPost, "/api/hosts/host-1/archived", `{"archived":`, sameOriginFetch)
	if n, got := row("object_id LIKE '%/archived'"); n != 1 || !strings.Contains(got, "not found") { // host-1 is not joined yet
		t.Errorf("malformed request recorded %d times, as %q", n, got)
	}
}

// TestAuditLogNamesWhoActedInEveryTrail: the trails that audit_log reads beside audit_events say
// who acted, and a browser's session, device and address.
func TestAuditLogNamesWhoActedInEveryTrail(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, sampleReport)
	browser := map[string]string{
		"Sec-Fetch-Site":  "same-origin",
		"User-Agent":      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/131.0.0.0 Safari/537.36",
		"X-Forwarded-For": "203.0.113.10",
	}
	do := func(method, path, body string, header map[string]string, code int) map[string]any {
		t.Helper()
		rec := call(t, h, method, path, body, header)
		if rec.Code != code {
			t.Fatalf("%s %s: %d %s, want %d", method, path, rec.Code, rec.Body, code)
		}
		out := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	wf := do("POST", "/api/workflows", `{"name":"Tidy","description":"","definition":{"trigger":"task","host":"host-1","project":{"mode":"fixed","directory":"/w/app"},"orchestrator":{"provider":"claude","model":"opus","instructions":"go"},"steps":[{"id":"s1","kind":"step","title":"Do","instructions":"work"}]}}`, browser, 201)["id"].(string)
	id := proposeWorkflowUpdateForTest(t, h, ts.keyFor(t, "host-1"), wf, "Rename it", workflow.Definition{
		Trigger: "task", Project: workflow.Project{Mode: "fixed", Directory: "/w/app"}, Host: "host-1", Orchestrator: workflow.Orchestrator{Provider: "claude", Model: "opus", Instructions: "go"},
		Steps: []workflow.Step{{ID: "s1", Kind: "step", Title: "Do", Instructions: "work harder"}},
	})
	do("POST", "/api/workflow-proposals/"+id+"/approve", `{}`, browser, 200)
	do("PUT", "/api/bots/owner-rules", `{"content":"Be kind."}`, browser, 200)
	bot := do("POST", "/api/bots", `{"slug":"helper","name":"Helper","provider":"claude","model":"opus","bgProvider":"claude","bgModel":"haiku","host":"host-1"}`, browser, 201)["id"].(string)
	do("PUT", "/api/bots/"+bot+"/files", `{"path":"notes.md","content":"hello"}`, browser, 200)

	var session string
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text FROM sessions WHERE account_id = $1`, ts.acct.ID).Scan(&session); err != nil {
		t.Fatal(err)
	}
	who := "browser|" + ts.acct.Username + "|" + session + "|Chrome on Mac|203.0.113.10"
	for action, object := range map[string]string{
		"workflow_proposal.approved": id, "workflow.update": wf, "bot_owner_rules.update": fmt.Sprintf("account:%d", ts.acct.ID), "bot_file.write": bot + ":notes.md",
	} {
		var got string
		if err := d.Owner.QueryRow(t.Context(), `SELECT concat_ws('|', actor_kind, actor_id, session_id, device, client_addr) FROM audit_log
			WHERE action = $1 AND object_id = $2 ORDER BY created_at DESC LIMIT 1`, action, object).Scan(&got); err != nil {
			t.Errorf("%s of %s: %v", action, object, err)
			continue
		}
		if got != who {
			t.Errorf("%s was by %q, want %q", action, got, who)
		}
	}
}

// TestAuditPoint3ActionsAndNoSecrets exercises every required area in point 3 and verifies:
// (a) expected audit_events rows exist, (b) deleting bots/hosts preserves audit rows, and
// (c) no secret, password, token, cookie, hash, push key, or file/message body ever appears.
func TestAuditPoint3ActionsAndNoSecrets(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	pub, priv, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	vapid, err := webpush.ParseVAPID(pub, priv, "mailto:alerts@example.com")
	if err != nil {
		t.Fatal(err)
	}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.SecretBox = testSecretBox(t)
		c.VAPID = vapid
		fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
		c.DevboxReconciler = &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, Now: time.Now}
		c.DevboxDetector = &devbox.Detector{DB: d.Owner, Reconciler: c.DevboxReconciler, ProviderName: fake.Name(), Now: time.Now}
	})
	ctx := t.Context()

	// 1. Account creation + browser sign-in + session revocation + password change + sign-out.
	pw1 := "initial-super-secret-password-999"
	pw2 := "rotated-super-secret-password-888"
	browserHeaders := map[string]string{
		"Sec-Fetch-Site":  "same-origin",
		"User-Agent":      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/131.0.0.0 Safari/537.36",
		"X-Forwarded-For": "203.0.113.10",
	}
	rec := call(t, anon(h), http.MethodPost, "/api/accounts", `{"username":"owner","password":"`+pw1+`"}`, browserHeaders)
	if rec.Code != http.StatusCreated {
		t.Fatalf("signup: %d %s", rec.Code, rec.Body)
	}
	var acct struct{ ID int64 }
	_ = json.Unmarshal(rec.Body.Bytes(), &acct)
	cookies1 := rec.Result().Cookies()

	// Second session, then revoke it via DELETE /api/sessions/{id}.
	rec2 := call(t, anon(h), http.MethodPost, "/api/session", `{"username":"owner","password":"`+pw1+`"}`, browserHeaders)
	if rec2.Code != http.StatusNoContent {
		t.Fatalf("second sign-in: %d %s", rec2.Code, rec2.Body)
	}
	var secondSessID string
	if err := d.Owner.QueryRow(ctx, `SELECT id::text FROM sessions WHERE account_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`, acct.ID).Scan(&secondSessID); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, anon(h), http.MethodDelete, "/api/sessions/"+secondSessID, "", browserHeaders, cookies1...); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke session: %d %s", rec.Code, rec.Body)
	}

	// Change password (rotates sessions).
	recPW := call(t, anon(h), http.MethodPut, "/api/account/password", `{"current":"`+pw1+`","password":"`+pw2+`"}`, browserHeaders, cookies1...)
	if recPW.Code != http.StatusNoContent {
		t.Fatalf("change password: %d %s", recPW.Code, recPW.Body)
	}
	cookies := recPW.Result().Cookies()

	// 2. Host join, host key create & replace, intermittent, admission override, archive/unarchive, broker lease host.
	enrollAndCollect := func(host string) string {
		er := call(t, anon(h), http.MethodPost, "/api/host-enrollments", `{"host":"`+host+`"}`, nil)
		var e struct{ ID, Code, Secret string }
		_ = json.Unmarshal(er.Body.Bytes(), &e)
		if cr := call(t, anon(h), http.MethodPost, "/api/host-enrollments/claim", `{"code":"`+e.Code+`"}`, browserHeaders, cookies...); cr.Code != http.StatusOK {
			t.Fatalf("claim %s: %d %s", host, cr.Code, cr.Body)
		}
		kr := call(t, anon(h), http.MethodPost, "/api/host-enrollments/"+e.ID+"/key", "", map[string]string{"Authorization": "Bearer " + e.Secret})
		var k struct{ Key string }
		_ = json.Unmarshal(kr.Body.Bytes(), &k)
		return k.Key
	}
	hostKey1 := enrollAndCollect("host-beta")
	hostKey2 := enrollAndCollect("host-beta") // replaces key
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen) VALUES ('host-beta', now())`); err != nil {
		t.Fatal(err)
	}
	if r := call(t, anon(h), http.MethodPost, "/api/hosts/host-beta/intermittent", `{"intermittent":true}`, browserHeaders, cookies...); r.Code != http.StatusNoContent {
		t.Fatalf("intermittent: %d %s", r.Code, r.Body)
	}
	if r := call(t, anon(h), http.MethodPut, "/api/hosts/host-beta/admission", `{"maxConcurrentRuns":3}`, browserHeaders, cookies...); r.Code != http.StatusNoContent {
		t.Fatalf("admission put: %d %s", r.Code, r.Body)
	}
	if r := call(t, anon(h), http.MethodDelete, "/api/hosts/host-beta/admission", "", browserHeaders, cookies...); r.Code != http.StatusNoContent {
		t.Fatalf("admission delete: %d %s", r.Code, r.Body)
	}
	if r := call(t, anon(h), http.MethodPost, "/api/hosts/host-beta/archived", `{"archived":true}`, browserHeaders, cookies...); r.Code != http.StatusNoContent {
		t.Fatalf("archive: %d %s", r.Code, r.Body)
	}
	if r := call(t, anon(h), http.MethodPost, "/api/hosts/host-beta/archived", `{"archived":false}`, browserHeaders, cookies...); r.Code != http.StatusNoContent {
		t.Fatalf("unarchive: %d %s", r.Code, r.Body)
	}
	if r := call(t, anon(h), http.MethodPost, "/api/broker/hosts", `{"host":"host-beta","providers":["claude","codex"]}`, browserHeaders, cookies...); r.Code != http.StatusOK {
		t.Fatalf("broker host set: %d %s", r.Code, r.Body)
	}
	if r := call(t, anon(h), http.MethodDelete, "/api/broker/hosts/host-beta", "", browserHeaders, cookies...); r.Code != http.StatusOK {
		t.Fatalf("broker host remove: %d %s", r.Code, r.Body)
	}

	// 3. Tokens: MCP, SQL, Client Gateway (with spending limit cap_tokens), Agent approval tokens.
	mcpRec := call(t, anon(h), http.MethodPost, "/api/mcp-tokens", `{}`, browserHeaders, cookies...)
	var mcpTok struct{ ID, Token string }
	_ = json.Unmarshal(mcpRec.Body.Bytes(), &mcpTok)
	_ = call(t, anon(h), http.MethodDelete, "/api/mcp-tokens/"+mcpTok.ID, "", browserHeaders, cookies...)

	sqlTokRec := call(t, anon(h), http.MethodPost, "/api/sql-tokens", `{"name":"Warehouse","ttl_days":30}`, browserHeaders, cookies...)
	var sqlTok struct{ ID, Token string }
	_ = json.Unmarshal(sqlTokRec.Body.Bytes(), &sqlTok)
	_ = call(t, anon(h), http.MethodPost, "/api/sql-tokens/"+sqlTok.ID+"/revoke", `{}`, browserHeaders, cookies...)

	gwRec := call(t, anon(h), http.MethodPost, "/api/gateway-tokens", `{"name":"Laptop Client","host":"host-beta","providers":["claude"],"cap_tokens":500000,"budget_usd":25}`, browserHeaders, cookies...)
	var gwTok struct {
		ID    string `json:"credential_id"`
		Token string `json:"token"`
	}
	_ = json.Unmarshal(gwRec.Body.Bytes(), &gwTok)
	_ = call(t, anon(h), http.MethodPost, "/api/gateway-tokens/"+gwTok.ID+"/revoke", `{}`, browserHeaders, cookies...)

	hostBearer := map[string]string{"Authorization": "Bearer " + hostKey2}
	atReq := call(t, anon(h), http.MethodPost, "/api/agent-tokens", `{"scope":"all","actions":["input"],"ttl":"1h","reason":"assist"}`, hostBearer)
	if atReq.Code != http.StatusCreated {
		t.Fatalf("agent token request: %d %s", atReq.Code, atReq.Body)
	}
	var atResp struct {
		ID          string `json:"id"`
		ClaimSecret string `json:"claimSecret"`
	}
	_ = json.Unmarshal(atReq.Body.Bytes(), &atResp)
	// Pending poll (202) must NOT create audit rows.
	if poll := call(t, anon(h), http.MethodPost, "/api/agent-tokens/"+atResp.ID+"/claim", `{"claimSecret":"`+atResp.ClaimSecret+`"}`, hostBearer); poll.Code != http.StatusAccepted {
		t.Fatalf("pending claim: %d %s", poll.Code, poll.Body)
	}
	if appRec := call(t, anon(h), http.MethodPost, "/api/agent-tokens/"+atResp.ID+"/approve", `{}`, browserHeaders, cookies...); appRec.Code != http.StatusOK {
		t.Fatalf("approve agent token: %d %s", appRec.Code, appRec.Body)
	}
	claimRec := call(t, anon(h), http.MethodPost, "/api/agent-tokens/"+atResp.ID+"/claim", `{"claimSecret":"`+atResp.ClaimSecret+`"}`, hostBearer)
	var claimed struct{ Token string }
	_ = json.Unmarshal(claimRec.Body.Bytes(), &claimed)
	if revRec := call(t, anon(h), http.MethodPost, "/api/agent-tokens/"+atResp.ID+"/revoke", `{"reason":"done"}`, browserHeaders, cookies...); revRec.Code != http.StatusOK {
		t.Fatalf("revoke agent token: %d %s", revRec.Code, revRec.Body)
	}

	// 4. Connected devices (Web Push register + remove).
	pushEndpoint := "https://push.example.com/secret-endpoint-token-xyz"
	pushP256 := "BNcRdreALRFXTkOOUHK1EtK2wtaz5Ry4YfYCA_0QTpQtUbVlUls0VJXg7A8u-Ts1XbjhazAkj7I99e8QcYP7DkM"
	pushAuth := strings.Repeat("AQ", 11) // 16 bytes, base64url
	pushRec := call(t, anon(h), http.MethodPost, "/api/push-subscriptions",
		`{"endpoint":"`+pushEndpoint+`","keys":{"p256dh":"`+pushP256+`","auth":"`+pushAuth+`"}}`, browserHeaders, cookies...)
	if pushRec.Code != http.StatusCreated {
		t.Fatalf("push subscribe: %d %s", pushRec.Code, pushRec.Body)
	}
	var pushResp struct{ ID string }
	_ = json.Unmarshal(pushRec.Body.Bytes(), &pushResp)
	if delPush := call(t, anon(h), http.MethodDelete, "/api/push-subscriptions/"+pushResp.ID, "", browserHeaders, cookies...); delPush.Code != http.StatusNoContent {
		t.Fatalf("push delete: %d %s", delPush.Code, delPush.Body)
	}

	// 5. Bots create, update, file write (secret-content test), delete; verify audit rows remain.
	botCreate := call(t, anon(h), http.MethodPost, "/api/bots",
		`{"slug":"helper","name":"Helper Bot","provider":"claude","model":"opus","bgProvider":"claude","bgModel":"haiku","host":"host-beta"}`,
		browserHeaders, cookies...)
	if botCreate.Code != http.StatusCreated {
		t.Fatalf("bot create: %d %s", botCreate.Code, botCreate.Body)
	}
	var botResp struct{ ID string }
	_ = json.Unmarshal(botCreate.Body.Bytes(), &botResp)
	secretFileBody := "CONFIDENTIAL_BOT_FILE_CONTENT_DO_NOT_AUDIT_999"
	if bf := call(t, anon(h), http.MethodPut, "/api/bots/"+botResp.ID+"/files",
		`{"path":"notes.md","content":"`+secretFileBody+`"}`, browserHeaders, cookies...); bf.Code != http.StatusOK {
		t.Fatalf("bot file write: %d %s", bf.Code, bf.Body)
	}
	if bu := call(t, anon(h), http.MethodPut, "/api/bots/"+botResp.ID, `{"name":"Helper Bot Renamed"}`, browserHeaders, cookies...); bu.Code != http.StatusOK {
		t.Fatalf("bot update: %d %s", bu.Code, bu.Body)
	}
	if bd := call(t, anon(h), http.MethodDelete, "/api/bots/"+botResp.ID, "", browserHeaders, cookies...); bd.Code != http.StatusOK {
		t.Fatalf("bot delete: %d %s", bd.Code, bd.Body)
	}

	// 6. Workflows & workflow schedules create, update, pause, resume, delete.
	wfRec := call(t, anon(h), http.MethodPost, "/api/workflows",
		`{"name":"Daily Check","description":"desc","definition":{"trigger":"task","host":"host-beta","project":{"mode":"fixed","directory":"/w/app"},"orchestrator":{"provider":"claude","model":"opus","instructions":"go"},"steps":[{"id":"s1","kind":"step","title":"Step","instructions":"do work"}]}}`,
		browserHeaders, cookies...)
	if wfRec.Code != http.StatusCreated {
		t.Fatalf("workflow create: %d %s", wfRec.Code, wfRec.Body)
	}
	var wfResp struct{ ID string }
	_ = json.Unmarshal(wfRec.Body.Bytes(), &wfResp)
	if r := call(t, anon(h), http.MethodPut, "/api/workflows/"+wfResp.ID+"/default", `{"default":true}`, browserHeaders, cookies...); r.Code != http.StatusNoContent {
		t.Fatalf("workflow default: %d %s", r.Code, r.Body)
	}
	if r := call(t, anon(h), http.MethodPut, "/api/workflows/"+wfResp.ID,
		`{"name":"Daily Check v2","description":"desc2","definition":{"trigger":"task","host":"host-beta","project":{"mode":"fixed","directory":"/w/app"},"orchestrator":{"provider":"claude","model":"opus","instructions":"go"},"steps":[{"id":"s1","kind":"step","title":"Step","instructions":"do work"}]}}`,
		browserHeaders, cookies...); r.Code != http.StatusOK {
		t.Fatalf("workflow update: %d %s", r.Code, r.Body)
	}
	schedRec := call(t, anon(h), http.MethodPost, "/api/workflow-schedules",
		`{"workflowId":"`+wfResp.ID+`","name":"Every morning","input":"Run check","every":"1h"}`,
		browserHeaders, cookies...)
	if schedRec.Code != http.StatusCreated {
		t.Fatalf("schedule create: %d %s", schedRec.Code, schedRec.Body)
	}
	var schedResp struct{ ID string }
	_ = json.Unmarshal(schedRec.Body.Bytes(), &schedResp)
	_ = call(t, anon(h), http.MethodPost, "/api/workflow-schedules/"+schedResp.ID+"/pause", `{}`, browserHeaders, cookies...)
	_ = call(t, anon(h), http.MethodPost, "/api/workflow-schedules/"+schedResp.ID+"/resume", `{}`, browserHeaders, cookies...)
	_ = call(t, anon(h), http.MethodDelete, "/api/workflow-schedules/"+schedResp.ID, "", browserHeaders, cookies...)
	_ = call(t, anon(h), http.MethodDelete, "/api/workflows/"+wfResp.ID, "", browserHeaders, cookies...)

	// Spending limits.
	if r := call(t, anon(h), http.MethodPost, "/api/devbox/quote-defaults", `{"maxHourlyUsd":0.4}`, browserHeaders, cookies...); r.Code >= 300 {
		t.Fatalf("spending limit: %d %s", r.Code, r.Body)
	}
	if r := call(t, anon(h), http.MethodPost, "/api/devbox/quote-defaults", `{}`, browserHeaders, cookies...); r.Code >= 300 {
		t.Fatalf("clear spending limit: %d %s", r.Code, r.Body)
	}

	// 7. Server bulk cleanup: timing.Prune.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO http_requests (at, method, route, status, duration_ms)
		VALUES (now() - interval '45 days', 'GET', '/healthz', 200, 1.0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := timing.Prune(ctx, d.Owner, time.Now()); err != nil {
		t.Fatal(err)
	}

	// 8. Sign out.
	if r := call(t, anon(h), http.MethodDelete, "/api/session", "", browserHeaders, cookies...); r.Code != http.StatusNoContent {
		t.Fatalf("sign out: %d %s", r.Code, r.Body)
	}

	// Verify all expected actions were recorded in audit_events.
	rows, err := d.Owner.Query(ctx, `SELECT action, summary::text, deleted_counts::text, device, client_addr FROM audit_events`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	actions := map[string]int{}
	var allAuditText strings.Builder
	for rows.Next() {
		var act, sum, del, dev, ip string
		if err := rows.Scan(&act, &sum, &del, &dev, &ip); err != nil {
			t.Fatal(err)
		}
		actions[act]++
		allAuditText.WriteString(act + " " + sum + " " + del + " " + dev + " " + ip + "\n")
	}
	wantActions := []string{
		"account.create", "session.sign_in", "session.revoke", "account.password_change", "session.revoke_all", "session.sign_out",
		"host.claim", "host_key.create", "host_key.replace", "host.update", "host.admission_update", "host.admission_clear",
		"host.archive", "host.unarchive", "broker_lease_host.set", "broker_lease_host.remove",
		"mcp_token.create", "mcp_token.revoke", "sql_token.create", "sql_token.revoke",
		"gateway_token.create", "gateway_token.revoke",
		"agent_token.request", "agent_token.approve", "agent_token.claim", "agent_token.revoke",
		"device.register", "device.remove",
		"bot.create", "bot.update", "bot.delete",
		"workflow.create", "workflow.set_default", "workflow.update", "workflow.delete",
		"workflow_schedule.create", "workflow_schedule.pause", "workflow_schedule.resume", "workflow_schedule.delete",
		"spending_limit.update", "spending_limit.clear", "server_cleanup.prune_request_timings",
	}
	for _, want := range wantActions {
		if actions[want] == 0 {
			t.Errorf("missing audit_events row for action %q (got actions: %v)", want, actions)
		}
	}

	// Also verify secrets / file bodies never appear in audit_events OR audit_log view!
	var viewBlob string
	if err := d.Owner.QueryRow(ctx, `SELECT coalesce(string_agg(summary::text || ' ' || object_id || ' ' || actor_id, E'\n'), '') FROM audit_log`).Scan(&viewBlob); err != nil {
		t.Fatal(err)
	}
	combined := allAuditText.String() + "\n" + viewBlob
	forbiddenSecrets := []string{
		pw1, pw2, hostKey1, hostKey2, mcpTok.Token, sqlTok.Token, gwTok.Token,
		atResp.ClaimSecret, claimed.Token, pushEndpoint, pushP256, pushAuth, secretFileBody,
	}
	for i, sec := range forbiddenSecrets {
		if sec == "" {
			t.Errorf("secret %d was never made, so nothing shows it is left out", i)
		} else if strings.Contains(combined, sec) {
			t.Errorf("secret %d is in the audit log", i)
		}
	}
}

// TestAuditAccountSeparationAndUnifiedView verifies two accounts each see their own audit_events
// and domain trail rows in audit_log and never each other's.
func TestAuditAccountSeparationAndUnifiedView(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()

	bob := extraAccountFor(t, ts, "bob")
	asBob := sessionFor(t, ts.store, bob)
	joinHost(t, ts.store, bob, "bob-only-host")

	// Alice generates an audit_events row and a bot_file_revisions row.
	if _, err := ts.d.Owner.Exec(ctx, `INSERT INTO audit_events (account_id, actor_kind, actor_id, action, object_type, object_id, result)
		VALUES ($1, 'browser', $2, 'host.update', 'host', 'alice-only-host', 'done')`, ts.acct.ID, ts.acct.Username); err != nil {
		t.Fatal(err)
	}
	// Bob generates a secret_events row.
	if _, err := ts.d.Owner.Exec(ctx, `INSERT INTO secret_events (account_id, kind, host, secret_name)
		VALUES ($1, 'mint', 'bob-only-host', 'bob/SECRET')`, bob.ID); err != nil {
		t.Fatal(err)
	}

	// Query audit_log as Alice: sees alice-only-host, never bob-only-host or bob/SECRET.
	_, alices := sqlPost(t, h, q(`SELECT source, object_id FROM audit_log ORDER BY created_at DESC LIMIT 100`))
	aliceOut := fmt.Sprint(alices.Rows)
	if !strings.Contains(aliceOut, "alice-only-host") {
		t.Fatalf("alice did not see her own audit_log row: %s", aliceOut)
	}
	if strings.Contains(aliceOut, "bob-only-host") || strings.Contains(aliceOut, "bob/SECRET") {
		t.Fatalf("alice saw bob's audit_log rows: %s", aliceOut)
	}

	// Query audit_log as Bob: sees bob/SECRET (from secret_events) and bob-only-host, never alice-only-host.
	bobRec := call(t, h, http.MethodPost, "/api/sql", q(`SELECT source, object_id FROM audit_log ORDER BY created_at DESC LIMIT 100`), sameOriginFetch, asBob)
	if bobRec.Code != http.StatusOK {
		t.Fatalf("bob sql: %d %s", bobRec.Code, bobRec.Body)
	}
	bobOut := bobRec.Body.String()
	if !strings.Contains(bobOut, "bob/SECRET") || !strings.Contains(bobOut, "secret_events") {
		t.Fatalf("bob did not see secret_events in audit_log: %s", bobOut)
	}
	if strings.Contains(bobOut, "alice-only-host") {
		t.Fatalf("bob saw alice's audit_log rows: %s", bobOut)
	}
}

// TestAuditRecordsChatsDeletedWithArchivedAgents: a host's report of agents it archived deletes
// their saved chats, which the log says, and an ordinary report writes nothing.
func TestAuditRecordsChatsDeletedWithArchivedAgents(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, sampleReport)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'archived-agent', 'e1', now())`); err != nil {
		t.Fatal(err)
	}
	sendReport(t, h, sampleReport)
	sendReport(t, h, sampleReport)
	var rows, chats int
	var mine bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*), sum((deleted_counts->>'transcripts')::int), bool_and(account_id = $1 AND object_id = 'host-1')
		FROM audit_events WHERE action = 'server_cleanup.remove_chats'`, h.(*testServer).acct.ID).Scan(&rows, &chats, &mine); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || chats != 1 || !mine {
		t.Fatalf("%d rows for %d deleted chats (the account's own: %v), want 1 for 1", rows, chats, mine)
	}
}

// TestAuditKeylessHostReportShowsNothingToOthers: a host whose key is gone may still report on its
// open stream. The chats that report deletes are its account's to know of, and nobody else's.
func TestAuditKeylessHostReportShowsNothingToOthers(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()
	asBob := sessionFor(t, ts.store, extraAccountFor(t, h, "bob"))
	reg := fleet.New(d.Owner)
	const stream = "00000000-0000-4000-8000-0000000000aa"
	if err := reg.Attach(ctx, "host-1", stream, time.Now()); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	report := func() {
		t.Helper()
		if err := reg.RecordStream(ctx, sampleReport, time.Now(), stream); err != nil {
			t.Fatal(err)
		}
	}
	rows := func(cookies ...*http.Cookie) string {
		t.Helper()
		rec := call(t, h, http.MethodPost, "/api/sql", q(`SELECT object_id, deleted_counts->>'transcripts' FROM audit_log WHERE action = 'server_cleanup.remove_chats'`), sameOriginFetch, cookies...)
		if rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		var res sqlResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(res.Rows)
	}
	report()
	exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'gone', 'e1', now())`)
	exec(`DELETE FROM host_keys WHERE host = 'host-1'`)

	// No account can be named: the chats stay, rather than go unrecorded.
	report()
	var chats, recorded int
	if err := d.Owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM transcripts WHERE agent_id = 'gone'), (SELECT count(*) FROM audit_events WHERE action = 'server_cleanup.remove_chats')`).Scan(&chats, &recorded); err != nil {
		t.Fatal(err)
	}
	if chats != 1 || recorded != 0 {
		t.Fatalf("without an account: %d chats left and %d rows, want 1 and 0", chats, recorded)
	}

	// A torn-down devbox is still its account's.
	exec(`INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, monthly_usd, state, created_at, hard_expires_at, spend_cap_usd)
		VALUES ($1, 'host-1', 'fake', 0.1, 1, 'deleted', now(), now(), 1)`, ts.acct.ID)
	report()
	if got := rows(); got != "[[host-1 1]]" {
		t.Errorf("the host's own account reads %s, want its one deleted chat", got)
	}
	if got := rows(asBob); got != "[]" {
		t.Errorf("another account reads %s", got)
	}
}

// TestAuditRecordsCommandsSentToAHost: who sent a host which command outlives the host, without
// what the command said.
func TestAuditRecordsCommandsSentToAHost(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()
	sendReport(t, h, sampleReport)
	browser := map[string]string{"Sec-Fetch-Site": "same-origin", "X-Forwarded-For": "203.0.113.10",
		"User-Agent": "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/131.0.0.0 Safari/537.36"}
	const said = "WORDS_SAID_TO_AN_AGENT"
	for _, body := range []string{`{"kind":"archive_agent","args":{"agentId":"a-1"}}`, `{"kind":"send_message","args":{"agentId":"a-1","text":"` + said + `"}}`} {
		if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/commands", body, browser); rec.Code != http.StatusAccepted {
			t.Fatalf("command: %d %s", rec.Code, rec.Body)
		}
	}
	var sent int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit_events e JOIN commands c ON c.id::text = e.summary->>'command_id' AND c.kind = e.summary->>'kind'
		WHERE e.action = 'host.command' AND e.object_id = 'host-1'`).Scan(&sent); err != nil {
		t.Fatal(err)
	}
	if sent != 2 {
		t.Errorf("%d commands are recorded with their id and kind, want 2", sent)
	}
	if rec := call(t, h, http.MethodDelete, "/api/hosts/host-1", "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("remove host: %d %s", rec.Code, rec.Body)
	}
	var who, all string
	if err := d.Owner.QueryRow(ctx, `SELECT concat_ws('|', account_id, actor_kind, actor_id, session_id IS NOT NULL, device, client_addr, summary->>'agent_id')
		FROM audit_log WHERE action = 'host.command' AND summary->>'kind' = 'archive_agent'`).Scan(&who); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%d|browser|%s|t|Chrome on Mac|203.0.113.10|a-1", ts.acct.ID, ts.acct.Username); who != want {
		t.Errorf("after the host is removed, its archive_agent command was by %q, want %q", who, want)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(e::text, ' ') FROM audit_events e`).Scan(&all); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(all, said) {
		t.Error("the audit log holds a message sent to an agent")
	}

	// A command that cannot be recorded is not sent.
	joinHost(t, ts.store, ts.acct, "host-1")
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen) VALUES ('host-1', now());
		CREATE FUNCTION no_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no audit'; END $$;
		CREATE TRIGGER no_audit BEFORE INSERT ON audit_events FOR EACH ROW EXECUTE FUNCTION no_audit()`); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/commands", `{"kind":"archive_agent","args":{"agentId":"a-1"}}`, sameOriginFetch); rec.Code != http.StatusInternalServerError {
		t.Errorf("command that cannot be recorded: %d %s, want 500", rec.Code, rec.Body)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM commands`).Scan(&sent); err != nil || sent != 0 {
		t.Errorf("%d commands queued without a record (%v), want 0", sent, err)
	}
}

// TestAuditNamesWhoRevokedGatewayTokens: a gateway token's row names its host, which is not who
// revoked it.
func TestAuditNamesWhoRevokedGatewayTokens(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()
	sendReport(t, h, wfReport())
	run := startRun(t, h, createWorkflow(t, h, workflow.Starting), "Revoke its tokens")
	var root string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO run_credentials (account_id, run_id, host, container_id, token_hash, hard_expires_at)
		VALUES ($1, $2, 'host-1', 'container-1', sha256('root'), now() + interval '1 hour') RETURNING id::text`, ts.acct.ID, run).Scan(&root); err != nil {
		t.Fatal(err)
	}
	token := func() string {
		t.Helper()
		var id string
		if err := d.Owner.QueryRow(ctx, `INSERT INTO derived_credentials (account_id, run_credential_id, kind, host, token_hash, delivery, providers, minted_at, expires_at)
			VALUES ($1, $2, 'gateway', 'host-1', sha256(gen_random_uuid()::text::bytea), 'exec_env', ARRAY['claude'], now(), now() + interval '1 hour') RETURNING id::text`, ts.acct.ID, root).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	actor := func(id string) string {
		t.Helper()
		var who string
		if err := d.Owner.QueryRow(ctx, `SELECT concat_ws('|', actor_kind, actor_id, session_id IS NOT NULL, device, client_addr, summary->>'host')
			FROM audit_log WHERE action = 'secret.revoke' AND object_id = $1`, id).Scan(&who); err != nil {
			t.Fatalf("revocation of %s: %v", id, err)
		}
		return who
	}
	browser := map[string]string{"Sec-Fetch-Site": "same-origin", "X-Forwarded-For": "203.0.113.10",
		"User-Agent": "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/131.0.0.0 Safari/537.36"}
	owner := "browser|" + ts.acct.Username + "|t|Chrome on Mac|203.0.113.10|host-1"
	key := map[string]string{"Authorization": "Bearer " + ts.keyFor(t, "host-1"), "X-Forwarded-For": "203.0.113.20"}

	one, byHost, ofRun := token(), token(), token()
	for _, c := range []struct {
		path, body string
		header     map[string]string
		id, want   string
	}{
		{"/api/gateway-tokens/" + one + "/revoke", "{}", browser, one, owner},
		{"/api/v2/hosts/gateway-tokens/" + byHost + "/revoke", "{}", key, byHost, "host_key|host-1|f||203.0.113.20|host-1"},
		{"/api/workflow-runs/" + run + "/gateway/revoke", "{}", browser, ofRun, owner},
	} {
		if rec := call(t, h, http.MethodPost, c.path, c.body, c.header); rec.Code >= 300 {
			t.Fatalf("%s: %d %s", c.path, rec.Code, rec.Body)
		}
		if got := actor(c.id); got != c.want {
			t.Errorf("%s was by %q, want %q", c.path, got, c.want)
		}
	}

	// Without a caller, a revocation is the server's sweep, or from before callers were kept: never the host's.
	for detail, want := range map[string]string{"read token, token expired: already expired upstream": "server|", "gateway token: run gateway revoke": "unknown|"} {
		var got string
		if err := d.Owner.QueryRow(ctx, `INSERT INTO secret_events (account_id, kind, host, detail) VALUES ($1, 'revoke', 'host-1', $2) RETURNING id::text`, ts.acct.ID, detail).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if err := d.Owner.QueryRow(ctx, `SELECT actor_kind || '|' || actor_id FROM audit_log WHERE event_id = 'secret_events:' || $1::text`, got).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%q was by %q, want %q", detail, got, want)
		}
	}
}

// TestAuditRefusalsCannotBeHidden: neither a path of long characters, a route outside hostWrite,
// nor a flood of failed sign-ins keeps a refused attempt out of the log.
func TestAuditRefusalsCannotBeHidden(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	now := time.Now().UTC() // stands still, so no refusal is allowed for time passing
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = func() time.Time { return now } })
	added := func(want int, what string, do func()) {
		t.Helper()
		count := func() (n int) {
			if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE result = 'refused'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		before := count()
		do()
		if got := count() - before; got != want {
			t.Errorf("%s: %d refusals recorded, want %d", what, got, want)
		}
	}
	refused := func(method, path, body string, header map[string]string, code int) {
		t.Helper()
		if rec := call(t, anon(h), method, path, body, header); rec.Code != code {
			t.Errorf("%s %.60s: %d %s, want %d", method, path, rec.Code, rec.Body, code)
		}
	}
	for _, pad := range []string{"", "x"} {
		added(1, "a long path of two-byte characters", func() {
			refused("POST", "/api/agent-token/runs/"+pad+strings.Repeat("%C3%A9", 400)+"/approve", `{}`, map[string]string{"Authorization": "Bearer iapt_not-a-token"}, 401)
		})
	}
	const run = "/api/workflow-runs/00000000-0000-4000-8000-000000000009"
	for _, path := range []string{run + "/secrets/fetch", run + "/moves", "/api/broker/leases/sync"} {
		added(1, "a bad host key on "+path, func() {
			refused("POST", path, `{}`, map[string]string{"Authorization": "Bearer ibk_not-a-key"}, 401)
		})
	}
	added(1, "a caller that hung up", func() {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
		h.srv.recordRefusal(req, nil, "request.refused", "route", "POST /", "forbidden")
	})

	added(100, "110 failed sign-ins from 11 addresses", func() {
		for i := range 110 {
			h.srv.recordFailedSignIn(func() *http.Request {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/session", nil)
				req.RemoteAddr = fmt.Sprintf("198.51.100.%d:1234", i%11)
				return req
			}(), h.acct.Username)
		}
	})
	added(1, "a signed-in refusal after them", func() {
		if rec := call(t, h, http.MethodDelete, "/api/hosts/not-mine", "", sameOriginFetch); rec.Code != http.StatusNotFound {
			t.Errorf("removing a host of nobody: %d", rec.Code)
		}
	})
}

// auditOf is what the audit log gained since the row before, and that row's successor to ask from.
func auditOf(t *testing.T, d dbtest.DB, since int64) ([]string, int64) {
	t.Helper()
	var rows []string
	var last int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(array_agg(concat_ws(' ', action, object_id, 'by', actor_kind, summary - 'name' - 'before' - 'after') ORDER BY id), '{}'), coalesce(max(id), $1)
		FROM audit_events WHERE id > $1`, since).Scan(&rows, &last); err != nil {
		t.Fatal(err)
	}
	return rows, last
}

// TestAuditRecordsProposalAndRunBookkeeping calls the routes whose changes no event table keeps,
// and checks each leaves its row, without the words sent.
func TestAuditRecordsProposalAndRunBookkeeping(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	host := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	wf := createWorkflow(t, h, workflow.Starting)
	first, second := startRun(t, h, wf, "First"), startRun(t, h, wf, "Second")
	_, last := auditOf(t, d, 0)
	step := func(want string, h http.Handler, path, body string, header map[string]string) map[string]any {
		t.Helper()
		rec := call(t, h, http.MethodPost, path, body, header)
		if rec.Code >= 300 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		out := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		var got []string
		got, last = auditOf(t, d, last)
		want = strings.ReplaceAll(want, "NEW", fmt.Sprint(out["id"]))
		if len(got) != 1 || got[0] != want {
			t.Errorf("%s recorded %q, want %q", path, got, want)
		}
		if strings.Contains(strings.Join(got, ""), "WORDS") {
			t.Errorf("%s: the audit log holds the words sent", path)
		}
		return out
	}
	const proposals = "/api/workflow-proposals"
	file := `{"operation":"create","summary":"WORDS","workflow":` + wfBody(t, "Filed workflow", workflow.Starting) + `}`
	id := step(`workflow_proposal.created NEW by host_key {"operation": "create"}`, anon(h), proposals, file, host)["id"].(string)
	question := fmt.Sprint(step(`workflow_proposal.commented `+id+` by browser {"comment_id": NEW}`, h, proposals+"/"+id+"/comments", `{"text":"WORDS"}`, sameOriginFetch)["id"])
	if _, err := d.Owner.Exec(t.Context(), `UPDATE commands SET status = 'failed', error = 'x' WHERE id = (SELECT command_id FROM workflow_proposal_questions)`); err != nil {
		t.Fatal(err)
	}
	step(`workflow_proposal.question_retried `+id+` by browser {"comment_id": `+question+`}`, h, proposals+"/"+id+"/questions/"+question+"/retry", `{}`, sameOriginFetch)
	var answer int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT last_value + 1 FROM pg_sequences WHERE sequencename = 'workflow_proposal_comments_id_seq'`).Scan(&answer); err != nil {
		t.Fatal(err)
	}
	step(fmt.Sprintf(`workflow_proposal.commented %s by host_key {"comment_id": %d, "answers_comment_id": %s}`, id, answer, question), anon(h), proposals+"/"+id+"/comments/agent", `{"questionId":`+question+`,"text":"WORDS"}`, host)
	step(fmt.Sprintf(`workflow_proposal.commented %s by host_key {"comment_id": %d}`, id, answer+1), anon(h), proposals+"/"+id+"/comments/agent", `{"text":"WORDS"}`, host)
	step(`workflow_proposal.withdrawn `+id+` by host_key {}`, anon(h), proposals+"/"+id+"/withdraw", `{"reason":"WORDS"}`, host)

	batch := step(`workflow_proposal.created NEW by host_key {"operation": "create"}`, anon(h), proposals, file, host)["id"].(string)
	if rec := call(t, h, http.MethodPost, proposals+"/approve-batch", `{"ids":["`+batch+`"]}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve batch: %d %s", rec.Code, rec.Body)
	}
	var approved bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM audit_log WHERE action = 'workflow_proposal.approved' AND object_id = $1 AND actor_kind = 'browser')`, batch).Scan(&approved); err != nil || !approved {
		t.Errorf("approve-batch: approval recorded %v (%v), want true", approved, err)
	}
	_, last = auditOf(t, d, last)

	const runs = "/api/workflow-runs/"
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'waiting_dependency' WHERE id = $1`, second); err != nil {
		t.Fatal(err)
	}
	step(`workflow_run.dependencies_added `+second+` by browser {"condition": "on_success", "depends_on": ["`+first+`"]}`, h, runs+second+"/dependencies", `{"dependsOn":["`+first+`"]}`, sameOriginFetch)
	step(`workflow_run.answer_recorded `+first+` by host_key {"channel": "email", "checked": false}`, anon(h), runs+first+"/answers", `{"channel":"email","messageId":"WORDS"}`, host)
	step(`workflow_run.answer_resolved `+first+` by host_key {"kind": "not_needed"}`, anon(h), runs+first+"/answer-resolution", `{"kind":"not_needed","reason":"WORDS"}`, host)
	// The same again changes nothing.
	for _, again := range []string{runs + first + "/answers|" + `{"channel":"email","messageId":"WORDS"}`, runs + first + "/answer-resolution|" + `{"kind":"not_needed","reason":"WORDS"}`} {
		path, body, _ := strings.Cut(again, "|")
		if rec := call(t, anon(h), http.MethodPost, path, body, host); rec.Code != http.StatusOK {
			t.Fatalf("%s again: %d %s", path, rec.Code, rec.Body)
		}
	}
	if got, _ := auditOf(t, d, last); len(got) != 0 {
		t.Errorf("identical retries recorded %q", got)
	}
}

// TestAuditUpdatesSayWhatChanged: an update names every field it changes, and shows before and
// after those that hold no words or whereabouts of a secret.
func TestAuditUpdatesSayWhatChanged(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	do := func(method, path, body string) string {
		t.Helper()
		rec := call(t, h, method, path, body, sameOriginFetch)
		if rec.Code >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
		var out struct{ ID string }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.ID
	}
	check := func(action, object, fields, before, after string) {
		t.Helper()
		var gotFields, gotBefore, gotAfter, all string
		if err := d.Owner.QueryRow(t.Context(), `SELECT (summary->'changed_fields')::text, jsonb_strip_nulls(summary->'before')::text, jsonb_strip_nulls(summary->'after')::text, summary::text
			FROM audit_events WHERE action = $1 AND object_id = $2 ORDER BY id DESC LIMIT 1`, action, object).Scan(&gotFields, &gotBefore, &gotAfter, &all); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if gotFields != fields || gotBefore != before || gotAfter != after {
			t.Errorf("%s of %s: changed %s, from %s to %s; want %s, from %s to %s", action, object, gotFields, gotBefore, gotAfter, fields, before, after)
		}
		if strings.Contains(all, "WORDS") {
			t.Errorf("%s holds a value it may only name: %s", action, all)
		}
	}
	const limits = "/api/hosts/host-1/admission"
	do("PUT", limits, `{"maxConcurrentRuns":3}`)
	check("host.admission_update", "host-1", `["maxConcurrentRuns"]`, `{}`, `{"max_concurrent_runs": 3}`)
	do("PUT", limits, `{"maxConcurrentRuns":5,"note":"WORDS"}`)
	check("host.admission_update", "host-1", `["maxConcurrentRuns", "note"]`, `{"max_concurrent_runs": 3}`, `{"max_concurrent_runs": 5}`)
	do("DELETE", limits, "")
	check("host.admission_clear", "host-1", `["maxConcurrentRuns", "note"]`, `{"max_concurrent_runs": 5}`, `{}`)

	group := do("POST", "/api/model-groups", `{"name":"Frontier","members":[]}`)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO usage_accounts (provider, account, first_seen, last_seen) VALUES ('claude', 'me@example.com', now(), now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO model_group_members (account_id, group_id, position, provider, model, thinking, login, long_window, enabled)
		SELECT account_id, id, 0, 'claude', 'opus', 'high', 'me@example.com', '7d', false FROM model_groups WHERE id = $1`, group); err != nil {
		t.Fatal(err)
	}
	do("PUT", "/api/model-groups/"+group, `{"name":"Best","revision":1,"members":[]}`)
	check("model_group.update", group, `["members", "name"]`, `{"name": "Frontier", "members": ["claude/opus high on me@example.com (7d), off"]}`, `{"name": "Best", "members": []}`)

	entry := func(vault, notes, sensitivity, rule string) string {
		return `{"name":"acme/API","vault_item_id":"` + vault + `","field":"TOKEN","delivery_default":"proxy","sensitivity":"` + sensitivity + `","notes":"` + notes + `","proxy_rule":` + rule + `}`
	}
	secret := do("POST", "/api/secret-catalog", entry("item-1", "", "high", `{"host":"api.example.com","header":"Authorization: Bearer {{value}}"}`))
	state := func(sensitivity string) string {
		return `{"kind": "static_api_key", "name": "acme/API", "engine": "static", "approval": "", "delivery": "proxy", "sensitivity": "` + sensitivity + `", "max_lease_seconds": 28800}`
	}
	do("PUT", "/api/secret-catalog/"+secret, entry("item-WORDS", "WORDS", "low", `{"header":"Authorization: Bearer {{value}}", "host":"api.example.com"}`)) // the same rule, written otherwise
	check("secret_catalog.update", secret, `["notes", "sensitivity", "vault_item_id"]`, state("high"), state("low"))

	// Making another workflow the default changes the one that was.
	one, two := createNamedWorkflow(t, h, "One"), createNamedWorkflow(t, h, "Two")
	do("PUT", "/api/workflows/"+one+"/default", `{"default":true}`)
	do("PUT", "/api/workflows/"+two+"/default", `{"default":true}`)
	var history []string
	if err := d.Owner.QueryRow(t.Context(), `SELECT array_agg((summary->>'name') || ' ' || (summary->>'before') || ' ' || (summary->>'after') ORDER BY id)
		FROM audit_events WHERE action = 'workflow.set_default'`).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if want := []string{"One false true", "One true false", "Two false true"}; !slices.Equal(history, want) {
		t.Errorf("default workflow history = %q, want %q", history, want)
	}
}

func createNamedWorkflow(t *testing.T, h http.Handler, name string) string {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, name, workflow.Starting), sameOriginFetch)
	var out struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("create %s: %d %s", name, rec.Code, rec.Body)
	}
	return out.ID
}

// TestAuditRetryIsWhoeverAskedForIt: trying a run again puts its paused one-time routine, and with
// resume its paused bot, back to work. That is the change of whoever asked, not the server's own.
func TestAuditRetryIsWhoeverAskedForIt(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	scan := func(sql string, args ...any) (out string) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), sql, args...).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	do := func(h http.Handler, path, body string, header map[string]string) map[string]any {
		t.Helper()
		rec := call(t, h, http.MethodPost, path, body, header)
		if rec.Code >= 300 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		out := map[string]any{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	key := hostJSON(keyOf(t, h, "host-1"))
	ask := do(anon(h), "/api/agent-tokens", `{"scope":"all","actions":["input","bot_edit"],"ttl":"1h","reason":"retry test"}`, key)
	token := ask["id"].(string)
	do(h, "/api/agent-tokens/"+token+"/approve", `{}`, sameOriginFetch)
	secret := do(anon(h), "/api/agent-tokens/"+token+"/claim", `{"claimSecret":"`+ask["claimSecret"].(string)+`"}`, key)["token"].(string)

	for slug, c := range map[string]struct {
		h      http.Handler
		header map[string]string
		who    string
	}{
		"browser": {h, sameOriginFetch, "browser " + ts.acct.Username},
		"agent":   {anon(h), hostJSON(secret), "agent_token " + token},
	} {
		bot := do(h, "/api/bots", `{"slug":"`+slug+`","name":"Helper","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch)["id"].(string)
		routine := do(h, "/api/bots/"+bot+"/routines", `{"name":"Once","instructions":"Look once.","at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`, sameOriginFetch)["id"].(string)
		// its run was given up on, which paused it, and then its bot was paused
		scan(`UPDATE bot_routines SET status = 'paused', run_at = now() - interval '1 day', next_at = NULL WHERE id = $1 RETURNING id::text`, routine)
		scan(`UPDATE bots SET status = 'paused' WHERE id = $1 RETURNING id::text`, bot)
		turn := scan(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, created_by, created_at, status, outcome, error, finished_at, start_failed)
			SELECT account_id, bot_id, id, 'routine', 'background', $2, 'scheduler', now(), 'failed', 'failed', 'could not start', now(), true
			FROM bot_threads WHERE bot_id = $1 AND is_default RETURNING id::text`, bot, routine)

		_, last := auditOf(t, d, 0)
		do(c.h, "/api/bots/"+bot+"/turns/"+turn+"/retry", `{"resume":true}`, c.header)
		got := scan(`SELECT coalesce(string_agg(concat_ws(' ', action, object_id, 'by', actor_kind, actor_id, summary->'changed_fields',
				coalesce(summary->'before'->>'status', summary->>'before'), coalesce(summary->'after'->>'status', summary->>'after')), E'\n' ORDER BY id), '')
			FROM audit_events WHERE id > $1`, last)
		want := "bot.update " + bot + " by " + c.who + ` ["status"] paused active` + "\n" + "bot_routine.update " + routine + " by " + c.who + ` ["status"] paused active`
		if got != want {
			t.Errorf("%s: the retry recorded\n%s\nwant\n%s", slug, got, want)
		}
	}
}

// TestAuditRecordsChannelsSettings: the switches that say which bots may set others to work, and a new
// channel, are recorded with who changed them. What is said in a topic is not, nor is a switch that
// was that way already.
func TestAuditRecordsChannelsSettings(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	do := func(method, path, body string) map[string]any {
		t.Helper()
		rec := call(t, h, method, path, body, sameOriginFetch)
		out := map[string]any{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
		return out
	}
	bot := do("POST", "/api/bots", `{"slug":"helper","name":"Helper","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`)["id"].(string)
	_, last := auditOf(t, d, 0)

	do("PUT", "/api/comms/settings", `{"paused":true}`) // the default
	do("PUT", "/api/comms/settings", `{"paused":false}`)
	do("PUT", "/api/comms/settings", `{"paused":false}`)
	do("PUT", "/api/bots/helper", `{"commsWakesEnabled":false}`) // a new bot has it on
	channel := do("POST", "/api/comms/channels", `{"name":"Garden Plans","description":"WORDS"}`)["id"].(string)
	topic := do("POST", "/api/comms/topics", `{"channel":"garden-plans","topic":"WORDS","text":"WORDS"}`)["topic"].(map[string]any)["id"].(string)
	do("POST", "/api/comms/topics/"+topic+"/resolve", `{"decision":"WORDS"}`)
	do("POST", "/api/comms/topics/"+topic+"/reopen", `{}`)

	var got string
	if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(string_agg(concat_ws(' ', action, object_type, object_id, 'by', actor_kind, actor_id, account_id, summary->>'slug',
			summary->'changed_fields', summary->'before'->>'paused', summary->'after'->>'paused',
			summary->'before'->>'comms_wakes_enabled', summary->'after'->>'comms_wakes_enabled'), E'\n' ORDER BY id), '')
		FROM audit_events WHERE id > $1`, last).Scan(&got); err != nil {
		t.Fatal(err)
	}
	by := fmt.Sprintf(" by browser %s %d ", ts.acct.Username, ts.acct.ID)
	want := strings.Join([]string{
		"bot_comms.update bot_comms bot_comms_settings" + by + `["paused"] true false`,
		"bot.update bot " + bot + by + `helper ["commsWakesEnabled"] true false`,
		"comms_channel.create comms_channel " + channel + by + "garden-plans",
	}, "\n")
	if got != want {
		t.Errorf("recorded\n%s\nwant\n%s", got, want)
	}
	var words int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE summary::text LIKE '%WORDS%'`).Scan(&words); err != nil || words != 0 {
		t.Errorf("%d rows hold what was said (%v)", words, err)
	}
	page := call(t, h, http.MethodGet, "/audit", "", nil).Body.String()
	for _, said := range []string{"changed whether bots can wake each other in Channels", "created channel Garden Plans"} {
		if !strings.Contains(page, said) {
			t.Errorf("/audit does not say %q", said)
		}
	}

	// A change that cannot be recorded does not happen.
	if _, err := d.Owner.Exec(t.Context(), `CREATE FUNCTION no_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'audit unavailable'; END $$;
		CREATE TRIGGER no_audit BEFORE INSERT ON audit_events FOR EACH ROW EXECUTE FUNCTION no_audit()`); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][3]string{{"PUT", "/api/comms/settings", `{"paused":true}`}, {"POST", "/api/comms/channels", `{"name":"Lost"}`}} {
		if rec := call(t, h, c[0], c[1], c[2], sameOriginFetch); rec.Code != http.StatusInternalServerError {
			t.Errorf("%s %s unrecorded = %d %s, want 500", c[0], c[1], rec.Code, rec.Body)
		}
	}
	var kept bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT (SELECT value->>'paused' = 'false' FROM settings WHERE scope = 'channels' AND key = 'bot_wakes') AND NOT EXISTS (SELECT 1 FROM comms_channels WHERE slug = 'lost')`).Scan(&kept); err != nil || !kept {
		t.Errorf("a change that was not recorded was kept (%v)", err)
	}
}

// TestRevokingASessionIsTheAccountsOwn: a browser signs out another of its account by id, and no
// other account's; what it cannot is refused, and recorded.
func TestRevokingASessionIsTheAccountsOwn(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	mine := h.(*testServer).acct.ID
	bob := extraAccountFor(t, h, "bob")
	session := func(account int64, hash string) (id string) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO sessions (token_hash, account_id, created_at, expires_at, last_seen_at, kind)
			VALUES ($1, $2, now(), now() + interval '1 day', now(), 'browser') RETURNING id::text`, hash, account).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	other, bobs := session(mine, "other"), session(bob.ID, "bobs")
	for _, tc := range []struct {
		id   string
		want int
	}{{other, http.StatusNoContent}, {other, http.StatusNotFound}, {bobs, http.StatusNotFound}, {"not-an-id", http.StatusNotFound}} {
		if rec := call(t, h, http.MethodDelete, "/api/sessions/"+tc.id, "", nil); rec.Code != tc.want {
			t.Errorf("revoke %s = %d %s, want %d", tc.id, rec.Code, rec.Body, tc.want)
		}
	}
	var left, refused int
	if err := d.Owner.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM sessions WHERE id::text = ANY($1)),
		(SELECT count(*) FROM audit_events WHERE account_id = $2 AND action = 'session.revoke' AND result = 'refused')`, []string{other, bobs}, mine).Scan(&left, &refused); err != nil {
		t.Fatal(err)
	}
	if left != 1 || refused != 3 {
		t.Errorf("%d sessions left and %d refusals recorded, want bob's 1 and 3", left, refused)
	}
}

// How many devboxes may be active at once is changed with who, from which session, device and
// address in audit_log, said in plain words on /audit.
func TestAuditDevboxMaxActive(t *testing.T) {
	t.Parallel()
	h, _, _ := settingsServer(t)
	header := maps.Clone(sameOriginFetch)
	header["X-Forwarded-For"] = "203.0.113.77"
	header["User-Agent"] = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	for _, tc := range []struct {
		body string
		want int
	}{{`{"count":3}`, http.StatusOK}, {`{"count":null}`, http.StatusOK}, {`{"count":40}`, http.StatusConflict}} {
		if r := call(t, h, http.MethodPut, maxActivePath, tc.body, header); r.Code != tc.want {
			t.Fatalf("PUT %s = %d %s, want %d", tc.body, r.Code, r.Body, tc.want)
		}
	}
	code, sr := sqlPost(t, h, q(`SELECT source, actor_kind, actor_id, action, object_id, result, session_id IS NOT NULL, device, client_addr, summary->'after'->'in_force_count'
		FROM audit_log WHERE object_id IN ('devbox_max_active', 'PUT /api/devbox/max-active') ORDER BY created_at`))
	b, _ := json.Marshal(sr.Rows)
	want := `[["audit_events","browser","someone","spending_limit.update","devbox_max_active","done",true,"Chrome on Mac","203.0.113.77",3],` +
		`["audit_events","browser","someone","spending_limit.clear","devbox_max_active","done",true,"Chrome on Mac","203.0.113.77",1],` +
		`["audit_events","browser","someone","request.refused","PUT /api/devbox/max-active","refused",true,"Chrome on Mac","203.0.113.77",null]]`
	if code != http.StatusOK || string(b) != want {
		t.Errorf("audit_log = %d %s, want %s", code, b, want)
	}
	page := strings.Join(strings.Fields(get(t, h, "/audit", nil).Body.String()), " ")
	for _, want := range []string{"changed the limit of devboxes at once from 1 to 3", "reset the limit of devboxes at once from 3 to the server&#39;s value (1)"} {
		if !strings.Contains(page, want) {
			t.Errorf("/audit lacks %q", want)
		}
	}
}

// TestAuditDevboxSpendLimits proves that devbox spend limit changes reuse
// devbox_spend_limit_changes in audit_log with who, when, browser session, device, client IP,
// before/after amounts, plain-English rendering on /audit, account isolation, and refusal auditing.
func TestAuditDevboxSpendLimits(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, MonthlyBudgetUSD: 75, BoxSpendCapUSD: 5}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.DevboxReconciler = rec
		c.DevboxDetector = &devbox.Detector{DB: d.Owner, Reconciler: rec}
	})
	ctx := t.Context()

	headers := map[string]string{
		"Sec-Fetch-Site":  "same-origin",
		"User-Agent":      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		"X-Forwarded-For": "203.0.113.77",
	}
	up := call(t, anon(h), http.MethodPost, "/api/accounts", `{"username":"alice","password":"correct-horse-battery-staple"}`, headers)
	if up.Code != http.StatusCreated {
		t.Fatalf("sign up: %d %s", up.Code, up.Body)
	}
	var aliceAcct struct{ ID int64 }
	if err := json.Unmarshal(up.Body.Bytes(), &aliceAcct); err != nil {
		t.Fatal(err)
	}
	aliceCookies := up.Result().Cookies()

	var wantSessionID string
	if err := d.Owner.QueryRow(ctx, `SELECT id::text FROM sessions WHERE account_id = $1`, aliceAcct.ID).Scan(&wantSessionID); err != nil {
		t.Fatalf("lookup session id: %v", err)
	}

	// Set monthly limit to $25, set per-box limit to $2.50, then clear monthly limit back to server's $75.
	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{"/api/devbox/spend-limits/monthly", `{"usd":25}`, http.StatusOK},
		{"/api/devbox/spend-limits/box", `{"usd":2.5}`, http.StatusOK},
		{"/api/devbox/spend-limits/monthly", `{"usd":null}`, http.StatusOK},
		// Unconfirmed large raise: 409 refused, recorded on Alice's audit log.
		{"/api/devbox/spend-limits/monthly", `{"usd":1000}`, http.StatusConflict},
	} {
		r := call(t, anon(h), http.MethodPut, tc.path, tc.body, headers, aliceCookies...)
		if r.Code != tc.want {
			t.Fatalf("PUT %s %s = %d %s, want %d", tc.path, tc.body, r.Code, r.Body, tc.want)
		}
	}

	// A token/Authorization attempt refused by browserWrite is recorded as a refusal.
	authHeaders := map[string]string{
		"Sec-Fetch-Site":  "same-origin",
		"Authorization":   "Bearer some-token",
		"X-Forwarded-For": "198.51.100.88",
	}
	if r := call(t, anon(h), http.MethodPut, "/api/devbox/spend-limits/monthly", `{"usd":50}`, authHeaders); r.Code != http.StatusForbidden {
		t.Fatalf("Authorization PUT spend-limit = %d %s, want 403", r.Code, r.Body)
	}
	var authRefused int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit_events
		WHERE action = 'request.refused' AND object_type = 'route' AND object_id = 'PUT /api/devbox/spend-limits/monthly'
			AND result = 'refused' AND client_addr = '198.51.100.88'`).Scan(&authRefused); err != nil || authRefused != 1 {
		t.Fatalf("browserWrite auth refusal rows = %d (%v), want 1", authRefused, err)
	}

	// Insert a legacy row without caller (as written by an older server) to verify fallback.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO devbox_spend_limit_changes
		(account_id, limit_name, old_usd, new_usd, server_usd, changed_by, changed_at)
		VALUES ($1, 'box', 2.5, 4.0, 5.0, 'alice', now() - interval '1 hour')`, aliceAcct.ID); err != nil {
		t.Fatalf("insert legacy spend limit change: %v", err)
	}

	// Verify spend-limit changes are reused from devbox_spend_limit_changes (not duplicated into audit_events).
	var duplicated int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE object_id IN ('devbox_monthly', 'devbox_box')`).Scan(&duplicated); err != nil || duplicated != 0 {
		t.Fatalf("spend limits duplicated into audit_events: %d (%v)", duplicated, err)
	}

	// Query audit_log via /api/sql as Alice.
	sqlRec := call(t, anon(h), http.MethodPost, "/api/sql", q(`
		SELECT source, actor_kind, actor_id, action, object_type, object_id, result,
		       coalesce(session_id::text, ''), device, client_addr, summary::text
		FROM audit_log
		WHERE source = 'devbox_spend_limit_changes'
		   OR (action = 'request.refused' AND object_id = 'PUT /api/devbox/spend-limits/monthly')
		ORDER BY created_at ASC, event_id ASC`), headers, aliceCookies...)
	if sqlRec.Code != http.StatusOK {
		t.Fatalf("SQL audit_log: %d %s", sqlRec.Code, sqlRec.Body)
	}
	var res sqlResult
	if err := json.Unmarshal(sqlRec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 5 {
		t.Fatalf("got %d rows, want 5: %v", len(res.Rows), res.Rows)
	}
	// Row 0: legacy row without caller -> falls back to browser / alice.
	if res.Rows[0][0] != "devbox_spend_limit_changes" || res.Rows[0][1] != "browser" || res.Rows[0][2] != "alice" || res.Rows[0][5] != "devbox_box" || res.Rows[0][7] != "" {
		t.Errorf("legacy row = %v", res.Rows[0])
	}
	// Rows 1..3: monthly $25, box $2.50, monthly cleared.
	for i, want := range []struct {
		action, objID, summarySub string
	}{
		{"spending_limit.update", "devbox_monthly", `"in_force_usd":25`},
		{"spending_limit.update", "devbox_box", `"in_force_usd":2.5`},
		{"spending_limit.clear", "devbox_monthly", `"usd":null`},
	} {
		row := res.Rows[i+1]
		if row[0] != "devbox_spend_limit_changes" || row[1] != "browser" || row[2] != "alice" || row[3] != want.action ||
			row[4] != "spending_limit" || row[5] != want.objID || row[6] != "done" ||
			row[7] != wantSessionID || row[8] != "Chrome on Mac" || row[9] != "203.0.113.77" {
			t.Errorf("row %d = %v", i+1, row)
		}
		summaryText := strings.ReplaceAll(fmt.Sprint(row[10]), " ", "")
		if !strings.Contains(summaryText, want.summarySub) {
			t.Errorf("row %d summary = %s, want %s", i+1, summaryText, want.summarySub)
		}
	}
	// Row 4: unconfirmed large raise refusal recorded for Alice.
	if res.Rows[4][0] != "audit_events" || res.Rows[4][1] != "browser" || res.Rows[4][2] != "alice" || res.Rows[4][6] != "refused" || res.Rows[4][7] != wantSessionID {
		t.Errorf("refusal row = %v", res.Rows[4])
	}

	// Verify /audit renders all spend-limit changes in plain English.
	pageRec := call(t, anon(h), http.MethodGet, "/audit", "", nil, aliceCookies...)
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET /audit = %d %s", pageRec.Code, pageRec.Body)
	}
	pageText := strings.Join(strings.Fields(pageRec.Body.String()), " ")
	for _, want := range []string{
		"changed the monthly devbox spend limit from $75.00 to $25.00",
		"changed the per-devbox spend limit from $5.00 to $2.50",
		"reset the monthly devbox spend limit from $25.00 to the server&#39;s value ($75.00)",
	} {
		if !strings.Contains(pageText, want) {
			t.Errorf("/audit lacks %q", want)
		}
	}

	// Another account sees none of Alice's spend-limit changes in audit_log.
	bobUp := call(t, anon(h), http.MethodPost, "/api/accounts", `{"username":"bob","password":"correct-horse-battery-staple"}`, headers)
	if bobUp.Code != http.StatusCreated {
		t.Fatalf("bob sign up: %d %s", bobUp.Code, bobUp.Body)
	}
	bobSQL := call(t, anon(h), http.MethodPost, "/api/sql", q(`SELECT count(*) FROM audit_log WHERE source = 'devbox_spend_limit_changes'`), headers, bobUp.Result().Cookies()...)
	if bobSQL.Code != http.StatusOK || !strings.Contains(bobSQL.Body.String(), "[[0]]") {
		t.Fatalf("bob saw Alice's spend limit changes: %d %s", bobSQL.Code, bobSQL.Body)
	}
}
