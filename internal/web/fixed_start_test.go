package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// startLab is fixedLab with a GitHub workflow, test.yml, that can be started on main.
type startLab struct {
	*fixedLab
	head string // where main is
	runs int    // made so far
}

func newStartLab(t *testing.T) *startLab {
	t.Helper()
	s := &startLab{fixedLab: newFixedLab(t), head: fixedCommit}
	s.setUp = func(f *hostclient.FixedActions) { f.Exec = s.exec }
	return s
}

func (s *startLab) exec(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	last := args[len(args)-1]
	say := func(v any) ([]byte, []byte, error) { b, err := json.Marshal(v); return b, nil, err }
	run := map[string]any{"id": 70, "event": "workflow_dispatch", "status": "completed", "conclusion": "success", "head_sha": s.head, "created_at": time.Now().UTC().Format(time.RFC3339)}
	switch {
	case strings.HasSuffix(last, "/workflows/test.yml"):
		return say(map[string]string{"state": "active", "path": ".github/workflows/test.yml"})
	case strings.HasSuffix(last, "/git/ref/heads/main"):
		return say(map[string]any{"ref": "refs/heads/main", "object": map[string]string{"sha": s.head}})
	case strings.HasSuffix(last, "/dispatches"):
		s.writes++
		s.runs++
		if s.loses {
			return nil, []byte("connection reset"), errors.New("exit status 1")
		}
		return []byte("HTTP/2.0 200 OK\r\nX-Github-Request-Id: AAAA:1\r\n\r\n{\"workflow_run_id\":70}"), nil, nil
	case strings.Contains(last, "/workflows/test.yml/runs?"):
		list := []any{}
		if s.runs > 0 {
			list = append(list, run)
		}
		return say(map[string]any{"workflow_runs": list})
	case strings.HasSuffix(last, "/actions/runs/70"):
		return say(run)
	}
	return s.fixedLab.exec(ctx, stdin, name, args...)
}

func (s *startLab) starts(body string) {
	s.t.Helper()
	if rec := call(s.t, s.h, http.MethodPost, "/api/bots/"+s.bot+"/starts", body, sameOriginFetch); rec.Code != http.StatusOK {
		s.t.Fatalf("starts = %d %s", rec.Code, rec.Body)
	}
}

const startRequest = `{"kind":"workflow_start","reason":"The branch is ready.","start":{"repo":"Acme/app","workflow":"test.yml","branch":"main","commit":"` + fixedCommit + `"}}`
const startAllowed = `{"repo":"acme/App","workflow":"test.yml","starts":true}`

func TestWorkflowStartRunsOnceAndWakesItsBot(t *testing.T) {
	t.Parallel()
	for name, loses := range map[string]bool{"answered": false, "its answer lost": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStartLab(t)
			s.loses = loses
			s.starts(startAllowed)
			run := s.started(startRequest)
			cmd := s.next()
			s.does(cmd) // the host dies with its answer, and the command comes to it again
			s.report(s.does(cmd))
			s.settle(run)
			if runs, writes := s.counts(); runs != 1 || writes != 1 || s.status(run) != "succeeded" || s.action(run, "outcome") != "succeeded" {
				t.Fatalf("%d runs, %d starts, %s: %s", runs, writes, s.action(run, "outcome"), s.action(run, "summary"))
			}
			if got := s.scalar(`SELECT receipt->>'run' FROM workflow_fixed_actions WHERE run_id = $1`, run); got != "70" {
				t.Errorf("the receipt names run %q", got)
			}
			s.wantNoAgent()
			wantAll(t, "the wake", s.wokenWith(run), "test.yml ended as success", "https://github.com/Acme/app/actions/runs/70")
			if code, a, raw := s.ask(strings.Replace(startRequest, "Acme", "acme", 1)); code != http.StatusOK || a.RunID != run {
				t.Errorf("asked again = %d %s", code, raw)
			}
			if _, writes := s.counts(); writes != 1 {
				t.Errorf("%d starts", writes)
			}
		})
	}
}

