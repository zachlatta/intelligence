package bot

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRequestEachOutcomePromptsForAnExplicitEnd(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"succeeded", "failed", "canceled"} {
		t.Run(status, func(t *testing.T) {
			f := newRunsFixture(t, true)
			runs := f.startedFor("One", "Two")
			id := f.str(`SELECT asked_message_id::text FROM bot_requests`)
			f.ends(runs[0], "succeeded", "")
			f.settled()
			first := f.str(`SELECT turn_id::text FROM bot_messages WHERE id IN (SELECT message_id FROM bot_run_outcomes)`)
			a := f.does(first, "agent-first", "")
			line := "Request #" + id + " is still open."
			if strings.Count(a.TurnPrompt, line) != 1 {
				t.Fatal("first outcome must name the request with a sibling still running")
			}
			f.ends(runs[1], status, "")
			f.settled()
			last := f.str(`SELECT turn_id::text FROM bot_messages WHERE id IN (SELECT message_id FROM bot_run_outcomes WHERE run_id=$1)`, runs[1])
			f.does(last, "agent-last", "")
			body := f.str(`SELECT body FROM bot_messages WHERE turn_id=$1 AND role='user'`, last)
			has(t, "last wake", body, line, runs[1])
			hasNot(t, "last wake", body, runs[0])
			if strings.Count(body, line) != 1 || f.deliveries(runs[0]) != 1 {
				t.Fatalf("missing or repeated final prompt %q", line)
			}
			f.pass()
			if got := f.str(`SELECT state FROM bot_requests`); got != "open" {
				t.Fatalf("quiet end = %s", got)
			}
		})
	}
}

func TestRequestCloseInGroupedRunWake(t *testing.T) {
	t.Parallel()
	for _, main := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%t", main), func(t *testing.T) {
			f := newRunsFixture(t, main)
			runs := f.startedFor("First", "Second")
			id := f.count(`SELECT asked_message_id FROM bot_requests`)
			f.ends(runs[0], "succeeded", "")
			f.ends(runs[1], "failed", "A\nstop")
			f.settled()
			turn := f.queued(f.b.workThread())
			a := f.run(turn, "agent-result")
			body := f.str(`SELECT body FROM bot_messages WHERE turn_id=$1 AND role='user'`, turn)
			lines := strings.Split(body, "\n")
			if len(lines) != 2 {
				t.Fatalf("expected one line per run, got %q", body)
			}
			for _, run := range runs {
				if strings.Count(body, run) != 1 {
					t.Fatalf("wrong run count in %q", body)
				}
			}
			for _, line := range lines {
				has(t, "wake", line, fmt.Sprintf("Request #%d is still open.", id),
					fmt.Sprintf("intelligence bot request done --id %d --why <text>", id))
				has(t, "current turn", a.TurnPrompt, line)
			}
			if err := f.s.DecideRequest(f.ctx, f.ann, "host-1", turn, int64(id), "done", "Both results checked"); err != nil {
				t.Fatal(err)
			}
			f.says(turn, "")
			f.passesAfter(20 * time.Minute)
			f.requestState(int64(id), "done/bot")
			if f.str(`SELECT ended_by_id FROM bot_requests`) != turn || f.toldAlerts() != "" {
				t.Fatal("the wake turn must close the request without a notice")
			}
			for _, run := range runs {
				if n := f.deliveries(run); n != 1 {
					t.Fatalf("deliveries %d", n)
				}
			}
		})
	}
}

func TestRequestFinalReturnNamesTheRequest(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.does(f.hand(DelegateOptions{}), "agent-b", "Platform four.")
	a := f.does(f.heard(), "agent-a-bg", "")
	has(t, "last return", a.TurnPrompt, fmt.Sprintf("Request #%d is still open.", f.asked.ID))
	f.requestState(f.asked.ID, "open")
}

