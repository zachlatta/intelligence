package webtest

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type SSEFrame struct {
	Event string
	ID    string
	Data  string
}

func OpenSSEStream(t *testing.T, srv *httptest.Server, cookie *http.Cookie, path, lastID string) (*http.Response, *bufio.Reader) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, bufio.NewReader(resp.Body)
}

func ReadSSEEvent(t *testing.T, r *bufio.Reader, timeout time.Duration) SSEFrame {
	t.Helper()
	type res struct {
		f   SSEFrame
		err error
	}
	ch := make(chan res, 1)
	go func() {
		var f SSEFrame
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
		return SSEFrame{}
	}
}

func DecodeSSEFrame[T any](t *testing.T, f SSEFrame) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(f.Data), &v); err != nil {
		t.Fatalf("decode %s %q: %v", f.Event, f.Data, err)
	}
	return v
}

type SSELog struct {
	Frames []SSEFrame
	LastID string
}

func (l *SSELog) Read(t *testing.T, r *bufio.Reader, until func(SSEFrame) bool) SSEFrame {
	t.Helper()
	for {
		f := ReadSSEEvent(t, r, 10*time.Second)
		l.Frames = append(l.Frames, f)
		if f.ID != "" {
			l.LastID = f.ID
		}
		if until(f) {
			return f
		}
	}
}

func (l *SSELog) Of(event string) []SSEFrame {
	var out []SSEFrame
	for _, f := range l.Frames {
		if f.Event == event {
			out = append(out, f)
		}
	}
	return out
}
