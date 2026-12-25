package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const agentA1 = "a1000000-0000-4000-8000-000000000001"

func batch(replace bool, epoch string, entries ...hostclient.TranscriptEntry) hostclient.TranscriptBatch {
	return hostclient.TranscriptBatch{Host: "host-1", AgentID: agentA1, Epoch: epoch, Replace: replace, Entries: entries}
}

func tentry(start int, item string) hostclient.TranscriptEntry {
	return hostclient.TranscriptEntry{SeqStart: start, SeqEnd: start, Provider: "claude", At: t0.Add(time.Duration(start) * time.Minute), Item: json.RawMessage(item)}
}

func reported(t *testing.T) http.Handler {
	t.Helper()
	h, _ := dbServer(t)
	sendReport(t, h, sampleReport)
	return h
}

func TestTranscriptPageShowsEntriesEscaped(t *testing.T) {
	t.Parallel()
	h := reported(t)
	sendBatch(t, h, batch(true, "ep1",
		tentry(1, `{"type":"user_message","text":"fix the <b>login</b>"}`),
		tentry(2, `{"type":"reasoning","text":"thinking hard"}`),
		tentry(3, `{"type":"tool_call","callId":"c","name":"Bash","status":"failed","detail":{"input":{"command":"ls <x>"}},"error":"exit 1"}`),
		tentry(4, `{"type":"assistant_message","text":"done"}`)))
	rec := get(t, h, "/hosts/host-1/agents/"+agentA1, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{"Fix the &lt;b&gt;login&lt;/b&gt; page", "fix the &lt;b&gt;login&lt;/b&gt;", "thinking hard",
		"Bash", "failed", "ls &lt;x&gt;", "done", "Login fix"} {
		if !strings.Contains(page, want) {
			t.Errorf("transcript page misses %q", want)
		}
	}
	if strings.Contains(page, "<b>login</b>") || strings.Contains(page, "ls <x>") {
		t.Errorf("transcript content must be escaped")
	}
	if strings.Index(page, "fix the &lt;b&gt;") > strings.Index(page, ">done<") {
		t.Errorf("entries should read oldest first")
	}
}

func TestTranscriptPageSaysWhyThereIsNone(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rep := sampleReport
	rep.Paseo.Agents = append([]hostclient.Agent(nil), rep.Paseo.Agents...)
	rep.Paseo.Agents[1].Status = "closed"
	sendReport(t, h, rep)
	rec := get(t, h, "/hosts/host-1/agents/"+rep.Paseo.Agents[1].ID, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "closed before") {
		t.Errorf("a closed agent with no transcript should say why: %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `id="chat"`) || !strings.Contains(rec.Body.String(), `id="archive"`) {
		t.Error("live closed agent lost its controls")
	}
	if rec := get(t, h, "/hosts/host-1/agents/nope", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown agent: %d, want 404", rec.Code)
	}
}

func TestHomePageLinksAgentsToTranscripts(t *testing.T) {
	t.Parallel()
	h := reported(t)
	sendBatch(t, h, batch(true, "ep1", tentry(1, `{"type":"user_message","text":"hi"}`)))
	page := get(t, h, "/hosts", nil).Body.String()
	if !strings.Contains(page, `href="/hosts/host-1/agents/`+agentA1+`"`) {
		t.Errorf("home page should link each agent to its transcript")
	}
}

func TestTranscriptPageShowsWhenTheAgentIsWorking(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rep := sampleReport
	rep.Paseo.Agents = append([]hostclient.Agent(nil), rep.Paseo.Agents...)
	rep.Paseo.Agents[0].LastUserMessageAt = t0.Add(-3 * time.Minute)
	sendReport(t, h, rep)

	page := get(t, h, "/hosts/host-1/agents/"+agentA1, nil).Body.String()
	for _, want := range []string{`<span id="working" class="working" title="The agent is working">`, `data-since="` + t0.Add(-3*time.Minute).UTC().Format(time.RFC3339) + `"`,
		`<title>● Fix the`, `class="spinner"`} {
		if !strings.Contains(page, want) {
			t.Errorf("a running agent's page misses %q", want)
		}
	}

	idle := get(t, h, "/hosts/host-1/agents/"+rep.Paseo.Agents[1].ID, nil).Body.String()
	if !strings.Contains(idle, `<span id="working" class="working" title="The agent is working" hidden>`) || strings.Contains(idle, "<title>●") {
		t.Errorf("an idle agent's page should hide the working indicator")
	}
}

// A page link from before dev boxes were called hosts goes to the same page under /hosts.
func TestDevboxPagesMovedToHosts(t *testing.T) {
	t.Parallel()
	h := reported(t)
	rec := get(t, h, "/devboxes/host-1/agents/"+agentA1+"?x=1", nil)
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/hosts/host-1/agents/"+agentA1+"?x=1" {
		t.Fatalf("status %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}
}

// An agent's page reads only its own workspace, not every host's agents: production's agent pages
// read all 6,109 recorded agents (2.6 s) to find one (2026-12-01).
func TestAgentWorkspaceReadsOnlyTheAgentsWorkspace(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, sampleReport)
	reg := fleet.New(d.Owner)
	agent, ws, siblings, err := reg.AgentWorkspace(t.Context(), "host-1", agentA1)
	if err != nil {
		t.Fatal(err)
	}
	if agent == nil || ws == nil || agent.ID != agentA1 || ws.ID != "w-app" || ws.Name != "Login fix" || len(ws.Agents) != 2 {
		t.Fatalf("agent %+v in workspace %+v", agent, ws)
	}
	if len(siblings) != 1 || siblings[0].ID != "a3000000-0000-4000-8000-000000000003" {
		t.Fatalf("siblings = %+v, want the Audit agent alone", siblings)
	}
	for _, missing := range [][2]string{{"host-1", "a9000000-0000-4000-8000-000000000009"}, {"host-2", agentA1}} {
		agent, ws, _, err := reg.AgentWorkspace(t.Context(), missing[0], missing[1])
		if err != nil || agent != nil || ws != nil {
			t.Errorf("%s/%s: agent %+v, workspace %+v, err %v; want none", missing[0], missing[1], agent, ws, err)
		}
	}
	// the page still finds it and its sibling
	page := get(t, h, "/hosts/host-1/agents/"+agentA1, nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Audit") {
		t.Fatalf("agent page: %d", page.Code)
	}
	if rec := get(t, h, "/hosts/host-1/agents/a9000000-0000-4000-8000-000000000009", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown agent page: %d, want 404", rec.Code)
	}
}

// A long transcript's page renders its latest entries only, so its first byte does not wait on
// the whole transcript (one of about 4,000 entries took seconds in production): the earlier ones
// load a page at a time from a button at the top. Its counts are still the whole transcript's.
func TestTranscriptPageRendersOnlyItsLatestEntries(t *testing.T) {
	t.Parallel()
	h := reported(t)
	total := transcriptPageEntries*2 + 50
	var es []hostclient.TranscriptEntry
	for i := 1; i <= total; i++ {
		kind := "assistant_message"
		if i%10 == 0 {
			kind = "user_message"
		}
		es = append(es, tentry(i, fmt.Sprintf(`{"type":%q,"text":"message-%04d"}`, kind, i)))
	}
	for i := 0; i < len(es); i += 200 {
		sendBatch(t, h, batch(i == 0, "ep1", es[i:min(i+200, len(es))]...))
	}
	msg := func(i int) string { return fmt.Sprintf("message-%04d", i) }
	first := total - transcriptPageEntries + 1
	page := get(t, h, "/hosts/host-1/agents/"+agentA1, nil).Body.String()
	for _, want := range []string{msg(first), msg(total), fmt.Sprintf(`data-before="%d"`, first),
		fmt.Sprintf("%d entries", total), fmt.Sprintf("%d turns", total/10)} {
		if !strings.Contains(page, want) {
			t.Errorf("page misses %q", want)
		}
	}
	if strings.Contains(page, msg(first-1)) || strings.Contains(page, msg(1)) {
		t.Error("page rendered entries before its latest ones")
	}

	base := "/hosts/host-1/agents/" + agentA1 + "/blocks?before="
	earlier := get(t, h, base+strconv.Itoa(first), nil)
	if earlier.Code != http.StatusOK || earlier.Header().Get("X-Epoch") != "ep1" {
		t.Fatalf("earlier blocks: %d, epoch %q", earlier.Code, earlier.Header().Get("X-Epoch"))
	}
	next := first - transcriptPageEntries
	body := earlier.Body.String()
	if !strings.Contains(body, msg(first-1)) || !strings.Contains(body, msg(next)) || strings.Contains(body, msg(first)) ||
		strings.Contains(body, msg(next-1)) || !strings.Contains(body, fmt.Sprintf(`data-before="%d"`, next)) {
		t.Errorf("earlier blocks should be the page before seq %d, with a button for the rest", first)
	}
	oldest := get(t, h, base+strconv.Itoa(next), nil).Body.String()
	if !strings.Contains(oldest, msg(1)) || !strings.Contains(oldest, msg(next-1)) || strings.Contains(oldest, msg(next)) ||
		strings.Contains(oldest, "data-before") {
		t.Error("the oldest page should hold the rest, with no button")
	}
	// a live page's tail is unchanged
	if tail := get(t, h, "/hosts/host-1/agents/"+agentA1+"/blocks?from="+strconv.Itoa(total-1), nil).Body.String(); !strings.Contains(tail, msg(total)) ||
		strings.Contains(tail, msg(total-2)) || strings.Contains(tail, "data-before") {
		t.Error("the live tail changed")
	}
}

// A host may be newer than its server: a transcript frame with a field the server does not know, as wholeAt once was,
// and with no entries, is stored and changes nothing. The frame is written as such a host writes it.
func TestAStreamTakesATranscriptFrameFromANewerHost(t *testing.T) {
	t.Parallel()
	h := reported(t)
	sendBatch(t, h, batch(true, "ep1", tentry(1, `{"type":"assistant_message","text":"done"}`)))
	b := openStream(t, h, "host-1")
	ctx, cancel := context.WithTimeout(t.Context(), streamWait)
	defer cancel()
	raw := `{"type":"transcript","id":7,"transcript":{"host":"host-1","agentId":"` + agentA1 + `","epoch":"ep1","replace":false,"entries":null,
		"wholeAt":"` + t0.Format(time.RFC3339) + `","someLaterField":{"a":1}},"anotherLaterField":true}`
	if err := b.conn.Write(ctx, websocket.MessageText, []byte(raw)); err != nil {
		t.Fatal(err)
	}
	for {
		ack, err := hostclient.ReadFrame(ctx, b.conn)
		if err != nil {
			t.Fatal(err)
		}
		if ack.Type != hostclient.AckFrame {
			continue
		}
		if ack.ID != 7 || ack.Error != "" || ack.Code != "" {
			t.Fatalf("ack = %+v", ack)
		}
		break
	}
	if page := get(t, h, "/hosts/host-1/agents/"+agentA1, nil).Body.String(); !strings.Contains(page, ">done<") {
		t.Error("the transcript lost its entry")
	}
}
