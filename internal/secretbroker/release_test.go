package secretbroker

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/ed25519"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

const (
	relRepo  = "github.com/acme/app"
	relLease = "00000000-0000-4000-8000-00000000000a"
	relTrain = "00000000-0000-4000-8000-00000000000b"
	relEpoch = "00000000-0000-4000-8000-00000000000c"
	relCmd   = "00000000-0000-4000-8000-00000000000d"
)

// releaseRig is a broker release engine against a fake GitHub: its REST API, and smart HTTP over a
// throwaway bare repository. Everything the engine logs or answers is kept for the leak check.
type releaseRig struct {
	t       *testing.T
	gh      *fakeGitHub
	remote  string
	work    string
	base    string
	tip     string
	key     ed25519.PrivateKey // for host builder
	second  ed25519.PrivateKey // for host second
	engine  *ReleaseEngine
	cfg     ReleaseConfig
	install map[string]any // GET /repos/../installation; nil: 404
	apiDown atomic.Bool

	clock    atomic.Pointer[time.Time] // nil: the real one (freeze, advance)
	requests atomic.Int32              // of every kind, to GitHub
	onMint   func(answer map[string]any)
	onDelete func()

	mu      sync.Mutex
	state   ReleaseState
	said    strings.Builder
	jwts    []string
	adverts int
	pushes  int
	keys    int
	keyErr  error
	keyPEM  []byte
	onPush  func() bool               // before reading the push; true: stop here
	answer  func(http.ResponseWriter) // after reading the push, instead of applying it
	drop    bool                      // apply the push, then cut the connection
	asked   int
	onAsk   func(n int, s *ReleaseState)
	n       int

	rules       any            // GET /repos/../rules/branches/main
	rulesStatus int            // 0: 200
	rulesets    map[string]any // by id: current_user_can_bypass, nil when it is not said, or a status
	setsAsked   int
	onRules     func()
}

func relGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping git integration test in -short mode")
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(relGitEnv(), "GIT_AUTHOR_NAME=A", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=A", "GIT_COMMITTER_EMAIL=a@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func relGitEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"}
}

func (g *releaseRig) commit(name, body string) string {
	g.t.Helper()
	if err := os.WriteFile(filepath.Join(g.work, name), []byte(body), 0o600); err != nil {
		g.t.Fatal(err)
	}
	relGit(g.t, g.work, "add", ".")
	relGit(g.t, g.work, "commit", "-qm", "change "+name)
	return relGit(g.t, g.work, "rev-parse", "HEAD")
}

// now is the time for the engine and for GitHub alike.
func (g *releaseRig) now() time.Time {
	if at := g.clock.Load(); at != nil {
		return *at
	}
	return time.Now()
}

// advance stops the clock, d from where it is.
func (g *releaseRig) advance(d time.Duration) {
	at := g.now().Add(d)
	g.clock.Store(&at)
}

func newReleaseRig(t *testing.T) *releaseRig {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pub2, key2, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	g := &releaseRig{t: t, key: key, second: key2, work: t.TempDir(), remote: filepath.Join(t.TempDir(), "app.git")}
	g.gh = newFakeGitHub(t, g.now)
	g.keyPEM = g.gh.keyPEM()
	g.install = map[string]any{"id": 42, "app_id": 123456, "repository_selection": "selected", "suspended_at": nil,
		"permissions": map[string]string{"contents": "write", "metadata": "read", "checks": "read"}}
	relGit(t, g.work, "init", "-qb", "main")
	g.commit("one", "1")
	g.base = g.commit("two", "2")
	relGit(t, g.work, "clone", "-q", "--bare", g.work, g.remote)
	g.commit("three", strings.Repeat("some text that deltas well\n", 200))
	g.tip = g.commit("three", strings.Repeat("some text that deltas well\n", 201))
	srv := httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(srv.Close)
	g.state = ReleaseState{Mode: "land", Confirmed: true, Phase: "pushing", TrainID: relTrain, Command: relCmd, Epoch: relEpoch, Lease: relLease, LeaseUntil: time.Now().Add(time.Hour),
		Repo: relRepo, Branch: "main", Host: "builder", Base: g.base, Tip: g.tip}
	g.rules, g.rulesets = []any{rule("deletion", 7), rule("non_fast_forward", 7)}, map[string]any{"7": "never"}
	g.cfg = ReleaseConfig{AppID: g.gh.appID, OtherAppID: "999", Repo: relRepo, Branch: "main", Account: 1, HostKeys: map[string]ed25519.PublicKey{"builder": pub, "second": pub2}, APIURL: srv.URL, GitURL: srv.URL,
		Key: func(context.Context) (Value, error) {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.keys++
			return Value{s: string(g.keyPEM)}, g.keyErr
		},
		State: func(context.Context, string) (ReleaseState, error) {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.asked++
			if g.onAsk != nil {
				g.onAsk(g.asked, &g.state)
			}
			return g.state, nil
		},
		Logf: func(f string, a ...any) {
			g.mu.Lock()
			defer g.mu.Unlock()
			fmt.Fprintf(&g.said, f+"\n", a...)
		}}
	g.state.Binding = g.cfg.Binding()
	g.start()
	t.Cleanup(g.noLeaks)
	return g
}

func (g *releaseRig) start() {
	g.t.Helper()
	e, err := NewReleaseEngine(g.cfg)
	if err != nil {
		g.t.Fatal(err)
	}
	e.now, e.started = g.now, g.now().Add(-time.Hour) // a new one takes no grant yet (TestReleaseWaitsAfterARestart)
	g.engine = e
}

// serve is GitHub: the REST API (fakegithub_test.go's, with this rig's installation) and smart HTTP.
func (g *releaseRig) serve(w http.ResponseWriter, r *http.Request) {
	g.requests.Add(1)
	if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer eyJ"); ok {
		g.mu.Lock()
		g.jwts = append(g.jwts, "eyJ"+tok)
		g.mu.Unlock()
	}
	if g.apiDown.Load() {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "upstream-secret-detail", http.StatusBadGateway)
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/installation"):
		if !g.gh.checkJWT(r) {
			http.Error(w, "upstream-secret-detail", http.StatusUnauthorized)
			return
		}
		if g.install == nil {
			writeGH(w, http.StatusNotFound, map[string]string{"message": "upstream-secret-detail"})
			return
		}
		writeGH(w, http.StatusOK, g.install)
	case strings.HasPrefix(r.URL.Path, "/acme/app.git/"):
		g.git(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/app/"):
		g.read(w, r, strings.TrimPrefix(r.URL.Path, "/repos/acme/app/"))
	case g.onMint != nil && strings.HasSuffix(r.URL.Path, "/access_tokens"):
		rec := httptest.NewRecorder()
		g.gh.serve(rec, r)
		out := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		g.onMint(out)
		writeGH(w, rec.Code, out)
	case g.onDelete != nil && r.Method == http.MethodDelete:
		g.onDelete()
		g.gh.serve(w, r)
	default:
		g.gh.serve(w, r)
	}
}

// read is what GitHub shows of the repository to a token that may only read it.
func (g *releaseRig) read(w http.ResponseWriter, r *http.Request, path string) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	g.gh.mu.Lock()
	tk := g.gh.tokens[token]
	ok := tk != nil && !tk.revoked && maps.Equal(tk.permissions, map[string]string{"contents": "read", "metadata": "read"})
	g.gh.mu.Unlock()
	if !ok {
		http.Error(w, "upstream-secret-detail", http.StatusForbidden)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch id, isSet := strings.CutPrefix(path, "rulesets/"); {
	case path == "branches/main":
		writeGH(w, http.StatusOK, map[string]any{"name": "main", "commit": map[string]string{"sha": g.main()}})
	case path == "rules/branches/main":
		if g.onRules != nil {
			g.onRules()
			<-r.Context().Done()
			return
		}
		if g.rulesStatus != 0 {
			http.Error(w, "upstream-secret-detail", g.rulesStatus)
			return
		}
		writeGH(w, http.StatusOK, g.rules)
	case isSet:
		g.setsAsked++
		out := map[string]any{"id": id, "enforcement": "active"}
		switch v := g.rulesets[id].(type) {
		case int:
			http.Error(w, "upstream-secret-detail", v)
			return
		case string:
			out["current_user_can_bypass"] = v
		}
		writeGH(w, http.StatusOK, out)
	default:
		writeGH(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
	}
}

func (g *releaseRig) git(w http.ResponseWriter, r *http.Request) {
	user, token, _ := r.BasicAuth()
	g.gh.mu.Lock()
	tk := g.gh.tokens[token]
	ok := user == "x-access-token" && tk != nil && !tk.revoked && tk.permissions["contents"] == "write" && len(tk.repos) == 1 && tk.repos[0] == "app"
	g.gh.mu.Unlock()
	if !ok {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "upstream-secret-detail", http.StatusForbidden)
		return
	}
	args := []string{"receive-pack", "--stateless-rpc"}
	post := r.Method == http.MethodPost
	g.mu.Lock()
	if post {
		g.pushes++
	} else {
		g.adverts++
		args = append(args, "--advertise-refs")
	}
	hook, answer, drop := g.onPush, g.answer, g.drop
	g.mu.Unlock()
	if post && hook != nil && hook() {
		return
	}
	if post && answer != nil {
		// The client closes each connection. An unread upload can reset it and lose the reply.
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			g.t.Errorf("reading the push: %v", err)
			return
		}
		answer(w)
		return
	}
	cmd := exec.Command("git", append(args, g.remote)...)
	cmd.Env, cmd.Stdin = relGitEnv(), r.Body
	out, err := cmd.Output()
	if post && drop {
		panic(http.ErrAbortHandler)
	}
	if err != nil {
		http.Error(w, "upstream-secret-detail", http.StatusInternalServerError)
		return
	}
	if !post {
		_, _ = io.WriteString(w, "001f# service=git-receive-pack\n0000")
	}
	_, _ = w.Write(out)
}

