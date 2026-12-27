package hostclient

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

const (
	checkedCommand = "cmd-start"
	// Synthetic history: 6,000 agents, nine in ten archived, so 30 pages of 200 when read whole.
	historyAgents = 6000
)

// labelledAgent is an agent with one label, archived or not.
func labelledAgent(id, key, value string, archived bool) map[string]any {
	ag := paseotest.Agent(id, "w1", "closed")
	ag["labels"] = map[string]any{key: value}
	if archived {
		ag["archivedAt"] = "2026-11-08T12:00:00.000Z"
	}
	return ag
}

// history is the large synthetic history, then last at its very end.
func history(last ...map[string]any) []map[string]any {
	agents := make([]map[string]any, 0, historyAgents+len(last))
	for i := range historyAgents {
		agents = append(agents, labelledAgent(fmt.Sprintf("old-%05d", i), "intelligence.command", fmt.Sprintf("cmd-old-%d", i), i%10 != 0))
	}
	return append(agents, last...)
}

// checkPages counts the pages asked for to learn whether a refused start left an agent: only that
// check asks for archived agents here.
func checkPages(d *paseotest.Daemon) int {
	n := 0
	for _, r := range d.Requests("fetch_agents_request") {
		if f, _ := r["filter"].(map[string]any); f["includeArchived"] == true {
			n++
		}
	}
	return n
}

func refuseCreates(d *paseotest.Daemon) {
	d.RefuseCreateAgent(func(map[string]any) string { return "provider unavailable" })
}

// A refused start is proved to have left no agent in one page, however long the daemon's history
// is, and whatever that page says short of proof leaves the start in doubt. No case creates twice.
func TestRefusedBotStartIsCheckedInOnePage(t *testing.T) {
	t.Parallel()
	const label = "intelligence.command"
	page := func(change func(payload map[string]any)) func(*paseotest.Daemon) {
		return func(d *paseotest.Daemon) { d.OnAgentPage(change) }
	}
	for _, tc := range []struct {
		name       string
		last       []map[string]any // at the end of the history
		setup      func(d *paseotest.Daemon)
		notStarted bool
	}{
		{name: "no agent", notStarted: true},
		{name: "a live agent last", last: []map[string]any{labelledAgent("x", label, checkedCommand, false)}},
		{name: "an archived agent last", last: []map[string]any{labelledAgent("x", label, checkedCommand, true)}},
		{name: "only similar labels", notStarted: true, last: []map[string]any{
			labelledAgent("prefix", label, "cmd-star", false),
			labelledAgent("longer", label, checkedCommand+"-2", true),
			labelledAgent("suffix", label, "x"+checkedCommand, false),
			labelledAgent("case", label, "CMD-START", true),
			labelledAgent("other-key", label+".retry", checkedCommand, false),
			labelledAgent("empty", label, "", true),
		}},
		{name: "a live and an archived agent", last: []map[string]any{
			labelledAgent("x", label, checkedCommand, false), labelledAgent("y", label, checkedCommand, true)}},
		{name: "the same agent listed twice", last: []map[string]any{
			labelledAgent("x", label, checkedCommand, true), labelledAgent("x", label, checkedCommand, true)}},
		{name: "the check is refused", setup: func(d *paseotest.Daemon) {
			d.FailRequest("fetch_agents_request", "Unknown request, try upgrading the daemon")
		}},
		{name: "the check times out", setup: func(d *paseotest.Daemon) { d.Delay("fetch_agents_request", 10*time.Second) }},
		{name: "the label filter is ignored", setup: (*paseotest.Daemon).IgnoreLabelFilter},
		{name: "the label filter is ignored and an agent exists", setup: (*paseotest.Daemon).IgnoreLabelFilter,
			last: []map[string]any{labelledAgent("x", label, checkedCommand, true)}},
		{name: "an empty page with more to come", setup: page(func(p map[string]any) {
			p["pageInfo"] = map[string]any{"hasMore": true, "nextCursor": "1"}
		})},
		{name: "an empty page with more to come and no cursor", setup: page(func(p map[string]any) {
			p["pageInfo"] = map[string]any{"hasMore": true, "nextCursor": nil}
		})},
		{name: "an empty page that counts an agent", setup: page(func(p map[string]any) {
			p["pageInfo"] = map[string]any{"hasMore": false, "nextCursor": nil, "totalCount": 1}
		})},
		{name: "a page without its entries", setup: page(func(p map[string]any) { delete(p, "entries") })},
		{name: "a page without its page info", setup: page(func(p map[string]any) { delete(p, "pageInfo") })},
		{name: "a page that does not say whether it is the last", setup: page(func(p map[string]any) { p["pageInfo"] = map[string]any{} })},
		{name: "an entry without its agent", setup: page(func(p map[string]any) { p["entries"] = []any{map[string]any{}} })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := daemon(t)
			w := botWatcher(t, d)
			d.SetAgents(history(tc.last...)...)
			refuseCreates(d)
			if tc.setup != nil {
				tc.setup(d)
			}
			res := startBot(t, w, checkedCommand, 3*time.Second, nil)
			if res.NotStarted != tc.notStarted {
				t.Errorf("notStarted = %v, want %v", res.NotStarted, tc.notStarted)
			}
			if n := checkPages(d); n != 1 {
				t.Errorf("the check asked for %d pages, want 1", n)
			}
			if n := len(d.Requests("agent.create.request")); n != 1 {
				t.Errorf("agent creates = %d, want 1", n)
			}
		})
	}
}

