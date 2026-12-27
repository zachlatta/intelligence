package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every answer of the server has X-Intelligence-App, so that a 404 or 5xx without it is a proxy's, for a
// server that is away: pages, redirects, refusals and what no route answers, signed in or not.
func TestEveryAnswerSaysItIsTheApps(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	seedBotPages(t, h)
	const nobody = "00000000-0000-4000-8000-000000000000"
	for _, c := range []struct {
		method, path string
		in, out      int // the status signed in, and signed out
	}{
		{"GET", "/", 302, 302},
		{"GET", "/login", 200, 200},
		{"GET", "/workflows", 200, 303},
		{"GET", "/workflow-runs/" + nobody, 404, 303},
		{"GET", "/bots/nobody", 404, 303},
		{"GET", "/bots-next/chief", 302, 303},
		{"GET", "/bots-shell", 200, 200},
		{"GET", "/hosts?hours=1", 301, 301},
		{"GET", "/devboxes/host-1/agents/a", 301, 301},
		{"GET", "//workflows", 0, 0}, // the mux's own redirect to the clean path
		{"GET", "/gmail/callback", 200, 200},
		{"GET", "/whats-new/media/nothing.png", 404, 404},
		{"GET", "/embed/signoffs/not-an-id", 400, 400},
		{"GET", "/nope", 404, 404},
		{"GET", "/api/nope", 404, 404},
		{"GET", "/api/page-probe", 200, 200},
		{"GET", "/hosts/nobody/older-workspaces", 404, 401},
		{"GET", "/api/queue/releases/" + nobody + "/git/info/refs", 404, 404}, // releases are off
		{"POST", "/workflows", 405, 405},
	} {
		for who, server := range map[string]http.Handler{"signed in": h, "signed out": anon(h)} {
			req := httptest.NewRequest(c.method, "https://example.com"+c.path, nil)
			want := c.out
			if who == "signed in" {
				signedIn(h, req)
				want = c.in
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			if want != 0 && rec.Code != want {
				t.Errorf("%s, %s %s = %d, want %d", who, c.method, c.path, rec.Code, want)
			}
			// the headers as they were sent: one set after the answer is not among them
			if got := rec.Result().Header.Get("X-Intelligence-App"); got != "1" {
				t.Errorf("%s, %s %s = %d with X-Intelligence-App %q, want 1", who, c.method, c.path, rec.Code, got)
			}
		}
	}

	// The database is away: the page's own 500, and the health check's 503.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for path, want := range map[string]int{"/workflows": 500, "/healthz": 503} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		signedIn(h, req)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Result().Header.Get("X-Intelligence-App"); rec.Code != want || got != "1" {
			t.Errorf("GET %s without a database = %d with X-Intelligence-App %q, want %d with 1", path, rec.Code, got, want)
		}
	}
}

// The Android app knows by its words what sw.js, and its static Bots page, say with no copy to show.
func TestTheAndroidAppKnowsTheOfflineAnswer(t *testing.T) {
	t.Parallel()
	kt, err := os.ReadFile(filepath.Join("..", "..", "android", "app", "src", "main", "java", "com", "zachlatta", "intelligence", "RestartPolicy.kt"))
	if err != nil {
		t.Fatal(err)
	}
	sw, err := os.ReadFile("sw.js")
	if err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile(filepath.Join("ts", "bots_next.tsx"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`OFFLINE_TEXT = "([^"]+)"`).FindSubmatch(kt)
	if m == nil {
		t.Fatal("RestartPolicy.kt has no OFFLINE_TEXT")
	}
	if !strings.Contains(string(sw), `new Response("`+string(m[1])+`"`) || !strings.Contains(string(page), `root.textContent = "`+string(m[1])+`"`) {
		t.Errorf("sw.js and bots_next.tsx do not both say the app's OFFLINE_TEXT %q", m[1])
	}
}
