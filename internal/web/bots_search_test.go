package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/bot"
)

// botMessageSearchSQL builds the exact read-only SQL query the /bots search box sends to /api/sql.
// Keep in sync with internal/web/ts/bots_next/search.ts (messageSearchQuery).
func botMessageSearchSQL(query string) string {
	lit := "'" + strings.ReplaceAll(strings.ReplaceAll(query, "\x00", ""), "'", "''") + "'"
	return fmt.Sprintf("SELECT id, bot_id, bot_slug, bot_name, archived, thread_id, is_default_thread, role, from_owner, sender, snippet, created_at, between_bots FROM search_bot_messages(%s, 50)", lit)
}

type sqlAPIResp struct {
	Columns []any   `json:"columns"`
	Rows    [][]any `json:"rows"`
	Error   string  `json:"error"`
}

func runSQLAPI(t *testing.T, h http.Handler, cookie *http.Cookie, query string) sqlAPIResp {
	t.Helper()
	body, err := json.Marshal(map[string]string{"query": query})
	if err != nil {
		t.Fatal(err)
	}
	var cookies []*http.Cookie
	if cookie != nil {
		cookies = []*http.Cookie{cookie}
	}
	rec := call(t, h, http.MethodPost, "/api/sql", string(body), sameOriginFetch, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/sql = %d: %s", rec.Code, rec.Body.String())
	}
	var resp sqlAPIResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode sql resp: %v", err)
	}
	if resp.Error != "" {
		t.Fatalf("sql error: %s", resp.Error)
	}
	return resp
}

