package runner

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// TestReport is diagnostic only. Even a syntactically valid identifier can contain
// a credential. Only a digest of the package-qualified top-level name crosses
// the boundary. Subtest names and the contents of Output never do.
type TestReport struct {
	State string       `json:"state"`
	Tests []TestResult `json:"tests,omitempty"`
}

type TestResult struct {
	Key    string `json:"key"`
	Result string `json:"result"`
}

const (
	MaxReportedTests = 8192
	checkTests       = 48 // per check, including each of the five possible land tries
	maxEvent         = 64 << 10
)

var directJSONCheck = regexp.MustCompile(`^go test -json( [a-zA-Z0-9_./=+-]+)*$`)
var digestKey = regexp.MustCompile("^[a-f0-9]{64}$")

func testKey(name string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(name))) }

func (r TestReport) Valid(limit int) bool {
	if len(r.Tests) > limit {
		return false
	}
	switch r.State {
	case "complete":
		if len(r.Tests) == 0 {
			return false
		}
	case "truncated":
	case "missing", "unknown", "no_tests", "cached", "skipped":
		return len(r.Tests) == 0
	default:
		return false
	}
	for _, v := range r.Tests {
		if !digestKey.MatchString(v.Key) || (v.Result != "pass" && v.Result != "fail" && v.Result != "skipped") {
			return false
		}
	}
	return true
}

// CheckEvidence is all an earlier try or a train's diagnostic probe carries.
type CheckEvidence struct {
	Try     int    `json:"try"`
	Check   string `json:"check"`
	Verdict string `json:"verdict"`
	TestReport
}

// Guest result files are untrusted. Discard malformed diagnostics before
// forwarding or sealing a receipt, without failing the actual check.
type CheckHistory []CheckEvidence

func (h *CheckHistory) UnmarshalJSON(b []byte) error {
	*h = nil
	var entries []CheckEvidence
	if len(b) > 640<<10 || json.Unmarshal(b, &entries) != nil || len(entries) > 128 {
		return nil
	}
	for _, e := range entries {
		if e.Try < 1 || e.Try > 32 || !e.Valid() {
			return nil
		}
	}
	*h = entries
	return nil
}

type checkReport TestReport

func (r *checkReport) UnmarshalJSON(b []byte) error {
	var v TestReport
	if len(b) > 8<<10 || json.Unmarshal(b, &v) != nil || !v.Valid(checkTests) {
		v = TestReport{State: "unknown"}
	}
	*r = checkReport(v)
	return nil
}

func (c CheckEvidence) Valid() bool {
	switch c.Check {
	case "preflight", "lint-go", "compatibility", "suite", "none", "runner", "recheck":
	default:
		if !digestKey.MatchString(c.Check) {
			return false
		}
	}
	switch c.Verdict {
	case GatePass, GateFail, GateTimeout, GateError, GateSkipped, "unknown":
		return c.TestReport.Valid(checkTests)
	}
	return false
}

func (o GateOutcome) Evidence(n int) CheckEvidence {
	c := CheckEvidence{Try: n, Check: o.Name, Verdict: o.Result}
	switch o.Name {
	case "preflight", "lint-go", "compatibility", "suite", "none", "runner", "recheck":
	default:
		c.Check = testKey(o.Name)
	}
	switch {
	case o.Result == GateSkipped:
		c.State = "skipped"
	case o.Tests != nil && TestReport(*o.Tests).Valid(checkTests):
		c.TestReport = TestReport(*o.Tests)
	case o.Output == "":
		c.State = "missing"
	case strings.HasPrefix(o.Output, "…"):
		c.State = "truncated"
	default:
		c.State = "unknown"
	}
	return c
}

// Consume only the Go tool's JSON stream. Match terminal events to open tests
// within one package and process. Quoted output is never recursively parsed.
type goEvidence struct {
	line     []byte
	packages map[string]*goPackage
	tests    []TestResult
	state    string
	cached   bool
	count    int
}

