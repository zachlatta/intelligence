package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/redact"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// watch has w copy its run containers' transcripts until the test ends.
func watchTranscripts(t *testing.T, w *hostclient.Watcher) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.WatchRunTranscripts(ctx) }()
	t.Cleanup(func() { stop(); <-done })
}

// canSend marks host as one whose client sends its containers' transcripts, as its report does.
func canSend(t *testing.T, d dbtest.DB, host string) {
	t.Helper()
	ownerExec(t, d, `UPDATE hosts SET run_transcripts_since = now() - interval '1 day' WHERE name = $1`, host)
}

// guest is an agent as a run container's Paseo daemon lists it.
func guest(id, parent, title, status string) map[string]any {
	a := paseotest.Agent(id, "wks", status)
	a["title"] = title
	a["createdAt"], a["updatedAt"] = time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano)
	a["labels"] = map[string]any{}
	if parent != "" {
		a["labels"] = map[string]any{"paseo.parent-agent-id": parent}
	}
	return a
}

func said(seq int, kind, text string) map[string]any {
	return paseotest.Entry(seq, seq, paseotest.Message(kind, text))
}

// entryTexts is an agent's stored transcript, one line an entry.
func entryTexts(t *testing.T, d dbtest.DB, host, agent string) string {
	t.Helper()
	return needsValue[string](t, d, `SELECT coalesce(string_agg(kind || ':' || CASE WHEN kind = 'tool_call' THEN status ELSE text END, '|' ORDER BY seq_start), '')
		FROM transcript_entries WHERE host = $1 AND agent_id = $2`, host, agent)
}

