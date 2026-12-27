package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// app is a stand-in server on ip:port that leads while ready.
type app struct {
	ready, healthy atomic.Bool
	srv            *httptest.Server
}

func newApp(t *testing.T, ip string, port int, h http.Handler) *app {
	t.Helper()
	a := &app{}
	a.ready.Store(true)
	a.healthy.Store(true)
	check := func(ok *atomic.Bool, word string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			says := word
			if !ok.Load() {
				says = "standby"
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			_, _ = io.WriteString(w, `{"status":"`+says+`"}`)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", check(&a.ready, "leading"))
	mux.HandleFunc("/healthz", check(&a.healthy, "ok"))
	mux.Handle("/", h)
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	a.srv = &httptest.Server{Listener: ln, Config: &http.Server{Handler: mux, ReadHeaderTimeout: time.Minute}}
	a.srv.Start()
	t.Cleanup(a.srv.Close)
	return a
}

func do(t *testing.T, method, url, accept string, body io.Reader) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

const browser = "text/html,application/xhtml+xml,*/*;q=0.8"

func TestWithNoServerItSaysSo(t *testing.T) {
	t.Parallel()
	n := newNames(t)
	proxy := startProxy(t, n, freePort(t))
	for _, c := range []struct {
		name, method, path, accept string
		page                       bool
	}{
		{"a page", "GET", "/workflows", browser, true},
		{"an API read", "GET", "/api/sql?q=select+1", "application/json", false},
		{"an API link opened in a browser", "GET", "/api/attachments/1", browser, false},
		{"an API write", "POST", "/api/attachments", "*/*", false},
		{"a write that accepts a page", "POST", "/workflows", browser, false},
		{"a script", "GET", "/nav.js", "*/*", false},
	} {
		resp, body := do(t, c.method, proxy+c.path, c.accept, nil)
		h := resp.Header
		if resp.StatusCode != 503 || h.Get("Retry-After") != "2" || h.Get("Cache-Control") != "no-store" || h.Get("X-Intelligence-Restarting") != "1" {
			t.Errorf("%s: %d %v", c.name, resp.StatusCode, h)
		}
		if page := strings.HasPrefix(h.Get("Content-Type"), "text/html"); page != c.page || strings.Contains(body, `http-equiv="refresh"`) != c.page {
			t.Errorf("%s: %s %q, want a page: %v", c.name, h.Get("Content-Type"), body, c.page)
		}
		if !strings.Contains(body, "Intelligence is restarting") {
			t.Errorf("%s: %q", c.name, body)
		}
	}
	if resp, body := do(t, "HEAD", proxy+"/workflows", browser, nil); resp.StatusCode != 503 || body != "" {
		t.Errorf("HEAD: %d %q", resp.StatusCode, body)
	}
}

// A server's own 503 is not made into the proxy's.
func TestAServersOwn503StaysAsItIs(t *testing.T) {
	t.Parallel()
	n, port := newNames(t), freePort(t)
	newApp(t, "127.0.0.2", port, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	n.set("127.0.0.2")
	proxy := startProxy(t, n, port)
	eventually(t, "the server's answer", func() bool { _, body := status(proxy + "/x"); return body == "busy\n" })
	resp, body := do(t, "GET", proxy+"/x", browser, nil)
	if body != "busy\n" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") || resp.Header.Get("X-Intelligence-Restarting") != "" {
		t.Errorf("%v %q", resp.Header, body)
	}
}

// The server that leads gets the requests, a healthy one when none leads, and never one that is
// neither.
func TestItPicksTheServerThatLeads(t *testing.T) {
	t.Parallel()
	n, port := newNames(t), freePort(t)
	says := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, name) })
	}
	old, next := newApp(t, "127.0.0.2", port, says("old")), newApp(t, "127.0.0.3", port, says("next"))
	next.ready.Store(false)
	n.set("127.0.0.3", "127.0.0.2")
	proxy := startProxy(t, n, port)
	is := func(want string) func() bool {
		return func() bool { _, body := status(proxy + "/"); return body == want }
	}
	eventually(t, "old answers", is("old"))
	for range 50 {
		if _, body := status(proxy + "/"); body != "old" {
			t.Fatalf("%q answered while old leads", body)
		}
	}
	next.ready.Store(true)
	old.ready.Store(false)
	eventually(t, "next answers", is("next"))
	next.ready.Store(false)
	old.healthy.Store(false)
	time.Sleep(time.Second)
	eventually(t, "a healthy one answers when none leads", is("next"))
	next.healthy.Store(false)
	eventually(t, "neither answers", func() bool { code, _ := status(proxy + "/"); return code == 503 })
}

