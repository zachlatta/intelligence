package secretbroker

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGitHub is the part of GitHub's REST API the github_app engine calls: an installation
// lookup and token mint, both with the App's JWT, and a token's revocation with the token itself.
type fakeGitHub struct {
	t     *testing.T
	srv   *httptest.Server
	key   *rsa.PrivateKey
	appID string
	now   func() time.Time

	mu        sync.Mutex
	installed map[string]int64            // owner → installation id
	tokens    map[string]*fakeGitHubToken // token → what it may do
	mints     []fakeGitHubMint
	deletes   int
	extra     map[string]string // permissions added to every token minted (a GitHub that gives more)
	failNext  int               // DELETE /installation/token fails this many times with 502
	lookups   int
	excluded  map[string]bool // owner/name (lower case) the owner's installation does not include
	suspended bool
	perms     map[string]string // the installation's permissions; nil: contents and metadata
	down      bool              // every request answers 502
}

type fakeGitHubToken struct {
	installation int64
	repos        []string
	permissions  map[string]string
	expiresAt    time.Time
	revoked      bool
}

type fakeGitHubMint struct {
	Installation int64
	Repositories []string
	Permissions  map[string]string
	Token        string
}

func newFakeGitHub(t *testing.T, now func() time.Time) *fakeGitHub {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	g := &fakeGitHub{t: t, key: key, appID: "123456", now: now,
		installed: map[string]int64{"acme": 42}, tokens: map[string]*fakeGitHubToken{}}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

// keyPEM is the App's private key as GitHub hands it out (PKCS#1).
func (g *fakeGitHub) keyPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(g.key)})
}

func (g *fakeGitHub) app(t *testing.T) *GitHubApp {
	t.Helper()
	a, err := NewGitHubApp(GitHubConfig{AppID: g.appID, APIURL: g.srv.URL, HTTP: g.srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (g *fakeGitHub) state() (mints []fakeGitHubMint, deletes, lookups int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]fakeGitHubMint(nil), g.mints...), g.deletes, g.lookups
}

func (g *fakeGitHub) revoked(token string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	tk := g.tokens[token]
	return tk != nil && tk.revoked
}

func writeGH(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// checkJWT verifies the App's JWT: RS256 with its key, issued by its id, and valid no longer than
// ten minutes, as GitHub requires.
func (g *fakeGitHub) checkJWT(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return false
	}
	var head struct{ Alg, Typ string }
	var claims struct {
		Iss      string `json:"iss"`
		Iat, Exp int64
	}
	for i, v := range []any{&head, &claims} {
		b, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil || json.Unmarshal(b, v) != nil {
			return false
		}
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&g.key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
		return false
	}
	now := g.now().Unix()
	return head.Alg == "RS256" && claims.Iss == g.appID && claims.Iat <= now && claims.Exp > now && claims.Exp-claims.Iat <= 600
}

// installation is an installation as GitHub describes it.
func (g *fakeGitHub) installation(id int64, owner string) map[string]any {
	perms := g.perms
	if perms == nil {
		perms = map[string]string{"contents": "write", "metadata": "read"}
	}
	out := map[string]any{"id": id, "account": map[string]string{"login": owner}, "permissions": perms, "suspended_at": nil,
		"html_url": "https://github.com/organizations/" + owner + "/settings/installations/" + strconv.FormatInt(id, 10)}
	if g.suspended {
		out["suspended_at"] = g.now().Format(time.RFC3339)
	}
	return out
}

func (g *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.Header.Get("Accept") != "application/vnd.github+json" {
		writeGH(w, http.StatusUnsupportedMediaType, map[string]string{"message": "Accept"})
		return
	}
	if g.down {
		writeGH(w, http.StatusBadGateway, map[string]string{"message": "Server Error"})
		return
	}
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/") && strings.HasSuffix(r.URL.Path, "/installation"):
		if !g.checkJWT(r) {
			writeGH(w, http.StatusUnauthorized, map[string]string{"message": "A JSON web token could not be decoded"})
			return
		}
		g.lookups++
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
		id, ok := g.installed[strings.ToLower(parts[0])]
		if !ok || len(parts) != 3 || g.excluded[strings.ToLower(parts[0]+"/"+parts[1])] {
			writeGH(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		writeGH(w, http.StatusOK, g.installation(id, parts[0]))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/users/") && strings.HasSuffix(r.URL.Path, "/installation"):
		owner := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/users/"), "/installation")
		id, ok := g.installed[strings.ToLower(owner)]
		if !ok || !g.checkJWT(r) {
			writeGH(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		writeGH(w, http.StatusOK, g.installation(id, owner))
	case r.Method == http.MethodGet && r.URL.Path == "/app":
		if !g.checkJWT(r) {
			writeGH(w, http.StatusUnauthorized, map[string]string{"message": "A JSON web token could not be decoded"})
			return
		}
		writeGH(w, http.StatusOK, map[string]any{"slug": "example-app", "html_url": "https://github.com/apps/example-app"})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/app/installations/") && strings.HasSuffix(r.URL.Path, "/access_tokens"):
		if !g.checkJWT(r) {
			writeGH(w, http.StatusUnauthorized, map[string]string{"message": "A JSON web token could not be decoded"})
			return
		}
		id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/app/installations/"), "/access_tokens"), 10, 64)
		if err != nil {
			writeGH(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		var in struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			writeGH(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
			return
		}
		perms := map[string]string{}
		for k, v := range in.Permissions {
			perms[k] = v
		}
		for k, v := range g.extra {
			perms[k] = v
		}
		b := make([]byte, 18)
		_, _ = rand.Read(b)
		token := "ghs_" + hex.EncodeToString(b)
		exp := g.now().Add(time.Hour).Truncate(time.Second)
		g.tokens[token] = &fakeGitHubToken{installation: id, repos: in.Repositories, permissions: perms, expiresAt: exp}
		g.mints = append(g.mints, fakeGitHubMint{Installation: id, Repositories: in.Repositories, Permissions: in.Permissions, Token: token})
		var repos []map[string]string
		for _, name := range in.Repositories {
			repos = append(repos, map[string]string{"name": name, "full_name": "acme/" + name})
		}
		writeGH(w, http.StatusCreated, map[string]any{"token": token, "expires_at": exp.Format(time.RFC3339),
			"permissions": perms, "repository_selection": "selected", "repositories": repos})
	case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
		if g.failNext > 0 {
			g.failNext--
			writeGH(w, http.StatusBadGateway, map[string]string{"message": "Server Error"})
			return
		}
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		tk := g.tokens[token]
		if tk == nil || tk.revoked || !g.now().Before(tk.expiresAt) {
			writeGH(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
			return
		}
		tk.revoked = true
		g.deletes++
		w.WriteHeader(http.StatusNoContent)
	default:
		writeGH(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
	}
}
