package paseo_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	. "github.com/zachlatta/intelligence/internal/paseo"
)

// The tables Paseo 0.23.0 makes for these two stores (its creation/receipts-table and
// workspace-registry-table modules), without their indexes.
const movedSchema = `
CREATE TABLE creation_receipts (identity TEXT PRIMARY KEY, kind TEXT NOT NULL, fingerprint TEXT NOT NULL,
  in_flight TEXT, phase TEXT NOT NULL, snapshot_json TEXT NOT NULL, created_at_ms INTEGER NOT NULL, updated_at_ms INTEGER NOT NULL);
CREATE TABLE creation_claims (claim_hash TEXT PRIMARY KEY,
  identity TEXT NOT NULL REFERENCES creation_receipts(identity) ON DELETE CASCADE);
CREATE TABLE creation_store_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE workspaces (workspace_id TEXT PRIMARY KEY, project_id TEXT, background INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL, archived_at TEXT, record_json TEXT NOT NULL);
CREATE TABLE workspace_registry_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`

const (
	creationsMoved  = `INSERT INTO creation_store_meta VALUES ('legacy_json_import_v1', '{"importedCount":1,"skippedCount":0,"prunedOnImportCount":0,"legacyDir":"pending"}')`
	workspacesMoved = `INSERT INTO workspace_registry_meta VALUES ('legacy_json_import_v1', '{"importedCount":1,"legacyFiles":"retired"}')`
)

// paseoDB opens home's paseo.db as the daemon does (WAL), and runs statements in it. The daemon
// "runs" until the returned connection is closed.
func paseoDB(t *testing.T, home string, statements ...string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: filepath.Join(home, "paseo.db")}).EscapedPath())
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	for _, s := range append([]string{"PRAGMA journal_mode = WAL"}, statements...) {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return db
}

func claimHash(workspaceID string) string {
	sum := sha256.Sum256([]byte(`["workspace","` + workspaceID + `"]`))
	return hex.EncodeToString(sum[:])
}

func creationRow(identity, workspaceID, key string) []string {
	return []string{
		`INSERT INTO creation_receipts VALUES ('` + identity + `', 'workspace', 'f', NULL, 'completed', '{"kind":"workspace","idempotencyKey":"` + key + `"}', 1, 1)`,
		`INSERT INTO creation_claims VALUES ('` + claimHash(workspaceID) + `', '` + identity + `')`,
	}
}

func creationFiles(t *testing.T, home, identity, workspaceID, key string) {
	t.Helper()
	dir := filepath.Join(home, "creations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		claimHash(workspaceID) + ".claim": identity,
		identity + ".json":                `{"snapshot":{"idempotencyKey":"` + key + `"}}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func wantKey(t *testing.T, home, workspaceID, want string) {
	t.Helper()
	if got, err := CreationKey(home, workspaceID); err != nil || got != want {
		t.Errorf("CreationKey(%s) = %q, %v; want %q", workspaceID, got, err, want)
	}
}

func listing(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

// Paseo 0.23 keeps creation receipts in paseo.db: CreationKey reads them there beside a live
// daemon (its last writes still in the WAL) and after it stopped (no WAL files), and leaves the
// home as it was.
func TestCreationKeyReadsAMovedStore(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "a home?#%41") // the path goes into a SQLite URI
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	rows := append([]string{movedSchema, creationsMoved}, creationRow("id-app", "wks_app", "draft_msg_1")...)
	db := paseoDB(t, home, append(rows, creationRow("id-cli", "wks_cli", "cli-key")...)...)
	check := func() {
		t.Helper()
		wantKey(t, home, "wks_app", "draft_msg_1")
		wantKey(t, home, "wks_cli", "cli-key")
		wantKey(t, home, "wks_opened", "")
	}
	check()
	tx, err := db.Begin() // a write in progress does not stop a reader, and is not read
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM creation_claims`); err != nil {
		t.Fatal(err)
	}
	check()
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if got := listing(t, home); got != "paseo.db" {
		t.Fatalf("the stopped daemon left %q", got)
	}
	before, err := os.ReadFile(filepath.Join(home, "paseo.db"))
	if err != nil {
		t.Fatal(err)
	}
	check()
	after, err := os.ReadFile(filepath.Join(home, "paseo.db"))
	if err != nil || string(after) != string(before) || listing(t, home) != "paseo.db" {
		t.Errorf("reading changed the home: %q, %v", listing(t, home), err)
	}
}

