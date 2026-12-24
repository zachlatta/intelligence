package bot

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// modelGroup inserts a model group of account and returns its id.
func (f *fixture) modelGroup(account int64, name, token string) string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO model_groups (account_id, name, token) VALUES ($1, $2, $3) RETURNING id::text`,
		account, name, token).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func wantBad(t *testing.T, err error, part string) {
	t.Helper()
	var be *Error
	if !errors.As(err, &be) || be.Status != 400 || !strings.Contains(be.Msg, part) {
		t.Fatalf("err = %v, want a 400 saying %q", err, part)
	}
}

// TestBotModelGroups: a bot's foreground and background models can each be a model group
// (named by token, name or id) instead of, or as well as, a fixed provider/model; a background
// left empty follows the foreground; another account's or a deleted group is refused; and a bot
// keeps a fixed model unless a group is given.
func TestBotModelGroups(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	frontier := f.modelGroup(f.ann, "Frontier Models", "frontier_models_model")
	opus := f.modelGroup(f.ann, "Claude Opus 5.5", "claude_opus_5_5_model")
	bobs := f.modelGroup(f.bob, "Bob's", "bobs_model")

	// A group alone: no fixed model, and the background follows the foreground.
	b, err := f.s.Create(f.ctx, f.ann, owner, Spec{Slug: "grouped", Name: "Grouped", ModelGroup: "frontier models"})
	if err != nil {
		t.Fatal(err)
	}
	if b.ModelGroupID != frontier || b.ModelGroup != "Frontier Models" || b.BGModelGroupID != frontier || b.BGModelGroup != "Frontier Models" ||
		b.Provider != "" || b.Model != "" || b.BGProvider != "" || b.BGModel != "" {
		t.Fatalf("grouped bot = %+v", b)
	}

	// By token and by id, with a fixed model kept as the fallback.
	sp := spec("mixed")
	sp.ModelGroup, sp.BGModelGroup = "{{claude_opus_5_5_model}}", strings.ToUpper(frontier)
	b, err = f.s.Create(f.ctx, f.ann, owner, sp)
	if err != nil {
		t.Fatal(err)
	}
	if b.ModelGroupID != opus || b.BGModelGroupID != frontier || b.Provider != "claude" || b.Model != "claude-opus-5-5" || b.BGModel != "claude-haiku-5-5" {
		t.Fatalf("mixed bot = %+v", b)
	}

	// An ID the group had before its token changed still names it.
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE model_groups SET token = 's_tier_model', token_aliases = ARRAY[token] WHERE id = $1`, frontier); err != nil {
		t.Fatal(err)
	}
	for i, ref := range []string{"frontier_models_model", "{{frontier_models_model}}", "s_tier_model"} {
		if old, err := f.s.Create(f.ctx, f.ann, owner, Spec{Slug: fmt.Sprintf("tier-%d", i), Name: "Tier", ModelGroup: ref}); err != nil || old.ModelGroupID != frontier {
			t.Fatalf("bot on %s = %+v (%v)", ref, old, err)
		}
	}

	// The SQL view names both groups.
	var fg, bg string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT model_group, bg_model_group FROM bot_status WHERE id = $1`, b.ID).Scan(&fg, &bg); err != nil ||
		fg != "Claude Opus 5.5" || bg != "Frontier Models" {
		t.Fatalf("bot_status groups %q %q (%v)", fg, bg, err)
	}

	for _, c := range []struct {
		spec Spec
		want string
	}{
		{Spec{Slug: "none", Name: "None"}, "model group or a provider/model"},
		{Spec{Slug: "half", Name: "Half", ModelGroup: "frontier_models_model", Provider: "claude"}, "model is required"},
		{Spec{Slug: "theirs", Name: "Theirs", ModelGroup: bobs}, "no model group"},
		{Spec{Slug: "nope", Name: "Nope", ModelGroup: "nope_model"}, "no model group"},
		{Spec{Slug: "bgnone", Name: "BG", Provider: "claude", Model: "m", BGProvider: "claude"}, "background model is required"},
	} {
		_, err := f.s.Create(f.ctx, f.ann, owner, c.spec)
		wantBad(t, err, c.want)
	}

	// A fixed bot keeps its models until a group is given; clearing the group keeps the fallback.
	fixed := f.bot(f.ann, "fixed")
	if fixed.ModelGroupID != "" || fixed.BGModelGroupID != "" {
		t.Fatalf("fixed bot has groups: %+v", fixed)
	}
	g := "Claude Opus 5.5"
	up, err := f.s.Update(f.ctx, f.ann, owner, "fixed", Patch{ModelGroup: &g})
	if err != nil {
		t.Fatal(err)
	}
	if up.ModelGroupID != opus || up.BGModelGroupID != "" || up.Model != "claude-opus-5-5" {
		t.Fatalf("updated = %+v", up)
	}
	empty := ""
	if up, err = f.s.Update(f.ctx, f.ann, owner, "fixed", Patch{ModelGroup: &empty}); err != nil || up.ModelGroupID != "" || up.Model != "claude-opus-5-5" {
		t.Fatalf("cleared = %+v (%v)", up, err)
	}
	// A group-only bot cannot lose its group without a fixed model.
	_, err = f.s.Update(f.ctx, f.ann, owner, "grouped", Patch{ModelGroup: &empty})
	wantBad(t, err, "model group or a provider/model")
	// Switching a group bot to a fixed model.
	p, m := "codex", "gpt-6"
	if up, err = f.s.Update(f.ctx, f.ann, owner, "grouped", Patch{ModelGroup: &empty, Provider: &p, Model: &m}); err != nil ||
		up.ModelGroupID != "" || up.Provider != "codex" || up.BGModelGroupID != frontier {
		t.Fatalf("switched = %+v (%v)", up, err)
	}

	// A deleted group cannot be chosen.
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE model_groups SET deleted_at = now() WHERE id = $1`, opus); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.Update(f.ctx, f.ann, owner, "fixed", Patch{ModelGroup: &g})
	wantBad(t, err, "no model group")
}
