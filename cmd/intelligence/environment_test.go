package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// environment check reads a file offline and prints what a run would start with, or the line that
// is wrong; it needs no key, server or repository.
func TestEnvironmentCheck(t *testing.T) {
	t.Chdir(t.TempDir())
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := runEnvironment(args, &out, &errb)
		return code, out.String(), errb.String()
	}
	if code, _, errText := run("check"); code != 1 || !strings.Contains(errText, ".intelligence/environment.yaml") {
		t.Fatalf("no file: %d %q", code, errText)
	}
	if err := os.MkdirAll(".intelligence", 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	image := "docker.io/library/postgres@sha256:" + strings.Repeat("a", 64)
	write(filepath.Join(".intelligence", "environment.yaml"), "version: 1\nservices: [{name: postgres, image: "+image+"}]\nsecrets: [{name: maps-key, why: live maps}]\n")
	code, out, errText := run("check")
	if code != 0 || errText != "" {
		t.Fatalf("%d %q", code, errText)
	}
	for _, want := range []string{".intelligence/environment.yaml is valid", image, "Secrets it asks for (each reaches a run only once the owner registers and grants it", "maps-key: live maps"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	write("other.yaml", "version: 1\nservcies: []\n")
	if code, out, errText := run("check", "other.yaml"); code != 1 || out != "" || !strings.Contains(errText, `other.yaml: line 2: unknown key "servcies"`) {
		t.Fatalf("a bad file: %d %q %q", code, out, errText)
	}
	for _, args := range [][]string{nil, {"start"}, {"check", "a", "b"}, {"check", "--help"}} {
		if code, _, errText := run(args...); code != 2 || !strings.Contains(errText, "usage: intelligence environment check [file]") {
			t.Errorf("%v: %d %q", args, code, errText)
		}
	}
}