// TestBotMessageSearchIsolationAndOrdering verifies that message search via /api/sql:
//   - covers all threads and archived bots of the signed-in account,
//   - matches case-insensitively, partial words, IDs, URLs, and LIKE wildcard chars,
//   - ranks owner/reply messages before between-bots messages, newest first within each group,
//   - never returns any message belonging to another account (RLS enforced).
func TestBotMessageSearchIsolationAndOrdering(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()

	// Create a second account with its own session cookie and bots/messages.
	otherAcct, err := ts.store.Create(ctx, "other-search-user", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	otherCookie := sessionFor(t, ts.store, otherAcct)

	// Seed Account A: active bot (main + side thread), archived bot, between-bots message (newest).
	var botA, botArch, botB string
	var thAMain, thASide, thArch, thB string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, role, provider, model, bg_provider, bg_model, created_by)
		VALUES ($1, 'maple', 'Maple', 'Helper', 'claude', 'm', 'claude', 'm', 'seed') RETURNING id::text`, ts.acct.ID).Scan(&botA); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, role, provider, model, bg_provider, bg_model, status, deleted_at, created_by)
		VALUES ($1, 'fern', 'Fern', 'Old bot', 'claude', 'm', 'claude', 'm', 'archived', now(), 'seed') RETURNING id::text`, ts.acct.ID).Scan(&botArch); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, role, provider, model, bg_provider, bg_model, created_by)
		VALUES ($1, 'other-bot', 'OtherBot', 'Other', 'claude', 'm', 'claude', 'm', 'seed') RETURNING id::text`, otherAcct.ID).Scan(&botB); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by) VALUES ($1, $2, '', true, 'seed') RETURNING id::text`, ts.acct.ID, botA).Scan(&thAMain); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by) VALUES ($1, $2, 'Side', false, 'seed') RETURNING id::text`, ts.acct.ID, botA).Scan(&thASide); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by) VALUES ($1, $2, '', true, 'seed') RETURNING id::text`, ts.acct.ID, botArch).Scan(&thArch); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by) VALUES ($1, $2, '', true, 'seed') RETURNING id::text`, otherAcct.ID, botB).Scan(&thB); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	var idOwnerOld, idArch, idSideNew, idBetweenNewest, idOther int64
	// Older owner message in main thread with URL, UUID, and %/_ characters.
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3, 'user', 'owner', 'account:demo', 'Check the Lantern_42 pass (50% off) at https://example.org/pass/11111111-2222', $4) RETURNING id`,
		ts.acct.ID, botA, thAMain, now.Add(-3*time.Hour)).Scan(&idOwnerOld); err != nil {
		t.Fatal(err)
	}
	// Archived bot reply.
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3, 'bot', 'bot', 'turn:00000000-0000-0000-0000-000000000000', 'Archived LANTERN note in shed.', $4) RETURNING id`,
		ts.acct.ID, botArch, thArch, now.Add(-2*time.Hour)).Scan(&idArch); err != nil {
		t.Fatal(err)
	}
	// Newer owner message in side thread.
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3, 'user', 'owner', 'account:demo', 'Bring the extra lantern batteries.', $4) RETURNING id`,
		ts.acct.ID, botA, thASide, now.Add(-1*time.Hour)).Scan(&idSideNew); err != nil {
		t.Fatal(err)
	}
	// Newest message overall, but between bots!
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3, 'user', 'bot', 'bot:scout', 'Synced lantern status between bots.', $4) RETURNING id`,
		ts.acct.ID, botA, thAMain, now.Add(-5*time.Minute)).Scan(&idBetweenNewest); err != nil {
		t.Fatal(err)
	}
	// Other account's message with the exact same keyword and URL.
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3, 'user', 'owner', 'account:other', 'Other account secret lantern 11111111-2222 https://example.org/pass/11111111-2222', $4) RETURNING id`,
		otherAcct.ID, botB, thB, now).Scan(&idOther); err != nil {
		t.Fatal(err)
	}

	// 1. Account A searches partial word "LANT" (case-insensitive, partial word).
	// Expect: owner/reply newest first (idSideNew, idArch, idOwnerOld), then between-bots (idBetweenNewest). Never idOther.
	resp := runSQLAPI(t, h, nil, botMessageSearchSQL("LANT"))
	gotIDs := make([]int64, 0, len(resp.Rows))
	for _, r := range resp.Rows {
		gotIDs = append(gotIDs, int64(r[0].(float64)))
	}
	wantIDs := []int64{idSideNew, idArch, idOwnerOld, idBetweenNewest}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("search 'LANT' ids = %v, want %v (other=%d)", gotIDs, wantIDs, idOther)
	}

	// 2. Account A searches pasted URL and UUID fragment.
	for _, q := range []string{"https://example.org/pass/11111111-2222", "11111111-2222", "Lantern_42 50%"} {
		r := runSQLAPI(t, h, nil, botMessageSearchSQL(q))
		if len(r.Rows) != 1 || int64(r.Rows[0][0].(float64)) != idOwnerOld {
			t.Fatalf("search %q = %v, want only [%d]", q, r.Rows, idOwnerOld)
		}
	}

	// 3. Account B searches "lantern": sees ONLY idOther, never any of Account A's messages.
	respB := runSQLAPI(t, h, otherCookie, botMessageSearchSQL("lantern"))
	if len(respB.Rows) != 1 || int64(respB.Rows[0][0].(float64)) != idOther {
		t.Fatalf("other account search 'lantern' = %v, want only [%d]", respB.Rows, idOther)
	}

	// 4. 1-character queries return 0 rows (minimum is 2 characters).
	respShort := runSQLAPI(t, h, nil, botMessageSearchSQL("l"))
	if len(respShort.Rows) != 0 {
		t.Fatalf("1-char search 'l' returned %d rows, want 0", len(respShort.Rows))
	}
}

