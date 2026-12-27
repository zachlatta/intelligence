package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func releaseRig(t *testing.T, suite string) (*planRig, TrainHost) {
	rules := ReleaseRules{Branch: "main", Lane: "shared", Hosts: []string{"builder"}, Watch: "3m", Schema: []string{"schema/", "models/*.py", "internal/db/migrations/", "*.go"}, Ancestors: []string{}, Compatibility: "test -n \"$INTELLIGENCE_LAND_RANGE\"", Preflight: "test -f README.md", Suite: suite, Docker: "test -f app.txt", CI: []string{"build"}, Conditional: map[string]string{"models/*.py": "python"}, Health: "service", BotStart: "worker", Post: []string{"smoke"}}
	b, _ := json.Marshal(rules)
	g := newPlanRig(t, map[string]string{ReleaseFile: string(b), QueueFile: "mode land\nsolo login/ # identity\n", GatesFile: landGates})
	for _, k := range []string{"receive.denyDeletes", "receive.denyNonFastForwards"} {
		gitT(t, g.remote, "config", k, "true")
	}
	return g, TrainHost{Dir: g.dir, Remote: g.remote, Name: "builder", Rules: rules, Bundle: func(_ context.Context, id string) (string, error) { return g.files[id], nil }}
}

func TestReleaseExactGreen(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "test -f one")
	g.signed("first", map[string]string{"one": "a"})
	g.signed("second", map[string]string{"two": "b"})
	ctx := t.Context()
	build, err := h.Assemble(ctx, g.items)
	if err != nil {
		t.Fatal(err)
	}
	if len(build.Train.Items) != 2 {
		t.Fatalf("%+v", build)
	}
	proof, err := h.Test(ctx, build)
	if err != nil || !proof.Green(build) {
		t.Fatalf("%+v %v", proof, err)
	}
	for _, spoil := range []func(*TrainProof){
		func(p *TrainProof) { p.Head = p.Base }, func(p *TrainProof) { p.Base = p.Head }, func(p *TrainProof) { p.Checkout += "x" }, func(p *TrainProof) { p.Outcomes = p.Outcomes[:1] }, func(p *TrainProof) { p.Outcomes[0].Run = "true" }, func(p *TrainProof) { p.Outcomes[0].Result = GateFail },
	} {
		p := proof
		p.Outcomes = slices.Clone(proof.Outcomes)
		spoil(&p)
		if h.Push(ctx, build, p) == nil || g.remoteMain() != build.Train.Base {
			t.Fatal("pushed with a mismatched receipt")
		}
	}
	gitT(t, g.remote, "config", "receive.denyDeletes", "false")
	if h.Push(ctx, build, proof) == nil {
		t.Error("pushed with missing protection")
	}
	gitT(t, g.remote, "config", "receive.denyDeletes", "true")
	if err := h.Push(ctx, build, proof); err != nil {
		t.Fatal(err)
	}
	if g.remoteMain() != build.Train.Tip || h.Push(ctx, build, proof) == nil {
		t.Fatal("bad tip or repeated dispatch")
	}
	revert, err := h.TakeBack(ctx, build, build.Train.Items[0].RunID)
	if err != nil {
		t.Fatal(err)
	}
	paths := gitT(t, h.repo(), "diff", "--name-only", build.Train.Tip, revert)
	if paths != "one" || g.remoteMain() != build.Train.Tip {
		t.Fatalf("revert %q", paths)
	}
}

func TestReleaseTriage(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, suite string
		culprit     int
		reason      string
	}{
		{"edge", "test ! -e two", 2, "change"}, {"base", "test -e missing", 0, "base"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g, h := releaseRig(t, tt.suite)
			for _, name := range []string{"one", "two", "three"} {
				g.signed(name, map[string]string{name: name})
			}
			b, err := h.Assemble(t.Context(), g.items)
			if err != nil {
				t.Fatal(err)
			}
			p, err := h.Test(t.Context(), b)
			if err != nil || p.Green(b) || p.Failed == "" {
				t.Fatalf("%+v %v", p, err)
			}
			id, why, err := h.Triage(t.Context(), b, p)
			if err != nil || runNumber(id) != tt.culprit || !strings.Contains(why, tt.reason) {
				t.Fatalf("%q %q %v", id, why, err)
			}
			if id != "" {
				b, err = h.Assemble(t.Context(), []PlanItem{g.items[0], g.items[2]})
				if err != nil {
					t.Fatal(err)
				}
				p, err = h.Test(t.Context(), b)
				if err != nil || !p.Green(b) {
					t.Fatal(p, err)
				}
			}
		})
	}
}

func TestReleaseSecondRepository(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "test -f README.md")
	g.signed("schema", map[string]string{"models/model.py": "x=1"})
	g.signed("unrelated", map[string]string{"other": "x"})
	b, err := h.Assemble(t.Context(), g.items)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Train.Items) != 1 || !slices.Contains(b.Post, "ci:python") || !slices.ContainsFunc(b.Checks, func(c GateCheck) bool { return c.Name == "compatibility" }) {
		t.Fatal(b)
	}
	for _, bad := range []func(*TrainHost){func(h *TrainHost) { h.Rules.Lane = "" }, func(h *TrainHost) { h.Name = "other" }, func(h *TrainHost) { h.Remote = "https://example.com/group/app" }, func(h *TrainHost) { h.Rules.Ancestors = []string{strings.Repeat("a", 40)} }} {
		other := h
		bad(&other)
		if _, err := other.Assemble(t.Context(), g.items); err == nil {
			t.Fatal("missing or unapproved rule")
		}
	}
	p, err := h.Test(t.Context(), b)
	if err != nil || !p.Green(b) {
		t.Fatal(p, err)
	}
	if err := os.WriteFile(filepath.Join(p.Checkout, "edited"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if h.Push(t.Context(), b, p) == nil {
		t.Fatal("dirty checkout")
	}
	g.moveMain("remove rules", map[string]string{ReleaseFile: "{}"})
	if _, err := h.Assemble(t.Context(), g.items); err == nil {
		t.Fatal("no rules")
	}
}

func TestReleaseRebuildAndSchema(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "test -f file")
	g.moveMain("build", map[string]string{LandListFile: testLandList + "#!build cat source > dist/app\n", "source": "old", "dist/app": "old"})
	g.signed("built", map[string]string{"source": "new", "dist/app": "hand"})
	b, err := h.Assemble(t.Context(), g.items)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitT(t, h.repo(), "show", b.Train.Tip+":dist/app"); got != "new" {
		t.Fatal("stale build", got)
	}
	g.items = nil
	g.signed("migration", map[string]string{"internal/db/migrations/20260101T0001_second.sql": "ALTER TABLE first DROP COLUMN id;"})
	b, err = h.Assemble(t.Context(), g.items)
	if err != nil || len(b.Out) != 1 || b.Out[0].State != PlanSchema || b.Train.Tip != "" {
		t.Fatalf("unsafe migration: %+v %v", b, err)
	}
	g.items = nil
	g.signed("migration", map[string]string{"internal/db/migrations/20260101T0002_third.sql": "CREATE TABLE third (id int);"})
	b, err = h.Assemble(t.Context(), g.items)
	if err != nil || !slices.ContainsFunc(b.Checks, func(c GateCheck) bool { return c.Name == "compatibility" }) {
		t.Fatal("missing compatibility gate", err)
	}
}
