package web

import (
	"crypto/rand"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"
)

// What a page's browser waited for, beyond the handler (page_loads): each page response has an id,
// and what the server saw meanwhile is kept under it until the browser reports the load.

// pageProbePath answers the probes a page sends while the next one loads (ts/lib/pageprobes.ts).
const pageProbePath = "GET /api/page-probe"

// pageWaitKept is how long a response, and what streams wrote, is kept for a report.
const pageWaitKept = 10 * time.Minute

// streamSlot is how finely streams' bytes are told apart in time.
const streamSlot = 100 * time.Millisecond

// hostPingEvery is the least time between two pings of one host for page loads, however many
// pages load.
const hostPingEvery = 2 * time.Second

type pageWaits struct {
	now func() time.Time

	mu        sync.Mutex
	responses map[string]*pageResponse
	browsers  map[string][]streamedBytes // by session, oldest first
	hosts     map[string]*hostStream
	swept     time.Time
}

type pageResponse struct {
	session string
	at      time.Time
	pings   map[string]*float64 // by host, ms; nil until it answers
}

type streamedBytes struct {
	slot  time.Time
	bytes int64
}

type hostStream struct {
	account int64
	ping    func() error
	pinging bool
	pinged  time.Time
}

func newPageWaits(now func() time.Time) *pageWaits {
	return &pageWaits{now: now, responses: map[string]*pageResponse{}, browsers: map[string][]streamedBytes{}, hosts: map[string]*hostStream{}}
}

// begin is a new id for the response to a page the session's browser asks for now.
func (p *pageWaits) begin(session string) string {
	id, now := rand.Text(), p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if now.Sub(p.swept) > time.Minute {
		p.swept = now
		old := now.Add(-pageWaitKept)
		maps.DeleteFunc(p.responses, func(_ string, r *pageResponse) bool { return r.at.Before(old) })
		maps.DeleteFunc(p.browsers, func(_ string, b []streamedBytes) bool { return b[len(b)-1].slot.Before(old) })
	}
	p.responses[id] = &pageResponse{session: session, at: now}
	return id
}

// wrote notes n bytes written to one of the session's live streams.
func (p *pageWaits) wrote(session string, n int) {
	slot := p.now().Truncate(streamSlot)
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.browsers[session]
	if len(b) > 0 && b[len(b)-1].slot.Equal(slot) {
		b[len(b)-1].bytes += int64(n)
		return
	}
	if len(b) > 0 && b[0].slot.Before(slot.Add(-pageWaitKept-time.Minute)) {
		keep := slot.Add(-pageWaitKept)
		b = slices.Clone(slices.DeleteFunc(b, func(s streamedBytes) bool { return s.slot.Before(keep) }))
	}
	p.browsers[session] = append(b, streamedBytes{slot, int64(n)})
}

// pageWait is what the server saw while a browser waited for a page.
type pageWait struct {
	streamBytes *int64
	pings       map[string]*float64
}

// take is what is known of response id, once and only for the browser it was sent to.
// firstByteAgoMS is how long before now its first byte reached the browser; without it, the bytes
// written meanwhile are not known.
func (p *pageWaits) take(id, session string, firstByteAgoMS *float64) (pageWait, bool) {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.responses[id]
	if r == nil || r.session != session || now.Sub(r.at) > pageWaitKept {
		return pageWait{}, false
	}
	delete(p.responses, id)
	w := pageWait{pings: maps.Clone(r.pings)}
	if firstByteAgoMS != nil {
		from, to := r.at.Truncate(streamSlot), now.Add(-time.Duration(*firstByteAgoMS*float64(time.Millisecond)))
		var sum int64
		for _, s := range p.browsers[session] {
			if !s.slot.Before(from) && !s.slot.After(to) {
				sum += s.bytes
			}
		}
		w.streamBytes = &sum
	}
	return w, true
}

// join adds a host's stream to those pinged for its account's page loads, until leave.
func (p *pageWaits) join(host string, account int64, ping func() error) (leave func()) {
	h := &hostStream{account: account, ping: ping}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hosts[host] = h
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.hosts[host] == h { // else a newer stream took over
			delete(p.hosts, host)
		}
	}
}

// pingHosts pings the account's connected hosts once, in the background, and keeps the round trips
// for response id. They take the same proxy as the page but go to other computers, so they tell a
// slow proxy or server network from one slow browser.
func (p *pageWaits) pingHosts(id string, account int64) {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.responses[id]
	if r == nil {
		return
	}
	for name, h := range p.hosts {
		if h.account != account || h.pinging || (!h.pinged.IsZero() && now.Sub(h.pinged) < hostPingEvery) {
			continue
		}
		h.pinging, h.pinged = true, now
		if r.pings == nil {
			r.pings = map[string]*float64{}
		}
		r.pings[name] = nil
		go func() {
			sent := time.Now()
			err := h.ping()
			took := float64(time.Since(sent)) / float64(time.Millisecond)
			p.mu.Lock()
			defer p.mu.Unlock()
			h.pinging = false
			if err == nil {
				r.pings[name] = &took
			}
		}()
	}
}

// navigated reports whether a browser is opening r as a page, rather than a page reading it again.
func navigated(r *http.Request) bool { return r.Header.Get("Sec-Fetch-Mode") == "navigate" }
