package runner

import (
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
