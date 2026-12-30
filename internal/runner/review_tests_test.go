package runner

import (
	"bytes"
	"encoding/json"
	"flag"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Run the container entry point in a separate process with the test socket.
func TestReviewGoProcess(t *testing.T) {
	if os.Getenv("TEST_REVIEW_GO") == "1" {
		os.Exit(ReviewGo(t.Context(), flag.Args()))
	}
}

func TestReviewGoFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		defaults     string
		args         []string
		observe, raw bool
	}{
		{"-list=.", []string{"-list="}, true, false},
		{"", []string{"--list="}, true, false},
		{"", []string{"-list", ""}, true, false},
		{"", []string{"--list", ""}, true, false},
		{"", []string{"-list", ".", "-list="}, true, false},
		{"", []string{"-list=", "--list", "Test"}, false, false},
		{"-list=Test", nil, false, false},
		{"", []string{"./pkg", "-args", "-foo"}, false, false},
		{"", []string{"./pkg", "--", "-json"}, false, false},
		{"", []string{"-run", "-json"}, true, false},
		{"", []string{"-json", "--test.run", "-json=false"}, true, true},
		{"", []string{"-test.list=TestFoo"}, false, false},
		{"", []string{"--test.list", "TestFoo", "-test.list="}, true, false},
		{"", []string{"-test.bench", "."}, false, false},
		{"", []string{"--test.fuzztime=1s"}, false, false},
		{"", []string{"-test.short", "-buildvcs", "-test.paniconexit0", "-json"}, true, true},
		{"", []string{"-C", "-json", "./..."}, true, false},
		{"", []string{"-json", "--json=false"}, true, false},
		{`"-ldflags=-s -json -w"`, nil, true, false},
		{`'-ldflags=-s -w' "-json=True"`, nil, true, true},
		{"-json=false", []string{"--json=T"}, true, true},
		{"", []string{"-json=true"}, true, true},
		{"", []string{"-json=t"}, true, true},
		{"", []string{"-json=TRUE"}, true, true},
	} {
		observe, raw, _, _ := reviewGoFlags(tc.defaults, tc.args)
		if observe != tc.observe || raw != tc.raw {
			t.Errorf("GOFLAGS=%q args=%q: observe=%v raw=%v", tc.defaults, tc.args, observe, raw)
		}
	}
}

func TestReviewGoFlagValues(t *testing.T) {
	t.Parallel()
	for _, name := range strings.Fields(`run skip count cpu parallel timeout shuffle blockprofile blockprofilerate
		coverprofile cpuprofile memprofile memprofilerate mutexprofile mutexprofilefraction outputdir trace`) {
		for _, prefix := range []string{"-", "-test.", "--test."} {
			observe, raw, _, _ := reviewGoFlags("", []string{"-json", prefix + name, "-json=false"})
			if !observe || !raw {
				t.Errorf("%s%s value changed JSON mode", prefix, name)
			}
		}
	}
	for _, name := range strings.Fields(`o exec vet p asmflags compiler buildmode gcflags gccgoflags mod modfile overlay
		installsuffix ldflags pgo pkgdir tags toolexec debug-actiongraph debug-runtime-trace debug-trace covermode coverpkg`) {
		observe, raw, _, _ := reviewGoFlags("", []string{"-" + name, "-json"})
		if !observe || raw {
			t.Errorf("-%s value changed JSON mode", name)
		}
	}
}

