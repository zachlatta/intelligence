package web

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"
)

func TestWebGroupsPartitionTests(t *testing.T) {
	t.Parallel()
	names := []string{
		"TestA", "TestAA", "TestAGoal", "TestAg", "TestAn", "TestAz",
		"TestAPI", "TestBots", "TestC", "TestD", "TestE", "TestLive",
		"TestMigrate", "TestN", "TestO", "TestP", "TestQ", "TestR",
		"TestS", "TestT", "TestU", "TestV2", "TestWorkflow", "TestZ",
		"Test", "Test_X", "Test0", "ExampleHandler", "FuzzInput",
	}
	for _, count := range []int{2, 3, 4} {
		groups := webGroupsN(11, count)
		if len(groups) != count {
			t.Fatalf("webGroupsN(11, %d) returned %d groups", count, len(groups))
		}
		totalParallel := 0
		for _, g := range groups {
			if g.parallel < 1 {
				t.Fatalf("webGroupsN(11, %d) produced zero-parallel group: %+v", count, groups)
			}
			totalParallel += g.parallel
		}
		if totalParallel != 11 {
			t.Fatalf("webGroupsN(11, %d) parallel sum = %d, want 11: %+v", count, totalParallel, groups)
		}
		for _, name := range names {
			matches := 0
			for _, g := range groups {
				if regexp.MustCompile(g.run).MatchString(name) && (g.skip == "" || !regexp.MustCompile(g.skip).MatchString(name)) {
					matches++
				}
			}
			if matches != 1 {
				t.Errorf("count=%d: %s runs in %d groups", count, name, matches)
			}
		}
	}
	if !reflect.DeepEqual(webGroups(11), webGroupsN(11, 2)) {
		t.Fatalf("webGroups(11) != webGroupsN(11, 2)")
	}
}

func TestExtractTestLogFile(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		in        []string
		wantClean []string
		wantLog   string
	}{
		{
			name:      "absent",
			in:        []string{"-test.v=true", "-test.parallel=12"},
			wantClean: []string{"-test.v=true", "-test.parallel=12"},
			wantLog:   "",
		},
		{
			name:      "single dash equals",
			in:        []string{"-test.v=true", "-test.testlogfile=/tmp/a.log", "-test.parallel=12"},
			wantClean: []string{"-test.v=true", "-test.parallel=12"},
			wantLog:   "/tmp/a.log",
		},
		{
			name:      "single dash separate arg",
			in:        []string{"-test.testlogfile", "/tmp/b.log", "-test.timeout=10m"},
			wantClean: []string{"-test.timeout=10m"},
			wantLog:   "/tmp/b.log",
		},
		{
			name:      "double dash equals",
			in:        []string{"--test.testlogfile=/tmp/c.log", "-test.count=1"},
			wantClean: []string{"-test.count=1"},
			wantLog:   "/tmp/c.log",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotClean, gotLog := extractTestLogFile(tc.in)
			if gotLog != tc.wantLog {
				t.Errorf("logFile = %q, want %q", gotLog, tc.wantLog)
			}
			if !reflect.DeepEqual(gotClean, tc.wantClean) {
				t.Errorf("clean = %v, want %v", gotClean, tc.wantClean)
			}
		})
	}
}

func TestMergeTestLogFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	g0 := filepath.Join(dir, "group-0.txt")
	g1 := filepath.Join(dir, "group-1.txt")
	missing := filepath.Join(dir, "group-missing.txt")
	dst := filepath.Join(dir, "merged.txt")

	if err := os.WriteFile(g0, []byte("# test log\ngetenv FOO\nstat a.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(g1, []byte("# test log\ngetenv FOO\nopen b.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mergeTestLogFiles(dst, []string{g0, g1, missing}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	want := "# test log\ngetenv FOO\nstat a.txt\nopen b.txt\n"
	if string(got) != want {
		t.Fatalf("merged testlog =\n%q\nwant:\n%q", string(got), want)
	}
}
