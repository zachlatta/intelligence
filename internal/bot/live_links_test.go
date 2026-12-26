package bot

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const factsLink1, factsLink2 = "https://intelligence.example.com/workflow-runs/" + factsRun1, "https://intelligence.example.com/workflow-runs/" + factsRun2

// asksOwnerAtStep is a run of ann's that waits at a regular step for its owner's answer, to what it asked at.
func (f *engineFixture) asksOwnerAtStep(id, title string, at time.Time) {
	f.t.Helper()
	f.waitingRun(f.ann, id, title)
	f.exec(`UPDATE workflow_versions SET definition = '{"steps":[{"title":"Build"}]}' WHERE account_id = $1`, f.ann)
	f.asksAgain(id, at)
}

func (f *engineFixture) asksAgain(id string, at time.Time) {
	f.t.Helper()
	f.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step, text) VALUES ($1, $2, $3, 'ask', 0, 0, 'Which one?')`, id, f.ann, at)
}

// decidesAbout is a decision of b's with body, written at.
func (f *engineFixture) decidesAbout(b Bot, status, title, body string, at time.Time) string {
	f.t.Helper()
	id := f.decides(b, status, title)
	f.exec(`UPDATE bot_owner_posts SET body = $2, created_at = $3 WHERE id = $1`, id, body, at)
	return id
}

func linksFixture(t *testing.T) (f *engineFixture, alpha, beta Bot, asked time.Time) {
	t.Helper()
	f, _ = factsFixture(t)
	return f, f.ownerMain("alpha-bot", true), f.ownerMain("beta-bot", true), time.Now().Add(-time.Hour)
}

func (f *engineFixture) facts() string {
	f.t.Helper()
	return f.e.readLiveFacts(f.ctx, f.ann).text(nil)
}

func lacks(t *testing.T, where, s string, not ...string) {
	t.Helper()
	for _, n := range not {
		if strings.Contains(s, n) {
			t.Errorf("%s has %q:\n%s", where, n, s)
		}
	}
}

// A run at a regular step takes no request from a post, so a decision that links to it was counted beside it.
func TestLiveFactsCountAPostWithTheRunItLinksTo(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"posted", "waiting"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			f, alpha, _, asked := linksFixture(t)
			f.asksOwnerAtStep(factsRun1, "Pick a colour", asked)
			post := f.decidesAbout(alpha, status, "Green or blue?", "The run asks: "+factsLink1+".", asked.Add(time.Minute))
			got := f.facts()
			wantAll(t, status, got, "Needs the owner: 1, with 1 linked post: ", `run, "Example Task": "Pick a colour"`, factsLink1,
				`linked `+status+` decision `+post+`, "`+alpha.Name+`": "Green or blue?"`, "only the owner can do: 1, counted above\n")
			lacks(t, status, got, "\n  - decision")

			// it is only how they are shown: the records and Needs you are as they were
			if got := f.count(`SELECT count(*) FROM bot_owner_posts WHERE status = $1 AND request_id IS NULL AND request_ask_id = 0`, status); got != 1 {
				t.Errorf("%d posts are as they were, want 1", got)
			}
			if got := f.count(`SELECT count(*) FROM workflow_run_wait_status WHERE needs_owner`); got != 1 {
				t.Errorf("%d runs wait, want 1", got)
			}
		})
	}
}

// What the server cannot tell to be about the run's current question is counted by itself.
func TestLiveFactsCountOtherPostsByThemselves(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		body   string
		change func(f *engineFixture, asked time.Time)
	}{
		"no link":                  {body: "The run is " + factsRun1 + "."},
		"another host":             {body: "https://other.example.com/workflow-runs/" + factsRun1},
		"a host that begins alike": {body: "https://intelligence.example.com.other.example/workflow-runs/" + factsRun1},
		"no scheme":                {body: "http://intelligence.example.com/workflow-runs/" + factsRun1},
		"a path":                   {body: "See /workflow-runs/" + factsRun1},
		"two runs":                 {body: factsLink1 + " or " + factsLink2},
		"a run of elsewhere too":   {body: factsLink1 + " or https://other.example.com/workflow-runs/" + factsRun2},
		"another link, cut":        {body: factsLink1 + " or https://intelligence.example.com/workflow-runs/00000000"},
		"the link twice":           {body: "[" + factsLink1 + "](" + factsLink1 + ")"},
		"a proposal too":           {body: factsLink1 + " and https://intelligence.example.com/workflow-proposals/" + factsRun2},
		"part of an address":       {body: "https://other.example.com/?to=" + factsLink1},
		"a page below it":          {body: factsLink1 + "/steps"},
		"a part of the page":       {body: factsLink1 + "#step-2"},
		"a cut id":                 {body: factsLink1[:len(factsLink1)-4]},
		"a run that does not wait": {body: factsLink1, change: func(f *engineFixture, _ time.Time) {
			f.exec(`UPDATE workflow_runs SET status = 'running' WHERE id = $1`, factsRun1)
		}},
		"a later ask": {body: factsLink1, change: func(f *engineFixture, asked time.Time) { f.asksAgain(factsRun1, asked.Add(2*time.Minute)) }},
		"no ask at all": {body: factsLink1, change: func(f *engineFixture, _ time.Time) {
			f.exec(`DELETE FROM workflow_run_events WHERE run_id = $1`, factsRun1)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, alpha, _, asked := linksFixture(t)
			f.asksOwnerAtStep(factsRun1, "Pick a colour", asked)
			f.asksOwnerAtStep(factsRun2, "Pick a park", asked)
			f.decidesAbout(alpha, "posted", "Green or blue?", c.body, asked.Add(time.Minute))
			if c.change != nil {
				c.change(f, asked)
			}
			want := "Needs the owner: 3\n"
			if name == "a run that does not wait" {
				want = "Needs the owner: 2\n"
			}
			got := f.facts()
			wantAll(t, name, got, want, `decision, "`+alpha.Name+`": "Green or blue?"`)
			lacks(t, name, got, "linked")
		})
	}
}

// Another account's run is not this one's, whatever a post links to.
func TestLiveFactsLinkOnlyTheAccountsOwnRuns(t *testing.T) {
	t.Parallel()
	f, alpha, _, asked := linksFixture(t)
	f.waitingRun(f.bob, factsRun2, "Bob's own run")
	f.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step) VALUES ($1, $2, $3, 'ask', 0, 0)`, factsRun2, f.bob, asked)
	f.decidesAbout(alpha, "posted", "Green or blue?", factsLink2, asked.Add(time.Minute))
	got := f.facts()
	wantAll(t, "facts", got, "Needs the owner: 1\n", "decision, ", "only the owner can do: none")
	lacks(t, "facts", got, "linked", "Bob")
}

