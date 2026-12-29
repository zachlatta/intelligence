package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestReleasePathPolicy(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	for _, pattern := range []string{"schema/[", "/schema/", "../schema", "a/../b", "a/./b", "a//b", "a//", "*/", "src/*/", "a\\b", ".", "./", "a\x00b", " a", "C:/schema/"} {
		if validRepoPattern(pattern) {
			t.Errorf("accepted %q", pattern)
		}
	}
	for _, contents := range []string{"mode land\nsolo a*/ # unknown\n", "mode land\nsolo a/[ # unknown\n"} {
		if _, err := ParseQueueFile([]byte(contents)); err == nil {
			t.Error("accepted", contents)
		}
	}
	if _, err := ParseLandList([]byte("built src/*/\n")); err == nil {
		t.Error("accepted a glob as a directory prefix")
	}
	for _, change := range []func(*ReleaseRules){
		func(r *ReleaseRules) { r.Schema = []string{"schema/["} },
		func(r *ReleaseRules) { r.Schema = []string{"a/../b"} },
		func(r *ReleaseRules) { r.Conditional = map[string]string{"src/[": "check"} },
		func(r *ReleaseRules) { r.Conditional = map[string]string{"src/*/": "check"} },
		func(r *ReleaseRules) { r.Migrations = []string{"*/"} },
		func(r *ReleaseRules) { r.Migrations = []string{"schema/*.sql"} },
		func(r *ReleaseRules) { r.Migrations = nil },
		func(r *ReleaseRules) { r.MigrationOrder = "" },
		func(r *ReleaseRules) { r.MigrationOrder = "unknown" },
		func(r *ReleaseRules) { r.Schema = []string{} },
	} {
		bad := h
		change(&bad.Rules)
		raw, err := json.Marshal(bad.Rules)
		if err != nil {
			t.Fatal(err)
		}
		g.moveMain("pin", map[string]string{ReleaseFile: string(raw)})
		g.items = nil
		g.signed("unsafe", map[string]string{"schema/v.sql": "ALTER TABLE x DROP COLUMN y;"})
		g.signed("unrelated", map[string]string{"other": "ok"})
		if _, err := bad.Assemble(t.Context(), g.items); err == nil {
			t.Errorf("accepted matching invalid policies: %+v", bad.Rules)
		}
	}
}

func TestReleaseMigrationInventory(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	g.moveMain("initial", map[string]string{"schema/20260102T0000_initial.sql": "CREATE VIEW totals AS SELECT 1 AS amount;"})
	const replace = "CREATE OR REPLACE VIEW totals AS SELECT 2 AS amount;"
	for _, p := range []string{
		"schema/20260102T0000_initial.sql", "schema/002.sql", "schema/20260103T0000_bad.py",
		"schema/20260103T0000_bad.go", "schema/20260103T0000_bad.SQL", "schema/20260103T0000_Bad.sql",
		"schema/20261303T0000_bad.sql", "schema/20260103T0000_bad__name.sql", "schema/20260103T0000_123.sql", "schema/nested/20260103T0000_bad.sql",
		"schema/20260101T0000_late.sql", "models/002.py", "002.go",
	} {
		g.signed(p, map[string]string{p: "CREATE TABLE ok (id int);"})
	}
	check := func(reason string) {
		t.Helper()
		b, err := h.Assemble(t.Context(), g.items)
		if err != nil || len(b.Train.Items) != 0 || len(b.Out) != len(g.items) {
			t.Fatalf("unread migration: %+v %v", b, err)
		}
		for _, out := range b.Out {
			if out.State != PlanSchema || !strings.Contains(out.Why, reason) {
				t.Errorf("wanted schema exclusion: %+v", out)
			}
		}
	}
	check("")
	g.items = nil
	g.signed("pending", map[string]string{"schema/20260103T0001_pending.sql": replace})
	g.signed("another", map[string]string{"schema/20260103T0002_another.sql": "CREATE OR REPLACE VIEW totals AS SELECT 5 AS amount;"})
	alone := func() {
		t.Helper()
		b, err := h.Assemble(t.Context(), g.items)
		if err != nil || len(b.Train.Items) != 1 || len(b.Out) != 0 || !strings.Contains(b.Train.SoloWhy, "replaced (totals)") ||
			!slices.ContainsFunc(b.Checks, func(c GateCheck) bool { return c.Name == "compatibility" }) {
			t.Fatalf("a migration it cannot judge: %+v %v", b, err)
		}
	}
	alone()
	g.items = nil
	g.signed("stale", map[string]string{"schema/20260105T0000_stale.sql": replace})
	g.moveMain("newer view", map[string]string{"schema/20260104T0000_main.sql": "CREATE OR REPLACE VIEW totals AS SELECT 4 AS amount;"})
	alone()
	g.items = nil
	g.signed("oversized", map[string]string{"schema/20260106T0000_large.sql": strings.Repeat(" ", maxSQLBlob+1)})
	check("byte limit")
	g.items = nil
	g.signed("combined", map[string]string{
		"schema/20260106T0000_one.sql":   strings.Repeat(" ", maxSQLBlob),
		"schema/20260106T0001_two.sql":   strings.Repeat(" ", maxSQLChange-maxSQLBlob),
		"schema/20260106T0002_three.sql": ";",
	})
	check("byte limit")
}