// A V2 run's agents and what they do show while it works, and stay with their last words however it ends.
func TestRunTranscripts(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"done", "fail", "cancel"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			g := newV2Rig(t)
			canSend(t, g.d, "host-a")
			watchTranscripts(t, g.w)
			wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
			run, _ := g.startedRun(wf, "Prune the trees")
			orch := g.orchestrator(run)
			secret := "ghp_" + strings.Repeat("Q", 36)
			tool := paseotest.ToolCall("Bash", "running")
			tool["detail"] = map[string]string{"type": "shell", "command": "prune --all", "output": ""}
			live := func(status string) {
				g.daemon.SetAgents(guest(orch, "", "Orchestrator "+secret, status), guest("builder-1", orch, "Builder", status))
			}
			g.daemon.SetTimeline("builder-1", "e1", said(1, "user_message", "Prune."), paseotest.Entry(2, 2, tool), said(3, "assistant_message", "Pruning"))
			g.daemon.SetTimeline(orch, "e1", said(1, "user_message", "Run the steps."), said(2, "assistant_message", "A builder prunes."))
			live("running")
			eventually(t, "the live transcripts", func() bool {
				return entryTexts(t, g.d, "host-a", orch) == "user_message:Run the steps.|assistant_message:A builder prunes." &&
					entryTexts(t, g.d, "host-a", "builder-1") == "user_message:Prune.|tool_call:running|assistant_message:Pruning"
			})
			// A tool call that ends after the entry that follows it, and a message that grew.
			tool = paseotest.ToolCall("Bash", "completed")
			tool["detail"] = map[string]string{"type": "shell", "command": "prune --all", "output": "three pruned " + secret}
			g.daemon.SetTimeline("builder-1", "e1", said(1, "user_message", "Prune."), paseotest.Entry(2, 4, tool), paseotest.Entry(3, 5, paseotest.Message("assistant_message", "Pruning done.")))
			eventually(t, "the tool call's end", func() bool {
				return entryTexts(t, g.d, "host-a", "builder-1") == "user_message:Prune.|tool_call:completed|assistant_message:Pruning done."
			})
			if st, _, _ := g.run(run); st != workflow.Running {
				t.Fatalf("the run is %s", st)
			}
			item := needsValue[string](t, g.d, `SELECT string_agg(item::text, '') FROM transcript_entries`) + needsValue[string](t, g.d, `SELECT string_agg(agent::text, '') FROM workflow_run_agents`)
			if strings.Contains(item, secret) || strings.Count(item, redact.Marker) != 2 {
				t.Fatal("a secret of a tool's output or an agent's title is not hidden")
			}
			page := g.page(run)
			for _, want := range []string{`href="/hosts/host-a/agents/` + orch + `">Open the full`, `href="/hosts/host-a/agents/builder-1">Builder</a>`, `<span class="status st-running">running</span>`, `padding-left:1.2rem`} {
				if !strings.Contains(page, want) {
					t.Errorf("the live run's page lacks %s", want)
				}
			}
			agentPage := call(t, g.h, http.MethodGet, "/hosts/host-a/agents/builder-1", "", nil).Body.String()
			if !strings.Contains(agentPage, "Pruning done.") || !strings.Contains(agentPage, `data-live="1"`) || strings.Contains(agentPage, `id="chat"`) || !strings.Contains(agentPage, "in its run&#39;s own container") && !strings.Contains(agentPage, "in its run's own container") {
				t.Error("the live agent's page is not live and read-only")
			}

			switch end {
			case "done":
				g.sockMove(run, orch, `{"move":"next","summary":"built"}`)
				g.deliver()
				g.sockMove(run, orch, `{"move":"done","summary":"checked"}`)
			case "fail":
				g.sockMove(run, orch, `{"move":"fail","why":"the trees are gone"}`)
			case "cancel":
				if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{"reason":"not now"}`, sameOriginFetch); rec.Code/100 != 2 {
					t.Fatal(rec.Body)
				}
			}
			if n := needsValue[int](t, g.d, `SELECT count(*) FROM workflow_runs WHERE id = $1 AND finished_at IS NOT NULL`, run); n != 1 {
				t.Fatal("the run did not end")
			}
			// Its credential is revoked: only the removal can send what it says now.
			g.daemon.SetTimeline(orch, "e1", said(1, "user_message", "Run the steps."), said(2, "assistant_message", "A builder prunes."), said(3, "assistant_message", "The last words."))
			live("idle")
			g.deliver()
			if _, ok := g.m.Generation(run); ok {
				t.Fatal("the container was not removed")
			}
			if got := entryTexts(t, g.d, "host-a", orch); !strings.HasSuffix(got, "|assistant_message:The last words.") {
				t.Fatalf("after the end: %s", got)
			}
			if n := needsValue[int](t, g.d, "SELECT count(*) FROM agents"); n != 0 {
				t.Error("a container's agent is among the host's own")
			}
			if s := needsValue[string](t, g.d, "SELECT string_agg(DISTINCT status, ',') FROM recorded_agents"); s != "closed" {
				t.Errorf("recorded as %s", s)
			}
			// The host's next report leaves them.
			if err := g.reg.Record(t.Context(), hostclient.Report{Name: "host-a", CollectedAt: time.Now(), Paseo: hostclient.PaseoStatus{Connected: true}}, time.Now()); err != nil {
				t.Fatal(err)
			}
			page = g.page(run)
			if !strings.Contains(page, `href="/hosts/host-a/agents/`+orch+`">Open the full`) || strings.Contains(page, "st-running\">running") {
				t.Error("the ended run's page lacks its agents, or has them running")
			}
			_, key := issueAPIKey(t, g.h, wf, "reader")
			var list struct {
				Transcripts []apiTranscriptSummary
				Note        string
			}
			if err := json.Unmarshal(callAPI(t, g.h, http.MethodGet, "/api/workflow-api/runs/"+run+"/transcripts", key, "").Body.Bytes(), &list); err != nil {
				t.Fatal(err)
			}
			if len(list.Transcripts) != 2 || list.Transcripts[0].ID != orch || list.Transcripts[0].EntryCount != 3 || list.Transcripts[1].ParentID != orch || list.Transcripts[1].Depth != 1 || list.Note != "" {
				t.Fatalf("transcripts: %+v", list)
			}
			if got := callAPI(t, g.h, http.MethodGet, "/api/workflow-api/runs/"+run+"/transcripts/"+orch, key, "").Body.String(); !strings.Contains(got, "The last words.") {
				t.Fatalf("transcript: %s", got)
			}
		})
	}
}

// The server away: the run, its moves and its container's removal go on; back, it has it all.
func TestRunTranscriptsWithoutTheServer(t *testing.T) {
	t.Parallel()
	var away, hang atomic.Bool
	var tries atomic.Int32
	g := newV2RigWith(t, func(c *runner.HostConfig, _ string) {
		base := c.Client.Transport
		c.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/container/transcript") {
				tries.Add(1)
				if hang.Load() {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				if away.Load() {
					return nil, errors.New("offline")
				}
			}
			return base.RoundTrip(r)
		})}
	})
	watchTranscripts(t, g.w)
	wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run, _ := g.startedRun(wf, "Prune the trees")
	orch := g.orchestrator(run)
	g.daemon.SetTimeline(orch, "e1", said(1, "user_message", "One."))
	g.daemon.SetAgents(guest(orch, "", "Orchestrator", "running"))
	eventually(t, "the first words", func() bool { return entryTexts(t, g.d, "host-a", orch) == "user_message:One." })
	away.Store(true)
	g.daemon.SetTimeline(orch, "e1", said(1, "user_message", "One."), said(2, "assistant_message", "Two."))
	before := tries.Load()
	eventually(t, "a try", func() bool { return tries.Load() > before })
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built"}`); code != http.StatusOK {
		t.Fatalf("a move while the server takes no transcripts: %d %s", code, msg)
	}
	g.deliver()
	away.Store(false)
	eventually(t, "what was missed", func() bool {
		return entryTexts(t, g.d, "host-a", orch) == "user_message:One.|assistant_message:Two."
	})
	hang.Store(true)
	g.daemon.SetTimeline(orch, "e1", said(1, "user_message", "One."), said(2, "assistant_message", "Two."), said(3, "assistant_message", "Three."))
	before = tries.Load()
	eventually(t, "a try that hangs", func() bool { return tries.Load() > before })
	g.sockMove(run, orch, `{"move":"done","summary":"checked"}`)
	start := time.Now()
	g.deliver()
	if _, ok := g.m.Generation(run); ok || time.Since(start) > 20*time.Second {
		t.Fatalf("the removal waited for a transcript: %s, removed %v", time.Since(start), !ok)
	}
	if st, _, _ := g.run(run); st != workflow.Succeeded {
		t.Fatalf("the run is %s", st)
	}
}