func (g *releaseRig) counts() (keys, mints, pushes int) {
	mint, _, _ := g.gh.state()
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.keys, len(mint), g.pushes
}

func (g *releaseRig) main() string { return relGit(g.t, g.remote, "rev-parse", "refs/heads/main") }

func (g *releaseRig) grant() runner.TrainGrant {
	return runner.TrainGrant{Target: runner.TrainTarget{Account: 1, GitHubRepoID: 7, Repo: relRepo, Host: "builder", Branch: "main", Lane: "shared", Version: "v1",
		Authority: "pin", PolicyDigest: strings.Repeat("a", 64)}, CommandID: relCmd, Digest: strings.Repeat("b", 64), TrainID: relTrain, Epoch: relEpoch, Lease: relLease,
		Base: g.base, Tip: g.tip, Expires: g.now().UTC().Add(40 * time.Second)}
}

// sign is what a server that signs anything would send for host builder.
func (g *releaseRig) sign(r runner.TrainGrant) hostclient.SignedTrainGrant {
	return hostclient.SignedTrainGrant{Grant: r, Signature: ed25519.Sign(g.key, hostclient.GrantBytes(r))}
}

// pack is the pack git makes for tip without what base has.
func (g *releaseRig) pack(tip, base string, more ...string) []byte {
	g.t.Helper()
	cmd := exec.Command("git", append([]string{"pack-objects", "--revs", "--stdout", "-q", "--delta-base-offset"}, more...)...)
	cmd.Dir, cmd.Env = g.work, relGitEnv()
	in := tip + "\n"
	if base != "" {
		in += "^" + base + "\n"
	}
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		g.t.Fatal(err)
	}
	return out
}

func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

func command(old, tip, ref string) string {
	return pkt(old + " " + tip + " " + ref + "\x00report-status agent=git/2")
}

func (g *releaseRig) body() []byte {
	return append([]byte(command(g.base, g.tip, "refs/heads/main")+"0000"), g.pack(g.tip, g.base)...)
}

func (g *releaseRig) push(s hostclient.SignedTrainGrant, body []byte) ReleaseResult {
	g.t.Helper()
	r := g.engine.Push(g.t.Context(), s, bytes.NewReader(body))
	b, _ := json.Marshal(r)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.said.Write(b)
	g.said.Write(r.Report("refs/heads/main"))
	return r
}

// refused checks that a push was refused as code, that no write token was made, that nothing was sent
// and that the branch stands.
func (g *releaseRig) refused(r ReleaseResult, code string) {
	g.t.Helper()
	_, mints, pushes := g.counts()
	if r.Outcome != ReleaseRefused || r.Code != code || r.Reason == "" || mints != 0 || pushes != 0 || g.main() != g.base {
		g.t.Fatalf("want %s, got %+v; mints %d pushes %d", code, r, mints, pushes)
	}
}

// noLeaks looks for each secret, and for GitHub's own words, in all the engine said.
func (g *releaseRig) noLeaks() {
	mints, _, _ := g.gh.state()
	g.mu.Lock()
	defer g.mu.Unlock()
	secrets := append([]string{"upstream-secret-detail", "PRIVATE KEY", strings.Split(string(g.gh.keyPEM()), "\n")[1]}, g.jwts...)
	for _, m := range mints {
		secrets = append(secrets, m.Token, base64.StdEncoding.EncodeToString([]byte("x-access-token:"+m.Token)))
	}
	for _, s := range secrets {
		if strings.Contains(g.said.String(), s) {
			g.t.Errorf("a secret or GitHub's own text was said")
		}
	}
	for _, e := range os.Environ() {
		for _, s := range secrets {
			if strings.Contains(e, s) {
				g.t.Error("a secret is in the process environment")
			}
		}
	}
}

func TestReleasePushSendsTheOneApprovedChange(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	r := g.push(g.sign(g.grant()), g.body())
	if r.Outcome != ReleaseSent || !r.Revoked || g.main() != g.tip {
		t.Fatalf("%+v, main at %s", r, g.main())
	}
	mints, deletes, _ := g.gh.state()
	if len(mints) != 1 || deletes != 1 || !g.gh.revoked(mints[0].Token) {
		t.Fatalf("mints %d, deletes %d", len(mints), deletes)
	}
	if !maps.Equal(mints[0].Permissions, map[string]string{"contents": "write", "metadata": "read"}) ||
		len(mints[0].Repositories) != 1 || mints[0].Repositories[0] != "app" {
		t.Fatalf("token asked for %v on %v", mints[0].Permissions, mints[0].Repositories)
	}
	if _, _, pushes := g.counts(); pushes != 1 {
		t.Fatalf("%d pushes", pushes)
	}
}

// The host's own git pushes to the engine through a relay, as the server will: what the engine
// advertises makes git send what the engine can check.
func TestReleasePushFromGit(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	s := g.sign(g.grant())
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
			_, _ = w.Write(ReleaseAdvertisement(s.Grant))
			return
		}
		w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		_, _ = w.Write(g.engine.Push(r.Context(), s, r.Body).Report("refs/heads/main"))
	}))
	defer relay.Close()
	out := relGit(t, g.work, "-c", "http.postBuffer=104857600", "push", "--porcelain", relay.URL+"/r.git", g.tip+":refs/heads/main")
	if !strings.Contains(out, "Done") || g.main() != g.tip {
		t.Fatalf("%s\nmain at %s", out, g.main())
	}
}

// A release can be on any of its hosts, each with a key of its own. The grants are the server's own.
func TestReleaseTakesEachHostsOwnGrant(t *testing.T) {
	t.Parallel()
	for host, other := range map[string]string{"builder": "second", "second": "builder"} {
		g := newReleaseRig(t)
		keys := map[string]ed25519.PrivateKey{"builder": g.key, "second": g.second}
		grant := g.grant()
		grant.Target.Host, g.state.Host = host, host
		wrong, err := (&fleet.TrainSigner{Target: grant.Target, Key: keys[other]}).Grant(grant)
		if err != nil {
			t.Fatal(err)
		}
		g.refused(g.push(wrong, g.body()), codeBadGrant)
		right, err := (&fleet.TrainSigner{Target: grant.Target, Key: keys[host]}).Grant(grant)
		if err != nil {
			t.Fatal(err)
		}
		if r := g.push(right, g.body()); r.Outcome != ReleaseSent || g.main() != g.tip {
			t.Fatalf("%s: %+v", host, r)
		}
	}
}

func TestReleaseNeverTouchesACredentialUnlessLand(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*ReleaseState){
		"off":            func(s *ReleaseState) { s.Mode = "off" },
		"shadow":         func(s *ReleaseState) { s.Mode = "shadow" },
		"no mode":        func(s *ReleaseState) { s.Mode = "" },
		"unconfirmed":    func(s *ReleaseState) { s.Confirmed = false },
		"stopped":        func(s *ReleaseState) { s.Stopped = true },
		"reserved":       func(s *ReleaseState) { s.Phase = "reserved" },
		"uncertain":      func(s *ReleaseState) { s.Phase = "uncertain" },
		"other lease":    func(s *ReleaseState) { s.Lease = relTrain },
		"lease over":     func(s *ReleaseState) { s.LeaseUntil = time.Now().Add(-time.Second) },
		"lease released": func(s *ReleaseState) { s.LeaseUntil = time.Time{} },
		"other command":  func(s *ReleaseState) { s.Command = relLease },
		"other epoch":    func(s *ReleaseState) { s.Epoch = relLease },
		"other train":    func(s *ReleaseState) { s.TrainID = relLease },
		"other host":     func(s *ReleaseState) { s.Host = "other" },
		"other repo":     func(s *ReleaseState) { s.Repo = "github.com/acme/other" },
		"other branch":   func(s *ReleaseState) { s.Branch = "next" },
		"other base":     func(s *ReleaseState) { s.Base = s.Tip },
		"other tip":      func(s *ReleaseState) { s.Tip = s.Base },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newReleaseRig(t)
			change(&g.state)
			r := g.push(g.sign(g.grant()), g.body())
			want := codeStateMismatch
			switch name {
			case "off", "shadow", "no mode", "unconfirmed", "stopped":
				want = codeNotLand
			}
			g.refused(r, want)
			if keys, _, _ := g.counts(); keys != 0 || g.adverts != 0 || len(g.jwts) != 0 {
				t.Fatalf("read the key %d times, asked GitHub %d", keys, g.adverts)
			}
		})
	}
	t.Run("state unreadable", func(t *testing.T) {
		t.Parallel()
		g := newReleaseRig(t)
		g.cfg.State = func(context.Context, string) (ReleaseState, error) {
			return g.state, errors.New("upstream-secret-detail")
		}
		g.start()
		g.refused(g.push(g.sign(g.grant()), g.body()), codeStateUnknown)
	})
}

