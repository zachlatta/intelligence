package db_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// planText is query's plan for reader, with a scan of a whole table only where nothing else can answer.
func planText(t *testing.T, reader *pgxpool.Pool, query string) string {
	t.Helper()
	tx, err := reader.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN (VERBOSE, COSTS OFF) "+query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan.String()
}

// Each token's use comes from its own requests, by an index, never from a scan of them all.
func TestGatewayTokenBudgetsReadOnlyTheirOwnRequests(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	plan := planText(t, ann, "SELECT * FROM gateway_token_budgets")
	if !strings.Contains(plan, "Index Cond: (g.run_id = rc.run_id)") || !strings.Contains(plan, "Index Cond: (g_1.credential_id = d.id)") {
		t.Errorf("gateway_token_budgets reads every gateway request:\n%s", plan)
	}
}