func TestWorkflowStartNeedsTheOwnersList(t *testing.T) {
	t.Parallel()
	s := newStartLab(t)
	withInput := func(name string) string {
		return strings.Replace(startRequest, `"branch"`, `"inputs":{"`+name+`":"slow"},"branch"`, 1)
	}
	refused := func(what, body, says string) {
		t.Helper()
		if code, _, raw := s.ask(body); code != http.StatusForbidden || !strings.Contains(raw, says) {
			t.Errorf("%s = %d %s, want 403 saying %q", what, code, raw, says)
		}
	}
	refused("a workflow on no list", startRequest, "intelligence bot starts")
	s.starts(startAllowed)
	refused("another workflow", strings.Replace(startRequest, "test.yml", "release.yml", 1), "release.yml")
	refused("another repository", strings.Replace(startRequest, "Acme/app", "acme/other", 1), "not a repository")
	refused("an input nobody allowed", withInput("suite"), "it takes none")
	s.starts(`{"repo":"acme/app","workflow":"test.yml","starts":true,"inputs":["suite"]}`)
	refused("another input", withInput("target"), "it takes suite")
	if got := s.scalar(`SELECT count(*)::text FROM audit_events WHERE action = 'bot.starts_workflow'`); got != "2" {
		t.Errorf("%s changes of the list are in the audit log", got)
	}
	run := s.started(withInput("suite"))
	cmd := s.next()
	s.starts(`{"repo":"acme/app","workflow":"test.yml","starts":false}`)
	s.report(s.does(cmd)) // the list is read again as the host is about to act
	if s.action(run, "outcome") != "refused" || s.writes != 0 {
		t.Fatalf("taken off the list: %s, %d starts", s.action(run, "outcome"), s.writes)
	}
	// The branch moved on: nothing is sent, and the request is free.
	s.starts(startAllowed)
	s.head = strings.Repeat("2", 40)
	run = s.started(startRequest)
	s.settle(run)
	if s.action(run, "outcome") != "refused" || s.writes != 0 {
		t.Fatalf("another commit: %s, %d starts", s.action(run, "outcome"), s.writes)
	}
	s.head = fixedCommit
	if again := s.started(startRequest); again == run {
		t.Error("a request that was never sent holds its place")
	}
	for _, body := range []string{`{"repo":"acme","workflow":"test.yml","starts":true}`, `{"repo":"acme/app","workflow":"../x.yml","starts":true}`, `{"repo":"acme/app","workflow":"test.yml","starts":true,"inputs":["a b"]}`, `{"repo":"acme/app","workflow":"test.yml","starts":false,"inputs":["a"]}`} {
		if rec := call(t, s.h, http.MethodPost, "/api/bots/"+s.bot+"/starts", body, sameOriginFetch); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", body, rec.Code, rec.Body)
		}
	}
	// A bot does not put itself on the list.
	if rec := call(t, anon(s.h), http.MethodPost, "/api/bots/"+s.bot+"/starts", startAllowed, hostJSON(s.key)); rec.Code != http.StatusUnauthorized {
		t.Errorf("a host key = %d %s", rec.Code, rec.Body)
	}
}

func TestWorkflowStartFromTheCommandLine(t *testing.T) {
	t.Parallel()
	s := newStartLab(t)
	s.starts(startAllowed)
	env := map[string]string{"HOST_SERVER": s.srv.URL, "HOST_KEY_FILE": s.hostKeyFile, "HOME": t.TempDir()}
	cli := func(args ...string) (int, string) {
		var out strings.Builder
		code := cli.BotCLI(t.Context(), args, func(k string) string { return env[k] }, strings.NewReader(startRequest), &out, &out, s.srv.Client())
		return code, out.String()
	}
	if code, out := cli("runs", "action", "--turn", s.turn, "--workflow", s.wf, "--input", "-"); code != 0 || !strings.Contains(out, "with no agent") {
		t.Errorf("exit %d %s", code, out)
	}
	if code, out := cli("starts", "bot-alpha", "acme/app", "test.yml", "on", "--inputs", "suite"); code != 1 {
		t.Errorf("starts without a token: exit %d %s", code, out)
	}
	for _, args := range [][]string{{"starts", "bot-alpha", "acme/app", "test.yml"}, {"starts", "bot-alpha", "acme/app", "test.yml", "maybe"}, {"maintains", "bot-alpha", "example-skill", "on", "--inputs", "x"}} {
		if code, _ := cli(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}