func TestReviewGoCommands(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping nested go test/go run integration test in -short mode")
	}
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.org/demo\n")
	const readTest = `package demo
import "testing"
func TestReviewGoQuiet(t *testing.T){ t.Log("quiet output") }
`
	write("read_test.go", readTest)
	write("nested/read_test.go", readTest)
	// Like testgate and the capacity wrapper, resolve Go from the PATH
	// inherited from go run. Neither launcher knows about the observer.
	const launcher = `package main
import ("os"; "os/exec")
func main(){
 c:=exec.Command("go",os.Args[1:]...)
 c.Stdout,c.Stderr=os.Stdout,os.Stderr
 if c.Run()!=nil { os.Exit(1) }
}
`
	write("cmd/testgate/main.go", launcher)
	write("cmd/testcapacity/main.go", launcher)
	sock := filepath.Join(dir, "agent.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	reports := make(chan TestObservation, 4)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var obs TestObservation
		if json.NewDecoder(r.Body).Decode(&obs) != nil {
			t.Error("invalid report")
		}
		reports <- obs
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	env := withEnv(os.Environ(), EnvAgentSock+"="+sock, EnvRunID+"=example", EnvWork+"="+dir, "GOWORK=off", "GOENV=off", "TEST_REVIEW_GO=1")
	env, cleanup := reviewGoPath(&Config{Work: dir, Repo: "https://github.com/zachlatta/intelligence"}, env)
	defer cleanup()
	bin := strings.Split(envOf(env, "PATH"), ":")[0]
	if filepath.Dir(bin) != dir {
		t.Fatal("missing review wrapper")
	}
	shim := filepath.Join(bin, "go")
	script, err := os.ReadFile(shim)
	if err != nil {
		t.Fatal(err)
	}
	// Substitute the local binaries for the two container image paths.
	local := strings.NewReplacer("/usr/local/bin/intelligence runner review-go", `"$TEST_BINARY" -test.run=^TestReviewGoProcess$ --`,
		"/usr/local/go/bin/go", `"$REAL_GO"`).Replace(string(script))
	if err := os.WriteFile(shim, []byte(local), 0700); err != nil {
		t.Fatal(err)
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	env = withEnv(env, "TEST_BINARY="+os.Args[0], "REAL_GO="+realGo)
	for _, tc := range []struct {
		name, defaults, mode string
		args                 []string
	}{
		{"launchers", "-list=.", "json", []string{"run", "./cmd/testgate", "run", "./cmd/testcapacity", "test", "-list=", "-json"}},
		{"repository capacity", "-p=2", "quiet", []string{"scripts/with-test-capacity", "--package", "go", "test", "-C", dir}},
		{"saved JSON", "GOFLAGS=-json -count=1", "json", []string{"test"}},
		{"saved listing", "GOFLAGS=-json -list=TestReviewGoQuiet", "list", []string{"test"}},
		{"clear saved listing", "GOFLAGS=-list=TestFoo", "quiet", []string{"test", "-list="}},
		{"skip value", "", "json", []string{"test", "-C", "nested", "-json", "-test.skip", "-json=false", "./..."}},
		{"test listing", "", "list", []string{"test", "-test.list=TestReviewGoQuiet"}},
		{"empty test listing", "", "quiet", []string{"test", "-test.list="}},
		{"clear explicit", "", "quiet", []string{"test", "-list", ".", "--list", ""}},
		{"list", "", "list", []string{"test", "-list=Test"}},
		{"inherited listing", "-list=Test", "list", []string{"test"}},
		{"one", "", "json", []string{"test", "-json=1"}},
		{"default", "-json", "json", []string{"test"}},
		{"quoted", "'-ldflags=-s -w' \"-json=True\"", "json", []string{"test"}},
		{"override", "-json", "quiet", []string{"test", "-json=0"}},
		{"last override", "", "quiet", []string{"test", "-json", "--json=false", "-list="}},
		{"chdir", "", "quiet", []string{"test", "-C", "nested", "./..."}},
		{"chdir equals", "", "quiet", []string{"test", "-C=nested", "./..."}},
		{"chdir long", "", "quiet", []string{"test", "--C", "nested", "./..."}},
		{"chdir long equals", "", "quiet", []string{"test", "--C=nested", "./..."}},
		{"chdir override", "-json", "quiet", []string{"test", "-C", "nested", "-json=0", "./..."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := tc.args
			if args[len(args)-1] != "./..." {
				args = append(args, ".")
			}
			binary, cwd := shim, dir
			cmdEnv := withEnv(env, "GOFLAGS="+tc.defaults)
			if strings.HasPrefix(tc.defaults, "GOFLAGS=") {
				settings := filepath.Join(t.TempDir(), "goenv")
				if err := os.WriteFile(settings, []byte(tc.defaults+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				cmdEnv = withEnv(withoutEnv(env, "GOFLAGS"), "GOENV="+settings)
			}
			capacity := args[0] == "scripts/with-test-capacity"
			if capacity {
				// Run the real launcher from the repository with a private package slot.
				binary, cwd, args = args[0], "../..", args[1:]
				locks := t.TempDir()
				cmdEnv = withEnv(withoutEnv(cmdEnv, "INTELLIGENCE_TEST_CAPACITY_HELD"),
					"INTELLIGENCE_TEST_CAPACITY_DIR="+locks, "INTELLIGENCE_TEST_LEGACY_LOCK="+filepath.Join(locks, "legacy"),
					"INTELLIGENCE_TEST_SLOTS=2", "DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(locks, "absent"))
			}
			cmd := exec.CommandContext(t.Context(), binary, append(args, "-p=1", "-count=1")...)
			cmd.Dir, cmd.Env = cwd, cmdEnv
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			var seen []TestObservation
			for len(reports) > 0 {
				seen = append(seen, <-reports)
			}
			if err != nil {
				t.Fatalf("%v: %s", err, stderr.String())
			}
			if capacity && !strings.Contains(stderr.String(), "test capacity acquired") {
				t.Fatalf("capacity launcher bypassed: %s", stderr.String())
			}
			if tc.mode == "list" {
				if len(seen) != 0 || !bytes.Contains(stdout, []byte("TestReviewGoQuiet")) {
					t.Fatalf("listing: %d reports, %q", len(seen), stdout)
				}
				return
			}
			if len(seen) != 2 || seen[0].Report != nil || seen[0].Attempt != seen[1].Attempt || seen[1].Report == nil ||
				len(seen[1].Report.Tests) != 1 || seen[1].Report.Tests[0].Result != "pass" {
				t.Errorf("expected start and observed pass, got %+v", seen)
			}
			if tc.mode == "json" {
				var s goEvidence
				_, _ = s.Write(stdout)
				if r := s.report(10); r.State != "complete" || len(r.Tests) != 1 {
					t.Fatalf("expected Go JSON, got %q", stdout)
				}
			} else if !bytes.HasPrefix(stdout, []byte("ok  \t")) || bytes.Contains(stdout, []byte("quiet output")) {
				t.Fatalf("expected quiet summary, got %q", stdout)
			}
		})
	}
	for _, args := range [][]string{
		{"test", "-run"}, {"test", "-timeout"}, {"test", "-count"}, {"test", "-tags"},
		{"test", "-list"}, {"test", "-skip"}, {"test", "-parallel"}, {"test", "-p"},
		{"test", "-json=0", ".", "-run"},
		{"test", "-C"}, {"test", "-C", "nested", "-run"},
		{"test", "-test.skip"},
	} {
		arg := args[len(args)-1]
		t.Run("missing "+arg, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), shim, args...)
			cmd.Dir, cmd.Env = dir, withEnv(env, "GOFLAGS=")
			out, err := cmd.CombinedOutput()
			for len(reports) > 0 {
				<-reports
			}
			if err == nil || cmd.ProcessState.ExitCode() != 2 || !bytes.Contains(out, []byte("flag needs an argument: "+arg)) {
				t.Fatalf("expected missing value error with exit 2, got %v: %s", err, out)
			}
		})
	}
}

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