// A run whose host was lost goes on in a new container on another host: the agents of both stay, each where it
// was, and the first container can say nothing more.
func TestRunTranscriptsOfASecondContainer(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	srv := httptest.NewServer(anon(g.h))
	t.Cleanup(srv.Close)
	b := newV2Host(t, g, "host-b", srv.URL, nil)
	canSend(t, g.d, "host-a")
	canSend(t, g.d, "host-b")
	loseHost(t, g, "host-b", 10*time.Minute)
	watchTranscripts(t, g.w)
	def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	def.Host = workflow.HostAuto
	wf := g.workflow("Ship it", def)
	run := g.start(wf, "Prune the trees")
	g.pass()
	g.deliver()
	first := g.orchestrator(run)
	g.daemon.SetTimeline(first, "e1", said(1, "user_message", "From the first."))
	g.daemon.SetAgents(guest(first, "", "Orchestrator one", "running"))
	eventually(t, "the first container's words", func() bool { return entryTexts(t, g.d, "host-a", first) != "" })
	reconnectHost(t, g, "host-b")
	loseHost(t, g, "host-a", 6*time.Minute)
	g.pass()
	deliverHost(t, g, "host-b", b.w)
	// The daemon that stands in for Paseo counts its agents; Paseo's own ids are unique.
	const second = "agent-second"
	ownerExec(t, g.d, "UPDATE workflow_runs SET orchestrator_id = $2 WHERE id = $1", run, second)
	g.daemon.SetTimeline(first, "e1", said(1, "user_message", "From the first."), said(2, "assistant_message", "Too late."))
	b.daemon.SetTimeline(second, "e1", said(1, "user_message", "From the second."))
	b.daemon.SetAgents(guest(second, "", "Orchestrator two", "running"))
	watchTranscripts(t, b.w) // only now, for the id that both daemons gave
	eventually(t, "the second container's words", func() bool { return entryTexts(t, g.d, "host-b", second) != "" })
	page := g.page(run)
	for _, want := range []string{"/hosts/host-a/agents/" + first, "/hosts/host-b/agents/" + second, `href="/hosts/host-b/agents/` + second + `">Open the full`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if s := needsValue[int](t, g.d, `SELECT count(*) FROM transcripts`); s != 2 {
		t.Errorf("%d transcripts", s)
	}
	ref := runner.RunContainerRef{RunID: run, Generation: 0}
	_, err := g.m.PostRunTranscript(t.Context(), ref, "", runner.RunTranscript{Agents: []runner.RunTranscriptAgent{{ID: "late-1", Status: "running"}}})
	var refusal *runner.APIError
	if !errors.As(err, &refusal) || refusal.Status/100 != 4 {
		t.Fatalf("the old container's report: %v", err)
	}
	if got := entryTexts(t, g.d, "host-a", first); got != "user_message:From the first." {
		t.Fatalf("the old container added %s", got)
	}
	_, key := issueAPIKey(t, g.h, wf, "reader")
	if got := callAPI(t, g.h, http.MethodGet, "/api/workflow-api/runs/"+run+"/transcripts/"+first, key, "").Body.String(); !strings.Contains(got, "From the first.") {
		t.Errorf("the first container's transcript: %s", got)
	}
}

// transcriptPoster posts to run's transcript route as the host would, with the container's credential.
type transcriptPoster struct {
	g    *v2Rig
	run  string
	box  string
	gen  int
	hdrs map[string]string
}

func (g *v2Rig) poster(run string) *transcriptPoster {
	g.t.Helper()
	box := needsValue[string](g.t, g.d, "SELECT container_id FROM containers WHERE run_id = $1 AND current", run)
	var st struct {
		Root string `json:"root"`
	}
	b, err := os.ReadFile(filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "run.json"))
	if err != nil || json.Unmarshal(b, &st) != nil || st.Root == "" {
		g.t.Fatalf("no run credential: %v", err)
	}
	h := hostJSON(g.key)
	h[runTokenHeader] = st.Root
	return &transcriptPoster{g: g, run: run, box: box, hdrs: h}
}

func (p *transcriptPoster) post(want int, body string) runner.RunTranscriptAnswer {
	p.g.t.Helper()
	rec := call(p.g.t, anon(p.g.h), http.MethodPost, "/api/v2/runs/"+p.run+"/container/transcript",
		fmt.Sprintf(`{"containerId":%q,"generation":%d,%s}`, p.box, p.gen, body), p.hdrs)
	if rec.Code != want {
		p.g.t.Fatalf("%s: got %d %s, want %d", body[:min(len(body), 200)], rec.Code, rec.Body, want)
	}
	var ans runner.RunTranscriptAnswer
	_ = json.Unmarshal(rec.Body.Bytes(), &ans)
	return ans
}

