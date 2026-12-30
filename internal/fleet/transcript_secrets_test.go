package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/redact"
)

const (
	madeUpPass = "madeup-Pass1"
	dbURL      = "postgres://app:" + madeUpPass + "@db.example.com:5432/app"
	proposalID = "00000000-0000-4000-8000-000000000001"
	embedPage  = "https://app.example.com/embed/workflow-proposals/" + proposalID
)

// embedTok has the shape of an embed link's token, and a signature no key made.
var embedTok = "v1.7.1700000000000.1700086400." + strings.Repeat("Zz9_", 10) + "Zz9"

func toolItem(t *testing.T, detail map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"type": "tool_call", "callId": "c1", "name": "Bash", "status": "completed", "detail": detail})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func storedItem(t *testing.T, r *Registry, agent string, seq int) Entry {
	t.Helper()
	e, err := r.TranscriptEntry(ctx, "host-1", agent, seq)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{madeUpPass, "Zz9_", "v1.7.17"} {
		if strings.Contains(string(e.Item), secret) || strings.Contains(e.Text, secret) {
			t.Errorf("seq %d still holds %q: %s", seq, secret, e.Item)
		}
	}
	if !strings.Contains(string(e.Item), redact.Marker) {
		t.Errorf("seq %d shows nothing hidden: %s", seq, e.Item)
	}
	return e
}

func TestTranscriptHidesSecrets(t *testing.T) {
	t.Parallel()
	r := New(dbtest.New(t).Owner)
	record(t, r, full(), time.Now())
	storeT(t, r, hostclient.TranscriptBatch{Host: "host-1", AgentID: "a1", Epoch: "ep1", Replace: true, Entries: []hostclient.TranscriptEntry{
		entry(1, 1, toolItem(t, map[string]any{"type": "shell", "command": "env", "output": "A=1\nDATABASE_URL=" + dbURL + "\nB=2"})),
		entry(2, 2, `{"type":"assistant_message","text":"it is `+dbURL+`"}`),
		entry(3, 3, toolItem(t, map[string]any{"type": "shell", "output": "\x00 " + dbURL})),
	}})
	if e := storedItem(t, r, "a1", 1); !strings.Contains(string(e.Item), `A=1\nDATABASE_URL=postgres://app:`+redact.Marker+`@db.example.com:5432/app\nB=2`) || e.Tool != "Bash" || e.Status != "completed" {
		t.Errorf("what is around the secret changed: %s", e.Item)
	}
	if e := storedItem(t, r, "a1", 2); e.Text != "it is postgres://app:"+redact.Marker+"@db.example.com:5432/app" {
		t.Errorf("text = %q", e.Text)
	}
	storedItem(t, r, "a1", 3)
}

// The token of a T3 pairing link goes from what was said, a tool's input and its output; the link's other parts stay.
func TestTranscriptHidesPairingTokens(t *testing.T) {
	t.Parallel()
	r := New(dbtest.New(t).Owner)
	record(t, r, full(), time.Now())
	code := strings.Repeat("QX7Z", 3) // made up
	web := "https://box.example.com:3773/pair?a=1#token=" + code + "&b=2"
	app := "t3code://pair?pairingUrl=https%3A%2F%2Fbox.example.com%2Fpair%23token%3D" + code + "&label=desk"
	safe := "https://example.com/docs?token=kept"
	storeT(t, r, hostclient.TranscriptBatch{Host: "host-1", AgentID: "a1", Epoch: "ep1", Replace: true, Entries: []hostclient.TranscriptEntry{
		entry(1, 1, `{"type":"user_message","text":"open `+web+` or `+app+`, see `+safe+`"}`),
		entry(2, 2, toolItem(t, map[string]any{"type": "shell", "command": "open '" + web + "'", "output": "App link: " + app + "\n" + safe})),
		entry(3, 3, `{"type":"assistant_message","text":"[Pair](`+web+`)"}`),
	}})
	hide := func(s string) string { return strings.ReplaceAll(s, code, redact.Marker) }
	if e := storedItem(t, r, "a1", 1); e.Text != hide("open "+web+" or "+app+", see "+safe) {
		t.Errorf("text = %q", e.Text)
	}
	var tool struct {
		Detail struct{ Command, Output string }
	}
	if err := json.Unmarshal(storedItem(t, r, "a1", 2).Item, &tool); err != nil || tool.Detail.Command != hide("open '"+web+"'") || tool.Detail.Output != hide("App link: "+app+"\n"+safe) {
		t.Errorf("tool = %+v, %v", tool, err)
	}
	if e := storedItem(t, r, "a1", 3); e.Text != hide("[Pair]("+web+")") {
		t.Errorf("text = %q", e.Text)
	}
	var kept int
	if err := r.p.QueryRow(ctx, `SELECT count(*) FROM transcript_entries e WHERE strpos(e::text, $1) > 0`, code).Scan(&kept); err != nil || kept != 0 {
		t.Errorf("%d entries hold the token, %v", kept, err)
	}
}

