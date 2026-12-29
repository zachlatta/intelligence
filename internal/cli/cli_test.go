package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestProposalAnswerCLIValidation(t *testing.T) {
	t.Parallel()
	id := "11111111-1111-4111-8111-111111111111"
	path, body, err := parseAnswerProposalCLI([]string{"--proposal", id, "--question", "42", "--note", "-"}, strings.NewReader("## Answer\nBecause."))
	if err != nil || path != "/api/workflow-proposals/"+id+"/comments/agent" {
		t.Fatalf("path: %s %v", path, err)
	}
	var got struct {
		Text       string
		QuestionID int64
	}
	if err = json.Unmarshal(body, &got); err != nil || got.QuestionID != 42 || got.Text != "## Answer\nBecause." {
		t.Fatalf("body: %s %v", body, err)
	}
	for _, args := range [][]string{{"--proposal", id, "--question", "0", "--note", "-"}, {"--proposal", "../other", "--question", "1", "--note", "-"}, {"--proposal", id, "--question", "1"}} {
		if _, _, err := parseAnswerProposalCLI(args, strings.NewReader("text")); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, _, err := parseAnswerProposalCLI([]string{"--proposal", id, "--question", "42", "--note", "-"}, strings.NewReader(strings.Repeat("a", 20001))); err == nil {
		t.Fatal("accepted oversized answer")
	}
}

func TestProposalAnswerCLIReopen(t *testing.T) {
	t.Parallel()
	id := "11111111-1111-4111-8111-111111111111"
	_, body, err := parseAnswerProposalCLI([]string{"--proposal", id, "--question", "42", "--note", "-", "--reopen"}, strings.NewReader("Reopened for review."))
	var got struct {
		Reopen     bool
		QuestionID int64
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &got); err != nil || !got.Reopen || got.QuestionID != 42 {
		t.Fatalf("reopen body: %s %v", body, err)
	}
}

func TestProposalCLIUsesHostConfiguration(t *testing.T) {
	t.Parallel()
	var paths []string
	var bodies []map[string]any
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer host-key" {
			t.Error("missing host key")
		}
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		paths = append(paths, r.URL.Path)
		bodies = append(bodies, b)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"demo","approvalURL":"https://example.com/review/demo"}`))
	}))
	defer s.Close()
	home := boxHome(t, s.URL)
	file := filepath.Join(t.TempDir(), "proposal.json")
	os.WriteFile(file, []byte(`{"operation":"delete","summary":"Remove unused","workflowId":"demo","baseVersion":1}`), 0600)
	for _, args := range [][]string{{"propose", file}, {"withdraw", "demo", "--reason", "Replaced by a better plan"}} {
		code, out, errOut := runCLI(t, home, "", args...)
		if code != 0 || !strings.Contains(out, "demo") {
			t.Fatalf("%v: %d %s %s", args, code, out, errOut)
		}
	}
	if paths[0] != "/api/workflow-proposals" || paths[1] != "/api/workflow-proposals/demo/withdraw" || bodies[1]["reason"] != "Replaced by a better plan" {
		t.Fatalf("requests: %v %+v", paths, bodies)
	}
}

func TestCLISuggestDoesNotAdvanceRun(t *testing.T) {
	t.Parallel()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/workflow-runs/run-1/suggestions" {
			t.Errorf("path: %s", r.URL.Path)
		}
		var body struct {
			Token   string
			Exclude []string
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.Token != "frontier_model" || len(body.Exclude) != 1 || body.Exclude[0] != "claude/opus" {
			t.Errorf("request: %+v", body)
		}
		json.NewEncoder(w).Encode(map[string]string{"message": "use codex"})
	}))
	defer s.Close()
	code, out, err := runCLI(t, boxHome(t, s.URL), "", "suggest", "--run", "run-1", "frontier_model", "--exclude", "claude/opus")
	if code != 0 || !strings.Contains(out, "use codex") {
		t.Fatalf("suggest: %d %s %s", code, out, err)
	}
}

// Without --run, suggest asks a model group for a model outside any run.
func TestCLISuggestWithoutARun(t *testing.T) {
	t.Parallel()
	var got struct {
		Path, Auth string
		Body       workflow.ModelRequest
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Path, got.Auth = r.URL.Path, r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&got.Body)
		json.NewEncoder(w).Encode(workflow.ModelChoice{Eligible: true, Message: "claude/opus on host-1"})
	}))
	defer s.Close()
	code, out, errOut := runCLI(t, boxHome(t, s.URL), "", "suggest", "{{frontier_models_model}}", "--exclude", "codex/sol,claude/haiku", "--host", "host-2")
	if code != 0 || !strings.Contains(out, "claude/opus on host-1") {
		t.Fatalf("suggest: %d %s %s", code, out, errOut)
	}
	if got.Path != "/api/model-suggestions" || got.Auth == "" || got.Body.Group != "{{frontier_models_model}}" || got.Body.Host != "host-2" ||
		strings.Join(got.Body.Exclude, " ") != "codex/sol claude/haiku" {
		t.Fatalf("request: %+v", got)
	}
	code, out, errOut = runCLI(t, boxHome(t, s.URL), "", "suggest", "Frontier Models", "--json")
	var c workflow.ModelChoice
	if code != 0 || json.Unmarshal([]byte(out), &c) != nil || !c.Eligible || got.Body.Group != "Frontier Models" || got.Body.Host != "" {
		t.Fatalf("json: %d %q %s %+v", code, out, errOut, got)
	}
	for _, args := range [][]string{{"suggest"}, {"suggest", "a", "b"}, {"suggest", "--run", "run-1", "x", "--host", "h"}, {"suggest", "--run", "run-1", "x", "--json"}, {"next", "--run", "run-1", "--host", "h"}} {
		if code, _, _ := runCLI(t, boxHome(t, s.URL), "", args...); code != 2 {
			t.Errorf("%v: exit %d, want a usage error", args, code)
		}
	}
}

// Inside a V2 run container (an agent socket), suggest without --run is refused before any
// request: the socket serves only the run's own routes, so the agent asks with --run.
func TestCLISuggestWithoutARunInARunContainer(t *testing.T) {
	t.Parallel()
	env := map[string]string{"HOME": t.TempDir(), runner.EnvAgentSock: filepath.Join(t.TempDir(), "agent.sock")}
	var out, errb bytes.Buffer
	code := CLI(t.Context(), []string{"suggest", "frontier_models_model"}, func(k string) string { return env[k] }, strings.NewReader(""), &out, &errb, http.DefaultClient)
	if code != 2 || out.Len() != 0 || !strings.Contains(errb.String(), "inside a run's container") || !strings.Contains(errb.String(), "suggest --run <run id> frontier_models_model") {
		t.Fatalf("container suggest: %d %q %q", code, out.String(), errb.String())
	}
	errb.Reset()
	if code = CLI(t.Context(), []string{"suggest", "Frontier Models"}, func(k string) string { return env[k] }, strings.NewReader(""), &out, &errb, http.DefaultClient); code != 2 || !strings.Contains(errb.String(), "suggest --run <run id> <group_token>") {
		t.Fatalf("container suggest by name: %d %q", code, errb.String())
	}
}

// fakeServer answers moves with what it was sent, and records each request.
func fakeServer(t *testing.T, code int) (*httptest.Server, *[]*http.Request, *[]workflow.Move) {
	t.Helper()
	var reqs []*http.Request
	var moves []workflow.Move
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m workflow.Move
		json.NewDecoder(r.Body).Decode(&m)
		reqs, moves = append(reqs, r), append(moves, m)
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"message": "moved: " + m.Move})
	}))
	t.Cleanup(s.Close)
	return s, &reqs, &moves
}

// boxHome is a home directory set up as `deploy/install-host` leaves it: the env file and the key.
func boxHome(t *testing.T, server string) string {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "intelligence")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "host.env"), []byte("# the server\nHOST_SERVER="+server+"\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "host.key"), []byte("host-key\n"), 0o600)
	return home
}

func runCLI(t *testing.T, home, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	env := map[string]string{"HOME": home}
	code := CLI(t.Context(), args, func(k string) string { return env[k] }, strings.NewReader(stdin), &out, &errb, http.DefaultClient)
	return code, out.String(), errb.String()
}

func TestTheCLISendsEachMoveWithTheBoxsKey(t *testing.T) {
	t.Parallel()
	s, reqs, moves := fakeServer(t, http.StatusOK)
	home := boxHome(t, s.URL)
	note := filepath.Join(t.TempDir(), "note.md")
	os.WriteFile(note, []byte("## A question"), 0o600)
	for _, c := range []struct {
		args []string
		want workflow.Move
	}{
		{[]string{"project", "--run", "r1", "/srv/dev/app"}, workflow.Move{Move: "project", Directory: "/srv/dev/app"}},
		{[]string{"project", "--run", "r1", "none"}, workflow.Move{Move: "project", Directory: "none"}},
		{[]string{"next", "--run", "r1", "--summary", "built it"}, workflow.Move{Move: "next", Summary: "built it", Work: &workflow.GateWork{}}},
		{[]string{"summarize", "--run", "r1", "--summary", "Summarize workflow run titles"}, workflow.Move{Move: "summarize", Summary: "Summarize workflow run titles"}},
		{[]string{"status", "--run", "r1", "--now", "Stopped for room.", "--paused", "--waiting-on", "r2"}, workflow.Move{Move: "status", Now: "Stopped for room.", Paused: true, WaitingOn: "r2"}},
		{[]string{"status", "--run", "r1", "--now", "Running checks.", "--eta", "2026-12-01T22:00:00Z"}, workflow.Move{Move: "status", Now: "Running checks.", ETA: "2026-12-01T22:00:00Z"}},
		{[]string{"back", "--run", "r1", "build", "--why", "no test"}, workflow.Move{Move: "back", Step: "build", Why: "no test"}},
		{[]string{"back", "--why", "no test", "--run", "r1", "build"}, workflow.Move{Move: "back", Step: "build", Why: "no test"}},
		{[]string{"skip", "--run", "r1", "--why", "only what he asked"}, workflow.Move{Move: "skip", Why: "only what he asked", Work: &workflow.GateWork{}}},
		{[]string{"ask", "--run", "r1", "--note", note}, workflow.Move{Move: "ask", Note: "## A question"}},
		{[]string{"ask", "--run", "r1", "--note", note, "--blocked-by", "money"}, workflow.Move{Move: "ask", Note: "## A question", BlockedBy: "money"}},
		{[]string{"ask", "--run", "r1", "--blocked-by", "other", "--why", "the vendor is down", "--note", note}, workflow.Move{Move: "ask", Note: "## A question", BlockedBy: "other", Why: "the vendor is down"}},
		{[]string{"ask", "--run", "r1", "--for-step", "land", "--note", note}, workflow.Move{Move: "ask", Note: "## A question", ForStep: "land"}},
		{[]string{"ask", "--run", "r1", "--choice", "A=Rotate the key = now", "--note", note, "--choice", " b-2 = Wait "}, workflow.Move{Move: "ask", Note: "## A question", Choices: []workflow.Choice{{Key: "A", Text: "Rotate the key = now"}, {Key: "b-2", Text: "Wait"}}}},
		{[]string{"done", "--run", "r1"}, workflow.Move{Move: "done", Work: &workflow.GateWork{}}},
		{[]string{"fail", "--run", "r1", "--why", "no such repo"}, workflow.Move{Move: "fail", Why: "no such repo"}},
		{[]string{"cancel", "--run", "r1", "--dropped-because", "human asked to stop"}, workflow.Move{Move: "cancel", Why: "human asked to stop"}},
	} {
		code, out, errOut := runCLI(t, home, "", c.args...)
		if code != 0 || out != "moved: "+c.want.Move+"\n" {
			t.Errorf("%v: %d %q %q", c.args, code, out, errOut)
			continue
		}
		r, m := (*reqs)[len(*reqs)-1], (*moves)[len(*moves)-1]
		if r.URL.Path != "/api/workflow-runs/r1/moves" || r.Header.Get("Authorization") != "Bearer host-key" || !reflect.DeepEqual(m, c.want) {
			t.Errorf("%v: sent %s %s %+v, want %+v", c.args, r.URL.Path, r.Header.Get("Authorization"), m, c.want)
		}
	}
	if code, _, _ := runCLI(t, home, "## From stdin", "ask", "--run", "r1", "--note", "-"); code != 0 || (*moves)[len(*moves)-1].Note != "## From stdin" {
		t.Errorf("--note - should read stdin: %+v", (*moves)[len(*moves)-1])
	}
}

func TestTheCLIRefusesWhatItCannotSend(t *testing.T) {
	t.Parallel()
	s, reqs, _ := fakeServer(t, http.StatusOK)
	home := boxHome(t, s.URL)
	for _, args := range [][]string{
		{},
		{"next"},                              // no run
		{"jump", "--run", "r1"},               // no such move
		{"back", "--run", "r1", "--why", "x"}, // no step
		{"project", "--run", "r1"},            // no directory
		{"ask", "--run", "r1"},                // no note
		{"next", "--run", "r1", "--for-step", "land"},                                                          // --for-step is ask's
		{"ask", "--run", "r1", "--note", "-", "--blocked-by", "convenience"},                                   // no such reason
		{"ask", "--run", "r1", "--note", "-", "--blocked-by", "other"},                                         // other without --why
		{"ask", "--run", "r1", "--note", "-", "--choice", "A=Only one"},                                        // one choice is none
		{"ask", "--run", "r1", "--note", "-", "--choice", "A", "--choice", "B=Wait"},                           // no text
		{"ask", "--run", "r1", "--note", "-", "--choice", "A=Go", "--choice", "B=Wait", "--for-step", "land"},  // not ahead
		{"ask", "--run", "r1", "--note", "-", "--choice", "A=Go", "--choice", "B=Wait", "--secret", "Key: it"}, // not a secret
		{"next", "--run", "r1", "--choice", "A=Go", "--choice", "B=Wait"},                                      // --choice is ask's
		{"cancel", "--run", "r1", "extra", "--why", "stop"},                                                    // cancel takes no positional arg
		{"cancel", "--why", "stop"},                                                                            // no run
		{"next", "--run", "r1", "--paused"},                                                                    // --paused is status's
		{"status", "--run", "r1", "--now", "Stopped.", "--paused"},                                             // paused for what?
	} {
		if code, _, errOut := runCLI(t, home, "", args...); code == 0 || errOut == "" {
			t.Errorf("%v: %d, want a usage error", args, code)
		}
	}
	if len(*reqs) != 0 {
		t.Errorf("sent %d requests", len(*reqs))
	}
	if code, _, errOut := runCLI(t, t.TempDir(), "", "next", "--run", "r1"); code == 0 || !strings.Contains(errOut, "HOST_SERVER") {
		t.Errorf("no configuration: %d %q", code, errOut)
	}
}

func TestTheCLIShowsTheServersRefusal(t *testing.T) {
	t.Parallel()
	s, _, _ := fakeServer(t, http.StatusConflict)
	code, out, errOut := runCLI(t, boxHome(t, s.URL), "", "next", "--run", "r1")
	if code == 0 || out != "" || !strings.Contains(errOut, "moved: next") {
		t.Errorf("%d %q %q", code, out, errOut)
	}
}

// TestTheCLIReadsAHostInstalledAsADevBox: a host installed before hosts were called dev boxes has
// devbox.env and devbox.key.
func TestTheCLIReadsAHostInstalledAsADevBox(t *testing.T) {
	t.Parallel()
	s, reqs, _ := fakeServer(t, http.StatusOK)
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "intelligence")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "devbox.env"), []byte("DEVBOX_SERVER="+s.URL+"\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "devbox.key"), []byte("old-key"), 0o600)
	if code, _, errOut := runCLI(t, home, "", "next", "--run", "r1"); code != 0 || (*reqs)[0].Header.Get("Authorization") != "Bearer old-key" {
		t.Errorf("%d %q", code, errOut)
	}
}

func TestRunAnswerCLI(t *testing.T) {
	t.Parallel()
	id := "11111111-1111-4111-8111-111111111111"
	args := []string{"--run", id, "--channel", "email", "--message-id", "sent-demo", "--thread-id", "thread-demo", "--sent-at", "2026-11-11T20:00:00Z", "--checked"}
	path, body, _, err := parseAnswerCLI(args, nil)
	if err != nil || path != "/api/workflow-runs/"+id+"/answers" {
		t.Fatalf("%s %v", path, err)
	}
	var a workflow.Answer
	if json.Unmarshal(body, &a) != nil || !a.Checked || a.MessageID != "sent-demo" {
		t.Fatalf("%s", body)
	}
	for _, args := range [][]string{nil, {"--run", "../x"}, {"--run", id, "--sent-at", "bad"}} {
		if _, _, _, err := parseAnswerCLI(args, nil); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	msg, err := workflow.StepMessage(workflow.Starting, 0, workflow.Vars{Run: id})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "workflow answer --run "+id) {
		t.Fatal("missing answer instruction")
	}
}

func TestAnswerCLIRecordsSteeredAndNotNeeded(t *testing.T) {
	t.Parallel()
	id := "11111111-1111-4111-8111-111111111111"
	to := "22222222-2222-4222-8222-222222222222"
	path, body, _, err := parseAnswerCLI([]string{"--run", id, "--steered-to", to, "--sent-at", "Thu, 12 Nov 2026 18:24:00 -0500", "--reason", "Folded into the deck run"}, nil)
	if err != nil || path != "/api/workflow-runs/"+id+"/answer-resolution" {
		t.Fatalf("steered: %s %v", path, err)
	}
	var r workflow.AnswerResolution
	if json.Unmarshal(body, &r) != nil || r.Kind != "steered" || r.SteeredTo != to || r.Reason != "Folded into the deck run" || r.At.UTC().Format(time.RFC3339) != "2026-11-12T23:24:00Z" {
		t.Fatalf("steered body: %s", body)
	}
	path, body, _, err = parseAnswerCLI([]string{"--run", id, "--not-needed", "A recorded meeting, not a request"}, nil)
	if err != nil || path != "/api/workflow-runs/"+id+"/answer-resolution" {
		t.Fatalf("not needed: %s %v", path, err)
	}
	r = workflow.AnswerResolution{}
	if json.Unmarshal(body, &r) != nil || r.Kind != "not_needed" || r.Reason != "A recorded meeting, not a request" || !r.At.IsZero() {
		t.Fatalf("not needed body: %s", body)
	}
	for _, args := range [][]string{
		{"--run", id, "--steered-to", "not-a-run"},
		{"--run", id, "--steered-to", id},
		{"--run", id, "--not-needed", "  "},
		{"--run", id, "--steered-to", to, "--not-needed", "both"},
		{"--run", id, "--steered-to", to, "--channel", "email", "--message-id", "sent"},
		{"--run", id, "--not-needed", "x", "--checked"},
		{"--run", id, "--channel", "email", "--message-id", "sent", "--reason", "only with a resolution"},
	} {
		if _, _, _, err := parseAnswerCLI(args, nil); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	for _, want := range []string{"--steered-to", "--not-needed"} {
		if !strings.Contains(workflow.RunAnswerRule, want) || !strings.Contains(CLIUsage, want) {
			t.Errorf("instructions or usage omit %s", want)
		}
	}
}

func TestRunAnswerCLIAcceptsMailDatesAndOmittedTime(t *testing.T) {
	t.Parallel()
	for _, date := range []string{"", "Thu, 12 Nov 2026 14:13:23 -0500", "Thu, 12 Nov 2026 14:13:23 -0500 (EST)"} {
		args := []string{"--run", "11111111-1111-4111-8111-111111111111", "--channel", "email", "--message-id", "sent-example"}
		if date != "" {
			args = append(args, "--sent-at", date)
		}
		_, body, _, err := parseAnswerCLI(args, nil)
		if err != nil {
			t.Errorf("date %q: %v", date, err)
			continue
		}
		var a workflow.Answer
		if err := json.Unmarshal(body, &a); err != nil {
			t.Fatal(err)
		}
		if date != "" && a.SentAt.UTC().Format("2006-01-02T15:04:05Z") != "2026-11-12T19:13:23Z" {
			t.Fatalf("wrong mail date: %s", body)
		}
	}
}

// `review` takes a verdict (pass or fail) and a summary; `--recheck` goes with next only.
func TestCLIReviewAndRecheck(t *testing.T) {
	t.Parallel()
	run := "11111111-1111-4111-8111-111111111111"
	m, got, _, err := parseCLI([]string{"review", "--run", run, "pass", "--summary", "Meets the request."}, nil)
	if err != nil || got != run || m.Move != "review" || m.Verdict != "pass" || m.Summary != "Meets the request." {
		t.Fatalf("review: %+v %q %v", m, got, err)
	}
	m, _, _, err = parseCLI([]string{"next", "--run", run, "--recheck"}, nil)
	if err != nil || !m.Recheck {
		t.Fatalf("next --recheck: %+v %v", m, err)
	}
	for _, args := range [][]string{
		{"review", "--run", run},
		{"review", "--run", run, "maybe"},
		{"review", "--run", run, "pass", "fail"},
		{"skip", "--run", run, "--why", "x", "--recheck"},
	} {
		if _, _, _, err := parseCLI(args, nil); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

// `land` takes only the run: the land service lands the run's commit.
func TestCLILand(t *testing.T) {
	t.Parallel()
	run := "11111111-1111-4111-8111-111111111111"
	m, got, _, err := parseCLI([]string{"land", "--run", run}, nil)
	if err != nil || got != run || m.Move != "land" {
		t.Fatalf("land: %+v %q %v", m, got, err)
	}
	if m, _, _, err := parseCLI([]string{"land", "--run", run, "--test", "uv run pytest"}, nil); err != nil || m.Test != "uv run pytest" {
		t.Fatalf("land --test: %+v %v", m, err)
	}
	if _, _, _, err := parseCLI([]string{"next", "--run", run, "--test", "uv run pytest"}, nil); err == nil {
		t.Error("next took land's --test")
	}
	if _, _, _, err := parseCLI([]string{"land", "--run", run, "main"}, nil); err == nil {
		t.Error("land took a branch")
	}
	if m, _, _, err := parseCLI([]string{"review", "--run", run, "pass", "--gate", "fit", "--report", "report.md"}, nil); err != nil || m.Verdict != "pass" || m.Gate != "fit" || m.Report != "report.md" {
		t.Fatalf("review --gate --report: %+v %v", m, err)
	}
	for _, args := range [][]string{{"next", "--run", run, "--gate", "fit"}, {"back", "--run", run, "build", "--why", "x", "--report", "report.md"}} {
		if _, _, _, err := parseCLI(args, nil); err == nil {
			t.Errorf("%v is taken", args)
		}
	}
	if !strings.Contains(CLIUsage, "land      --run <id>") {
		t.Error("the usage omits land")
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestCLITextFlagsReadFromStdinAndFile(t *testing.T) {
	t.Parallel()
	s, _, moves := fakeServer(t, http.StatusOK)
	home := boxHome(t, s.URL)

	// Stdin on next --summary preserves dollar amounts verbatim.
	code, out, errOut := runCLI(t, home, "Booked for $569.00", "next", "--run", "r", "--summary", "-")
	if code != 0 || out != "moved: next\n" || errOut != "" {
		t.Fatalf("next --summary -: %d %q %q", code, out, errOut)
	}
	if got := (*moves)[len(*moves)-1]; !reflect.DeepEqual(got, workflow.Move{Move: "next", Summary: "Booked for $569.00", Work: &workflow.GateWork{}}) {
		t.Fatalf("next --summary - move = %+v, want Summary=%q", got, "Booked for $569.00")
	}

	// Trailing newline from stdin/heredoc is stripped, including for single-line --now.
	dir := t.TempDir()
	noteFile := filepath.Join(dir, "note.md")
	os.WriteFile(noteFile, []byte("Question body"), 0o600)
	textFile := filepath.Join(dir, "text.txt")
	os.WriteFile(textFile, []byte("Saved $2,331 vs $1,042\n"), 0o600)

	for _, tc := range []struct {
		stdin string
		args  []string
		want  workflow.Move
	}{
		{"Booked for $569.00\n", []string{"next", "--run", "r", "--summary", "-"}, workflow.Move{Move: "next", Summary: "Booked for $569.00", Work: &workflow.GateWork{}}},
		{"", []string{"next", "--run", "r", "--summary", "@" + textFile}, workflow.Move{Move: "next", Summary: "Saved $2,331 vs $1,042", Work: &workflow.GateWork{}}},
		{"Closed at $568.55\n", []string{"done", "--run", "r", "--summary", "-"}, workflow.Move{Move: "done", Summary: "Closed at $568.55", Work: &workflow.GateWork{}}},
		{"", []string{"done", "--run", "r", "--summary", "@" + textFile}, workflow.Move{Move: "done", Summary: "Saved $2,331 vs $1,042", Work: &workflow.GateWork{}}},
		{"Verified $1,003 total\n", []string{"review", "--run", "r", "pass", "--summary", "-"}, workflow.Move{Move: "review", Verdict: "pass", Summary: "Verified $1,003 total", Work: &workflow.GateWork{}}},
		{"", []string{"review", "--run", "r", "fail", "--summary", "@" + textFile}, workflow.Move{Move: "review", Verdict: "fail", Summary: "Saved $2,331 vs $1,042", Work: &workflow.GateWork{}}},
		{"Compare $1,003 vs $1,042 quotes\n", []string{"summarize", "--run", "r", "--summary", "-"}, workflow.Move{Move: "summarize", Summary: "Compare $1,003 vs $1,042 quotes"}},
		{"", []string{"summarize", "--run", "r", "--summary", "@" + textFile}, workflow.Move{Move: "summarize", Summary: "Saved $2,331 vs $1,042"}},
		{"Missing $569 receipt\n", []string{"back", "--run", "r", "build", "--why", "-"}, workflow.Move{Move: "back", Step: "build", Why: "Missing $569 receipt"}},
		{"", []string{"back", "--run", "r", "build", "--why", "@" + textFile}, workflow.Move{Move: "back", Step: "build", Why: "Saved $2,331 vs $1,042"}},
		{"Under $500 threshold\n", []string{"skip", "--run", "r", "--why", "-"}, workflow.Move{Move: "skip", Why: "Under $500 threshold", Work: &workflow.GateWork{}}},
		{"", []string{"skip", "--run", "r", "--why", "@" + textFile}, workflow.Move{Move: "skip", Why: "Saved $2,331 vs $1,042", Work: &workflow.GateWork{}}},
		{"Charge $2,331 declined\n", []string{"fail", "--run", "r", "--why", "-"}, workflow.Move{Move: "fail", Why: "Charge $2,331 declined"}},
		{"", []string{"fail", "--run", "r", "--why", "@" + textFile}, workflow.Move{Move: "fail", Why: "Saved $2,331 vs $1,042"}},
		{"Human asked to cancel $2,331 order\n", []string{"cancel", "--run", "r", "--dropped-because", "-"}, workflow.Move{Move: "cancel", Why: "Human asked to cancel $2,331 order"}},
		{"", []string{"cancel", "--run", "r", "--dropped-because", "@" + textFile}, workflow.Move{Move: "cancel", Why: "Saved $2,331 vs $1,042"}},
		{"Needs $569 approval\n", []string{"ask", "--run", "r", "--note", noteFile, "--blocked-by", "other", "--why", "-"}, workflow.Move{Move: "ask", Note: "Question body", BlockedBy: "other", Why: "Needs $569 approval"}},
		{"Checking $2,331 invoice\n", []string{"status", "--run", "r", "--now", "-"}, workflow.Move{Move: "status", Now: "Checking $2,331 invoice"}},
		{"", []string{"status", "--run", "r", "--now", "@" + textFile}, workflow.Move{Move: "status", Now: "Saved $2,331 vs $1,042"}},
	} {
		code, _, errOut := runCLI(t, home, tc.stdin, tc.args...)
		if code != 0 || errOut != "" {
			t.Errorf("%v: exit %d, stderr %q", tc.args, code, errOut)
			continue
		}
		if got := (*moves)[len(*moves)-1]; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%v: got %+v, want %+v", tc.args, got, tc.want)
		}
	}

	// answer --reason and --not-needed accept - and @<file>.
	id := "11111111-1111-4111-8111-111111111111"
	to := "22222222-2222-4222-8222-222222222222"
	var gotBody []byte
	ansServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		buf.ReadFrom(r.Body)
		gotBody = buf.Bytes()
		json.NewEncoder(w).Encode(map[string]string{"message": "ok"})
	}))
	defer ansServer.Close()
	ansHome := boxHome(t, ansServer.URL)

	for _, tc := range []struct {
		stdin      string
		args       []string
		wantReason string
	}{
		{"Handed $569 booking to main run\n", []string{"answer", "--run", id, "--steered-to", to, "--reason", "-"}, "Handed $569 booking to main run"},
		{"", []string{"answer", "--run", id, "--steered-to", to, "--reason", "@" + textFile}, "Saved $2,331 vs $1,042"},
		{"Receipt for $568.55, not a request\n", []string{"answer", "--run", id, "--not-needed", "-"}, "Receipt for $568.55, not a request"},
		{"", []string{"answer", "--run", id, "--not-needed", "@" + textFile}, "Saved $2,331 vs $1,042"},
		{"Superseded $1,003 quote\n", []string{"withdraw", "demo", "--reason", "-"}, "Superseded $1,003 quote"},
		{"", []string{"withdraw", "demo", "--reason", "@" + textFile}, "Saved $2,331 vs $1,042"},
	} {
		code, _, errOut := runCLI(t, ansHome, tc.stdin, tc.args...)
		if code != 0 || errOut != "" {
			t.Errorf("%v: exit %d, stderr %q", tc.args, code, errOut)
			continue
		}
		var body struct{ Reason string }
		if err := json.Unmarshal(gotBody, &body); err != nil || body.Reason != tc.wantReason {
			t.Errorf("%v: body=%s, want reason %q", tc.args, gotBody, tc.wantReason)
		}
	}

	// Error cases: missing file, bare @, empty stdin, empty file, two flags using stdin, stdin read error.
	emptyFile := filepath.Join(dir, "empty.txt")
	os.WriteFile(emptyFile, []byte("   \n"), 0o600)
	for _, tc := range []struct {
		stdin string
		args  []string
	}{
		{"", []string{"next", "--run", "r", "--summary", "@" + filepath.Join(dir, "missing.txt")}},
		{"", []string{"next", "--run", "r", "--summary", "@"}},
		{"", []string{"next", "--run", "r", "--summary", "-"}},
		{"   \n", []string{"next", "--run", "r", "--summary", "-"}},
		{"", []string{"back", "--run", "r", "build", "--why", "@" + emptyFile}},
		{"both", []string{"ask", "--run", "r", "--note", "-", "--blocked-by", "other", "--why", "-"}},
		{"", []string{"answer", "--run", id, "--not-needed", "-"}},
		{"", []string{"answer", "--run", id, "--steered-to", to, "--reason", "@" + filepath.Join(dir, "missing.txt")}},
		{"", []string{"withdraw", "demo", "--reason", "-"}},
	} {
		if code, _, errOut := runCLI(t, home, tc.stdin, tc.args...); code != 2 || errOut == "" {
			t.Errorf("expected usage error for %v (stdin=%q): exit %d, stderr %q", tc.args, tc.stdin, code, errOut)
		}
	}

	// Stdin read error surfaces cleanly.
	var outb, errb bytes.Buffer
	env := map[string]string{"HOME": home}
	code = CLI(t.Context(), []string{"next", "--run", "r", "--summary", "-"}, func(k string) string { return env[k] }, errReader{errors.New("boom")}, &outb, &errb, http.DefaultClient)
	if code != 2 || !strings.Contains(errb.String(), "boom") {
		t.Errorf("stdin read error: exit %d, stderr %q", code, errb.String())
	}
}

func TestCLIWarnsOnEatenDollarSignatureWithoutRefusing(t *testing.T) {
	t.Parallel()
	s, _, moves := fakeServer(t, http.StatusOK)
	home := boxHome(t, s.URL)

	for _, tc := range []struct {
		stdin   string
		args    []string
		wantWrn bool
	}{
		{"", []string{"next", "--run", "r", "--summary", "Booked for ,331"}, true},
		{"", []string{"done", "--run", "r", "--summary", "Compared (,003 vs ,042)"}, true},
		{"", []string{"fail", "--run", "r", "--why", ",500 over budget"}, true},
		{"", []string{"next", "--run", "r", "--summary", "Booked for $2,331.00"}, false},
		{"", []string{"next", "--run", "r", "--summary", "Updated foo, 123 and bar,456"}, false},
		{"Literal ,331 from stdin", []string{"next", "--run", "r", "--summary", "-"}, false},
	} {
		before := len(*moves)
		code, _, errOut := runCLI(t, home, tc.stdin, tc.args...)
		if code != 0 || len(*moves) != before+1 {
			t.Errorf("%v: move should succeed, got exit %d, stderr %q", tc.args, code, errOut)
			continue
		}
		hasWarn := strings.Contains(errOut, "warning:") && strings.Contains(errOut, "-")
		if hasWarn != tc.wantWrn {
			t.Errorf("%v: warning=%v, want %v (stderr=%q)", tc.args, hasWarn, tc.wantWrn, errOut)
		}
	}
}

// The proposer of a run on a burst devbox is warned on standard error; the answer stays JSON.
func TestCLIProposePrintsTheServersWarning(t *testing.T) {
	t.Parallel()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"id": "demo", "approvalURL": "https://example.com/review/demo", "warning": workflow.DevboxNoLogins("box-1")})
	}))
	defer s.Close()
	code, out, errOut := runCLI(t, boxHome(t, s.URL), `{"operation":"run","host":"box-1"}`, "propose", "-")
	if code != 0 || !json.Valid([]byte(out)) || !strings.Contains(errOut, "Warning: box-1 is a burst devbox: it has no PDW or vault login") {
		t.Fatalf("propose: %d %q %q", code, out, errOut)
	}
}

func TestActivityCLIValidation(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"status", "--run", "r"}, {"status", "--run", "r", "--now", "two\nlines"}, {"status", "--run", "r", "--now", "Waiting.", "--eta", "tomorrow"}} {
		if _, _, _, err := parseCLI(args, strings.NewReader("")); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestCLIAskSecretFlagParsing(t *testing.T) {
	t.Parallel()
	m, run, _, err := parseCLI([]string{
		"ask", "--run", "run-1", "--note", "-",
		"--secret", "Stripe API key: Read billing invoices",
		"--secret", `{"name":"DB password","purpose":"Prod migration","username":"migrator"}`,
		"--multiline-secret", "Deploy key: Push to the mirror",
	}, strings.NewReader("Please provide these secrets."))
	if err != nil {
		t.Fatalf("parseCLI: %v", err)
	}
	if run != "run-1" || m.Move != "ask" || len(m.Secrets) != 3 {
		t.Fatalf("unexpected move: %+v", m)
	}
	if m.Secrets[0].Name != "Stripe API key" || m.Secrets[0].Purpose != "Read billing invoices" {
		t.Fatalf("secret 0: %+v", m.Secrets[0])
	}
	if m.Secrets[1].Name != "DB password" || m.Secrets[1].Purpose != "Prod migration" || m.Secrets[1].Username != "migrator" {
		t.Fatalf("secret 1: %+v", m.Secrets[1])
	}
	if m.Secrets[0].Multiline || m.Secrets[2].Name != "Deploy key" || !m.Secrets[2].Multiline {
		t.Fatalf("multiline secrets: %+v", m.Secrets)
	}
	// Unknown JSON field rejected.
	if _, err := parseSecretFlag(`{"name":"Key","value":"nope"}`); err == nil {
		t.Fatal("accepted unknown field in --secret JSON")
	}
}

func TestTheCLIClaimsAndSteers(t *testing.T) {
	t.Parallel()
	run := "11111111-1111-4111-8111-111111111111"
	m, got, _, err := parseCLI([]string{"claim", "--run", run, "https://files.example.com/ns/"}, nil)
	if err != nil || got != run || m.Move != "claim" || m.Deliverable != "https://files.example.com/ns/" {
		t.Fatalf("claim: %+v %v", m, err)
	}
	m, _, _, err = parseCLI([]string{"steer", "--run", run, "--into", "22222222-2222-4222-8222-222222222222", "--deliverable", "deck", "--note", "-"}, strings.NewReader("Add quote slides."))
	if err != nil || m.Into != "22222222-2222-4222-8222-222222222222" || m.Note != "Add quote slides." || m.Deliverable != "deck" {
		t.Fatalf("steer: %+v %v", m, err)
	}
	for _, args := range [][]string{{"claim", "--run", run}, {"steer", "--run", run, "--note", "-"}, {"steer", "--run", run, "--into", "x"}} {
		if _, _, _, err := parseCLI(args, strings.NewReader("note")); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestParseInputCLIStanding(t *testing.T) {
	t.Parallel()
	const wf = "11111111-1111-1111-1111-111111111111"
	path, body, _, err := parseInputCLI([]string{"--standing", "--expires", "7d", "--workflow", wf, "--repo", "/w/app", "--text", "Routine staging updates are approved."}, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if path != "/api/workflow-standing-inputs" {
		t.Errorf("path = %q", path)
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"text": "Routine staging updates are approved.", "expires": "7d", "workflowId": wf, "repo": "/w/app"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("body[%q] = %q, want %q", k, got[k], v)
		}
	}
	for _, args := range [][]string{
		{"--standing", "--text", "x"},                                         // no --expires
		{"--standing", "--expires", "1h", "--run", "abcd1234", "--text", "x"}, // --run with --standing
		{"--standing", "--expires", "1h", "--workflow", "nope", "--text", "x"},
		{"--run", "abcd1234", "--expires", "1h", "--text", "x"}, // scope flags without --standing
		{"--run", "abcd1234", "--repo", "/w/app", "--text", "x"},
	} {
		if _, _, _, err := parseInputCLI(args, strings.NewReader("")); err == nil {
			t.Errorf("parseInputCLI(%q) succeeded, want an error", args)
		}
	}
}

func TestCLIUsageMentionsCredentialAskField(t *testing.T) {
	t.Parallel()
	if !strings.Contains(CLIUsage, "always gets a Credential password field") {
		t.Errorf("CLIUsage does not mention that a credential ask always gets a Credential password field")
	}
}

func TestCLITrainReview(t *testing.T) {
	t.Parallel()
	const run, train, request = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	for _, args := range [][]string{
		{"review", "--run", run, "--train", train, "--request", request, "pass", "--summary", "Good."},
		{"review", "pass", "--train", train, "--summary", "Good.", "--request=" + request, "--run", run},
	} {
		m, got, _, err := parseCLI(args, nil)
		if err != nil || got != run || m.TrainID != train || m.Request != request || m.Train || m.Verdict != "pass" || m.Summary != "Good." {
			t.Errorf("%v: %+v %q %v", args, m, got, err)
		}
	}
	for _, args := range [][]string{
		{"review", "--run", run, "--train", "pass"},
		{"review", "--run", run, "--train", "release", "--request", request, "pass"},
		{"review", "--run", run, "--train", train, "--request", request},
		{"review", "--run", run, "--train", train, "pass"},
		{"review", "--run", run, "--request", request, "pass"},
		{"review", "--run", run, "--train", train, "--request", "", "pass"},
		{"review", "--run", run, "--train", "", "pass"},
		{"review", "--run", run, "--train=", "pass"},
		{"land", "--run", run, "--train", train},
	} {
		if _, _, _, err := parseCLI(args, nil); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}