// labelled counts the daemon's agents that carry the checked command.
func labelled(t *testing.T, d *paseotest.Daemon) int {
	t.Helper()
	made := map[string]bool{}
	for _, r := range d.Requests("agent.create.request") {
		l, _ := r["labels"].(map[string]any)
		if l["intelligence.command"] != checkedCommand {
			t.Errorf("a create without the command's label: %v", l)
		}
	}
	for _, a := range d.Agents() {
		if l, _ := a["labels"].(map[string]any); l["intelligence.command"] == checkedCommand {
			made[fmt.Sprint(a["id"])] = true
		}
	}
	return len(made)
}

// A creation that made its agent and then failed to say so is never made again: the start is in
// doubt, and the same command, delivered again, gets the agent it already has.
func TestBotStartThatLostItsReplyMakesOneAgent(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		refusal string
		pages   int // the check runs only after a refusal: no answer is doubt enough
	}{
		"refused after the agent was made": {"initial prompt failed", 1},
		"no answer":                        {"", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := daemon(t)
			w := botWatcher(t, d)
			d.SetAgents(history()...)
			d.LoseCreateReply(&tc.refusal)
			if res := startBot(t, w, checkedCommand, 1500*time.Millisecond, nil); res.NotStarted {
				t.Fatalf("notStarted, but the agent exists: %+v", res)
			}
			if n := checkPages(d); n != tc.pages {
				t.Errorf("the check asked for %d pages, want %d", n, tc.pages)
			}
			d.LoseCreateReply(nil)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			res, err := w.Execute(ctx, Command{ID: checkedCommand, Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, nil, nil))})
			if err != nil || res.AgentID == "" {
				t.Fatalf("the command again: %+v, %v", res, err)
			}
			if n := labelled(t, d); n != 1 {
				t.Errorf("%d agents for the command, want 1", n)
			}
			if n := len(d.Requests("agent.create.request")); n != 2 {
				t.Errorf("agent creates = %d, want one for each delivery", n)
			}
		})
	}
}

// Deliveries of one command that run together each prove or doubt their own start in one page, and
// make at most one agent between them.
func TestConcurrentRefusedBotStarts(t *testing.T) {
	t.Parallel()
	const deliveries = 6
	refusal := "initial prompt failed"
	for name, tc := range map[string]struct {
		setup      func(d *paseotest.Daemon)
		notStarted bool
		agents     int
	}{
		"nothing was made":  {refuseCreates, true, 0},
		"an agent was made": {func(d *paseotest.Daemon) { d.LoseCreateReply(&refusal) }, false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := daemon(t)
			w := botWatcher(t, d)
			d.SetAgents(history()...)
			tc.setup(d)
			args := json.RawMessage(botStartArgs(t, nil, nil))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			refused := 0
			var mu sync.Mutex
			var wg sync.WaitGroup
			for range deliveries {
				wg.Go(func() {
					res, err := w.Execute(ctx, Command{ID: checkedCommand, Kind: BotTurnStartKind, Args: args})
					mu.Lock()
					defer mu.Unlock()
					if err == nil {
						if res.AgentID == "" || tc.agents == 0 {
							t.Errorf("a start succeeded: %+v", res)
						}
						return
					}
					refused++
					if res.NotStarted != tc.notStarted {
						t.Errorf("notStarted = %v, want %v (%v)", res.NotStarted, tc.notStarted, err)
					}
				})
			}
			wg.Wait()
			if n := labelled(t, d); n != tc.agents {
				t.Errorf("%d agents for the command, want %d", n, tc.agents)
			}
			if n := checkPages(d); n != refused || n == 0 {
				t.Errorf("%d refused starts asked for %d pages, want one each", refused, n)
			}
			if n := len(d.Requests("agent.create.request")); n != deliveries {
				t.Errorf("agent creates = %d, want %d", n, deliveries)
			}
		})
	}
}

// A start proved to have made nothing may run again as a new command, which starts one agent.
func TestBotStartRunsAgainAfterProvenRefusals(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	d.SetAgents(history()...)
	refuseCreates(d)
	for i := range 3 {
		if res := startBot(t, w, fmt.Sprintf("cmd-try-%d", i), 3*time.Second, nil); !res.NotStarted {
			t.Fatalf("try %d: in doubt, want notStarted", i)
		}
	}
	d.RefuseCreateAgent(nil)
	if res, err := execute(t, w, BotTurnStartKind, botStartArgs(t, nil, nil)); err != nil || res.AgentID == "" {
		t.Fatalf("the start after the refusals: %+v, %v", res, err)
	}
	if n := checkPages(d); n != 3 {
		t.Errorf("three refusals asked for %d pages, want 3", n)
	}
	if n := len(d.Requests("agent.create.request")); n != 4 {
		t.Errorf("agent creates = %d, want 4", n)
	}
}
