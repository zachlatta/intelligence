package runner

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTrainMissingAuthorities(t *testing.T) {
	t.Parallel()
	for _, h := range []GitHubTrain{{}, {Isolation: plainTrainChecks{}}} {
		if _, _, err := h.Assemble(t.Context(), nil, nil); err == nil {
			t.Fatal("assembly without isolation or issuer")
		}
		if _, err := h.Test(t.Context(), TrainBuild{}); err == nil {
			t.Fatal("checks without isolation or issuer")
		}
		if _, _, err := h.Triage(t.Context(), TrainBuild{}, TrainProof{}); err == nil {
			t.Fatal("triage without isolation or issuer")
		}
	}
}

type plainTrainChecks struct{}

func (plainTrainChecks) Run(ctx context.Context, before func(context.Context) error, dir string, env []string, c GateCheck) (GateOutcome, error) {
	if before != nil {
		if err := before(ctx); err != nil {
			return GateOutcome{}, err
		}
	}
	for _, v := range env {
		if strings.Contains(v, "TOKEN") || strings.Contains(v, "extraHeader") || strings.Contains(v, "synthetic-") {
			return GateOutcome{}, errors.New("credential in check environment")
		}
	}
	return runCheck(ctx, env, dir, c), nil
}

// relayFixture is the public repository's address, which takes no login, and the server's relay, which
// takes a push with the host's key and the signed grant.
type relayFixture struct {
	relay                   TrainRelay
	reads, writes, receives atomic.Int32 // reads are the looks and fetches that reached the server
	private                 atomic.Bool  // the server asks for a login to read
	beforeWrite             func()
	beforeRead              atomic.Pointer[func(n int32)] // the n-th read
}

const (
	fixtureHostKey = "synthetic-host-key"
	fixtureGrant   = "synthetic-signed-grant"
)

// key is the host's own key to the server, asked for as a push starts.
func (f *relayFixture) key(context.Context) (string, error) {
	f.writes.Add(1)
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	return fixtureHostKey, nil
}

