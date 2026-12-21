package web

import (
	"regexp"
	"testing"
)

func TestWebGroupsPartitionTests(t *testing.T) {
	t.Parallel()
	groups := webGroups(11)
	if len(groups) != 2 || groups[0].parallel+groups[1].parallel != 11 {
		t.Fatalf("groups exceed or waste the parallelism budget: %+v", groups)
	}
	for _, name := range []string{"TestAPI", "TestLive", "TestMigrate", "TestWorkflow", "Test", "Test_X", "ExampleHandler", "FuzzInput"} {
		matches := 0
		for _, g := range groups {
			if regexp.MustCompile(g.run).MatchString(name) && (g.skip == "" || !regexp.MustCompile(g.skip).MatchString(name)) {
				matches++
			}
		}
		if matches != 1 {
			t.Errorf("%s runs in %d groups", name, matches)
		}
	}
}
