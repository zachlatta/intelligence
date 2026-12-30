package notes

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// note is one valid release note's JSON.
func note(id, released string) string {
	return `{"id":"` + id + `","released":"` + released + `","title":"Title","summary":"Summary.","media":"` + id + `.png","mediaAlt":"Alt"}`
}

// bare is one without a typed day, the form for a new one.
func bare(id string) string { return strings.Replace(note(id, ""), `"released":"",`, "", 1) }

func legacy(notes ...string) string { return "[\n" + strings.Join(notes, ",\n") + "\n]\n" }

// folder is a file system with legacy as entries.json and files in entries/, beside its README.
func folder(legacy string, files map[string]string) fstest.MapFS {
	m := fstest.MapFS{
		"entries.json":      {Data: []byte(legacy)},
		"entries/README.md": {Data: []byte("# Notes\n")},
	}
	for name, body := range files {
		m["entries/"+name] = &fstest.MapFile{Data: []byte(body)}
	}
	return m
}

func ids(es []Entry) string {
	var s []string
	for _, e := range es {
		s = append(s, e.ID)
	}
	return strings.Join(s, " ")
}

func TestLoadOrder(t *testing.T) {
	t.Parallel()
	// legacy's equal dates are in no order an id or a title sort would give
	old := legacy(note("m-old", "2026-01-05"), note("z-old", "2026-01-03"), note("a-old", "2026-01-03"), note("k-old", "2026-01-03"), note("b-old", "2026-01-01"))
	for _, tc := range []struct {
		name, want string
		files      map[string]string
	}{
		{"no new notes", "m-old z-old a-old k-old b-old", nil},
		{"newest first across both, then new files by id, then entries.json in its own order",
			"newest m-old b-new c-new z-old a-old k-old between b-old oldest",
			map[string]string{
				"c-new.json":   note("c-new", "2026-01-03"),
				"b-new.json":   note("b-new", "2026-01-03"),
				"newest.json":  note("newest", "2026-01-06"),
				"between.json": note("between", "2026-01-02"),
				"oldest.json":  note("oldest", "2025-12-31"),
			}},
		{"notes without a day come before the dated ones, by id", "a-bare b-bare newest m-old z-old a-old k-old b-old",
			map[string]string{
				"b-bare.json": bare("b-bare"),
				"newest.json": note("newest", "2026-01-06"),
				"a-bare.json": bare("a-bare"),
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			es, err := Load(folder(old, tc.files))
			if err != nil {
				t.Fatal(err)
			}
			if got := ids(es); got != tc.want {
				t.Errorf("order:\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestLoadReadsEveryField(t *testing.T) {
	t.Parallel()
	es, err := Load(folder("[]", map[string]string{"one.json": note("one", "2026-01-02") + "\n"}))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{{ID: "one", Released: "2026-01-02", Title: "Title", Summary: "Summary.", Media: "one.png", MediaAlt: "Alt"}}
	if !slices.Equal(es, want) {
		t.Errorf("got %+v, want %+v", es, want)
	}
}

// Every refusal names the file to fix.
func TestLoadRefuses(t *testing.T) {
	t.Parallel()
	const day = "2026-01-02"
	one := func(name, body string) map[string]string { return map[string]string{name: body} }
	edit := func(old, repl string) string { return strings.Replace(note("one", day), old, repl, 1) }
	type refusal struct {
		name   string
		legacy string
		files  map[string]string
		want   []string // each is in the error
	}
	cases := []refusal{
		{"duplicate id in two files", "[]", map[string]string{"one.json": note("one", day), "two.json": note("one", day)},
			[]string{"entries/two.json: ", `"one"`, "entries/one.json"}},
		{"duplicate id in a file and entries.json", legacy(note("one", day)), one("one.json", note("one", day)),
			[]string{"entries/one.json: ", `"one"`, "also in entries.json"}},
		{"duplicate id in entries.json", legacy(note("one", day), note("one", day)), nil,
			[]string{"entries.json: ", `"one"`, "repeats"}},
		{"file not named after its id", "[]", one("other.json", note("one", day)), []string{"entries/other.json: ", `"one"`, "one.json"}},
		{"upper case file name", "[]", one("One.json", note("one", day)), []string{"entries/One.json: ", "one.json"}},
		{"unknown field", "[]", one("one.json", edit(`"title"`, `"extra":1,"title"`)), []string{"entries/one.json: ", `"extra"`}},
		{"unknown field in entries.json", legacy(edit(`"title"`, `"extra":1,"title"`)), nil, []string{"entries.json: ", `"extra"`}},
		{"text after the note", "[]", one("one.json", note("one", day)+"\n{}"), []string{"entries/one.json: ", "after"}},
		{"text after entries.json's list", legacy(note("one", day)) + "]", nil, []string{"entries.json: ", "after"}},
		{"a list in a note's file", "[]", one("one.json", "["+note("one", day)+"]"), []string{"entries/one.json: "}},
		{"broken JSON", "[]", one("one.json", `{"id":`), []string{"entries/one.json: "}},
		{"empty file", "[]", one("one.json", ""), []string{"entries/one.json: "}},
		{"null", "[]", one("one.json", "null"), []string{"entries/one.json: "}},
		{"id that is no slug", "[]", one("One_1.json", note("One_1", day)), []string{"entries/One_1.json: ", "slug"}},
		{"no title", "[]", one("one.json", edit(`"Title"`, `" "`)), []string{"entries/one.json: ", "title"}},
		{"no summary", "[]", one("one.json", edit(`"Summary."`, `""`)), []string{"entries/one.json: ", "summary"}},
		{"long summary", "[]", one("one.json", edit(`"Summary."`, `"`+strings.Repeat("x", 601)+`"`)), []string{"entries/one.json: ", "601 bytes"}},
		{"no alt text", "[]", one("one.json", edit(`"Alt"`, `""`)), []string{"entries/one.json: ", "alt text"}},
		{"stray file", "[]", one("notes.txt", "x"), []string{"entries/notes.txt: "}},
		{"note with another extension", "[]", one("one.JSON", note("one", day)), []string{"entries/one.JSON: "}},
		{"note in a subfolder", "[]", one("more/one.json", note("one", day)), []string{"entries/more: "}},
		{"hidden note", "[]", one(".one.json", note("one", day)), []string{"entries/.one.json: "}},
		{"entries.json not newest first", legacy(note("one", day), note("two", "2026-01-03")), nil, []string{"entries.json: ", "two", "newest first"}},
	}
	for _, bad := range []string{"2026-02-30", "2026/01/01", "not-a-date", "", "2026-1-2", "2026-01-02T00:00:00Z"} {
		cases = append(cases, refusal{"entries.json date " + bad, legacy(note("one", bad)), nil, []string{"entries.json: ", "one", "YYYY-MM-DD"}})
		if bad != "" { // a note with a file of its own needs no day, but one it gives is a day
			cases = append(cases, refusal{"date " + bad, "[]", one("one.json", note("one", bad)), []string{"entries/one.json: ", "YYYY-MM-DD"}})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			es, err := Load(folder(tc.legacy, tc.files))
			if err == nil {
				t.Fatalf("loaded %s", ids(es))
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not say %q", err, w)
				}
			}
		})
	}
}

// One load reports every bad file, so they are fixed in one go.
func TestLoadReportsEveryBadFile(t *testing.T) {
	t.Parallel()
	_, err := Load(folder(legacy(note("old", "bad")), map[string]string{"a.json": "{", "b.json": note("c", "2026-01-02")}))
	if err == nil {
		t.Fatal("loaded")
	}
	for _, f := range []string{"entries.json: ", "entries/a.json: ", "entries/b.json: "} {
		if !strings.Contains(err.Error(), f) {
			t.Errorf("error %q does not name %s", err, f)
		}
	}
}

func TestLoadNeedsEntriesJSON(t *testing.T) {
	t.Parallel()
	if _, err := Load(fstest.MapFS{}); err == nil || !strings.Contains(err.Error(), "entries.json") {
		t.Errorf("without entries.json: %v", err)
	}
}

// An editor's or the system's hidden files are no notes, and do not stop a local build.
func TestLoadIgnoresHiddenFiles(t *testing.T) {
	t.Parallel()
	es, err := Load(folder("[]", map[string]string{".DS_Store": "x", ".one.json.swp": "x", "one.json": note("one", "2026-01-02")}))
	if err != nil || ids(es) != "one" {
		t.Errorf("got %q, %v", ids(es), err)
	}
}

// Two branches that each add a release note merge in either order without a conflict: both in files
// of their own, or one still in entries.json.
func TestBranchesThatAddNotesMerge(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	first := note("first", "2026-01-01")
	newForm := func(id string) [2]string { return [2]string{"entries/" + id + ".json", note(id, "2026-01-02") + "\n"} }
	oldForm := func(id string) [2]string {
		return [2]string{"entries.json", legacy(note(id, "2026-01-02"), first)}
	}
	for _, tc := range []struct {
		name     string
		a, b     [2]string // the file each branch writes, and what
		want     string
		conflict bool
	}{
		{"both in files of their own", newForm("branch-a"), newForm("branch-b"), "branch-a branch-b first", false},
		{"one in entries.json", oldForm("branch-a"), newForm("branch-b"), "branch-b branch-a first", false},
		// what a file each avoids; it also shows this test can see a conflict
		{"both in entries.json", oldForm("branch-a"), oldForm("branch-b"), "", true},
	} {
		for _, order := range [][2]string{{"a", "b"}, {"b", "a"}} {
			t.Run(tc.name+", "+order[1]+" into "+order[0], func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				git := func(args ...string) (string, error) {
					cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=someone",
						"-c", "user.email=someone@example.com", "-c", "commit.gpgsign=false"}, args...)...)
					cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
					out, err := cmd.CombinedOutput()
					return string(out), err
				}
				must := func(args ...string) {
					t.Helper()
					if out, err := git(args...); err != nil {
						t.Fatalf("git %v: %v\n%s", args, err, out)
					}
				}
				commit := func(file, content string) {
					t.Helper()
					p := filepath.Join(root, filepath.FromSlash(file))
					if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
					must("add", "-A")
					must("commit", "-q", "-m", "add "+file)
				}
				must("init", "-q", "-b", "main")
				commit("entries/README.md", "# Notes\n")
				commit("entries.json", legacy(first))
				for name, change := range map[string][2]string{"a": tc.a, "b": tc.b} {
					must("checkout", "-q", "-b", name, "main")
					commit(change[0], change[1])
				}
				must("checkout", "-q", order[0])
				out, err := git("merge", "-q", "--no-edit", order[1])
				if tc.conflict {
					if err == nil || !strings.Contains(out, "CONFLICT") {
						t.Fatalf("merged without a conflict: %v\n%s", err, out)
					}
					return
				}
				if err != nil {
					t.Fatalf("merge: %v\n%s", err, out)
				}
				es, err := Load(os.DirFS(root))
				if err != nil {
					t.Fatal(err)
				}
				if got := ids(es); got != tc.want {
					t.Errorf("merged notes %q, want %q", got, tc.want)
				}
			})
		}
	}
}
