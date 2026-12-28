package web

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

var takesGzip = map[string]string{"Accept-Encoding": "gzip, deflate, br"}

func gunzip(t *testing.T, b []byte) string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// Pages, styles, scripts and JSON are gzipped for a client that takes it, and are the same bytes
// once decompressed; any other client gets them plain.
func TestTextResponsesAreGzippedAndDecompressToTheSameBytes(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	now := time.Now()
	h := newServer(t, d, d.Owner, "c0ffee", func(c *Config) { c.Now = func() time.Time { return now } })
	sendReport(t, h, sampleReport)
	for path, kind := range map[string]string{
		"/hosts": "text/html", "/resources": "text/html", "/schedules": "text/html",
		"/hosts/host-1/workspaces/w-app/agents/new": "text/html", "/api/hosts": "application/json",
		"/ui.css": "text/css", "/nav.js": "text/javascript", "/bots_next.js": "text/javascript",
	} {
		plain := get(t, h, path, nil)
		zipped := get(t, h, path, takesGzip)
		if plain.Code != http.StatusOK || !strings.HasPrefix(plain.Header().Get("Content-Type"), kind) || plain.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s plain = %d %v", path, plain.Code, plain.Header())
			continue
		}
		if zipped.Code != http.StatusOK || zipped.Header().Get("Content-Encoding") != "gzip" || zipped.Header().Get("Content-Type") != plain.Header().Get("Content-Type") {
			t.Errorf("%s zipped = %d %v", path, zipped.Code, zipped.Header())
			continue
		}
		for name, rec := range map[string]*httptest.ResponseRecorder{"plain": plain, "zipped": zipped} {
			if got := rec.Header().Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
				t.Errorf("%s %s: Vary = %q", path, name, got)
			}
		}
		if n := zipped.Header().Get("Content-Length"); n != "" && n != strconv.Itoa(zipped.Body.Len()) {
			t.Errorf("%s: Content-Length %s for %d zipped bytes", path, n, zipped.Body.Len())
		}
		if zipped.Body.Len() >= plain.Body.Len() {
			t.Errorf("%s: %d bytes zipped, %d plain", path, zipped.Body.Len(), plain.Body.Len())
		}
		if got := gunzip(t, zipped.Body.Bytes()); got != plain.Body.String() {
			t.Errorf("%s decompresses to %d bytes, not the %d plain ones", path, len(got), plain.Body.Len())
		}
	}
}

// A browser that kept a gzipped script or style revalidates it with the tag it came with.
func TestAGzippedAssetStillRevalidates(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	plain, zipped := get(t, h, "/ui.css", nil).Header().Get("ETag"), get(t, h, "/ui.css", takesGzip).Header().Get("ETag")
	if zipped != "W/"+plain {
		t.Errorf("ETag %q zipped, %q plain", zipped, plain)
	}
	for _, tag := range []string{plain, zipped} {
		rec := get(t, h, "/ui.css", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": tag})
		if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Vary") != "Accept-Encoding" {
			t.Errorf("If-None-Match %s = %d, %d bytes, %v", tag, rec.Code, rec.Body.Len(), rec.Header())
		}
	}
}

func TestTheHostBinaryIsSentAsItIs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	binary := strings.Repeat("a host binary, long enough to compress\n", 1000)
	if err := os.WriteFile(filepath.Join(dir, "intelligence-linux-amd64"), []byte(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "c0ffee", func(c *Config) { c.BinDir = dir })
	for _, path := range []string{hostclient.BinaryPath("linux", "amd64"), "/api/devbox/binary/linux/amd64"} {
		rec := get(t, h, path, takesGzip)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != binary ||
			rec.Header().Get("Content-Length") != strconv.Itoa(len(binary)) || rec.Header().Get("Accept-Ranges") != "bytes" {
			t.Errorf("%s = %d, %d of %d bytes, %v", path, rec.Code, rec.Body.Len(), len(binary), rec.Header())
		}
	}
}

// A page's event stream reaches a browser (they all take gzip) plain and event by event.
func TestEventStreamsAreNeitherGzippedNorHeldBack(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	demo := seedRunPageDemo(t, d, h)
	ensureChanges(h)
	srv := httptest.NewServer(anon(h))
	defer srv.Close()
	for _, path := range []string{"/api/workflow-runs/" + demo.Live + "/stream", "/api/workflow-map/stream", "/api/notifications/stream", "/api/bots/stream"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(h.cookie)
		req.Header.Set("Accept-Encoding", "gzip") // set here, so the client does not decompress
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Content-Encoding") != "" {
			t.Errorf("%s = %d %v", path, resp.StatusCode, resp.Header)
		}
		// the stream is still open: what arrives was not held for its end
		line, err := bufio.NewReader(resp.Body).ReadString('\n')
		if err != nil || !strings.Contains(line, ":") {
			t.Errorf("%s began %q, %v", path, line, err)
		}
		_ = resp.Body.Close()
	}
}

