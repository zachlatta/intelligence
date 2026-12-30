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

func TestReviewGoInterrupted(t *testing.T) {
	t.Parallel()
	// A timeout can end the package without a terminal event for the
	// running test or its subtest. Another package may still be running.
	const stream = `{"Action":"start","Package":"sample"}
{"Action":"start","Package":"sample/other"}
{"Action":"run","Package":"sample/other","Test":"TestRead"}
{"Action":"output","Package":"sample/other","Test":"TestRead","Output":"other package\n"}
{"Action":"run","Package":"sample","Test":"TestDone"}
{"Action":"output","Package":"sample","Test":"TestDone","Output":"passing output\n"}
{"Action":"pass","Package":"sample","Test":"TestDone"}
{"Action":"run","Package":"sample","Test":"TestRead"}
{"Action":"output","Package":"sample","Test":"TestRead","Output":"waiting for reader\n"}
{"Action":"run","Package":"sample","Test":"TestRead/slow"}
{"Action":"output","Package":"sample","Test":"TestRead/slow","Output":"panic: test timed out\n"}
{"Action":"output","Package":"sample","Output":"FAIL\tsample\n"}
{"Action":"fail","Package":"sample"}
{"Action":"pass","Package":"sample/other","Test":"TestRead"}
{"Action":"pass","Package":"sample/other"}
`
	var out bytes.Buffer
	renderGo(strings.NewReader(stream), &out, &goEvidence{}, false)
	got := out.String()
	if strings.Count(got, "waiting for reader") != 1 || strings.Count(got, "panic: test timed out") != 1 ||
		!strings.HasSuffix(got, "FAIL\tsample\n") || strings.Contains(got, "passing output") || strings.Contains(got, "other package") {
		t.Fatalf("interrupted package output %q", got)
	}
}

func TestReviewGoInterruptedEOF(t *testing.T) {
	t.Parallel()
	stream := `{"Action":"start","Package":"sample"}
{"Action":"run","Package":"sample","Test":"TestRead"}
{"Action":"output","Package":"sample","Test":"TestRead","Output":"` + strings.Repeat("x", 20<<10) + `fatal: reader stopped\n"}
`
	var out bytes.Buffer
	renderGo(strings.NewReader(stream), &out, &goEvidence{}, false)
	if out.Len() != (16<<10)+len("…") || !strings.HasSuffix(out.String(), "fatal: reader stopped\n") {
		t.Fatalf("expected bounded fatal diagnostic at EOF, got %d bytes", out.Len())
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
