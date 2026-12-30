package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// prepare runs the first phase of a container release of items.
func (r *trainTestRepo) prepare(bundles string, items ...ContainerTrainItem) TrainPrepareOutput {
	r.t.Helper()
	out, err := TrainPrepare(r.t.Context(), TrainPrepareInput{TrainID: testTrainID, Repo: r.remoteURL(), Branch: "main", Rules: r.rules,
		RulesDigest: TrainDigest(r.rules), Items: items, BundlesDir: bundles, WorkDir: filepath.Join(r.t.TempDir(), "train")})
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func trainItemOf(t *testing.T, out TrainPrepareOutput, it ContainerTrainItem) ContainerTrainItemResult {
	t.Helper()
	for _, r := range out.Items {
		if r.RunID == it.RunID {
			return r
		}
	}
	t.Fatalf("no result for %s: %+v", it.RunID, out)
	return ContainerTrainItemResult{}
}

// Where an ordinary landing has the review run again, a container release does not land the change either.
func TestTrainPrepareSecondReview(t *testing.T) {
	t.Parallel()
	shared := "one\n2\n3\n4\n5\n6\n7\n8\nnine\n"
	repo := newTrainTestRepo(t, defaultContainerTrainRules(), "mode land\n", "", map[string]string{"shared.txt": shared})
	bundles := filepath.Join(t.TempDir(), "bundles")
	mine, _ := repo.makeItem(1, 101, "last line", map[string]string{"shared.txt": strings.Replace(shared, "nine", "NINE", 1)}, bundles)
	other, _ := repo.makeItem(2, 102, "other file", map[string]string{"b.txt": "two\n"}, bundles)
	first, _ := repo.makeItem(3, 103, "first line", map[string]string{"shared.txt": strings.Replace(shared, "one", "ONE", 1)}, bundles)

	// Beside another change of the file, it waits for that one to land.
	out := repo.prepare(bundles, first, mine)
	if got := trainItemOf(t, out, mine); out.Outcome != TrainOutcomeReady || got.Status != PlanLater || trainItemOf(t, out, first).Status != "applied" {
		t.Fatalf("beside a change of the same file: %+v", out)
	}

	moved := repo.advanceMain("first line", map[string]string{"shared.txt": strings.Replace(shared, "one", "ONE", 1)})
	out = repo.prepare(bundles, mine, other)
	if got := trainItemOf(t, out, mine); got.Status != PlanReview || !strings.Contains(got.Why, "shared.txt") {
		t.Fatalf("main changed its file: %+v", got)
	}
	if got := trainItemOf(t, out, other); out.Outcome != TrainOutcomeReady || got.Status != "applied" {
		t.Fatalf("the other change does not go on: %+v", out)
	}

	mine.ReviewedOn = moved
	if out = repo.prepare(bundles, mine); out.Outcome != TrainOutcomeReady || trainItemOf(t, out, mine).Status != "applied" {
		t.Fatalf("after its review on %s: %+v", short(moved), out)
	}
	// That review says nothing of what main changes after it.
	repo.advanceMain("second line", map[string]string{"shared.txt": strings.Replace(strings.Replace(shared, "one", "ONE", 1), "2\n", "two\n", 1)})
	if out = repo.prepare(bundles, mine); trainItemOf(t, out, mine).Status != PlanReview {
		t.Fatalf("main changed its file after the review: %+v", out)
	}
}

// A migration that the screen cannot judge goes alone, on the checks of an ordinary landing and the compatibility
// check, and says why. So does one that deletes stored data, as the very SQL that was signed.
func TestTrainPrepareUnknownMigration(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	for name, sql := range map[string]string{
		"replaced": "CREATE OR REPLACE VIEW totals AS SELECT 2 AS amount;\n",
		"DROP":     "ALTER TABLE items DROP COLUMN note;\n",
		"DELETE":   "DELETE FROM items;\n",
		"DO":       "DO $$ BEGIN DELETE FROM items; END $$;\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rules := defaultContainerTrainRules()
			// What the repository's own gate says of a migration holds here too.
			gates := "checks:\n  - name: marks\n    run: '! grep -L \"deploy:\" internal/db/migrations/*_unknown.sql | grep .'\n"
			repo := newTrainTestRepo(t, rules, "mode land\n", gates, map[string]string{dir + "20260101T0000_init.sql": "CREATE TABLE items (id bigint, note text);\n"})
			bundles := filepath.Join(t.TempDir(), "bundles")
			marked := "-- deploy: restart (the old version reads it)\n" + sql
			other, _ := repo.makeItem(1, 101, "other", map[string]string{"b.txt": "two\n"}, bundles)
			it, _ := repo.makeItem(2, 102, "migration", map[string]string{dir + "20260102T0000_unknown.sql": marked}, bundles)
			out := repo.prepare(bundles, it, other)
			got := trainItemOf(t, out, it)
			if out.Outcome != TrainOutcomeReady || got.Status != "applied" || !strings.Contains(got.SoloWhy, name) || trainItemOf(t, out, other).Status != "queued" {
				t.Fatalf("not alone, or not why: %+v", out)
			}
			var ran []string
			for _, c := range out.Checks {
				ran = append(ran, c.Name)
			}
			if s := strings.Join(ran, " "); !strings.Contains(s, "compatibility") || !strings.Contains(s, "preflight") || !strings.Contains(s, "marks") {
				t.Fatalf("ran only %s", s)
			}

			// Behind another change it waits its turn: it is never beside one.
			if out = repo.prepare(bundles, other, it); trainItemOf(t, out, it).Status == "applied" || trainItemOf(t, out, other).Status != "applied" {
				t.Fatalf("beside another change: %+v", out)
			}
			// What the ordinary landing's checks refuse is refused.
			bare, _ := repo.makeItem(3, 103, "no mark", map[string]string{dir + "20260102T0000_unknown.sql": sql}, bundles)
			if out = repo.prepare(bundles, bare); out.Outcome != TrainOutcomeChecksFailed || out.CulpritRunID != bare.RunID {
				t.Fatalf("went without its mark: %+v", out)
			}
			// The approval is for the SQL that was signed.
			it.HeadSHA = bare.HeadSHA
			if out = repo.prepare(bundles, it); trainItemOf(t, out, it).Status != PlanEdited {
				t.Fatalf("other SQL than the signed one: %+v", out)
			}
		})
	}
}

