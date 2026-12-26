package secretbroker

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePDW is PDW's delegated-issuer API (personal-data-warehouse S3, app/internal/accesstokens
// issuer.go and http.go), enough of it for the pdw engine: POST /api/tokens/children mints an
// agent child, DELETE /api/tokens/children/<id> revokes one of the issuer's own. It checks what
// PDW checks: the "<client>:<token>" bearer, the exact body (unknown fields are 400), the name
// prefix (a run's or a bot turn's), scope, TTL and idle caps, that shape's three labels, and a
// parent_principal that names its workflow_id or bot_id label (400) and the issuer may assert (403). It holds made-up tokens only.
type fakePDW struct {
	mu        sync.Mutex
	issuer    string   // the issuer token
	allowed   []string // principals the issuer may assert
	now       func() time.Time
	children  map[string]*fakeChild
	mints     []fakeMint // every accepted mint body, in order
	failNext  int        // the next N revokes answer 503
	refuseAll bool       // every mint answers 503
	// beforeBots: a PDW from before bot children, which refuses their name, labels and principal
	// (400). Without it, a child is a run's or a bot turn's, never a mix of the two (400).
	beforeBots bool
	// refuseNames, when set, is the status of every mint that asserts a principal.
	refuseNames int
	srv         *httptest.Server
}

type fakeMint struct {
	Name            string            `json:"name"`
	Scope           string            `json:"scope"`
	TTL             string            `json:"ttl"`
	IdleTimeout     string            `json:"idle_timeout"`
	ParentPrincipal string            `json:"parent_principal"`
	Labels          map[string]string `json:"labels"`
}

type fakeChild struct {
	id, token, name, principal string
	expires, lastUsed          time.Time
	idle                       time.Duration
	revoked                    bool
}

const fakeIssuerToken = "pdw_issuer01_madeupissuersecretfortests"

func newFakePDW(t *testing.T, now func() time.Time) *fakePDW {
	t.Helper()
	p := &fakePDW{issuer: fakeIssuerToken, now: now, children: map[string]*fakeChild{}}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *fakePDW) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	authz, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	client, tok, hasClient := strings.Cut(authz, ":")
	if !ok || !hasClient || client == "" {
		http.Error(w, `bearer credential must be formatted as "<client_name>:<token>"`, http.StatusUnauthorized)
		return
	}
	if tok != p.issuer {
		http.Error(w, "invalid bearer token", http.StatusUnauthorized)
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/tokens/children"), "/")
	switch {
	case !strings.HasPrefix(r.URL.Path, "/api/tokens/children"):
		http.Error(w, "this endpoint takes an issuer token", http.StatusForbidden)
	case id == "" && r.Method == http.MethodPost:
		p.mint(w, r)
	case id != "" && r.Method == http.MethodDelete:
		if p.failNext > 0 {
			p.failNext--
			http.Error(w, "could not revoke the token", http.StatusServiceUnavailable)
			return
		}
		c, ok := p.children[id]
		if !ok {
			http.Error(w, "this issuer has no child "+id, http.StatusNotFound)
			return
		}
		c.revoked = true
		writeJSON(w, http.StatusOK, map[string]any{"revoked": id})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (p *fakePDW) mint(w http.ResponseWriter, r *http.Request) {
	if p.refuseAll {
		http.Error(w, "could not issue the token", http.StatusServiceUnavailable)
		return
	}
	var body fakeMint
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	ttl, err1 := time.ParseDuration(body.TTL)
	idle, err2 := time.ParseDuration(body.IdleTimeout)
	keys := make([]string, 0, len(body.Labels))
	for k, v := range body.Labels {
		if v == "" {
			http.Error(w, "label "+k+" is required", http.StatusBadRequest)
			return
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	kind, labels, named := "workflow:", []string{"host", "run_id", "workflow_id"}, "workflow_id"
	if !p.beforeBots && strings.HasPrefix(body.Name, "intelligence-bot-") {
		kind, labels, named = "bot:", []string{"bot_id", "host", "turn_id"}, "bot_id"
	}
	switch {
	case body.ParentPrincipal != "" && p.refuseNames != 0:
		http.Error(w, "no principal from this issuer", p.refuseNames)
		return
	case kind == "workflow:" && !strings.HasPrefix(body.Name, "intelligence-run-") || len(body.Name) > 64 || strings.Contains(body.Name, ":"):
		http.Error(w, "name must start with intelligence-run-", http.StatusBadRequest)
		return
	case body.Scope != "" && body.Scope != "agent":
		http.Error(w, "a child's scope must be agent", http.StatusBadRequest)
		return
	case err1 != nil || ttl <= 0 || ttl > 24*time.Hour:
		http.Error(w, "ttl must be at most 24h0m0s", http.StatusBadRequest)
		return
	case err2 != nil || idle < 5*time.Minute || idle > time.Hour:
		http.Error(w, "idle_timeout must be between 5m0s and 1h0m0s", http.StatusBadRequest)
		return
	case !slices.Equal(keys, labels):
		http.Error(w, "a child carries exactly "+strings.Join(labels, ", "), http.StatusBadRequest)
		return
	case body.ParentPrincipal != "" && body.ParentPrincipal != kind+body.Labels[named]:
		http.Error(w, "parent_principal does not name this child's "+named+" label", http.StatusBadRequest)
		return
	case body.ParentPrincipal != "" && !slices.Contains(p.allowed, body.ParentPrincipal):
		http.Error(w, "this issuer may not assert that principal: "+body.ParentPrincipal, http.StatusForbidden)
		return
	}
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b[:6])
	now := p.now()
	c := &fakeChild{id: id, token: "pdw_" + id + "_" + hex.EncodeToString(b[6:]), name: body.Name, principal: body.ParentPrincipal,
		expires: now.Add(ttl), lastUsed: now, idle: idle}
	p.children[id] = c
	p.mints = append(p.mints, body)
	writeJSON(w, http.StatusCreated, map[string]any{"token": c.token, "info": map[string]any{
		"id": id, "kind": "access", "scope": "agent", "status": "active", "client_name": body.Name,
		"created_at": now, "last_used_at": now, "expires_at": c.expires, "idle_timeout": body.IdleTimeout,
		"parent_token_id": "issuer01", "principal": body.ParentPrincipal, "labels": body.Labels,
	}})
}

// use is a PDW request with a child's bearer, as the gateway would send it: whether PDW accepts it
// (live, not past its TTL or idle). It refreshes the idle clock.
func (p *fakePDW) use(authorization string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, tok, ok := strings.Cut(strings.TrimPrefix(authorization, "Bearer "), ":")
	if !ok {
		return false
	}
	now := p.now()
	for _, c := range p.children {
		if c.token == tok {
			if c.revoked || !now.Before(c.expires) || !now.Before(c.lastUsed.Add(c.idle)) {
				return false
			}
			c.lastUsed = now
			return true
		}
	}
	return false
}

func (p *fakePDW) mintCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.mints)
}

func (p *fakePDW) lastMint() fakeMint {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mints[len(p.mints)-1]
}

func (p *fakePDW) revoked(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.children[id]
	return ok && c.revoked
}

func (p *fakePDW) set(fn func(p *fakePDW)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(p)
}
