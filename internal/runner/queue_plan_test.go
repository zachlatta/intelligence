package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const testQueueFile = "# how this repository's changes land\nmode shadow\nsolo login/ # signs people in\nsolo land.go # lands and pushes\n"

// planRig is a landRig whose main turned the merge queue on, and the runs' signed changes.
type planRig struct {
	*landRig
	dir   string // the host's queue directory
	runs  int
	items []PlanItem
	files map[string]string // bundle id -> file
}

func newPlanRig(t *testing.T, extra map[string]string) *planRig {
	t.Helper()
	g := &planRig{landRig: newLandRig(t, ""), dir: t.TempDir(), files: map[string]string{}}
	files := map[string]string{QueueFile: testQueueFile, LandListFile: testLandList, "app.txt": manyLines(nil), "README.md": manyLines(nil),
		"core/a.txt": "a\n", "internal/db/migrations/20260101T0000_first.sql": "CREATE TABLE first (id int);\n"}
	for p, body := range extra {
		files[p] = body
	}
	g.moveMain("files", files)
	return g
}

// signed is a run's change, one commit for each of edits, signed off on main as it is now, handed over in a bundle.
func (g *planRig) signed(name string, edits ...map[string]string) *PlanItem {
	g.t.Helper()
	g.runs++
	work := filepath.Join(g.t.TempDir(), "work")
	gitT(g.t, filepath.Dir(work), "clone", "-q", g.remote, work)
	for i, files := range edits {
		g.commit(work, fmt.Sprintf("%s %d", name, i+1), files)
	}
	return g.handOver(work)
}

func (g *planRig) handOver(work string) *PlanItem {
	g.t.Helper()
	head, base, patch, err := WorktreeChange(context.Background(), g.env(), work)
	if err != nil {
		g.t.Fatal(err)
	}
	b, err := ChangeBundle(context.Background(), g.env(), work, base, head, MaxChangeBundle)
	if err != nil {
		g.t.Fatal(err)
	}
	n := len(g.items) + 1
	id := fmt.Sprintf("%08d-0000-4000-8000-000000000001", n)
	g.files[id] = filepath.Join(g.t.TempDir(), "bundle")
	if err := os.WriteFile(g.files[id], b, 0o600); err != nil {
		g.t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	g.items = append(g.items, PlanItem{RunID: fmt.Sprintf("%08d-0000-4000-8000-000000000000", n), Sha: head, Base: base, Patch: patch,
		Bundle: id, Bytes: int64(len(b)), SHA256: hex.EncodeToString(sum[:])})
	return &g.items[len(g.items)-1]
}

func (g *planRig) request() PlanRequest {
	return PlanRequest{Remote: g.remote, Branch: "main", Items: g.items}
}

func (g *planRig) plan(tweak func(*PlanOptions)) PlanResult {
	g.t.Helper()
	o := PlanOptions{Dir: g.dir, Env: g.env(), Now: func() time.Time { return time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC) },
		Bundle: func(_ context.Context, id string) (string, error) { return g.files[id], nil }}
	if tweak != nil {
		tweak(&o)
	}
	res, err := PlanQueue(context.Background(), g.request(), o)
	if err != nil {
		g.t.Fatalf("PlanQueue: %v", err)
	}
	if err := res.Answers(g.request()); err != nil { // the server would drop it
		g.t.Fatalf("%v: %+v", err, res)
	}
	return res
}

// cars are the runs of train i by their number.
func cars(res PlanResult, i int) []int {
	if i >= len(res.Trains) {
		return nil
	}
	var out []int
	for _, c := range res.Trains[i].Items {
		out = append(out, runNumber(c.RunID))
	}
	return out
}

func runNumber(id string) (n int) {
	_, _ = fmt.Sscanf(id, "%d-", &n)
	return n
}

func outcome(t *testing.T, res PlanResult, run int) PlanOutcome {
	t.Helper()
	all := slices.Clone(res.Out)
	for _, tr := range res.Trains {
		all = append(all, tr.Items...)
	}
	for _, o := range all {
		if runNumber(o.RunID) == run {
			return o
		}
	}
	t.Fatalf("no outcome of change %d in %+v", run, res)
	return PlanOutcome{}
}

func wantCars(t *testing.T, res PlanResult, i int, want ...int) {
	t.Helper()
	if got := cars(res, i); !slices.Equal(got, want) {
		t.Fatalf("train %d has changes %v, want %v\n%+v", i+1, got, want, res)
	}
}

func line(i int, s string) map[string]string {
	return map[string]string{"app.txt": manyLines(map[int]string{i: s})}
}

func TestPlanPutsFiveChangesInOneTrain(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	for i := range 5 {
		name := fmt.Sprintf("part-%d.txt", i+1)
		g.signed(name, map[string]string{name: "one\n"}, map[string]string{name: "one\ntwo\n"})
	}
	res := g.plan(nil)
	wantCars(t, res, 0, 1, 2, 3, 4, 5)
	if len(res.Trains) != 1 || len(res.Out) != 0 || res.Mode != QueueShadow || res.Base != g.remoteMain() {
		t.Fatalf("plan %+v", res)
	}
	at := res.Base
	for _, c := range res.Trains[0].Items {
		if c.Base != at || c.Commits != 2 || c.SecondReview || c.SoloWhy != "" {
			t.Fatalf("change %+v does not follow %s with its own two commits", c, at)
		}
		at = c.Tip
	}
	if res.Trains[0].Tip != at {
		t.Fatalf("the train's tip is %s, its last change's %s", res.Trains[0].Tip, at)
	}
}