func localTrainService(t *testing.T, g *planRig, rules ReleaseRules, mode string) (GitHubTrain, *relayFixture) {
	t.Helper()
	f := new(relayFixture)
	tip := g.remoteMain()
	gitServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		service := r.URL.Query().Get("service")
		if r.Method == http.MethodPost {
			service = filepath.Base(r.URL.Path)
		}
		if service != "git-upload-pack" && service != "git-receive-pack" {
			http.NotFound(w, r)
			return
		}
		if service == "git-upload-pack" {
			if r.Header.Get("Authorization") != "" {
				t.Error("a read sent a login")
			}
			if r.Method == http.MethodGet {
				n := f.reads.Add(1)
				if before := f.beforeRead.Load(); before != nil {
					(*before)(n)
				}
			}
			if mode == "login" || f.private.Load() {
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				http.Error(w, "login required", http.StatusUnauthorized)
				return
			}
			switch mode {
			case "redirect":
				http.Redirect(w, r, "/acme/renamed.git/info/refs?service=git-upload-pack", http.StatusMovedPermanently)
				return
			case "slow":
				<-r.Context().Done()
				return
			}
		} else if !strings.HasPrefix(r.URL.Path, "/relay/git/") {
			t.Error("a push went to the repository itself")
			http.NotFound(w, r)
			return
		} else if len(r.Header.Values("Authorization")) != 1 || r.Header.Get("Authorization") != "Bearer "+fixtureHostKey ||
			len(r.Header.Values(ReleaseGrantHeader)) != 1 || r.Header.Get(ReleaseGrantHeader) != fixtureGrant {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		args := []string{strings.TrimPrefix(service, "git-"), "--stateless-rpc"}
		if r.Method == http.MethodGet {
			args = append(args, "--advertise-refs")
		} else if service == "git-receive-pack" {
			if !r.Close {
				t.Error("write request permitted connection reuse")
			}
			f.receives.Add(1)
		}
		cmd := exec.CommandContext(r.Context(), "git", append(args, g.remote)...)
		cmd.Env = trainCheckEnv()
		cmd.Stdin = r.Body
		data, err := cmd.Output()
		if err != nil {
			http.Error(w, "transport failure", http.StatusInternalServerError)
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
			prefix := "# service=" + service + "\n"
			_, _ = fmt.Fprintf(w, "%04x%s0000", len(prefix)+4, prefix)
			if service == "git-upload-pack" {
				const symref = " HEAD\x00symref=HEAD:refs/heads/main"
				var refs []string // all the server says of its refs, in place of the truth
				switch mode {
				case "malformed":
					data = []byte("{")
				case "detached HEAD":
					refs = []string{tip + " HEAD", tip + " refs/heads/main"}
				case "zero commit":
					refs = []string{strings.Repeat("0", 40) + symref, strings.Repeat("0", 40) + " refs/heads/main"}
				case "large":
					refs = []string{tip + symref, tip + " refs/heads/main"}
					for i := range 20_000 {
						refs = append(refs, fmt.Sprintf("%040x refs/heads/%060d/refs/heads/main", i+1, i))
					}
				}
				if refs != nil {
					data = nil
					for _, ref := range refs {
						data = fmt.Appendf(data, "%04x%s\n", len(ref)+5, ref)
					}
					data = append(data, "0000"...)
				}
			}
		} else {
			w.Header().Set("Content-Type", "application/x-"+service+"-result")
			if mode == "drop" && service == "git-receive-pack" {
				panic(http.ErrAbortHandler)
			}
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(gitServer.Close)
	f.relay = TrainRelay{URL: gitServer.URL + "/relay/git", Key: f.key}
	h := GitHubTrain{Dir: t.TempDir(), Rules: rules, Isolation: plainTrainChecks{},
		Target:  TrainTarget{Account: 1, Repo: "github.com/acme/app", GitHubRepoID: 7, Host: "builder", Branch: "main", Lane: "shared", Version: "v1", Authority: "pin", PolicyDigest: TrainDigest(rules)},
		testGit: gitServer.URL + "/acme/app.git", testCA: filepath.Join(t.TempDir(), "ca.pem")}
	if err := os.Chmod(h.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.testCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gitServer.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return h, f
}

// TestTrainCurrent: the branch is read from the public repository with no login, whether or not the host can
// push. Only the default branch at one full commit is an answer.
func TestTrainCurrent(t *testing.T) {
	t.Parallel()
	for mode, change := range map[string]func(*testing.T, *planRig, *GitHubTrain){
		"green": func(*testing.T, *planRig, *GitHubTrain) {},
		"login around its folder": func(t *testing.T, _ *planRig, h *GitHubTrain) {
			gitT(t, filepath.Dir(h.Dir), "init", "-q")
			gitT(t, filepath.Dir(h.Dir), "config", "http.extraHeader", "Authorization: Basic eDp4")
		},
		"wrong default": func(t *testing.T, g *planRig, _ *GitHubTrain) {
			gitT(t, g.remote, "update-ref", "refs/heads/other", "refs/heads/main")
			gitT(t, g.remote, "symbolic-ref", "HEAD", "refs/heads/other")
		},
		"no branch": func(t *testing.T, g *planRig, _ *GitHubTrain) {
			gitT(t, g.remote, "update-ref", "-d", "refs/heads/main")
		},
		"another HEAD": func(t *testing.T, g *planRig, _ *GitHubTrain) {
			gitT(t, g.remote, "update-ref", "refs/heads/side/HEAD", "refs/heads/main")
		},
		"another policy": func(_ *testing.T, _ *planRig, h *GitHubTrain) { h.Rules.Suite = "true" },
		"login":          func(*testing.T, *planRig, *GitHubTrain) {},
		"redirect":       func(*testing.T, *planRig, *GitHubTrain) {},
		"large":          func(*testing.T, *planRig, *GitHubTrain) {},
		"malformed":      func(*testing.T, *planRig, *GitHubTrain) {},
		"detached HEAD":  func(*testing.T, *planRig, *GitHubTrain) {},
		"zero commit":    func(*testing.T, *planRig, *GitHubTrain) {},
		"slow":           func(*testing.T, *planRig, *GitHubTrain) {},
	} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			g, local := releaseRig(t, "test -f one")
			tip := g.remoteMain()
			h, f := localTrainService(t, g, local.Rules, mode)
			h.Dir = filepath.Join(h.Dir, "releases")
			if err := os.Mkdir(h.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			change(t, g, &h)
			ctx := t.Context()
			if mode == "slow" {
				short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
				defer cancel()
				ctx = short
			}
			got, err := h.Current(ctx)
			switch mode {
			case "green", "login around its folder":
				if err != nil || got != tip {
					t.Fatalf("the branch is at %s: got %q, %v", tip, got, err)
				}
			default:
				if err == nil || got != "" {
					t.Fatalf("accepted %q", got)
				}
			}
			if f.writes.Load() != 0 {
				t.Fatal("asked for a push login to read")
			}
		})
	}
}

// TestTrainReadsSendNoLogin: a login in the release folder, or in the configuration of the copy a fetch goes to,
// is never sent, not even to a server that asks for one: such a repository stays unread.
func TestTrainReadsSendNoLogin(t *testing.T) {
	t.Parallel()
	g, local := releaseRig(t, "true")
	h, f := localTrainService(t, g, local.Rules, "green") // its server fails the test when a read has a login
	base := g.remoteMain()
	if _, err := h.ContainsPush(t.Context(), base); err != nil {
		t.Fatal(err)
	}
	mirror, ask := filepath.Join(h.Dir, "history.git"), filepath.Join(t.TempDir(), "ask")
	if err := os.WriteFile(ask, []byte("#!/bin/sh\necho synthetic\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.Dir, ".netrc"), []byte("machine 127.0.0.1 login reader password synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, h.Dir, "init", "-q")
	for _, dir := range []string{h.Dir, mirror} {
		gitT(t, dir, "config", "http.extraHeader", "Authorization: Basic eDp4")
		gitT(t, dir, "config", "http."+h.remote()+".extraHeader", "Authorization: Basic eDp4")
		gitT(t, dir, "config", "credential.helper", "!echo username=reader; echo password=synthetic")
		gitT(t, dir, "config", "core.askPass", ask)
	}
	tip := g.moveMain("more", map[string]string{"later": "1"})
	if got, err := h.ContainsPush(t.Context(), base); err != nil || got != tip {
		t.Fatalf("a public repository: %q %v", got, err)
	}
	f.private.Store(true)
	reads := f.reads.Load()
	if got, err := h.Current(t.Context()); err == nil || got != "" {
		t.Fatalf("read %q from a repository that wants a login", got)
	}
	if err := h.fetch(t.Context(), mirror, "refs/remotes/origin/main", tip); err == nil {
		t.Fatal("fetched from a repository that wants a login")
	}
	if f.reads.Load() < reads+2 {
		t.Fatal("a read did not reach the server")
	}
	if left, _ := filepath.Glob(filepath.Join(h.Dir, "incoming-*")); len(left) != 0 {
		t.Fatalf("homes stayed: %v", left)
	}
}

// TestTrainNeedsAuthorities: a host that can read still assembles nothing with no isolation, and pushes nothing
// with no relay.
func TestTrainNeedsAuthorities(t *testing.T) {
	t.Parallel()
	g, local := releaseRig(t, "true")
	h, f := localTrainService(t, g, local.Rules, "green")
	open := h
	open.Isolation = nil
	if _, _, err := open.Assemble(t.Context(), []PlanItem{{}}, local.Bundle); err == nil || f.reads.Load() != 0 {
		t.Fatal("started with no isolation")
	}
	g.signed("change", map[string]string{"one": "a"})
	b, _, err := h.Assemble(t.Context(), g.items, local.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	p, err := h.Test(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	id := g.items[0].RunID
	intent := TrainGrant{Target: h.Target, CommandID: id, Lease: id, TrainID: id, Epoch: id, Digest: TrainDigest(b), Base: b.Train.Base, Tip: b.Train.Tip}
	for name, relay := range map[string]TrainRelay{"none": {}, "no key": {URL: f.relay.URL}, "not encrypted": {URL: "http://app.example.com/git", Key: f.key}} {
		if _, err := h.PushExact(t.Context(), intent, 1, b, p, relay, func(context.Context) (TrainGrant, string, error) {
			t.Errorf("%s: claimed a push", name)
			return TrainGrant{}, "", errTrainRead
		}); err == nil {
			t.Errorf("%s: pushed", name)
		}
	}
}

// originChecks looks, before each check, at what the checkout has as origin's branch.
type originChecks struct {
	TrainIsolation
	t    *testing.T
	base string
	runs *atomic.Int32
}

func (i originChecks) Run(ctx context.Context, before func(context.Context) error, dir string, env []string, c GateCheck) (GateOutcome, error) {
	i.runs.Add(1)
	if got := gitT(i.t, dir, "rev-parse", "refs/remotes/origin/main"); got != i.base {
		i.t.Errorf("%s: origin/main is %s, want the train's base %s", c.Name, got, i.base)
	}
	return i.TrainIsolation.Run(ctx, before, dir, env, c)
}

// TestTrainCheckoutOrigin: a check can compare the checkout with origin/main, the train's base, with no network,
// also after the branch moved, and in the checkouts that look for the change that fails.
func TestTrainCheckoutOrigin(t *testing.T) {
	t.Parallel()
	const suite = `test "$(git diff --name-only origin/main...HEAD | grep -c .)" -lt 2`
	g, local := releaseRig(t, suite)
	g.signed("first", map[string]string{"one": "a"})
	g.signed("second", map[string]string{"two": "b"})
	h, _ := localTrainService(t, g, local.Rules, "green")
	b, _, err := h.Assemble(t.Context(), g.items, local.Bundle)
	if err != nil || len(b.Train.Items) != 2 {
		t.Fatalf("assembly: %v, %+v", err, b.Train)
	}
	g.moveMain("later", map[string]string{"later": "1"})
	runs := new(atomic.Int32)
	h.Isolation = originChecks{h.Isolation, t, b.Train.Base, runs}
	p, err := h.Test(t.Context(), b)
	if err != nil || p.Failed != "suite" {
		t.Fatalf("the suite sees both changes: %v, %+v", err, p)
	}
	tested, asked := runs.Load(), 0
	h.Before = func(context.Context) error { asked++; return nil }
	run, code, err := h.Triage(t.Context(), b, p)
	if err != nil || run != g.items[1].RunID || code != "member" {
		t.Fatalf("triage: %q %q %v", run, code, err)
	}
	if runs.Load() != tested+3 || asked != 3 { // the tip, the base and the midpoint
		t.Fatalf("%d checks in triage, and %d questions whether one may start", runs.Load()-tested, asked)
	}
}

func TestGitHubTrainTriageBisect(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		batch    int
		culprit  int // 1-indexed; 0 for none
		suite    string
		wantCode string
		maxProbs int
	}{
		{"single item", 1, 1, "test ! -e item1", "member", 2},
		{"two items first bad", 2, 1, "test ! -e item1", "member", 3},
		{"two items second bad", 2, 2, "test ! -e item2", "member", 3},
		{"six items first bad", DefaultMaxBatch, 1, "test ! -e item1", "member", 5},
		{"six items middle bad", DefaultMaxBatch, 4, "test ! -e item4", "member", 5},
		{"six items last bad", DefaultMaxBatch, DefaultMaxBatch, "test ! -e item6", "member", 5},
		{"base red", 4, 0, "test -e missing", "base", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g, local := releaseRig(t, tc.suite)
			for i := 1; i <= tc.batch; i++ {
				name := "item" + string(rune('0'+i))
				g.signed(name, map[string]string{name: name})
			}
			h, _ := localTrainService(t, g, local.Rules, "green")
			b, _, err := h.Assemble(t.Context(), g.items, local.Bundle)
			if err != nil || len(b.Train.Items) != tc.batch {
				t.Fatalf("assembly: %v %+v", err, b.Train)
			}
			p, err := h.Test(t.Context(), b)
			if err != nil || p.Failed != "suite" {
				t.Fatalf("expected suite failure: %v %+v", err, p)
			}
			probes := 0
			h.Before = func(context.Context) error { probes++; return nil }
			id, code, err := h.Triage(t.Context(), b, p)
			if err != nil {
				t.Fatalf("triage error: %v", err)
			}
			wantID := ""
			if tc.culprit > 0 {
				wantID = g.items[tc.culprit-1].RunID
			}
			if id != wantID || code != tc.wantCode {
				t.Fatalf("got id=%q code=%q, want id=%q code=%q", id, code, wantID, tc.wantCode)
			}
			if probes > tc.maxProbs {
				t.Fatalf("triage ran %d probes for batch=%d, want <= %d (O(log B))", probes, tc.batch, tc.maxProbs)
			}
		})
	}
}

type interruptedTrainChecks struct{}

func (interruptedTrainChecks) Run(context.Context, func(context.Context) error, string, []string, GateCheck) (GateOutcome, error) {
	return GateOutcome{}, errors.New("check interrupted")
}

func TestTrainCheckRetry(t *testing.T) {
	t.Parallel()
	g, local := releaseRig(t, "true")
	g.signed("change", map[string]string{"one": "a"})
	h, issuer := localTrainService(t, g, local.Rules, "green")
	ctx := t.Context()
	b, _, err := h.Assemble(ctx, g.items, local.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	h.Isolation = interruptedTrainChecks{}
	if _, err := h.Test(ctx, b); err == nil {
		t.Fatal("interrupted check accepted")
	}
	h.Isolation = plainTrainChecks{}
	p, err := h.Test(ctx, b)
	if err != nil || !p.Green(b) || issuer.writes.Load() != 0 {
		t.Fatal("retry could not finish the original build", err)
	}
	if _, err := h.Test(ctx, b); err == nil || !h.matches(b, ".proof", []any{b, p}) ||
		!h.clean(ctx, filepath.Join(h.Dir, b.Checkout), b.Train.Tip) {
		t.Fatal("retry replaced a completed checkout")
	}
}

func TestTrainGuardProbe(t *testing.T) {
	t.Parallel()
	hook := filepath.Join(t.TempDir(), "pre-push")
	tip, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		body string
		mode os.FileMode
		ok   bool
	}{
		{"exit 0", 0o500, false},
		{"exit 1", 0o500, false},
		{"read -r src new dst old; [ \"$old\" = '" + base + "' ]", 0o400, false},
		{"read -r src new dst old; [ \"$old\" = '" + base + "' ]", 0o500, true},
	} {
		if err := os.WriteFile(hook, []byte("#!/bin/sh\n"+tc.body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(hook, tc.mode); err != nil {
			t.Fatal(err)
		}
		if probeTrainGuard(t.Context(), hook, tip, "refs/heads/main", base) != tc.ok {
			t.Fatal("unexpected guard verdict", tc)
		}
		if err := os.Chmod(hook, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTrainHTTPSDelivery(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"green", "drop", "moved", "deleted", "refusal", "changed proof", "lost checkout", "dirty", "wrong rules", "damaged receipt", "two headers"} {
		t.Run(mode, func(t *testing.T) {
			g, local := releaseRig(t, "test -f one")
			g.signed("change", map[string]string{"one": "a"})
			h, f := localTrainService(t, g, local.Rules, mode)
			ctx := t.Context()
			b, plan, err := h.Assemble(ctx, g.items, local.Bundle)
			if err != nil || len(plan.Trains) != 1 || !trainHash.MatchString(b.Checkout) {
				t.Fatalf("assembly: %v %v", err, plan)
			}
			p, err := h.Test(ctx, b)
			if err != nil || !p.Green(b) {
				t.Fatalf("proof: %v %v", err, p)
			}
			if f.writes.Load() != 0 {
				t.Fatal("asked for the key before the push")
			}
			intent := TrainGrant{Target: h.Target, CommandID: g.items[0].RunID, Lease: g.items[0].Bundle, TrainID: g.items[0].RunID, Epoch: g.items[0].Bundle, Digest: TrainDigest(b), Base: b.Train.Base, Tip: b.Train.Tip}
			claims := 0
			claim := func(context.Context) (TrainGrant, string, error) {
				claims++
				if mode == "refusal" {
					return TrainGrant{}, "", errTrainRead
				}
				got := intent
				got.Expires = time.Now().Add(30 * time.Second)
				if mode == "two headers" {
					return got, fixtureGrant + "\nX-Other: 1", nil
				}
				return got, fixtureGrant, nil
			}
			if _, err := h.PushExact(ctx, intent, 2, b, p, f.relay, claim); err == nil || claims != 0 {
				t.Fatal("replayed without receipt")
			}
			path := filepath.Join(h.Dir, b.Checkout)
			switch mode {
			case "changed proof":
				p.Outcomes[0].Run = "false"
			case "wrong rules":
				b.Rules.Lane = "other"
			case "dirty":
				if err := os.WriteFile(filepath.Join(path, "other"), []byte("changed"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "lost checkout":
				if err := os.Rename(path, path+".missing"); err != nil {
					t.Fatal(err)
				}
			case "moved":
				old := gitT(t, g.remote, "rev-parse", "HEAD^")
				f.beforeWrite = func() { gitT(t, g.remote, "update-ref", "refs/heads/main", old) }
			case "deleted":
				f.beforeWrite = func() { gitT(t, g.remote, "update-ref", "-d", "refs/heads/main") }
			}
			hooks := filepath.Join(h.local().repo(), "hooks")
			if err := os.MkdirAll(hooks, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(hooks, "pre-push"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			gitT(t, h.local().repo(), "tag", "unrelated", b.Train.Tip)
			receipt, err := h.PushExact(ctx, intent, 1, b, p, f.relay, claim)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "green", "drop", "damaged receipt":
				want := "sent"
				if mode == "drop" {
					want = "unknown"
				}
				if receipt.Result != want || f.receives.Load() != 1 || g.remoteMain() != intent.Tip || gitT(t, g.remote, "tag") != "" {
					t.Fatalf("send result %s, receive calls %d", receipt.Result, f.receives.Load())
				}
			case "moved", "deleted":
				if f.receives.Load() != 0 || receipt.Result == "sent" {
					t.Fatal("guard accepted a changed ref")
				}
			case "two headers":
				if f.receives.Load() != 0 || receipt.Result != "unsent" {
					t.Fatal("sent a grant that is not one header")
				}
			default:
				if f.writes.Load() != 0 || f.receives.Load() != 0 || g.remoteMain() != intent.Base {
					t.Fatal("write without a valid approval")
				}
			}
			if mode == "damaged receipt" {
				if err := os.WriteFile(filepath.Join(h.Dir, "send-"+intent.Lease), []byte("broken"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			again, err := h.PushExact(ctx, intent, 2, b, p, f.relay, claim)
			if (mode == "damaged receipt") != (err != nil) || err == nil && again != receipt || claims > 1 || f.writes.Load() > 1 || f.receives.Load() > 1 {
				t.Fatal("unsafe redelivery")
			}
			if err := filepath.WalkDir(h.Dir, func(path string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				data, err := os.ReadFile(path)
				if strings.Contains(string(data), fixtureHostKey) || strings.Contains(string(data), fixtureGrant) {
					t.Error("credential persisted")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTrainIntermediateTip(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, "")
	base := g.remoteMain()
	middle := g.commit(g.clone, "first", map[string]string{"one": "1"})
	head := g.commit(g.clone, "second", map[string]string{"two": "2"})
	h := TrainHost{Remote: g.clone}
	if h.ExcludesPush(t.Context(), base, head, middle) {
		t.Fatal("an intermediate tip still accepts the reserved push")
	}
}

// TestTrainHistoryMirror: what a push left on the branch is read from a copy of the branch's history that
// stays on the host: the whole history comes once, later commits as they are added, and nothing when the
// branch did not move. A first copy that outlasts one question goes on, and answers the next.
func TestTrainHistoryMirror(t *testing.T) {
	t.Parallel()
	g, local := releaseRig(t, "true")
	h, issuer := localTrainService(t, g, local.Rules, "green")
	ctx := t.Context()
	base := g.remoteMain()
	other := strings.Repeat("a", 40)
	mirror := filepath.Join(h.Dir, "history.git")

	late, cancel := context.WithCancel(ctx)
	stop := func(n int32) {
		if n == 2 { // the first fetch, after the look at the branch
			cancel()
		}
	}
	issuer.beforeRead.Store(&stop)
	if _, ok, err := h.ExcludesPush(late, base, other); err == nil || ok {
		t.Fatal("answered without the history")
	}
	issuer.beforeRead.Store(nil)
	h.historyIdle(t)

	reads := issuer.reads.Load()
	tip := g.moveMain("more", map[string]string{"later": "1"})
	if got, ok, err := h.ExcludesPush(ctx, base, other); err != nil || !ok || got != tip {
		t.Fatalf("a commit nobody pushed: %q %v %v", got, ok, err)
	}
	if n := issuer.reads.Load() - reads; n != 2 {
		t.Fatalf("%d requests for a look and one fetch", n)
	}
	reads = issuer.reads.Load()
	if head, err := h.ContainsPush(ctx, base); err != nil || head != tip {
		t.Fatalf("a commit of the branch: %q %v", head, err)
	}
	if head, err := h.ContainsPush(ctx, other); !errors.Is(err, ErrTrainMismatch) || head != tip {
		t.Fatalf("a commit nobody pushed is in the history: %q %v", head, err)
	}
	if n := issuer.reads.Load() - reads; n != 2 {
		t.Fatalf("fetched a branch that did not move: %d requests", n)
	}
	if _, ok, _ := h.ExcludesPush(ctx, base, tip); ok {
		t.Fatal("excluded a push that landed")
	}
	if _, err := os.Stat(mirror); err != nil {
		t.Fatal("no copy stayed", err)
	}
	if left, _ := filepath.Glob(filepath.Join(h.Dir, "history-*")); len(left) != 0 {
		t.Fatalf("copies made for one question stayed: %v", left)
	}
	// A rewound branch is never proof of anything.
	gitT(t, g.remote, "update-ref", "refs/heads/main", base)
	if _, err := h.ContainsPush(ctx, tip); err == nil || errors.Is(err, ErrTrainMismatch) {
		t.Fatalf("a rewound branch answered: %v", err)
	}
	// A damaged copy is made again.
	gitT(t, g.remote, "update-ref", "refs/heads/main", tip)
	if err := os.Remove(filepath.Join(mirror, "HEAD")); err != nil {
		t.Fatal(err)
	}
	_, _ = h.ContainsPush(ctx, base)
	if head, err := h.ContainsPush(ctx, base); err != nil || head != tip {
		t.Fatalf("a damaged copy stayed: %q %v", head, err)
	}
}

// historyIdle waits until no fetch of the history goes on.
func (h GitHubTrain) historyIdle(t *testing.T) {
	t.Helper()
	unlock, err := lockFile(t.Context(), filepath.Join(h.Dir, "history.lock"))
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}
