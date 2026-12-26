package testcapacity

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// go test hands its environment to the test binaries, which the heap limits are for, and to the compiler
// too, which collects garbage without end under them on a large package. So -toolexec takes them off the
// compiler. Not -exec for the test binaries: with it go test never caches a result.
func TestHeapLimitsReachTheTestBinariesOnly(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "\nGO_TEST_ENV := GORACE=atexit_sleep_ms=0 GOGC=50 GOMEMLIMIT=384MiB\n"; !strings.Contains(string(b), want) {
		t.Errorf("the Makefile has no line %q", strings.TrimSpace(want))
	}
	if want := "\nGO_TEST_FLAGS += -toolexec='env -u GOGC -u GOMEMLIMIT'\n"; strings.Count(string(b), want) != 1 {
		t.Errorf("the Makefile does not have one line %q", strings.TrimSpace(want))
	}
	if line := regexp.MustCompile(`(?m)^[^#\n]*\s-?-exec[= ].*$`).FindString(string(b)); line != "" {
		t.Errorf("-exec turns off go test's result cache: %s", line)
	}
}