func TestPlanLeavesOutOnlyTheChangeThatConflicts(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	g.signed("one", line(3, "one"))
	g.signed("two", map[string]string{"two.txt": "2\n"})
	g.signed("three", map[string]string{"app.txt": manyLines(map[int]string{3: "three"}), "three.txt": "3\n"})
	g.signed("four", line(20, "four"))
	g.signed("five", map[string]string{"five.txt": "5\n"})
	res := g.plan(nil)
	wantCars(t, res, 0, 1, 2, 4, 5)
	out := outcome(t, res, 3)
	if out.State != PlanConflict || !slices.Equal(out.Files, []string{"app.txt"}) || !strings.Contains(out.Why, "app.txt") || len(res.Out) != 1 {
		t.Fatalf("the third change is %+v (out: %d)", out, len(res.Out))
	}
	if !slices.Equal(out.With, []string{g.items[0].RunID}) {
		t.Fatalf("it conflicts with %v, want the first change", out.With)
	}
}

func TestPlanNamesAConflictWithMain(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	g.signed("one", line(3, "one"))
	g.signed("two", map[string]string{"two.txt": "2\n"})
	g.moveMain("someone else", line(3, "main"))
	res := g.plan(nil)
	wantCars(t, res, 0, 2)
	if out := outcome(t, res, 1); out.State != PlanConflict || len(out.With) != 0 || !strings.Contains(out.Why, "main") {
		t.Fatalf("the first change is %+v", out)
	}
}

func TestPlanNeverTakesAnEditAfterTheSignoff(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	signed := *g.signed("one", map[string]string{"one.txt": "1\n"})
	g.signed("two", map[string]string{"two.txt": "2\n"})
	// The bundle that came holds another commit than the signed one.
	edited := g.signed("one", map[string]string{"one.txt": "1\nand more\n"})
	other := *edited
	g.items = g.items[:2]
	g.items[0].Bundle, g.items[0].Bytes, g.items[0].SHA256 = other.Bundle, other.Bytes, other.SHA256
	res := g.plan(nil)
	wantCars(t, res, 0, 2)
	if out := outcome(t, res, 1); out.State != PlanEdited {
		t.Fatalf("another commit than the signed one: %+v", out)
	}
	// The commit is the one named, and its patch is not the one that was signed.
	g.items[0] = other
	g.items[0].RunID, g.items[0].Patch = signed.RunID, signed.Patch
	res = g.plan(nil)
	wantCars(t, res, 0, 2)
	if out := outcome(t, res, 1); out.State != PlanEdited || !strings.Contains(out.Why, "one.txt") {
		t.Fatalf("another patch than the signed one: %+v", out)
	}
	// What came is not what was handed over.
	g.items[0] = signed
	g.items[0].SHA256 = strings.Repeat("0", 64)
	if out := outcome(t, g.plan(nil), 1); out.State != PlanNoCommits {
		t.Fatalf("a bundle with another checksum: %+v", out)
	}
}

func TestPlanOrdersMigrationsAfterMainsNewest(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	g := newPlanRig(t, nil)
	g.signed("one", map[string]string{dir + "20260102T0000_plants.sql": "CREATE TABLE plants (id int);\n",
		dir + "20260102T0001_pots.sql": "CREATE TABLE pots (id int);\n", "one.go": "// see 20260102T0000_plants\n"})
	g.signed("two", map[string]string{dir + "20260102T0002_beds.sql": "ALTER TABLE first ADD COLUMN bed text;\n"})
	g.signed("three", map[string]string{"three.txt": "3\n"})
	g.moveMain("a newer migration", map[string]string{dir + "20260105T1000_newer.sql": "SELECT 1;\n"})
	res := g.plan(nil)
	wantCars(t, res, 0, 1, 2, 3)
	want := [][]MigrationMove{
		{{From: "20260102T0000_plants.sql", To: "20260105T1001_plants.sql"}, {From: "20260102T0001_pots.sql", To: "20260105T1002_pots.sql"}},
		{{From: "20260102T0002_beds.sql", To: "20260105T1003_beds.sql"}}, nil}
	for i, c := range res.Trains[0].Items {
		if !slices.Equal(c.Migrations, want[i]) {
			t.Fatalf("change %d moves %v, want %v", i+1, c.Migrations, want[i])
		}
	}
	repo := g.repo()
	tip := res.Trains[0].Tip
	if got := gitT(t, repo, "show", tip+":one.go"); !strings.Contains(got, "20260105T1001_plants") {
		t.Fatalf("a reference keeps the old name: %q", got)
	}
	if got := gitT(t, repo, "ls-tree", "--name-only", tip, dir); strings.Contains(got, "20260102T") {
		t.Fatalf("the old names are still there:\n%s", got)
	}
	if n := strings.TrimSpace(gitT(t, repo, "rev-list", "--count", res.Base+".."+tip)); n != "3" {
		t.Fatalf("the train has %s commits, want each change's own one", n)
	}
}

// repo is the host's own copy of the repository.
func (g *planRig) repo() string { return queueRepoDir(g.dir, g.remote) }