func TestReleaseMigrationOrderAndTakeBack(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	const a = "schema/20260104T0000_create.sql"
	const b = "schema/20260104T0001_alter.sql"
	g.signed("ordered", map[string]string{b: "ALTER TABLE pots DROP COLUMN id;", a: "CREATE TABLE pots(id int, name text);", "code": "new"})
	g.signed("separate", map[string]string{"unrelated": "other"})
	build, err := h.Assemble(t.Context(), g.items)
	if err != nil || len(build.Train.Items) != 1 || !slices.ContainsFunc(build.Checks, func(c GateCheck) bool { return c.Name == "compatibility" }) {
		t.Fatalf("ordered migrations: %+v %v", build, err)
	}
	p, err := h.Test(t.Context(), build)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Push(t.Context(), build, p); err != nil {
		t.Fatal(err)
	}
	back, err := h.TakeBack(t.Context(), build, build.Train.Items[0].RunID)
	if err != nil {
		t.Fatal(err)
	}
	if files := gitT(t, h.repo(), "diff", "--name-only", build.Train.Tip, back); files != "code" {
		t.Fatal("removed applied migrations", files)
	}
}

func TestReleaseRetainsHistoricalMigrationFormats(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	base := g.remoteMain()
	tip := g.moveMain("historical", map[string]string{"schema/older.py": "pass", "schema/old.go": "package old", "schema/init.SQL": "SELECT 1;", "code": "old"})
	// Simulate an already deployed historical range. New assembly rejects these formats.
	g.signed("later", map[string]string{"next": "new"})
	if _, err := h.Assemble(t.Context(), g.items); err != nil {
		t.Fatal(err)
	}
	build := TrainBuild{Remote: h.Remote, Rules: h.Rules, Train: PlannedTrain{Base: base, Tip: tip, Items: []PlanOutcome{{Base: base, Tip: tip, RunID: "item"}}}}
	// Serialize without the field that did not exist in older policies.
	encoded, err := json.Marshal(build)
	if err != nil {
		t.Fatal(err)
	}
	stored := make(map[string]json.RawMessage)
	if err := json.Unmarshal(encoded, &stored); err != nil {
		t.Fatal(err)
	}
	rules := make(map[string]json.RawMessage)
	if err := json.Unmarshal(stored["Rules"], &rules); err != nil {
		t.Fatal(err)
	}
	delete(rules, "Migrations")
	delete(rules, "MigrationOrder")
	rules["Schema"] = json.RawMessage(`["schema/"]`)
	stored["Rules"], err = json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	var old TrainBuild
	if err := json.Unmarshal(encoded, &old); err != nil || old.Rules.Migrations != nil || !slices.Equal(old.Rules.Schema, []string{"schema/"}) {
		t.Fatalf("historical policy: %+v %v", old.Rules, err)
	}
	for _, roots := range [][]string{nil, {}, {"schema/*"}, {"../schema/"}, {"bad*/"}} {
		old.Rules.Migrations = roots
		if roots != nil {
			old.Rules.MigrationOrder = h.Rules.MigrationOrder
		}
		host := h
		host.Rules = old.Rules
		for _, release := range []TrainHost{h, host} {
			if _, err := release.TakeBack(t.Context(), old, "item"); err == nil || !strings.Contains(err.Error(), "migration roots") {
				t.Errorf("missing or invalid mapping %v: %v", roots, err)
			}
		}
	}
	back, err := h.TakeBack(t.Context(), build, "item")
	if err != nil {
		t.Fatal(err)
	}
	if files := gitT(t, h.repo(), "diff", "--name-only", tip, back); files != "code" {
		t.Fatal("removed historical migrations", files)
	}
}

