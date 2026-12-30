package web

import (
	"context"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// repoInside is Docker that puts a repository where a container finds it, as nothing here serves one.
type repoInside struct {
	runner.Docker
	t    *testing.T
	bare string
}

func (e repoInside) Run(ctx context.Context, s runner.ContainerSpec) error {
	for _, m := range s.Mounts {
		if m.Target == runner.WorkDir {
			e2eGit(e.t, filepath.Dir(e.bare), "clone", "-q", "--bare", e.bare, filepath.Join(m.Source, "app.git"))
		}
	}
	return e.Docker.Run(ctx, s)
}

// A real run container with an orchestrator and an agent of its own, both the real CLI in the container's
// Paseo: what they say and run is in the database while the run works, and the orchestrator's last words,
// said after the run had ended, are there once the container is gone.
func TestRunTranscriptOnDocker(t *testing.T) {
	t.Parallel()
	image, fence := requireGateDocker(t)
	bin, _ := botDockerTools(t, fence)
	last := make(chan struct{})
	at, _ := publishGateway(t, image, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v1/messages") {
			_, _ = io.WriteString(w, `{"input_tokens":100}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		who, answer := "orchestrator", "These are the last words."
		if strings.Contains(string(b), "Pick pear") {
			who, answer = "child", "Picked pear."
		}
		if !strings.Contains(string(b), "toolu_"+who) {
			claudeStreams(w, "tool_use", map[string]any{"type": "tool_use", "name": "Bash", "id": "toolu_" + who, "input": map[string]any{}},
				map[string]any{"type": "input_json_delta", "partial_json": `{"command":"echo from the ` + who + `"}`})
			return
		}
		if who == "orchestrator" { // works until the run is over
			select {
			case <-last:
			case <-r.Context().Done():
				return
			case <-time.After(3 * time.Minute):
				return
			}
		}
		claudeStreams(w, "end_turn", map[string]any{"type": "text", "text": ""}, map[string]any{"type": "text_delta", "text": answer})
	}))
	g := newV2RigWith(t, func(c *runner.HostConfig, bare string) {
		c.GatewayURL = "http://" + at.String()
		c.Policy = netfw.Policy{Gateway: []netfw.Endpoint{{Prefix: netip.PrefixFrom(at.Addr(), at.Addr().BitLen()), Ports: []uint16{at.Port()}}}}
		c.Engine, c.Network, c.Binary = repoInside{t: t, bare: bare}, fence, bin
	})
	g.w.RunTranscriptPoll = 0 // as a host has it
	watchTranscripts(t, g.w)
	_, digest, _ := strings.Cut(image, "@")
	publishTestImage(t, g.d, digest)
	needsExec(t, g.d, "UPDATE runtime_images SET image=split_part($1,'@',1),image_ref=$1 WHERE digest=$2", image, digest)
	repo := (&url.URL{Scheme: "file", Path: runner.WorkDir + "/app.git"}).String()
	run := g.start(g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: repo})), "Prune the trees")
	t.Cleanup(func() { _, _ = g.m.Remove(context.Background(), run, false) })
	g.pass()
	g.deliver()
	if st, _, _ := g.run(run); st != workflow.Running {
		t.Fatalf("the run is %s: %s", st, needsValue[string](t, g.d, "SELECT error FROM workflow_runs WHERE id = $1", run))
	}
	orch := g.orchestrator(run)
	c, err := g.m.Paseo(t.Context(), run)
	if err != nil {
		t.Fatal(err)
	}
	made, err := c.CreateAgent(t.Context(), paseo.CreateAgent{Cwd: runner.WorkDir + "/app", Provider: "claude", Model: "claude-opus-5-5", Mode: "bypassPermissions",
		Title: "Picker", Prompt: "Pick pear", Labels: map[string]string{"paseo.parent-agent-id": orch}, IdempotencyKey: "picker"})
	if err != nil {
		t.Fatal(err)
	}
	child := made.ID
	const content = `SELECT coalesce(string_agg(item::text, ' ' ORDER BY seq_start), '') FROM transcript_entries WHERE host = 'host-a' AND agent_id = $1`
	wait := func(agent string, want ...string) {
		t.Helper()
		var got string
		for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			got = needsValue[string](t, g.d, content, agent)
			missing := false
			for _, w := range want {
				missing = missing || !strings.Contains(got, w)
			}
			if !missing {
				return
			}
		}
		t.Fatalf("not in time: %q in %s", want, got[:min(len(got), 2000)])
	}
	wait(orch, "echo from the orchestrator", `"completed"`)
	wait(child, "Pick pear", "echo from the child", `"completed"`, "Picked pear.")
	if st, _, _ := g.run(run); st != workflow.Running {
		t.Fatalf("while its agents work the run is %s", st)
	}
	if parent := needsValue[string](t, g.d, "SELECT agent->>'parent_id' FROM workflow_run_agents WHERE run_id = $1 AND agent_id = $2", run, child); parent != orch {
		t.Errorf("the child's parent is %q", parent)
	}
	page := g.page(run)
	for _, id := range []string{orch, child} {
		if !strings.Contains(page, `/hosts/host-a/agents/`+id) {
			t.Errorf("the page has no link to %s", id)
		}
	}
	if code, msg := g.sockMove(run, orch, `{"move":"fail","why":"no trees here"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	close(last)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		a, err := c.InspectAgent(t.Context(), orch)
		if err == nil && a != nil && a.Status == "idle" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the orchestrator did not end its turn: %v", err)
		}
	}
	if got := needsValue[string](t, g.d, content, orch); strings.Contains(got, "last words") {
		t.Fatal("an ended run's credential still sends transcripts")
	}
	g.deliver()
	if _, ok := g.m.Generation(run); ok {
		t.Fatal("the container is still there")
	}
	if got := needsValue[string](t, g.d, content, orch); !strings.Contains(got, "These are the last words.") {
		t.Fatal("the last words went with the container")
	}
	if n := needsValue[int](t, g.d, "SELECT count(*) FROM agents"); n != 0 {
		t.Error("a container's agent is among the host's own")
	}
}
