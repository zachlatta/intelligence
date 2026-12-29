package paseo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // pure Go: the host client is built without cgo, for Linux and macOS
)

// Paseo 0.23 moves its stores from JSON files into tables of home/paseo.db (which earlier versions
// have too, for other things). Its first start imports each store's files, writes the row
// legacyImportKey in the store's own meta table, and only then renames the files to *.migrated. The
// row decides: without it the files count, with it Paseo never reads them again.
const legacyImportKey = "legacy_json_import_v1"

const databaseTimeout = 5 * time.Second

// readDatabase runs read on home's paseo.db, opened read-only, and reports whether there is one.
// A live daemon is no obstacle: the database is in WAL mode, where a reader and the writer do not
// block each other. read may run more than once.
func readDatabase(home string, read func(context.Context, *sql.DB) error) (bool, error) {
	path := filepath.Join(home, "paseo.db")
	ctx, cancel := context.WithTimeout(context.Background(), databaseTimeout)
	defer cancel()
	for {
		before, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// A stopped daemon leaves no WAL files, and SQLite opens such a database read-only only as
		// immutable. That takes no locks, so the read counts only if no daemon started meanwhile.
		immutable := !walFiles(path)
		err = queryDatabase(ctx, path, immutable, read)
		if immutable {
			after, statErr := os.Stat(path)
			if statErr != nil || walFiles(path) || !os.SameFile(before, after) ||
				after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
				if ctx.Err() == nil {
					time.Sleep(20 * time.Millisecond)
					continue
				}
				err = errors.Join(err, ctx.Err())
			}
		}
		if err != nil {
			return true, fmt.Errorf("reading %s: %w", path, err)
		}
		return true, nil
	}
}

func walFiles(path string) bool {
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); err == nil {
			return true
		}
	}
	return false
}

func queryDatabase(ctx context.Context, path string, immutable bool, read func(context.Context, *sql.DB) error) (err error) {
	uri := "file:" + (&url.URL{Path: path}).EscapedPath() + "?mode=ro&_pragma=busy_timeout(2000)"
	if immutable {
		uri += "&immutable=1"
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	db.SetMaxOpenConns(1)
	return read(ctx, db)
}

// storeMoved reports whether Paseo has moved the store with this meta table into the database.
func storeMoved(ctx context.Context, db *sql.DB, metaTable string) (bool, error) {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, metaTable).Scan(&n); err != nil || n == 0 {
		return false, err
	}
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM `+metaTable+` WHERE key = ?`, legacyImportKey).Scan(&n)
	return n > 0, err
}
