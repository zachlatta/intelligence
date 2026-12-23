package bot

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestMergeFile(t *testing.T) {
	t.Parallel()
	const base = "a\nb\nc\nd\n"
	for _, c := range []struct {
		name, path               string
		base, saved, other, want string
		ok                       bool
	}{
		{"edits apart", "MEMORY.md", base, "A\nb\nc\nd\n", "a\nb\nc\nD\n", "A\nb\nc\nD\n", true},
		{"the same edit", "MEMORY.md", base, "a\nX\nc\nd\n", "a\nX\nc\nd\n", "a\nX\nc\nd\n", true},
		{"one side unchanged", "MEMORY.md", base, base, "z\n", "z\n", true},
		{"a delete and an edit apart", "MEMORY.md", base, "b\nc\nd\n", "a\nb\nc\nd\ne\n", "b\nc\nd\ne\n", true},
		{"both add at the end", "MEMORY.md", base, base + "one\n", base + "two\n", base + "one\ntwo\n", true},
		{"both add without a last newline", "MEMORY.md", "a", "a\none", "a\ntwo", "", false},
		{"both add, the saved one without a last newline", "MEMORY.md", "- a\n", "- a\n- one", "- a\n- two\n", "- a\n- one\n- two\n", true},
		{"both add, the other without a last newline", "MEMORY.md", "- a\n", "- a\n- one\n", "- a\n- two", "- a\n- one\n- two", true},
		{"both add, neither with a last newline", "MEMORY.md", "- a\n", "- a\n- one", "- a\n- two", "- a\n- one\n- two", true},
		{"one adds what the other did and more", "MEMORY.md", "- a\n", "- a\n- one", "- a\n- one\n- two\n", "- a\n- one\n- two\n", true},
		{"one line two ways", "MEMORY.md", base, "a\nX\nc\nd\n", "a\nY\nc\nd\n", "", false},
		{"new in both", "pages/p.md", "", "one page\n", "another\n", "", false},
		{"a daily note new in both", "memory/2026-12-21.md", "", "- one\n", "- two\n", "- one\n- two\n", true},
		{"a daily note's line two ways", "memory/2026-12-21.md", "- a\n", "- b\n", "- c\n", "- b\n- c\n", true},
		{"a daily note without last newlines", "memory/2026-12-21.md", "- a", "- a\n- b", "- a\n- c", "- a\n- b\n- c\n", true},
		{"not a daily note", "memory/people.md", "- a\n", "- b\n", "- c\n", "", false},
		{"JSON arrays", "state/s.json", `{"l":[1]}`, `{"l":[1,2]}`, `{"l":[1,3]}`, "", false},
		{"JSON key removed and changed", "state/s.json", `{"a":1,"b":1}`, `{"b":1}`, `{"a":2,"b":1}`, "", false},
		{"JSON the other side broke", "state/s.json", `{"a":1}`, `{"a":2}`, `{"a":1,`, "", false},
	} {
		got, ok := mergeFile(c.path, c.base, c.saved, c.other)
		if ok != c.ok || ok && got != c.want {
			t.Errorf("%s: %q %v, want %q %v", c.name, got, ok, c.want, c.ok)
		}
	}
	got, ok := mergeFile("state/s.json", `{"a":1,"n":{"x":1},"big":12345678901234567890}`, `{"a":2,"n":{"x":1,"y":2},"big":12345678901234567890}`,
		`{"a":1,"n":{"x":1,"z":3},"big":12345678901234567890,"new":[true]}`)
	var v map[string]json.RawMessage
	if !ok || json.Unmarshal([]byte(got), &v) != nil || string(v["a"]) != "2" || string(v["big"]) != "12345678901234567890" ||
		!strings.Contains(string(v["n"]), "y") || !strings.Contains(string(v["n"]), "z") || v["new"] == nil {
		t.Errorf("JSON merge = %q %v", got, ok)
	}
}

// A file rewritten whole costs the merge bounded time and memory, and is a conflict, not a hang.
func TestMergeFileBoundsItsWork(t *testing.T) {
	t.Parallel()
	lines := func(tag string) string {
		var b strings.Builder
		for i := range 30000 {
			fmt.Fprintf(&b, "%s%d\n", tag, i)
		}
		return b.String()
	}
	if _, ok := mergeFile("MEMORY.md", lines("a"), lines("b"), lines("c")); ok {
		t.Fatal("three different files merged")
	}
}

// Whatever a turn saves and whatever its folder's copy, made without the save, changes on other
// lines: every line of both edits is in the outcome once, in order, and none they changed is.
func TestOwnEditLosesNoLine(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a test's fixed sequence
	for range 5000 {
		var start, wrote, folder, want strings.Builder
		n := 1 + r.IntN(6)
		for i := range n {
			line := fmt.Sprintf("- line%d\n", i)
			start.WriteString(line)
			w, f, both := line, line, line
			switch r.IntN(5) { // who changes the line
			case 0:
				w = fmt.Sprintf("- saved%d\n", i)
				both = w
			case 1:
				f = fmt.Sprintf("- folder%d\n", i)
				both = f
			case 2:
				w, both = "", ""
			case 3:
				f, both = "", ""
			}
			wrote.WriteString(w)
			folder.WriteString(f)
			want.WriteString(both)
		}
		if r.IntN(2) == 0 {
			wrote.WriteString("- addition1\n")
			want.WriteString("- addition1\n")
		}
		if r.IntN(2) == 0 {
			folder.WriteString("- addition2\n")
			want.WriteString("- addition2\n")
		}
		for _, p := range []string{"MEMORY.md", "memory/2026-12-21.md"} {
			cut := func(b *strings.Builder) string { // any of them may lack its last newline
				if r.IntN(2) == 0 {
					return strings.TrimSuffix(b.String(), "\n")
				}
				return b.String()
			}
			start, wrote, folder := cut(&start), cut(&wrote), cut(&folder)
			got, ok := ownEdit(p, start, wrote, folder)
			got = endLine(got)
			// which of the two additions is first is not told
			got = strings.Replace(got, "- addition2\n- addition1\n", "- addition1\n- addition2\n", 1)
			if !ok || got != want.String() {
				t.Fatalf("%s: start %q, saved %q, folder %q: %q %v, want %q", p, start, wrote, folder, got, ok, want.String())
			}
		}
	}
}

func TestMergeCompanionSkillFiles(t *testing.T) {
	t.Parallel()
	helperPath := hostclient.BotSkillsDir + "/triage/scripts/helper.sh"
	cfgPath := hostclient.BotSkillsDir + "/triage/config.json"
	merged, ok := mergeFile(helperPath, "line1\nline2\nline3\n", "line1-a\nline2\nline3\n", "line1\nline2\nline3-b\n")
	if !ok || merged != "line1-a\nline2\nline3-b\n" {
		t.Fatalf("merge companion script = (%q, %v), want merged lines", merged, ok)
	}
	mergedJSON, ok := mergeFile(cfgPath, `{"a":1,"b":2}`, `{"a":10,"b":2}`, `{"a":1,"b":20}`)
	if !ok || !strings.Contains(mergedJSON, `"a": 10`) || !strings.Contains(mergedJSON, `"b": 20`) {
		t.Fatalf("merge companion json = (%q, %v)", mergedJSON, ok)
	}
	cp := conflictPath("11111111-2222-3333-4444-555555555555", helperPath)
	if _, err := CleanPath(cp); err != nil {
		t.Fatalf("conflictPath %q invalid: %v", cp, err)
	}
}
