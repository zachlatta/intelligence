package hostclient

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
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

func (l lineChecks) Run(_ context.Context, _ string, _ []string, c runner.GateCheck) (runner.GateOutcome, error) {
	if c.Name == "suite" {
		return runner.GateOutcome{}, l.err
	}
	return runner.GateOutcome{Name: c.Name, Run: c.Run, Result: runner.GatePass, Required: c.Required}, nil
}

type noPush struct{}

func (noPush) Push(context.Context, runner.TrainGrant) (*runner.TrainSecret, error) {
	return nil, errors.New("not in this test")
}

// TestTrainLineReachesTheServer: a host whose test line did not move says so from the check runner up to
// the command's result, for a test and for a triage. Any other error of the runner stays an error.
func TestTrainLineReachesTheServer(t *testing.T) {
	t.Parallel()
	const run, repo = "00000000-0000-4000-8000-000000000001", "github.com/acme/app"
	rules := runner.ReleaseRules{Branch: "main", Lane: "shared", Watch: "2m", MigrationOrder: "timestamp", Migrations: []string{"schema/"},
		Schema: []string{"models/"}, Ancestors: []string{}, Conditional: map[string]string{}, CI: []string{"checks"}, Preflight: "true",
		Suite: "make test", Docker: "true", Compatibility: "true", Health: "app", BotStart: "any", Post: []string{"smoke"}}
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
		Checks: []runner.GateCheck{check("preflight", "true"), check("suite", "make test"), check("docker", "true")},
		Post:   []string{"bot:any", "ci:checks", "health:app", "post:smoke"},
		Train: runner.PlannedTrain{Base: base, Tip: tip, Items: []runner.PlanOutcome{
			{RunID: run, Sha: tip, State: runner.PlanTrain, Base: base, Tip: tip, Commits: 1}}}}
	p := runner.TrainProof{Head: tip, Base: base, Checkout: b.Checkout, Host: b.Host, Failed: "suite", Outcomes: []runner.GateOutcome{
		{Name: "preflight", Run: "true", Result: runner.GatePass}, {Name: "suite", Run: "make test", Result: runner.GateFail, ExitCode: 1}}}
	write(filepath.Join(dir, b.Checkout+".build"), []byte(runner.TrainDigest(b)))
	write(filepath.Join(dir, b.Checkout+".proof"), []byte(runner.TrainDigest([]any{b, p})))

	// The server lets each check of a triage start.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"ok":true}`)) }))
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	target := runner.TrainTarget{Account: 1, GitHubRepoID: 7, Repo: repo, Host: "builder", Branch: "main", Lane: "shared", Version: "v1",
		Authority: "pin", PolicyDigest: runner.TrainDigest(rules)}
	for _, tc := range []struct {
		err            error
		tested, triage string
	}{
		{fmt.Errorf("the suite: %w", runner.ErrTrainLine), "line", "line"},
		{runner.ErrTrainLine, "line", "line"},
		{errors.New("the check runner broke"), "", ""},
	} {
		s := &TrainService{Server: srv.URL, Key: func(context.Context) (string, error) { return "key", nil }, testTLS: &tls.Config{RootCAs: roots},
			Git: &runner.GitHubTrain{Target: target, Dir: dir, Identity: "writer", Rules: rules, Credentials: noPush{}, Isolation: lineChecks{tc.err}}}
		if err := s.Git.CheckRange(t.Context(), b); err != nil {
			t.Fatalf("the fixture is no release: %v", err)
		}
		for _, step := range []struct {
			arg  TrainArgs
			want string
		}{
			{TrainArgs{Op: "test", Target: target, Build: &b}, tc.tested},
			{TrainArgs{Op: "triage", Target: target, Build: &b, Proof: &p}, tc.triage},
		} {
			r, err := s.ExecuteTrain(t.Context(), Command{ID: run}, step.arg)
			if r.Failure != step.want || (err == nil) != (step.want != "") || r.Proof != nil || r.Triage != nil {
				t.Errorf("%s with %v: %+v, %v", step.arg.Op, tc.err, r, err)
			}
		}
	}
}
