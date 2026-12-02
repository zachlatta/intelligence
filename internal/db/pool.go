package db

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// OpenPool connects to url as the server's pools do: with JIT compilation off.
//
// The app's queries are short reads and writes over small tables, but the planner's estimates for
// their correlated subqueries (and for row-level security) pass jit_above_cost, and Postgres then
// spends far longer compiling the query than running it: 0.8 s of a 0.83 s dependency scan that
// every workflow move ran (2026-12-01). Account pools copy the read-only pool's config
// (AccountRoles.Pool), so they run with it off too.
func OpenPool(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.RuntimeParams["jit"] = "off"
	return pgxpool.NewWithConfig(ctx, cfg)
}
