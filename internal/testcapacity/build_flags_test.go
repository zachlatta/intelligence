package testcapacity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// With -race the compiler has one thread for a package, so what a test build does not need is left out of
// this module's packages, and only theirs: the standard library and the dependencies stay cached. Go
// takes only the last -gcflags that matches a package, so there is one.
func TestTestBuildsLeaveOutWhatTheyDoNotNeed(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "\nGO_TEST_FLAGS += -gcflags='github.com/zachlatta/intelligence/...=-dwarf=false -l'\n"; strings.Count(string(b), want) != 1 {
		t.Errorf("the Makefile does not have one line %q", strings.TrimSpace(want))
	}
	if n := strings.Count(string(b), " -gcflags="); n != 1 {
		t.Errorf("the Makefile sets -gcflags %d times; Go would use only the last", n)
	}
}
