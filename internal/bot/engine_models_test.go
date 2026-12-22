package bot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// fakeModels is a model group suggestion engine that answers each group with the next choice
// queued for it, recording the suggestion in the caller's transaction as the real one does.
type fakeModels struct {
	t       *testing.T
	choices map[string][]workflow.ModelChoice // by group id
	hosts   map[string]workflow.ModelChoice   // by host: its answer for any group, over choices
	asked   []workflow.ModelRequest
	by      []string
}

func (m *fakeModels) SuggestGroupModelTx(ctx context.Context, tx pgx.Tx, account int64, requestedBy string, req workflow.ModelRequest) (workflow.ModelChoice, error) {
	m.asked = append(m.asked, req)
	m.by = append(m.by, requestedBy)
	c, ok := m.hosts[req.Host]
	if !ok {
		queue := m.choices[req.Group]
		if len(queue) == 0 {
			m.t.Fatalf("no choice queued for group %s on %s", req.Group, req.Host)
		}
		c = queue[0]
		if len(queue) > 1 {
			m.choices[req.Group] = queue[1:]
		}
	}
	c.GroupID = req.Group
	var provider any
	if c.Provider != "" {
		provider = c.Provider
	}
	err := tx.QueryRow(ctx, `INSERT INTO workflow_model_suggestions (account_id, group_id, token, revision, provider, snapshot, message, host, requested_by)
		SELECT $1, id, token, revision, $3, '{}', $4, $5, $6 FROM model_groups WHERE id = $2 RETURNING id::text`,
		account, req.Group, provider, c.Message, req.Host, requestedBy).Scan(&c.SuggestionID)
	return c, err
}

func choice(provider, model, thinking string) workflow.ModelChoice {
	return workflow.ModelChoice{Eligible: true, Provider: provider, Model: model, Thinking: thinking, Message: provider + "/" + model}
}

