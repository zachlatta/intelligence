package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestGrimmNewSessionFormHasManagerModelSelector(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	home := get(t, h, "/", nil).Body.String()
	for _, want := range []string{`id="g-new-model"`, `id="g-new-thinking"`, `data-models=`, `claude-opus-5-5`, `gemini-4-neon-medium`} {
		if !strings.Contains(home, want) {
			t.Errorf("new session page missing %q", want)
		}
	}
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","managerProvider":"antigravity","managerModel":"gemini-4-neon-medium"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create with custom manager model: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID, URL string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	ws := stream.command()
	succeed(t, stream, ws, `{"workspaceId":"w-app"}`)
	mgr := stream.command()
	var args hostclient.CreateAgentArgs
	_ = json.Unmarshal(mgr.Args, &args)
	if mgr.Kind != hostclient.CreateAgentKind || args.Provider != "antigravity" || args.Model != "gemini-4-neon-medium" {
		t.Fatalf("manager = %s %s, want antigravity/gemini-4-neon-medium", mgr.Kind, mgr.Args)
	}
	page := get(t, h, created.URL, nil).Body.String()
	if !strings.Contains(page, `id="g-model"`) {
		t.Error("session page missing #g-model active manager model header badge")
	}
}

func TestGrimmSSESendsThreadBeforeStateAndResumesWithLastEventID(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_messages (session_id, account_id, channel, sender, kind, body)
		SELECT s.id, s.account_id, 'thread', 'intelligence', 'notice', 'initial note' FROM grimm_sessions s WHERE s.id = $1`, created.ID); err != nil {
		t.Fatal(err)
	}

	type sseMsg struct {
		id, event, data string
	}
	open := func(lastID string) (<-chan sseMsg, context.CancelFunc) {
		srv := serve(t, h)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/grimm/sessions/"+created.ID+"/stream", nil)
		req.AddCookie(h.(*testServer).cookie)
		if lastID != "" {
			req.Header.Set("Last-Event-ID", lastID)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		if resp.StatusCode != 200 {
			cancel()
			t.Fatalf("stream status %d", resp.StatusCode)
		}
		ch := make(chan sseMsg, 64)
		go func() {
			defer resp.Body.Close()
			sc := bufio.NewScanner(resp.Body)
			sc.Buffer(make([]byte, 1<<20), 8<<20)
			var cur sseMsg
			for sc.Scan() {
				line := sc.Text()
				switch {
				case strings.HasPrefix(line, "id: "):
					cur.id = strings.TrimPrefix(line, "id: ")
				case strings.HasPrefix(line, "event: "):
					cur.event = strings.TrimPrefix(line, "event: ")
				case strings.HasPrefix(line, "data: "):
					cur.data = strings.TrimPrefix(line, "data: ")
					ch <- cur
					cur = sseMsg{}
				}
			}
			close(ch)
		}()
		return ch, cancel
	}

	// First connect: thread must arrive BEFORE state, and carry an SSE id.
	ch1, cancel1 := open("")
	first := <-ch1
	second := <-ch1
	cancel1()
	if first.event != "thread" || second.event != "state" {
		t.Fatalf("event order = %q then %q, want thread before state", first.event, second.event)
	}
	if first.id == "" || second.id == "" {
		t.Fatalf("missing SSE id: first=%q second=%q", first.id, second.id)
	}
	if !strings.Contains(first.data, `"reset":true`) || !strings.Contains(first.data, "initial note") {
		t.Fatalf("first thread = %s", first.data)
	}

	// Add a second message while disconnected, then reconnect with Last-Event-ID.
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_messages (session_id, account_id, channel, sender, kind, body)
		SELECT s.id, s.account_id, 'thread', 'intelligence', 'notice', 'resumed note' FROM grimm_sessions s WHERE s.id = $1`, created.ID); err != nil {
		t.Fatal(err)
	}
	ch2, cancel2 := open(first.id)
	defer cancel2()
	resumed := <-ch2
	if resumed.event != "thread" {
		t.Fatalf("resumed first event = %q, want thread", resumed.event)
	}
	if strings.Contains(resumed.data, `"reset":true`) {
		t.Fatalf("resumed stream unexpectedly sent reset:true: %s", resumed.data)
	}
	if !strings.Contains(resumed.data, "resumed note") || strings.Contains(resumed.data, "initial note") {
		t.Fatalf("resumed thread should contain only the new item: %s", resumed.data)
	}
}