// Turned off once the token is made, before the send: the token is revoked, unused.
func TestReleaseTurnedOffBeforeTheSend(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	g.onAsk = func(_ int, s *ReleaseState) {
		if mints, _, _ := g.gh.state(); len(mints) != 0 {
			s.Mode = "shadow"
		}
	}
	r := g.push(g.sign(g.grant()), g.body())
	mints, deletes, _ := g.gh.state()
	if _, _, pushes := g.counts(); r.Outcome != ReleaseRefused || r.Code != codeNotLand || pushes != 0 || g.main() != g.base || len(mints) != 1 || deletes != 1 || !r.Revoked {
		t.Fatalf("%+v, %d pushes", r, pushes)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// What changes while the push arrives ends it before the key is opened, and leaves its lease unused.
func TestReleaseEndedDuringTheUpload(t *testing.T) {
	t.Parallel()
	set := func(change func(*ReleaseState)) func(*releaseRig, func()) {
		return func(g *releaseRig, _ func()) {
			g.mu.Lock()
			defer g.mu.Unlock()
			change(&g.state)
		}
	}
	for name, tc := range map[string]struct {
		change func(g *releaseRig, cancel func())
		code   string
	}{
		"off":         {set(func(s *ReleaseState) { s.Mode = "off" }), codeNotLand},
		"shadow":      {set(func(s *ReleaseState) { s.Mode = "shadow" }), codeNotLand},
		"stopped":     {set(func(s *ReleaseState) { s.Stopped = true }), codeNotLand},
		"unconfirmed": {set(func(s *ReleaseState) { s.Confirmed = false }), codeNotLand},
		"lease ended": {set(func(s *ReleaseState) { s.LeaseUntil = time.Time{} }), codeStateMismatch},
		"grant ended": {func(g *releaseRig, _ func()) { g.advance(41 * time.Second) }, codeGrantExpired},
		"canceled":    {func(_ *releaseRig, cancel func()) { cancel() }, codePushUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newReleaseRig(t)
			g.advance(0)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var once sync.Once
			sent := bytes.NewReader(g.body())
			r := g.engine.Push(ctx, g.sign(g.grant()), readerFunc(func(p []byte) (int, error) {
				once.Do(func() { tc.change(g, cancel) })
				return sent.Read(p)
			}))
			g.refused(r, tc.code)
			if keys, _, _ := g.counts(); keys != 0 || g.requests.Load() != 0 || len(g.engine.used) != 0 {
				t.Fatalf("read the key %d times, asked GitHub %d times, %d leases used", keys, g.requests.Load(), len(g.engine.used))
			}
		})
	}
	t.Run("canceled while the pack is read", func(t *testing.T) {
		t.Parallel()
		g := newReleaseRig(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := readPack(ctx, g.pack(g.tip, g.base)); err == nil {
			t.Fatal("went on")
		}
	})
}

// A request that is canceled in the line does not go on when its turn comes.
func TestReleaseCanceledInTheLine(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	asked := make(chan struct{})
	g.onAsk = func(n int, _ *ReleaseState) {
		if n == 1 {
			close(asked)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, unread := g.sign(g.grant()), &countingReader{r: zeros{}}
	g.engine.one <- struct{}{} // another push
	done := make(chan ReleaseResult, 1)
	go func() { done <- g.engine.Push(ctx, s, unread) }()
	<-asked
	cancel()
	<-g.engine.one
	g.refused(<-done, codeGrantExpired)
	if keys, _, _ := g.counts(); keys != 0 || unread.n != 0 || g.requests.Load() != 0 {
		t.Fatalf("read the key %d times and %d bytes", keys, unread.n)
	}
	if r := g.push(g.sign(g.grant()), g.body()); r.Outcome != ReleaseSent {
		t.Fatalf("the next push: %+v", r)
	}
}

// What the server signs lives ReleaseGrantTTL at most, whatever it is for.
func TestReleaseLongestLife(t *testing.T) {
	t.Parallel()
	for name, ask := range map[string]func(g *releaseRig, life time.Duration) string{
		"push": func(g *releaseRig, life time.Duration) string {
			grant := g.grant()
			grant.Expires = g.now().UTC().Add(life)
			return g.push(g.sign(grant), g.body()).Code
		},
		"check": func(g *releaseRig, life time.Duration) string {
			c := ReleaseCheck{Binding: g.cfg.Binding(), ID: relLease, Host: "builder", Repo: relRepo, Expires: g.now().UTC().Add(life)}
			return g.engine.CheckApp(g.t.Context(), SignedReleaseCheck{Check: c, Signature: ed25519.Sign(g.key, c.SigningBytes())}).Code
		},
		"branch": func(g *releaseRig, life time.Duration) string {
			q := g.query()
			q.Expires = g.now().UTC().Add(life)
			return g.branch(q).Code
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newReleaseRig(t)
			g.advance(0)
			for _, life := range []time.Duration{46 * time.Second, 45*time.Second + time.Nanosecond, 0, -time.Second} {
				if code := ask(g, life); code != codeGrantExpired {
					t.Errorf("%s: %q", life, code)
				}
			}
			if keys, _, _ := g.counts(); keys != 0 || g.requests.Load() != 0 {
				t.Fatal("read the key")
			}
			if code := ask(g, 45*time.Second); code != "" {
				t.Fatalf("45s: %q", code)
			}
		})
	}
}

// A new process takes no push for 47 seconds, by its own time up and not by what the grant says. The
// owner's check works at once.
func TestReleaseWaitsAfterARestart(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	g.advance(0)
	g.engine.started = g.now()
	body := g.body()
	fresh := func(life time.Duration) hostclient.SignedTrainGrant {
		grant := g.grant()
		grant.Expires = g.now().UTC().Add(life)
		return g.sign(grant)
	}
	old := fresh(45 * time.Second) // from just before the start
	g.refused(g.push(old, body), codeGrantExpired)
	g.advance(10 * time.Second)
	g.refused(g.push(fresh(30*time.Second), body), codeGrantExpired)
	g.refused(g.push(fresh(45*time.Second), body), codeGrantExpired)
	g.advance(37*time.Second - time.Nanosecond)
	g.refused(g.push(fresh(30*time.Second), body), codeGrantExpired)
	if keys, _, _ := g.counts(); keys != 0 || g.requests.Load() != 0 {
		t.Fatal("read the key")
	}
	g.advance(time.Nanosecond)
	g.refused(g.push(old, body), codeGrantExpired)
	if r := g.push(fresh(30*time.Second), body); r.Outcome != ReleaseSent || g.main() != g.tip {
		t.Fatalf("after 47 seconds: %+v", r)
	}
	g.start()
	g.engine.started = g.now()
	if r := g.check(); !r.OK {
		t.Fatalf("a check right after the start: %+v", r)
	}
}

// A push whose result is lost may have happened. Its lease stays used for as long as it lives, long
// after the grant itself has ended.
func TestReleaseLeaseStaysUsed(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	g.advance(0)
	g.state.LeaseUntil = g.now().Add(5 * time.Hour)
	g.answer = gitServerError
	body := g.body()
	if r := g.push(g.sign(g.grant()), body); r.Outcome != ReleaseUnknown {
		t.Fatalf("%+v", r)
	}
	if r := g.check(); !r.OK {
		t.Fatalf("%+v", r)
	}
	for _, later := range []time.Duration{2 * time.Hour, 3*time.Hour - time.Second} {
		g.advance(later)
		if r := g.check(); !r.OK { // it also clears away what is over
			t.Fatalf("%+v", r)
		}
		if r := g.push(g.sign(g.grant()), body); r.Outcome != ReleaseRefused || r.Code != codeGrantUsed {
			t.Fatalf("a later grant for the lease: %+v", r)
		}
		if n := len(g.engine.used); n != 2 { // the lease, and the last check
			t.Fatalf("%d records", n)
		}
	}
	if _, _, pushes := g.counts(); pushes != 1 {
		t.Fatalf("%d pushes", pushes)
	}
	g.advance(2 * time.Minute)
	if r := g.check(); !r.OK || len(g.engine.used) != 1 {
		t.Fatalf("%+v, and %d records after the lease", r, len(g.engine.used))
	}
}

func TestReleaseGrantIsChecked(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*runner.TrainGrant)
		resign bool
		code   string
	}{
		"changed after signing": {func(r *runner.TrainGrant) { r.Tip = strings.Repeat("a", 40) }, false, codeBadGrant},
		"expired":               {func(r *runner.TrainGrant) { r.Expires = time.Now().Add(-time.Second) }, true, codeGrantExpired},
		"no end":                {func(r *runner.TrainGrant) { r.Expires = time.Time{} }, true, codeGrantExpired},
		"too long":              {func(r *runner.TrainGrant) { r.Expires = time.Now().Add(time.Minute) }, true, codeGrantExpired},
		"other account":         {func(r *runner.TrainGrant) { r.Target.Account = 2 }, true, codeBadGrant},
		"other repo":            {func(r *runner.TrainGrant) { r.Target.Repo = "github.com/acme/other" }, true, codeBadGrant},
		"other branch":          {func(r *runner.TrainGrant) { r.Target.Branch = "next" }, true, codeBadGrant},
		"unknown host":          {func(r *runner.TrainGrant) { r.Target.Host = "elsewhere" }, true, codeBadGrant},
		"another host's key":    {func(r *runner.TrainGrant) { r.Target.Host = "second" }, true, codeBadGrant},
		"no lease":              {func(r *runner.TrainGrant) { r.Lease = "" }, true, codeBadGrant},
		"no command":            {func(r *runner.TrainGrant) { r.CommandID = "" }, true, codeBadGrant},
		"no epoch":              {func(r *runner.TrainGrant) { r.Epoch = "" }, true, codeBadGrant},
		"no change":             {func(r *runner.TrainGrant) { r.Tip = r.Base }, true, codeBadGrant},
		"creates the branch":    {func(r *runner.TrainGrant) { r.Base = zeroOID }, true, codeBadGrant},
		"deletes the branch":    {func(r *runner.TrainGrant) { r.Tip = zeroOID }, true, codeBadGrant},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newReleaseRig(t)
			grant := g.grant()
			s := g.sign(grant)
			tc.change(&grant)
			if tc.resign {
				s = g.sign(grant)
			} else {
				s.Grant = grant
			}
			g.refused(g.push(s, g.body()), tc.code)
			if keys, _, _ := g.counts(); keys != 0 {
				t.Fatal("read the key")
			}
		})
	}
	t.Run("another key", func(t *testing.T) {
		t.Parallel()
		g := newReleaseRig(t)
		_, other, _ := ed25519.GenerateKey(nil)
		grant := g.grant()
		g.refused(g.push(hostclient.SignedTrainGrant{Grant: grant, Signature: ed25519.Sign(other, hostclient.GrantBytes(grant))}, g.body()), codeBadGrant)
	})
	t.Run("a check's signature", func(t *testing.T) {
		t.Parallel()
		g := newReleaseRig(t)
		grant := g.grant()
		c := ReleaseCheck{Binding: g.cfg.Binding(), ID: relLease, Host: "builder", Repo: relRepo, Expires: grant.Expires}
		g.refused(g.push(hostclient.SignedTrainGrant{Grant: grant, Signature: ed25519.Sign(g.key, c.SigningBytes())}, g.body()), codeBadGrant)
	})
}