// What can only be wrong stays out: an edit of a migration that ran, and one that cannot be read.
func TestTrainPrepareRefusedMigration(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	repo := newTrainTestRepo(t, defaultContainerTrainRules(), "mode land\n", "", map[string]string{dir + "20260101T0000_init.sql": "CREATE TABLE items (id bigint);\n"})
	bundles := filepath.Join(t.TempDir(), "bundles")
	edited, _ := repo.makeItem(1, 101, "edit", map[string]string{dir + "20260101T0000_init.sql": "CREATE TABLE items (id int);\n"}, bundles)
	unread, _ := repo.makeItem(2, 102, "unread", map[string]string{dir + "20260102T0000_x.sql": "DROP TABLE items; /* no end\n"}, bundles)
	good, _ := repo.makeItem(3, 103, "good", map[string]string{"b.txt": "two\n"}, bundles)
	out := repo.prepare(bundles, edited, unread, good)
	if trainItemOf(t, out, edited).Status != PlanSchema || trainItemOf(t, out, unread).Status != PlanSchema || trainItemOf(t, out, good).Status != "applied" {
		t.Fatalf("%+v", out)
	}
}

// A migration that a newer one on main overtook gets a later name, as an ordinary landing gives it.
func TestTrainPrepareRenamesAnOvertakenMigration(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	rules := defaultContainerTrainRules()
	rules.MigrationOrder = "timestamp-legacy"
	repo := newTrainTestRepo(t, rules, "mode land\n", "", map[string]string{dir + "20260101T0000_init.sql": "CREATE TABLE items (id bigint);\n"})
	bundles := filepath.Join(t.TempDir(), "bundles")
	it, _ := repo.makeItem(1, 101, "late", map[string]string{dir + "20260102T0000_late.sql": "CREATE TABLE late (id bigint);\n"}, bundles)
	repo.advanceMain("newer", map[string]string{dir + "20260103T0000_newer.sql": "CREATE TABLE newer (id bigint);\n"})
	out := repo.prepare(bundles, it)
	got := trainItemOf(t, out, it)
	if out.Outcome != TrainOutcomeReady || len(got.Migrations) != 1 || got.Migrations[0].From != "20260102T0000_late.sql" || got.Migrations[0].To <= "20260103T0000_newer.sql" {
		t.Fatalf("%+v", out)
	}
}

// The plan holds a change to the paths that its automatic review read: a change with another path stays out, and
// the one beside it goes on. The commits that a land uploads later, from a worktree it rebased, are the same range.
func TestTrainPrepareReviewedPaths(t *testing.T) {
	t.Parallel()
	repo := newTrainTestRepo(t, defaultContainerTrainRules(), "mode land\n", "", nil)
	bundles := filepath.Join(t.TempDir(), "bundles")
	part, _ := repo.makeItem(1, 101, "two files", map[string]string{"a.txt": "one\n", "b.txt": "two\n"}, bundles)
	other, _ := repo.makeItem(2, 102, "another", map[string]string{"c.txt": "three\n"}, bundles)
	part.ReviewDigest = TrainDigest([]string{"a.txt"})
	out := repo.prepare(bundles, part, other)
	if got := trainItemOf(t, out, part); got.Status != PlanEdited || !strings.Contains(got.Why, "must cover all committed paths") || trainItemOf(t, out, other).Status != "applied" {
		t.Fatalf("a path that the review did not read: %+v", out)
	}

	part.ReviewDigest = TrainDigest([]string{"a.txt", "b.txt"})
	repo.advanceMain("moved", map[string]string{"d.txt": "four\n"})
	gitT(t, repo.work, "checkout", "-q", "-B", "rebased", part.HeadSHA)
	gitT(t, repo.work, "rebase", "-q", "origin/main")
	raw, err := SignedBundle(t.Context(), queueIdentity(os.Environ()), repo.work, part.BaseSHA, part.HeadSHA, MaxChangeBundle)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	part.BundleID, part.BundleBytes, part.BundleSHA = "bundle-late", int64(len(raw)), hex.EncodeToString(sum[:])
	if err := os.WriteFile(filepath.Join(bundles, trainBundleFile(part.BundleID)), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if out = repo.prepare(bundles, part, other); trainItemOf(t, out, part).Status != "applied" {
		t.Fatalf("the signed commits, uploaded at the land: %+v", out)
	}
}
