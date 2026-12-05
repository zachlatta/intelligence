package voicememo

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Only the owner's own recorders may start a run. PDW also carries recordings of other people
// (voicemails, recorded phone calls); whatever they say must never reach an agent as a request.
func TestOnlyOwnRecorderSourcesStartRuns(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := context.Background()
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	defer roles.Close()
	acct, err := accounts.New(d.Owner, roles).Create(ctx, "alice", "password-twelve-chars")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-1', $1, 'h', now())`, acct.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen, connected) VALUES ('host-1', now(), true)`); err != nil {
		t.Fatal(err)
	}
	eng := workflow.NewEngine(d.Owner, time.Now)
	def := workflow.Definition{
		Host:      "host-1",
		Trigger:   workflow.TriggerVoiceMemo,
		VoiceMemo: &workflow.VoiceMemoFilter{}, // an empty filter accepts every transcript
		Project:   workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"},
		Orchestrator: workflow.Orchestrator{
			Provider: "claude", Model: "claude-opus-5-5", Thinking: "medium", Instructions: "go",
		},
		Steps: []workflow.Step{{ID: "s1", Title: "Do", Kind: workflow.KindStep, Instructions: "do"}},
	}
	if _, err := eng.CreateWorkflow(ctx, acct.ID, "Memo", "d", def); err != nil {
		t.Fatal(err)
	}
	svc := &Service{DB: d.Owner, Engine: eng}

	for _, tc := range []struct {
		source, decision, reason string
	}{
		{"android_voicemails", "ignored", `Source "android_voicemails" is not one of the owner's own recorders (apple_voice_memos, google_recorder)`},
		{"android_call_recordings", "ignored", `Source "android_call_recordings" is not one of the owner's own recorders (apple_voice_memos, google_recorder)`},
		{"Google_Recorder", "ignored", `Source "Google_Recorder" is not one of the owner's own recorders (apple_voice_memos, google_recorder)`},
		{"google_recorder", "started", "Started run "},
		{"apple_voice_memos", "started", "Started run "},
	} {
		memo := workflow.VoiceMemo{
			Source: tc.source, Account: "owner", ID: "rec-" + tc.source, Title: "Call back",
			Transcript: "Please call us back about your dishwasher and open the ticket",
			RecordedAt: time.Now().UTC().Format(time.RFC3339),
		}
		if err := svc.keep(ctx, acct.ID, memo, true); err != nil {
			t.Fatalf("%s: keep: %v", tc.source, err)
		}
		var decision, reason string
		var run *string
		if err := d.Owner.QueryRow(ctx, `SELECT decision, reason, run_id::text FROM voice_memos WHERE source=$1`, tc.source).Scan(&decision, &reason, &run); err != nil {
			t.Fatalf("%s: %v", tc.source, err)
		}
		if decision != tc.decision || !strings.HasPrefix(reason, tc.reason) || (run != nil) != (tc.decision == "started") {
			t.Errorf("%s: decision %q reason %q run %v, want %q %q", tc.source, decision, reason, run, tc.decision, tc.reason)
		}
	}
	var runs int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_runs`).Scan(&runs); err != nil || runs != 2 {
		t.Fatalf("runs = %d (%v), want 2", runs, err)
	}

	// The baseline scan still says the backlog was skipped, whatever the source.
	memo := workflow.VoiceMemo{Source: "android_voicemails", Account: "owner", ID: "old", Transcript: "hello"}
	if err := svc.keep(ctx, acct.ID, memo, false); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := d.Owner.QueryRow(ctx, `SELECT reason FROM voice_memos WHERE recording_id='old'`).Scan(&reason); err != nil || reason != "Baseline backlog skipped" {
		t.Fatalf("baseline reason %q (%v)", reason, err)
	}
}

func TestOwnRecorderExactMatch(t *testing.T) {
	t.Parallel()
	for source, want := range map[string]bool{
		"apple_voice_memos": true, "google_recorder": true,
		"android_voicemails": false, "android_call_recordings": false, "alice_voice_recordings": false,
		"apple_notes": false, "": false, " google_recorder": false, "GOOGLE_RECORDER": false,
	} {
		if got := ownRecorder(source); got != want {
			t.Errorf("ownRecorder(%q) = %v, want %v", source, got, want)
		}
	}
}