// A large chat opens over gzip, including its ready event. A single small update
// afterwards must still arrive without waiting for more data or a disconnect.
func TestBotStreamCompressesLargeOpeningsAndFlushesUpdates(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	chief := seedBotPages(t, h)
	srv := serve(t, h)
	open := func(accept, encoding string) *bufio.Reader {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/bots/chief/stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(h.(*testServer).cookie)
		req.Header.Set("Accept-Encoding", accept)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != encoding || !variesOnEncoding(resp.Header) {
			t.Errorf("accept %q: got %d %v, want encoding %q and Vary", accept, resp.StatusCode, resp.Header, encoding)
		}
		if resp.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = z.Close() })
			return bufio.NewReader(z)
		}
		return bufio.NewReader(resp.Body)
	}
	ready := func(f sseFrame) bool { return f.Event == "ready" }
	var small runStreamLog
	small.read(t, open("gzip", ""), ready)
	body := strings.Repeat("Example entry. ", 1800)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body)
		SELECT account_id, id, $2, 'bot', 'bot', 'seed', $3 FROM bots WHERE id = $1`, chief.ID, chief.DefaultThreadID, body); err != nil {
		t.Fatal(err)
	}
	var plain, zipped runStreamLog
	plain.read(t, open("br, gzip;Q=0.", ""), ready)
	r := open("gzip, br", "gzip")
	zipped.read(t, r, ready)
	if !slices.Equal(plain.frames, zipped.frames) || len(zipped.of("message")) != 3 {
		t.Fatal("the compressed opening changed the events")
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"One more entry"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatal(rec.Code)
	}
	live := zipped.read(t, r, func(f sseFrame) bool { return f.Event == "message" })
	if got := decodeFrame[botStreamMessage](t, live).Body; got != "One more entry" {
		t.Fatalf("unexpected live message: %q", got)
	}
}

func TestCompressedLeavesOtherResponsesAlone(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("some words to compress. ", 200)
	typed := func(contentType, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, c := range map[string]struct {
		h      http.HandlerFunc
		method string
		header map[string]string
		want   string
		zipped bool
	}{
		"html":         {h: typed("text/html; charset=utf-8", long), want: long, zipped: true},
		"json":         {h: typed("application/json", long), want: long, zipped: true},
		"small":        {h: typed("text/html", "short"), want: "short"},
		"image":        {h: typed("image/png", long), want: long},
		"event stream": {h: typed("text/event-stream", long), want: long},
		"gzip refused": {h: typed("text/html", long), header: map[string]string{"Accept-Encoding": "gzip;q=0"}, want: long},
		"gzip zero":    {h: typed("text/html", long), header: map[string]string{"Accept-Encoding": "gzip;q=0."}, want: long},
		"gzip upper":   {h: typed("text/html", long), header: map[string]string{"Accept-Encoding": "gzip; Q=0.000"}, want: long},
		"gzip low":     {h: typed("text/html", long), header: map[string]string{"Accept-Encoding": "gzip; q=0.01"}, want: long, zipped: true},
		"no gzip":      {h: typed("text/html", long), header: map[string]string{"Accept-Encoding": "br"}, want: long},
		"range":        {h: typed("text/html", long), header: map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-9"}, want: long},
		"head":         {h: typed("text/html", long), method: http.MethodHead, want: long}, // net/http drops the body
		"many small parts": {want: strings.Repeat("part ", 1000), zipped: true, h: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			writeParts(w, 1000)
		}},
		"no type": {want: long, zipped: true, h: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, long)
		}},
		"already encoded": {want: long, h: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", "br")
			typed("text/css", long)(w, nil)
		}},
		"flushed early": {want: "part " + long, h: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			writeParts(w, 1)
			_ = http.NewResponseController(w).Flush()
			_, _ = io.WriteString(w, long)
		}},
	} {
		method, header := c.method, c.header
		if method == "" {
			method = http.MethodGet
		}
		if header == nil {
			header = takesGzip
		}
		rec := call(t, compressed(c.h), method, "/", "", header)
		body := rec.Body.String()
		if got := rec.Header().Get("Content-Encoding") == "gzip"; got != c.zipped {
			t.Errorf("%s: gzipped %v, want %v", name, got, c.zipped)
			continue
		}
		if c.zipped {
			body = gunzip(t, rec.Body.Bytes())
		}
		if rec.Code != http.StatusOK || body != c.want {
			t.Errorf("%s = %d %.80q (%d bytes), want %d", name, rec.Code, body, len(body), len(c.want))
		}
	}

	failed := call(t, compressed(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, long, http.StatusBadGateway)
	})), http.MethodGet, "/", "", takesGzip)
	if failed.Code != http.StatusBadGateway || gunzip(t, failed.Body.Bytes()) != long+"\n" {
		t.Errorf("a long error = %d", failed.Code)
	}
	if none := call(t, compressed(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})), http.MethodGet, "/", "", takesGzip); none.Code != http.StatusNoContent || none.Body.Len() != 0 || none.Header().Get("Content-Encoding") != "" {
		t.Errorf("no content = %d, %d bytes, %v", none.Code, none.Body.Len(), none.Header())
	}
}

func writeParts(w io.Writer, n int) {
	for range n {
		_, _ = io.WriteString(w, "part ")
	}
}

// A handler that panics midway leaves a response the client can tell is cut short.
func TestAPanicDoesNotEndTheGzipStream(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(compressed(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, strings.Repeat("half a page ", 1000))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Error("the cut-off page read as whole")
	}
}