func TestReleaseGrantWorksOnce(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	s, body := g.sign(g.grant()), g.body()
	var sent, replayed atomic.Int32
	var wait sync.WaitGroup
	for range 4 {
		wait.Go(func() {
			switch r := g.push(s, body); {
			case r.Outcome == ReleaseSent:
				sent.Add(1)
			case r.Code == codeGrantUsed:
				replayed.Add(1)
			}
		})
	}
	wait.Wait()
	if _, mints, pushes := g.counts(); sent.Load() != 1 || replayed.Load() != 3 || mints != 1 || pushes != 1 {
		t.Fatalf("sent %d, replayed %d, mints %d, pushes %d", sent.Load(), replayed.Load(), mints, pushes)
	}
	// Another command does not make the lease new.
	again := g.grant()
	again.CommandID, g.state.Command = relTrain, relTrain
	if r := g.push(g.sign(again), body); r.Code != codeGrantUsed {
		t.Fatalf("a second grant for the lease: %+v", r)
	}
	// A new process has no memory of it, and takes no grant that may be from before it began.
	g.start()
	g.engine.started = time.Now()
	if r := g.push(s, body); r.Code != codeGrantExpired {
		t.Fatalf("after a restart: %+v", r)
	}
}

func TestReleaseReadsThePushItself(t *testing.T) {
	t.Parallel()
	main := "refs/heads/main"
	for name, tc := range map[string]struct {
		body func(g *releaseRig) []byte
		code string
	}{
		"other branch": {func(g *releaseRig) []byte { return g.with(command(g.base, g.tip, "refs/heads/next")) }, codePushMismatch},
		"tag":          {func(g *releaseRig) []byte { return g.with(command(g.base, g.tip, "refs/tags/v1")) }, codePushMismatch},
		"other old":    {func(g *releaseRig) []byte { return g.with(command(g.tip, g.tip, main)) }, codePushMismatch},
		"other new":    {func(g *releaseRig) []byte { return g.with(command(g.base, g.base, main)) }, codePushMismatch},
		"create":       {func(g *releaseRig) []byte { return g.with(command(zeroOID, g.tip, main)) }, codePushMismatch},
		"delete":       {func(g *releaseRig) []byte { return g.with(command(g.base, zeroOID, main)) }, codePushMismatch},
		"none":         {func(g *releaseRig) []byte { return g.with("") }, codePushMismatch},
		"second ref": {func(g *releaseRig) []byte {
			return g.with(command(g.base, g.tip, main) + pkt(zeroOID+" "+g.tip+" refs/heads/x"))
		}, codePushMismatch},
		"same ref twice": {func(g *releaseRig) []byte { return g.with(command(g.base, g.tip, main) + command(g.base, g.tip, main)) }, codePushMismatch},
		"shallow":        {func(g *releaseRig) []byte { return g.with(pkt("shallow "+g.base) + command(g.base, g.tip, main)) }, codePushMismatch},
		"push options":   {func(g *releaseRig) []byte { return g.with(pkt(g.base + " " + g.tip + " " + main + "\x00push-options")) }, codePushMismatch},
		"sha256": {func(g *releaseRig) []byte {
			return g.with(pkt(g.base + " " + g.tip + " " + main + "\x00object-format=sha256"))
		}, codePushMismatch},
		"no capabilities": {func(g *releaseRig) []byte { return g.with(pkt(g.base + " " + g.tip + " " + main)) }, codePushMismatch},
		"bad length":      {func(g *releaseRig) []byte { return []byte("zzzz") }, codePushMismatch},
		"cut line":        {func(g *releaseRig) []byte { return []byte("00ff" + g.base) }, codePushMismatch},
		"empty":           {func(g *releaseRig) []byte { return nil }, codePushMismatch},
		"no pack":         {func(g *releaseRig) []byte { return []byte(command(g.base, g.tip, main) + "0000") }, codeNotFastForward},
		"cut pack":        {func(g *releaseRig) []byte { b := g.body(); return b[:len(b)-30] }, codeNotFastForward},
		"broken pack":     {func(g *releaseRig) []byte { b := g.body(); b[len(b)-1] ^= 1; return b }, codeNotFastForward},
		"more after pack": {func(g *releaseRig) []byte { return append(g.body(), "more"...) }, codeNotFastForward},
		"tip not in pack": {func(g *releaseRig) []byte {
			return append([]byte(command(g.base, g.tip, main)+"0000"), g.pack(g.tip+"^", g.base)...)
		}, codeNotFastForward},
		"gap in the pack": {func(g *releaseRig) []byte {
			return append([]byte(command(g.base, g.tip, main)+"0000"), g.pack(g.tip, g.tip+"^")...)
		}, codeNotFastForward},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newReleaseRig(t)
			g.refused(g.push(g.sign(g.grant()), tc.body(g)), tc.code)
			if keys, _, _ := g.counts(); keys != 0 {
				t.Fatal("read the key")
			}
		})
	}
}

func (g *releaseRig) with(commands string) []byte {
	return append([]byte(commands+"0000"), g.pack(g.tip, g.base)...)
}

// A rewrite of the branch: everything is signed and matches, and the tip does not descend from the base.
func TestReleaseRefusesARewrite(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	relGit(t, g.work, "checkout", "-q", "--detach", g.base+"^")
	g.tip = g.commit("other", "x")
	g.state.Tip = g.tip
	body := append([]byte(command(g.base, g.tip, "refs/heads/main")+"0000"), g.pack(g.tip, "")...)
	g.refused(g.push(g.sign(g.grant()), body), codeNotFastForward)
}

func TestReleaseTakesAMergeAndDeltas(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	// Many alike commits, so that git stores some of them as deltas of others.
	for i := range 40 {
		relGit(t, g.work, "commit", "-q", "--allow-empty", "-m", strings.Repeat("a long message that every commit shares\n", 20)+fmt.Sprint(i))
	}
	relGit(t, g.work, "checkout", "-q", "-b", "side", g.base)
	g.commit("side", "s")
	relGit(t, g.work, "checkout", "-q", "main")
	relGit(t, g.work, "merge", "-q", "--no-ff", "-m", "merge", "side")
	g.tip = relGit(t, g.work, "rev-parse", "HEAD")
	g.state.Tip = g.tip
	for _, more := range [][]string{{"--window=50", "--depth=50"}, {"--window=0"}} {
		c, err := readPack(t.Context(), g.pack(g.tip, g.base, more...))
		if err != nil || !c.descends(g.tip, g.base) || c.descends(g.tip, strings.Repeat("a", 40)) {
			t.Fatalf("%v: %v", more, err)
		}
	}
	if r := g.push(g.sign(g.grant()), g.body()); r.Outcome != ReleaseSent || g.main() != g.tip {
		t.Fatalf("%+v", r)
	}
}