func TestTranscriptHidesEmbedTokens(t *testing.T) {
	t.Parallel()
	r := New(dbtest.New(t).Owner)
	record(t, r, full(), time.Now())
	link := embedPage + "?token=" + embedTok
	signoff := "https://app.example.com/embed/signoffs/" + proposalID + `?ask=7\u0026token=` + embedTok
	storeT(t, r, hostclient.TranscriptBatch{Host: "host-1", AgentID: "a1", Epoch: "ep1", Replace: true, Entries: []hostclient.TranscriptEntry{
		entry(1, 1, toolItem(t, map[string]any{"type": "unknown", "output": map[string]any{"id": proposalID, "embedURL": link}})),
		entry(2, 2, toolItem(t, map[string]any{"type": "unknown", "output": map[string]any{"embedUrl": link, "embed_url": link}})),
		entry(3, 3, toolItem(t, map[string]any{"type": "shell", "command": "pdw call intelligence__show_proposal", "output": `{"id":"` + proposalID + `","embedURL":"` + link + `"}`})),
		entry(4, 4, toolItem(t, map[string]any{"type": "shell", "command": "pdw call intelligence__show_signoff", "output": `{"id":"` + proposalID + `","embedURL":"` + signoff + `"}`})),
		entry(5, 5, `{"type":"assistant_message","text":"Open `+link+` now"}`),
	}})
	for seq := 1; seq <= 5; seq++ {
		if e := storedItem(t, r, "a1", seq); !strings.Contains(string(e.Item), proposalID) {
			t.Errorf("seq %d lost its id: %s", seq, e.Item)
		}
	}
	// the output of a shell call is still JSON a card reads
	var item struct {
		Detail struct{ Output string }
	}
	e := storedItem(t, r, "a1", 4)
	if err := json.Unmarshal(e.Item, &item); err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(item.Detail.Output), &out); err != nil || out["id"] != proposalID {
		t.Errorf("output %q: %v", item.Detail.Output, err)
	}
}

func TestTranscriptStaysHiddenWhenAnEntryIsSentAgain(t *testing.T) {
	t.Parallel()
	r := New(dbtest.New(t).Owner)
	record(t, r, full(), time.Now())
	msg := func(text string) string {
		b, _ := json.Marshal(map[string]string{"type": "assistant_message", "text": text})
		return string(b)
	}
	batch := func(replace bool, epoch, text string, end int) {
		t.Helper()
		storeT(t, r, hostclient.TranscriptBatch{Host: "host-1", AgentID: "a1", Epoch: epoch, Replace: replace, Entries: []hostclient.TranscriptEntry{entry(1, end, msg(text))}})
	}
	whole := "see " + dbURL + " and " + embedPage + "?token=" + embedTok
	batch(true, "ep1", "see postgres://app", 1)
	for i, cut := range []int{len("see postgres://app:" + madeUpPass), len("see " + dbURL), len(whole) - 20, len(whole)} { // as it streams
		batch(false, "ep1", whole[:cut], i+2)
		storedItem(t, r, "a1", 1)
	}
	batch(false, "ep1", whole, 9)
	storedItem(t, r, "a1", 1)
	batch(true, "ep2", whole, 9) // the transcript starts over
	storedItem(t, r, "a1", 1)
	if cur, err := r.TranscriptCursors(ctx, "host-1"); err != nil || cur["a1"].LastSeqEnd != 9 {
		t.Errorf("cursor = %+v, %v", cur["a1"], err)
	}
}

func TestInterruptionsAreRecordedFromTheHiddenEntry(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	record(t, r, full(), time.Now())
	at := time.Now()
	e := entry(1, 1, `{"type":"assistant_message","text":"Failed to authenticate. API Error: 401 {\"error\":\"authentication_error\"} `+dbURL+`"}`)
	e.At = at
	if err := r.StoreTranscript(ctx, hostclient.TranscriptBatch{Host: "host-1", AgentID: "a1", Epoch: "ep1", Replace: true, Entries: []hostclient.TranscriptEntry{e}}, at); err != nil {
		t.Fatal(err)
	}
	var message string
	if err := d.Owner.QueryRow(ctx, "SELECT message FROM agent_interruptions WHERE agent_id = 'a1'").Scan(&message); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(message, madeUpPass) {
		t.Errorf("message = %q", message)
	}
}