// What the screen cannot judge goes alone, in its place, and says why. What cannot be right stays out.
func TestPlanIsolatesAMigrationItCannotJudge(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	g := newPlanRig(t, nil)
	g.signed("one", map[string]string{dir + "20260102T0000_drop.sql": "ALTER TABLE first DROP COLUMN id;\n"})
	g.signed("two", map[string]string{"two.txt": "2\n"})
	g.signed("three", map[string]string{dir + "20260102T0002_empty.sql": "DELETE FROM first;\n"})
	g.signed("four", map[string]string{dir + "20260101T0000_first.sql": "CREATE TABLE first (id bigint);\n"})
	res := g.plan(nil)
	wantCars(t, res, 0, 1)
	wantCars(t, res, 1, 2)
	if out := outcome(t, res, 1); !strings.Contains(out.SoloWhy, "cannot be sure to run") || !strings.Contains(out.SoloWhy, "DROP COLUMN") {
		t.Fatalf("a dropped column: %+v", out)
	}
	if out := outcome(t, res, 3); out.State != PlanLater || !strings.Contains(out.SoloWhy, "DELETE") {
		t.Fatalf("a change that deletes rows is not alone: %+v", out)
	}
	if out := outcome(t, res, 4); out.State != PlanSchema {
		t.Fatalf("an edited migration that already ran: %+v", out)
	}
}

// TestPlanIsolatesAFunctionTheLiveVersionCalls: a new function goes in a train with others only when nothing on main
// names it. A constant-returning overload of a function main calls could answer main's calls.
func TestPlanIsolatesAFunctionTheLiveVersionCalls(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	g := newPlanRig(t, map[string]string{"store.go": "// SELECT Garden_Total($1)\n"})
	g.signed("one", map[string]string{dir + "20260102T0000_total.sql": "CREATE FUNCTION garden_total(text) RETURNS int LANGUAGE SQL AS $$SELECT 1$$;\n"})
	g.signed("two", map[string]string{dir + "20260102T0001_fresh.sql": "CREATE FUNCTION fresh_beds() RETURNS int LANGUAGE SQL AS $$SELECT 1$$;\n"})
	res := g.plan(nil)
	wantCars(t, res, 0, 1)
	wantCars(t, res, 1, 2)
	if out := outcome(t, res, 1); !strings.Contains(out.SoloWhy, "garden_total") {
		t.Fatalf("an overload of a function main calls: %+v", out)
	}
}

// TestScreenLooksForADroppedFunction: each migration commits by itself, so a function one file makes and the
// next drops can answer the live version's calls in between.
func TestScreenLooksForADroppedFunction(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	g := newPlanRig(t, map[string]string{"store.go": "// SELECT garden_total($1)\n"})
	for _, name := range []string{"garden_total", "fresh_beds"} {
		g.signed(name, map[string]string{
			dir + "20260102T0000_make_" + name + ".sql": "CREATE FUNCTION " + name + "(text) RETURNS int LANGUAGE SQL AS $$SELECT 1$$;\n",
			dir + "20260102T0001_drop_" + name + ".sql": "DROP FUNCTION " + name + "(text);\n",
		})
	}
	res := g.plan(nil)
	wantCars(t, res, 0, 1)
	wantCars(t, res, 1, 2)
	if out := outcome(t, res, 1); !strings.Contains(out.SoloWhy, "garden_total") {
		t.Fatalf("a function that main calls, made and dropped: %+v", out)
	}
}

// TestScreenNeedsTheWholeTree: when the host cannot read the file that calls a function, or Git takes it
// for binary, "not found" is not "nothing calls it".
func TestScreenNeedsTheWholeTree(t *testing.T) {
	t.Parallel()
	const file = "internal/db/migrations/20260102T0000_total.sql"
	policy := migrationPolicy{roots: []string{"internal/db/migrations/"}, orderName: "timestamp"}
	screen := func(caller string, lose bool) (string, error) {
		g := newLandRig(t, "")
		work := filepath.Join(t.TempDir(), "work")
		gitT(t, filepath.Dir(work), "clone", "-q", g.remote, work)
		g.commit(work, "caller", map[string]string{"store.go": caller, "internal/db/migrations/20260101T0000_first.sql": "CREATE TABLE first (id int);\n"})
		base := gitT(t, work, "rev-parse", "HEAD")
		g.commit(work, "function", map[string]string{file: "CREATE FUNCTION garden_total(text) RETURNS int LANGUAGE SQL AS $$SELECT 1$$;\n"})
		head := gitT(t, work, "rev-parse", "HEAD")
		if lose {
			blob := gitT(t, work, "rev-parse", base+":store.go")
			object := filepath.Join(work, ".git", "objects", blob[:2], blob[2:])
			if err := os.Rename(object, object+".gone"); err != nil {
				t.Fatal(err)
			}
		}
		_, alone, err := policy.screen(t.Context(), g.env(), work, base, head, []string{file}, false)
		return alone, err
	}
	const call = "// SELECT garden_total($1)\n"
	if breaks, err := screen(call, true); err == nil {
		t.Errorf("a file the host cannot read was judged: %q", breaks)
	}
	if breaks, err := screen("\x00\n"+call, false); err != nil || !strings.Contains(breaks, "garden_total") {
		t.Errorf("a call in a file with a NUL byte: %q %v", breaks, err)
	}
	if breaks, err := screen("// nothing\n", false); err != nil || breaks != "" {
		t.Errorf("a function nothing calls: %q %v", breaks, err)
	}
}

