package workflow

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
)

// A service move (the land service sending a run back) may follow another run's land move, whose
// context carries that run's HEAD, agents and calling agent: none of them is this run's.
func TestServiceMoveDropsTheCallersReport(t *testing.T) {
	t.Parallel()
	ctx := WithRunnerReport(context.Background(), RunnerReport{Head: "0123456789012345678901234567890123456789",
		Agents: []runner.RunAgent{{ID: "other-runs-agent"}}, HasAgents: true})
	ctx = withServiceMove(WithCallerAgentID(ctx, "other-runs-orchestrator"))
	if !serviceMoveFrom(ctx) {
		t.Fatal("not a service move")
	}
	if rep := runnerReportFrom(ctx); rep.Head != "" || rep.HasAgents || len(rep.Agents) != 0 {
		t.Errorf("the service move kept the caller's report: %+v", rep)
	}
	if id := callerAgentIDFrom(ctx); id != "" {
		t.Errorf("the service move kept the calling agent %q", id)
	}
}

func TestLandRepoKey(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://github.com/Acme/App":      "github.com/acme/app",
		"https://github.com/acme/app.git":  "github.com/acme/app",
		"https://GitHub.com/acme/my.lib/":  "github.com/acme/my.lib",
		"file:///srv/git/App.git":          "local/",
		"https://github.com/acme/app/tree": "",
		"ssh://github.com/acme/app":        "",
		"https://github.com/a_b/app":       "",
	} {
		got, err := landRepoKey(in)
		switch {
		case want == "" && err == nil:
			t.Errorf("%s: got %q, want a refusal", in, got)
		case want == "local/":
			if err != nil || len(got) != len("local/")+12+len("/app") || got[:6] != "local/" || got[len(got)-4:] != "/app" {
				t.Errorf("%s: got %q (%v)", in, got, err)
			}
		case want != "" && (err != nil || got != want):
			t.Errorf("%s: got %q (%v), want %q", in, got, err, want)
		}
	}
	a, _ := landRepoKey("file:///srv/a/app.git")
	b, _ := landRepoKey("file:///srv/b/app.git")
	if a == b {
		t.Errorf("two file repositories share the key %q", a)
	}
}

// The host's counts of what lies past the base branch are about its HEAD: without a HEAD (or with
// a malformed one, or a negative count) the delivery check is told nothing.
func TestRunnerReportDeliveryNeedsAHead(t *testing.T) {
	t.Parallel()
	head := "0123456789012345678901234567890123456789"
	for _, c := range []struct {
		rep  RunnerReport
		want bool
	}{
		{RunnerReport{Head: head, HasDelivery: true}, true},
		{RunnerReport{Head: head, Ahead: 3, Uncommitted: 1, HasDelivery: true}, true},
		{RunnerReport{HasDelivery: true}, false},
		{RunnerReport{Head: "HEAD", HasDelivery: true}, false},
		{RunnerReport{Head: head, Ahead: -1, HasDelivery: true}, false},
		{RunnerReport{Head: head, Uncommitted: -1, HasDelivery: true}, false},
	} {
		got := runnerReportFrom(WithRunnerReport(context.Background(), c.rep))
		if got.HasDelivery != c.want || (c.want && (got.Ahead != c.rep.Ahead || got.Uncommitted != c.rep.Uncommitted)) {
			t.Errorf("%+v: got %+v", c.rep, got)
		}
	}
}