// entries is a transcript of agent id, one entry a text.
func transcriptJSON(id string, from int, texts ...string) string {
	var b strings.Builder
	for i, s := range texts {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"seqStart":%d,"seqEnd":%d,"item":{"type":"assistant_message","text":%q}}`, from+i, from+i, s)
	}
	return fmt.Sprintf(`"transcript":{"agentId":%q,"epoch":"e1","entries":[%s]}`, id, b.String())
}

// What a container says is taken for its own agents alone: never for one of its host, another run or a bot's
// turn, and only from the container the run has now.
func TestRunTranscriptBinding(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	other, _ := g.startedRun(wf, "Another")
	run, _ := g.startedRun(wf, "Prune the trees")
	o, p := g.poster(other), g.poster(run)
	o.post(200, `"agents":[{"id":"theirs-1","status":"running","title":"Theirs"}]`)
	o.post(200, transcriptJSON("theirs-1", 1, "theirs"))

	// host-a's own agents: one at work, and one of a V1 run that is archived. And a bot's.
	rep := hostclient.Report{Name: "host-a", CollectedAt: time.Now(), Paseo: hostclient.PaseoStatus{Connected: true,
		Workspaces: []hostclient.Workspace{{ID: "w1", Name: "w1"}}, Agents: []hostclient.Agent{{ID: "host-1-agent", WorkspaceID: "w1", Status: "running", Title: "Host's"}}}}
	if err := g.reg.Record(t.Context(), rep, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := g.reg.StoreTranscript(t.Context(), hostclient.TranscriptBatch{Host: "host-a", AgentID: "host-1-agent", Epoch: "e1", Replace: true,
		Entries: []hostclient.TranscriptEntry{{SeqStart: 1, SeqEnd: 1, Item: json.RawMessage(`{"type":"assistant_message","text":"the host's"}`)}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	ownerExec(t, g.d, `INSERT INTO bot_turn_agents (host, agent_id, workspace_id, agent, workspace, captured_at, archived)
		VALUES ('host-a', 'bot-1-agent', 'bw', '{"container_turn":"x","title":"Bot"}', '{"id":"bw"}', now(), true)`)
	ownerExec(t, g.d, `INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-a', 'bot-1-agent', 'e1', now()), ('host-a', 'left-1', 'e1', now())`)
	all := `SELECT string_agg(host || agent_id || epoch || synced_at, ',' ORDER BY agent_id) || (SELECT string_agg(item::text, '' ORDER BY agent_id, seq_start) FROM transcript_entries)
		|| (SELECT string_agg(agent::text || captured_at, '' ORDER BY agent_id) FROM (SELECT agent_id, agent, captured_at FROM workflow_run_agents UNION ALL SELECT agent_id, agent, captured_at FROM bot_turn_agents) x) FROM transcripts`
	before := needsValue[string](t, g.d, all)

	claimed := []string{"theirs-1", "host-1-agent", "bot-1-agent", "left-1", g.orchestrator(other), "../x"}
	var agents []string
	for _, id := range claimed {
		agents = append(agents, fmt.Sprintf(`{"id":%q,"status":"running","title":"Mine"}`, id))
	}
	if ans := p.post(200, `"agents":[`+strings.Join(agents, ",")+`]`); len(ans.Refused) != len(claimed) || len(ans.Cursors) != 0 {
		t.Fatalf("claims: %+v", ans)
	}
	for _, id := range claimed {
		p.post(403, transcriptJSON(id, 1, "mine now"))
		p.post(403, `"append":true,`+transcriptJSON(id, 1, "mine now"))
	}
	if after := needsValue[string](t, g.d, all); after != before {
		t.Fatalf("a claim changed what is not the container's:\n%s\n%s", before, after)
	}

	// Its own: a parent that is not the run's is left out, and it cannot have started before the run.
	ans := p.post(200, `"agents":[{"id":"mine-1","parent":"host-1-agent","status":"running","createdAt":"2001-01-01T00:00:00Z"},{"id":"mine-2","parent":"mine-1","status":"odd"}]`)
	if len(ans.Refused) != 0 {
		t.Fatal(ans)
	}
	if got := needsValue[string](t, g.d, `SELECT string_agg(h.agent_id || '<' || (h.agent->>'parent_id') || ' ' || (h.agent->>'status') || ' ' || ((h.agent->>'created_at')::timestamptz >= r.created_at), ',' ORDER BY h.agent_id)
		FROM workflow_run_agents h JOIN workflow_runs r ON r.id = h.run_id WHERE h.run_id = $1`, run); got != "mine-1< running true,mine-2<mine-1 closed true" {
		t.Fatal(got)
	}
	p.post(200, transcriptJSON("mine-1", 1, "one"))
	if ans := p.post(200, `"append":true,`+strings.Replace(transcriptJSON("mine-1", 2, "two"), `"e1"`, `"e2"`, 1)); !ans.Resend {
		t.Error("an append of another epoch was placed")
	}
	p.post(200, `"append":true,"transcript":{"agentId":"mine-1","epoch":"e1","entries":[{"seqStart":2,"seqEnd":2,"item":{"type":"assistant_message","text":"cut \ud83d"}}]}`)
	if got := entryTexts(t, g.d, "host-a", "mine-1"); got != "assistant_message:one|assistant_message:cut \uFFFD" {
		t.Errorf("half a character: %q", got)
	}
	p.post(400, transcriptJSON("mine-1", 1))
	p.post(400, `"agents":[{"id":"mine-1","status":"idle"}],`+transcriptJSON("mine-1", 1, "x"))
	p.post(413, `"transcript":{"agentId":"mine-1","epoch":"e1","entries":[`+strings.Repeat("{},", runner.MaxBotTranscriptEntries)+`{}]}`)
	// The host's own stream cannot write over a container's agent, nor is it told of it.
	if err := g.reg.StoreTranscript(t.Context(), hostclient.TranscriptBatch{Host: "host-a", AgentID: "mine-1", Epoch: "e9", Replace: true}, time.Now()); err == nil {
		t.Error("the host's own transcripts replaced a container's")
	}
	if cur, err := g.reg.TranscriptCursors(t.Context(), "host-a"); err != nil || cur["mine-1"].Epoch != "" || cur["host-1-agent"].Epoch == "" {
		t.Errorf("the host's cursors: %v %v", cur, err)
	}

	// Another container, generation, run or host; no credential; the guest itself.
	bad := *p
	bad.box = "ir-other-g0"
	bad.post(403, transcriptJSON("mine-1", 1, "x"))
	bad = *p
	bad.gen = 1
	bad.post(409, transcriptJSON("mine-1", 1, "x"))
	bad = *p
	bad.run = other
	bad.post(403, transcriptJSON("theirs-1", 1, "x"))
	bad = *p
	bad.hdrs = hostJSON(g.key)
	bad.post(401, transcriptJSON("mine-1", 1, "x"))
	bad.hdrs[runner.CollectCommandHeader] = run
	bad.post(401, transcriptJSON("mine-1", 1, "x"))
	bad.hdrs = hostJSON(keyOf(t, g.h, "host-b"))
	bad.hdrs[runTokenHeader] = p.hdrs[runTokenHeader]
	bad.post(403, transcriptJSON("mine-1", 1, "x"))
	if code, _ := g.botSock(run, http.MethodPost, "/api/v2/runs/"+run+"/container/transcript", `{}`); code != http.StatusForbidden {
		t.Errorf("the guest reached the route: %d", code)
	}
	// A newer container has replaced it.
	ownerExec(t, g.d, `UPDATE containers SET generation = 1, container_id = container_id || 'x' WHERE run_id = $1`, run)
	p.post(409, transcriptJSON("mine-1", 1, "old"))
	p.post(409, `"agents":[{"id":"mine-3","status":"idle"}]`)
	if got := entryTexts(t, g.d, "host-a", "mine-1"); !strings.HasPrefix(got, "assistant_message:one|") {
		t.Fatal(got)
	}
}