// The files count until paseo.db says the store has moved: Paseo makes the tables, then fills
// them, then writes the row, and only then renames the directory.
func TestCreationKeyWhilePaseoMovesTheStore(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	creationFiles(t, home, "id-app", "wks_app", "draft_msg_1")
	db := paseoDB(t, home) // 0.22 has a paseo.db too, without these tables
	wantKey(t, home, "wks_app", "draft_msg_1")
	wantKey(t, home, "wks_new", "")
	for _, s := range append([]string{movedSchema}, creationRow("id-half", "wks_half", "half")...) {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	wantKey(t, home, "wks_app", "draft_msg_1")
	wantKey(t, home, "wks_half", "") // not moved yet: only files count
	if _, err := db.Exec(creationsMoved); err != nil {
		t.Fatal(err)
	}
	for _, s := range append(creationRow("id-app", "wks_app", "draft_msg_1"), creationRow("id-new", "wks_new", "draft_msg_2")...) {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	wantKey(t, home, "wks_app", "draft_msg_1") // moved, the directory not renamed yet
	wantKey(t, home, "wks_new", "draft_msg_2")
	if err := os.Rename(filepath.Join(home, "creations"), filepath.Join(home, "creations.migrated")); err != nil {
		t.Fatal(err)
	}
	wantKey(t, home, "wks_app", "draft_msg_1")
	wantKey(t, home, "wks_new", "draft_msg_2")
}

// "" means "no receipt", and the caller keeps that answer. A database that cannot be read is an
// error instead, so it is asked again.
func TestCreationKeySaysWhenTheDatabaseCannotBeRead(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "paseo.db"), []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if key, err := CreationKey(home, "wks_app"); err == nil || !strings.Contains(err.Error(), "paseo.db") {
		t.Errorf("a broken database = %q, %v; want an error naming paseo.db", key, err)
	}
	creationFiles(t, home, "id-app", "wks_app", "draft_msg_1")
	wantKey(t, home, "wks_app", "draft_msg_1") // the files answer without it
	wantKey(t, t.TempDir(), "wks_app", "")     // no database at all: an old home

	broken := t.TempDir()
	paseoDB(t, broken, movedSchema, creationsMoved,
		`INSERT INTO creation_receipts VALUES ('id-bad', 'workspace', 'f', NULL, 'completed', '{', 1, 1)`,
		`INSERT INTO creation_claims VALUES ('`+claimHash("wks_bad")+`', 'id-bad')`)
	if key, err := CreationKey(broken, "wks_bad"); err == nil {
		t.Errorf("a broken receipt = %q with no error", key)
	}
}

// Once Paseo 0.23 has moved the registry into paseo.db it never reads the files again, so there is
// nothing to reconcile: saying "nothing to do" there would hide lost workspaces.
func TestReconcileWorkspacesRefusesAMovedHome(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeRegistry(t, home, "workspaces.v2.json", ws("wks_a", "2024-01-01T10:00:00.000Z"))
	writeRegistry(t, home, "workspaces.json", ws("wks_a", "2024-01-01T10:00:00.000Z"), ws("wks_b", "2024-01-01T11:00:00.000Z"))
	db := paseoDB(t, home, movedSchema)
	if got, err := ReconcileWorkspaces(home, true); err != nil || got.Added != 1 {
		t.Fatalf("before the move = %+v, %v; want 1 to add", got, err)
	}
	if _, err := db.Exec(workspacesMoved); err != nil {
		t.Fatal(err)
	}
	before := listing(t, filepath.Join(home, "projects"))
	refused := func(home string) {
		t.Helper()
		for _, check := range []bool{true, false} {
			if got, err := ReconcileWorkspaces(home, check); err == nil || !strings.Contains(err.Error(), "paseo.db") || got.Changed() || got.Wrote {
				t.Errorf("a moved home, check %v = %+v, %v; want a refusal naming paseo.db", check, got, err)
			}
		}
	}
	refused(home)
	if after := listing(t, filepath.Join(home, "projects")); after != before {
		t.Errorf("a refusal changed projects/: %q, was %q", after, before)
	}
	for _, name := range []string{"workspaces.v2.json", "workspaces.json"} {
		if err := os.Rename(filepath.Join(home, "projects", name), filepath.Join(home, "projects", name+".migrated")); err != nil {
			t.Fatal(err)
		}
	}
	refused(home) // as Paseo leaves it: only the renamed files

	// The marker file Paseo leaves in projects/ says so too, when paseo.db is gone.
	lost := t.TempDir()
	writeRegistry(t, lost, "workspaces.v2.json", ws("wks_a", "2024-01-01T10:00:00.000Z"))
	if err := os.WriteFile(filepath.Join(lost, "projects", "workspaces.v2.json.sqlite-migrated"), []byte(`{"migratedToSqlite":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(lost)

	// Whether an unreadable database holds the registry cannot be known.
	unreadable := t.TempDir()
	writeRegistry(t, unreadable, "workspaces.v2.json", ws("wks_a", "2024-01-01T10:00:00.000Z"))
	if err := os.WriteFile(filepath.Join(unreadable, "paseo.db"), []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(unreadable)
}
