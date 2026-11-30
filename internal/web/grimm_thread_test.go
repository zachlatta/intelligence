package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestGrimmThreadCursorRoundTrip(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 29, 18, 30, 45, 123456000, time.UTC)
	cur := encodeThreadCursor(at, "t1.42")
	if cur == "" {
		t.Fatal("expected non-empty cursor")
	}
	gotAt, gotID, ok := decodeThreadCursor(cur)
	if !ok {
		t.Fatalf("decodeThreadCursor(%q) failed", cur)
	}
	if !gotAt.Equal(at) || gotID != "t1.42" {
		t.Fatalf("decoded (%v, %q), want (%v, %q)", gotAt, gotID, at, "t1.42")
	}
	for _, bad := range []string{"", "not-base64!!!", "e30", "eyJhIjoiMjAyNi0xMS0yOVQxODozMDo0NVoiLCJpIjoiIn0"} {
		if _, _, ok := decodeThreadCursor(bad); ok {
			t.Errorf("decodeThreadCursor(%q) = ok, want false", bad)
		}
	}
}

type threadPageResp struct {
	Items []struct {
		ItemID string `json:"item_id"`
		Kind   string `json:"kind"`
		At     string `json:"at"`
		Body   string `json:"body"`
	} `json:"items"`
	More      bool   `json:"more"`
	Before    string `json:"before"`
	MoreAfter bool   `json:"more_after"`
}

