package gateway

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"
	"mime"
	"strings"
	"sync"
)

// Usage is what one provider response used, in counts. ReasoningTokens is the part of
// OutputTokens the provider reports as reasoning, not extra.
type Usage struct {
	Model            string `json:"model,omitempty"`
	InputTokens      int64  `json:"input_tokens,omitempty"`
	CacheWriteTokens int64  `json:"cache_write_tokens,omitempty"`
	// CacheWrite5mTokens and CacheWrite1hTokens are the parts of CacheWriteTokens kept for 5
	// minutes and for an hour, where the provider says (Anthropic), not extra.
	CacheWrite5mTokens int64 `json:"cache_write_5m_tokens,omitempty"`
	CacheWrite1hTokens int64 `json:"cache_write_1h_tokens,omitempty"`
	CacheReadTokens    int64 `json:"cache_read_tokens,omitempty"`
	OutputTokens       int64 `json:"output_tokens,omitempty"`
	ReasoningTokens    int64 `json:"reasoning_tokens,omitempty"`
	// StreamError is the type (or code) of an error event the provider sent inside a stream that
	// had begun, such as overloaded_error: the routing treats a rate-limit one as a 429 that came
	// after bytes reached the client. Not stored.
	StreamError string `json:"-"`
}

// usageParser reads one provider's response: each SSE event of a stream, or a whole JSON body.
type usageParser interface {
	event(name string, data []byte)
	json(body []byte)
	usage() Usage
}

const (
	tapPending  = 4 << 20 // response bytes a tap holds unparsed before it gives up on parsing
	maxSSELine  = 4 << 20 // one SSE line; longer ends the parse
	maxJSONBody = 8 << 20 // a non-streamed JSON body the parser reads
)

// tap parses a copy of a response as it streams to the client, in its own goroutine. It never
// blocks or alters the stream: if the parser falls behind by more than tapPending bytes, fails,
// or meets an encoding it cannot read, it drops the parse, never a byte of the response.
type tap struct {
	mu      sync.Mutex
	more    *sync.Cond
	pending []byte
	closed  bool // no more bytes come: the response ended, or the parse stopped
	dropped bool // bytes were dropped, so the parse is incomplete
	done    chan struct{}
	ok      bool // the parse read the whole response
	u       Usage
}

// completer is a parser that knows when a stream's final event has come.
type completer interface {
	complete() bool
}

// watched calls onComplete, once, after the event that completes the stream.
type watched struct {
	usageParser
	onComplete func()
	called     bool
}

func (w *watched) event(name string, data []byte) {
	w.usageParser.event(name, data)
	if c, ok := w.usageParser.(completer); ok && !w.called && c.complete() {
		w.called = true
		w.onComplete()
	}
}

// newTap starts parsing a response of contentType, encoded with contentEncoding. onComplete, if
// not nil, is called (from the parser's goroutine) once a parser that is a completer has read the
// stream's final event.
func newTap(p usageParser, contentType, contentEncoding string, onComplete func()) *tap {
	t := &tap{done: make(chan struct{})}
	t.more = sync.NewCond(&t.mu)
	if onComplete != nil {
		p = &watched{usageParser: p, onComplete: onComplete}
	}
	go t.run(p, contentType, contentEncoding)
	return t
}

// Write takes a copy of b for the parser, or drops it if the parser is too far behind.
func (t *tap) Write(b []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || len(b) == 0 {
		return
	}
	if len(t.pending)+len(b) > tapPending {
		t.dropped, t.closed, t.pending = true, true, nil
	} else {
		t.pending = append(t.pending, b...)
	}
	t.more.Signal()
}

// Read is the parser's side: the bytes written so far, waiting for more until the end.
func (t *tap) Read(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.pending) == 0 && !t.closed {
		t.more.Wait()
	}
	if len(t.pending) == 0 {
		return 0, io.EOF
	}
	n := copy(p, t.pending)
	t.pending = t.pending[n:]
	return n, nil
}

// Close ends the response and returns what the parser read, and whether it read all of it.
func (t *tap) Close() (Usage, bool) {
	t.mu.Lock()
	t.closed = true
	t.more.Signal()
	t.mu.Unlock()
	<-t.done
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.u, t.ok && !t.dropped
}

func (t *tap) run(p usageParser, contentType, contentEncoding string) {
	defer close(t.done)
	err := parseResponse(p, contentType, contentEncoding, t)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ok, t.u = err == nil, p.usage()
	// Stop taking bytes: nothing reads them now.
	t.closed, t.pending = true, nil
}

// parseResponse decodes body (gzip, deflate or none) and feeds it to p as SSE or JSON.
func parseResponse(p usageParser, contentType, contentEncoding string, body io.Reader) error {
	var r io.Reader
	switch strings.ToLower(strings.TrimSpace(contentEncoding)) {
	case "", "identity":
		r = body
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(body)
		if err != nil {
			return err
		}
		r = zr
	case "deflate":
		zr, err := zlib.NewReader(body)
		if err != nil {
			return err
		}
		r = zr
	default:
		// br and zstd have no standard-library reader: the response streams, uncounted.
		return errUnreadable
	}
	media, _, _ := mime.ParseMediaType(contentType)
	switch media {
	case "text/event-stream":
		return parseSSE(p, r)
	case "application/json":
		b, err := io.ReadAll(io.LimitReader(r, maxJSONBody+1))
		if err != nil {
			return err
		}
		if len(b) > maxJSONBody {
			return errUnreadable
		}
		p.json(b)
		return nil
	default:
		return errUnreadable
	}
}

// errUnreadable: a response the parser does not read (its encoding, type or size).
var errUnreadable = errors.New("response not parsed for usage")

// parseSSE splits a text/event-stream into events and hands each to p.
func parseSSE(p usageParser, r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxSSELine)
	var name string
	var data bytes.Buffer
	dispatch := func() {
		if data.Len() > 0 {
			p.event(name, bytes.TrimSuffix(data.Bytes(), []byte("\n")))
		}
		name = ""
		data.Reset()
	}
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			dispatch()
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			name = string(value)
		case "data":
			data.Write(value)
			data.WriteByte('\n')
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	dispatch()
	return nil
}