type goPackage struct {
	running        map[string]bool
	tests          []TestResult
	cached, failed bool
}
type goEvent struct{ Action, Package, Test, Output string }

func (s *goEvidence) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && s.state == "" {
		part, rest, ok := bytes.Cut(p, []byte{'\n'})
		if len(part)+len(s.line) > maxEvent {
			s.state = "truncated"
			break
		}
		s.line = append(s.line, part...)
		if !ok {
			break
		}
		var e goEvent
		if json.Unmarshal(s.line, &e) != nil {
			s.state = "unknown"
			break
		}
		s.event(e)
		s.line = s.line[:0]
		p = rest
	}
	return n, nil
}

func (s *goEvidence) event(e goEvent) {
	if s.state != "" {
		return
	}
	if len(e.Package) > 512 || (!strings.Contains(e.Test, "/") && len(e.Test) > 512) || e.Package == "" {
		s.state = "unknown"
		return
	}
	pkg := s.packages[e.Package]
	if e.Action == "start" && e.Test == "" && pkg == nil {
		if s.packages == nil {
			s.packages = map[string]*goPackage{}
		}
		if len(s.packages) >= 512 {
			s.state = "truncated"
			return
		}
		s.packages[e.Package] = &goPackage{running: map[string]bool{}}
		return
	}
	if pkg == nil {
		s.state = "unknown"
		return
	}
	if e.Action == "output" {
		if e.Test == "" && strings.HasPrefix(e.Output, "ok  \t"+e.Package+"\t(cached)") {
			pkg.cached = true
		}
		return
	}
	if strings.Contains(e.Test, "/") {
		return
	}
	if e.Test == "" {
		if len(pkg.running) > 0 || pkg.failed && e.Action != "fail" || e.Action != "pass" && e.Action != "fail" && e.Action != "skip" {
			s.state = "unknown"
			return
		}
		if pkg.cached {
			s.cached = true
		} else {
			s.tests = append(s.tests, pkg.tests...)
		}
		if e.Action == "fail" && len(pkg.tests) == 0 {
			s.state = "unknown"
		}
		delete(s.packages, e.Package)
		return
	}
	switch e.Action {
	case "run":
		s.count++
		if s.count > 2*MaxReportedTests {
			s.state = "truncated"
			return
		}
		if pkg.running[e.Test] {
			s.state = "unknown"
			return
		}
		pkg.running[e.Test] = true
	case "pass", "fail", "skip":
		if !pkg.running[e.Test] {
			s.state = "unknown"
			return
		}
		delete(pkg.running, e.Test)
		result := e.Action
		if result == "skip" {
			result = GateSkipped
		}
		pkg.failed = pkg.failed || result == GateFail
		pkg.tests = append(pkg.tests, TestResult{testKey(e.Package + "/" + e.Test), result})
	case "pause", "cont":
	default:
		s.state = "unknown"
	}
}

func (s *goEvidence) report(limit int) TestReport {
	r := TestReport{State: s.state, Tests: s.tests}
	switch {
	case s.state == "unknown":
		return TestReport{State: "unknown"}
	case s.state == "truncated" || len(s.line) > 0 || len(s.packages) > 0:
		r.State = "truncated"
	case s.cached && len(r.Tests) > 0:
		r.State = "truncated" // cached packages are omitted
	case s.cached && len(r.Tests) == 0:
		r.State = "cached"
	case len(r.Tests) > 0:
		r.State = "complete"
	case s.packages == nil:
		r.State = "missing"
	default:
		r.State = "no_tests"
	}
	if len(r.Tests) > limit {
		r.State = "truncated"
		// Retain failures preferentially, in execution order.
		drop := len(r.Tests) - limit
		var kept []TestResult
		for _, v := range r.Tests {
			if drop > 0 && v.Result != "fail" {
				drop--
				continue
			}
			kept = append(kept, v)
			if len(kept) == limit {
				break
			}
		}
		r.Tests = kept
	}
	return r
}