// A new agent is recorded while something else has the run and then wants its container (testAttempt): the two
// wait for each other in turn, never both at once.
func TestRunTranscriptLocksTheRunFirst(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	run, _ := g.startedRun(g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Prune the trees")
	p := g.poster(run)
	tx, err := g.d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM workflow_runs WHERE id = $1 FOR UPDATE`, run); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- call(t, anon(g.h), http.MethodPost, "/api/v2/runs/"+run+"/container/transcript",
			fmt.Sprintf(`{"containerId":%q,"generation":0,"agents":[{"id":"mine-1","status":"running"}]}`, p.box), p.hdrs).Code
	}()
	eventually(t, "the report to wait for the run", func() bool {
		return needsValue[bool](t, g.d, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`)
	})
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM containers WHERE run_id = $1 FOR UPDATE NOWAIT`, run); err != nil {
		t.Errorf("the report holds the container while it waits for the run: %v", err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != http.StatusOK {
		t.Errorf("the report: %d", code)
	}
}

// At a limit what is stored stays, the run's other agents go on, and the page says so.
func TestRunTranscriptLimits(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	canSend(t, g.d, "host-a")
	wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run, _ := g.startedRun(wf, "Prune the trees")
	p := g.poster(run)
	p.post(200, `"agents":[{"id":"long-1","status":"running","title":"Long one"},{"id":"big-1","status":"running","title":"Big one"},{"id":"small-1","status":"running","title":"Small one"},{"id":"late-1","status":"running","title":"Late one"}],"omitted":3`)

	texts := make([]string, runner.MaxBotTranscriptEntries)
	for i := range texts {
		texts[i] = "x"
	}
	if ans := p.post(200, transcriptJSON("long-1", 1, texts...)); ans.Limit != "" {
		t.Fatalf("exactly the most entries: %+v", ans)
	}
	// The last one again is no more entries; the next is.
	if ans := p.post(200, `"append":true,`+transcriptJSON("long-1", runner.MaxBotTranscriptEntries, "grown", "too many")); ans.Limit != "agent" {
		t.Fatalf("one entry more: %+v", ans)
	}
	if ans := p.post(200, transcriptJSON("long-1", 1, "instead")); ans.Limit != "agent" {
		t.Fatalf("in place of a full one: %+v", ans)
	}
	if got := needsValue[string](t, g.d, `SELECT count(*) || ' ' || max(text) FILTER (WHERE seq_start = $1) FROM transcript_entries WHERE agent_id = 'long-1'`, runner.MaxBotTranscriptEntries); got != fmt.Sprintf("%d grown", runner.MaxBotTranscriptEntries) {
		t.Fatalf("kept %s", got)
	}

	mb := strings.Repeat("y", 1<<20-100)
	p.post(200, transcriptJSON("big-1", 1, mb, mb, mb, mb, mb, mb, mb, mb))
	// A message that is sent again as it grows counts once.
	for range 3 {
		p.post(200, `"append":true,`+transcriptJSON("big-1", 8, mb))
	}
	if ans := p.post(200, `"append":true,`+transcriptJSON("big-1", 9, mb, mb, mb, mb, mb, mb, mb)); ans.Limit != "" {
		t.Fatalf("under 16 MB: %+v", ans)
	}
	if ans := p.post(200, `"append":true,`+transcriptJSON("big-1", 16, "still fits", mb, mb)); ans.Limit != "agent" {
		t.Fatalf("over 16 MB: %+v", ans)
	}
	if got := needsValue[bool](t, g.d, `SELECT h.transcript_bytes = x.b AND h.transcript_entries = x.n AND x.n = 17 FROM workflow_run_agents h,
		(SELECT sum(octet_length(item::text)) b, count(*) n FROM transcript_entries WHERE agent_id = 'big-1') x WHERE h.agent_id = 'big-1'`); !got {
		t.Error("the count of what is stored is off")
	}
	p.post(200, transcriptJSON("small-1", 1, "still heard"))
	// The run's own limit.
	ownerExec(t, g.d, `UPDATE workflow_run_agents SET transcript_bytes = $1 WHERE agent_id = 'long-1'`, runner.MaxRunTranscriptBytes-17<<20)
	if ans := p.post(200, transcriptJSON("late-1", 1, "in time", mb, mb)); ans.Limit != "run" {
		t.Fatalf("over the run's: %+v", ans)
	}
	if got := entryTexts(t, g.d, "host-a", "small-1") + "," + needsValue[string](t, g.d, "SELECT min(text) FROM transcript_entries WHERE agent_id = 'late-1'"); got != "assistant_message:still heard,in time" {
		t.Fatal(got)
	}
	ownerExec(t, g.d, `UPDATE hosts SET last_seen = now() WHERE name = 'host-a'`)
	page := g.page(run)
	for _, want := range []string{"The transcript of Long one reached the most that is kept of one agent (8192 entries or 16 MB)", "The transcript of Big one reached",
		"The run&#39;s transcripts reached the most that is kept of one run (64 MB): what these agents did after that is not saved: Late one.", "3 agents more than the 500"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page does not say %q", want)
		}
	}
	if agent := call(t, g.h, http.MethodGet, "/hosts/host-a/agents/big-1", "", nil).Body.String(); !strings.Contains(agent, `id="transcript-limit"`) {
		t.Error("the agent's page does not say that its transcript was cut")
	}
	_, key := issueAPIKey(t, g.h, wf, "reader")
	if got := callAPI(t, g.h, http.MethodGet, "/api/workflow-api/runs/"+run+"/transcripts", key, "").Body.String(); !strings.Contains(got, `"limit":"agent"`) || !strings.Contains(got, `"note":"The transcript of`) {
		t.Errorf("the API does not say so: %s", got)
	}
}