func TestQueueRechecksAssembledMigrations(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	g.signed("safe", map[string]string{"code": "new"})
	res := g.plan(func(o *PlanOptions) {
		o.migrations = []string{"schema/"}
		o.migrationOrder = "timestamp"
		o.Rebase = func(_ context.Context, _ []string, dir, head, _ string) (RebaseResult, error) {
			gitT(t, dir, "checkout", "-q", "--detach", head)
			tip := g.commit(dir, "generated", map[string]string{"schema/20260102T0000_output.sql": "DROP TABLE first;"})
			return RebaseResult{Head: tip}, nil
		}
	})
	if out := outcome(t, res, 1); out.State != PlanSchema || len(res.Trains) > 0 {
		t.Fatalf("generated migration escaped screening: %+v", res)
	}
}

func TestMigrationBlobLimits(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	for _, limit := range []int{maxSQLBlob, 128} {
		for _, delta := range []int{-1, 0, 1} {
			src := strings.Repeat("x", limit+delta)
			head := g.moveMain("blob", map[string]string{"blob": src})
			remaining := limit
			if limit == maxSQLBlob {
				remaining = maxSQLChange
			}
			body, err := migrationBlob(t.Context(), g.env(), g.remote, head+":blob", remaining)
			if delta > 0 {
				if !errors.Is(err, errSQLBytes) || body != "" {
					t.Fatalf("partial read %d bytes, error %v", len(body), err)
				}
			} else if err != nil || body != src {
				t.Fatalf("lost valid blob at %d bytes: %v", len(src), err)
			}
		}
	}
}

func TestReleaseAppliedMigrationAndUnknownOrder(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	const old = "schema/20260102T0000_initial.sql"
	g.moveMain("initial", map[string]string{old: "CREATE TABLE original(id int);"})
	for _, op := range []string{"delete", "move"} {
		dir := t.TempDir()
		gitT(t, dir, "clone", "-q", g.remote, ".")
		if op == "delete" {
			gitT(t, dir, "update-index", "--force-remove", old)
		} else {
			gitT(t, dir, "mv", old, "schema/20260103T0000_renamed.sql")
		}
		gitT(t, dir, "commit", "-qm", op)
		g.handOver(dir)
	}
	b, err := h.Assemble(t.Context(), g.items)
	if err != nil || len(b.Out) != 2 || len(b.Train.Items) != 0 {
		t.Fatalf("changed an applied migration: %+v %v", b, err)
	}
	for _, out := range b.Out {
		if out.State != PlanSchema {
			t.Errorf("applied migration: %+v", out)
		}
	}
	g.items = nil
	g.moveMain("old convention", map[string]string{"schema/001.sql": "CREATE TABLE early(id int);"})
	g.signed("new", map[string]string{"schema/20260104T0000_new.sql": "CREATE TABLE later(id int);"})
	b, err = h.Assemble(t.Context(), g.items)
	if err != nil || len(b.Out) != 1 || b.Out[0].State != PlanSchema || !strings.Contains(b.Out[0].Why, "order") {
		t.Fatalf("unknown ordering convention: %+v %v", b, err)
	}
}

func TestReleaseSchemaSourceIsolation(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	for _, file := range []string{"tables.go", "models/tables.py"} {
		g.items = nil
		g.signed("schema source", map[string]string{file: "source"})
		g.signed("other", map[string]string{"other": "other"})
		b, err := h.Assemble(t.Context(), g.items)
		if err != nil || len(b.Train.Items) != 1 || b.Train.Items[0].RunID != g.items[0].RunID ||
			!slices.ContainsFunc(b.Checks, func(c GateCheck) bool { return c.Name == "compatibility" }) {
			t.Fatalf("source %s: %+v %v", file, b, err)
		}
	}
}