// A post waiting behind another is written before it is posted: the ask it is about is the one it was written after.
func TestLiveFactsJudgeAPostByWhenItWasWritten(t *testing.T) {
	t.Parallel()
	f, alpha, _, asked := linksFixture(t)
	f.asksOwnerAtStep(factsRun1, "Pick a colour", asked)
	post := f.decidesAbout(alpha, "posted", "Green or blue?", factsLink1, asked.Add(time.Minute))
	f.asksAgain(factsRun1, asked.Add(2*time.Minute))
	f.exec(`UPDATE bot_owner_posts SET posted_at = $2 WHERE id = $1`, post, asked.Add(3*time.Minute))
	got := f.facts()
	wantAll(t, "facts", got, "Needs the owner: 2\n")
	lacks(t, "facts", got, "linked")
}

func TestLiveFactsOfSeveralLinkedPosts(t *testing.T) {
	t.Parallel()
	f, alpha, beta, asked := linksFixture(t)
	f.asksOwnerAtStep(factsRun1, "Pick a colour", asked)
	f.asksOwnerAtStep(factsRun2, "Pick a park", asked)
	after := asked.Add(time.Minute)
	f.decidesAbout(alpha, "posted", "Green or blue?", factsLink1, after)
	f.decidesAbout(alpha, "waiting", "Is teal fine?", factsLink1, after)
	f.decidesAbout(alpha, "waiting", "Is lime fine?", factsLink1, after)
	f.decidesAbout(beta, "posted", "Buy the desk?", "It costs $60.", after)
	got := f.facts()
	wantAll(t, "facts", got, "Needs the owner: 3, with 3 linked posts: ", "and 1 more linked", "Buy the desk?", "Pick a park", "only the owner can do: 2, counted above\n")
	if n := strings.Count(got, "\n  - decision, "); n != 1 {
		t.Errorf("%d decisions have a line of their own, want 1", n)
	}
}

