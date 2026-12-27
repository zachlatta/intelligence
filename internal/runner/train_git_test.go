package runner

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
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

func (plainTrainChecks) Run(ctx context.Context, dir string, env []string, c GateCheck) (GateOutcome, error) {
	for _, v := range env {
		if strings.Contains(v, "TOKEN") || strings.Contains(v, "extraHeader") || strings.Contains(v, "synthetic-") {
			return GateOutcome{}, errors.New("credential in check environment")
		}
	}
	return runCheck(ctx, env, dir, c), nil
}

type fixtureIssuer struct {
	reads, writes, receives atomic.Int32
	beforeWrite             func()
	beforeRead              func(n int32) // the n-th read login
}

func (f *fixtureIssuer) Read(_ context.Context, t TrainTarget) (*TrainSecret, error) {
	if n := f.reads.Add(1); f.beforeRead != nil {
		f.beforeRead(n)
	}
	return &TrainSecret{Target: t, Identity: "reader", Scope: "read", Token: []byte("synthetic-read"), Expires: time.Now().Add(time.Minute)}, nil
}

func (f *fixtureIssuer) Push(_ context.Context, g TrainGrant) (*TrainSecret, error) {
	f.writes.Add(1)
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	return &TrainSecret{Target: g.Target, Identity: "writer", Scope: "write", Token: []byte("synthetic-write"), Expires: time.Now().Add(time.Minute)}, nil
}