func TestMigrationNameParity(t *testing.T) {
	t.Parallel()
	// The built-in runner accepts numeric descriptions and uses the full
	// filename to order migrations written in the same UTC minute.
	for _, tt := range []struct {
		name string
		want bool
	}{
		{"20260101T0000_2fa.sql", true},
		{"20260101T0000_123.sql", true},
		{"20260101T0000_add_2fa.sql", true},
		{"20251231T2359_old.sql", false},
		{"00010101T0000_old.sql", false},
		{"20260229T0000_invalid.sql", false},
		{"20260101T2500_invalid.sql", false},
		{"20260101T0000_bad__stem.sql", false},
		{"0050_closed.sql", false},
	} {
		if got := orderedMigration("timestamp-legacy", tt.name); got != tt.want {
			t.Errorf("%q: accepted %v, want %v", tt.name, got, tt.want)
		}
	}
	if orderedMigration("timestamp", "20260101T0000_123.sql") {
		t.Fatal("numeric description admitted under custom convention")
	}
	for _, tt := range []struct {
		base []string
		next string
		ok   bool
	}{
		{nil, "20251231T2359_old.sql", false},
		{[]string{"0050_last.sql"}, "20251231T2359_old.sql", false},
		{[]string{"0001_first.sql", "0050_last.sql"}, "20260101T0000_2fa.sql", true},
		{[]string{"20260101T0000_2fa.sql"}, "20260101T0000_add.sql", true},
		{[]string{"20260101T0000_add.sql"}, "20260101T0000_2fa.sql", false},
		{[]string{"0001_first.sql", "0001_again.sql"}, "20260101T0000_next.sql", false},
		{[]string{"0000_zero.sql"}, "20260101T0000_next.sql", false},
		{[]string{"0051_new.sql"}, "20260101T0000_next.sql", false},
		{[]string{"0001_bad__stem.sql"}, "20260101T0000_next.sql", false},
	} {
		var before []string
		for _, n := range tt.base {
			before = append(before, migrationsDir+n)
		}
		why := (migrationPolicy{}).order(migrationsDir, before, []string{migrationsDir + tt.next}, true)
		if (why == "") != tt.ok {
			t.Errorf("base %v, next %q: %q", tt.base, tt.next, why)
		}
	}
}

func TestMigrationFileCount(t *testing.T) {
	t.Parallel()
	files := []string{"source.go"}
	for i := range 4097 {
		files = append(files, fmt.Sprintf("%s20260101T0000_item_%04d.sql", migrationsDir, i))
	}
	for _, count := range []int{4095, 4096, 4097} {
		got, err := (migrationPolicy{}).inventory(files[:count+1])
		if count > 4096 {
			if err == nil || len(got) != 0 {
				t.Fatalf("accepted a prefix of %d files", count)
			}
		} else if err != nil || len(got) != count {
			t.Fatalf("got %d of %d files: %v", len(got), count, err)
		}
	}
}

func TestReleaseConfigurationLimits(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	raw, err := json.Marshal(h.Rules)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{QueueFile, ReleaseFile} {
		for _, delta := range []int{-1, 0, 1} {
			src := string(raw)
			if file == QueueFile {
				src = "mode land\n"
			}
			src += strings.Repeat(" ", maxQueueConfig+delta-len(src))
			base := g.moveMain("policy", map[string]string{file: src})
			if err := h.policy(t.Context(), base); (err != nil) != (delta > 0) {
				t.Errorf("%s delta %d: %v", file, delta, err)
			}
			if delta > 0 {
				body, err := configBlob(t.Context(), h.env(), h.Remote, base+":"+file)
				if err == nil || len(body) != 0 {
					t.Fatal("returned a partial configuration")
				}
			}
		}
		if file == QueueFile {
			g.moveMain("restore", map[string]string{file: "mode land\n"})
		}
	}
}
