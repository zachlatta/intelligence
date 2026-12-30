package runner

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestGoEvidence(t *testing.T) {
	t.Parallel()
	const start = `{"Action":"start","Package":"example.org/demo"}` + "\n"
	const run = `{"Action":"run","Package":"example.org/demo","Test":"TestRead"}` + "\n"
	const pass = `{"Action":"pass","Package":"example.org/demo","Test":"TestRead"}` + "\n"
	const end = `{"Action":"pass","Package":"example.org/demo"}` + "\n"
	const quoted = `{"Action":"output","Package":"example.org/demo","Test":"TestRead","Output":"--- FAIL: TestBogus (0.01s)\\nsecret-value"}` + "\n"
	const dynamic = `{"Action":"fail","Package":"example.org/demo","Test":"TestRead/secret-value"}` + "\n"
	fail := strings.ReplaceAll(pass+end, "pass", "fail")
	for _, tc := range []struct{ in, state, results string }{
		{"", "missing", ""},
		{"--- FAIL: TestBogus (0.01s)\n", "unknown", ""},
		{start + run + quoted + dynamic + fail, "complete", "fail"},
		{start + run + quoted + pass + end, "complete", "pass"},
		{start + run + strings.Replace(pass, "pass", "skip", 1) + end, "complete", "skipped"},
		{start + end, "no_tests", ""},
		{start + run, "truncated", ""},
		{start + run + pass, "truncated", ""},
		{start + pass + end, "unknown", ""},
		{start + run + run + pass + end, "unknown", ""},
		{start + run + pass + pass + end, "unknown", ""},
		{start + run + pass + run + pass + end, "complete", "pass pass"},
		{start + run + pass + strings.Repeat("x", 128<<10) + "\n" + end, "truncated", ""},
		{start + run + pass + `{"Action":"output","Package":"example.org/demo","Output":"ok  \texample.org/demo\t(cached)\n"}` + "\n" + end, "cached", ""},
	} {
		var scan goEvidence
		for _, b := range []byte(tc.in) {
			_, _ = scan.Write([]byte{b})
		}
		got := scan.report(100)
		var results []string
		for _, v := range got.Tests {
			if v.Key != testKey("example.org/demo/TestRead") {
				t.Fatal("wrong key")
			}
			results = append(results, v.Result)
		}
		if got.State != tc.state || strings.Join(results, " ") != tc.results {
			t.Errorf("got %+v, want %s %s", got, tc.state, tc.results)
		}
		b, _ := json.Marshal(got)
		if strings.Contains(string(b), "secret") || strings.Contains(string(b), "TestRead") {
			t.Fatal("raw output")
		}
	}
	var scan goEvidence
	_, _ = scan.Write([]byte(start + run + pass + run + fail))
	if got := scan.report(1); got.State != "truncated" || len(got.Tests) != 1 || got.Tests[0].Result != "fail" {
		t.Errorf("late failure lost: %+v", got)
	}
}

func TestUntrustedCheckEvidence(t *testing.T) {
	t.Parallel()
	var result LandResult
	if err := json.Unmarshal([]byte(`{"earlier":[{"check":"secret-value","verdict":"fail","state":"complete"}],"checks":[{"name":"suite","result":"pass","tests":{"state":"complete","tests":[{"key":"secret-value","result":"pass"}]}}]}`), &result); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(result)
	if strings.Contains(string(b), "secret-value") || result.Checks[0].Result != GatePass {
		t.Fatal(string(b))
	}
}
func TestCheckEvidenceDoesNotTrustPrintedResults(t *testing.T) {
	t.Parallel()
	o := runCheck(t.Context(), gateEnv(t), t.TempDir(), GateCheck{Name: "secret-value", Run: `echo '--- FAIL: TestBogus (0.00s)'; exit 1`, Timeout: time.Minute})
	b, _ := json.Marshal(o.Evidence(1))
	if strings.Contains(string(b), "secret") || strings.Contains(string(b), "Bogus") || o.Evidence(1).State != "unknown" || o.Result != GateFail {
		t.Fatal(string(b))
	}
}