func seedGrimmTurns(t *testing.T, h http.Handler, sessionID string, turns, nonHumanPerTurn int, base time.Time) []string {
	t.Helper()
	d := h.(*testServer).d
	var acct int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM grimm_sessions WHERE id = $1`, sessionID).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	var ids []string
	step := 0
	for turn := 1; turn <= turns; turn++ {
		step++
		var msgID int64
		if err := d.Owner.QueryRow(t.Context(),
			`INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body, delivered_at, created_at)
			 VALUES ($1, $2, 'thread', 'human', '', 'human', $3, $4, $4) RETURNING id`,
			sessionID, acct, fmt.Sprintf("turn %02d human", turn), base.Add(time.Duration(step)*time.Second)).Scan(&msgID); err != nil {
			t.Fatalf("seed turn %d human: %v", turn, err)
		}
		ids = append(ids, fmt.Sprintf("m%d", msgID))
		for j := 1; j <= nonHumanPerTurn; j++ {
			step++
			if err := d.Owner.QueryRow(t.Context(),
				`INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body, delivered_at, created_at)
				 VALUES ($1, $2, 'thread', 'intelligence', '', 'notice', $3, $4, $4) RETURNING id`,
				sessionID, acct, fmt.Sprintf("turn %02d reply %02d", turn, j), base.Add(time.Duration(step)*time.Second)).Scan(&msgID); err != nil {
				t.Fatalf("seed turn %d reply %d: %v", turn, j, err)
			}
			ids = append(ids, fmt.Sprintf("m%d", msgID))
		}
	}
	return ids
}

func TestGrimmThreadPageTurnAligned(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	seedGrimmTurns(t, h, created.ID, 20, 4, base) // 20 turns * 5 rows = 100 rows

	// Add a huge body in turn 1 so we verify trimEntry runs on older pages too.
	huge := strings.Repeat("x", 20000)
	if _, err := d.Owner.Exec(t.Context(),
		`UPDATE grimm_messages SET body = $1 WHERE session_id = $2 AND body = 'turn 01 reply 01'`,
		huge, created.ID); err != nil {
		t.Fatal(err)
	}

	// Page 1: default 12 human turns -> turns 9..20 (60 rows), starting at turn 9 human.
	r1 := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread", nil)
	if r1.Code != http.StatusOK {
		t.Fatalf("page 1: %d %s", r1.Code, r1.Body)
	}
	var p1 threadPageResp
	if err := json.Unmarshal(r1.Body.Bytes(), &p1); err != nil {
		t.Fatal(err)
	}
	if len(p1.Items) != 60 || !p1.More || p1.Before == "" {
		t.Fatalf("page 1: got %d items, more=%v, before=%q; want 60, true, non-empty", len(p1.Items), p1.More, p1.Before)
	}
	if p1.Items[0].Kind != "human" || p1.Items[0].Body != "turn 09 human" {
		t.Fatalf("page 1 first item = (%s, %q), want (human, turn 09 human)", p1.Items[0].Kind, p1.Items[0].Body)
	}
	if p1.Items[len(p1.Items)-1].Body != "turn 20 reply 04" {
		t.Fatalf("page 1 last item = %q, want turn 20 reply 04", p1.Items[len(p1.Items)-1].Body)
	}

	// Page 2: follow opaque before cursor -> turns 1..8 (40 rows), more=false.
	r2 := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread?before="+url.QueryEscape(p1.Before), nil)
	if r2.Code != http.StatusOK {
		t.Fatalf("page 2: %d %s", r2.Code, r2.Body)
	}
	var p2 threadPageResp
	if err := json.Unmarshal(r2.Body.Bytes(), &p2); err != nil {
		t.Fatal(err)
	}
	if len(p2.Items) != 40 || p2.More || p2.Before != "" {
		t.Fatalf("page 2: got %d items, more=%v, before=%q; want 40, false, empty", len(p2.Items), p2.More, p2.Before)
	}
	if p2.Items[0].Body != "turn 01 human" || p2.Items[len(p2.Items)-1].Body != "turn 08 reply 04" {
		t.Fatalf("page 2 bounds: %q .. %q", p2.Items[0].Body, p2.Items[len(p2.Items)-1].Body)
	}
	// Verify trimEntry trimmed the huge body on the older page.
	if !strings.Contains(p2.Items[1].Body, "more bytes") || len(p2.Items[1].Body) >= len(huge) {
		t.Errorf("expected older page item to be trimmed by trimEntry, got len=%d", len(p2.Items[1].Body))
	}

	// Custom limit=3 -> turns 18..20 (15 rows).
	r3 := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread?limit=3", nil)
	if r3.Code != http.StatusOK {
		t.Fatalf("limit=3: %d %s", r3.Code, r3.Body)
	}
	var p3 threadPageResp
	_ = json.Unmarshal(r3.Body.Bytes(), &p3)
	if len(p3.Items) != 15 || !p3.More || p3.Items[0].Body != "turn 18 human" {
		t.Fatalf("limit=3: got %d items, more=%v, first=%q", len(p3.Items), p3.More, p3.Items[0].Body)
	}
}

func TestGrimmThreadPageRowCapPreservesTurnBoundary(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	// 8 turns * 55 rows each = 440 rows. Within 300 rows, 5 complete turns = 275 rows fit;
	// turn 3 would split at row 300, so page 1 must cut cleanly at turn 4 human (275 rows).
	seedGrimmTurns(t, h, created.ID, 8, 54, base)

	r1 := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread", nil)
	if r1.Code != http.StatusOK {
		t.Fatalf("page 1: %d %s", r1.Code, r1.Body)
	}
	var p1 threadPageResp
	_ = json.Unmarshal(r1.Body.Bytes(), &p1)
	if len(p1.Items) != 275 || !p1.More || p1.Before == "" {
		t.Fatalf("page 1: got %d items, more=%v, before=%q; want 275, true, non-empty", len(p1.Items), p1.More, p1.Before)
	}
	if p1.Items[0].Kind != "human" || p1.Items[0].Body != "turn 04 human" {
		t.Fatalf("page 1 did not align to human turn boundary: (%s, %q)", p1.Items[0].Kind, p1.Items[0].Body)
	}

	r2 := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread?before="+url.QueryEscape(p1.Before), nil)
	var p2 threadPageResp
	_ = json.Unmarshal(r2.Body.Bytes(), &p2)
	if len(p2.Items) != 165 || p2.More {
		t.Fatalf("page 2: got %d items, more=%v; want 165, false", len(p2.Items), p2.More)
	}

	// Also verify fallback when a session has >300 non-human rows and no human boundary in the window.
	rec2 := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	var created2 struct{ ID string }
	_ = json.Unmarshal(rec2.Body.Bytes(), &created2)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_messages (session_id, account_id, channel, sender, kind, body, created_at)
		SELECT s.id, s.account_id, 'thread', 'intelligence', 'notice', 'note ' || n, now() - interval '1 hour' + n * interval '1 second'
		FROM grimm_sessions s, generate_series(1, 350) n WHERE s.id = $1`, created2.ID); err != nil {
		t.Fatal(err)
	}
	n1 := get(t, h, "/api/grimm/sessions/"+created2.ID+"/thread", nil)
	var np1 threadPageResp
	_ = json.Unmarshal(n1.Body.Bytes(), &np1)
	if len(np1.Items) != 300 || !np1.More || np1.Before == "" {
		t.Fatalf("no-human page 1: got %d items, more=%v, before=%q; want 300, true, non-empty", len(np1.Items), np1.More, np1.Before)
	}
	n2 := get(t, h, "/api/grimm/sessions/"+created2.ID+"/thread?before="+url.QueryEscape(np1.Before), nil)
	var np2 threadPageResp
	_ = json.Unmarshal(n2.Body.Bytes(), &np2)
	if len(np2.Items) != 50 || np2.More {
		t.Fatalf("no-human page 2: got %d items, more=%v; want 50, false", len(np2.Items), np2.More)
	}
}

