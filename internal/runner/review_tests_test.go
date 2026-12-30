package runner

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReviewGoQuiet(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	var s goEvidence
	renderGo(strings.NewReader(`{"Action":"start","Package":"sample"}
{"Action":"output","Package":"sample","Output":"private-value\n"}
{"Action":"output","Package":"sample","Output":"ok  \tsample\t0.1s\n"}
{"Action":"pass","Package":"sample"}
`), &out, &s, false)
	if out.String() != "ok  \tsample\t0.1s\n" {
		t.Fatal(out.String())
	}
}

func TestReviewTestEvidence(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.org/demo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "read_test.go"), []byte(`package demo
 import "testing"
 func TestRead(t *testing.T){ t.Log("private-value"); t.Run("dynamic-data",func(t *testing.T){}) }
 func TestBad(t *testing.T){t.Error("check failed")}
 `), 0600); err != nil {
		t.Fatal(err)
	}
	// Use the shared Go cache here. A new checkout's private HOME in
	// the end-to-end land test would rebuild the standard library.
	check := runCheck(t.Context(), os.Environ(), dir, GateCheck{Name: "suite", Run: "go test -json -count=1 -p=1 .", Timeout: time.Minute})
	evidence := check.Evidence(1)
	if check.Result != GateFail || len(evidence.Tests) != 2 || evidence.Tests[1].Result != "fail" {
		t.Fatal(evidence)
	}
	observations := make(chan TestObservation, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in TestObservation
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			t.Error("bad report")
		}
		observations <- in
	}))
	defer server.Close()
	for _, name := range []string{"TestRead", "TestBad"} {
		var buf, stderr bytes.Buffer
		code := reviewTests(t.Context(), dir, []string{"test", "-p", "1", "-run", name, "-count=1", "."}, os.Environ(), server.Client(), server.URL, &buf, &stderr)
		if len(observations) != 2 {
			t.Fatal("missing start or finish", buf.String())
		}
		start, end := <-observations, <-observations
		if start.Report != nil || start.Attempt != end.Attempt || end.Report == nil || len(end.Report.Tests) != 1 || end.Report.Tests[0].Key != testKey("example.org/demo/"+name) {
			t.Fatal(start, end, buf.String())
		}
		want := GatePass
		if name == "TestBad" {
			want = GateFail
		}
		if end.Exit != want {
			t.Fatal(end.Exit)
		}
		if name == "TestBad" {
			if code != 1 || !strings.Contains(buf.String(), "check failed") || end.Report.Tests[0].Result != "fail" {
				t.Fatal(code, buf.String(), stderr.String(), end.Report)
			}
		} else if code != 0 || strings.Contains(buf.String(), "private-value") || end.Report.Tests[0].Result != "pass" {
			t.Fatal(buf.String(), end)
		}
	}
}