// Any step of a V1 workflow up to its land may have the suite run, whatever a saved workflow calls it:
// each says how to record the pass that the land takes. A V2 run's gates and land service run the checks.
func TestLandChecksRuleIsForV1(t *testing.T) {
	t.Parallel()
	saved := Definition{Trigger: Starting.Trigger, Project: Starting.Project, Orchestrator: Starting.Orchestrator, Steps: []Step{
		{ID: "write-it", Kind: KindStep, Title: "Write it", Instructions: "Build."},
		{ID: "green", Kind: KindGate, Title: "Rebased and green", Instructions: "Rebase and run the full suite."},
		{ID: "approve", Kind: KindSignoff, Title: "Approve", Instructions: "Ask."},
		{ID: LandStepID, Kind: KindStep, Title: "Land", Instructions: "Land it."},
		{ID: "after", Kind: KindStep, Title: "Tell people", Instructions: "Tell them."},
	}}
	noLand := saved
	noLand.Steps = saved.Steps[:3]
	for name, tt := range map[string]struct {
		def  Definition
		told []string
	}{
		"starting": {Starting, []string{"build", "meets", "fit", "main", "signoff", "public", "land"}},
		"saved":    {saved, []string{"write-it", "green", "approve", "land"}},
		"no land":  {noLand, nil},
	} {
		for _, runtime := range []string{"", RuntimeContainer} {
			d, want := tt.def, tt.told
			d.Runtime = runtime
			if d.IsV2() {
				want = nil
			}
			var got []string
			for i, s := range d.Steps {
				if strings.Contains(mustStepMessage(t, d, i, Vars{Run: "r"}), LandChecksRule) {
					got = append(got, s.ID)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s, runtime %q: steps %v are told, want %v", name, runtime, got, want)
			}
		}
	}
	for _, say := range []string{"intelligence workflow checks", "Pass this rule to the worker or checker"} {
		if !strings.Contains(LandChecksRule, say) {
			t.Errorf("the rule does not say %q", say)
		}
	}
}

// What an agent reads before it lands: a recorded pass counts and an approval does not, how to record
// one, that land runs the checks itself after a rebase, and that a check's time limit runs in the line.
func TestLandTextsTellOfRecordedPasses(t *testing.T) {
	t.Parallel()
	flat := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	_, help, _ := strings.Cut(flat(CLIUsage), " land --run <id> ")
	help, _, _ = strings.Cut(help, " checks [--test")
	for name, tt := range map[string]struct {
		text string
		says []string
	}{
		"LandChecksRule":   {LandChecksRule, []string{"After a rebase, land runs the checks itself", "must not run the repository's suite", "time limit", "wait for the host's test slot"}},
		"LandApprovalRule": {LandApprovalRule, []string{"recorded pass", "intelligence workflow checks", "refuses", "after a rebase it runs them itself", "time limit"}},
		"land's help":      {help, []string{"recorded pass", "refuses", "record one with checks", "After a rebase it runs them itself"}},
	} {
		for _, say := range tt.says {
			if !strings.Contains(tt.text, say) {
				t.Errorf("%s does not say %q:\n%s", name, say, tt.text)
			}
		}
	}
}

// ask's hand-over and checks both leave CLI before the moves are read: each does its own work, on a
// run's worktree, and neither is taken for a move.
func TestCLICommandsBesideTheMoves(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	origin, work := filepath.Join(dir, "app.git"), filepath.Join(dir, "work")
	siblingGit(t, dir, "init", "-q", "--bare", "-b", "main", origin)
	siblingGit(t, dir, "clone", "-q", origin, work)
	siblingGit(t, work, "checkout", "-q", "-B", "main")
	base := siblingCommit(t, work, "first", map[string]string{runner.QueueFile: "mode shadow\n",
		runner.GatesFile: "checks:\n  - {name: test, run: 'test -f ours.txt'}\n"})
	siblingGit(t, work, "push", "-q", "origin", "main")
	head := siblingCommit(t, work, "ours", map[string]string{"ours.txt": "ours\n"})

	const run = "11111111-2222-4333-8444-555555555555"
	var asked []string // by the CLI's one request at a time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte("{}")) // no upload URL: it has the change
	}))
	t.Cleanup(srv.Close)
	key := filepath.Join(dir, "host.key")
	if err := os.WriteFile(key, []byte("not-a-real-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": key, "HOME": dir, "PWD": work}
	cli := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := CLI(t.Context(), args, func(k string) string { return env[k] }, strings.NewReader(""), &out, &errb, srv.Client())
		return code, out.String(), errb.String()
	}
	record := filepath.Join(work, ".git", "intelligence-land-checks")

	if code, out, errs := cli(handOverCommand, run, base, head); code != 0 || out+errs != "" {
		t.Fatalf("hand-over: exit %d\n%s%s", code, out, errs)
	}
	if want := []string{"POST /api/workflow-runs/" + run + "/change-bundle"}; !slices.Equal(asked, want) {
		t.Errorf("hand-over asked %q, want %q", asked, want)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Errorf("hand-over recorded a pass: %v", err)
	}
	if code, _, errs := cli(handOverCommand, "not-a-run"); code != 2 || !strings.Contains(errs, "hand-over is started by ask") {
		t.Errorf("hand-over of no run: exit %d\n%s", code, errs)
	}

	asked = nil
	if code, out, errs := cli("checks"); code != 0 || !strings.Contains(out, "run now: test -f ours.txt passed") {
		t.Fatalf("checks: exit %d\n%s%s", code, out, errs)
	}
	if b, err := os.ReadFile(record); err != nil || string(b) != head+" "+base+"\ntest -f ours.txt" {
		t.Errorf("checks recorded %q (%v)", b, err)
	}
	if len(asked) != 0 {
		t.Errorf("checks asked the server %q", asked)
	}
}