// What came with a request reaches the server unchanged, with nothing added.
func TestHeadersPassUnchanged(t *testing.T) {
	t.Parallel()
	n, port := newNames(t), freePort(t)
	got := make(chan *http.Request, 1)
	newApp(t, "127.0.0.2", port, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/look" {
			got <- r
		}
	}))
	n.set("127.0.0.2")
	proxy := startProxy(t, n, port)
	eventually(t, "it answers", func() bool { code, _ := status(proxy + "/"); return code == 200 })
	query := "q=" + strings.Repeat("x", 60000) // a long SQL query in the URL
	req, err := http.NewRequestWithContext(t.Context(), "GET", proxy+"/look?"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "intelligence.example.com:8443"
	sent := map[string]string{"X-Forwarded-For": "203.0.113.9, 192.0.2.4", "X-Forwarded-Proto": "https", "X-Forwarded-Host": "intelligence.example.com:8443",
		"Tailscale-User-Login": "someone@example.com", "Authorization": "Bearer invented", "Cookie": "a=b; c=d", "User-Agent": "test", "Accept-Encoding": "identity"}
	for k, v := range sent {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	r := <-got
	if r.Host != req.Host || r.URL.RawQuery != query {
		t.Errorf("host %q, query of %d bytes", r.Host, len(r.URL.RawQuery))
	}
	for k, v := range sent {
		if g := r.Header.Values(k); len(g) != 1 || g[0] != v {
			t.Errorf("%s = %q, want %q", k, g, v)
		}
		delete(r.Header, k)
	}
	delete(r.Header, "Connection") // this connection's own: closed after the answer
	if len(r.Header) != 0 {
		t.Errorf("the proxy added %v", r.Header)
	}
}

// When a server closes a request's connection without an answer, a read goes to a server again; a
// write does not, for the server may have done it.
func TestOnlyReadsAreSentAgain(t *testing.T) {
	t.Parallel()
	n, port := newNames(t), freePort(t)
	var reads, writes atomic.Int32
	newApp(t, "127.0.0.2", port, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/drop":
			return
		case r.Method == http.MethodGet && reads.Add(1) > 1:
			_, _ = io.WriteString(w, "second")
			return
		case r.Method == http.MethodPost:
			writes.Add(1)
		}
		panic(http.ErrAbortHandler) // closes the connection
	}))
	n.set("127.0.0.2")
	proxy := startProxy(t, n, port)
	eventually(t, "it answers", func() bool { code, _ := status(proxy + "/"); return code == 200 })
	if resp, body := do(t, "GET", proxy+"/drop", "", nil); resp.StatusCode != 200 || body != "second" {
		t.Errorf("GET: %d %q", resp.StatusCode, body)
	}
	resp, _ := do(t, "POST", proxy+"/drop", "", strings.NewReader("a write"))
	if resp.StatusCode != 502 || resp.Header.Get("X-Intelligence-Restarting") != "" || writes.Load() != 1 {
		t.Errorf("POST: %d %v, and it came %d times", resp.StatusCode, resp.Header, writes.Load())
	}
}

func TestStreamsAndLargeBodies(t *testing.T) {
	t.Parallel()
	n, port := newNames(t), freePort(t)
	next, gone := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for range 3 {
			_, _ = io.WriteString(w, "data: x\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-next:
			case <-r.Context().Done():
				return
			}
		}
		<-r.Context().Done() // the browser left, though nothing is written
		close(gone)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			kind, b, err := c.Read(r.Context())
			if err != nil || c.Write(r.Context(), kind, b) != nil {
				return
			}
		}
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/begin", func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 5)
		_, _ = io.ReadFull(r.Body, b)
		next <- struct{}{} // the start of an upload arrives before its end is sent
		_, _ = io.Copy(w, r.Body)
	})
	mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) {})
	newApp(t, "127.0.0.2", port, mux)
	n.set("127.0.0.2")
	proxy := startProxy(t, n, port)
	eventually(t, "it answers", func() bool { code, _ := status(proxy + "/"); return code == 200 })

	ctx, leave := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, "GET", proxy+"/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	lines := bufio.NewReader(resp.Body)
	for i := range 3 {
		// the next event is written only once this one was read
		for range 2 {
			if _, err := lines.ReadString('\n'); err != nil {
				t.Fatal(err)
			}
		}
		if i < 2 {
			next <- struct{}{}
		}
	}
	next <- struct{}{}
	leave()
	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Error("the server never learned that the browser left the event stream")
	}

	conn, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(proxy, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	if err := conn.Write(t.Context(), websocket.MessageText, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, b, err := conn.Read(t.Context()); err != nil || string(b) != "hello" {
		t.Errorf("WebSocket: %q, %v", b, err)
	}

	large := make([]byte, 64<<20)
	_, _ = rand.Read(large)
	if _, body := do(t, "POST", proxy+"/echo", "", bytes.NewReader(large)); body != string(large) {
		t.Errorf("64 MiB there and back: %d bytes, or others", len(body))
	}

	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, "begin")
		<-next
		_, _ = io.WriteString(pw, "end")
		_ = pw.Close()
	}()
	if _, body := do(t, "POST", proxy+"/begin", "", pr); body != "end" {
		t.Errorf("an upload in two parts: %q", body)
	}
}