// Where there is nothing to show, the page says why, and links to no agent the server does not know.
func TestRunPageWithoutTranscripts(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run, _ := g.startedRun(wf, "Prune the trees")
	orch := g.orchestrator(run)
	check := func(name, want string) {
		t.Helper()
		page := g.page(run)
		_, note, _ := strings.Cut(page, `id="transcript-note"`)
		note, _, _ = strings.Cut(note, "</p>")
		if want == "" && !strings.Contains(note, " hidden>") || want != "" && (!strings.Contains(note, want) || strings.Contains(note, " hidden>")) {
			t.Errorf("%s: the page says %q, want %q", name, note, want)
		}
		if want != "" && !strings.Contains(page, `id="chat-empty" hidden>`) {
			t.Errorf("%s: it still waits for the agents' first words", name)
		}
		if strings.Contains(page, "/agents/"+orch) {
			t.Errorf("%s: a link to an agent the server does not know", name)
		}
	}
	seen := `UPDATE hosts SET last_seen = now(), stream_id = gen_random_uuid(), run_transcripts_since = NULL WHERE name = 'host-a'`
	ownerExec(t, g.d, seen)
	check("an old client", "client on host-a is too old")
	canSend(t, g.d, "host-a")
	check("nothing yet", "")
	loseHost(t, g, "host-a", 10*time.Minute)
	check("the host is away", "host-a is not connected just now")
	ownerExec(t, g.d, seen)
	canSend(t, g.d, "host-a")

	p := g.poster(run)
	p.post(200, `"unreadable":true`)
	check("the container cannot be read", "cannot be read from the run&#39;s container just now")
	since := needsValue[time.Time](t, g.d, "SELECT (state ->> 'transcripts_unread_since')::timestamptz FROM containers WHERE run_id = $1", run)
	p.post(200, `"unreadable":true`)
	if again := needsValue[time.Time](t, g.d, "SELECT (state ->> 'transcripts_unread_since')::timestamptz FROM containers WHERE run_id = $1", run); !again.Equal(since) {
		t.Error("since when it cannot be read moved")
	}
	p.post(200, `"omitted":0`)
	check("it can again", "")

	g.sockMove(run, orch, `{"move":"fail","why":"no trees"}`)
	g.daemon.SetAgents()
	g.deliver()
	check("ended with nothing saved", "no messages of its agents were saved")
	ownerExec(t, g.d, "UPDATE containers SET state = state || jsonb_build_object('transcripts_unread_since', now()) WHERE run_id = $1", run)
	check("ended while it could not be read", "could not be read from the run&#39;s container before it was removed")
	ownerExec(t, g.d, "UPDATE hosts SET run_transcripts_since = now() + interval '1 minute'")
	check("ended before the host could", "this run ended before host-a sent Intelligence the messages")
}

// The host says when it cannot read a container, and what it says is gone once it can.
func TestRunContainerThatCannotBeRead(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run, _ := g.startedRun(wf, "Prune the trees")
	orch := g.orchestrator(run)
	g.daemon.SetTimeline(orch, "e1", said(1, "user_message", "One."))
	g.daemon.SetAgents(guest(orch, "", "Orchestrator", "running"))
	g.daemon.FailRequest("fetch_agents_request", "not now")
	watchTranscripts(t, g.w)
	unread := func() bool {
		return needsValue[bool](t, g.d, "SELECT state ? 'transcripts_unread_since' FROM containers WHERE run_id = $1", run)
	}
	for deadline := time.Now().Add(40 * time.Second); !unread(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the server was not told")
		}
	}
	g.daemon.FailRequest("fetch_agents_request", "")
	for deadline := time.Now().Add(40 * time.Second); unread() || entryTexts(t, g.d, "host-a", orch) == ""; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("it does not go on")
		}
	}
}

