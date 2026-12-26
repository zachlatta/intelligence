package web

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zachlatta/intelligence/internal/timing"
)

// Every request is timed (http_requests) and every signed-in page reports its own load timing
// (pageload.js, POST /api/page-loads, page_loads): internal/timing.

//go:embed dist/pageload.js
var pageLoadJS []byte

var pageLoadScript = asset("pageload.js", "text/javascript; charset=utf-8", pageLoadJS)

// noRoute is the route of a request no pattern matched.
const noRoute = "(no route)"

// requestAccount carries the account a request is signed in as from wherever it is
// authenticated (viewerOf, hostCaller, workflowAPI, mcp) out to timed, with the browser session it
// is from and the id of the page it answers with, if any.
type requestAccount struct {
	id       atomic.Int64
	session  atomic.Pointer[string]
	response atomic.Pointer[string]
}

type requestAccountKey struct{}

// signedInAs notes that r is from account id, for its timing row.
func signedInAs(r *http.Request, id int64) {
	if a, ok := r.Context().Value(requestAccountKey{}).(*requestAccount); ok {
		a.id.Store(id)
	}
}

// fromBrowser notes the browser session r is from, for what its live streams are sent.
func fromBrowser(r *http.Request, session string) {
	if a, ok := r.Context().Value(requestAccountKey{}).(*requestAccount); ok {
		a.session.Store(&session)
	}
}

// answersWithPage gives the page v asks for an id (Server-Timing), which its browser reports with its
// load, and notes it for r's timing row.
func (a *app) answersWithPage(w http.ResponseWriter, r *http.Request, v viewer) string {
	id := a.waits.begin(v.sessionID)
	w.Header().Set("Server-Timing", `response;desc="`+id+`"`)
	if acct, ok := r.Context().Value(requestAccountKey{}).(*requestAccount); ok {
		acct.response.Store(&id)
	}
	return id
}

// timed serves next (the mux, compressed), recording each request's route pattern, method, status
// and duration to rec. Nothing else about the request (path, query, headers, body) is recorded.
// Probes are not: five a second would swamp the rest. What live streams write goes to waits.
func timed(rec *timing.Recorder, waits *pageWaits, now func() time.Time, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := now()
		acct := &requestAccount{}
		r = r.WithContext(context.WithValue(r.Context(), requestAccountKey{}, acct))
		sw := &statusWriter{ResponseWriter: w, streamed: func(n int) {
			if s := acct.session.Load(); s != nil {
				waits.wrote(*s, n)
			}
		}}
		defer func() {
			status := sw.status
			if status == 0 {
				status = http.StatusOK
			}
			if p := recover(); p != nil {
				status = http.StatusInternalServerError
				defer panic(p)
			}
			// the mux sets r.Pattern on the request it was given, which is r
			if r.Pattern == pageProbePath {
				return
			}
			var response string
			if id := acct.response.Load(); id != nil {
				response = *id
			}
			rec.Request(timing.Request{At: start, AccountID: acct.id.Load(), Method: r.Method,
				Route: routeOf(r.Pattern), Status: status, Duration: now().Sub(start), ResponseID: response})
		}()
		next.ServeHTTP(sw, r)
	})
}

// routeOf is pattern without its method: "GET /workflows/{id}" is "/workflows/{id}".
func routeOf(pattern string) string {
	if pattern == "" {
		return noRoute
	}
	if _, path, ok := strings.Cut(pattern, " "); ok {
		return path
	}
	return pattern
}

// statusWriter notes the status a handler answers with. It passes Flush on (the SSE streams
// need it) and unwraps for http.ResponseController. streamed hears of each write to an event stream.
type statusWriter struct {
	http.ResponseWriter
	status   int
	stream   bool
	streamed func(n int)
}

func (w *statusWriter) started(code int) {
	if w.status == 0 {
		w.status = code
		w.stream = strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream")
	}
}

