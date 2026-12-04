package grimm

import (
	"encoding/json"
	"strings"
	"testing"
)

// `intelligence grimm sql|schema|describe` are the read-only SQL surface: the query (or table) is
// the rest of the line, stdin with -, or --file; --limit bounds the rows and --json prints the
// raw result. The ctl spellings are aliases, so an agent that reaches for `ctl sql` still lands.
func TestCLIParsesTheReadOnlySQLCommands(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args  []string
		stdin string
		want  Call
	}{
		{[]string{"sql", "SELECT", "name", "FROM", "grimm_workers"}, "", Call{Verb: "sql", Text: "SELECT name FROM grimm_workers"}},
		{[]string{"sql", "SELECT 1"}, "", Call{Verb: "sql", Text: "SELECT 1"}},
		{[]string{"sql", "--limit", "5", "--json", "SELECT 1"}, "", Call{Verb: "sql", Text: "SELECT 1", Lines: 5, Format: "json"}},
		{[]string{"sql", "-"}, "SELECT *\nFROM workflow_runs\n", Call{Verb: "sql", Text: "SELECT *\nFROM workflow_runs"}},
		{[]string{"ctl", "sql", "SELECT 2"}, "", Call{Verb: "sql", Text: "SELECT 2"}},
		{[]string{"schema"}, "", Call{Verb: "schema"}},
		{[]string{"schema", "--json"}, "", Call{Verb: "schema", Format: "json"}},
		{[]string{"ctl", "schema"}, "", Call{Verb: "schema"}},
		{[]string{"describe", "grimm_workers"}, "", Call{Verb: "describe", Args: []string{"grimm_workers"}}},
		{[]string{"ctl", "describe", "workflow_runs", "--json"}, "", Call{Verb: "describe", Args: []string{"workflow_runs"}, Format: "json"}},
	}
	for _, tc := range cases {
		got, err := ParseCLI(tc.args, strings.NewReader(tc.stdin))
		if err != nil {
			t.Errorf("ParseCLI(%q) = %v", tc.args, err)
			continue
		}
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(tc.want)
		if string(g) != string(w) {
			t.Errorf("ParseCLI(%q) = %s, want %s", tc.args, g, w)
		}
	}
	for _, bad := range [][]string{
		{"sql"},
		{"sql", "   "},
		{"describe"},
		{"describe", "a", "b"},
		{"schema", "extra"},
		{"sql", "--json=yes", "SELECT 1"},
	} {
		if _, err := ParseCLI(bad, strings.NewReader("")); err == nil {
			t.Errorf("ParseCLI(%q) = nil error, want a usage error", bad)
		}
	}
	if _, err := ParseCLI([]string{"sql", "--json", "SELECT 1"}, strings.NewReader("")); err != nil {
		t.Errorf("--json is a switch: %v", err)
	}
	if _, err := ParseCLI([]string{"ctl", "roster", "--json"}, strings.NewReader("")); err == nil {
		t.Error("--json is only for sql, schema and describe")
	}
}

// Help (and the prompt) present SQL as the default for ad-hoc reads, with the scope it has.
func TestCLIHelpDocumentsTheSQLSurface(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"intelligence grimm sql|schema|describe|ctl|bus", "sql <query>|-", "schema", "describe <table>", "read-only", "--json"} {
		if !strings.Contains(CLIUsage, want) {
			t.Errorf("CLIUsage is missing %q", want)
		}
	}
	for _, args := range [][]string{{"sql", "--help"}, {"schema", "-h"}, {"describe", "--help"}} {
		if _, err := ParseCLI(args, strings.NewReader("")); err == nil || !strings.Contains(err.Error(), "help") {
			t.Errorf("ParseCLI(%q) = %v, want flag.ErrHelp", args, err)
		}
	}
}

func TestPromptsMakeSQLTheDefaultForAdHocReads(t *testing.T) {
	t.Parallel()
	s := Session{Repo: "/w/app", Branch: "grimm/x", Host: "host-1", MaxWorkers: DefaultMaxWorkers}
	mgr := managerPrompt(s, nil, nil)
	for _, want := range []string{"intelligence grimm sql", "intelligence grimm schema", "intelligence grimm describe", "read-only", "grimm_workers", "workflow_runs", "workflow_run_events", "workflow_proposals", "workflow_run_queue", "host_repositories", "grimm_messages", "grimm_quota"} {
		if !strings.Contains(mgr, want) {
			t.Errorf("manager prompt is missing %q", want)
		}
	}
	wk := workerPrompt(s, "athena", "researcher", "look", nil, nil)
	for _, want := range []string{"intelligence grimm sql", "intelligence grimm describe"} {
		if !strings.Contains(wk, want) {
			t.Errorf("worker prompt is missing %q", want)
		}
	}
	// The SQL section follows Scope & Workspace's bullet list rather than splitting it.
	if !strings.Contains(wk, "guide workflows.\n- Peer workers on this task: (none yet)\n\nReading Intelligence state") {
		t.Errorf("worker prompt splits Scope & Workspace with the SQL section:\n%s", wk)
	}
	if v := CurrentPromptVersion(); v < 12 {
		t.Errorf("CurrentPromptVersion() = %d, want >= 12 for the SQL surface (11 is nudges)", v)
	}
	if !strings.Contains(PromptUpdateSummary(11), "intelligence grimm sql") {
		t.Errorf("the version 12 note does not mention the SQL surface: %q", PromptUpdateSummary(11))
	}
}

// SQLText renders a result as tab-separated rows an agent can read at a glance.
func TestSQLTextRendersRowsAndSaysWhenItTruncated(t *testing.T) {
	t.Parallel()
	got := SQLText([]string{"name", "n", "meta", "note"}, [][]any{
		{"athena", float64(2), map[string]any{"a": 1}, nil},
		{"line\nbreak\ttab", true, []any{"x"}, "ok"},
	}, false, 100)
	want := "name\tn\tmeta\tnote\n" +
		"athena\t2\t{\"a\":1}\tNULL\n" +
		"line\\nbreak\\ttab\ttrue\t[\"x\"]\tok\n" +
		"(2 rows)"
	if got != want {
		t.Errorf("SQLText =\n%s\nwant\n%s", got, want)
	}
	if got := SQLText([]string{"x"}, [][]any{{"1"}}, false, 100); !strings.HasSuffix(got, "(1 row)") {
		t.Errorf("one row: %q", got)
	}
	if got := SQLText([]string{"x"}, nil, false, 100); got != "x\n(0 rows)" {
		t.Errorf("no rows: %q", got)
	}
	if got := SQLText([]string{"x"}, [][]any{{"1"}, {"2"}}, true, 2); !strings.Contains(got, "(2 rows; truncated at --limit 2") {
		t.Errorf("truncated: %q", got)
	}
}