// With a read missing nothing is taken for something else, and it says that links were not looked at.
func TestLiveFactsWithoutAReadLinkNothing(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		kind, relation string
		want           []string
	}{
		"the runs that wait": {"VIEW", "workflow_run_wait_status", []string{"Needs the owner: 2; links from posts to runs not checked\n", "only the owner can do: not checked (read failed)"}},
		"the posts":          {"TABLE", "bot_owner_posts", []string{"Needs the owner: at least 2; bot posts not checked (read failed), links from posts to runs not checked\n", "only the owner can do: 1, counted above\n"}},
		"needs_you":          {"VIEW", "needs_you", []string{"Needs the owner: at least 1; needs_you not checked (read failed), links from posts to runs not checked\n", "only the owner can do: 1\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, alpha, _, asked := linksFixture(t)
			f.asksOwnerAtStep(factsRun1, "Pick a colour", asked)
			f.decidesAbout(alpha, "posted", "Green or blue?", factsLink1, asked.Add(time.Minute))
			f.breaks(c.kind, c.relation)
			got := f.facts()
			wantAll(t, name, got, append(c.want, "Green or blue?", "Pick a colour")...)
			lacks(t, name, got, "linked")
		})
	}
}

// The count says how many posts are linked also when their runs' lines are cut, and the block keeps its limit.
func TestLiveFactsWithLinkedPostsStaySmall(t *testing.T) {
	t.Parallel()
	f, alpha, _, asked := linksFixture(t)
	wide := strings.Repeat("wide \"é\" ", 20)
	const runs = 12
	for i := range runs {
		id := fmt.Sprintf("00000000-0000-4000-8000-0000000001%02d", i)
		f.asksOwnerAtStep(id, wide, asked)
		f.decidesAbout(alpha, "waiting", wide, "https://intelligence.example.com/workflow-runs/"+id, asked.Add(time.Minute))
	}
	got := f.facts()
	if n := utf8.RuneCountInString(got); n > liveFactsMost {
		t.Errorf("%d characters, want at most %d", n, liveFactsMost)
	}
	shown := strings.Count(got, "\n  - run, ")
	wantAll(t, "facts", got, "Needs the owner: 12, with 12 linked posts: ", "only the owner can do: 12, counted above\n", fmt.Sprintf("  - and %d more: `intelligence sql`", runs-shown))
}

// The reads are apart: a run that asked again between two of them is not what the post was written about.
func TestLiveFactsLinkOnlyWhatEachReadSaw(t *testing.T) {
	t.Parallel()
	asked, written := t0, t0.Add(time.Minute)
	f := liveFacts{at: t0.Add(time.Hour), base: "https://intelligence.example.com"}
	f.needs.rows = []liveItem{{Kind: "run", ID: factsRun1, At: asked}, {Kind: "decision", ID: "p", At: written}}
	f.posts.rows = []liveItem{{Kind: "decision", ID: "p", At: written, Asked: &written, Text: factsLink1}}
	f.owed.rows = []liveItem{{Kind: "run", ID: factsRun1, At: asked, Asked: &asked}}
	if needs, _ := f.merged(); len(needs) != 1 || len(needs[0].Linked) != 1 {
		t.Errorf("one ask: %+v", needs)
	}
	f.needs.rows[0].At = t0.Add(2 * time.Minute)
	if needs, _ := f.merged(); len(needs) != 2 {
		t.Errorf("a later ask in one read: %+v", needs)
	}
	f.needs.rows[0].At, f.base = asked, ""
	if needs, _ := f.merged(); len(needs) != 2 {
		t.Errorf("with no address of its own: %+v", needs)
	}
}
