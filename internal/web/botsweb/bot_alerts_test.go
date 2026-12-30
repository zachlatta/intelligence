package botsweb

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/webpush"
)

func createAlertTestBot(t *testing.T, h http.Handler, slug, name string) bot.Bot {
	t.Helper()
	body := fmt.Sprintf(`{"slug":%q,"name":%q,"provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, slug, name)
	rec := call(t, h, http.MethodPost, "/api/bots", body, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot %s: %d %s", slug, rec.Code, rec.Body)
	}
	var b bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &b)
	return b
}

func issueBotAlertKey(t *testing.T, h http.Handler, botID, payload string) bot.AlertKey {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/api/bots/"+botID+"/alert-keys", payload, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create alert key: %d %s", rec.Code, rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var k bot.AlertKey
	decodeBotBody(t, rec.Body.Bytes(), &k)
	if k.ID == "" || !strings.HasPrefix(k.Key, bot.AlertKeyPrefix) || !strings.HasPrefix(k.Key, k.Prefix) {
		t.Fatalf("unexpected alert key response: %+v", k)
	}
	return k
}

func TestBotDeviceAlertEndToEndAndIsolation(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	var mu sync.Mutex
	now := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	clockNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(dt time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(dt)
	}

	// Wire a real test VAPID + local fake push endpoint to verify Web Push delivery end-to-end.
	var pushCalls atomic.Int32
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushCalls.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(pushSrv.Close)

	pubB64, privB64, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	vapid, err := webpush.ParseVAPID(pubB64, privB64, "mailto:alerts@example.com")
	if err != nil {
		t.Fatal(err)
	}
	ts := newServer(t, d, d.Owner, "test", func(c *Config) {
		c.Now = clockNow
		c.VAPID = vapid
		c.PushHTTP = pushSrv.Client()
	})
	var h http.Handler = ts
	ctx := t.Context()

	// Subscribe ann to Web Push against pushSrv so we observe real push dispatch.
	uaPriv, err := ecdh.P256().GenerateKey(bytes.NewReader(bytes.Repeat([]byte{11}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	subBytes, err := json.Marshal(map[string]any{
		"endpoint": pushSrv.URL + "/push/1",
		"keys": map[string]string{
			"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			"auth":   base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{12}, 16)),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := call(t, h, http.MethodPost, "/api/push-subscriptions", string(subBytes), sameOriginFetch); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("save push subscription: %d %s", rec.Code, rec.Body)
	}

	// Ensure ZERO hosts exist (all hosts offline / none registered).
	var hostCount int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM hosts`).Scan(&hostCount); err != nil || hostCount != 0 {
		t.Fatalf("expected 0 hosts, got %d (err=%v)", hostCount, err)
	}

	b := createAlertTestBot(t, h, "ops-watch", "Ops Watch")

	// Start a live SSE notification stream client for ann to confirm immediate delivery.
	srv := serve(t, h)
	sseCtx, sseCancel := context.WithCancel(ctx)
	defer sseCancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/api/notifications/stream?clientId=phone-1&platform=android&suppressPhoneWebPush=false", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.AddCookie(ts.Cookie)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil || sseResp.StatusCode != http.StatusOK {
		t.Fatalf("open notification stream: err=%v status=%v", err, sseResp)
	}
	defer sseResp.Body.Close()

	sseEvents := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data: ") {
				sseEvents <- strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	// Consume initial "connected" frame.
	select {
	case <-sseEvents:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SSE connected event")
	}

	// 1. Owner creates a device alert key.
	key := issueBotAlertKey(t, h, b.ID, `{"deviceName":"garage-ups","ttlDays":30}`)
	if key.DeviceName != "garage-ups" || key.BotID != b.ID {
		t.Fatalf("unexpected created key: %+v", key)
	}

	// 2. Send alert with zero hosts online -> 201, notification_events row, SSE frame, Web Push,
	//    no turn or workflow run, device name clearly in title.
	alertHeaders := map[string]string{
		"Authorization": "Bearer " + key.Key,
		"Content-Type":  "application/json",
	}
	alertPayload := `{"id":"ups-2026-12-24-before","title":"Power outage detected","body":"UPS switched to battery (18 min left).","urgency":"urgent"}`
	rec := call(t, anon(h), http.MethodPost, "/api/bot-alerts", alertPayload, alertHeaders)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/bot-alerts = %d %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	var res bot.DeviceAlertResult
	decodeBotBody(t, rec.Body.Bytes(), &res)
	if res.EventID == 0 || res.Replayed || res.BotID != b.ID || res.BotSlug != "ops-watch" || res.DeviceName != "garage-ups" || res.Urgency != "urgent" {
		t.Fatalf("unexpected alert response: %+v", res)
	}

	// Confirm SSE client received the notification_events row with kind=bot_alert, link=/bots/ops-watch, device name, and NO raw key.
	select {
	case data := <-sseEvents:
		if strings.Contains(data, key.Key) {
			t.Fatalf("SSE event leaked raw key: %s", data)
		}
		var ev webpush.NotificationEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatalf("decode SSE event %s: %v", data, err)
		}
		if ev.ID != res.EventID || ev.Kind != "bot_alert" || ev.ConversationID != "bot-"+b.ID || ev.URL != "/bots/ops-watch" || ev.Urgency != "urgent" {
			t.Fatalf("unexpected SSE event: %+v", ev)
		}
		if !strings.Contains(ev.Title, "garage-ups") || !strings.Contains(ev.Title, "Power outage detected") {
			t.Fatalf("SSE title %q missing device name or alert title", ev.Title)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SSE notification event")
	}

	if got := pushCalls.Load(); got != 1 {
		t.Fatalf("Web Push calls = %d, want 1", got)
	}

	// Confirm zero bot_turns and zero workflow_runs were created.
	var turns, runs int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM bot_turns`).Scan(&turns); err != nil || turns != 0 {
		t.Fatalf("bot_turns = %d (err=%v), want 0", turns, err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_runs`).Scan(&runs); err != nil || runs != 0 {
		t.Fatalf("workflow_runs = %d (err=%v), want 0", runs, err)
	}

	// 3. Doubled id returns first result (200 + Idempotency-Replayed: true) and sends nothing twice.
	advance(5 * time.Second)
	rec2 := call(t, anon(h), http.MethodPost, "/api/bot-alerts", alertPayload, alertHeaders)
	if rec2.Code != http.StatusOK || rec2.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("duplicate id = %d hdr=%q body=%s", rec2.Code, rec2.Header().Get("Idempotency-Replayed"), rec2.Body)
	}
	var res2 bot.DeviceAlertResult
	decodeBotBody(t, rec2.Body.Bytes(), &res2)
	if !res2.Replayed || res2.EventID != res.EventID || !res2.CreatedAt.Equal(res.CreatedAt) {
		t.Fatalf("replay mismatch: got %+v, first %+v", res2, res)
	}
	if got := pushCalls.Load(); got != 1 {
		t.Fatalf("Web Push calls after duplicate = %d, want 1", got)
	}

	// 4. Two concurrent HTTP requests with the same id: both 2xx, same eventId, only 1 notice & 1 push.
	const concurrent = 4
	start := make(chan struct{})
	codes := make([]int, concurrent)
	evIDs := make([]int64, concurrent)
	var wg sync.WaitGroup
	concPayload := `{"id":"ups-concurrent-check","title":"Battery below 25%","body":"Preparing graceful shutdown.","urgency":"urgent"}`
	for i := range concurrent {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			r := call(t, anon(h), http.MethodPost, "/api/bot-alerts", concPayload, alertHeaders)
			codes[idx] = r.Code
			var out bot.DeviceAlertResult
			if json.Unmarshal(r.Body.Bytes(), &out) == nil {
				evIDs[idx] = out.EventID
			}
		}(i)
	}
	close(start)
	wg.Wait()

	var created201 int
	for i := range concurrent {
		if codes[i] != http.StatusCreated && codes[i] != http.StatusOK {
			t.Fatalf("concurrent worker %d status=%d", i, codes[i])
		}
		if codes[i] == http.StatusCreated {
			created201++
		}
		if evIDs[i] == 0 || evIDs[i] != evIDs[0] {
			t.Fatalf("concurrent worker %d eventID=%d, want %d", i, evIDs[i], evIDs[0])
		}
	}
	if created201 != 1 {
		t.Fatalf("expected exactly 1 HTTP 201 across concurrent same-id requests, got %d", created201)
	}
	if got := pushCalls.Load(); got != 2 {
		t.Fatalf("Web Push calls after concurrent dedup = %d, want 2", got)
	}

	// 5. Validation: markup/links/domains/emails/hidden chars, bad urgency, unknown fields.
	for _, badBody := range []string{
		`{"id":"b1","title":"<b>Alert</b>","body":"plain","urgency":"normal"}`,
		`{"id":"b2","title":"Alert","body":"Click [here](https://example.com)","urgency":"normal"}`,
		`{"id":"b3","title":"Alert","body":"Visit https://example.com/x","urgency":"normal"}`,
		`{"id":"b3b","title":"Alert","body":"Open custom+app://open","urgency":"normal"}`,
		`{"id":"b3c","title":"Alert","body":"See //example.com/login","urgency":"normal"}`,
		`{"id":"b3d","title":"Alert","body":"Check example.com/login","urgency":"normal"}`,
		`{"id":"b3e","title":"Alert","body":"Email me@example.com","urgency":"normal"}`,
		`{"id":"b3f","title":"Alert","body":"data:text/html,hi","urgency":"normal"}`,
		`{"id":"b3g","title":"Alert","body":"_italic_ text","urgency":"normal"}`,
		`{"id":"b3h","title":"Alert","body":"- list item","urgency":"normal"}`,
		`{"id":"b3i","title":"Alert","body":"| a | b |","urgency":"normal"}`,
		`{"id":"b3j","title":"Alert \u202e","body":"plain","urgency":"normal"}`,
		`{"id":"b4","title":"Alert","body":"plain","urgency":"critical"}`,
		`{"id":"b5","title":"Alert","body":"plain","urgency":"high"}`,
		`{"id":"b6","title":"Alert","body":"plain","urgency":"low"}`,
		`{"id":"b7","title":"Alert","body":"plain","urgency":""}`,
		`{"id":"b8","title":"Alert","body":"plain"}`,
		`{"id":"b9","title":"Alert","body":"plain","urgency":"normal","botId":"` + b.ID + `"}`,
		`{"id":"b10","title":"Alert","body":"plain","urgency":"normal","link":"/account"}`,
		`{"id":"b11","title":"Alert","body":"plain","urgency":"normal","url":"https://example.com"}`,
	} {
		r := call(t, anon(h), http.MethodPost, "/api/bot-alerts", badBody, alertHeaders)
		if r.Code != http.StatusBadRequest {
			t.Errorf("bad body %s -> %d %s, want 400", badBody, r.Code, r.Body)
		}
	}

	// Harmless prose ("data: 42 rows", "Error: file: missing") is accepted.
	proseRec := call(t, anon(h), http.MethodPost, "/api/bot-alerts",
		`{"id":"prose-ok","title":"Error: file: missing","body":"data: 42 rows","urgency":"normal"}`, alertHeaders)
	if proseRec.Code != http.StatusCreated {
		t.Fatalf("harmless prose rejected: %d %s", proseRec.Code, proseRec.Body)
	}

	// 5b. Notify policy and quiet hours enforced with 409 and fixed machine-readable code "held_back"
	// without consuming id or rate-limit quota.
	assertHeldBack := func(label string, r *httptest.ResponseRecorder) {
		t.Helper()
		if r.Code != http.StatusConflict {
			t.Fatalf("%s = %d %s, want 409", label, r.Code, r.Body)
		}
		var body map[string]string
		decodeBotBody(t, r.Body.Bytes(), &body)
		if body["code"] != bot.AlertHeldBackCode || body["error"] == "" {
			t.Fatalf("%s body = %s, want code=%q and non-empty error", label, r.Body, bot.AlertHeldBackCode)
		}
	}
	// Clock is 03:00 UTC; configure quiet hours 02:00-04:00 UTC.
	if r := call(t, h, http.MethodPut, "/api/bots/"+b.ID, `{"quietHours":{"start":"02:00","end":"04:00","tz":"UTC"}}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("set quiet hours: %d %s", r.Code, r.Body)
	}
	assertHeldBack("quiet hours normal", call(t, anon(h), http.MethodPost, "/api/bot-alerts",
		`{"id":"qh-normal","title":"Check","body":"Routine.","urgency":"normal"}`, alertHeaders))
	if r := call(t, h, http.MethodPut, "/api/bots/"+b.ID, `{"notifyPolicy":"urgent_only","quietHours":{"start":"","end":"","tz":""}}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("set urgent_only: %d %s", r.Code, r.Body)
	}
	assertHeldBack("urgent_only normal", call(t, anon(h), http.MethodPost, "/api/bot-alerts",
		`{"id":"qh-normal","title":"Check","body":"Routine.","urgency":"normal"}`, alertHeaders))
	if r := call(t, h, http.MethodPut, "/api/bots/"+b.ID, `{"notifyPolicy":"none"}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("set none policy: %d %s", r.Code, r.Body)
	}
	assertHeldBack("none policy urgent", call(t, anon(h), http.MethodPost, "/api/bot-alerts",
		`{"id":"qh-urgent","title":"Power lost","body":"Battery.","urgency":"urgent"}`, alertHeaders))
	if r := call(t, h, http.MethodPut, "/api/bots/"+b.ID, `{"notifyPolicy":"all"}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("restore all policy: %d %s", r.Code, r.Body)
	}

	// 6. Rate limit: already sent 3 distinct alerts; fill to AlertBurstLimit, then next distinct id gets 429.
	for i := 3; i < bot.AlertBurstLimit; i++ {
		p := fmt.Sprintf(`{"id":"rl-%d","title":"Check %d","body":"All sensors ok.","urgency":"normal"}`, i, i)
		r := call(t, anon(h), http.MethodPost, "/api/bot-alerts", p, alertHeaders)
		if r.Code != http.StatusCreated {
			t.Fatalf("burst %d: %d %s", i, r.Code, r.Body)
		}
	}
	rlRec := call(t, anon(h), http.MethodPost, "/api/bot-alerts",
		`{"id":"rl-over","title":"Too fast","body":"Should be limited.","urgency":"normal"}`, alertHeaders)
	if rlRec.Code != http.StatusTooManyRequests || rlRec.Header().Get("Retry-After") == "" {
		t.Fatalf("over rate limit = %d Retry-After=%q body=%s", rlRec.Code, rlRec.Header().Get("Retry-After"), rlRec.Body)
	}

	// 7. Alert key opens NOTHING else: every other endpoint refuses ibak_.
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/sql", `{"query":"SELECT 1"}`},
		{http.MethodGet, "/api/sql?q=SELECT+1", ""},
		{http.MethodGet, "/api/workflow-api/workflow", ""},
		{http.MethodPost, "/api/workflow-api/runs", `{}`},
		{http.MethodGet, "/api/hosts", ""},
		{http.MethodGet, "/api/usage", ""},
		{http.MethodPost, "/api/bots", `{}`},
		{http.MethodPost, "/api/bots/" + b.ID + "/messages", `{"text":"hi"}`},
		{http.MethodPost, "/api/bots/" + b.ID + "/alert-keys", `{"deviceName":"nested"}`},
		{http.MethodPost, "/api/bots/" + b.ID + "/alert-keys/" + key.ID + "/revoke", `{}`},
		{http.MethodPost, "/api/sql-tokens", `{"name":"nested"}`},
		{http.MethodPost, "/api/workflow-runs", `{}`},
		{http.MethodGet, "/api/notifications/stream", ""},
	} {
		hdrs := map[string]string{"Authorization": "Bearer " + key.Key}
		if tc.body != "" {
			hdrs["Content-Type"] = "application/json"
		}
		r := call(t, anon(h), tc.method, tc.path, tc.body, hdrs)
		if r.Code != http.StatusUnauthorized {
			t.Errorf("alert key on %s %s = %d %s, want 401", tc.method, tc.path, r.Code, r.Body)
		}
	}
	for _, pagePath := range []string{"/bots", "/account"} {
		r := call(t, anon(h), http.MethodGet, pagePath, "", map[string]string{"Authorization": "Bearer " + key.Key})
		if r.Code != http.StatusSeeOther {
			t.Errorf("alert key on GET %s = %d, want 303 redirect to login", pagePath, r.Code)
		}
	}

	// 8. Owner-only creation & revocation: host key, agent approval token (even with bot_edit/create),
	//    workflow API key, SQL token, and anonymous caller are all refused.
	hostKey := keyOf(t, h, "host-1")
	agentTok := botToken(t, h, ts.Account.ID, "create", "bot_edit", "bot_delete")
	sqlTokRec := call(t, h, http.MethodPost, "/api/sql-tokens", `{"name":"ro","ttl_days":7}`, sameOriginFetch)
	if sqlTokRec.Code != http.StatusCreated {
		t.Fatalf("create sql token: %d %s", sqlTokRec.Code, sqlTokRec.Body)
	}
	var sqlTok struct {
		Token string `json:"token"`
	}
	decodeBotBody(t, sqlTokRec.Body.Bytes(), &sqlTok)
	wfID := createWorkflow(t, h, apiWorkflowDef("host-1"))
	_, wfKey := issueAPIKey(t, h, wfID, "wf-caller")

	for label, hdrs := range map[string]map[string]string{
		"anonymous":      {"Content-Type": "application/json"},
		"host-key":       {"Authorization": "Bearer " + hostKey, "Content-Type": "application/json"},
		"agent-token":    {"Authorization": "Bearer " + agentTok, "Content-Type": "application/json"},
		"workflow-key":   {"Authorization": "Bearer " + wfKey, "Content-Type": "application/json"},
		"sql-read-token": {"Authorization": "Bearer " + sqlTok.Token, "Content-Type": "application/json"},
	} {
		if r := call(t, anon(h), http.MethodPost, "/api/bots/"+b.ID+"/alert-keys", `{"deviceName":"sneaky"}`, hdrs); r.Code != http.StatusUnauthorized {
			t.Errorf("%s create alert key = %d %s, want 401", label, r.Code, r.Body)
		}
		if r := call(t, anon(h), http.MethodPost, "/api/bots/"+b.ID+"/alert-keys/"+key.ID+"/revoke", `{}`, hdrs); r.Code != http.StatusUnauthorized {
			t.Errorf("%s revoke alert key = %d %s, want 401", label, r.Code, r.Body)
		}
	}

	// 9. Cross-account isolation: bob cannot create/revoke keys for ann's bot and sees 0 rows in SQL.
	bob := extraAccountFor(t, h, "bob")
	bobCookie := sessionFor(t, ts.Store, bob)
	if r := call(t, anon(h), http.MethodPost, "/api/bots/"+b.ID+"/alert-keys", `{"deviceName":"bob-dev"}`, sameOriginFetch, bobCookie); r.Code != http.StatusNotFound {
		t.Fatalf("bob create alert key on ann's bot = %d %s, want 404", r.Code, r.Body)
	}
	if r := call(t, anon(h), http.MethodPost, "/api/bots/"+b.ID+"/alert-keys/"+key.ID+"/revoke", `{}`, sameOriginFetch, bobCookie); r.Code != http.StatusNotFound {
		t.Fatalf("bob revoke alert key on ann's bot = %d %s, want 404", r.Code, r.Body)
	}
	bobSQL := call(t, anon(h), http.MethodPost, "/api/sql", `{"query":"SELECT count(*) FROM bot_alert_key_status"}`, sameOriginFetch, bobCookie)
	if bobSQL.Code != http.StatusOK || !strings.Contains(bobSQL.Body.String(), `[0]`) {
		t.Fatalf("bob SQL bot_alert_key_status = %d %s", bobSQL.Code, bobSQL.Body)
	}

	// 10. Expired, revoked, unknown, missing, and other key types ALL get the EXACT same 401 status,
	//     WWW-Authenticate header, and body on POST /api/bot-alerts (no oracle!).
	expKey := issueBotAlertKey(t, h, b.ID, `{"deviceName":"expiring","expiresAt":"`+clockNow().Add(time.Minute).Format(time.RFC3339)+`"}`)
	advance(2 * time.Minute)

	revRec := call(t, h, http.MethodPost, "/api/bots/"+b.ID+"/alert-keys/"+key.ID+"/revoke", `{}`, sameOriginFetch)
	if revRec.Code != http.StatusOK {
		t.Fatalf("owner revoke alert key = %d %s", revRec.Code, revRec.Body)
	}

	validAlert := `{"id":"auth-check","title":"Test","body":"Plain text.","urgency":"normal"}`
	unknownRec := call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, map[string]string{
		"Authorization": "Bearer ibak_definitely_unknown_key_1234567890",
		"Content-Type":  "application/json",
	})
	if unknownRec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown key = %d %s, want 401", unknownRec.Code, unknownRec.Body)
	}
	wantStatus := unknownRec.Code
	wantBody := unknownRec.Body.String()
	wantAuthHdr := unknownRec.Header().Get("WWW-Authenticate")

	checkSameRefusal := func(label string, r *httptest.ResponseRecorder) {
		t.Helper()
		if r.Code != wantStatus || r.Body.String() != wantBody || r.Header().Get("WWW-Authenticate") != wantAuthHdr {
			t.Errorf("%s refusal differed:\n  got:  status=%d auth=%q body=%q\n  want: status=%d auth=%q body=%q",
				label, r.Code, r.Header().Get("WWW-Authenticate"), r.Body.String(), wantStatus, wantAuthHdr, wantBody)
		}
	}
	checkSameRefusal("expired-key", call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, map[string]string{
		"Authorization": "Bearer " + expKey.Key, "Content-Type": "application/json",
	}))
	checkSameRefusal("revoked-key", call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, alertHeaders))
	checkSameRefusal("missing-auth", call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, map[string]string{
		"Content-Type": "application/json",
	}))
	checkSameRefusal("session-cookie-only", call(t, h, http.MethodPost, "/api/bot-alerts", validAlert, sameOriginFetch))
	checkSameRefusal("host-key", call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, map[string]string{
		"Authorization": "Bearer " + hostKey, "Content-Type": "application/json",
	}))
	checkSameRefusal("workflow-api-key", call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, map[string]string{
		"Authorization": "Bearer " + wfKey, "Content-Type": "application/json",
	}))
	checkSameRefusal("sql-read-token", call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, map[string]string{
		"Authorization": "Bearer " + sqlTok.Token, "Content-Type": "application/json",
	}))
	checkSameRefusal("agent-approval-token", call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, map[string]string{
		"Authorization": "Bearer " + agentTok, "Content-Type": "application/json",
	}))

	// 11. Archiving a bot revokes its alert keys in the same transaction; undoing the archive
	//     does NOT restore them (old key still receives the identical plain 401 refusal).
	liveKey := issueBotAlertKey(t, h, b.ID, `{"deviceName":"rack-2","ttlDays":30}`)
	mcpTok, err := ts.Store.CreateMCPToken(ctx, ts.Account)
	if err != nil {
		t.Fatal(err)
	}
	delPropRaw := mcpOK(t, h, mcpTok.Token, "propose_mutation", map[string]any{
		"operation": "bot_delete",
		"botId":     b.ID,
		"summary":   "Archive Ops Watch",
	})
	var delProp struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, []byte(delPropRaw), &delProp)
	if r := call(t, h, http.MethodPost, "/api/workflow-proposals/"+delProp.ID+"/approve", `{}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("approve bot_delete = %d %s", r.Code, r.Body)
	}
	// Archived bot's key was revoked -> identical plain 401 (not 403), and creating new key is 404.
	checkSameRefusal("archived-bot-revoked-key", call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, map[string]string{
		"Authorization": "Bearer " + liveKey.Key, "Content-Type": "application/json",
	}))
	if r := call(t, h, http.MethodPost, "/api/bots/"+b.ID+"/alert-keys", `{"deviceName":"late"}`, sameOriginFetch); r.Code != http.StatusNotFound {
		t.Fatalf("create key on archived bot = %d %s, want 404", r.Code, r.Body)
	}
	// Undo the archive -> bot is live again, but old key STILL gets the identical plain 401 refusal.
	if r := call(t, h, http.MethodPost, "/api/workflow-proposals/"+delProp.ID+"/undo", `{}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("undo bot_delete = %d %s", r.Code, r.Body)
	}
	checkSameRefusal("undo-archive-still-revoked-key", call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, map[string]string{
		"Authorization": "Bearer " + liveKey.Key, "Content-Type": "application/json",
	}))

	// Direct DELETE /api/bots/{id} also revokes live keys immediately.
	liveKey2 := issueBotAlertKey(t, h, b.ID, `{"deviceName":"rack-3","ttlDays":30}`)
	if delRec := call(t, h, http.MethodDelete, "/api/bots/"+b.ID, "", sameOriginFetch); delRec.Code != http.StatusOK {
		t.Fatalf("archive bot = %d %s", delRec.Code, delRec.Body)
	}
	checkSameRefusal("delete-bot-revoked-key", call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, map[string]string{
		"Authorization": "Bearer " + liveKey2.Key, "Content-Type": "application/json",
	}))

	// Defense-in-depth: an unrevoked key on a soft-deleted bot row is refused cleanly with 403.
	b2 := createAlertTestBot(t, h, "ops-watch-2", "Ops Watch 2")
	unrevokedKey := issueBotAlertKey(t, h, b2.ID, `{"deviceName":"rack-4","ttlDays":30}`)
	if _, err := d.Owner.Exec(ctx, `UPDATE bots SET status = 'archived', deleted_at = now() WHERE id = $1`, b2.ID); err != nil {
		t.Fatal(err)
	}
	delBotRec := call(t, anon(h), http.MethodPost, "/api/bot-alerts", validAlert, map[string]string{
		"Authorization": "Bearer " + unrevokedKey.Key, "Content-Type": "application/json",
	})
	if delBotRec.Code != http.StatusForbidden {
		t.Fatalf("soft-deleted bot with unrevoked key = %d %s, want 403", delBotRec.Code, delBotRec.Body)
	}

	// 12. Verify raw key never appears in database tables/views.
	for _, q := range []string{
		`SELECT count(*) FROM bot_alert_keys WHERE key_hash LIKE '%' || $1 || '%' OR key_prefix = $1 OR device_name LIKE '%' || $1 || '%'`,
		`SELECT count(*) FROM notification_events WHERE title LIKE '%' || $1 || '%' OR body LIKE '%' || $1 || '%' OR url LIKE '%' || $1 || '%'`,
		`SELECT count(*) FROM bot_alert_deliveries WHERE title LIKE '%' || $1 || '%' OR body LIKE '%' || $1 || '%' OR idempotency_key LIKE '%' || $1 || '%'`,
	} {
		var leaks int
		if err := d.Owner.QueryRow(ctx, q, key.Key).Scan(&leaks); err != nil || leaks != 0 {
			t.Fatalf("key leak check %q: leaks=%d err=%v", q, leaks, err)
		}
	}
}