// TestEngineResolvesModelGroupsAtDispatch: a bot whose model is a model group gets the group's
// best eligible provider/model/thinking for the host its turn starts on (each turn anew here, as the
// test's group has no members: keep_model_test.go has the turns that keep their model); the
// turn records the group and the suggestion; its warm agent carries over only while the
// choice stays the same; a background turn asks its background group; and no host means no
// suggestion is spent.
func TestEngineResolvesModelGroupsAtDispatch(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	fg := f.modelGroup(f.ann, "Frontier Models", "frontier_models_model")
	bg := f.modelGroup(f.ann, "Cheap Models", "cheap_models_model")
	models := &fakeModels{t: f.t, choices: map[string][]workflow.ModelChoice{
		fg: {choice("claude", "claude-opus-5-5", "high"), choice("claude", "claude-opus-5-5", "high"), choice("codex", "gpt-6", "medium")},
		bg: {choice("codex", "gpt-6-mini", "low")},
	}}
	f.e.Models = models
	b, err := f.s.Create(f.ctx, f.ann, owner, Spec{Slug: "chief", Name: "Chief", ModelGroup: "frontier_models_model", BGModelGroup: "cheap_models_model"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Hi")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	a := startArgs(t, f.commands(hostclient.BotTurnStartKind)[0])
	if a.Provider != "claude" || a.Model != "claude-opus-5-5" || a.Thinking != "high" || a.Mode == "" {
		t.Fatalf("start args = %+v", a)
	}
	if len(models.asked) != 1 || models.asked[0].Group != fg || models.asked[0].Host != "host-1" || models.by[0] != "bot:"+b.ID {
		t.Fatalf("asked %+v by %v", models.asked, models.by)
	}
	_, extra := f.turn(m.TurnID)
	if extra["model_group_id"] != fg || extra["model_suggestion_id"] == nil || extra["provider"] != "claude" {
		t.Fatalf("turn record = %v", extra)
	}
	f.finish(f.commands(hostclient.BotTurnStartKind)[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	f.agent("agent-1", "idle", 1, "Hello.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")

	// The same choice again: the warm agent carries over.
	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Again"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if a := startArgs(t, f.commands(hostclient.BotTurnStartKind)[1]); a.ReuseAgentID != "agent-1" || a.Model != "claude-opus-5-5" {
		t.Fatalf("second start = %+v", a)
	}
	f.finish(f.commands(hostclient.BotTurnStartKind)[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	f.agent("agent-1", "idle", 2, "Hello again.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	collects = f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[len(collects)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")

	// The group now ranks another model first: a new agent on it.
	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Third"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if a := startArgs(t, f.commands(hostclient.BotTurnStartKind)[2]); a.ReuseAgentID != "" || a.Provider != "codex" || a.Model != "gpt-6" || a.Thinking != "medium" {
		t.Fatalf("third start = %+v", a)
	}
	f.finish(f.commands(hostclient.BotTurnStartKind)[2].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-2"}, "")
	f.agent("agent-2", "idle", 1, "Done.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	collects = f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[len(collects)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")

	// A background turn asks the background group.
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Sweep"), Instructions: str("Sweep."), Every: str("24h")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if a := startArgs(t, f.commands(hostclient.BotTurnStartKind)[3]); a.Provider != "codex" || a.Model != "gpt-6-mini" || a.Thinking != "low" {
		t.Fatalf("background start = %+v", a)
	}
	if last := models.asked[len(models.asked)-1]; last.Group != bg {
		t.Fatalf("background asked %+v", last)
	}

	// No connected host: the turn waits and spends no suggestion.
	if _, err := f.s.Create(f.ctx, f.bob, owner, Spec{Slug: "solo", Name: "Solo", ModelGroup: f.modelGroup(f.bob, "Bob's", "bobs_model")}); err != nil {
		t.Fatal(err)
	}
	asked := len(models.asked)
	if _, err := f.s.PostMessage(f.ctx, f.bob, owner, "solo", "", "Hi"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.pass()
	if len(models.asked) != asked {
		t.Fatalf("a hostless turn asked for a model: %+v", models.asked[asked:])
	}
}

// TestEngineModelGroupWithNothingEligible: a group with nothing eligible falls back to the bot's
// fixed model when it has one, and otherwise fails the turn saying why.
func TestEngineModelGroupWithNothingEligible(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	g := f.modelGroup(f.ann, "Frontier Models", "frontier_models_model")
	none := workflow.ModelChoice{Message: "No eligible model in frontier_models_model on host-1: claude/claude-opus-5-5 on one (host-1): Quota exhausted."}
	f.e.Models = &fakeModels{t: f.t, choices: map[string][]workflow.ModelChoice{g: {none}}}

	sp := spec("fallback")
	sp.ModelGroup = g
	if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
		t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "fallback", "", "Hi")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	a := startArgs(t, f.commands(hostclient.BotTurnStartKind)[0])
	if a.Provider != "claude" || a.Model != "claude-opus-5-5" || a.Thinking != "high" {
		t.Fatalf("fallback start = %+v", a)
	}
	if turn, extra := f.turn(m.TurnID); turn.Status != TurnStarting || extra["model_group_id"] != g {
		t.Fatalf("fallback turn = %+v %v", turn, extra)
	}

	if _, err := f.s.Create(f.ctx, f.ann, owner, Spec{Slug: "grouped", Name: "Grouped", ModelGroup: g}); err != nil {
		t.Fatal(err)
	}
	m, err = f.s.PostMessage(f.ctx, f.ann, owner, "grouped", "", "Hi")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnQueued || turn.StartRetryAt == nil || !strings.Contains(turn.Error, "Quota exhausted") {
		t.Fatalf("no-model turn = %+v", turn)
	}

	// An engine without the suggestion engine cannot run a group-only bot either.
	f.e.Models = nil
	m, err = f.s.PostMessage(f.ctx, f.ann, owner, "grouped", "", "Again") // tries the waiting turn now
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnQueued || turn.StartRetryAt == nil || !strings.Contains(turn.Error, "model group") {
		t.Fatalf("unwired turn = %+v", turn)
	}
}

// TestContainerSpecCarriesTheChosenProvider: a container turn gets the credentials of the
// provider its model group chose, not only the bot's fixed ones.
func TestContainerSpecCarriesTheChosenProvider(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.publishImage()
	err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
		s, err := containerSpec(f.ctx, tx, Bot{Provider: "claude", BGProvider: "claude"}, "codex", time.Hour)
		if err != nil {
			return err
		}
		if strings.Join(s.Providers, ",") != "claude,codex" {
			t.Fatalf("providers = %v", s.Providers)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestEnginePromptLeavesOutWhatTheChosenProviderLoads: the whole bot prompt is composed for the
// provider the turn runs on, also when a model group chooses it as the turn starts. A provider
// whose agent loads AGENTS.md from the bot's directory gets it there only; any other gets it in
// the prompt.
func TestEnginePromptLeavesOutWhatTheChosenProviderLoads(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	g := f.modelGroup(f.ann, "Frontier Models", "frontier_models_model")
	f.e.Models = &fakeModels{t: f.t, choices: map[string][]workflow.ModelChoice{g: {choice("antigravity", "example-model", "")}}}
	const agents = "Example rule: check the example queue before every reply."

	start := func(slug string, sp Spec) hostclient.BotTurnStartArgs {
		t.Helper()
		if sp.Slug != "" {
			if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := f.s.PutFile(f.ctx, f.ann, owner, slug, "AGENTS.md", agents, ""); err != nil {
			t.Fatal(err)
		}
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, slug, "", "Hi")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		for _, c := range f.commands(hostclient.BotTurnStartKind) {
			if a := startArgs(t, c); a.TurnID == m.TurnID {
				return a
			}
		}
		tu, extra := f.turn(m.TurnID)
		t.Fatalf("%s: no start for its turn: %+v %v", slug, tu, extra)
		return hostclient.BotTurnStartArgs{}
	}

	// A model group picks antigravity over the bot's fixed provider: AGENTS.md is left to the agent.
	sp := Spec{Slug: "grouped", Name: "Grouped", Provider: "example-provider", Model: "example-model", ModelGroup: g}
	if a := start("grouped", sp); a.Provider != "antigravity" || strings.Contains(a.Prompt, agents) || !strings.Contains(a.Prompt, "## AGENTS.md") {
		t.Fatalf("antigravity start: provider %q, AGENTS.md in prompt %v", a.Provider, strings.Contains(a.Prompt, agents))
	}
	// A Claude bot whose files hold a CLAUDE.md: Claude loads that, not AGENTS.md, so the prompt has it.
	if _, err := f.s.Create(f.ctx, f.ann, owner, Spec{Slug: "shadowed", Name: "Shadowed", Provider: "claude", Model: "example-model"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "shadowed", "CLAUDE.md", "Example Claude instructions.", ""); err != nil {
		t.Fatal(err)
	}
	if a := start("shadowed", Spec{}); a.Provider != "claude" || strings.Count(a.Prompt, agents) != 1 {
		t.Fatalf("shadowed start: provider %q, AGENTS.md in prompt %d times", a.Provider, strings.Count(a.Prompt, agents))
	}
	// A fixed provider that loads no AGENTS.md of its own gets it in the prompt.
	sp = Spec{Slug: "fixed", Name: "Fixed", Provider: "example-provider", Model: "example-model"}
	if a := start("fixed", sp); a.Provider != "example-provider" || strings.Count(a.Prompt, agents) != 1 {
		t.Fatalf("fixed start: provider %q, AGENTS.md in prompt %d times", a.Provider, strings.Count(a.Prompt, agents))
	}
}
