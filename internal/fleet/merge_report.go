package fleet

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// mergeReport runs under the host row lock taken by record. Insert destinations
// before moving agents, then drop obsolete workspaces last so the cascading
// foreign key never deletes an agent that moved. Compare typed rows in Postgres
// so NULLs, timestamp precision and tag arrays have their stored meanings.
func mergeReport(ctx context.Context, tx pgx.Tx, host string, workspaces, agents pgtype.FlatArray[pgtype.CompositeFields], workspaceIDs []string) error {
	if err := loadReportTypes(ctx, tx.Conn()); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `MERGE INTO workspaces w USING unnest($1::workspaces[]) s
		ON w.host = s.host AND w.id = s.id
		WHEN MATCHED AND w IS DISTINCT FROM s THEN UPDATE SET
			listed = s.listed, name = s.name, kind = s.kind, status = s.status, directory = s.directory,
			project = s.project, branch = s.branch, dirty = s.dirty, additions = s.additions, deletions = s.deletions,
			created_at = s.created_at, activity_at = s.activity_at, last_user_message_at = s.last_user_message_at,
			project_root = s.project_root, tags = s.tags
		WHEN NOT MATCHED THEN INSERT VALUES (s.*)`, workspaces); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `MERGE INTO agents a USING unnest($1::agents[]) s
		ON a.host = s.host AND a.id = s.id
		WHEN MATCHED AND a IS DISTINCT FROM s THEN UPDATE SET
			workspace_id = s.workspace_id, parent_id = s.parent_id, title = s.title, provider = s.provider,
			model = s.model, thinking = s.thinking, status = s.status, cwd = s.cwd,
			requires_attention = s.requires_attention, attention_reason = s.attention_reason,
			created_at = s.created_at, updated_at = s.updated_at, last_user_message_at = s.last_user_message_at
		WHEN NOT MATCHED THEN INSERT VALUES (s.*)
		WHEN NOT MATCHED BY SOURCE AND a.host = $2 THEN DELETE`, agents, host); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM workspaces w WHERE host = $1
		AND NOT EXISTS (SELECT FROM unnest($2::text[]) AS keep(id) WHERE keep.id = w.id)`, host, workspaceIDs)
	return err
}

// pgx encodes composite fields by position. Check the layout once per connection
// before registering the binary array codecs, including on a rolling upgrade.
func loadReportTypes(ctx context.Context, conn *pgx.Conn) error {
	m := conn.TypeMap()
	for _, table := range []struct {
		name    string
		columns []string
	}{
		{"workspaces", []string{"host", "id", "listed", "name", "kind", "status", "directory", "project", "branch",
			"dirty", "additions", "deletions", "created_at", "activity_at", "last_user_message_at", "project_root", "tags"}},
		{"agents", []string{"host", "id", "workspace_id", "parent_id", "title", "provider", "model", "thinking",
			"status", "cwd", "requires_attention", "attention_reason", "created_at", "updated_at", "last_user_message_at"}},
	} {
		if _, ok := m.TypeForName(table.name + "[]"); ok {
			continue
		}
		row, err := conn.LoadType(ctx, table.name)
		if err != nil {
			return err
		}
		codec, ok := row.Codec.(*pgtype.CompositeCodec)
		if !ok || len(codec.Fields) != len(table.columns) {
			return fmt.Errorf("unexpected report row type for %s", table.name)
		}
		for i, field := range codec.Fields {
			if field.Name != table.columns[i] {
				return fmt.Errorf("expected %s.%s, found %s", table.name, table.columns[i], field.Name)
			}
		}
		m.RegisterType(row)
		array, err := conn.LoadType(ctx, table.name+"[]")
		if err != nil {
			return err
		}
		m.RegisterType(array)
	}
	return nil
}
