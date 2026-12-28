package testcapacity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Keep the standard library and dependencies cached by limiting compiler flags to this module.
// Go uses only the last -gcflags that matches a package.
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
