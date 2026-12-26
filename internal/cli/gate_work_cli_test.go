package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestUncommittedChangesButForTheReport(t *testing.T) {
	t.Parallel()
	top := t.TempDir()
	if err := os.WriteFile(filepath.Join(top, "report.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	status := " M app.txt\x00R  new name.txt\x00old name.txt\x00?? report.md\x00"
	if real, err := filepath.EvalSymlinks(top); err != nil {
		t.Fatal(err)
	} else {
		top = real
	}
	if n := countChanges(status, top, ""); n != 3 {
		t.Errorf("%d changes, want 3", n)
	}
	if n := countChanges(status, top, filepath.Join(top, "report.md")); n != 2 {
		t.Errorf("%d changes but for the report, want 2", n)
	}
}

func TestTheReflogKeepsChangesALaterAmendReplaced(t *testing.T) {
	t.Parallel()
	a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	log := c + " HEAD@{500}\n" + b + " HEAD@{400}\n" + b + " HEAD@{300}\n" + a + " HEAD@{200}\n"
	if got := reflogChanges(log); !slices.Equal(got, []int64{500, 300, 200}) {
		t.Errorf("changes = %v", got)
	}
	if got := reflogChanges(""); len(got) != 0 {
		t.Errorf("no reflog gives %v", got)
	}
}
