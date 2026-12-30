package db

import (
	"context"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Exported for the db_test package's tests.
var (
	MigrateFrom        = migrateFrom
	MigrationOrder     = migrationOrder
	ShippedMigrations  = func() ([]string, error) { return migrationNames(Migrations()) }
	ScramSecretMatches = scramSecretMatches
	MigrationDir       = Migrations
	// MigrateWithin is MigrateBeside with a limit of its own; with none, it waits for locks as long as it takes.
	MigrateWithin = func(ctx context.Context, p *pgxpool.Pool, dir fs.FS, limit time.Duration) error {
		if limit == 0 {
			return migrateFrom(ctx, p, dir)
		}
		return migrateWithin(ctx, p, dir, pace{limit: limit, lockWait: beside.lockWait})
	}
)

var BesideLockWait = beside.lockWait
