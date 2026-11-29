package grimm

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Zach approved (2026-11-29) that Grimm managers and workers land the session's own desk work/
// notes on desk main with desk's bin/land, and are expected to before archiving or ending.
// Everything else (other repositories, deploys, pull requests, external messages) stays forbidden.
func TestGrimmMayLandItsOwnDeskNotes(t *testing.T) {
	t.Parallel()
	sess := Session{ID: "11111111-1111-4111-8111-111111111111", Host: "host-1", Repo: "/w/desk", Branch: "grimm/11111111", MaxWorkers: 10}
	mp := managerPrompt(sess, []string{SeedDirective}, []string{"Study something"})
	limits := ""
	for _, line := range strings.Split(mp, "\n") {
		if strings.HasPrefix(line, "- Limits:") {
			limits = line
		}
	}
	wp := workerPrompt(sess, "athena", "researcher", "Read repo", []string{"athena"}, []string{SeedDirective})
	rules := wp[strings.Index(wp, "## Rules"):strings.Index(wp, "## Your assignment")]
	for name, text := range map[string]string{"seed directive": SeedDirective, "manager limits": limits, "worker rules": rules} {
		for _, want := range []string{"work/YYYY-MM-DD-", "bin/land", "desk", "main", "secrets", "transient", "before"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s missing %q: %s", name, want, text)
			}
		}
		for _, want := range []string{"Never push", "deploy", "pull requests", "external messages", "workflows"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s no longer forbids or routes %q: %s", name, want, text)
			}
		}
	}
	if !strings.Contains(mp, "archive") || !strings.Contains(limits, "archiv") {
		t.Errorf("manager limits do not ask for landing before archiving: %s", limits)
	}
	if strings.Contains(wp, "Throwaway prototypes and notes stay strictly in this session worktree") {
		t.Error("worker prompt still says notes stay strictly in the worktree")
	}
}

// A manager already running when the seed rule changed never sees its new prompt, so the
// migration wakes it: its next "[Grimm update]" quotes the new rule and says to land notes
// before archiving workers or ending the session.
func TestTheSeedMigrationTellsALiveManager(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.setAgent("mgr", "idle")
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)
	r.exec(`UPDATE grimm_directives SET text = 'Never push, deploy, publish, open pull requests or send external messages.' WHERE session_id = $1 AND seq = 1`, id)
	sql, err := os.ReadFile("../db/migrations/20261129T1940_grimm_seed_directive_lands_desk_notes.sql")
	if err != nil {
		t.Fatal(err)
	}
	r.exec(string(sql))
	r.later(time.Minute)
	r.reconcile(id)
	text, _ := r.take(hostclient.SendMessageKind).Args["text"].(string)
	for _, want := range []string{"[Grimm update]", SeedDirective, "Limits", "bin/land", "archiving workers"} {
		if !strings.Contains(text, want) {
			t.Errorf("manager update missing %q:\n%s", want, text)
		}
	}
}