func TestCleanTranscripts(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	record(t, r, full(), time.Now())
	const total = 230 // over two batches
	want := map[int]string{5: "database_url", 100: "embed_token", 101: "database_url", 229: "private_key"}
	for _, agent := range []string{"a1", "a3"} {
		storeT(t, r, hostclient.TranscriptBatch{Host: "host-1", AgentID: agent, Epoch: "ep1", Replace: true, Entries: nil})
	}
	secrets := map[string]string{"database_url": dbURL, "embed_token": embedPage + "?token=" + embedTok,
		"private_key": "-----BEGIN " + "PRIVATE KEY-----\n" + strings.Repeat("Zz9_"[:3]+"a", 20) + "\n-----END " + "PRIVATE KEY-----"}
	for seq := 1; seq <= total; seq++ {
		text := "plain"
		if rule := want[seq]; rule != "" {
			text = "x " + secrets[rule]
		}
		// stored as it came, as entries were before
		if _, err := d.Owner.Exec(ctx, `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item)
			VALUES ('host-1', 'a1', $1, $1, jsonb_build_object('type', 'assistant_message', 'text', $2::text))`, seq, text); err != nil {
			t.Fatal(err)
		}
	}
	items := func() (all string) {
		if err := d.Owner.QueryRow(ctx, "SELECT string_agg(item::text, E'\\n' ORDER BY seq_start) FROM transcript_entries").Scan(&all); err != nil {
			t.Fatal(err)
		}
		return all
	}
	before := items()
	run := func(args ...string) (string, string) {
		t.Helper()
		var out, errs bytes.Buffer
		if code := CleanCLI(context.Background(), args, func(string) string { return d.OwnerURL }, &out, &errs); code != 0 {
			t.Fatalf("clean %v = %d: %s", args, code, errs.String())
		}
		for _, secret := range []string{madeUpPass, "Zz9", "app.example.com", "db.example.com"} {
			if strings.Contains(out.String()+errs.String(), secret) {
				t.Errorf("clean %v printed %q", args, secret)
			}
		}
		return out.String(), errs.String()
	}
	all := "a1 5 database_url\na1 100 embed_token\na1 101 database_url\na1 229 private_key\n"

	if out, _ := run(); out != all {
		t.Errorf("dry run = %q, want %q", out, all)
	}
	if items() != before {
		t.Fatal("a dry run changed entries")
	}
	out, errs := run("--apply", "--limit", "100")
	if out != "a1 5 database_url\na1 100 embed_token\n" || !strings.Contains(errs, "--after-agent a1 --after-seq 100") {
		t.Errorf("first pass = %q, %q", out, errs)
	}
	if out, errs = run("--apply", "--after-agent", "a1", "--after-seq", "100"); out != "a1 101 database_url\na1 229 private_key\n" || strings.Contains(errs, "go on") {
		t.Errorf("second pass = %q, %q", out, errs)
	}
	if out, _ = run("--apply"); out != "" {
		t.Errorf("a pass over clean entries found %q", out)
	}
	after := strings.Split(items(), "\n")
	for i, line := range strings.Split(before, "\n") {
		if want[i+1] == "" && after[i] != line {
			t.Fatalf("seq %d had no secret and changed to %s", i+1, after[i])
		}
	}
	if s := strings.Join(after, ""); strings.Contains(s, madeUpPass) || strings.Contains(s, "Zz9") {
		t.Error("a secret stayed")
	}
}

func TestCleanTranscriptsRefusesWhatItCannotDo(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	for _, args := range [][]string{{"--limit", "0"}, {"--nope"}, {"extra"}} {
		if code := CleanCLI(context.Background(), args, func(string) string { return d.OwnerURL }, &bytes.Buffer{}, &bytes.Buffer{}); code != 2 {
			t.Errorf("%v = %d, want 2", args, code)
		}
	}
	if _, err := CleanTranscripts(ctx, d.Owner, CleanOptions{Limit: 1, AfterAgent: "gone"}, func(CleanedEntry) {}); err == nil {
		t.Error("went on after an agent with no transcript")
	}
	names := []string{}
	for _, r := range redact.Rules {
		names = append(names, r.Name)
	}
	slices.Sort(names)
	if len(slices.Compact(slices.Clone(names))) != len(names) {
		t.Error(fmt.Sprint("two rules of one name: ", names))
	}
}