// TestPlanTellsAHostErrorFromAVerdict: when the host's own Git cannot write what came (here its object
// store is not a directory), the plan is an error, made again later, not a verdict on the change. A
// change kept out by the database check did come whole, and the plan says so.
func TestPlanTellsAHostErrorFromAVerdict(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	g := newPlanRig(t, nil)
	g.signed("one", map[string]string{dir + "20260101T0000_first.sql": "CREATE TABLE first (id bigint);\n"})
	res := g.plan(nil)
	if out := outcome(t, res, 1); out.State != PlanSchema {
		t.Fatalf("an edited migration: %+v", out)
	}
	for _, s := range res.Steps {
		if s.Kind == "commits" && (!s.OK || !strings.HasPrefix(s.Detail, "1 of 1 signed changes came whole")) {
			t.Fatalf("the database check counted as commits that did not come: %+v", s)
		}
	}
	g.items = nil
	g.signed("two", map[string]string{"two.txt": "2\n"})
	// Bytes that are not a bundle, handed over as they were made, are a verdict on the change.
	junk := filepath.Join(t.TempDir(), "junk")
	if err := os.WriteFile(junk, []byte("not a bundle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("not a bundle\n"))
	signed := g.items[0]
	g.files["junk"], g.items[0].Bundle, g.items[0].Bytes, g.items[0].SHA256 = junk, "junk", 13, hex.EncodeToString(sum[:])
	if out := outcome(t, g.plan(nil), 1); out.State != PlanNoCommits {
		t.Fatalf("bytes that are no bundle: %+v", out)
	}
	g.items[0] = signed
	_, err := PlanQueue(context.Background(), g.request(), PlanOptions{Dir: g.dir, Env: g.env(),
		Bundle: func(_ context.Context, id string) (string, error) {
			pack := filepath.Join(g.repo(), "objects", "pack")
			if err := os.Rename(pack, pack+".gone"); err != nil {
				return "", err
			}
			return g.files[id], os.WriteFile(pack, nil, 0o600)
		}})
	if err == nil {
		t.Fatal("a host that cannot write the commits judged the change")
	}
}

func TestMigrationProblems(t *testing.T) {
	t.Parallel()
	for sql, want := range map[string][2]string{
		// It adds, or changes what it added.
		"CREATE TABLE a (id int); ALTER TABLE a DROP COLUMN id;":                                                  {},
		"CREATE TABLE a (id int); CREATE UNIQUE INDEX ON a (id); DELETE FROM a; DROP TABLE a":                     {},
		"ALTER TABLE a ADD COLUMN b text NOT NULL DEFAULT '';":                                                    {},
		"ALTER TABLE a ADD COLUMN b text CHECK (b IN ('x', 'y')), ADD COLUMN c int":                               {},
		"ALTER TABLE a ADD COLUMN b text NOT NULL DEFAULT 'x' CHECK (b IN ('x', 'y'))":                            {},
		"ALTER TABLE a ADD COLUMN b int; UPDATE a SET b = 1 WHERE id > 3;":                                        {},
		"ALTER TABLE a ADD COLUMN b uuid REFERENCES c(id) ON DELETE SET NULL":                                     {},
		"CREATE INDEX ON a (b DESC, c) INCLUDE (d) WHERE d IS NULL":                                               {},
		"CREATE VIEW v AS SELECT 1; COMMENT ON VIEW v IS 'DROP TABLE a; it''s fine'; GRANT SELECT ON v TO reader": {},
		"-- DROP TABLE a;\n/* DROP /* TABLE */ a; */ INSERT INTO a (b,c) VALUES ('DROP TABLE a', now());":         {},
		// It takes away, or changes what main has.
		"DROP TABLE IF EXISTS a;":                               {"DROP TABLE", ""},
		"ALTER TABLE a RENAME COLUMN b TO c;":                   {"RENAME", ""},
		"ALTER TABLE a RENAME TO c;":                            {"RENAME", ""},
		"ALTER TABLE ONLY public.a ALTER COLUMN b TYPE bigint;": {"TYPE", ""},
		"ALTER TABLE a ALTER COLUMN b SET NOT NULL;":            {"SET NOT NULL", ""},
		"ALTER TABLE a ALTER COLUMN b DROP DEFAULT;":            {"DROP DEFAULT", ""},
		"ALTER TABLE a ADD COLUMN x int, DROP COLUMN y;":        {"DROP COLUMN", ""},
		"DROP VIEW v;":                                              {"DROP VIEW", ""},
		"DROP FUNCTION f(int);":                                     {"DROP FUNCTION", ""},
		"CREATE OR REPLACE VIEW v AS SELECT 1":                      {"replaced", ""},
		"CREATE OR REPLACE FUNCTION f() RETURNS void":               {"replaced", ""},
		"UPDATE a SET b = 1;":                                       {"UPDATE", ""},
		"ALTER TABLE a ADD COLUMN b int; UPDATE a SET b = 1, c = 2": {"UPDATE", ""},
		// Rows of the live version may not meet it.
		"ALTER TABLE a ADD COLUMN b text NOT NULL;":                       {"NOT NULL", ""},
		"ALTER TABLE a ADD COLUMN b text NOT NULL DEFAULT NULL;":          {"NOT NULL", ""},
		"ALTER TABLE a ADD COLUMN b text UNIQUE;":                         {"unique", ""},
		"ALTER TABLE a ADD COLUMN b text CHECK (c IS NULL)":               {"CHECK", ""},
		"ALTER TABLE a ADD COLUMN b text CHECK (b IS NOT NULL)":           {"CHECK", ""},
		"ALTER TABLE a ADD COLUMN b text DEFAULT '' CHECK (b IN ('x'))":   {"CHECK", ""},
		"ALTER TABLE a ADD CONSTRAINT c CHECK (b > 0)":                    {"constraint", ""},
		"ALTER TABLE a ADD COLUMN b int GENERATED ALWAYS AS (1/c) STORED": {"computed", ""},
		"CREATE UNIQUE INDEX ON a (b)":                                    {"UNIQUE", ""},
		"CREATE INDEX ON a ((b::int))":                                    {"index", ""},
		"CREATE TABLE b (a int REFERENCES a(id))":                         {"foreign key", ""},
		"CREATE TRIGGER t BEFORE INSERT ON a EXECUTE FUNCTION f()":        {"trigger", ""},
		// A drop that hides: in code, behind a comment or a quote, or by making the thing again.
		"DO $$ BEGIN ALTER TABLE a DROP COLUMN b; END $$;":                   {"DO", ""},
		"DO $x$ BEGIN EXECUTE 'ALTER TABLE a DROP ' || 'COLUMN b'; END $x$;": {"DO", ""},
		"SELECT f();": {"SELECT", ""},
		"CALL f();":   {"CALL", ""},
		"CREATE FUNCTION f() RETURNS void LANGUAGE sql AS $$ DELETE FROM a; $$;":                           {"function", ""},
		"WITH x AS (DELETE FROM a RETURNING *) SELECT 1":                                                   {"WITH", ""},
		"INSERT INTO b SELECT f() FROM a":                                                                  {"INSERT", ""},
		"INSERT INTO b (c) SELECT other.count(1)":                                                          {"INSERT", ""},
		"ALTER TABLE a /*live*/ DROP COLUMN b;":                                                            {"DROP COLUMN", ""},
		"ALTER/**/TABLE a DROP/* /* */ */COLUMN b;":                                                        {"DROP COLUMN", ""},
		"ALTER TABLE a -- it's\n DROP -- $$\n COLUMN b; -- $$":                                             {"DROP COLUMN", ""},
		"COMMENT ON TABLE a IS '/*'; DROP TABLE a; COMMENT ON TABLE b IS '*/';":                            {"DROP TABLE", ""},
		"COMMENT ON TABLE a IS '--'; DROP TABLE a;":                                                        {"DROP TABLE", ""},
		"COMMENT ON TABLE a IS E'\\'; DROP TABLE b; --'; DROP TABLE a;":                                    {"DROP TABLE a", ""},
		"COMMENT ON TABLE a IS '\\'; DROP TABLE a; --';":                                                   {"DROP TABLE a", ""},
		`COMMENT ON COLUMN a."$$" IS ''; DROP TABLE a; COMMENT ON COLUMN a."$$" IS ''`:                     {"DROP TABLE", ""},
		"COMMENT ON TABLE a IS ''; /* DROP TABLE a;":                                                       {"does not end", ""},
		"CREATE FUNCTION f() RETURNS void AS $a$ x $b$":                                                    {"does not end", ""},
		`DROP TABLE U&"\0061"`:                                                                             {"Unicode", ""},
		"DROP TABLE a; CREATE TABLE a (id int);":                                                           {"DROP TABLE", ""},
		"DROP VIEW v; CREATE VIEW v AS SELECT 1;":                                                          {"DROP VIEW", ""},
		`CREATE TABLE "A" (id int); DROP TABLE a;`:                                                         {"DROP TABLE", ""},
		"CREATE TABLE b.a (id int); DROP TABLE a;":                                                         {"DROP TABLE", ""},
		"CREATE TEMP TABLE a (id int); DROP TABLE public.a;":                                               {"DROP TABLE", ""},
		"CREATE SCHEMA a; ALTER TABLE a DROP COLUMN b;":                                                    {"DROP COLUMN", ""},
		"CREATE TABLE b (id int); DROP TABLE b, a;":                                                        {"DROP TABLE a", ""},
		"CREATE TABLE b (id int); DROP TABLE b; DROP TABLE b":                                              {"DROP TABLE b", ""},
		"CREATE TABLE IF NOT EXISTS a (id int); ALTER TABLE a DROP COLUMN b;":                              {"DROP COLUMN", ""},
		"CREATE TABLE b (id int); ALTER TABLE b RENAME TO c; ALTER TABLE a RENAME TO b; DROP TABLE b":      {"DROP TABLE b", ""},
		"ALTER TABLE a DROP CONSTRAINT IF EXISTS c; ALTER TABLE a ADD CONSTRAINT c CHECK (b IN ('x','y'))": {"DROP CONSTRAINT", ""},
		"SET search_path = b; DROP TABLE a":                                                                {"SET", ""},
		"CREATE RULE r AS ON INSERT TO a DO INSTEAD NOTHING":                                               {"cannot judge", ""},
		// Rows it removes do not come back with the code.
		"DELETE FROM a;": {"", "DELETE"},
		// TRUNCATE skips ON DELETE and cascades over keys the reader cannot see.
		"TRUNCATE a;": {"TRUNCATE", ""},
		"CREATE TABLE b (id int); ALTER TABLE a ADD COLUMN c int REFERENCES b(id) ON DELETE SET NULL; TRUNCATE b CASCADE;": {"TRUNCATE", ""},
	} {
		breaks, keeps := MigrationProblems(sql)
		if (breaks != "") != (want[0] != "") || !strings.Contains(breaks, want[0]) || (keeps != "") != (want[1] != "") || !strings.Contains(keeps, want[1]) {
			t.Errorf("%s\n\tbreaks %q, cannot be undone %q; want %q", sql, breaks, keeps, want)
		}
	}
}

// The merge queue's own migration only adds, by its own rule.
func TestThisQueuesMigrationOnlyAdds(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob(filepath.Join("..", "db", "migrations", "*_merge_queue_shadow.sql"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	src, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if breaks, keeps := MigrationProblems(string(src)); breaks != "" || keeps != "" {
		t.Fatalf("breaks %q, keeps %q", breaks, keeps)
	}
}

func TestPlanIsolatesADropThatHides(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	g := newPlanRig(t, nil)
	g.signed("one", map[string]string{dir + "20260102T0000_do.sql": "DO $$ BEGIN ALTER TABLE first DROP COLUMN id; END $$;\n"})
	g.signed("two", map[string]string{dir + "20260102T0001_split.sql": "ALTER TABLE first /* an old\ncolumn */ DROP COLUMN id;\n"})
	g.signed("three", map[string]string{dir + "20260102T0002_drop.sql": "DROP TABLE first;\n", dir + "20260102T0003_again.sql": "CREATE TABLE first (id int);\n"})
	g.signed("four", map[string]string{dir + "20260102T0004_adds.sql": "CREATE TABLE second (id int);\n"})
	res := g.plan(nil)
	wantCars(t, res, 0, 1)
	wantCars(t, res, 1, 2)
	for i := range 3 {
		if out := outcome(t, res, i+1); !strings.Contains(out.SoloWhy, "cannot be sure to run") {
			t.Errorf("change %d: %+v", i+1, out)
		}
	}
	if out := outcome(t, res, 4); out.State != PlanLater || out.SoloWhy != "" {
		t.Errorf("a plain addition: %+v", out)
	}
}

// Two runs with the same signed commit each have an answer of their own.
func TestPlanAnswersEachRunOfOneCommit(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	g.signed("zero", line(3, "zero"))
	one := *g.signed("one", map[string]string{"app.txt": manyLines(map[int]string{3: "one"})})
	free := *g.signed("two", map[string]string{"two.txt": "2\n"})
	for i, it := range []PlanItem{one, free} {
		it.RunID = fmt.Sprintf("%08d-0000-4000-8000-000000000000", 4+i)
		g.items = append(g.items, it)
	}
	res := g.plan(nil)
	wantCars(t, res, 0, 1, 3)
	seen := map[int]string{}
	for _, o := range res.Out {
		if n := runNumber(o.RunID); seen[n] != "" {
			t.Errorf("change %d is answered twice", n)
		}
		seen[runNumber(o.RunID)] = o.State
	}
	if len(res.Out) != 3 || seen[2] != PlanConflict || seen[4] != PlanConflict || seen[5] != PlanOnMain {
		t.Fatalf("%+v", res)
	}
	// The second train tries what the first one tried on the same commit: the answer is still each run's own.
	p := planner{q: g.request(), tried: map[string]assembled{"main " + one.Sha: {out: PlanOutcome{RunID: one.RunID, Sha: one.Sha, State: PlanConflict, Files: []string{"app.txt"}}}}}
	_, out, err := p.assemble(t.Context(), "main", []waiting{{PlanItem: one}, {PlanItem: g.items[3]}})
	if err != nil || len(out) != 2 || out[0].RunID != one.RunID || out[1].RunID != g.items[3].RunID {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestPlanPutsSoloChangesInTrainsOfTheirOwn(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	g.signed("one", map[string]string{"one.txt": "1\n"})
	g.signed("two", map[string]string{"login/session.go": "package login\n"})
	g.signed("three", map[string]string{"three.txt": "3\n"})
	g.signed("four", map[string]string{"four.txt": "4\n"}).SoloWhy = "moves every garden"
	res := g.plan(nil)
	wantCars(t, res, 0, 1, 3)
	wantCars(t, res, 1, 2)
	if two := res.Trains[1]; !strings.Contains(two.SoloWhy, "signs people in") || !strings.Contains(two.SoloWhy, "login/") || two.Base != res.Trains[0].Tip {
		t.Fatalf("the next train %+v", two)
	}
	if out := outcome(t, res, 4); out.State != PlanLater || !strings.Contains(out.SoloWhy, "moves every garden") {
		t.Fatalf("the owner's own mark: %+v", out)
	}
	// First in line, it is the first train by itself.
	g.items[0], g.items[1] = g.items[1], g.items[0]
	res = g.plan(nil)
	wantCars(t, res, 0, 2)
	wantCars(t, res, 1, 1, 3)
}

// Changes that merge cleanly and stay the signed ones come out again cleanly too, as far as Git goes. So
// the plan is told of a conflict here, and TestRevertConflicts finds one with Git.
func TestPlanPutsAChangeAloneWhenTakingItBackConflicts(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	for _, n := range []string{"one.txt", "two.txt", "three.txt"} {
		g.signed(n, map[string]string{n: "x\n"})
	}
	res := g.plan(func(o *PlanOptions) {
		o.takeBack = func(ctx context.Context, env []string, repo, tip, from, to string) ([]string, error) {
			files, err := revertConflicts(ctx, env, repo, tip, from, to)
			if changed, _ := changedPaths(ctx, env, repo, from, to); slices.Contains(changed, "two.txt") && to != tip {
				files = append(files, "two.txt", "README.md", "internal/db/migrations/20260101T0000_first.sql")
			}
			return files, err
		}
	})
	wantCars(t, res, 0, 1, 3)
	wantCars(t, res, 1, 2)
	if why := res.Trains[1].SoloWhy; !strings.Contains(why, "taking it back") || !strings.Contains(why, "two.txt") || strings.Contains(why, "README") {
		t.Fatalf("the second change is alone because %q", why)
	}
}

func TestRevertConflicts(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	work := filepath.Join(t.TempDir(), "work")
	gitT(t, filepath.Dir(work), "clone", "-q", g.remote, work)
	base := gitT(t, work, "rev-parse", "HEAD")
	one := g.commit(work, "one", line(3, "one"))
	two := g.commit(work, "two", line(3, "one and two"))
	three := g.commit(work, "three", map[string]string{"three.txt": "3\n"})
	for _, tt := range []struct {
		from, to string
		want     []string
	}{{base, one, []string{"app.txt"}}, {one, two, nil}, {base, two, nil}, {two, three, nil}} {
		got, err := revertConflicts(context.Background(), g.env(), work, three, tt.from, tt.to)
		if err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("taking %s..%s back conflicts in %v (%v), want %v", short(tt.from), short(tt.to), got, err, tt.want)
		}
	}
}

// A change signed on top of another run's unlanded commits is not the signed one once those are in the
// train before it: today's rule for a land, which the plan keeps.
func TestPlanSendsAStackedChangeBack(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	g.signed("one", line(3, "one"))
	work := filepath.Join(t.TempDir(), "stacked")
	gitT(t, filepath.Dir(work), "clone", "-q", g.remote, work)
	g.commit(work, "the same as one", line(3, "one"))
	g.commit(work, "two 1", line(3, "one and two"))
	g.handOver(work)
	res := g.plan(nil)
	wantCars(t, res, 0, 1)
	if out := outcome(t, res, 2); out.State != PlanChanged || !strings.Contains(out.Why, "app.txt") {
		t.Fatalf("the stacked change is %+v", out)
	}
}

func TestPlanMarksASecondReview(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	g.signed("one", line(3, "one"))
	g.signed("two", line(20, "two"))
	g.signed("three", map[string]string{"core/three.txt": "3\n"})
	g.signed("four", map[string]string{"four.txt": "4\n"})
	g.moveMain("the risk list", map[string]string{"core/a.txt": "b\n"})
	res := g.plan(nil)
	wantCars(t, res, 0, 1, 2, 3, 4) // the risk list on both sides puts no change alone
	for i, want := range []string{"", "app.txt", "risk list", ""} {
		c := res.Trains[0].Items[i]
		if c.SecondReview != (want != "") || !strings.Contains(c.ReviewWhy, want) {
			t.Errorf("change %d: second review %v because %q, want %q", i+1, c.SecondReview, c.ReviewWhy, want)
		}
	}
}

func TestPlanLeavesOutWhatMainHas(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	g.signed("one", map[string]string{"one.txt": "1\n"})
	g.moveMain("the same from someone else", map[string]string{"one.txt": "1\n"})
	if out := outcome(t, g.plan(nil), 1); out.State != PlanOnMain {
		t.Fatalf("a change main has: %+v", out)
	}
}

func TestPlanFollowsTheFileOnMain(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, file, mode, says string }{
		{"off", "mode off\n", QueueOff, ""},
		{"none", "", QueueOff, ""},
		{"bad", "mode shadow\nlogin alone\n", QueueOff, "line 2"},
		{"no reason", "mode shadow\nsolo login/\n", QueueOff, "reason"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := newPlanRig(t, map[string]string{QueueFile: tt.file})
			if tt.file == "" {
				gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
				gitT(t, g.clone, "rm", "-q", QueueFile)
				gitT(t, g.clone, "commit", "-q", "-m", "no queue")
				gitT(t, g.clone, "push", "-q", "origin", "HEAD:main")
			}
			g.signed("one", map[string]string{"one.txt": "1\n", QueueFile: "mode shadow\n"}) // a run's own file decides nothing
			res := g.plan(nil)
			if res.Mode != tt.mode || len(res.Trains) != 0 || !strings.Contains(res.ConfigError, tt.says) || (tt.says == "") != (res.ConfigError == "") {
				t.Fatalf("plan %+v", res)
			}
		})
	}
}

func TestPlanSaysNothingChanged(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	g.signed("one", map[string]string{"one.txt": "1\n"})
	first := g.plan(nil)
	req := g.request()
	req.SinceBase = first.Base
	o := PlanOptions{Dir: g.dir, Env: g.env(), Bundle: func(context.Context, string) (string, error) {
		t.Error("an unchanged plan reads a bundle")
		return "", nil
	}}
	res, err := PlanQueue(context.Background(), req, o)
	if err != nil || !res.Unchanged || res.Base != first.Base {
		t.Fatalf("%+v, %v", res, err)
	}
}

// Shadow mode pushes nothing, and its copy of the repository has nowhere to push to.
func TestPlanNeverPushes(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	g.signed("one", map[string]string{"one.txt": "1\n"})
	g.signed("two", map[string]string{"login/x.go": "package login\n"})
	log := filepath.Join(t.TempDir(), "git.log")
	before := gitT(t, g.remote, "for-each-ref")
	res := g.plan(func(o *PlanOptions) { o.Env = append(o.Env, "GIT_TRACE="+log) }) // every git command, and those git runs
	wantCars(t, res, 0, 1)
	said, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(said), "\n") {
		if f := strings.Fields(l); slices.Contains(f, "push") || slices.Contains(f, "send-pack") || slices.Contains(f, "receive-pack") {
			t.Error(l)
		}
	}
	if !strings.Contains(string(said), "fetch") || !strings.Contains(string(said), "rebase") {
		t.Fatalf("the plan's git commands were not seen:\n%s", said)
	}
	if after := gitT(t, g.remote, "for-each-ref"); after != before {
		t.Errorf("the repository's refs moved:\n%s\n%s", before, after)
	}
	if got := strings.TrimSpace(gitT(t, g.repo(), "remote")); got != "" {
		t.Errorf("the queue's copy has a remote: %q", got)
	}
}

func TestChangeBundleIsBounded(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	work := filepath.Join(t.TempDir(), "work")
	gitT(t, filepath.Dir(work), "clone", "-q", g.remote, work)
	base := strings.TrimSpace(gitT(t, work, "rev-parse", "HEAD"))
	if _, err := ChangeBundle(context.Background(), g.env(), work, base, base, MaxChangeBundle); err == nil {
		t.Error("a bundle of no commits")
	}
	head := g.commit(work, "one", map[string]string{"one.txt": "1\n"})
	if _, err := ChangeBundle(context.Background(), g.env(), work, base, head, 10); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("a bundle over the limit: %v", err)
	}
}

// This repository's own file parses, and each path it names is one that is here.
func TestThisRepositorysQueueFile(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile(filepath.Join("..", "..", QueueFile))
	if err != nil {
		t.Fatal(err)
	}
	c, err := ParseQueueFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode != QueueLand || len(c.Solo) == 0 {
		t.Fatalf("%+v", c)
	}
	for _, r := range c.Solo {
		found, err := filepath.Glob(filepath.Join("..", "..", strings.TrimSuffix(r.Path, "/")))
		if err != nil || len(found) == 0 {
			t.Errorf("solo %s names nothing here", r.Path)
		}
	}
}

func TestPlanCapsTrainBatchSizeAtDefault(t *testing.T) {
	t.Parallel()
	if DefaultMaxBatch != 6 {
		t.Fatalf("DefaultMaxBatch = %d, want 6", DefaultMaxBatch)
	}
	g := newPlanRig(t, nil)
	for i := range 14 {
		name := fmt.Sprintf("item-%02d.txt", i+1)
		g.signed(name, map[string]string{name: fmt.Sprintf("%d\n", i+1)})
	}
	res := g.plan(nil)
	if len(res.Trains) != planTrains {
		t.Fatalf("got %d trains, want %d", len(res.Trains), planTrains)
	}
	wantCars(t, res, 0, 1, 2, 3, 4, 5, 6)
	wantCars(t, res, 1, 7, 8, 9, 10, 11, 12)
	for _, run := range []int{13, 14} {
		if out := outcome(t, res, run); out.State != PlanLater {
			t.Fatalf("change %d is %+v, want %s", run, out, PlanLater)
		}
	}
}

func TestPlanMaxBatchConfigurableAndBackfillsConflicts(t *testing.T) {
	t.Parallel()
	g := newPlanRig(t, nil)
	g.signed("one", line(3, "one"))
	g.signed("two", line(3, "conflict"))
	g.signed("three", map[string]string{"three.txt": "3\n"})
	g.signed("four", map[string]string{"four.txt": "4\n"})
	g.signed("five", map[string]string{"login/five.go": "package login\n"})
	g.signed("six", map[string]string{"six.txt": "6\n"})
	g.signed("seven", map[string]string{"seven.txt": "7\n"})

	res := g.plan(func(o *PlanOptions) { o.MaxBatch = 3 })
	// Train 1 packs 3 clean non-solo changes (backfilling past conflict #2 and skipping solo #5).
	wantCars(t, res, 0, 1, 3, 4)
	// Train 2 starts with solo #5, which stays alone even though MaxBatch is 3.
	wantCars(t, res, 1, 5)
	if out := outcome(t, res, 2); out.State != PlanConflict {
		t.Fatalf("change 2 is %+v, want conflict", out)
	}
	for _, run := range []int{6, 7} {
		if out := outcome(t, res, run); out.State != PlanLater {
			t.Fatalf("change %d is %+v, want %s", run, out, PlanLater)
		}
	}
}