// TestBotMessageSearchUnicodeTwoChar verifies R3: 2-character searches find accented Latin,
// Cyrillic, and CJK text identically to plain ILIKE.
func TestBotMessageSearchUnicodeTwoChar(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()

	chief := seedBotPages(t, h)
	if _, err := d.Owner.Exec(ctx, `DELETE FROM bot_messages WHERE thread_id = $1`, chief.DefaultThreadID); err != nil {
		t.Fatal(err)
	}
	samples := []struct {
		body    string
		queries []string
	}{
		{"Meet at the café tomorrow", []string{"af", "fé"}},
		{"A naïve approach works", []string{"na", "aï"}},
		{"Ask José about the keys", []string{"os", "sé"}},
		{"Tell Zoë we arrived", []string{"zo", "oë"}},
		{"Train to Köln leaves at 9", []string{"kö", "ln"}},
		{"Поездка в Москва запланирована", []string{"мо", "ск"}},
		{"東京の会議は午後三時です", []string{"東京", "会議"}},
	}
	wantID := map[string]int64{}
	for i, s := range samples {
		var id int64
		if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
			VALUES ($1, $2, $3, 'user', 'owner', 'account:demo', $4, now() - ($5 * interval '1 minute')) RETURNING id`,
			ts.acct.ID, chief.ID, chief.DefaultThreadID, s.body, len(samples)-i).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for _, q := range s.queries {
			wantID[q] = id
		}
	}
	for q, exp := range wantID {
		resp := runSQLAPI(t, h, nil, botMessageSearchSQL(q))
		if len(resp.Rows) != 1 || int64(resp.Rows[0][0].(float64)) != exp {
			t.Errorf("2-char Unicode search %q = %v, want [%d]", q, resp.Rows, exp)
		}
	}
}

// TestBotStreamAndSearchAgreeOnBetweenBots verifies that the chat stream (readBotMessages) and
// message search (search_bot_messages) use the single bot_message_search rule and agree on
// between_bots for every message kind.
func TestBotStreamAndSearchAgreeOnBetweenBots(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()

	chief := seedBotPages(t, h)
	if _, err := d.Owner.Exec(ctx, `DELETE FROM bot_messages WHERE thread_id = $1`, chief.DefaultThreadID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// 1) Owner message + bot reply (neither is between_bots).
	var tOwner string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, status, host, outcome, replied, created_by, created_at, started_at, finished_at)
		VALUES ($1, $2, $3, 'message', 'foreground', 'succeeded', 'host-1', 'replied', true, 'seed', $4, $4, $4) RETURNING id::text`,
		ts.acct.ID, chief.ID, chief.DefaultThreadID, now.Add(-6*time.Minute)).Scan(&tOwner); err != nil {
		t.Fatal(err)
	}
	var mOwnerUser, mOwnerBot int64
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, turn_id, body, created_at)
		VALUES ($1, $2, $3, 'user', 'owner', 'account:demo', $4, 'agree-token owner question', $5) RETURNING id`,
		ts.acct.ID, chief.ID, chief.DefaultThreadID, tOwner, now.Add(-6*time.Minute)).Scan(&mOwnerUser); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE bot_turns SET trigger_message_id = $1 WHERE id = $2`, mOwnerUser, tOwner); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, turn_id, body, created_at)
		VALUES ($1, $2, $3, 'bot', 'bot', 'turn:' || $4, $4::uuid, 'agree-token owner reply', $5) RETURNING id`,
		ts.acct.ID, chief.ID, chief.DefaultThreadID, tOwner, now.Add(-5*time.Minute)).Scan(&mOwnerBot); err != nil {
		t.Fatal(err)
	}

	// 2) Another bot's message + bot reply (both are between_bots).
	var tBot string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, status, host, outcome, replied, created_by, created_at, started_at, finished_at)
		VALUES ($1, $2, $3, 'message', 'foreground', 'succeeded', 'host-1', 'replied', true, 'seed', $4, $4, $4) RETURNING id::text`,
		ts.acct.ID, chief.ID, chief.DefaultThreadID, now.Add(-4*time.Minute)).Scan(&tBot); err != nil {
		t.Fatal(err)
	}
	var mBotUser, mBotReply int64
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, turn_id, body, created_at)
		VALUES ($1, $2, $3, 'user', 'bot', 'bot:scout', $4, 'agree-token bot ask', $5) RETURNING id`,
		ts.acct.ID, chief.ID, chief.DefaultThreadID, tBot, now.Add(-4*time.Minute)).Scan(&mBotUser); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE bot_turns SET trigger_message_id = $1 WHERE id = $2`, mBotUser, tBot); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, turn_id, body, created_at)
		VALUES ($1, $2, $3, 'bot', 'bot', 'turn:' || $4, $4::uuid, 'agree-token bot reply', $5) RETURNING id`,
		ts.acct.ID, chief.ID, chief.DefaultThreadID, tBot, now.Add(-3*time.Minute)).Scan(&mBotReply); err != nil {
		t.Fatal(err)
	}

	// 3) Bot reply that explicitly asked the owner (NOT between_bots even if triggered by another bot).
	var tAsked string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, status, host, outcome, replied, asked_owner, created_by, created_at, started_at, finished_at)
		VALUES ($1, $2, $3, 'message', 'foreground', 'succeeded', 'host-1', 'replied', true, true, 'seed', $4, $4, $4) RETURNING id::text`,
		ts.acct.ID, chief.ID, chief.DefaultThreadID, now.Add(-2*time.Minute)).Scan(&tAsked); err != nil {
		t.Fatal(err)
	}
	var mAskedUser, mAskedReply int64
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, turn_id, body, created_at)
		VALUES ($1, $2, $3, 'user', 'bot', 'bot:scout', $4, 'agree-token ask owner trigger', $5) RETURNING id`,
		ts.acct.ID, chief.ID, chief.DefaultThreadID, tAsked, now.Add(-2*time.Minute)).Scan(&mAskedUser); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE bot_turns SET trigger_message_id = $1 WHERE id = $2`, mAskedUser, tAsked); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, turn_id, body, created_at)
		VALUES ($1, $2, $3, 'bot', 'bot', 'turn:' || $4, $4::uuid, 'agree-token asked owner reply', $5) RETURNING id`,
		ts.acct.ID, chief.ID, chief.DefaultThreadID, tAsked, now.Add(-1*time.Minute)).Scan(&mAskedReply); err != nil {
		t.Fatal(err)
	}

	// Read via stream (?around_event_id=mOwnerUser loads all 6).
	rec := get(t, h, fmt.Sprintf("/api/bots/%s/stream?thread=%s&around_event_id=%d", chief.ID, chief.DefaultThreadID, mOwnerUser), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("stream = %d: %s", rec.Code, rec.Body.String())
	}
	streamBetween := map[int64]bool{}
	for _, ev := range parseSSE(t, rec.Body.Bytes()) {
		if ev.event == "message" {
			var m botStreamMessage
			if err := json.Unmarshal([]byte(ev.data), &m); err != nil {
				t.Fatal(err)
			}
			streamBetween[m.ID] = m.BetweenBots
		}
	}

	// Read via search_bot_messages.
	resp := runSQLAPI(t, h, nil, botMessageSearchSQL("agree-token"))
	searchBetween := map[int64]bool{}
	for _, r := range resp.Rows {
		searchBetween[int64(r[0].(float64))] = r[12].(bool)
	}

	want := map[int64]bool{
		mOwnerUser:  false,
		mOwnerBot:   false,
		mBotUser:    true,
		mBotReply:   true,
		mAskedUser:  true,
		mAskedReply: false,
	}
	for id, exp := range want {
		if streamBetween[id] != exp || searchBetween[id] != exp {
			t.Errorf("msg %d: stream=%v search=%v want=%v", id, streamBetween[id], searchBetween[id], exp)
		}
	}
}

// TestBotStreamAroundAndNewer verifies ?around_event_id= and ?newer_than= on GET /api/bots/{id}/stream
// plus history.lastId, so jumping to an old message loads a window around it and scrolling loads both
// older and newer messages.
func TestBotStreamAroundAndNewer(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()

	chief := seedBotPages(t, h)
	if _, err := d.Owner.Exec(ctx, `DELETE FROM bot_messages WHERE thread_id = $1`, chief.DefaultThreadID); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	rows, err := d.Owner.Query(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		SELECT $1, $2, $3, CASE WHEN n % 2 = 1 THEN 'user' ELSE 'bot' END, CASE WHEN n % 2 = 1 THEN 'owner' ELSE 'bot' END, 'seed',
		       'Message #' || n, now() - interval '1 day' + n * interval '1 minute'
		FROM generate_series(1, 120) n RETURNING id`, ts.acct.ID, chief.ID, chief.DefaultThreadID)
	if err != nil {
		t.Fatal(err)
	}
	ids, err = pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	target := ids[59] // #60, in the middle of 1..120

	// 1. ?around_event_id=<target> returns a window around target (older + target + newer) and history with firstId & lastId.
	rec := get(t, h, fmt.Sprintf("/api/bots/%s/stream?thread=%s&around_event_id=%d", chief.ID, chief.DefaultThreadID, target), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("around stream = %d: %s", rec.Code, rec.Body.String())
	}
	var hist struct {
		FirstID  int64 `json:"firstId"`
		LastID   int64 `json:"lastId"`
		UnreadID int64 `json:"unreadId"`
	}
	var msgs []botStreamMessage
	for _, ev := range parseSSE(t, rec.Body.Bytes()) {
		switch ev.event {
		case "history":
			if err := json.Unmarshal([]byte(ev.data), &hist); err != nil {
				t.Fatal(err)
			}
		case "message":
			var m botStreamMessage
			if err := json.Unmarshal([]byte(ev.data), &m); err != nil {
				t.Fatal(err)
			}
			msgs = append(msgs, m)
		}
	}
	if hist.FirstID != ids[0] || hist.LastID != ids[len(ids)-1] {
		t.Fatalf("history = %+v, want firstId=%d lastId=%d", hist, ids[0], ids[len(ids)-1])
	}
	if len(msgs) < 30 || msgs[0].ID >= target || msgs[len(msgs)-1].ID <= target {
		t.Fatalf("around window len=%d range=[%d..%d], want messages both before and after %d", len(msgs), msgs[0].ID, msgs[len(msgs)-1].ID, target)
	}
	if !slices.ContainsFunc(msgs, func(m botStreamMessage) bool { return m.ID == target }) {
		t.Fatalf("around window missing target %d", target)
	}

	// 2. ?newer_than=<last in window> returns the next ascending page of newer messages.
	after := msgs[len(msgs)-1].ID
	rec2 := get(t, h, fmt.Sprintf("/api/bots/%s/stream?thread=%s&newer_than=%d", chief.ID, chief.DefaultThreadID, after), nil)
	if rec2.Code != http.StatusOK {
		t.Fatalf("newer stream = %d: %s", rec2.Code, rec2.Body.String())
	}
	var newer []botStreamMessage
	for _, ev := range parseSSE(t, rec2.Body.Bytes()) {
		if ev.event == "message" {
			var m botStreamMessage
			if err := json.Unmarshal([]byte(ev.data), &m); err != nil {
				t.Fatal(err)
			}
			newer = append(newer, m)
		}
	}
	if len(newer) == 0 || newer[0].ID != after+1 {
		t.Fatalf("newer_than=%d returned %d msgs starting at %v, want starting at %d", after, len(newer), newer, after+1)
	}
	for i := 1; i < len(newer); i++ {
		if newer[i].ID <= newer[i-1].ID {
			t.Fatalf("newer messages not ascending: %d <= %d", newer[i].ID, newer[i-1].ID)
		}
	}
}

