package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// description is what `intelligence schema` (a relation) or `intelligence describe` (its column)
// says of relation: its comment, "" for none.
func description(t *testing.T, d dbtest.DB, relation, column string) (text string) {
	t.Helper()
	sql, args := `SELECT coalesce(obj_description($1::regclass, 'pg_class'), '')`, []any{relation}
	if column != "" {
		sql, args = `SELECT coalesce(col_description(attrelid, attnum), '') FROM pg_attribute WHERE attrelid = $1::regclass AND attname = $2`, []any{relation, column}
	}
	if err := d.Readonly.QueryRow(ctx, sql, args...).Scan(&text); err != nil {
		t.Fatalf("description of %s %s: %v", relation, column, err)
	}
	return text
}

// An agent that looks for a command it ran finds, in the schema itself, that text is empty for a
// tool call and which part of item holds the command and its output; and that is where they are.
func TestTheSchemaSaysWhereATranscriptsCommandsAre(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	for _, tc := range []struct {
		relation, column string
		want             []string
	}{
		{"transcripts", "", []string{"transcript_entries", "host", "agent_id", "synced"}},
		{"transcripts", "agent_id", []string{"agents.id", "orchestrator_id"}},
		{"transcripts", "epoch", []string{"replace"}},
		{"transcripts", "synced_at", []string{"last"}},
		{"transcripts", "whole_at", []string{"agents.updated_at", "NULL"}},
		{"transcript_entries", "", []string{"item->'detail'->>'command'", "item->'detail'->>'output'", "text", "tool_call", "host", "agent_id", "seq_start"}},
		{"transcript_entries", "item", []string{"item->'detail'->>'command'", "item->'detail'->>'output'", "exitCode", "filePath", "item->'error'"}},
		{"transcript_entries", "text", []string{"empty for a tool call", "item"}},
		{"transcript_entries", "kind", []string{"user_message", "assistant_message", "reasoning", "tool_call"}},
		{"transcript_entries", "tool", []string{"provider"}},
		{"transcript_entries", "status", []string{"failed"}},
		{"transcript_entries", "seq_start", []string{"order"}},
		{"transcript_entries", "at", []string{"received_at"}},
	} {
		got := description(t, d, tc.relation, tc.column)
		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s %s: %q does not say %q", tc.relation, tc.column, got, want)
			}
		}
	}

	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen) VALUES ('host-1', now());
		INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'agent-1', 'e', now());
		INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, at, item) VALUES
			('host-1', 'agent-1', 0, 0, now(), '{"type": "assistant_message", "text": "Now the tests."}'),
			('host-1', 'agent-1', 1, 1, now(), '{"type": "tool_call", "name": "Bash", "status": "completed", "error": null,
				"detail": {"type": "shell", "command": "make test", "output": "ok", "exitCode": 0}}')`); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(concat_ws('|', kind, tool, status, text, item->'detail'->>'command', item->'detail'->>'output'), E'\n' ORDER BY seq_start)
		FROM transcript_entries WHERE host = 'host-1' AND agent_id = 'agent-1'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "assistant_message|||Now the tests.\ntool_call|Bash|completed||make test|ok"; got != want {
		t.Errorf("entries read\n%s\nwant\n%s", got, want)
	}
}
