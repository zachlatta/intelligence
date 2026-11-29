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

	// 3. Emit a test notification for bob (must NOT reach alice) and then for alice (MUST reach alice).
	postTest := func(c *http.Cookie) {
		r, err := http.NewRequest("POST", srv.URL+"/api/notifications/test", strings.NewReader(`{}`))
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
		if res.StatusCode != http.StatusCreated {
			t.Fatalf("POST /api/notifications/test: %d", res.StatusCode)
		}
	}

	postTest(bobCookie)
	postTest(aliceCookie)

	evFrame := readSSEEvent(t, br, 5*time.Second)
	if evFrame.Event != "notification" || evFrame.ID == "" {
		t.Fatalf("expected notification event with id, got %+v", evFrame)
	}
	var ev webpush.NotificationEvent
	if err := json.Unmarshal([]byte(evFrame.Data), &ev); err != nil {
		t.Fatalf("unmarshal event: %v (%s)", err, evFrame.Data)
	}
	if ev.Kind != "test" || ev.ConversationID == "" || ev.URL == "" {
		t.Fatalf("unexpected test notification payload: %+v", ev)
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
		time.Sleep(50 * time.Millisecond)
	}
	if out := querySQL(aliceCookie, `SELECT connected FROM notification_stream_clients WHERE client_id = 'pixel-1'`); !strings.Contains(out, `[[false]]`) {
		t.Fatalf("expected connected=false after stream close, got %s", out)
	}

	// 5. Emit another notification while disconnected, then reconnect with Last-Event-ID and verify replay!
	postTest(aliceCookie)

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

// The test bubble must open a page that exists: an Android bubble for a sessionless test
// once opened "/grimm", which has no route and showed "404 page not found".
func TestNotificationTestEventURLIsRoutable(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "test")

	rec := post(t, h, "/api/notifications/test", "", []byte(`{}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/notifications/test: %d %s", rec.Code, rec.Body.String())
	}
	var ev webpush.NotificationEvent
	if err := json.Unmarshal(rec.Body.Bytes(), &ev); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if ev.URL != "/" {
		t.Fatalf("test event URL = %q, want %q (the Grimm home)", ev.URL, "/")
	}
	if page := get(t, h, ev.URL, nil); page.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", ev.URL, page.Code)
	}
}

// Old test events and hand-typed links point at the bare "/grimm"; they must reach the Grimm
// home instead of a 404.
func TestBareGrimmPathRedirectsHome(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "test")
	for _, path := range []string{"/grimm", "/grimm/"} {
		for name, handler := range map[string]http.Handler{"signed in": h, "anonymous": anon(h)} {
			rec := get(t, handler, path, nil)
			if rec.Code != http.StatusSeeOther && rec.Code != http.StatusMovedPermanently && rec.Code != http.StatusFound {
				t.Fatalf("%s GET %s = %d, want a redirect", name, path, rec.Code)
			}
			if loc := rec.Header().Get("Location"); loc != "/" {
				t.Fatalf("%s GET %s Location = %q, want %q", name, path, loc, "/")
			}
		}
	}
}
