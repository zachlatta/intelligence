package web

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strings"
	"sync"
)

// compressMin is the smallest body worth compressing. It is under the 2 KiB net/http itself holds
// back before it writes, so holding this much delays nothing.
const compressMin = 1024

// streamCompressMin is the smallest opening of a stream worth compressing: a gzipped stream keeps
// its gzip writer for as long as it is open. A shorter opening is sent plain at its first flush, and
// the stream stays plain.
const streamCompressMin = 16 << 10

var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

// compressed serves next, gzipping text responses (pages, styles, scripts, JSON) for a client that
// takes gzip. Event streams opt in individually, before their first write. WebSockets, downloads
// (host binaries, images), ranges and bodies already encoded go through untouched.
func compressed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := &compressWriter{ResponseWriter: w, accepts: r.Method != http.MethodHead &&
			r.Header.Get("Range") == "" && acceptsGzip(strings.Join(r.Header.Values("Accept-Encoding"), ","))}
		next.ServeHTTP(cw, r)
		// not deferred: a handler that panics leaves its response cut short, and closing the gzip
		// stream would make that look whole
		cw.finish()
	})
}

// compressWriter holds back a response's status and first bytes until it knows whether to gzip it.
type compressWriter struct {
	http.ResponseWriter
	accepts bool
	stream  bool         // the handler batches its initial events and flushes each update
	status  int          // the status being held back, 0 before the handler sets one
	held    bytes.Buffer // the body so far, while undecided
	decided bool         // the header is sent
	gz      *gzip.Writer // the body goes through it, once decided so
}

func (w *compressWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *compressWriter) WriteHeader(code int) {
	if w.decided || (code < 200 && code != http.StatusSwitchingProtocols) {
		w.ResponseWriter.WriteHeader(code) // informational, or superfluous: net/http says so
		return
	}
	if w.status != 0 {
		return
	}
	w.status = code
	if !w.compressible() {
		_ = w.send(false)
	}
}

func (w *compressWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if !w.decided {
		minimum := compressMin
		if w.stream {
			minimum = streamCompressMin
		}
		if w.held.Len()+len(b) < minimum {
			return w.held.Write(b)
		}
		if _, ok := w.Header()["Content-Type"]; !ok { // net/http does not sniff an encoded body
			start := append(bytes.Clone(w.held.Bytes()), b[:min(len(b), 512)]...)
			w.Header().Set("Content-Type", http.DetectContentType(start))
		}
		if err := w.send(w.compressible()); err != nil {
			return 0, err
		}
	}
	if w.gz != nil {
		return w.gz.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

// Flush sends what the handler has written. A response flushed before it is decided is streaming,
// and stays uncompressed.
func (w *compressWriter) Flush() {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if !w.decided {
		_ = w.send(false)
	}
	if w.gz != nil {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// compressible reports whether the response, by its status and header, is one to gzip. A response
// with no type yet may be: Write finds its type out.
func (w *compressWriter) compressible() bool {
	h := w.Header()
	if !w.accepts || w.status < 200 || w.status == http.StatusNoContent || w.status == http.StatusPartialContent ||
		w.status == http.StatusNotModified || h.Get("Content-Encoding") != "" {
		return false
	}
	types, ok := h["Content-Type"]
	return !ok || (len(types) > 0 && w.compressibleType(types[0]))
}

func (w *compressWriter) compressibleType(contentType string) bool {
	mime, _, _ := strings.Cut(contentType, ";")
	mime = strings.ToLower(strings.TrimSpace(mime))
	switch mime {
	case "text/event-stream":
		return w.stream
	case "application/json", "application/javascript", "application/manifest+json", "image/svg+xml":
		return true
	}
	return strings.HasPrefix(mime, "text/")
}

// send sends the header, for a gzipped body or a plain one, and what was held back.
func (w *compressWriter) send(zip bool) error {
	w.decided = true
	h := w.Header()
	types := h["Content-Type"]
	varies := len(types) > 0 && w.compressibleType(types[0])
	// a 304 names what its 200 varies on, and has no type left to tell whether that is gzipped
	if (varies || w.status == http.StatusNotModified) && !variesOnEncoding(h) {
		h.Add("Vary", "Accept-Encoding")
	}
	if zip {
		h.Set("Content-Encoding", "gzip")
		h.Del("Content-Length")
		h.Del("Accept-Ranges")
		// these bytes are not the ones a strong ETag names; a weak one still revalidates
		if tag := h.Get("ETag"); strings.HasPrefix(tag, `"`) {
			h.Set("ETag", "W/"+tag)
		}
		gz, ok := gzipWriters.Get().(*gzip.Writer)
		if !ok {
			gz = gzip.NewWriter(nil)
		}
		gz.Reset(w.ResponseWriter)
		w.gz = gz
	}
	w.ResponseWriter.WriteHeader(w.status)
	if w.held.Len() == 0 {
		return nil
	}
	var err error
	if w.gz != nil {
		_, err = w.gz.Write(w.held.Bytes())
	} else {
		_, err = w.ResponseWriter.Write(w.held.Bytes())
	}
	w.held = bytes.Buffer{}
	return err
}

// finish sends the end of the response its handler has written.
func (w *compressWriter) finish() {
	if !w.decided && w.status != 0 {
		_ = w.send(false) // too small to compress
	}
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(nil)
		gzipWriters.Put(w.gz)
		w.gz = nil
	}
}

func variesOnEncoding(h http.Header) bool {
	for _, v := range h.Values("Vary") {
		for name := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(name), "Accept-Encoding") {
				return true
			}
		}
	}
	return false
}