func TestGrimmThreadAround(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	ids := seedGrimmTurns(t, h, created.ID, 30, 3, base) // 30 turns * 4 rows = 120 rows

	// Target an item in turn 15 (index 14*4 + 2 = 58 -> "turn 15 reply 02") with limit=3.
	// Expect 3 turns ending at target (turns 13..15) + 3 turns after (rest of turn 15 + turns 16..18).
	targetID := ids[14*4+2]
	r := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread?around="+url.QueryEscape(targetID)+"&limit=3", nil)
	if r.Code != http.StatusOK {
		t.Fatalf("around: %d %s", r.Code, r.Body)
	}
	var p threadPageResp
	if err := json.Unmarshal(r.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if !p.More || p.Before == "" || !p.MoreAfter {
		t.Fatalf("around flags: more=%v before=%q more_after=%v; want true, non-empty, true", p.More, p.Before, p.MoreAfter)
	}
	if p.Items[0].Body != "turn 13 human" {
		t.Fatalf("around first = %q, want turn 13 human", p.Items[0].Body)
	}
	if p.Items[len(p.Items)-1].Body != "turn 18 reply 03" {
		t.Fatalf("around last = %q, want turn 18 reply 03", p.Items[len(p.Items)-1].Body)
	}
	foundTarget := false
	for _, it := range p.Items {
		if it.ItemID == targetID {
			foundTarget = true
			break
		}
	}
	if !foundTarget {
		t.Fatalf("around response did not include target %s", targetID)
	}

	// Around near the newest end -> more_after=false.
	nearEnd := ids[28*4] // turn 29 human
	rEnd := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread?around="+url.QueryEscape(nearEnd)+"&limit=3", nil)
	var pEnd threadPageResp
	_ = json.Unmarshal(rEnd.Body.Bytes(), &pEnd)
	if pEnd.MoreAfter || pEnd.Items[len(pEnd.Items)-1].Body != "turn 30 reply 03" {
		t.Fatalf("around near end: more_after=%v last=%q", pEnd.MoreAfter, pEnd.Items[len(pEnd.Items)-1].Body)
	}

	// Missing item -> 404.
	if r404 := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread?around=m999999999", nil); r404.Code != http.StatusNotFound {
		t.Errorf("around missing: %d, want 404", r404.Code)
	}
	// Mutually exclusive before + around -> 400.
	if r400 := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread?before="+url.QueryEscape(p.Before)+"&around="+url.QueryEscape(targetID), nil); r400.Code != http.StatusBadRequest {
		t.Errorf("before+around: %d, want 400", r400.Code)
	}
	// Bad cursor -> 400.
	if rBad := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread?before=not-a-cursor", nil); rBad.Code != http.StatusBadRequest {
		t.Errorf("bad cursor: %d, want 400", rBad.Code)
	}
	// Bad limit -> 400.
	if rLim := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread?limit=0", nil); rLim.Code != http.StatusBadRequest {
		t.Errorf("limit=0: %d, want 400", rLim.Code)
	}
}

func TestGrimmThreadStreamFirstSnapshotMatchesAPI(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	seedGrimmTurns(t, h, created.ID, 18, 2, base) // 18 turns * 3 rows = 54 rows

	events, cancel := openSSE(t, h, "/api/grimm/sessions/"+created.ID+"/stream")
	defer cancel()
	var first struct {
		Items []struct {
			ItemID string `json:"item_id"`
			Body   string `json:"body"`
		} `json:"items"`
		Reset  bool   `json:"reset"`
		More   bool   `json:"more"`
		Before string `json:"before"`
	}
	for e := range events {
		if e[0] == "thread" {
			_ = json.Unmarshal([]byte(e[1]), &first)
			break
		}
	}
	if !first.Reset || !first.More || first.Before == "" || len(first.Items) != 36 {
		t.Fatalf("SSE first snapshot: reset=%v more=%v before=%q items=%d; want true, true, non-empty, 36",
			first.Reset, first.More, first.Before, len(first.Items))
	}
	if first.Items[0].Body != "turn 07 human" {
		t.Fatalf("SSE first item = %q, want turn 07 human", first.Items[0].Body)
	}

	// Follow SSE's before cursor via HTTP API -> remaining 6 turns = 18 rows.
	r := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread?before="+url.QueryEscape(first.Before), nil)
	if r.Code != http.StatusOK {
		t.Fatalf("follow SSE before: %d %s", r.Code, r.Body)
	}
	var older threadPageResp
	_ = json.Unmarshal(r.Body.Bytes(), &older)
	if len(older.Items) != 18 || older.More || older.Items[0].Body != "turn 01 human" || older.Items[len(older.Items)-1].Body != "turn 06 reply 02" {
		t.Fatalf("older after SSE: items=%d more=%v range=%q..%q", len(older.Items), older.More, older.Items[0].Body, older.Items[len(older.Items)-1].Body)
	}
}

func TestGrimmThreadAccessControl(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	// Unauthenticated -> 401.
	req := httptest.NewRequest("GET", "/api/grimm/sessions/"+created.ID+"/thread", nil)
	w := httptest.NewRecorder()
	h.(*testServer).Handler.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated: %d, want 401", w.Code)
	}

	// Invalid UUID -> 404.
	if r := get(t, h, "/api/grimm/sessions/not-a-uuid/thread", nil); r.Code != http.StatusNotFound {
		t.Errorf("invalid id: %d, want 404", r.Code)
	}

	// Another account -> 404 (RLS).
	otherHeaders, _, _ := otherAccount(t, h, d)
	if r := get(t, h, "/api/grimm/sessions/"+created.ID+"/thread", otherHeaders); r.Code != http.StatusNotFound {
		t.Errorf("other account: %d, want 404", r.Code)
	}
}