// Each commit is a few bytes of delta that make a megabyte.
func TestReleaseCommitsStayWithinMemory(t *testing.T) {
	t.Parallel()
	text := []byte("tree " + strings.Repeat("a", 40) + "\n\n" + strings.Repeat("x", 1<<20-48))
	object := func(kind byte, size int, name, data []byte) []byte {
		b := []byte{kind<<4 | byte(size&15)}
		for n := size >> 4; n > 0; n >>= 7 {
			b[len(b)-1] |= 0x80
			b = append(b, byte(n&0x7f))
		}
		var z bytes.Buffer
		w := zlib.NewWriter(&z)
		_, _ = w.Write(data)
		_ = w.Close()
		return append(append(b, name...), z.Bytes()...)
	}
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "commit %d\x00%s", len(text), text)
	delta := binary.AppendUvarint(binary.AppendUvarint(nil, uint64(len(text))), uint64(len(text)))
	for at := 0; at < len(text); at += 1 << 15 {
		n := min(1<<15, len(text)-at)
		delta = append(delta, 0xb7, byte(at), byte(at>>8), byte(at>>16), byte(n), byte(n>>8))
	}
	pack := func(copies int) []byte {
		b := append([]byte("PACK\x00\x00\x00\x02"), binary.BigEndian.AppendUint32(nil, uint32(copies+1))...)
		b = append(b, object(1, len(text), nil, text)...)
		one := object(7, len(delta), h.Sum(nil), delta)
		for range copies {
			b = append(b, one...)
		}
		sum := sha1.Sum(b)
		return append(b, sum[:]...)
	}
	if c, err := readPack(t.Context(), pack(3)); err != nil || len(c) != 1 {
		t.Fatalf("a small one: %d %v", len(c), err)
	}
	if _, err := readPack(t.Context(), pack(100)); err == nil {
		t.Fatal("kept 100 MB of commits")
	}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestReleaseSizeLimits(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	g.cfg.MaxPush = 1 << 16
	g.start()
	endless := &countingReader{r: zeros{}}
	if r := g.engine.Push(t.Context(), g.sign(g.grant()), endless); r.Code != codeTooLarge || endless.n > 1<<17 {
		t.Fatalf("%+v after %d bytes", r, endless.n)
	}
	// A bad grant reads nothing at all.
	unread := &countingReader{r: zeros{}}
	if r := g.engine.Push(t.Context(), hostclient.SignedTrainGrant{Grant: g.grant()}, unread); r.Code != codeBadGrant || unread.n != 0 {
		t.Fatalf("%+v after %d bytes", r, unread.n)
	}
	if keys, mints, _ := g.counts(); keys+mints != 0 {
		t.Fatal("touched a credential")
	}
	// A small pack that inflates to more than the limit.
	g.commit("big", strings.Repeat("\x00", 4<<20))
	if _, err := readPackLimited(t.Context(), g.pack("HEAD", g.base), 1<<20); err == nil {
		t.Fatal("inflated past the limit")
	}
}

func TestReleaseWeakCredentials(t *testing.T) {
	t.Parallel()
	perms := func(p map[string]string) func(*releaseRig) {
		return func(g *releaseRig) { g.install["permissions"] = p }
	}
	for name, tc := range map[string]struct {
		change func(*releaseRig)
		code   string
	}{
		"no key":            {func(g *releaseRig) { g.keyErr = ErrNotFound }, codeNoKey},
		"key does not open": {func(g *releaseRig) { g.keyErr = errors.New("upstream-secret-detail") }, codeBadKey},
		"not a key":         {func(g *releaseRig) { g.keyPEM = []byte("upstream-secret-detail") }, codeBadKey},
		"not installed":     {func(g *releaseRig) { g.install = nil }, codeNotInstalled},
		"suspended":         {func(g *releaseRig) { g.install["suspended_at"] = "2020-01-01T00:00:00Z" }, codeSuspended},
		"another app":       {func(g *releaseRig) { g.install["app_id"] = 7 }, codeWrongApp},
		"all repositories":  {func(g *releaseRig) { g.install["repository_selection"] = "all" }, codeAllRepositories},
		"no write":          {perms(map[string]string{"contents": "read", "metadata": "read"}), codeNoWrite},
		"no contents":       {perms(map[string]string{"metadata": "read"}), codeNoWrite},
		"workflows":         {perms(map[string]string{"contents": "write", "metadata": "read", "workflows": "write"}), codeWorkflows},
		"administration":    {perms(map[string]string{"contents": "write", "metadata": "read", "administration": "read"}), codeTooWide},
		"checks write":      {perms(map[string]string{"contents": "write", "metadata": "read", "checks": "write"}), codeTooWide},
		"GitHub down":       {func(g *releaseRig) { g.apiDown.Store(true) }, codeGitHubDown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newReleaseRig(t)
			tc.change(g)
			if tc.code == codeWorkflows || tc.code == codeNoWrite {
				p := g.check()
				if len(p.Permissions) == 0 {
					t.Error("does not say which permissions it has")
				}
			}
			if r := g.check(); r.OK || r.Code != tc.code || r.Reason == "" {
				t.Errorf("check: %+v", r)
			}
			g.refused(g.push(g.sign(g.grant()), g.body()), tc.code)
		})
	}
	seen := map[string]string{}
	for code, reason := range releaseReasons {
		if other := seen[reason]; other != "" {
			t.Errorf("%s and %s say the same", code, other)
		}
		seen[reason] = code
	}
}

func (g *releaseRig) check() ReleaseAppCheck {
	g.t.Helper()
	g.n++
	c := ReleaseCheck{Binding: g.cfg.Binding(), ID: fmt.Sprintf("00000000-0000-4000-9000-%012d", g.n), Host: "builder", Repo: relRepo, Expires: g.now().UTC().Add(30 * time.Second)}
	r := g.engine.CheckApp(g.t.Context(), SignedReleaseCheck{Check: c, Signature: ed25519.Sign(g.key, c.SigningBytes())})
	b, _ := json.Marshal(r)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.said.Write(b)
	return r
}

func TestReleaseCheckBindsSetup(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	c := ReleaseCheck{ID: relLease, Host: "builder", Repo: relRepo, Expires: g.now().UTC().Add(30 * time.Second), Binding: g.cfg.Binding()}
	sig := ed25519.Sign(g.key, c.SigningBytes())
	keys, _, _ := g.counts()
	app, branch := g.cfg, g.cfg
	app.AppID, branch.Branch = "98765", "stable"
	for _, binding := range []string{"", app.Binding(), branch.Binding()} {
		other := c
		other.Binding = binding
		if r := g.engine.CheckApp(t.Context(), SignedReleaseCheck{Check: other, Signature: sig}); r.Code != codeBadGrant {
			t.Errorf("signature did not cover the binding: %+v", r)
		}
		if r := g.engine.CheckApp(t.Context(), SignedReleaseCheck{Check: other, Signature: ed25519.Sign(g.key, other.SigningBytes())}); r.OK || r.Code != "setup_mismatch" || r.Reason == "" {
			t.Errorf("different setup: %+v", r)
		}
	}
	if after, _, _ := g.counts(); after != keys {
		t.Error("opened a key for a different setup")
	}
	if r := g.engine.CheckApp(t.Context(), SignedReleaseCheck{Check: c, Signature: sig}); !r.OK || r.Binding != c.Binding {
		t.Errorf("checked setup: %+v", r)
	}
}

func TestReleaseCheckOnTheOwnersClick(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	g.state.Mode = "shadow"
	r := g.check()
	if !r.OK || r.Permissions["contents"] != "write" || r.Branch == nil || !r.Branch.OK || r.Branch.Tip != g.base || r.Branch.Bypass != ReleaseBypassNever {
		t.Fatalf("%+v %+v", r, r.Branch)
	}
	g.readOnly(r.Branch, 1)
	c := ReleaseCheck{Binding: g.cfg.Binding(), ID: relLease, Host: "builder", Repo: relRepo, Expires: time.Now().UTC().Add(30 * time.Second)}
	good := SignedReleaseCheck{Check: c, Signature: ed25519.Sign(g.key, c.SigningBytes())}
	forged := good
	forged.Check.ID = relTrain
	keys, _, _ := g.counts()
	if r := g.engine.CheckApp(t.Context(), forged); r.OK || r.Code != codeBadGrant {
		t.Fatalf("%+v", r)
	}
	if after, _, _ := g.counts(); after != keys {
		t.Fatal("an unsigned check read the key")
	}
	if !g.engine.CheckApp(t.Context(), good).OK || g.engine.CheckApp(t.Context(), good).Code != codeGrantUsed {
		t.Fatal("a check works more than once")
	}
}

// readOnly checks that n tokens were made, each to read one repository and nothing more, that each is
// deleted, and that nothing was pushed.
func (g *releaseRig) readOnly(b *ReleaseBranch, n int) {
	g.t.Helper()
	mints, deletes, _ := g.gh.state()
	_, _, pushes := g.counts()
	if len(mints) != n || deletes != n || pushes+g.adverts != 0 || b != nil && !b.Revoked {
		g.t.Fatalf("%d tokens, %d deleted, %d pushes: %+v", len(mints), deletes, pushes, b)
	}
	for _, m := range mints {
		if !maps.Equal(m.Permissions, map[string]string{"contents": "read", "metadata": "read"}) || len(m.Repositories) != 1 || m.Repositories[0] != "app" || !g.gh.revoked(m.Token) {
			g.t.Fatalf("token for %v on %v, deleted: %v", m.Permissions, m.Repositories, g.gh.revoked(m.Token))
		}
	}
}

func (g *releaseRig) query() ReleaseQuery {
	g.n++
	return ReleaseQuery{ID: fmt.Sprintf("00000000-0000-4000-a000-%012d", g.n), TrainID: relTrain, Host: "builder", Repo: relRepo, Branch: "main", Expires: g.now().UTC().Add(30 * time.Second)}
}

func (g *releaseRig) branch(q ReleaseQuery) ReleaseBranch {
	g.t.Helper()
	r := g.engine.CheckBranch(g.t.Context(), SignedReleaseQuery{Query: q, Signature: ed25519.Sign(g.key, q.SigningBytes())})
	b, _ := json.Marshal(r)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.said.Write(b)
	return r
}

