//go:build lint

package hygiene

import (
	"path/filepath"
	"testing"
)

// Pure packages must not import internal/dbtest so `make test-unit` stays fast without Postgres.
// Only the explicitly listed DB-backed packages in allowedDBTestPackages may import it.
func TestPurePackagesDoNotImportDBTest(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	problems, err := checkPurePackagesDoNotImportDBTest(root, allowedDBTestPackages)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}