func localTrainService(t *testing.T, g *planRig, rules ReleaseRules, mode string) (GitHubTrain, *fixtureIssuer) {
	t.Helper()
	f := new(fixtureIssuer)
	gitServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		service := r.URL.Query().Get("service")
		if r.Method == http.MethodPost {
			service = filepath.Base(r.URL.Path)
		}
		if service != "git-upload-pack" && service != "git-receive-pack" {
			http.NotFound(w, r)
			return
		}
		_, token, ok := r.BasicAuth()
		if !ok || service == "git-upload-pack" && token != "synthetic-read" || service == "git-receive-pack" && token != "synthetic-write" {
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
		} else {
			w.Header().Set("Content-Type", "application/x-"+service+"-result")
			if mode == "drop" && service == "git-receive-pack" {
				panic(http.ErrAbortHandler)
			}
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(gitServer.Close)
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-read" || mode == "deny" {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		switch mode {
		case "redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		case "large":
			_, _ = io.WriteString(w, strings.Repeat(" ", 1<<20+1))
			return
		case "malformed":
			_, _ = io.WriteString(w, "{")
			return
		case "slow":
			<-r.Context().Done()
			return
		}
		switch r.URL.Path {
		case "/repos/acme/app":
			branch := "main"
			if mode == "wrong default" {
				branch = "other"
			}
			_, _ = fmt.Fprintf(w, `{"id":7,"full_name":"Acme/App","default_branch":%q}`, branch)
		case "/repos/acme/app/branches/main":
			c := exec.CommandContext(r.Context(), "git", "rev-parse", "HEAD")
			c.Dir, c.Env = g.remote, trainCheckEnv()
			out, err := c.Output()
			if err != nil {
				http.Error(w, "missing", http.StatusNotFound)
				return
			}
			_, _ = fmt.Fprintf(w, `{"name":"main","protected":true,"commit":{"sha":%q}}`, strings.TrimSpace(string(out)))
		case "/repos/acme/app/branches/main/protection":
			if mode == "missing" {
				_, _ = io.WriteString(w, "{}")
				return
			}
			_, _ = fmt.Fprintf(w, `{"enforce_admins":{"enabled":true},"allow_force_pushes":{"enabled":%t},"allow_deletions":{"enabled":false}}`, mode == "weak")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	h := GitHubTrain{Dir: t.TempDir(), Rules: rules, Credentials: f, Isolation: plainTrainChecks{}, ReadIdentity: "reader", Identity: "writer",
		Target:  TrainTarget{Account: 1, Repo: "github.com/acme/app", GitHubRepoID: 7, Host: "builder", Branch: "main", Lane: "shared", Version: "v1", Authority: "pin", PolicyDigest: TrainDigest(rules)},
		testAPI: api.URL, testGit: gitServer.URL + "/acme/app.git", testRoots: x509.NewCertPool(), testCA: filepath.Join(t.TempDir(), "ca.pem")}
	h.testRoots.AddCert(api.Certificate())
	if err := os.Chmod(h.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.testCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gitServer.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return h, f
}

func TestTrainProtectionEvidence(t *testing.T) {
	t.Parallel()
	g, local := releaseRig(t, "true")
	for _, mode := range []string{"wrong default", "wrong repo", "weak", "missing", "redirect", "deny", "large", "malformed", "slow", "no isolation", "no issuer"} {
		t.Run(mode, func(t *testing.T) {
			h, f := localTrainService(t, g, local.Rules, mode)
			ctx := t.Context()
			switch mode {
			case "wrong repo":
				h.Target.GitHubRepoID++
			case "no isolation", "no issuer":
				if mode == "no isolation" {
					h.Isolation = nil
				} else {
					h.Credentials = nil
				}
				if _, _, err := h.Assemble(ctx, []PlanItem{{}}, local.Bundle); err == nil || f.reads.Load() != 0 {
					t.Fatal("started with missing authority")
				}
				return
			case "slow":
				short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
				ctx = short
			}
			if _, err := h.Current(ctx); err == nil || f.writes.Load() != 0 {
				t.Fatal("accepted incomplete evidence")
			}
		})
	}
}

type interruptedTrainChecks struct{}

func (interruptedTrainChecks) Run(context.Context, string, []string, GateCheck) (GateOutcome, error) {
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
	for _, mode := range []string{"green", "drop", "moved", "deleted", "refusal", "changed proof", "lost checkout", "dirty", "wrong rules", "damaged receipt"} {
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
				t.Fatal("early write credential")
			}
			intent := TrainGrant{Target: h.Target, CommandID: g.items[0].RunID, Lease: g.items[0].Bundle, TrainID: g.items[0].RunID, Epoch: g.items[0].Bundle, Digest: TrainDigest(b), Base: b.Train.Base, Tip: b.Train.Tip}
			claims := 0
			claim := func(context.Context) (TrainGrant, error) {
				claims++
				if mode == "refusal" {
					return TrainGrant{}, errTrainRead
				}
				got := intent
				got.Expires = time.Now().Add(30 * time.Second)
				return got, nil
			}
			if _, err := h.PushExact(ctx, intent, 2, b, p, claim); err == nil || claims != 0 {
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
			receipt, err := h.PushExact(ctx, intent, 1, b, p, claim)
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
			again, err := h.PushExact(ctx, intent, 2, b, p, claim)
			if (mode == "damaged receipt") != (err != nil) || err == nil && again != receipt || claims > 1 || f.writes.Load() > 1 || f.receives.Load() > 1 {
				t.Fatal("unsafe redelivery")
			}
			if err := filepath.WalkDir(h.Dir, func(path string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				data, err := os.ReadFile(path)
				for _, scope := range []string{"read", "write"} {
					token := "synthetic-" + scope
					if strings.Contains(string(data), token) || strings.Contains(string(data), base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))) {
						t.Error("credential persisted")
					}
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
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
	issuer.beforeRead = func(n int32) {
		if n == 2 { // the first fetch, after the look at the branch
			cancel()
		}
	}
	if _, ok, err := h.ExcludesPush(late, base, other); err == nil || ok {
		t.Fatal("answered without the history")
	}
	issuer.beforeRead = nil
	h.historyIdle(t)

	reads := issuer.reads.Load()
	tip := g.moveMain("more", map[string]string{"later": "1"})
	if got, ok, err := h.ExcludesPush(ctx, base, other); err != nil || !ok || got != tip {
		t.Fatalf("a commit nobody pushed: %q %v %v", got, ok, err)
	}
	if n := issuer.reads.Load() - reads; n != 2 {
		t.Fatalf("%d logins for a look and one fetch", n)
	}
	reads = issuer.reads.Load()
	if head, err := h.ContainsPush(ctx, base); err != nil || head != tip {
		t.Fatalf("a commit of the branch: %q %v", head, err)
	}
	if head, err := h.ContainsPush(ctx, other); !errors.Is(err, ErrTrainMismatch) || head != tip {
		t.Fatalf("a commit nobody pushed is in the history: %q %v", head, err)
	}
	if n := issuer.reads.Load() - reads; n != 2 {
		t.Fatalf("fetched a branch that did not move: %d logins", n)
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