func rule(kind string, id int) map[string]any {
	return map[string]any{"type": kind, "ruleset_source_type": "Repository", "ruleset_source": "acme/app", "ruleset_id": id}
}

func TestReleaseBranchRules(t *testing.T) {
	t.Parallel()
	both := []any{rule("deletion", 7), rule("non_fast_forward", 7)}
	for name, tc := range map[string]struct {
		rules   any
		status  int // of the rules; 0: 200
		sets    map[string]any
		code    string
		bypass  string
		named   string
		unasked bool // the rulesets are not asked for
	}{
		"right":                   {rules: both, sets: map[string]any{"7": "never"}, bypass: ReleaseBypassNever},
		"two rulesets":            {rules: []any{rule("deletion", 7), rule("non_fast_forward", 8)}, sets: map[string]any{"7": "never", "8": "never"}, bypass: ReleaseBypassNever},
		"no rule on deletion":     {rules: []any{rule("non_fast_forward", 7)}, code: codeRulesMissing, named: "non_fast_forward", unasked: true},
		"no rule on rewriting":    {rules: []any{rule("deletion", 7)}, code: codeRulesMissing, named: "deletion", unasked: true},
		"no rules":                {rules: []any{}, code: codeRulesMissing, unasked: true},
		"pull requests only":      {rules: append([]any{rule("pull_request", 7)}, both...), code: codeRulesBlock, named: "pull_request", unasked: true},
		"status checks":           {rules: append([]any{rule("required_status_checks", 7)}, both...), code: codeRulesBlock, named: "required_status_checks", unasked: true},
		"no updates":              {rules: append([]any{rule("update", 7)}, both...), code: codeRulesBlock, named: "update", unasked: true},
		"a rule it does not know": {rules: append([]any{rule("something_new", 7)}, both...), code: codeRulesBlock, named: "something_new", unasked: true},
		// What blocks a push is said first, also when a protection is missing too.
		"pull requests, no rule on deletion": {rules: []any{rule("pull_request", 7), rule("non_fast_forward", 7)}, code: codeRulesBlock, named: "pull_request", unasked: true},
		"status checks alone":                {rules: []any{rule("required_status_checks", 7)}, code: codeRulesBlock, named: "required_status_checks", unasked: true},
		"refused":                            {rules: both, status: 403, code: codeRulesUnread, unasked: true},
		"not found":                          {rules: both, status: 404, code: codeRulesUnread, unasked: true},
		"GitHub down":                        {rules: both, status: 502, code: codeRulesUnread, unasked: true},
		"no list":                            {rules: "upstream-secret-detail", code: codeRulesUnread, unasked: true},
		"more than a page":                   {rules: slices.Repeat(both, 50), code: codeRulesUnread, unasked: true},
		"always":                             {rules: both, sets: map[string]any{"7": "always"}, code: codeCanBypass, bypass: ReleaseBypassCan},
		"by pull request":                    {rules: both, sets: map[string]any{"7": "pull_requests_only"}, code: codeCanBypass, bypass: ReleaseBypassCan},
		"exempt":                             {rules: both, sets: map[string]any{"7": "exempt"}, code: codeCanBypass, bypass: ReleaseBypassCan},
		"not said":                           {rules: both, sets: map[string]any{"7": nil}, bypass: ReleaseBypassUnknown},
		"ruleset refused":                    {rules: both, sets: map[string]any{"7": 403}, bypass: ReleaseBypassUnknown},
		"ruleset not found":                  {rules: both, sets: map[string]any{"7": 404}, bypass: ReleaseBypassUnknown},
		"ruleset unreadable":                 {rules: both, sets: map[string]any{"7": 502}, code: codeRulesUnread},
		"one never, one not said":            {rules: []any{rule("deletion", 7), rule("non_fast_forward", 8)}, sets: map[string]any{"7": "never", "8": nil}, bypass: ReleaseBypassUnknown},
		"one not said, one can":              {rules: []any{rule("deletion", 7), rule("non_fast_forward", 8)}, sets: map[string]any{"7": nil, "8": "always"}, code: codeCanBypass, bypass: ReleaseBypassCan},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newReleaseRig(t)
			g.rules, g.rulesStatus, g.rulesets = tc.rules, tc.status, tc.sets
			// While a release is live, and at the owner's click: the same answer.
			b := g.branch(g.query())
			c := g.check()
			if c.Branch == nil || c.OK != b.OK || c.Code != b.Code || c.Reason != b.Reason || c.Branch.Bypass != b.Bypass || !slices.Equal(c.Branch.Rules, b.Rules) || !slices.IsSorted(b.Rules) {
				t.Fatalf("%+v and %+v", b, c)
			}
			if b.OK != (tc.code == "") || b.Code != tc.code || (b.Reason == "") != b.OK || b.Bypass != tc.bypass || tc.named != "" && !slices.Contains(b.Rules, tc.named) {
				t.Fatalf("%+v", b)
			}
			if b.OK && b.Tip != g.base {
				t.Errorf("tip %s", b.Tip)
			}
			if (g.setsAsked == 0) != tc.unasked {
				t.Errorf("asked for %d rulesets", g.setsAsked)
			}
			g.readOnly(&b, 2)
		})
	}
}

func TestReleaseBranchOnlyWhileAReleaseIsLive(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		state func(*ReleaseState)
		query func(*ReleaseQuery)
		code  string
	}{
		"off":             {state: func(s *ReleaseState) { s.Mode = "off" }, code: codeNotLand},
		"shadow":          {state: func(s *ReleaseState) { s.Mode = "shadow" }, code: codeNotLand},
		"unconfirmed":     {state: func(s *ReleaseState) { s.Confirmed = false }, code: codeNotLand},
		"another setup":   {state: func(s *ReleaseState) { s.Binding = "x" }, code: codeNotConfirmed},
		"stopped":         {state: func(s *ReleaseState) { s.Stopped = true }, code: codeNotLand},
		"no release":      {state: func(s *ReleaseState) { *s = ReleaseState{Mode: s.Mode, Confirmed: true, Binding: s.Binding} }, code: codeStateMismatch},
		"sent already":    {state: func(s *ReleaseState) { s.Phase = "watching" }, code: codeStateMismatch},
		"over":            {state: func(s *ReleaseState) { s.Phase = "closed" }, code: codeStateMismatch},
		"another host's":  {state: func(s *ReleaseState) { s.Host = "second" }, code: codeStateMismatch},
		"another release": {query: func(q *ReleaseQuery) { q.TrainID = relLease }, code: codeStateMismatch},
		"another branch":  {query: func(q *ReleaseQuery) { q.Branch = "next" }, code: codeBadGrant},
		"another repo":    {query: func(q *ReleaseQuery) { q.Repo = "github.com/acme/other" }, code: codeBadGrant},
		"another host":    {query: func(q *ReleaseQuery) { q.Host = "second" }, code: codeBadGrant},
		"too late":        {query: func(q *ReleaseQuery) { q.Expires = time.Now().Add(-time.Second) }, code: codeGrantExpired},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newReleaseRig(t)
			q := g.query()
			if tc.state != nil {
				tc.state(&g.state)
			}
			if tc.query != nil {
				tc.query(&q)
			}
			r := g.branch(q)
			if keys, mints, _ := g.counts(); r.OK || r.Code != tc.code || r.Reason == "" || keys+mints+len(g.jwts) != 0 {
				t.Fatalf("%+v; key read %d times, %d tokens", r, keys, mints)
			}
		})
	}
	for _, phase := range []string{"assembling", "testing", "checking", "triage", "ready", "reserved", "pushing"} {
		g := newReleaseRig(t)
		g.state.Phase = phase
		q := g.query()
		if r := g.branch(q); !r.OK || g.branch(q).Code != codeGrantUsed {
			t.Errorf("%s: %+v", phase, r)
		}
	}
}

// A token is deleted also when GitHub stops answering, and one that stays behind is said.
func TestReleaseBranchTokenIsAlwaysDeleted(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	g.gh.failNext = 2
	if r := g.branch(g.query()); !r.OK || !r.Revoked {
		t.Fatalf("%+v", r)
	}
	g.gh.failNext = 100
	if r := g.branch(g.query()); !r.OK || r.Revoked || !strings.Contains(g.said.String(), "not deleted") {
		t.Fatalf("%+v", r)
	}
	g = newReleaseRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	g.onRules = cancel
	q := g.query()
	r := g.engine.CheckBranch(ctx, SignedReleaseQuery{Query: q, Signature: ed25519.Sign(g.key, q.SigningBytes())})
	if r.OK || r.Code != codeRulesUnread {
		t.Fatalf("%+v", r)
	}
	g.readOnly(&r, 1)
}

