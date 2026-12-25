package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/webpush"
)

type sseFrame struct {
	Event string
	ID    string
	Data  string
}

func readSSEEvent(t *testing.T, r *bufio.Reader, timeout time.Duration) sseFrame {
	t.Helper()
	type res struct {
		f   sseFrame
		err error
	}
	ch := make(chan res, 1)
	go func() {
		var f sseFrame
		var dataLines []string
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				ch <- res{err: err}
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if f.Event != "" || len(dataLines) > 0 {
					f.Data = strings.Join(dataLines, "\n")
					ch <- res{f: f}
					return
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			k, v, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			v = strings.TrimPrefix(v, " ")
			switch k {
			case "event":
				f.Event = v
			case "id":
				f.ID = v
			case "data":
				dataLines = append(dataLines, v)
			}
		}
	}()
	select {
	case out := <-ch:
		if out.err != nil {
			t.Fatalf("readSSEEvent: %v", out.err)
		}
		return out.f
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for SSE event")
		return sseFrame{}
	}
}

func TestNotificationStreamAuthLiveReplayAndClientLifecycle(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "test")

	// 1. Unauthenticated request must return 401.
	if rec := get(t, anon(h), "/api/notifications/stream", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated stream: got %d, want 401", rec.Code)
	}

	// Start a real httptest server so we can stream SSE cleanly.
	ensureChanges(h)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Sign up alice via the live server to get a real session cookie.
	signUp := func(user string) *http.Cookie {
		req, err := http.NewRequest("POST", srv.URL+"/api/accounts", strings.NewReader(`{"username":"`+user+`","password":"password-twelve-chars"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("signup %s: %d", user, resp.StatusCode)
		}
		for _, c := range resp.Cookies() {
			if c.Name == sessionCookie {
				return c
			}
		}
		t.Fatalf("no session cookie for %s", user)
		return nil
	}

	aliceCookie := signUp("alice")
	bobCookie := signUp("bob")

	// 2. Open SSE stream for alice with clientId + Android metadata.
	streamCtx, cancelStream := context.WithCancel(context.Background())
	defer cancelStream()
	req, err := http.NewRequestWithContext(streamCtx, "GET",
		srv.URL+"/api/notifications/stream?clientId=pixel-1&deviceName=Pixel+11+Pro&platform=android&suppressPhoneWebPush=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(aliceCookie)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	br := bufio.NewReader(resp.Body)
	first := readSSEEvent(t, br, 5*time.Second)
	if first.Event != "connected" {
		t.Fatalf("first event: got %q, want connected", first.Event)
	}

	// Verify client is recorded as connected in notification_stream_clients via /api/sql.
	querySQL := func(c *http.Cookie, q string) string {
		r, err := http.NewRequest("POST", srv.URL+"/api/sql", strings.NewReader(`{"query":`+strconv.Quote(q)+`}`))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(c)
		res, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var buf strings.Builder
		_, _ = bufio.NewReader(res.Body).WriteTo(&buf)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("sql %q: %d %s", q, res.StatusCode, buf.String())
		}
		return buf.String()
	}

	sqlOut := querySQL(aliceCookie, `SELECT client_id, device_name, platform, suppress_phone_web_push, connected FROM notification_stream_clients`)
	if !strings.Contains(sqlOut, `"pixel-1"`) || !strings.Contains(sqlOut, `"Pixel 11 Pro"`) || !strings.Contains(sqlOut, `true`) {
		t.Fatalf("unexpected notification_stream_clients row: %s", sqlOut)
	}
	// Bob must see zero rows (RLS).
	bobSQL := querySQL(bobCookie, `SELECT count(*) FROM notification_stream_clients`)
	if !strings.Contains(bobSQL, `[[0]]`) {
		t.Fatalf("bob should see 0 stream clients, got: %s", bobSQL)
	}

	// 3. Record a notification for bob (must NOT reach alice) and then for alice (MUST reach alice).
	accountID := func(user string) int64 {
		var id int64
		if err := d.Owner.QueryRow(context.Background(), `SELECT id FROM accounts WHERE username = $1`, user).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	aliceID, bobID := accountID("alice"), accountID("bob")
	emit := func(acct int64) {
		if _, err := webpush.RecordEvent(context.Background(), d.Owner, acct, webpush.NotificationEvent{
			Kind: "workflow_ask", ConversationID: "workflow-abc", ConversationTitle: "Billing fix",
			Title: "Billing fix needs you", Body: "Which plan?", URL: "/workflow-runs/abc",
		}); err != nil {
			t.Fatal(err)
		}
	}

	emit(bobID)
	emit(aliceID)

	evFrame := readSSEEvent(t, br, 5*time.Second)
	if evFrame.Event != "notification" || evFrame.ID == "" {
		t.Fatalf("expected notification event with id, got %+v", evFrame)
	}
	var ev webpush.NotificationEvent
	if err := json.Unmarshal([]byte(evFrame.Data), &ev); err != nil {
		t.Fatalf("unmarshal event: %v (%s)", err, evFrame.Data)
	}
	if ev.Kind != "workflow_ask" || ev.ConversationID != "workflow-abc" || ev.URL != "/workflow-runs/abc" {
		t.Fatalf("unexpected notification payload: %+v", ev)
	}

	// 4. Disconnect stream and verify connected flips to false.
	cancelStream()
	resp.Body.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		out := querySQL(aliceCookie, `SELECT connected FROM notification_stream_clients WHERE client_id = 'pixel-1'`)
		if strings.Contains(out, `[[false]]`) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if out := querySQL(aliceCookie, `SELECT connected FROM notification_stream_clients WHERE client_id = 'pixel-1'`); !strings.Contains(out, `[[false]]`) {
		t.Fatalf("expected connected=false after stream close, got %s", out)
	}

	// 5. Emit another notification while disconnected, then reconnect with Last-Event-ID and verify replay!
	emit(aliceID)

	streamCtx2, cancelStream2 := context.WithCancel(context.Background())
	defer cancelStream2()
	req2, err := http.NewRequestWithContext(streamCtx2, "GET", srv.URL+"/api/notifications/stream?clientId=pixel-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req2.AddCookie(aliceCookie)
	req2.Header.Set("Last-Event-ID", evFrame.ID)
	resp2, err := srv.Client().Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	br2 := bufio.NewReader(resp2.Body)
	conn2 := readSSEEvent(t, br2, 5*time.Second)
	if conn2.Event != "connected" {
		t.Fatalf("reconnect first event: %+v", conn2)
	}
	replayed := readSSEEvent(t, br2, 5*time.Second)
	if replayed.Event != "notification" || replayed.ID == evFrame.ID {
		t.Fatalf("expected replayed notification with new id > %s, got %+v", evFrame.ID, replayed)
	}
}

// The Android Bubbles test route is retired: it has no handler left to emit events.
func TestNotificationTestRouteIsRetired(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "test")

	rec := post(t, h, "/api/notifications/test", "", []byte(`{}`))
	if rec.Code == http.StatusCreated || rec.Code == http.StatusOK {
		t.Fatalf("POST /api/notifications/test = %d, want it gone", rec.Code)
	}
	var n int
	if err := d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM notification_events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("notification_events has %d rows after the retired route, want 0", n)
	}
}

// The home page is the workflows list: / redirects there, signed in or not (/workflows itself
// asks a visitor to sign in).
func TestHomeRedirectsToWorkflows(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "test")
	for name, handler := range map[string]http.Handler{"signed in": h, "anonymous": anon(h)} {
		rec := get(t, handler, "/", nil)
		if rec.Code != http.StatusFound {
			t.Fatalf("%s GET / = %d, want 302", name, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "/workflows" {
			t.Fatalf("%s GET / Location = %q, want /workflows", name, loc)
		}
	}
}

// TestNotificationStreamEmergencyReadSyncAndUnreadReplay verifies:
//   - An emergency event arrives over SSE with urgency="urgent" (so older app v3 treats it as urgent)
//     and alertLevel="emergency" (so v4 treats it as emergency).
//   - Marking a bot chat read emits an SSE conversation_read event (not event: notification, so v3 ignores it).
//   - Connecting with replayUnread=true replays still-unread bot notices as event: unread_replay and
//     excludes bots already read via bot_reads.
func TestNotificationStreamEmergencyReadSyncAndUnreadReplay(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "test")
	ensureChanges(h)
	srv := httptest.NewServer(h)
	defer srv.Close()

	signUp := func(user string) *http.Cookie {
		t.Helper()
		req, err := http.NewRequest("POST", srv.URL+"/api/accounts", strings.NewReader(`{"username":"`+user+`","password":"correct-horse-battery-staple"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("signup %s: %d", user, resp.StatusCode)
		}
		for _, ck := range resp.Cookies() {
			if ck.Name == sessionCookie {
				return ck
			}
		}
		t.Fatalf("signup %s: no session cookie", user)
		return nil
	}
	aliceCookie := signUp("alice")
	var aliceID int64
	if err := d.Owner.QueryRow(context.Background(), `SELECT id FROM accounts WHERE username = 'alice'`).Scan(&aliceID); err != nil {
		t.Fatal(err)
	}

	// Create two bots: alpha (stays unread) and beta (will be marked read).
	createBot := func(slug, name string) string {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+"/api/bots", strings.NewReader(`{"slug":"`+slug+`","name":"`+name+`","provider":"claude","model":"sonnet"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.AddCookie(aliceCookie)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create bot %s: status %d", slug, resp.StatusCode)
		}
		var out struct{ ID string }
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.ID
	}
	alphaID := createBot("alpha", "Alpha")
	betaID := createBot("beta", "Beta")

	// Open SSE stream for alice.
	streamCtx, cancelStream := context.WithCancel(context.Background())
	defer cancelStream()
	req, _ := http.NewRequestWithContext(streamCtx, "GET", srv.URL+"/api/notifications/stream?clientId=phone-1", nil)
	req.AddCookie(aliceCookie)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	if ev := readSSEEvent(t, br, 5*time.Second); ev.Event != "connected" {
		t.Fatalf("first event = %q, want connected", ev.Event)
	}

	// Emit an emergency event for alpha and an urgent event for beta.
	now := time.Now().UTC()
	if _, err := webpush.RecordEvent(context.Background(), d.Owner, aliceID, webpush.NotificationEvent{
		Kind: "bot_alert", ConversationID: "bot-" + alphaID, ConversationTitle: "Alpha",
		Title: "Alpha: Pipe freezing", Body: "Basement temp 31F", URL: "/bots/alpha",
		Urgency: "urgent", AlertLevel: webpush.AlertLevelEmergency, CreatedAt: now.Add(-2 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	frame1 := readSSEEvent(t, br, 5*time.Second)
	if frame1.Event != "notification" {
		t.Fatalf("frame1 event = %q, want notification", frame1.Event)
	}
	// Verify raw wire JSON as an old app (v3) reads it: urgency MUST be "urgent", plus alertLevel "emergency".
	var raw map[string]any
	if err := json.Unmarshal([]byte(frame1.Data), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["urgency"] != "urgent" || raw["alertLevel"] != "emergency" {
		t.Fatalf("wire emergency payload = %v, want urgency=urgent and alertLevel=emergency", raw)
	}

	if _, err := webpush.RecordEvent(context.Background(), d.Owner, aliceID, webpush.NotificationEvent{
		Kind: "bot_alert", ConversationID: "bot-" + betaID, ConversationTitle: "Beta",
		Title: "Beta: Check furnace", Body: "Filter due", URL: "/bots/beta",
		Urgency: "urgent", CreatedAt: now.Add(-1 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	frame2 := readSSEEvent(t, br, 5*time.Second)
	if frame2.Event != "notification" {
		t.Fatalf("frame2 event = %q, want notification", frame2.Event)
	}

	// Post a message to beta so MarkRead advances its cursor, then mark beta read via HTTP API.
	if _, err := d.Owner.Exec(context.Background(), `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		SELECT $1, $2::uuid, th.id, 'bot', 'bot', 'beta', 'Filter due', $3 FROM bot_threads th WHERE th.bot_id = $2::uuid AND th.is_default`,
		aliceID, betaID, now); err != nil {
		t.Fatal(err)
	}
	readReq, _ := http.NewRequest("POST", srv.URL+"/api/bots/"+betaID+"/read", strings.NewReader(`{}`))
	readReq.Header.Set("Content-Type", "application/json")
	readReq.Header.Set("Sec-Fetch-Site", "same-origin")
	readReq.AddCookie(aliceCookie)
	readResp, err := srv.Client().Do(readReq)
	if err != nil {
		t.Fatal(err)
	}
	readResp.Body.Close()
	if readResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /read status = %d", readResp.StatusCode)
	}

	readFrame := readSSEEvent(t, br, 5*time.Second)
	if readFrame.Event != "conversation_read" {
		t.Fatalf("after MarkRead: event = %q, want conversation_read", readFrame.Event)
	}
	var readPayload struct {
		ConversationID string  `json:"conversationId"`
		EventIDs       []int64 `json:"eventIds"`
	}
	if err := json.Unmarshal([]byte(readFrame.Data), &readPayload); err != nil {
		t.Fatal(err)
	}
	if readPayload.ConversationID != "bot-"+betaID || len(readPayload.EventIDs) != 1 || strconv.FormatInt(readPayload.EventIDs[0], 10) != frame2.ID {
		t.Fatalf("conversation_read payload = %+v", readPayload)
	}
	cancelStream()
	resp.Body.Close()

	// Reconnect with replayUnread=true (simulating an app update): alpha should be replayed silently
	// via event: unread_replay, while beta (already read) should NOT be replayed.
	streamCtx2, cancelStream2 := context.WithCancel(context.Background())
	defer cancelStream2()
	req2, _ := http.NewRequestWithContext(streamCtx2, "GET", srv.URL+"/api/notifications/stream?clientId=phone-1&replayUnread=true", nil)
	req2.AddCookie(aliceCookie)
	req2.Header.Set("Last-Event-ID", frame2.ID)
	resp2, err := srv.Client().Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	br2 := bufio.NewReader(resp2.Body)
	var replayedConvs []string
	var sawDone bool
	for !sawDone {
		ev := readSSEEvent(t, br2, 5*time.Second)
		switch ev.Event {
		case "unread_replay":
			var p webpush.NotificationEvent
			if err := json.Unmarshal([]byte(ev.Data), &p); err != nil {
				t.Fatal(err)
			}
			replayedConvs = append(replayedConvs, p.ConversationID)
		case "unread_replay_done":
			sawDone = true
		}
	}
	if len(replayedConvs) != 1 || replayedConvs[0] != "bot-"+alphaID {
		t.Fatalf("unread_replay convs = %v, want [bot-%s] (beta was already read)", replayedConvs, alphaID)
	}
}

func TestNotificationStreamHydratesBotAvatarFields(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "test")
	ensureChanges(h)
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, err := http.NewRequest("POST", srv.URL+"/api/accounts", strings.NewReader(`{"username":"alice","password":"password-twelve-chars"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("signup: %d", resp.StatusCode)
	}
	var aliceCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie {
			aliceCookie = c
		}
	}
	if aliceCookie == nil {
		t.Fatal("missing session cookie")
	}

	createReq, err := http.NewRequest("POST", srv.URL+"/api/bots", strings.NewReader(`{"slug":"alpha-bot","name":"Alpha Bot","emoji":"🧭","role":"Helps with tasks.","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`))
	if err != nil {
		t.Fatal(err)
	}
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("Sec-Fetch-Site", "same-origin")
	createReq.AddCookie(aliceCookie)
	createResp, err := srv.Client().Do(createReq)
	if err != nil {
		t.Fatal(err)
	}
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		var body strings.Builder
		_, _ = bufio.NewReader(createResp.Body).WriteTo(&body)
		t.Fatalf("create bot: %d %s", createResp.StatusCode, body.String())
	}
	var created struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}

	var aliceID int64
	if err := d.Owner.QueryRow(context.Background(), `SELECT id FROM accounts WHERE username = 'alice'`).Scan(&aliceID); err != nil {
		t.Fatal(err)
	}

	streamCtx, cancelStream := context.WithCancel(context.Background())
	defer cancelStream()
	sreq, err := http.NewRequestWithContext(streamCtx, "GET", srv.URL+"/api/notifications/stream?clientId=emu-avatar", nil)
	if err != nil {
		t.Fatal(err)
	}
	sreq.AddCookie(aliceCookie)
	sresp, err := srv.Client().Do(sreq)
	if err != nil {
		t.Fatal(err)
	}
	defer sresp.Body.Close()
	br := bufio.NewReader(sresp.Body)
	if first := readSSEEvent(t, br, 5*time.Second); first.Event != "connected" {
		t.Fatalf("first event: got %q, want connected", first.Event)
	}

	// 1. Live bot notification hydrates botEmoji + avatarTone matching /bots.
	if _, err := webpush.RecordEvent(context.Background(), d.Owner, aliceID, webpush.NotificationEvent{
		Kind:              "bot_reply",
		ConversationID:    "bot-" + created.ID,
		ConversationTitle: "Alpha Bot",
		Title:             "Alpha Bot",
		Body:              "All clear!",
		URL:               "/bots/alpha-bot?message=1",
		Urgency:           "normal",
	}); err != nil {
		t.Fatal(err)
	}
	evFrame := readSSEEvent(t, br, 5*time.Second)
	if evFrame.Event != "notification" {
		t.Fatalf("got event %q, want notification", evFrame.Event)
	}
	var botEv webpush.NotificationEvent
	if err := json.Unmarshal([]byte(evFrame.Data), &botEv); err != nil {
		t.Fatalf("unmarshal bot event: %v (%s)", err, evFrame.Data)
	}
	const wantTone = 3 // /bots' tone for alpha-bot; pinned identically in Android BubblePolicyTest.
	if got := (botRow{Slug: "alpha-bot"}).Tone(); got != wantTone {
		t.Fatalf("/bots tone for alpha-bot = %d, want %d", got, wantTone)
	}
	if botEv.BotEmoji != "🧭" || botEv.AvatarTone == nil || *botEv.AvatarTone != wantTone {
		t.Fatalf("live bot avatar = (%q, %v), want (🧭, %d) (raw: %s)", botEv.BotEmoji, botEv.AvatarTone, wantTone, evFrame.Data)
	}

	// Its character is what /bots draws, from its slug as none was chosen; the Android app's MascotTest pins the same.
	if botEv.AvatarShape != "cloud" || botEv.AvatarColor != "coral" {
		t.Fatalf("live bot character = %q %q", botEv.AvatarShape, botEv.AvatarColor)
	}

	// 2. Non-bot workflow notification omits botEmoji and avatarTone.
	if _, err := webpush.RecordEvent(context.Background(), d.Owner, aliceID, webpush.NotificationEvent{
		Kind:              "workflow_ask",
		ConversationID:    "workflow-xyz",
		ConversationTitle: "Deploy",
		Title:             "Deploy needs you",
		Body:              "Approve?",
		URL:               "/workflow-runs/xyz",
		Urgency:           "normal",
	}); err != nil {
		t.Fatal(err)
	}
	wfFrame := readSSEEvent(t, br, 5*time.Second)
	if strings.Contains(wfFrame.Data, "botEmoji") || strings.Contains(wfFrame.Data, "avatarTone") || strings.Contains(wfFrame.Data, "avatarShape") {
		t.Fatalf("non-bot event unexpectedly carried bot avatar fields: %s", wfFrame.Data)
	}

	// 3. unread_replay also hydrates botEmoji + avatarTone so updated apps keep bot avatars.
	replayReq, err := http.NewRequestWithContext(streamCtx, "GET", srv.URL+"/api/notifications/stream?clientId=emu-avatar-2&replayUnread=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	replayReq.AddCookie(aliceCookie)
	replayResp, err := srv.Client().Do(replayReq)
	if err != nil {
		t.Fatal(err)
	}
	defer replayResp.Body.Close()
	rbr := bufio.NewReader(replayResp.Body)
	var replayedBot *webpush.NotificationEvent
	for {
		f := readSSEEvent(t, rbr, 5*time.Second)
		if f.Event == "unread_replay" {
			var ev webpush.NotificationEvent
			if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
				t.Fatal(err)
			}
			if ev.ConversationID == "bot-"+created.ID {
				replayedBot = &ev
			}
		}
		if f.Event == "unread_replay_done" {
			break
		}
	}
	if replayedBot == nil || replayedBot.AvatarShape != "cloud" || replayedBot.AvatarColor != "coral" || replayedBot.BotEmoji != "🧭" || replayedBot.AvatarTone == nil || *replayedBot.AvatarTone != wantTone {
		t.Fatalf("unread_replay bot avatar = %+v, want emoji=🧭 tone=%d", replayedBot, wantTone)
	}
}
