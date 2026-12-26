package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The client session id a request carries is evidence the guest sent, so the gateway keeps it
// only in the one shape Claude Code and Codex send (a UUID, lower-cased): anything else is only
// marked malformed, so no text a guest chooses (a prompt, a secret) is ever stored from it.
func TestClientSessionKeepsOnlyAUUID(t *testing.T) {
	t.Parallel()
	const id = "0b6f6c52-6a35-4b9e-9d0c-2f1e7c3a5d11"
	for _, c := range []struct {
		name, value, wantID, wantState string
	}{
		{"absent", "", "", SessionAbsent},
		{"uuid", id, id, SessionUUID},
		{"upper-case uuid", strings.ToUpper(id), id, SessionUUID},
		{"padded uuid", "  " + id + " ", id, SessionUUID},
		{"short name", "s1", "", SessionMalformed},
		{"secret-looking text", "token=example-not-a-session " + id, "", SessionMalformed},
		{"uuid with a suffix", id + "x", "", SessionMalformed},
		{"braced uuid", "{" + id + "}", "", SessionMalformed},
	} {
		h := http.Header{}
		if c.value != "" {
			h.Set("X-Claude-Code-Session-Id", c.value)
		}
		gotID, gotState := Anthropic(nil).clientSession(h)
		if gotID != c.wantID || gotState != c.wantState {
			t.Errorf("%s: (%q, %q), want (%q, %q)", c.name, gotID, gotState, c.wantID, c.wantState)
		}
	}
	h := http.Header{}
	h.Set("Session-Id", id)
	if gotID, gotState := OpenAI(nil).clientSession(h); gotID != id || gotState != SessionUUID {
		t.Errorf("codex: (%q, %q)", gotID, gotState)
	}
}