func TestGrimmJSReasoningOptimisticSendAndRosterTimestamps(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm_stream.test.ts", "live reasoning")
}

func TestGrimmMobileCSSKeepsManagerModelVisible(t *testing.T) {
	t.Parallel()
	css := string(grimmCSS)
	idx := strings.Index(css, "@media (max-width: 780px)")
	if idx < 0 {
		t.Fatal("missing mobile media query in grimm.css")
	}
	mobile := css[idx:]
	if strings.Contains(mobile, ".g-model { display: none") || strings.Contains(mobile, ".g-model,") && strings.Contains(mobile, "display: none") {
		t.Fatalf("M4: .g-model must remain visible on mobile (<=780px):\n%s", mobile)
	}
}

func TestGrimmSSEEmitsIncrementalDeltaOnGrowingReply(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	succeed(t, stream, stream.command(), `{"agentId":"mgr-1"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"Hi"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post: %d %s", rec.Code, rec.Body)
	}
	rep := wfReport()
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Status: "running", CreatedAt: time.Now()})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	events, cancel := openSSE(t, h, "/api/grimm/sessions/"+created.ID+"/stream")
	defer cancel()
	now := time.Now()
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1", Replace: true,
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 1, SeqEnd: 1, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"Hello"}`)},
		},
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	deadline := time.After(10 * time.Second)
	for {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], "Hello") {
				goto sentFirst
			}
		case <-deadline:
			t.Fatal("never saw initial Hello")
		}
	}