// GitHub gives a token that is not what was asked for: it is deleted, by more than one try, also when
// whoever asked is gone, and nothing is done with it.
func TestReleaseWrongTokenIsDeleted(t *testing.T) {
	t.Parallel()
	asks := map[string]func(ctx context.Context, g *releaseRig) (ok bool, code string, revoked bool){
		"push": func(ctx context.Context, g *releaseRig) (bool, string, bool) {
			r := g.engine.Push(ctx, g.sign(g.grant()), bytes.NewReader(g.body()))
			return r.Outcome != ReleaseRefused, r.Code, r.Revoked
		},
		"check": func(ctx context.Context, g *releaseRig) (bool, string, bool) {
			c := ReleaseCheck{Binding: g.cfg.Binding(), ID: relLease, Host: "builder", Repo: relRepo, Expires: g.now().UTC().Add(30 * time.Second)}
			r := g.engine.CheckApp(ctx, SignedReleaseCheck{Check: c, Signature: ed25519.Sign(g.key, c.SigningBytes())})
			return r.OK, r.Code, r.Branch != nil && r.Branch.Revoked
		},
		"branch": func(ctx context.Context, g *releaseRig) (bool, string, bool) {
			q := g.query()
			r := g.engine.CheckBranch(ctx, SignedReleaseQuery{Query: q, Signature: ed25519.Sign(g.key, q.SigningBytes())})
			return r.OK, r.Code, r.Revoked
		},
	}
	for wrong, change := range map[string]func(answer map[string]any){
		"no end":              func(a map[string]any) { delete(a, "expires_at") },
		"unreadable end":      func(a map[string]any) { a["expires_at"] = "soon" },
		"another permission":  func(a map[string]any) { a["permissions"] = map[string]string{"contents": "read", "issues": "read"} },
		"a higher permission": func(a map[string]any) { a["permissions"] = map[string]string{"contents": "admin"} },
		"another repository":  func(a map[string]any) { a["repositories"] = []map[string]string{{"name": "other"}} },
	} {
		for name, ask := range asks {
			t.Run(wrong+", "+name, func(t *testing.T) {
				t.Parallel()
				g := newReleaseRig(t)
				g.onMint, g.gh.failNext = change, 1
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				g.onDelete = cancel // during the first try, which fails
				ok, code, revoked := ask(ctx, g)
				mints, deletes, _ := g.gh.state()
				if ok || code != codeNoToken || !revoked || len(mints) != 1 || deletes != 1 || !g.gh.revoked(mints[0].Token) {
					t.Fatalf("ok %v, %s, revoked %v; %d tokens, %d deleted", ok, code, revoked, len(mints), deletes)
				}
				// The installation, the token and two tries to delete it: the token was used for nothing else.
				if n := g.requests.Load(); n != 4 {
					t.Fatalf("%d requests", n)
				}
			})
		}
	}
	for name, ask := range asks {
		t.Run("stays behind, "+name, func(t *testing.T) {
			t.Parallel()
			g := newReleaseRig(t)
			g.onMint, g.gh.failNext = func(a map[string]any) { delete(a, "expires_at") }, 100
			if ok, code, revoked := ask(t.Context(), g); ok || code != codeNoToken || revoked || !strings.Contains(g.said.String(), "not deleted") {
				t.Fatalf("ok %v, %s, revoked %v", ok, code, revoked)
			}
		})
	}
}

// A push that stops arriving is cut, and the next one goes through.
func TestReleaseStalledPushIsCut(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	if g.engine.c.stallAfter != ReleaseGrantTTL {
		t.Fatalf("a push may stall for %s", g.engine.c.stallAfter)
	}
	g.cfg.stallAfter = 50 * time.Millisecond
	g.start()
	srv := httptest.NewServer(g.engine.Handler())
	defer srv.Close()
	send := func(lease string, body io.Reader) (ReleaseResult, error) {
		grant := g.grant()
		grant.Lease = lease
		header, _ := json.Marshal(g.sign(grant))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1/release/push", body)
		if err != nil {
			return ReleaseResult{}, err
		}
		req.Header.Set(ReleaseGrantHeader, base64.StdEncoding.EncodeToString(header))
		resp, err := srv.Client().Do(req)
		if err != nil {
			return ReleaseResult{}, err
		}
		defer func() { _ = resp.Body.Close() }()
		var r ReleaseResult
		return r, json.NewDecoder(resp.Body).Decode(&r)
	}
	part, stalled := io.Pipe()
	defer func() { _ = stalled.Close() }()
	first := g.body()[:40]
	go func() { _, _ = stalled.Write(first) }()
	r, err := send(relLease, part)
	if err != nil || r.Outcome != ReleaseRefused || r.Code != codePushUnreadable {
		t.Fatalf("%+v %v", r, err)
	}
	if keys, mints, _ := g.counts(); keys+mints != 0 {
		t.Fatal("touched a credential")
	}
	if r, err := send(relLease, bytes.NewReader(g.body())); err != nil || r.Outcome != ReleaseSent || g.main() != g.tip {
		t.Fatalf("the next push: %+v %v", r, err)
	}
}

func TestReleaseBinding(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	one := g.cfg.Binding()
	other := g.cfg
	other.HostKeys = map[string]ed25519.PublicKey{"builder": g.cfg.HostKeys["second"], "second": g.cfg.HostKeys["second"]}
	app := g.cfg
	app.AppID = "42"
	branch := g.cfg
	branch.Branch = "next"
	if one == "" || one != ReleaseBinding(g.cfg.AppID, 1, relRepo, "main", maps.Clone(g.cfg.HostKeys)) ||
		slices.Contains([]string{other.Binding(), app.Binding(), branch.Binding()}, one) {
		t.Fatal("a binding is not of the App, the branch and each host's key")
	}
	g.state.Binding = other.Binding()
	g.refused(g.push(g.sign(g.grant()), g.body()), codeNotConfirmed)
	if keys, _, _ := g.counts(); keys != 0 {
		t.Fatal("read the key")
	}
}

// The engine keeps the hosts' keys as they were given to it, whatever becomes of the caller's.
func TestReleaseHostKeysAreItsOwn(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	clear(g.cfg.HostKeys["builder"])
	delete(g.cfg.HostKeys, "second")
	if g.cfg.Binding() == g.state.Binding || g.engine.c.Binding() != g.state.Binding {
		t.Fatal("the binding follows the caller's keys")
	}
	if r := g.push(g.sign(g.grant()), g.body()); r.Outcome != ReleaseSent || g.main() != g.tip {
		t.Fatalf("%+v", r)
	}
}

func TestReleaseMainMoved(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	body := g.body()
	relGit(t, g.work, "checkout", "-q", "--detach", g.base)
	moved := g.commit("moved", "m")
	relGit(t, g.work, "push", "-q", g.remote, moved+":refs/heads/main")
	r := g.push(g.sign(g.grant()), body)
	if _, _, pushes := g.counts(); r.Outcome != ReleaseRefused || r.Code != codeMoved || pushes != 0 || !r.Revoked || g.main() != moved {
		t.Fatalf("%+v", r)
	}
}

// The branch moves between the look and the send: Git's own compare refuses the push.
func TestReleaseMainMovedDuringTheSend(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	body := g.body()
	relGit(t, g.work, "checkout", "-q", "--detach", g.base)
	moved := g.commit("moved", "m")
	g.onPush = func() bool {
		relGit(t, g.work, "push", "-q", g.remote, moved+":refs/heads/main")
		return false
	}
	// Git speaks of where the ref is, which can also be a push's own doing: that is no decision by name.
	if r := g.push(g.sign(g.grant()), body); r.Outcome != ReleaseUnknown || r.Code != codeUnknown || !r.Revoked || g.main() != moved {
		t.Fatalf("%+v", r)
	}
}

func gitServerError(w http.ResponseWriter) {
	http.Error(w, "upstream-secret-detail", http.StatusBadGateway)
}

// gitAnswers makes GitHub answer a push with text, and not take it.
func gitAnswers(text string) func(*releaseRig) {
	return func(g *releaseRig) {
		g.answer = func(w http.ResponseWriter) { _, _ = io.WriteString(w, text) }
	}
}

// GitHub takes the push in and refuses the ref by a decision it names: that is certain, and its words are not
// passed on.
func TestReleaseRefusedByGitHub(t *testing.T) {
	t.Parallel()
	for name, line := range map[string]string{
		"a hook":                pkt("ng refs/heads/main pre-receive hook declined\n"),
		"no line end":           pkt("ng refs/heads/main pre-receive hook declined"),
		"a protected branch":    pkt("ng refs/heads/main protected branch hook declined\n"),
		"a rule":                pkt("ng refs/heads/main push declined due to repository rule violations\n"),
		"the longest Git sends": longRefusal(65520),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newReleaseRig(t)
			gitAnswers(pkt("unpack ok\n") + line + "0000")(g)
			r := g.push(g.sign(g.grant()), g.body())
			if _, _, pushes := g.counts(); r.Outcome != ReleaseRefused || r.Code != codeGitHubRefused || !r.Revoked || pushes != 1 {
				t.Fatalf("%+v, %d pushes", r, pushes)
			}
		})
	}
}

// longRefusal is a refusal of main in one packet of n bytes, its length included.
func longRefusal(n int) string {
	const text = "ng refs/heads/main refusing to allow a GitHub App to create or update workflow "
	return pkt(text + strings.Repeat("x", n-4-len(text)))
}