type sseEvent struct{ event, id, data string }

func parseSSE(t *testing.T, raw []byte) []sseEvent {
	t.Helper()
	var out []sseEvent
	for _, block := range bytes.Split(raw, []byte("\n\n")) {
		var ev sseEvent
		for _, line := range bytes.Split(block, []byte("\n")) {
			s := string(line)
			switch {
			case strings.HasPrefix(s, "event: "):
				ev.event = strings.TrimPrefix(s, "event: ")
			case strings.HasPrefix(s, "id: "):
				ev.id = strings.TrimPrefix(s, "id: ")
			case strings.HasPrefix(s, "data: "):
				ev.data = strings.TrimPrefix(s, "data: ")
			}
		}
		if ev.event != "" || ev.data != "" {
			out = append(out, ev)
		}
	}
	return out
}

// TestBotMessageSearchLargeUnbrokenBody verifies that saving a large unbroken message (no spaces,
// up to the app's message limit) completes quickly without timing out in bot_message_bigrams and
// remains searchable.
func TestBotMessageSearchLargeUnbrokenBody(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ctx := t.Context()

	chief := seedBotPages(t, h)
	if _, err := d.Owner.Exec(ctx, `DELETE FROM bot_messages WHERE thread_id = $1`, chief.DefaultThreadID); err != nil {
		t.Fatal(err)
	}
	// 200 KiB unbroken ASCII + Unicode suffix (no whitespace).
	body := strings.Repeat("abcdefghij0123456789", 10000) + "kö東京unbroken99"
	payload, err := json.Marshal(map[string]any{
		"text": body,
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rec := call(t, h, http.MethodPost, fmt.Sprintf("/api/bots/%s/messages", chief.Slug), string(payload), sameOriginFetch)
	elapsed := time.Since(start)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK && rec.Code != http.StatusAccepted {
		t.Fatalf("POST large unbroken message = %d (%v): %s", rec.Code, elapsed, rec.Body.String())
	}
	if elapsed > 5*time.Second {
		t.Fatalf("POST large unbroken message took %v, want < 5s", elapsed)
	}
	t.Logf("POST 200 KiB unbroken message completed in %v", elapsed.Round(time.Millisecond))
	for _, q := range []string{"kö", "東京", "unbroken99"} {
		resp := runSQLAPI(t, h, nil, botMessageSearchSQL(q))
		if len(resp.Rows) != 1 {
			t.Errorf("search %q on large unbroken message: got %d rows, want 1", q, len(resp.Rows))
		}
	}
}

// TestBotMessageSearchSpeed benchmarks message search on 50,000 realistic-length (~900 char avg)
// messages with varied text and linked bot_turns for the signed-in account (plus 5,000 for another
// account) as the account's own read-only Postgres role with RLS enabled, and end-to-end through
// POST /api/sql.
// BOTS_SEARCH_SPEED=1 scripts/with-test-postgres go test -count=1 -v -run TestBotMessageSearchSpeed ./internal/web
func TestBotMessageSearchSpeed(t *testing.T) {
	t.Parallel()
	if os.Getenv("BOTS_SEARCH_SPEED") == "" {
		t.Skip("BOTS_SEARCH_SPEED not set")
	}
	h, d := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()

	otherAcct, err := ts.store.Create(ctx, "bench-other", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	// Seed 10 bots for ts.acct (1 archived), 25,000 linked bot_turns, and 50,000 varied ~920-char
	// messages (mix of owner messages, bot replies, and between-bots turns), plus 5,000 messages
	// for otherAcct.
	for _, q := range []string{
		`WITH b AS (
			INSERT INTO bots (account_id, slug, name, role, provider, model, bg_provider, bg_model, status, deleted_at, created_by)
			SELECT $1, 'bot-' || n, 'Bot ' || n, 'Example bot', 'claude', 'm', 'claude', 'm',
			       CASE WHEN n = 10 THEN 'archived' ELSE 'active' END,
			       CASE WHEN n = 10 THEN now() - interval '10 days' ELSE NULL END, 'seed'
			FROM generate_series(1, 10) n RETURNING id, account_id
		)
		INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by)
		SELECT account_id, id, '', true, 'seed' FROM b`,
		`INSERT INTO bot_turns (id, account_id, bot_id, thread_id, kind, model_class, status, host, outcome, replied, created_by, created_at, started_at, finished_at)
		SELECT ('00000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid, $1, th.bot_id, th.id,
		       'message', 'foreground', 'succeeded', 'host-1', 'replied', true, 'seed',
		       now() - (25000 - n) * interval '4 minutes',
		       now() - (25000 - n) * interval '4 minutes',
		       now() - (25000 - n) * interval '4 minutes'
		FROM generate_series(1, 25000) n
		JOIN (SELECT *, row_number() OVER () - 1 AS k FROM bot_threads WHERE account_id = $1) th ON th.k = n % 10`,
		`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, turn_id, body, created_at)
		SELECT $1, t.bot_id, t.thread_id,
		       CASE WHEN s = 0 THEN 'user' ELSE 'bot' END,
		       CASE WHEN s = 0 AND n % 5 > 1 THEN 'owner' ELSE 'bot' END,
		       CASE WHEN s = 0 AND n % 5 > 1 THEN 'account:demo' WHEN s = 0 THEN 'bot:bot-1' ELSE 'turn:' || t.id::text END,
		       t.id,
		       (SELECT string_agg(substr(md5((n * 7 + s * 3 + w)::text), 1, 3 + (w % 6)), ' ')
		        FROM generate_series(1, CASE WHEN s = 0 THEN 60 ELSE 220 END) w)
		       || CASE WHEN n % 3 = 0 THEN ' the note is ready' ELSE '' END
		       || CASE WHEN n IN (50, 6000, 12000, 18000, 24000) THEN ' north shelter ref-8842 https://example.org/maps/lot-4 quokka' ELSE '' END
		       || CASE WHEN n <= 5000 AND n % 5 > 1 THEN ' oldword vyx' ELSE '' END
		       || CASE WHEN n <= 6000 THEN ' mkold' ELSE '' END
		       || CASE WHEN n % 10 = 2 THEN ' ownword' ELSE '' END,
		       t.created_at + s * interval '1 minute'
		FROM generate_series(1, 25000) n
		JOIN bot_turns t ON t.id = ('00000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid,
		     generate_series(0, 1) s
		ORDER BY n, s`,
		`UPDATE bot_turns t SET trigger_message_id = m.id
		 FROM bot_messages m
		 WHERE m.turn_id = t.id AND m.role = 'user' AND t.account_id = $1`,
	} {
		if _, err := d.Owner.Exec(ctx, q, ts.acct.ID); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM bot_messages WHERE account_id = $1`, ts.acct.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 50000 {
		t.Fatalf("seeded %d messages, want 50000", count)
	}
	otherSeed := `
WITH b AS (
	INSERT INTO bots (account_id, slug, name, role, provider, model, bg_provider, bg_model, created_by)
	VALUES ($1, 'other-1', 'Other 1', 'Other', 'claude', 'm', 'claude', 'm', 'seed') RETURNING id, account_id
),
th AS (
	INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by)
	SELECT account_id, id, '', true, 'seed' FROM b RETURNING id, account_id, bot_id
)
INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
SELECT th.account_id, th.bot_id, th.id, 'user', 'owner', 'account:other',
       'Other account quokka parking pass shelter https://example.org/maps/lot-4 note #' || n,
       now() - n * interval '1 minute'
FROM th, generate_series(1, 5000) n;`
	if _, err := d.Owner.Exec(ctx, otherSeed, otherAcct.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `VACUUM ANALYZE`); err != nil {
		t.Fatal(err)
	}

	pool, err := ts.store.Reader(ctx, ts.acct)
	if err != nil {
		t.Fatal(err)
	}
	var currentRole string
	var rlsStatus string
	var avgLen int
	if err := pool.QueryRow(ctx, `SELECT current_user, current_setting('row_security'), round(avg(length(body)))::int FROM bot_messages`).Scan(&currentRole, &rlsStatus, &avgLen); err != nil {
		t.Fatal(err)
	}
	t.Logf("Benchmark role=%s row_security=%s avg_len=%d chars (50,000 account rows + 25,000 turns + 5,000 other-account rows)", currentRole, rlsStatus, avgLen)

	queries := []struct {
		label string
		q     string
	}{
		{"2 chars rare (10 hits)", "qu"},
		{"2 chars mid-freq spread (~5,000 hits)", "wn"},
		{"2 chars mid-freq all-old (~6,000 hits)", "vy"},
		{"2 chars all-old (~12,000 hits)", "mk"},
		{"longer word all-old (~12,000 hits)", "mkold"},
		{"2 chars + common word", "wn note"},
		{"common word + 2 chars", "note wn"},
		{"2 chars + very common word", "ow the"},
		{"2 chars all-old + common word", "vy ready"},
		{"2 chars rare + very common word", "qu the"},
		{"2 chars common + rare word", "th shelter"},
		{"longer word all-old (~6,000 hits)", "oldword"},
		{"common word (~16,600 hits)", "note"},
		{"rare word (10 hits)", "shelter"},
		{"pasted id (10 hits)", "ref-8842"},
		{"pasted url (10 hits)", "https://example.org/maps/lot-4"},
	}

	const debounceMs = 60
	var report strings.Builder
	fmt.Fprintf(&report, "# 50,000-Message Realistic RLS Search Benchmark\n\n")
	fmt.Fprintf(&report, "- Role: `%s` (`row_security = %s`)\n", currentRole, rlsStatus)
	fmt.Fprintf(&report, "- Dataset: 50,000 `bot_messages` (varied text, avg %d chars, 25,000 linked `bot_turns`, 10 bots including 1 archived, mixed owner/reply/between-bots) + 5,000 `bot_messages` for a second account\n", avgLen)
	fmt.Fprintf(&report, "- Indexes: `bot_messages_account_body_trgm` (`USING gin (account_id, body gin_trgm_ops)` via `pg_trgm` + `btree_gin`) + `bot_messages_account_bigrams` (`USING gin (account_id, bot_message_bigrams(body))` for 2-char-only queries)\n")
	fmt.Fprintf(&report, "- UI typing debounce: %d ms (included in Total column)\n\n", debounceMs)
	fmt.Fprintf(&report, "| Query | SQL median | SQL p95 | HTTP `/api/sql` median | HTTP `/api/sql` p95 | Total w/ %dms debounce (p95) | Rows |\n", debounceMs)
	fmt.Fprintf(&report, "|---|---:|---:|---:|---:|---:|---:|\n")

	for _, tc := range queries {
		sql := botMessageSearchSQL(tc.q)
		// Warmup
		resp := runSQLAPI(t, h, nil, sql)
		nRows := len(resp.Rows)

		// Measure direct SQL as account's RLS role
		var sqlTimes []time.Duration
		for i := 0; i < 15; i++ {
			start := time.Now()
			rows, err := pool.Query(ctx, sql)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			rows.Close()
			sqlTimes = append(sqlTimes, time.Since(start))
		}
		slices.Sort(sqlTimes)
		sqlMed := sqlTimes[len(sqlTimes)/2].Round(10 * time.Microsecond)
		sqlP95 := sqlTimes[len(sqlTimes)*95/100].Round(10 * time.Microsecond)

		// Measure HTTP POST /api/sql end-to-end
		var httpTimes []time.Duration
		for i := 0; i < 15; i++ {
			start := time.Now()
			_ = runSQLAPI(t, h, nil, sql)
			httpTimes = append(httpTimes, time.Since(start))
		}
		slices.Sort(httpTimes)
		httpMed := httpTimes[len(httpTimes)/2].Round(10 * time.Microsecond)
		httpP95 := httpTimes[len(httpTimes)*95/100].Round(10 * time.Microsecond)
		totalP95 := httpP95 + time.Duration(debounceMs)*time.Millisecond

		t.Logf("%-32s sql med=%-8v p95=%-8v | http med=%-8v p95=%-8v | total_p95=%-8v | rows=%d", tc.label, sqlMed, sqlP95, httpMed, httpP95, totalP95, nRows)
		fmt.Fprintf(&report, "| `%s` (%s) | %v | %v | %v | %v | %v | %d |\n", tc.q, tc.label, sqlMed, sqlP95, httpMed, httpP95, totalP95, nRows)
		if totalP95 > 300*time.Millisecond {
			t.Errorf("%s: total p95 %v exceeds 300ms budget", tc.label, totalP95)
		}

		// EXPLAIN (ANALYZE, BUFFERS) as the RLS role
		exRows, err := pool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+sql)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := pgx.CollectRows(exRows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&report, "\n<details><summary>EXPLAIN (ANALYZE, BUFFERS) for <code>%s</code></summary>\n\n```text\n%s\n```\n</details>\n\n", tc.q, strings.Join(plan, "\n"))
	}

	if out := os.Getenv("BOTS_SEARCH_BENCH_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(report.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = bot.StatusActive // ensure import stays if needed
}