// Each request's record carries its client session (or why it has none), never an agent the
// client names: a header claiming an agent id is ignored, and agent_id stays empty. A request
// retried on another login after a rate limit keeps the session on both attempts, so each
// attempt is counted once and reconciled like the request it was.
func TestRecordsCarryTheClientSessionNotAClaimedAgent(t *testing.T) {
	t.Parallel()
	f := newRouteFixture(t)
	tok := f.newRun(t)
	const builder = "4d3c2b1a-0f9e-4d8c-8b7a-6e5d4c3b2a19"
	f.send(t, tok, builder, "X-Paseo-Agent-Id", "reviewer-agent", "X-Intelligence-Agent-Id", "orchestrator-agent")
	f.send(t, tok, "")
	f.send(t, tok, "not-a-session token=example-secret")
	f.setBehaviour(f.boundTo(t, builder), rateLimit("30"))
	if r := f.send(t, tok, builder); r.status != 200 {
		t.Fatalf("failover: %d %s", r.status, r.body)
	}
	recs := f.rec.wait(t, 4)
	if recs[0].ClientSession != builder || recs[0].ClientSessionState != SessionUUID {
		t.Fatalf("first record: %q %q", recs[0].ClientSession, recs[0].ClientSessionState)
	}
	if recs[1].ClientSession != "" || recs[1].ClientSessionState != SessionAbsent {
		t.Fatalf("no header: %q %q", recs[1].ClientSession, recs[1].ClientSessionState)
	}
	if recs[2].ClientSession != "" || recs[2].ClientSessionState != SessionMalformed {
		t.Fatalf("malformed header: %q %q", recs[2].ClientSession, recs[2].ClientSessionState)
	}
	retried := recs[3]
	if retried.FailoverFrom == nil || retried.ClientSession != builder || retried.FailoverFrom.ClientSession != builder ||
		retried.FailoverFrom.ClientSessionState != SessionUUID {
		t.Fatalf("failover attempts lost the session: %+v", retried)
	}
	if _, err := (&DBStore{DB: f.pool(t)}).Write(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	rows, err := f.d.Owner.Query(context.Background(), `SELECT agent_id, client_session, client_session_state FROM gateway_requests ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var agent, session, state string
		if err := rows.Scan(&agent, &session, &state); err != nil {
			t.Fatal(err)
		}
		if agent != "" {
			t.Fatalf("agent_id %q came from a client header", agent)
		}
		got = append(got, session+"/"+state)
	}
	want := []string{builder + "/uuid", "/absent", "/malformed", builder + "/uuid", builder + "/uuid"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("gateway_requests sessions %v, want %v", got, want)
	}
	if strings.Contains(f.logs.String(), "example-secret") {
		t.Fatal("a malformed session header reached the log")
	}
}

// A record spooled by a gateway that predates session evidence (no session fields) replays as
// unrecorded, never as a request that sent no session.
func TestSpooledRecordsFromAnOlderGatewayReplayAsUnrecorded(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	dir := t.TempDir()
	old := map[string]any{"account_id": 1, "host": "host-a", "provider": "claude", "path": "/v1/messages", "status": 200,
		"input_tokens": 5, "output_tokens": 7, "bytes_up": 1, "bytes_down": 2, "started_at": time.Now().UTC().Format(time.RFC3339Nano)}
	line, _ := json.Marshal(old)
	if err := os.WriteFile(filepath.Join(dir, spoolFile), append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Recorder{Store: &DBStore{DB: f.pool(t)}, SpoolDir: dir, Logf: t.Logf}
	if err := r.replay(context.Background()); err != nil {
		t.Fatal(err)
	}
	var session, state string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT client_session, client_session_state FROM gateway_requests`).Scan(&session, &state); err != nil {
		t.Fatal(err)
	}
	if session != "" || state != "unrecorded" {
		t.Fatalf("replayed old record: %q %q", session, state)
	}
}

// A client that sends more than one session (a repeated header with different values, or a UUID
// beside something else) is conflicting: the gateway keeps none rather than choose one. The same
// UUID repeated is one session.
func TestClientSessionRefusesToChooseBetweenConflictingSessions(t *testing.T) {
	t.Parallel()
	const a, b = "0b6f6c52-6a35-4b9e-9d0c-2f1e7c3a5d11", "7e1d2c3b-4a59-4687-9a1b-2c3d4e5f6a7b"
	claude := func(vals ...string) http.Header { return http.Header{"X-Claude-Code-Session-Id": vals} }
	for _, c := range []struct {
		name      string
		h         http.Header
		p         *Provider
		wantID    string
		wantState string
	}{
		{"repeated same", claude(a, strings.ToUpper(a)), Anthropic(nil), a, SessionUUID},
		{"repeated different", claude(a, b), Anthropic(nil), "", SessionConflicting},
		{"uuid and junk", claude(a, "x"), Anthropic(nil), "", SessionConflicting},
		{"two junk", claude("x", "y"), Anthropic(nil), "", SessionMalformed},
		{"empty beside one", claude("", a), Anthropic(nil), a, SessionUUID},
		{"codex both headers differ", http.Header{"Session-Id": {a}, "Session_id": {b}}, OpenAI(nil), "", SessionConflicting},
		{"codex both headers agree", http.Header{"Session-Id": {a}, "Session_id": {a}}, OpenAI(nil), a, SessionUUID},
	} {
		if id, st := c.p.clientSession(c.h); id != c.wantID || st != c.wantState {
			t.Errorf("%s: (%q, %q), want (%q, %q)", c.name, id, st, c.wantID, c.wantState)
		}
	}
}

// Routing is unchanged by session evidence: a request with conflicting sessions is still served,
// on the login its first session value is bound to, and recorded as conflicting.
func TestConflictingSessionsAreServedAndRecordedWithoutASession(t *testing.T) {
	t.Parallel()
	f := newRouteFixture(t)
	tok := f.newRun(t)
	const a, b = "0b6f6c52-6a35-4b9e-9d0c-2f1e7c3a5d11", "7e1d2c3b-4a59-4687-9a1b-2c3d4e5f6a7b"
	req, _ := http.NewRequest("POST", f.gw.URL+"/anthropic/v1/messages", strings.NewReader(`{"model":"m","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Add("X-Claude-Code-Session-Id", a)
	req.Header.Add("X-Claude-Code-Session-Id", b)
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	f.boundTo(t, a) // bound under the first value, as before
	rec := f.rec.wait(t, 1)[0]
	if rec.ClientSession != "" || rec.ClientSessionState != SessionConflicting {
		t.Fatalf("record: %q %q", rec.ClientSession, rec.ClientSessionState)
	}
	if _, err := (&DBStore{DB: f.pool(t)}).Write(context.Background(), []Record{rec}); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT client_session_state FROM gateway_requests`).Scan(&state); err != nil || state != "conflicting" {
		t.Fatalf("stored %q (%v)", state, err)
	}
}

func TestRequestArgCountsMatchRequestArgs(t *testing.T) {
	t.Parallel()
	if n := len(requestArgs(Record{})); n != requestArgCount || strings.Count(currentInserts.request, "$") != n ||
		strings.Count(botInserts.request, "$") != botArgCount || strings.Count(genInserts.request, "$") != genArgCount ||
		strings.Count(sessionInserts.request, "$") != sessionArgCount || strings.Count(legacyInserts.request, "$") != legacyArgCount {
		t.Fatalf("requestArgs gives %d values, requestArgCount is %d", n, requestArgCount)
	}
}

// releasedInsert is the gateway_requests insert a gateway released before client sessions writes
// (its requestColumns and requestValues(0)), kept verbatim: a migrated server must keep taking it.
const releasedInsert = `INSERT INTO gateway_requests (account_id, run_id, credential_id, host, provider, login_id, model, path,
	status, error_type, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, reasoning_tokens, bytes_up, bytes_down,
	started_at, ttfb_ms, duration_ms) VALUES ($1, nullif($2, '')::uuid, nullif($3, '')::uuid, $4, $5, nullif($6, '')::uuid, $7, $8, $9, $10, $11, $12,
	$13, $14, $15, $16, $17, $18, $19, $20)`

func squash(s string) string { return strings.Join(strings.Fields(s), " ") }

// Mixed versions, older gateway: the released gateway's insert still works on the migrated schema,
// its rows are unrecorded (never "no session"), and the fallback this gateway uses is the same SQL.
func TestAnOlderGatewayKeepsWritingAfterTheMigration(t *testing.T) {
	t.Parallel()
	if squash(legacyInserts.request) != squash(releasedInsert) {
		t.Fatalf("the legacy insert drifted from the released one:\n%s\n%s", squash(legacyInserts.request), squash(releasedInsert))
	}
	f := newDBFixture(t)
	ctx := context.Background()
	rec := Record{AccountID: 1, Host: "host-a", Provider: "claude", Path: "/v1/messages", Status: 200, StartedAt: time.Now().UTC(),
		Usage: Usage{InputTokens: 11, OutputTokens: 13}}
	if _, err := f.d.Owner.Exec(ctx, releasedInsert, requestArgs(rec)[:legacyArgCount]...); err != nil {
		t.Fatal(err)
	}
	var state string
	var tokens int64
	if err := f.d.Owner.QueryRow(ctx, `SELECT client_session_state, input_tokens + output_tokens FROM gateway_requests`).Scan(&state, &tokens); err != nil ||
		state != "unrecorded" || tokens != 24 {
		t.Fatalf("released insert: %q %d (%v)", state, tokens, err)
	}
	var reason string
	if err := f.d.Owner.QueryRow(ctx, `SELECT unknown_reason FROM gateway_request_agents`).Scan(&reason); err != nil || reason != "not_a_run" {
		t.Fatalf("view: %q (%v)", reason, err)
	}
}

// Mixed versions, newer gateway: against a schema without the session columns (the server not yet
// migrated), it writes every request, failovers linked, without the sessions, logs it once, and
// drops nothing.
func TestANewerGatewayKeepsAccountingOnAnOlderSchema(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	if _, err := f.d.Owner.Exec(ctx, `ALTER TABLE gateway_requests DROP COLUMN client_session CASCADE, DROP COLUMN client_session_state CASCADE`); err != nil {
		t.Fatal(err)
	}
	const sess = "0b6f6c52-6a35-4b9e-9d0c-2f1e7c3a5d11"
	now := time.Now().UTC()
	attempt := Record{AccountID: 1, Host: "host-a", Provider: "claude", Path: "/v1/messages", Status: 429, ErrorType: "rate_limited",
		StartedAt: now, ClientSession: sess, ClientSessionState: SessionUUID}
	recs := []Record{
		{AccountID: 1, Host: "host-a", Provider: "claude", Path: "/v1/messages", Status: 200, StartedAt: now,
			ClientSession: sess, ClientSessionState: SessionUUID, Usage: Usage{InputTokens: 5, OutputTokens: 7}},
		{AccountID: 1, Host: "host-a", Provider: "claude", Path: "/v1/messages", Status: 200, StartedAt: now,
			ClientSession: sess, ClientSessionState: SessionUUID, Usage: Usage{InputTokens: 100, OutputTokens: 1}, FailoverFrom: &attempt},
	}
	logs := &lockedBuffer{}
	store := &DBStore{DB: f.pool(t), Logf: logs.logf}
	for range 2 {
		if dropped, err := store.Write(ctx, recs); err != nil || dropped != 0 {
			t.Fatalf("write: dropped %d, %v", dropped, err)
		}
	}
	var n, linked, tokens int64
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*), count(failover_from), sum(input_tokens + output_tokens) FROM gateway_requests`).Scan(&n, &linked, &tokens); err != nil ||
		n != 6 || linked != 2 || tokens != 2*(12+101) {
		t.Fatalf("rows %d linked %d tokens %d (%v)", n, linked, tokens, err)
	}
	if c := strings.Count(logs.String(), "no client session columns"); c != 1 {
		t.Fatalf("logged the fallback %d times:\n%s", c, logs.String())
	}
}

// The same against the schema just before the cache-write split: all but the split is kept, the
// bot attribution included.
func TestANewerGatewayKeepsAccountingWithoutTheCacheWriteSplit(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	if _, err := f.d.Owner.Exec(ctx, `ALTER TABLE gateway_requests DROP COLUMN cache_write_5m_tokens CASCADE, DROP COLUMN cache_write_1h_tokens CASCADE`); err != nil {
		t.Fatal(err)
	}
	const sess = "0b6f6c52-6a35-4b9e-9d0c-2f1e7c3a5d11"
	logs := &lockedBuffer{}
	store := &DBStore{DB: f.pool(t), Logf: logs.logf}
	for range 2 {
		if dropped, err := store.Write(ctx, []Record{{AccountID: 1, Host: "host-a", Provider: "claude", Path: "/v1/messages", Status: 200,
			StartedAt: time.Now().UTC(), ClientSession: sess, ClientSessionState: SessionUUID,
			Usage: Usage{CacheWriteTokens: 30, CacheWrite1hTokens: 30}}}); err != nil || dropped != 0 {
			t.Fatalf("write: dropped %d, %v", dropped, err)
		}
	}
	var n, written int64
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*), sum(cache_write_tokens) FROM gateway_requests WHERE client_session = $1`, sess).Scan(&n, &written); err != nil ||
		n != 2 || written != 60 {
		t.Fatalf("rows %d, cache writes %d (%v)", n, written, err)
	}
	if c := strings.Count(logs.String(), "cache_write_5m_tokens"); c != 1 {
		t.Fatalf("logged the fallback %d times:\n%s", c, logs.String())
	}
}

// Rolling back: a record this gateway spooled decodes in a gateway that predates sessions, which
// ignores the fields it does not know, so its accounting replays whole.
func TestASpooledRecordDecodesWithoutTheSessionFields(t *testing.T) {
	t.Parallel()
	b, _ := json.Marshal(Record{AccountID: 1, Host: "host-a", Provider: "claude", Status: 200, ClientSession: "0b6f6c52-6a35-4b9e-9d0c-2f1e7c3a5d11",
		ClientSessionState: SessionUUID, Usage: Usage{InputTokens: 3}})
	var old struct {
		AccountID int64  `json:"account_id"`
		Provider  string `json:"provider"`
		Usage
	}
	if err := json.Unmarshal(b, &old); err != nil || old.AccountID != 1 || old.InputTokens != 3 {
		t.Fatalf("old decode: %+v %v", old, err)
	}
}
