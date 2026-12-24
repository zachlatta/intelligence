package web

import (
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/pdwtokens"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

const (
	hostPDWMaxBody = 4 << 20
	hostPDWTimeout = 5 * time.Minute // a slow read is PDW's to cut short, well before this
)

// hostPDWClient never follows a redirect: PDW's tools API has none, and one would take the token along.
var hostPDWClient = &http.Client{Timeout: hostPDWTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// hostPDW: GET /api/host-pdw/api/tools and POST /api/host-pdw/api/tools/{tool}, with the key a host
// got in its lease sync, as the pdw CLI sends it (Bearer <client>:<key>). It passes PDW's read tools
// on with the PDW token the server holds for that host, and refuses every other tool: PDW cannot
// make that token read-only itself, so the host never sees it.
func (a *app) hostPDW(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if a.pdwTokens == nil {
		hostPDWError(w, http.StatusServiceUnavailable, "not_configured", "PDW access for hosts is off on this server")
		return
	}
	bearer, _ := bearerOf(r)
	key := bearer[strings.LastIndexByte(bearer, ':')+1:]
	access, err := a.pdwTokens.Access(r.Context(), key)
	if errors.Is(err, pdwtokens.ErrNoAccess) {
		hostPDWError(w, http.StatusUnauthorized, "unauthorized", "this computer's PDW access has ended, or never was")
		return
	}
	if err != nil {
		log.Printf("host pdw: %v", err)
		hostPDWError(w, http.StatusInternalServerError, "internal", "could not read this computer's PDW access")
		return
	}
	path := "/api/tools"
	if tool := r.PathValue("tool"); tool != "" {
		path += "/" + tool
	}
	if err := secretbroker.PDWAllows("read", r.Method, path); err != nil {
		hostPDWError(w, http.StatusForbidden, "read_only", "this computer has read-only PDW access, which does not reach "+path)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, a.pdwTokens.Client.BaseURL+path, http.MaxBytesReader(w, r.Body, hostPDWMaxBody))
	if err != nil {
		hostPDWError(w, http.StatusBadRequest, "bad_request", "unreadable request")
		return
	}
	for _, name := range []string{"Content-Type", "Accept", "X-Trace-ID"} {
		if v := r.Header.Get(name); v != "" {
			req.Header.Set(name, v)
		}
	}
	req.Header.Set("Authorization", access.Authorization())
	res, err := hostPDWClient.Do(req)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			hostPDWError(w, http.StatusRequestEntityTooLarge, "too_large", "the request is larger than 4 MiB")
			return
		}
		log.Printf("host pdw: %s: %v", access.Host, err)
		hostPDWError(w, http.StatusBadGateway, "unreachable", "PDW did not answer")
		return
	}
	defer func() { _ = res.Body.Close() }()
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		log.Printf("host pdw: %s: PDW refused token %s", access.Host, access.TokenID)
		if err := a.pdwTokens.Refused(r.Context(), access); err != nil {
			log.Printf("host pdw: %s: %v", access.Host, err)
		}
		hostPDWError(w, http.StatusServiceUnavailable, "token_refused", "PDW refused this computer's token; it gets a new one within a minute or so: try again then")
		return
	case res.StatusCode >= 300 && res.StatusCode < 400:
		hostPDWError(w, http.StatusBadGateway, "unreachable", "PDW answered with a redirect")
		return
	}
	if ct := res.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

// hostPDWError answers as PDW's tools API does, so the pdw CLI shows the message.
func hostPDWError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeJSON(w, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}
