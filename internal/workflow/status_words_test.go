package workflow

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestAStatusLineWithACodeIsRefused(t *testing.T) {
	t.Parallel()
	for _, line := range []string{
		"Testing a1b2c3d",
		"Rebasing onto origin/main (0a1b2c3d), then the checks.",
		"Fixed the two findings on 0a1b2c3d/4e5f6a7b",
		"Landing 0123456789abcdef0123456789abcdef01234567",
		"Checking commit 12345678.",
		"Reading https://example.com/app/commit/0a1b2c3d",
		"Checking branch fix-0a1b2c3d",
		"Reviewing 0a1b2c3d..b4c5d6e7",
		"Reviewing b4c5d6e7..0a1b2c3d",
		"Reviewing 0a1b2c3d...b4c5d6e7.",
		"Diff origin/main..b4c5d6e7",
		"Diff origin/main...b4c5d6e7",
		"Waiting for run 0a1b2c3d to land",
		"Waiting for 00000000-0000-4000-8000-000000000001 to end",
		"Waiting for 0000000A-0000-4000-8000-00000000000B to end",
		// a run's first digits, when they are all digits
		"Waiting for the fix in run 12345678",
		"Waiting for run 12345678 to land.",
		"Waiting for run #12345678, then landing",
		"Waiting for run id 12345678",
		"Waiting for (Run: 12345678)",
		"Waiting for runs 12345678 and 23456789",
		"Waiting for run 12345678-1234",
	} {
		_, _, err := activityValues(Move{Now: line})
		if err == nil {
			t.Errorf("%q is taken", line)
			continue
		}
		// one answer for both: which of the two a short code is, the line does not always say
		for _, want := range []string{"commit code", "run id", "has not read the plan", "changes for people", "--waiting-on"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q: %v lacks %q", line, err, want)
			}
		}
	}
}

func TestAnOrdinaryStatusLineIsNotRefused(t *testing.T) {
	t.Parallel()
	for _, line := range []string{
		"Testing the login fix", "Defaced facades of the decade", "Deadbeef and coffee", "Face2face about feed2024",
		"Due 2026-12-25", "Due 25dec2026", "Due 20261225", "On commit 20261225 of the calendar",
		"Fixing issue #1234567 and 7654321", "Watching test run 12345678901", "Reading a1b2c3d4.json and notes/report-0a1b2c3d.md",
		"Step 2 of 7, pass 3: 1080p on amd64 and arm64", "Testing version 1.2.3", "Checking changes since v1.2.3",
		"Rotating the ed25519 host key", "Reading ../a1b2c3d4.json", "Diff origin/main..HEAD", "Diff v1.2.3...v1.2.4",
		// numbers beside the word run that are no run's first digits
		"In run 3 of 12", "Test run 1234567 passed", "Backfill run 20261225", "The run read 12345678 rows", "The run moved 12,345,678 rows",
		"Paid the run 12345678.50 in all", "Reading run 12345678.json", "Run 12345678-1234567890123 is no id", "Pruned 12345678 rows",
	} {
		if _, _, err := activityValues(Move{Now: line}); err != nil {
			t.Errorf("%q refused: %v", line, err)
		}
	}
	// what it waits on may be a run's id: the server follows it
	if _, _, err := activityValues(Move{Now: "Waiting for the login fix", WaitingOn: "00000000-0000-4000-8000-000000000001"}); err != nil {
		t.Error(err)
	}
}

// Every status line that Intelligence itself suggests is one that it takes: in what its commands and
// refusals say, with an id put in wherever a value goes, and in its refusal of a line with a code.
func TestEveryStatusLineWeSuggestIsTaken(t *testing.T) {
	t.Parallel()
	nowFlag := regexp.MustCompile(`--now ['"]([^'"\n]*)['"]`)
	verb := regexp.MustCompile(`%(?:\[\d+\])?[sqvd]|\{\{\w+\}\}|\$\{[^}]*\}`)
	seen := map[string]string{}
	for _, root := range []string{"../../internal", "../../cmd", "../../scripts"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "node_modules" || d.Name() == "dist" || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if ext := filepath.Ext(path); ext != "" && ext != ".go" && ext != ".ts" && ext != ".tsx" && ext != ".sh" && ext != ".md" && ext != ".html" || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, m := range nowFlag.FindAllStringSubmatch(string(src), -1) {
				seen[verb.ReplaceAllString(m[1], "00000000-0000-4000-8000-000000000001")] = path
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) < 4 {
		t.Errorf("only %d suggested lines found: %v", len(seen), seen)
	}
	_, _, refusal := activityValues(Move{Now: "Testing a1b2c3d"})
	if refusal == nil {
		t.Fatal("a code is taken")
	}
	// The refusal and the instructions of every run say the same rule, with a line not to write and the
	// one to write instead.
	prompt := mustOrchestratorPrompt(t, "Saved workflow", Starting, Vars{Run: "run-1"})
	for where, text := range map[string]string{"the refusal": refusal.Error(), "the instructions": prompt} {
		if !strings.Contains(text, plainStatusRule) {
			t.Errorf("%s lacks the rule for a status line", where)
		}
	}
	examples := regexp.MustCompile(`"([^"]+)" becomes "([^"]+)"`).FindStringSubmatch(plainStatusRule)
	if examples == nil {
		t.Fatal("the rule has no example")
	}
	seen[examples[2]] = "the rule"
	for line, where := range seen {
		if _, _, err := activityValues(Move{Now: line}); err != nil {
			t.Errorf("%s suggests %q, which is refused: %v", where, line, err)
		}
	}
}