sentFirst:
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1",
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 1, SeqEnd: 2, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"Hello world"}`)},
		},
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	for {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], `"deltas"`) && strings.Contains(e[1], `"append":" world"`) {
				if strings.Contains(e[1], `"Hello world"`) {
					t.Fatalf("M1: expected incremental delta suffix only, got full body: %s", e[1])
				}
				return
			}
		case <-deadline:
			t.Fatal("M1: never saw incremental delta event for growing reply")
		}
	}
}

func TestGrimmNewSessionFormOmitsDisabledManagerProviders(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	rep := wfReport()
	rep.Paseo.Providers = []hostclient.Provider{
		{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Label: "Claude Opus 5.5"}}},
		{Name: "muse", Available: true, Models: []hostclient.Model{{ID: "muse-disabled-model", Label: "Muse"}}},
	}
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	home := get(t, h, "/", nil).Body.String()
	if !strings.Contains(home, `claude-opus-5-5`) {
		t.Fatal("new session page missing the default manager model")
	}
	if strings.Contains(home, `muse-disabled-model`) {
		t.Error("new session page offers a disabled provider's model")
	}
}

func TestGrimmSSEReconcilesMultiToolTurnAndTurnEnd(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	succeed(t, stream, stream.command(), `{"agentId":"mgr-1"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"Status?"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{}`)
	rep := wfReport()
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Status: "running", CreatedAt: time.Now()})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	events, cancel := openSSE(t, h, "/api/grimm/sessions/"+created.ID+"/stream")
	defer cancel()

	now := time.Now().UTC()
	fullEarly := "Checked the build status and found a failed tool call."
	fullFinal := "The widget build (deadbeef) finished all checks cleanly. Every verification step passed without warnings."

	// 1. Stream multi-tool turn: partial assistant_message at seq 10, then tool calls (including failed) and reasoning at seq 11..13,
	//    then final partial assistant_message at seq 14 ("The widget bui").
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1", Replace: true,
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 10, SeqEnd: 10, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"Checked"}`)},
			{SeqStart: 11, SeqEnd: 11, At: now.Add(time.Second), Item: json.RawMessage(`{"type":"tool_call","callId":"c1","name":"Bash","status":"failed","detail":{"type":"shell","command":"false"}}`)},
			{SeqStart: 12, SeqEnd: 12, At: now.Add(2 * time.Second), Item: json.RawMessage(`{"type":"reasoning","text":"Investigating failed check"}`)},
			{SeqStart: 13, SeqEnd: 13, At: now.Add(3 * time.Second), Item: json.RawMessage(`{"type":"tool_call","callId":"c2","name":"Bash","status":"completed","detail":{"type":"shell","command":"echo ok"}}`)},
			{SeqStart: 14, SeqEnd: 14, At: now.Add(4 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"The widget bui"}`)},
		},
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	deadline := time.After(10 * time.Second)
	for {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], "The widget bui") {
				goto sawPartial
			}
		case <-deadline:
			t.Fatal("never saw initial partial assistant message")
		}
	}
sawPartial:
	// 2. Repair earlier seq 10 (whose seq < lastSeq=14!) and grow seq 14 to fullFinal.
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1",
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 10, SeqEnd: 10, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"` + fullEarly + `"}`)},
			{SeqStart: 14, SeqEnd: 15, At: now.Add(4 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"` + fullFinal + `"}`)},
		},
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	sawEarlyUpdate := false
	sawFinalDelta := false
	for !sawEarlyUpdate || !sawFinalDelta {
		select {
		case e := <-events:
			if e[0] == "thread" {
				if strings.Contains(e[1], "found a failed tool call") {
					sawEarlyUpdate = true
				}
				if strings.Contains(e[1], "finished all checks cleanly") {
					sawFinalDelta = true
				}
			}
		case <-deadline:
			t.Fatalf("missing updates: sawEarlyUpdate=%v sawFinalDelta=%v", sawEarlyUpdate, sawFinalDelta)
		}
	}

	// 3. Manager finishes turn -> idle. Server must push full final items (not deltas) on turn end.
	repIdle := wfReport()
	repIdle.Paseo.Agents = append(repIdle.Paseo.Agents, hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Status: "idle", CreatedAt: time.Now()})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &repIdle}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	sawFullOnIdle := false
	for !sawFullOnIdle {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], fullFinal) && strings.Contains(e[1], `"items"`) {
				sawFullOnIdle = true
			}
		case <-deadline:
			t.Fatal("server did not push full reconciled assistant_message item when manager went idle")
		}
	}
}

func TestGrimmJSReconcilesTruncatedRepliesOnTurnEndResumeAndDeltaDrift(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm_stream.test.ts", "truncated reply")
}

func TestGrimmSSEReconcilesLongMultiToolTurnAndPageReload(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	stream := grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	succeed(t, stream, stream.command(), `{"agentId":"mgr-1"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"Audit everything"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{}`)

	rep := wfReport()
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Status: "running", CreatedAt: time.Now()})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	events, cancel := openSSE(t, h, "/api/grimm/sessions/"+created.ID+"/stream")
	defer cancel()

	// Use timestamps after the human message so all entries belong to the current turn.
	now := time.Now().UTC().Add(time.Second)
	earlyPartial := "Early p"
	earlyFull := "Early full message with complete findings before sixty-plus interleaved rows."
	finalPartial := "The widget bui"
	finalFull := "The widget build (deadbeef) finished all checks cleanly. All sixty-plus tool calls finished cleanly."

	// Build a long multi-tool turn: 1 early assistant_message (seq 10), 62 interleaved tool_call/reasoning
	// entries spanning seqs 12..134 (>120 seqs, >60 rows), and 1 final assistant_message (seq 140).
	entries := []hostclient.TranscriptEntry{
		{SeqStart: 10, SeqEnd: 10, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"` + earlyPartial + `"}`)},
	}
	for i := 0; i < 62; i++ {
		seq := 12 + i*2
		at := now.Add(time.Duration(i+1) * 10 * time.Millisecond)
		if i%5 == 0 {
			entries = append(entries, hostclient.TranscriptEntry{
				SeqStart: seq, SeqEnd: seq + 1, At: at,
				Item: json.RawMessage(`{"type":"reasoning","text":"Checking step"}`),
			})
		} else {
			status := "completed"
			if i == 7 {
				status = "failed"
			}
			entries = append(entries, hostclient.TranscriptEntry{
				SeqStart: seq, SeqEnd: seq + 1, At: at,
				Item: json.RawMessage(`{"type":"tool_call","callId":"c` + strings.Repeat("x", 0) + jsonInt(i) + `","name":"Bash","status":"` + status + `","detail":{"type":"shell","command":"echo step"}}`),
			})
		}
	}
	entries = append(entries, hostclient.TranscriptEntry{
		SeqStart: 140, SeqEnd: 140, At: now.Add(2 * time.Second),
		Item: json.RawMessage(`{"type":"assistant_message","text":"` + finalPartial + `"}`),
	})

	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1", Replace: true,
		Entries: entries,
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	// Also interleave a notice row in grimm_messages during the turn.
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_messages (session_id, account_id, channel, sender, kind, body)
		SELECT s.id, s.account_id, 'thread', 'intelligence', 'notice', 'mid-turn notice' FROM grimm_sessions s WHERE s.id = $1`, created.ID); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(10 * time.Second)
	for {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], finalPartial) {
				goto sawLongPartial
			}
		case <-deadline:
			t.Fatal("never saw initial partial final reply")
		}
	}
sawLongPartial:
	// Repair both the early assistant_message (seq 10, >120 seqs behind seq 140) and final assistant_message (seq 140).
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1",
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 10, SeqEnd: 11, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"` + earlyFull + `"}`)},
			{SeqStart: 140, SeqEnd: 141, At: now.Add(2 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"` + finalFull + `"}`)},
		},
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	// Manager finishes turn -> idle. Server must reconcile EVERY assistant_message in the entire turn,
	// including seq 10 (>60 rows and >120 seqs before the end) and seq 140.
	repIdle := wfReport()
	repIdle.Paseo.Agents = append(repIdle.Paseo.Agents, hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Status: "idle", CreatedAt: time.Now()})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &repIdle}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	sawEarlyFull, sawFinalFull := false, false
	for !sawEarlyFull || !sawFinalFull {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], `"items"`) {
				if strings.Contains(e[1], earlyFull) {
					sawEarlyFull = true
				}
				if strings.Contains(e[1], finalFull) {
					sawFinalFull = true
				}
			}
		case <-deadline:
			t.Fatalf("turn-end reconciliation missed assistant messages in >60-row turn: sawEarlyFull=%v sawFinalFull=%v", sawEarlyFull, sawFinalFull)
		}
	}

	// Page reload: a fresh SSE connection (no Last-Event-ID) gets reset:true with both full messages from DB.
	reloadEvents, cancelReload := openSSE(t, h, "/api/grimm/sessions/"+created.ID+"/stream")
	defer cancelReload()
	select {
	case e := <-reloadEvents:
		if e[0] != "thread" || !strings.Contains(e[1], `"reset":true`) {
			t.Fatalf("reload first event = %q %s, want thread reset:true", e[0], e[1])
		}
		if !strings.Contains(e[1], earlyFull) || !strings.Contains(e[1], finalFull) {
			t.Fatalf("page reload snapshot missing full assistant messages: early=%v final=%v",
				strings.Contains(e[1], earlyFull), strings.Contains(e[1], finalFull))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for reload SSE snapshot")
	}

	// Verify the client reconcileThread() SQL query against real Postgres via /api/sql:
	// it must return BOTH earlyFull (seq 10, >60 rows back) and finalFull (seq 140).
	reconcileSQL := `SELECT to_jsonb(t) FROM grimm_thread t WHERE t.session_id = '` + created.ID + `' AND (` +
		`(t.kind = 'assistant_message' AND t.at >= coalesce((SELECT max(h.at) FROM grimm_thread h WHERE h.session_id = '` + created.ID + `' AND h.kind = 'human'), '-infinity'::timestamptz))` +
		` OR (t.kind = 'assistant_message' AND t.item_id IN ('t1.10','t1.140'))` +
		` OR t.item_id IN (SELECT r.item_id FROM grimm_thread r WHERE r.session_id = '` + created.ID + `' ORDER BY r.at DESC, r.item_id DESC LIMIT 50)` +
		`) ORDER BY t.at, t.item_id`
	sqlBody, _ := json.Marshal(map[string]string{"query": reconcileSQL})
	sqlRec := call(t, h, "POST", "/api/sql", string(sqlBody), sameOriginFetch)
	if sqlRec.Code != http.StatusOK {
		t.Fatalf("/api/sql reconcile query failed: %d %s", sqlRec.Code, sqlRec.Body)
	}
	if !strings.Contains(sqlRec.Body.String(), earlyFull) || !strings.Contains(sqlRec.Body.String(), finalFull) {
		t.Fatalf("/api/sql reconcile query missed assistant messages in >60-row turn: early=%v final=%v",
			strings.Contains(sqlRec.Body.String(), earlyFull), strings.Contains(sqlRec.Body.String(), finalFull))
	}
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestGrimmJSReconcilesLongMultiToolTurnOnTurnEndReloadAndResume(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm_stream.test.ts", "67-row turn")
}