// Who may read a V1 run's transcripts may read a V2 run's, and nobody else.
func TestRunTranscriptAccess(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	wf, wrong := g.workflow("Ship it", def), g.workflow("Another", def)
	run, _ := g.startedRun(wf, "Prune the trees")
	p := g.poster(run)
	p.post(200, `"agents":[{"id":"mine-1","status":"running"}]`)
	p.post(200, transcriptJSON("mine-1", 1, "private words"))
	acct, err := g.h.store.Create(t.Context(), "other-acct", "other-password-123")
	if err != nil {
		t.Fatal(err)
	}
	other := newTestServer(g.h.Handler, g.h.srv, g.h.d, fixtureOf(webtest.NewFixture(t, g.h.store, acct)))
	for _, path := range []string{"/workflow-runs/" + run, "/api/workflow-runs/" + run + "/stream", "/hosts/host-a/agents/mine-1", "/hosts/host-a/agents/mine-1/blocks"} {
		if rec := call(t, other, http.MethodGet, path, "", nil); rec.Code != http.StatusNotFound {
			t.Errorf("another account, %s: %d", path, rec.Code)
		}
		if rec := call(t, anon(g.h), http.MethodGet, path, "", nil); rec.Code/100 == 2 || strings.Contains(rec.Body.String(), "private words") {
			t.Errorf("nobody, %s: %d", path, rec.Code)
		}
	}
	if code, res := sqlPost(t, other, q(`SELECT 1 FROM transcript_entries UNION ALL SELECT 1 FROM workflow_run_agents UNION ALL SELECT 1 FROM recorded_agents`)); code != 200 || len(res.Rows) != 0 {
		t.Errorf("another account's SQL: %d %v", code, res.Rows)
	}
	if code, res := sqlPost(t, g.h, q(`SELECT text FROM transcript_entries WHERE agent_id = 'mine-1'`)); code != 200 || len(res.Rows) != 1 {
		t.Errorf("the account's SQL: %d %v", code, res.Rows)
	}
	_, right := issueAPIKey(t, g.h, wf, "reader")
	_, not := issueAPIKey(t, g.h, wrong, "reader")
	for _, path := range []string{"/api/workflow-api/runs/" + run + "/transcripts", "/api/workflow-api/runs/" + run + "/transcripts/mine-1"} {
		if rec := callAPI(t, g.h, http.MethodGet, path, right, ""); rec.Code != 200 {
			t.Errorf("its workflow's key, %s: %d", path, rec.Code)
		}
		if rec := callAPI(t, g.h, http.MethodGet, path, not, ""); rec.Code != 404 {
			t.Errorf("another workflow's key, %s: %d", path, rec.Code)
		}
		if rec := callAPI(t, g.h, http.MethodGet, path, "", ""); rec.Code != 401 {
			t.Errorf("no key, %s: %d", path, rec.Code)
		}
	}
	// The commands API writes to no container's agent.
	if rec := call(t, g.h, http.MethodPost, "/api/hosts/host-a/commands", `{"kind":"send_message","args":{"agentId":"mine-1","text":"hello"}}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Errorf("a message to a container's agent: %d %s", rec.Code, rec.Body)
	}
}

// A V2 run's page names who reviewed at each gate, with a link to the reviewer once the server knows it.
func TestV2RunPageLinksItsReviewers(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	run, _ := g.startedRun(g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Prune the trees")
	g.poster(run).post(200, `"agents":[{"id":"reviewer-1","status":"idle","title":"Reviewer one","provider":"claude"}]`)
	for _, id := range []string{"reviewer-1", "reviewer-unknown"} {
		ownerExec(t, g.d, `INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, agent_id, log_tail)
			SELECT account_id, id, 1, repeat('a', 40), 'review', 'review', 'pass', $2, 'It holds.' FROM workflow_runs WHERE id = $1`, run, id)
	}
	_, card, ok := strings.Cut(g.page(run), `id="gate-verdicts"`)
	card, _, _ = strings.Cut(card, "</section>")
	if !ok || !strings.Contains(card, `By <a href="/hosts/host-a/agents/reviewer-1">Reviewer one</a>`) || !strings.Contains(card, "By reviewer-unknown,") {
		t.Fatalf("the gates' reviewers: %s", card)
	}
}

// A run's project finder works in a container that the run's own replaces: what it said last is sent as it goes.
func TestTheProjectFindersLastWords(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	run := g.start(g.workflow("Find it", v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."})), "Prune the trees")
	g.pass()
	g.deliver()
	finder := needsValue[string](t, g.d, "SELECT project_agent_id FROM workflow_runs WHERE id = $1", run)
	g.daemon.SetTimeline(finder, "e1", said(1, "user_message", "Find it."), said(2, "assistant_message", "It is the app."))
	g.daemon.SetAgents(guest(finder, "", "Project finder", "idle"))
	g.move(run, `{"move":"project","directory":"`+g.repo+`"}`)
	g.deliver()
	if gen, ok := g.m.Generation(run); !ok || gen != 1 {
		t.Fatalf("generation %d", gen)
	}
	if got := entryTexts(t, g.d, "host-a", finder); got != "user_message:Find it.|assistant_message:It is the app." {
		t.Fatalf("kept %q", got)
	}
	if status := needsValue[string](t, g.d, "SELECT agent->>'status' FROM workflow_run_agents WHERE agent_id = $1", finder); status != "idle" || !strings.Contains(g.page(run), `<span class="status">closed</span>`) {
		t.Error("an agent of a container that is gone is not closed")
	}
}

// Only a run's container that has started is read: not one still starting, and not a bot's turn, which has its
// own way.
func TestOnlyStartedRunContainersAreRead(t *testing.T) {
	t.Parallel()
	var g *v2Rig
	var last []string
	var early atomic.Int32
	g = newV2RigWith(t, func(c *runner.HostConfig, _ string) {
		c.BeforeRemove = func(_ context.Context, ref runner.RunContainerRef, _ string) { last = append(last, ref.RunID) }
		base := c.Client.Transport
		c.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/container") && g != nil && r.Method == http.MethodPost {
				b, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(strings.NewReader(string(b)))
				if strings.Contains(string(b), `"phase":"starting"`) || strings.Contains(string(b), `"phase":"cloning"`) {
					early.Add(int32(len(g.m.TranscriptRuns()) + 1000)) //nolint:gosec // a count of one run
				}
			}
			return base.RoundTrip(r)
		})}
	})
	g.transcriptBot()
	turn, agent := g.askOrchard("Check.")
	if runs := g.m.TranscriptRuns(); len(runs) != 0 {
		t.Errorf("a bot's turn is read as a run: %v", runs)
	}
	g.daemon.SetTimeline(agent, "ep", said(1, "user_message", "Check."), said(2, "assistant_message", "Checked."))
	g.daemon.SetAgents(paseotest.Agent(agent, "wks", "idle"))
	g.waitTurn(turn)
	g.botDeliver()
	run, _ := g.startedRun(g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Prune the trees")
	if n := early.Load(); n == 0 || n%1000 != 0 {
		t.Errorf("read while it starts: %d", n)
	}
	if runs := g.m.TranscriptRuns(); len(runs) != 1 || runs[0].RunID != run {
		t.Errorf("a started run is not read: %v", runs)
	}
	g.sockMove(run, g.orchestrator(run), `{"move":"fail","why":"no trees"}`)
	g.deliver()
	if len(last) != 1 || last[0] != run {
		t.Errorf("last looks at %v, want the run alone", last)
	}
}

// A timeline of more entries than are kept, read by the host's own watcher: the most that is kept is stored, the
// page and the API say that it was cut, and the container's other agents are heard as promptly as before.
func TestRunTranscriptEntryLimitThroughTheWatcher(t *testing.T) {
	t.Parallel()
	const most = runner.MaxBotTranscriptEntries
	for _, n := range []int{most, most + 1, most + 10} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			g := newV2Rig(t)
			canSend(t, g.d, "host-a")
			wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
			run, _ := g.startedRun(wf, "Prune the trees")
			orch := g.orchestrator(run)
			long := make([]map[string]any, n)
			for i := range long {
				long[i] = said(i+1, "assistant_message", "x")
			}
			g.daemon.SetTimeline("long-1", "e1", long...)
			g.daemon.SetTimeline(orch, "e1", said(1, "user_message", "One."))
			g.daemon.SetAgents(guest(orch, "", "Orchestrator", "running"), guest("long-1", orch, "Long one", "running"))
			watchTranscripts(t, g.w)
			var stored int
			for deadline := time.Now().Add(20 * time.Second); stored < most && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				stored = needsValue[int](t, g.d, "SELECT count(*) FROM transcript_entries WHERE agent_id = 'long-1'")
			}
			if stored != most {
				t.Fatalf("stored %d of %d entries, want %d", stored, n, most)
			}
			for i := range 3 {
				word := fmt.Sprintf("Word %d.", i)
				g.daemon.SetTimeline(orch, "e1", said(1, "user_message", "One."), said(2, "assistant_message", word))
				eventually(t, "the other agent's "+word, func() bool { return strings.HasSuffix(entryTexts(t, g.d, "host-a", orch), word) })
			}
			want, note := "", "The transcript of Long one reached the most that is kept of one agent"
			if n > most {
				want = "agent"
			}
			if got := needsValue[string](t, g.d, "SELECT transcript_limit FROM workflow_run_agents WHERE agent_id = 'long-1'"); got != want {
				t.Errorf("of %d entries the limit is %q, want %q", n, got, want)
			}
			ownerExec(t, g.d, "UPDATE hosts SET last_seen = now() WHERE name = 'host-a'")
			_, key := issueAPIKey(t, g.h, wf, "reader")
			api := callAPI(t, g.h, http.MethodGet, "/api/workflow-api/runs/"+run+"/transcripts", key, "").Body.String()
			if said := strings.Contains(g.page(run), note); said != (n > most) {
				t.Errorf("of %d entries, the page's notice: %v", n, said)
			}
			if said := strings.Contains(api, note) && strings.Contains(api, `"limit":"agent"`); said != (n > most) {
				t.Errorf("of %d entries, the API's notice: %v", n, said)
			}
		})
	}
}

// What the server cannot store of one agent, or the daemon cannot read, is tried again later and later for that
// agent alone.
func TestOneAgentsFailuresHoldUpNoOther(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusInternalServerError, http.StatusRequestEntityTooLarge, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			t.Parallel()
			var refused atomic.Int32
			g := newV2RigWith(t, func(c *runner.HostConfig, _ string) {
				base := c.Client.Transport
				c.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
					if strings.HasSuffix(r.URL.Path, "/container/transcript") {
						b, _ := io.ReadAll(r.Body)
						r.Body = io.NopCloser(strings.NewReader(string(b)))
						if strings.Contains(string(b), `"transcript":{"agentId":"bad-1"`) {
							refused.Add(1)
							return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
						}
					}
					return base.RoundTrip(r)
				})}
			})
			run, _ := g.startedRun(g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Prune the trees")
			orch := g.orchestrator(run)
			if status != 0 { // else the daemon has no timeline of it
				g.daemon.SetTimeline("bad-1", "e1", said(1, "assistant_message", "x"))
			}
			g.daemon.SetTimeline(orch, "e1", said(1, "user_message", "One."))
			g.daemon.SetAgents(guest(orch, "", "Orchestrator", "running"), guest("bad-1", orch, "Bad one", "running"))
			reads := func() (n int) {
				for _, r := range g.daemon.Requests("fetch_agent_timeline_request") {
					if r["agentId"] == "bad-1" {
						n++
					}
				}
				return n
			}
			watchTranscripts(t, g.w)
			eventually(t, "a failure", func() bool { return reads() > 0 && (status == 0 || refused.Load() > 0) })
			for i := range 5 {
				word := fmt.Sprintf("Word %d.", i)
				g.daemon.SetTimeline(orch, "e1", said(1, "user_message", "One."), said(2, "assistant_message", word))
				start := time.Now()
				eventually(t, "the other agent's "+word, func() bool { return strings.HasSuffix(entryTexts(t, g.d, "host-a", orch), word) })
				if took := time.Since(start); took > 1500*time.Millisecond {
					t.Fatalf("the other agent waited %s", took)
				}
			}
			if n := reads(); n > 3 {
				t.Errorf("the failing agent was read %d times, at no distance", n)
			}
		})
	}
}