func TestRequestPromptOldestFiveAndOnlyTheCarrier(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	first, initial := f.startChat("chief", "Find\ntickets for Friday", "agent-first")
	hasNot(t, "first prompt", initial.TurnPrompt, openRequestsHeader)
	f.says(first.TurnID, "")
	for i := 2; i <= 7; i++ {
		m := f.post("chief", fmt.Sprintf("Route %d past the river", i))
		f.does(m.TurnID, fmt.Sprintf("agent-%d", i), "")
	}
	f.post("scout", "Elsewhere today")
	current := f.post("chief", "Current question")
	f.pass()
	a := f.run(current.TurnID, "agent-a")
	_, part, ok := strings.Cut(a.TurnPrompt, openRequestsHeader)
	if !ok {
		t.Fatal("missing open requests")
	}
	part, _, _ = strings.Cut(part, "\n\n")
	has(t, "prompt", part, fmt.Sprintf("#%d %q", first.ID, "Find tickets for Friday"), "Route 5 past the river", "+2 more")
	hasNot(t, "prompt", part, "Route 6", "Elsewhere", "Current question")
	if strings.Count(part, "#") != 5 || strings.Index(part, "Route 2") > strings.Index(part, "Route 5") {
		t.Fatalf("order: %s", part)
	}
}

func TestRequestGoalListUsesMessageLinks(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.onBot("helper", "Helper")
	goal := func(title string) string {
		return f.str(`INSERT INTO bot_goals(account_id,bot_id,thread_id,title,objective,status)
 VALUES($1,$2,$3,$4,$4,'completed') RETURNING id::text`, f.ann, b.ID, b.BackgroundThreadID, title)
	}
	first, second := goal("Garden"), goal("Picnic")
	round := Turn{ID: f.str(`SELECT gen_random_uuid()::text`), GoalID: &second, Kind: "goal"}
	f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body,goal_id)
 VALUES($1,$2,$3,'user','owner','Plant roses',$4),($1,$2,$3,'user','owner','Bring water',NULL),
 ($1,$2,$3,'user','owner','Find a seat',NULL)`, f.ann, b.ID, b.DefaultThreadID, first)
	f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body,goal_id,copy_of_message_id)
 SELECT account_id,bot_id,$1,'user','owner',body,$2,id FROM bot_messages WHERE body='Bring water'`, b.BackgroundThreadID, first)
	list := func() string {
		tx, err := f.s.DB.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(f.ctx) }()
		prompt, err := openRequestsTx(f.ctx, tx, b, round)
		if err != nil {
			t.Fatal(err)
		}
		return prompt
	}
	part := list()
	hasNot(t, "other goal", part, "Plant roses", "Bring water")
	has(t, "unrelated", part, "Find a seat")
	f.exec(`UPDATE bot_goals SET thread_id=$1 WHERE id=$2`, b.DefaultThreadID, first)
	has(t, "reused thread", list(), "Find a seat")
}

func TestRequestPreviewCountsCharactersAndKeepsWords(t *testing.T) {
	t.Parallel()
	word := strings.Repeat("界", 40)
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"one\ntwo    three", "one two three"},
		{word, word},
		{word + " more", word},
		{word + "界", strings.Repeat("界", 39) + "…"},
		{"Find " + word, "Find…"},
		{"Find " + strings.Repeat("界", 35), "Find " + strings.Repeat("界", 35)},
		{"Find " + strings.Repeat("界", 34) + " now", "Find " + strings.Repeat("界", 34) + "…"},
	} {
		if got := requestPreview(tc.in); got != tc.want {
			t.Errorf("preview %q = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRequestLaterOmittedBeforePromptLimit(t *testing.T) {
	t.Parallel()
	f, m, id := scheduledRequest(t, true)
	for i := 1; i <= 6; i++ {
		next := f.post("chief", fmt.Sprintf("Trail %d", i))
		f.does(next.TurnID, fmt.Sprintf("agent-trail-%d", i), "")
	}
	current, a := f.startChat("chief", "More routes", "agent-new")
	_, part, found := strings.Cut(a.TurnPrompt, openRequestsHeader)
	if !found {
		t.Fatal("missing list")
	}
	part, _, _ = strings.Cut(part, "\n\n")
	has(t, "prompt", part, "Trail 5", "+1 more")
	hasNot(t, "prompt", part, fmt.Sprintf("#%d ", m.ID), "+2 more")
	f.says(current.TurnID, "")
	f.exec(`UPDATE bot_routines SET status='paused',next_at=NULL WHERE id=$1`, id)
	_, next := f.startChat("chief", "Which day?", "agent-final")
	has(t, "after pause", next.TurnPrompt, fmt.Sprintf("#%d %q", m.ID, "Arrange a pickup"))
}
