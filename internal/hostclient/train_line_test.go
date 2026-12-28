package hostclient

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// lineChecks passes every check but the suite, for which it gives err.
type lineChecks struct{ err error }

func (l lineChecks) Run(ctx context.Context, before func(context.Context) error, _ string, _ []string, c runner.GateCheck) (runner.GateOutcome, error) {
	if before != nil {
		if err := before(ctx); err != nil {
			return runner.GateOutcome{}, err
		}
	}
	if c.Name == "suite" {
		return runner.GateOutcome{}, l.err
	}
	return runner.GateOutcome{Name: c.Name, Run: c.Run, Result: runner.GatePass, Required: c.Required}, nil
}

// TestTrainLineReachesTheServer: a host whose test line did not move says so from the check runner up to
// the command's result, for a test and for a triage. Any other error of the runner stays an error.
func TestTrainLineReachesTheServer(t *testing.T) {
	t.Parallel()
	const run, repo = "00000000-0000-4000-8000-000000000001", "github.com/acme/app"
	rules := runner.ReleaseRules{Branch: "main", Lane: "shared", Watch: "2m", MigrationOrder: "timestamp", Migrations: []string{"schema/"},
		Schema: []string{"models/"}, Ancestors: []string{}, Conditional: map[string]string{}, CI: []string{"checks"}, Preflight: "true",
		Suite: "make test", Docker: "true docker", Compatibility: "true", Health: "app", BotStart: "any", Post: []string{"smoke"}}
	seed, dir := t.TempDir(), t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(path string, body []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	worktreeGit(t, seed, "init", "-q", "-b", "main")
	worktreeGit(t, seed, "config", "user.name", "Builder")
	worktreeGit(t, seed, "config", "user.email", "builder@example.com")
	commit := func(name string) string {
		t.Helper()
		write(filepath.Join(seed, name), []byte(name))
		worktreeGit(t, seed, "add", ".")
		worktreeGit(t, seed, "commit", "-qm", name)
		return worktreeGit(t, seed, "rev-parse", "HEAD")
	}
	write(filepath.Join(seed, runner.ReleaseFile), policy)
	write(filepath.Join(seed, runner.QueueFile), []byte("mode land\n"))
	base, tip := commit("base"), commit("change")

	// What an assembly leaves on the host: its copy of the repository, named after it, and the receipts.
	sum := sha256.Sum256([]byte(repo))
	worktreeGit(t, seed, "clone", "-q", "--bare", seed, filepath.Join(dir, fmt.Sprintf("%x.git", sum[:8])))
	check := func(name, command string) runner.GateCheck {
		return runner.GateCheck{Name: name, Run: command, Timeout: time.Hour, Required: true}
	}
	b := runner.TrainBuild{Host: "builder", Remote: repo, Checkout: strings.Repeat("a", 64), Rules: rules,
		Checks: []runner.GateCheck{check("preflight", "true"), check("suite", "make test"), check("docker", "true docker")},
		Post:   []string{"bot:any", "ci:checks", "health:app", "post:smoke"},
		Train: runner.PlannedTrain{Base: base, Tip: tip, Items: []runner.PlanOutcome{
			{RunID: run, Sha: tip, State: runner.PlanTrain, Base: base, Tip: tip, Commits: 1}}}}
	p := runner.TrainProof{Head: tip, Base: base, Checkout: b.Checkout, Host: b.Host, Failed: "suite", Outcomes: []runner.GateOutcome{
		{Name: "preflight", Run: "true", Result: runner.GatePass}, {Name: "suite", Run: "make test", Result: runner.GateFail, ExitCode: 1}}}
	write(filepath.Join(dir, b.Checkout+".build"), []byte(runner.TrainDigest(b)))
	write(filepath.Join(dir, b.Checkout+".proof"), []byte(runner.TrainDigest([]any{b, p})))

	target := runner.TrainTarget{Account: 1, GitHubRepoID: 7, Repo: repo, Host: "builder", Branch: "main", Lane: "shared", Version: "v1",
		Authority: "pin", PolicyDigest: runner.TrainDigest(rules)}
	// The server's word before each check of a triage, over TLS and with the host's own key.
	triage := TrainArgs{Op: "triage", Target: target, Build: &b, Proof: &p}
	steps, allowed := 0, true
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		steps++
		var claim TrainClaim
		body, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(body, &claim) != nil || claim != (TrainClaim{Digest: triage.Digest()}) ||
			r.Method != http.MethodPost || r.URL.Path != "/api/queue/releases/"+run+"/step" || r.Header.Get("Authorization") != "Bearer a-host-key" {
			t.Errorf("the host asked %s %s with %s", r.Method, r.URL.Path, body)
		}
		if !allowed {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(TrainStep{OK: true})
	}))
	defer srv.Close()
	service := func(checks runner.TrainIsolation) *TrainService {
		return &TrainService{Git: &runner.GitHubTrain{Target: target, Dir: dir, Rules: rules, Isolation: checks}, Server: srv.URL,
			Key: func(context.Context) (string, error) { return "a-host-key", nil }, testTLS: srv.Client().Transport.(*http.Transport).TLSClientConfig}
	}
	for _, tc := range []struct {
		err            error
		tested, triage string
	}{
		{fmt.Errorf("the suite: %w", runner.ErrTrainLine), "line", "line"},
		{runner.ErrTrainLine, "line", "line"},
		{errors.New("the check runner broke"), "", ""},
	} {
		s := service(lineChecks{tc.err})
		if err := s.Git.CheckRange(t.Context(), b); err != nil {
			t.Fatalf("the fixture is no release: %v", err)
		}
		for _, step := range []struct {
			arg  TrainArgs
			want string
		}{
			{TrainArgs{Op: "test", Target: target, Build: &b}, tc.tested},
			{triage, tc.triage},
		} {
			steps = 0
			r, err := s.ExecuteTrain(t.Context(), Command{ID: run}, step.arg)
			if want := map[string]int{"triage": 1}[step.arg.Op]; steps != want { // the first check already ends it
				t.Errorf("%s asked the server %d times, want %d", step.arg.Op, steps, want)
			}
			if r.Failure != step.want || (err == nil) != (step.want != "") || r.Proof != nil || r.Triage != nil {
				t.Errorf("%s with %v: %+v, %v", step.arg.Op, tc.err, r, err)
			}
		}
	}

	allowed, steps = false, 0
	if r, err := service(noChecks{t}).ExecuteTrain(t.Context(), Command{ID: run}, triage); err == nil || r.Failure != "" || r.Triage != nil || steps != 1 {
		t.Errorf("a triage that the server does not allow: %+v, %v, asked %d times", r, err, steps)
	}
}

// noChecks fails the test when a check starts.
type noChecks struct{ t *testing.T }

func (n noChecks) Run(ctx context.Context, before func(context.Context) error, _ string, _ []string, c runner.GateCheck) (runner.GateOutcome, error) {
	if before != nil {
		if err := before(ctx); err != nil {
			return runner.GateOutcome{}, err
		}
	}
	n.t.Errorf("%s started without the server's word", c.Name)
	return runner.GateOutcome{}, errors.New("not allowed")
}
