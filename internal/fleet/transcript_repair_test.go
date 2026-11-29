package fleet

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestTranscriptCursorsResetsTruncatedTextEntriesForFullResync(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	now := time.Now().UTC().Truncate(time.Second)

	rep := hostclient.Report{
		Name:        "host-1",
		CollectedAt: now,
		Paseo: hostclient.PaseoStatus{
			Connected:   true,
			ProvidersAt: now,
			Workspaces:  []hostclient.Workspace{{ID: "w1", Name: "app", Directory: "/w/app"}},
			Agents: []hostclient.Agent{
				{ID: "ag-truncated", WorkspaceID: "w1", Provider: "claude", Status: "idle", CreatedAt: now},
				{ID: "ag-healthy", WorkspaceID: "w1", Provider: "claude", Status: "idle", CreatedAt: now},
				{ID: "ag-merged-tool", WorkspaceID: "w1", Provider: "claude", Status: "idle", CreatedAt: now},
			},
		},
	}
	if err := r.Record(ctx, rep, now); err != nil {
		t.Fatal(err)
	}

	// ag-truncated: seq 7..7 assistant_message "H" followed by seq 12..12 tool_call (gap 12 > 7+1).
	if err := r.StoreTranscript(ctx, hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "ag-truncated", Epoch: "e1", Replace: true,
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 6, SeqEnd: 6, At: now, Item: json.RawMessage(`{"type":"user_message","text":"hi"}`)},
			{SeqStart: 7, SeqEnd: 7, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"H"}`)},
			{SeqStart: 12, SeqEnd: 12, At: now, Item: json.RawMessage(`{"type":"tool_call","name":"Read","status":"completed"}`)},
		},
	}, now); err != nil {
		t.Fatal(err)
	}

	// ag-healthy: seq 1..5 assistant_message "Hello" followed by seq 6..6 tool_call (no gap).
	if err := r.StoreTranscript(ctx, hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "ag-healthy", Epoch: "e1", Replace: true,
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 1, SeqEnd: 5, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"Hello"}`)},
			{SeqStart: 6, SeqEnd: 6, At: now, Item: json.RawMessage(`{"type":"tool_call","name":"Read","status":"completed"}`)},
		},
	}, now); err != nil {
		t.Fatal(err)
	}

	// ag-merged-tool: single-seq assistant_message (seq 45..45) inside an earlier merged tool_call
	// range (seq 44..46), followed by seq 47..47. Seq 46 is covered by the tool_call, so there is
	// no real gap and the cursor must NOT be reset to 0.
	if err := r.StoreTranscript(ctx, hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "ag-merged-tool", Epoch: "e1", Replace: true,
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 44, SeqEnd: 46, At: now, Item: json.RawMessage(`{"type":"tool_call","callId":"tc1","name":"Bash","status":"completed"}`)},
			{SeqStart: 45, SeqEnd: 45, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"![Image](file:///tmp/img.png)"}`)},
			{SeqStart: 47, SeqEnd: 47, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"Done."}`)},
		},
	}, now); err != nil {
		t.Fatal(err)
	}

	cursors, err := r.TranscriptCursors(ctx, "host-1")
	if err != nil {
		t.Fatal(err)
	}
	if cur, ok := cursors["ag-healthy"]; !ok || cur.LastSeqStart != 6 || cur.LastSeqEnd != 6 {
		t.Fatalf("ag-healthy cursor = %+v (ok=%v), want LastSeqStart=6 LastSeqEnd=6", cur, ok)
	}
	if cur, ok := cursors["ag-merged-tool"]; !ok || cur.LastSeqStart != 47 || cur.LastSeqEnd != 47 {
		t.Fatalf("ag-merged-tool cursor = %+v (ok=%v), want LastSeqStart=47 LastSeqEnd=47 (covered by merged tool_call)", cur, ok)
	}
	if cur, ok := cursors["ag-truncated"]; ok && cur.LastSeqStart > 0 {
		t.Fatalf("ag-truncated cursor = %+v, want omitted or LastSeqStart=0 to force full re-sync", cur)
	}
}
