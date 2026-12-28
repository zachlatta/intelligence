package fleet

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/jackc/pgx/v5"
)

// mergeRows inserts the rows table lacks and updates those that differ, matched on host and id,
// the first two columns. Postgres reads the values as the table's own types, so NULLs, times and
// tags compare as stored. It names every column, so one that a later migration adds is left alone:
// the server before a deploy, or after a rollback, still takes reports.
func mergeRows(ctx context.Context, tx pgx.Tx, table string, columns []string, rows [][]any) error {
	objects := make([]map[string]any, len(rows))
	for i, row := range rows {
		objects[i] = make(map[string]any, len(columns))
		for j, column := range columns {
			objects[i][column] = row[j]
		}
	}
	data, err := json.Marshal(objects)
	if err != nil {
		return err
	}
	of := func(alias string, columns []string) string { return alias + strings.Join(columns, ", "+alias) }
	values := columns[2:]
	_, err = tx.Exec(ctx, `MERGE INTO `+table+` t USING jsonb_populate_recordset(NULL::`+table+`, $1) s
		ON t.host = s.host AND t.id = s.id
		WHEN MATCHED AND (`+of("t.", values)+`) IS DISTINCT FROM (`+of("s.", values)+`)
			THEN UPDATE SET (`+of("", values)+`) = ROW (`+of("s.", values)+`)
		WHEN NOT MATCHED THEN INSERT (`+of("", columns)+`) VALUES (`+of("s.", columns)+`)`, data)
	return err
}

// removeMissing deletes host's rows of table whose ids are not in keep.
func removeMissing(ctx context.Context, tx pgx.Tx, table, host string, keep []string) error {
	_, err := tx.Exec(ctx, `DELETE FROM `+table+` t WHERE t.host = $1
		AND NOT EXISTS (SELECT FROM unnest($2::text[]) AS keep(id) WHERE keep.id = t.id)`, host, keep)
	return err
}