func (w *statusWriter) WriteHeader(code int) {
	w.started(code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.started(http.StatusOK)
	n, err := w.ResponseWriter.Write(b)
	if w.stream && n > 0 {
		w.streamed(n)
	}
	return n, err
}

func (w *statusWriter) Flush() {
	w.started(http.StatusOK)
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// maxPageLoadMS bounds each reported timing: ten minutes. Longer is clamped to it.
const maxPageLoadMS = 600000

// navigationTypes are the values PerformanceNavigationTiming.type can take; any other is refused.
var navigationTypes = map[string]bool{"navigate": true, "reload": true, "back_forward": true, "prerender": true}

type pageLoadReport struct {
	Path               string   `json:"path"`
	NavigationType     string   `json:"navigationType"`
	TTFBMS             float64  `json:"ttfbMs"`
	DOMContentLoadedMS float64  `json:"domContentLoadedMs"`
	LoadMS             float64  `json:"loadMs"`
	DurationMS         float64  `json:"durationMs"`
	WorkerStartMS      *float64 `json:"workerStartMs,omitempty"`
	ConnectMS          *float64 `json:"connectMs,omitempty"`
	ServerWaitMS       *float64 `json:"serverWaitMs,omitempty"`
	// The rest say what the wait was for; a browser leaves out what it does not know.
	ResponseID     string        `json:"responseId,omitempty"`
	Protocol       string        `json:"protocol,omitempty"`
	FirstByteAgoMS *float64      `json:"firstByteAgoMs,omitempty"`
	Probes         []pageProbeIn `json:"probes,omitempty"`
}

// pageProbeIn is a timing.Probe as a browser reports it.
type pageProbeIn struct {
	SentMS     float64  `json:"sentMs"`
	ServerAtMS *float64 `json:"serverAtMs"`
	BackMS     *float64 `json:"backMs"`
}

// maxPageProbes bounds a report's probes: one every 200 ms for 10 s, and some to spare.
const maxPageProbes = 60

// protocolRE is what a browser may call a connection's protocol (an ALPN id).
var protocolRE = regexp.MustCompile(`^[A-Za-z0-9./_-]{0,32}$`)

// probesOf checks and bounds the probes of a report. A probe goes out up to a moment before the
// page starts, on the click that opens it, so SentMS may be a little under 0.
func probesOf(in []pageProbeIn) ([]timing.Probe, error) {
	if len(in) > maxPageProbes {
		return nil, fmt.Errorf("at most %d probes", maxPageProbes)
	}
	out := make([]timing.Probe, 0, len(in))
	for _, p := range in {
		if math.Abs(p.SentMS) > maxPageLoadMS || (p.BackMS != nil && (*p.BackMS < p.SentMS || *p.BackMS > maxPageLoadMS)) ||
			(p.ServerAtMS != nil && (*p.ServerAtMS < 0 || *p.ServerAtMS > 1e14)) {
			return nil, errors.New("a probe's times must be milliseconds, its answer after it was sent")
		}
		out = append(out, timing.Probe(p))
	}
	return out, nil
}

// pageProbe answers a page's probe with the time the server got it, in Unix milliseconds. It uses no
// database and no sign-in, so that only the way here and back takes time.
func pageProbe(w http.ResponseWriter, _ *http.Request) {
	at := strconv.FormatInt(time.Now().UnixMilli(), 10)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(at))
}

// Both Android variants append this marker in WebViewConfigurator. Classify
// the report here so even a cached page can use the same JSON as before.
func timingClient(r *http.Request) string {
	if strings.Contains(strings.ToLower(r.UserAgent()), "intelligenceandroid/") {
		return "app"
	}
	return "browser"
}

// recordPageLoad stores a page's own navigation timing (POST /api/page-loads), under the route
// pattern that serves its path; the path itself is not stored.
func (a *app) recordPageLoad(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var p pageLoadReport
		if !decode(w, r, &p) {
			return
		}
		if !strings.HasPrefix(p.Path, "/") || strings.HasPrefix(p.Path, "//") {
			http.Error(w, "path must be the page's path", http.StatusBadRequest)
			return
		}
		if !navigationTypes[p.NavigationType] {
			http.Error(w, "navigationType must be navigate, reload, back_forward or prerender", http.StatusBadRequest)
			return
		}
		ms := []*float64{&p.TTFBMS, &p.DOMContentLoadedMS, &p.LoadMS, &p.DurationMS}
		for _, opt := range []*float64{p.WorkerStartMS, p.ConnectMS, p.ServerWaitMS, p.FirstByteAgoMS} {
			if opt != nil {
				ms = append(ms, opt)
			}
		}
		for _, m := range ms {
			if math.IsNaN(*m) || *m < 0 {
				http.Error(w, "timings must be milliseconds, 0 or more", http.StatusBadRequest)
				return
			}
			*m = min(*m, maxPageLoadMS)
		}
		if !protocolRE.MatchString(p.Protocol) {
			http.Error(w, "protocol must be a connection's protocol, such as h2", http.StatusBadRequest)
			return
		}
		probes, err := probesOf(p.Probes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		u, err := url.Parse(p.Path)
		if err != nil {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		_, pattern := a.routes.Handler(&http.Request{Method: http.MethodGet, URL: &url.URL{Path: u.Path}, Host: r.Host})
		// An id that is not this browser's, as in a page its service worker had kept, matches nothing.
		wait, matched := a.waits.take(p.ResponseID, v.sessionID, p.FirstByteAgoMS)
		if !matched {
			p.ResponseID = ""
		}
		err = timing.RecordPageLoad(r.Context(), a.cfg.DB, timing.PageLoad{At: a.cfg.Now(), AccountID: v.acct.ID,
			Client: timingClient(r), Route: routeOf(pattern), NavigationType: p.NavigationType,
			TTFBMS: p.TTFBMS, DOMContentLoadedMS: p.DOMContentLoadedMS, LoadMS: p.LoadMS, DurationMS: p.DurationMS,
			WorkerStartMS: p.WorkerStartMS, ConnectMS: p.ConnectMS, ServerWaitMS: p.ServerWaitMS,
			ResponseID: p.ResponseID, Protocol: p.Protocol, Device: v.device,
			StreamBytes: wait.streamBytes, Probes: probes, HostPings: wait.pings})
		if err != nil {
			log.Print(err)
			http.Error(w, "could not record the page load", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// pageErrorReport is a page that failed to draw: what the error says without what it quotes (the
// browser cuts that: ts/bots_next/guard.tsx), the components it failed in, and the page's version.
type pageErrorReport struct {
	Message   string `json:"message"`
	Component string `json:"component"`
	Version   string `json:"version"`
}

// recordPageError writes a page's failure to the server's log (POST /api/page-errors).
func (a *app) recordPageError(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var p pageErrorReport
		if !decode(w, r, &p) {
			return
		}
		if p.Message == "" || max(len(p.Message), len(p.Component), len(p.Version)) > 1000 {
			http.Error(w, "message is required, and each field is at most 1000 bytes", http.StatusBadRequest)
			return
		}
		log.Print(pageErrorLine(p, v.acct.ID, a.cfg.Version))
		w.WriteHeader(http.StatusNoContent)
	}
}

// The fields are quoted, so that nothing a browser sends can add or forge a line of the log.
func pageErrorLine(p pageErrorReport, account int64, server string) string {
	return fmt.Sprintf("page error: account=%d message=%q component=%q page_version=%q server_version=%q", account, p.Message, p.Component, p.Version, server)
}