func TestReleaseUnknownResult(t *testing.T) {
	t.Parallel()
	unpacked, moved, refused := pkt("unpack ok\n"), pkt("ok refs/heads/main\n"), pkt("ng refs/heads/main hook declined\n")
	for name, change := range map[string]func(*releaseRig){
		"unpack failed, ref moved":   gitAnswers(pkt("unpack index-pack failed\n") + moved + "0000"),
		"unpack failed, ref refused": gitAnswers(pkt("unpack index-pack failed\n") + refused + "0000"),
		"no unpack line":             gitAnswers(moved + "0000"),
		"moved, no end":              gitAnswers(unpacked + moved),
		"refused, no end":            gitAnswers(unpacked + refused),
		"cut in the end":             gitAnswers(unpacked + moved + "00"),
		"cut in the ref":             gitAnswers(unpacked + moved[:12]),
		"nothing":                    gitAnswers(""),
		"another ref":                gitAnswers(unpacked + pkt("ok refs/heads/next\n") + "0000"),
		"another ref refused":        gitAnswers(unpacked + pkt("ng refs/heads/next hook declined\n") + "0000"),
		"a second ref":               gitAnswers(unpacked + moved + pkt("ok refs/heads/next\n") + "0000"),
		"moved, then refused":        gitAnswers(unpacked + moved + refused + "0000"),
		"refused, then moved":        gitAnswers(unpacked + refused + moved + "0000"),
		"moved twice":                gitAnswers(unpacked + moved + moved + "0000"),
		"more after the end":         gitAnswers(unpacked + moved + "0000" + refused),
		"two ends":                   gitAnswers(unpacked + moved + "00000000"),
		"already exists":             gitAnswers(unpacked + pkt("ng refs/heads/main reference already exists\n") + "0000"),
		"a failure":                  gitAnswers(unpacked + pkt("ng refs/heads/main failure\n") + "0000"),
		"a timeout":                  gitAnswers(unpacked + pkt("ng refs/heads/main timeout\n") + "0000"),
		"a lock":                     gitAnswers(unpacked + pkt("ng refs/heads/main failed to update ref\n") + "0000"),
		"a reason nobody knows":      gitAnswers(unpacked + pkt("ng refs/heads/main something else\n") + "0000"),
		"words around a named one":   gitAnswers(unpacked + pkt("ng refs/heads/main timeout after hook declined\n") + "0000"),
		"an empty reason":            gitAnswers(unpacked + pkt("ng refs/heads/main \n") + "0000"),
		"refused without a reason":   gitAnswers(unpacked + pkt("ng refs/heads/main\n") + "0000"),
		"refused as ok":              gitAnswers(unpacked + pkt("ng refs/heads/main ok\n") + "0000"),
		"refused as ok, no line end": gitAnswers(unpacked + pkt("ng refs/heads/main ok") + "0000"),
		"longer than Git sends":      gitAnswers(unpacked + longRefusal(65521) + "0000"),
		"the longest length":         gitAnswers(unpacked + longRefusal(65535) + "0000"),
		"two lines in one":           gitAnswers(unpacked + pkt("ng refs/heads/main hook declined\nok refs/heads/main\n") + "0000"),
		"answer lost":                func(g *releaseRig) { g.drop = true },
		"push lost": func(g *releaseRig) {
			g.onPush = func() bool { panic(http.ErrAbortHandler) }
		},
		"server error":  func(g *releaseRig) { g.answer = gitServerError },
		"no report":     gitAnswers("0000"),
		"half a report": gitAnswers(pkt("unpack ok\n") + "0000"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newReleaseRig(t)
			change(g)
			s, body := g.sign(g.grant()), g.body()
			r := g.push(s, body)
			mints, _, _ := g.gh.state()
			if r.Outcome != ReleaseUnknown || !r.Revoked || len(mints) != 1 || !g.gh.revoked(mints[0].Token) {
				t.Fatalf("%+v", r)
			}
			if r := g.push(s, body); r.Code != codeGrantUsed {
				t.Fatalf("sent again: %+v", r)
			}
			if _, _, pushes := g.counts(); pushes != 1 {
				t.Fatalf("%d pushes", pushes)
			}
		})
	}
}

func TestReleaseRevokesAfterATimeout(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	g.onPush = func() bool { close(started); <-release; return true }
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-started; cancel() }()
	r := g.engine.Push(ctx, g.sign(g.grant()), bytes.NewReader(g.body()))
	if mints, _, _ := g.gh.state(); r.Outcome != ReleaseUnknown || !r.Revoked || !g.gh.revoked(mints[0].Token) {
		t.Fatalf("%+v", r)
	}
}

func TestReleaseRevokeIsTriedAgain(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	g.gh.failNext = 2
	if r := g.push(g.sign(g.grant()), g.body()); r.Outcome != ReleaseSent || !r.Revoked {
		t.Fatalf("%+v", r)
	}
	g = newReleaseRig(t)
	g.gh.failNext = 100
	if r := g.push(g.sign(g.grant()), g.body()); r.Outcome != ReleaseSent || r.Revoked || !strings.Contains(g.said.String(), "not deleted") {
		t.Fatalf("a token left behind is not said: %+v", r)
	}
}

func TestReleaseUnconfigured(t *testing.T) {
	t.Parallel()
	var none *ReleaseEngine
	if r := none.Push(t.Context(), hostclient.SignedTrainGrant{}, strings.NewReader("")); r.Outcome != ReleaseRefused || r.Code != codeNotConfigured {
		t.Fatalf("%+v", r)
	}
	if r := none.CheckApp(t.Context(), SignedReleaseCheck{}); r.OK || r.Code != codeNotConfigured {
		t.Fatalf("%+v", r)
	}
	if r := none.CheckBranch(t.Context(), SignedReleaseQuery{}); r.OK || r.Code != codeNotConfigured {
		t.Fatalf("%+v", r)
	}
	g := newReleaseRig(t)
	for name, change := range map[string]func(*ReleaseConfig){
		"no app":        func(c *ReleaseConfig) { c.AppID = "" },
		"the land app":  func(c *ReleaseConfig) { c.OtherAppID = c.AppID },
		"no repo":       func(c *ReleaseConfig) { c.Repo = "" },
		"elsewhere":     func(c *ReleaseConfig) { c.Repo = "example.com/acme/app" },
		"no branch":     func(c *ReleaseConfig) { c.Branch = "" },
		"odd branch":    func(c *ReleaseConfig) { c.Branch = "main\nrefs/heads/x" },
		"dotted branch": func(c *ReleaseConfig) { c.Branch = "a..b" },
		"no account":    func(c *ReleaseConfig) { c.Account = 0 },
		"no host":       func(c *ReleaseConfig) { c.HostKeys = nil },
		"short host key": func(c *ReleaseConfig) {
			c.HostKeys = map[string]ed25519.PublicKey{"builder": g.cfg.HostKeys["builder"][:8]}
		},
		"nameless host": func(c *ReleaseConfig) { c.HostKeys = map[string]ed25519.PublicKey{"": g.cfg.HostKeys["builder"]} },
		"one key for two hosts": func(c *ReleaseConfig) {
			c.HostKeys = map[string]ed25519.PublicKey{"builder": g.cfg.HostKeys["builder"], "second": bytes.Clone(g.cfg.HostKeys["builder"])}
		},
		"no key reader":     func(c *ReleaseConfig) { c.Key = nil },
		"no state":          func(c *ReleaseConfig) { c.State = nil },
		"plain http API":    func(c *ReleaseConfig) { c.APIURL = "http://api.example.com" },
		"plain http git":    func(c *ReleaseConfig) { c.GitURL = "http://git.example.com" },
		"user in the URL":   func(c *ReleaseConfig) { c.GitURL = "https://someone@example.com" },
		"limit out of hand": func(c *ReleaseConfig) { c.MaxPush = 1 << 40 },
	} {
		c := g.cfg
		change(&c)
		if e, err := NewReleaseEngine(c); err == nil || e != nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if GitHubReleaseKeyRoot == GitHubAppKeyRoot {
		t.Fatal("shares the land App's sealed key")
	}
}

func TestReleaseHandler(t *testing.T) {
	t.Parallel()
	g := newReleaseRig(t)
	h := g.engine.Handler()
	call := func(path, grant string, body []byte) (int, string) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(body))
		if grant != "" {
			req.Header.Set(ReleaseGrantHeader, grant)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		g.mu.Lock()
		defer g.mu.Unlock()
		g.said.WriteString(w.Body.String())
		return w.Code, w.Body.String()
	}
	encode := func(v any) string { b, _ := json.Marshal(v); return base64.StdEncoding.EncodeToString(b) }
	for _, bad := range []string{"", "!", encode(map[string]string{"extra": "x"}), strings.Repeat("A", 9000)} {
		if code, body := call("/v1/release/push", bad, g.body()); code != http.StatusForbidden || !strings.Contains(body, codeBadGrant) {
			t.Fatalf("%d %s", code, body)
		}
	}
	c := ReleaseCheck{Binding: g.cfg.Binding(), ID: relLease, Host: "builder", Repo: relRepo, Expires: time.Now().UTC().Add(30 * time.Second)}
	if code, body := call("/v1/release/check", encode(SignedReleaseCheck{Check: c, Signature: ed25519.Sign(g.key, c.SigningBytes())}), nil); code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("%d %s", code, body)
	}
	q := g.query()
	if code, body := call("/v1/release/branch", encode(SignedReleaseQuery{Query: q, Signature: ed25519.Sign(g.key, q.SigningBytes())}), nil); code != 200 || !strings.Contains(body, `"bypass":"never"`) {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := call("/v1/release/push", encode(g.sign(g.grant())), g.body()); code != 200 || !strings.Contains(body, `"outcome":"sent"`) || g.main() != g.tip {
		t.Fatalf("%d %s", code, body)
	}
	if code, _ := call("/v1/release/other", "", nil); code != http.StatusNotFound {
		t.Fatal(code)
	}
}
