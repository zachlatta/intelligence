package runner

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// memFile is a log file in memory. Writes past full bytes fail as on a full disk (0: never).
type memFile struct {
	b    []byte
	full int64
	peak int64
}

func (m *memFile) WriteAt(p []byte, off int64) (int, error) {
	end := off + int64(len(p))
	if m.full > 0 && end > m.full {
		return 0, &fs.PathError{Op: "write", Path: "log", Err: syscall.ENOSPC}
	}
	if end > int64(len(m.b)) {
		m.b = append(m.b, make([]byte, end-int64(len(m.b)))...)
	}
	copy(m.b[off:], p)
	m.peak = max(m.peak, int64(len(m.b)))
	return len(p), nil
}

func (m *memFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(m.b)) {
		return 0, io.EOF
	}
	n := copy(p, m.b[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m *memFile) Truncate(n int64) error {
	m.b = m.b[:n]
	return nil
}

func (m *memFile) Close() error { return nil }

// redactIn writes text to a redactWriter in the pieces cut at cuts, and is what comes out.
func redactIn(text string, cuts ...int) string {
	var out bytes.Buffer
	r := &redactWriter{w: &out}
	at := 0
	for _, c := range append(cuts, len(text)) {
		_, _ = r.Write([]byte(text[at:c]))
		at = c
	}
	r.Close()
	return out.String()
}

// A token is redacted however the output that has it is cut into writes.
func TestRedactWriterRedactsASplitToken(t *testing.T) {
	t.Parallel()
	token := "irt_" + strings.Repeat("aB3-_", 6)
	for _, text := range []string{
		"key " + token + " refused\n",
		token,
		"xigt_" + strings.Repeat("z", 40) + "\nnext " + token + "\n" + "irt_short\n",
	} {
		want := Redact(text)
		if strings.Contains(want, "aB3-_aB3") {
			t.Fatalf("Redact left the token in %q", want)
		}
		for i := 0; i <= len(text); i++ {
			for j := i; j <= len(text); j++ {
				if got := redactIn(text, i, j); got != want {
					t.Fatalf("cut at %d and %d: %q, want %q", i, j, got, want)
				}
			}
		}
	}
}

// Output with no newline for long is let out as it comes, and a token in it is still redacted.
func TestRedactWriterRedactsALongUnbrokenRun(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"a token in a run":       strings.Repeat("a", redactHold+100) + "irt_" + strings.Repeat("b", 50) + strings.Repeat("c", redactHold) + " end\n",
		"a run that ends a line": strings.Repeat("x y ", redactHold/2) + "irt_" + strings.Repeat("d", 2*redactHold) + "\n",
		"no token":               strings.Repeat("a", 2*redactHold) + "irt_" + strings.Repeat("e", 19) + " " + strings.Repeat("f", redactHold),
		"spaces":                 strings.Repeat("word ", redactHold/2),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := Redact(text)
			for _, size := range []int{1, 7, 4096, len(text)} {
				var cuts []int
				for c := size; c < len(text); c += size {
					cuts = append(cuts, c)
				}
				if got := redactIn(text, cuts...); got != want {
					t.Errorf("in writes of %d: %d bytes out, want %d (%q…)", size, len(got), len(want), got[max(0, len(got)-40):])
				}
			}
			var out bytes.Buffer
			r := &redactWriter{w: &out}
			_, _ = r.Write([]byte(text))
			if len(r.pend) > redactHold {
				t.Errorf("it holds back %d bytes", len(r.pend))
			}
		})
	}
}

var cutRE = regexp.MustCompile(`\[… +(\d+) bytes left out here`)

// A log over its limit keeps its start and its end, and says how much it left out between them; it
// is never over its limit, not even while the check runs.
func TestBoundedLogKeepsTheStartAndTheEnd(t *testing.T) {
	t.Parallel()
	marker := int64(len(cutMarker(0)))
	for _, limit := range []int64{2048, 4096, 1 << 16} {
		var stream bytes.Buffer
		for i := 0; stream.Len() < 50*int(limit); i++ {
			fmt.Fprintf(&stream, "line %07d\n", i)
		}
		data := stream.Bytes()
		for _, size := range []int{1, 13, 1000, len(data)} {
			t.Run(fmt.Sprintf("%d in writes of %d", limit, size), func(t *testing.T) {
				t.Parallel()
				f := &memFile{}
				b := newBoundedLog(f, limit)
				for off := 0; off < len(data); off += size {
					_, _ = b.Write(data[off:min(off+size, len(data))])
				}
				if err := b.Close(); err != nil {
					t.Fatal(err)
				}
				if f.peak > limit {
					t.Errorf("the file grew to %d bytes, over its limit of %d", f.peak, limit)
				}
				head := limit / 4
				if !bytes.Equal(f.b[:head], data[:head]) {
					t.Errorf("the start is not kept: %q", f.b[:head])
				}
				m := cutRE.FindSubmatch(f.b[head : head+marker])
				if m == nil {
					t.Fatalf("no marker after the start: %q", f.b[head:head+marker])
				}
				cut, _ := strconv.ParseInt(string(m[1]), 10, 64)
				tail := f.b[head+marker:]
				if head+cut+int64(len(tail)) != int64(len(data)) {
					t.Errorf("start %d, left out %d and end %d do not add up to %d", head, cut, len(tail), len(data))
				}
				if !bytes.HasSuffix(data, tail) || int64(len(tail)) < (limit-head-marker)/2 {
					t.Errorf("the end is not kept (%d bytes): %q", len(tail), tail[:min(len(tail), 40)])
				}
			})
		}
	}
	t.Run("under its limit", func(t *testing.T) {
		t.Parallel()
		f := &memFile{}
		b := newBoundedLog(f, 4096)
		_, _ = b.Write([]byte("short\n"))
		if err := b.Close(); err != nil || string(f.b) != "short\n" {
			t.Errorf("the log is %q %v", f.b, err)
		}
	})
}

// A log on a full disk stops, says why, and still finds the failure.
func TestCheckLogOnAFullDisk(t *testing.T) {
	t.Parallel()
	f := &memFile{full: 100}
	logs := &checkLogs{dir: t.TempDir(), keep: checkLogKeep, max: checkLogMax, now: time.Now, openFile: func(string) (logFile, error) { return f, nil }}
	lg := logs.open("test")
	_, _ = io.WriteString(lg, strings.Repeat("ok  \texample.com/app/pkg\t0.01s\n", 10))
	_, _ = io.WriteString(lg, "--- FAIL: TestFull (0.00s)\n")
	if err := lg.Close(); !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("closing the log: %v, want a full disk", err)
	}
	if s := lg.failure(); !strings.Contains(s, "--- FAIL: TestFull") {
		t.Errorf("the failure: %q", s)
	}

	// A check whose log fills the disk says so, names the file and keeps its own result.
	g := newLandRig(t, "")
	suite := filepath.Join(t.TempDir(), "suite.sh")
	if err := os.WriteFile(suite, []byte(earlyFailure), 0o600); err != nil {
		t.Fatal(err)
	}
	full := &memFile{full: 64}
	logs = &checkLogs{dir: t.TempDir(), keep: checkLogKeep, max: checkLogMax, now: time.Now, openFile: func(string) (logFile, error) { return full, nil }}
	var progress bytes.Buffer
	out, kept, ok := runChecksLoggedIn(t.Context(), g.env(), g.clone, []GateCheck{{Name: "test", Run: "sh " + suite, Timeout: time.Minute, Required: true}}, &progress, logs)
	if ok || len(out) != 1 || out[0].Result != GateFail {
		t.Fatalf("the check: %+v", out)
	}
	if !strings.Contains(progress.String(), "Only part of the output of test (sh "+suite+") could be kept, in "+kept["test"].path+": ") ||
		!strings.Contains(progress.String(), "no space left") || kept["test"].path == "" || strings.Contains(progress.String(), "whole output") {
		t.Errorf("the progress: %s", progress.String())
	}
	if s := checkFailure(out[0], kept["test"]); !strings.Contains(s, "--- FAIL: TestWidget") || !strings.Contains(s, "FAIL\texample.com/app/widget") {
		t.Errorf("the failure: %s", s)
	}
}

// Only the lines that name a failure are kept, each one short, and no more of them than a few.
func TestFailureScanKeepsItShort(t *testing.T) {
	t.Parallel()
	s := &failureScan{}
	_, _ = io.WriteString(s, "--- FAIL: TestLong (0.00s)\n    long_test.go:3: "+strings.Repeat("x", 1000)+"\n")
	for i := range 40 {
		fmt.Fprintf(s, "--- FAIL: TestMany%02d (0.00s)\n", i)
	}
	_, _ = io.WriteString(s, "progress 10%\rprogress 100%\rFAIL\texample.com/app/many\t0.1s")
	s.Close()
	got := s.summary()
	lines := strings.Split(got, "\n")
	if len(lines) != failureLines {
		t.Errorf("%d lines, want %d:\n%s", len(lines), failureLines, got)
	}
	for _, l := range lines {
		if len(l) > failureLineMax+len("…") {
			t.Errorf("a line of %d bytes", len(l))
		}
	}
	if !strings.HasPrefix(got, "--- FAIL: TestLong (0.00s)\n    long_test.go:3: xxx") || !strings.Contains(got, "more such lines]") {
		t.Errorf("the summary:\n%s", got)
	}
	if !strings.Contains(got, "[… 24 more") {
		t.Errorf("want the 23 tests and the package left out counted:\n%s", got)
	}

	green := strings.Repeat("ok  \texample.com/app/pkg\t0.01s\n", 200)
	for text, want := range map[string]string{
		"# example.com/app/widget\nlink: duplicated definition of symbol frob\n": "# example.com/app/widget\nlink: duplicated definition of symbol frob",
		"# example.com/app/widget\nwidget/widget.go:3:2: undefined: frob\n":      "# example.com/app/widget\nwidget/widget.go:3:2: undefined: frob",
		"# example.com/app/widget\n/usr/bin/ld: cannot find -lfrob\n":            "# example.com/app/widget\n/usr/bin/ld: cannot find -lfrob",
		"# example.com/app\nfunction main is undeclared in the main package\n":   "# example.com/app\nfunction main is undeclared in the main package",
		"package frob is not in std (/usr/local/go/src/frob)\n":                  "package frob is not in std (/usr/local/go/src/frob)",
		"cannot find package \"example.com/frob\" in any of:\n":                  "cannot find package \"example.com/frob\" in any of:",
		"no required module provides package example.com/frob; to add it:\n":     "no required module provides package example.com/frob; to add it:",
		"# Lint\nall of it was read\n# Checking the app\nit starts\n":            "",
		"link: a word that heads no build error\n":                               "",
	} {
		s := &failureScan{}
		_, _ = io.WriteString(s, text+green)
		s.Close()
		if got := s.summary(); got != want {
			t.Errorf("from %q before 200 green lines: %q, want %q", text, got, want)
		}
	}

	s = &failureScan{}
	_, _ = io.WriteString(s, "progress 10%\rFAIL\texample.com/app/redrawn\t0.1s\n[stopped after its timeout, 1s]")
	s.Close()
	if got := s.summary(); got != "FAIL\texample.com/app/redrawn\t0.1s\n[stopped after its timeout, 1s]" {
		t.Errorf("a redrawn line and a stop: %q", got)
	}
	s = &failureScan{}
	_, _ = io.WriteString(s, "all fine\n[stopped after its timeout, 1s]\n")
	if got := s.summary(); got != "" {
		t.Errorf("a stop alone names no failure, so the last lines stand: %q", got)
	}
}

// Only the newest logs stay, the one being written always among them, and nothing else is removed.
func TestCheckLogsKeepTheNewest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.FixedZone("east", 5*3600))
	clock := at
	logs := &checkLogs{dir: dir, keep: 3, max: checkLogMax, now: func() time.Time { return clock }}
	open := func(name string) string {
		t.Helper()
		lg := logs.open(name)
		if err := lg.Close(); err != nil {
			t.Fatal(err)
		}
		return filepath.Base(lg.path)
	}
	if a, b := open("same"), open("same"); a != "20300101T220405.000000000Z-same.log" || b != "20300101T220405.000000001Z-same.log" {
		t.Errorf("two logs at one time, named in UTC: %s %s", a, b)
	}
	clock = at.Add(time.Second)
	open("third")
	clock = at.Add(2 * time.Second)
	open("fourth")
	if err := os.WriteFile(filepath.Join(dir, "99999999T999999.999999999Z-later.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	clock = at.Add(-time.Hour) // a clock that went back
	open("back")
	left, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range left {
		names = append(names, filepath.Base(p))
	}
	want := []string{"20300101T210405.000000000Z-back.log", "20300101T220406.000000000Z-third.log", "20300101T220407.000000000Z-fourth.log", "99999999T999999.999999999Z-later.txt"}
	if strings.Join(names, " ") != strings.Join(want, " ") {
		t.Errorf("left: %v, want %v", names, want)
	}
}

// A log that a check still writes is not removed, however many newer ones another run of checks in the
// same checkout makes; once it is closed it goes as any old one does.
func TestCheckLogsKeepOneStillWritten(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	clock := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	now := func() time.Time {
		clock = clock.Add(time.Second)
		return clock
	}
	one := &checkLogs{dir: dir, keep: checkLogKeep, max: checkLogMax, now: now}
	other := &checkLogs{dir: dir, keep: checkLogKeep, max: checkLogMax, now: now}
	logs := func() []string {
		t.Helper()
		m, err := filepath.Glob(filepath.Join(dir, "*.log"))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	slow, second := one.open("slow"), other.open("second")
	_, _ = io.WriteString(slow, "before\n")
	for range checkLogKeep + 3 {
		if err := other.open("quick").Close(); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(logs()); n != checkLogKeep+2 {
		t.Errorf("%d logs, want the newest %d and the 2 still written", n, checkLogKeep)
	}
	if b, err := os.ReadFile(slow.path); err != nil || string(b) != "before\n" {
		t.Errorf("the log while its check runs: %q %v", b, err)
	}
	_, _ = io.WriteString(slow, "after\n")
	if err := slow.Close(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(slow.path); err != nil || string(b) != "before\nafter\n" {
		t.Errorf("the log of the slow check: %q %v", b, err)
	}
	if err := other.open("next").Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(slow.path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the slow check's log is still there once it is old and closed: %v", err)
	}
	if _, err := os.Stat(second.path); err != nil {
		t.Errorf("the log still written is gone: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if err := one.open("last").Close(); err != nil {
		t.Fatal(err)
	}
	if n := len(logs()); n != checkLogKeep {
		t.Errorf("%d logs, want %d", n, checkLogKeep)
	}
}

// A log whose file cannot be made names no file, and one over its limit does not call itself whole.
func TestCheckLogSaysWhatItKept(t *testing.T) {
	t.Parallel()
	suite := filepath.Join(t.TempDir(), "suite.sh")
	if err := os.WriteFile(suite, []byte(earlyFailure), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		open      func(string) (logFile, error)
		says, not string
	}{
		"whole": {open: func(string) (logFile, error) { return &memFile{}, nil }, says: "its whole output is in ", not: "Only part"},
		"part":  {open: func(string) (logFile, error) { return &memFile{full: 64}, nil }, says: "Only part of the output of test", not: "whole output"},
		"unavailable": {open: func(p string) (logFile, error) {
			return nil, &fs.PathError{Op: "open", Path: p, Err: syscall.EACCES}
		}, says: "could not be kept in a file: open: permission denied. ", not: ".log"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, "")
			logs := &checkLogs{dir: t.TempDir(), keep: checkLogKeep, max: checkLogMax, now: time.Now, openFile: tt.open}
			var progress bytes.Buffer
			check := GateCheck{Name: "test", Run: "sh " + suite, Timeout: time.Minute, Required: true}
			out, kept, ok := runChecksLoggedIn(t.Context(), g.env(), g.clone, []GateCheck{check}, &progress, logs)
			if ok || len(out) != 1 || out[0].Result != GateFail {
				t.Fatalf("the check: %+v", out)
			}
			if p := progress.String(); !strings.Contains(p, tt.says) || strings.Contains(p, tt.not) {
				t.Errorf("the progress: %s", p)
			}
			if (kept["test"].path == "") != (name == "unavailable") {
				t.Errorf("the log's path: %q", kept["test"].path)
			}
			if s := checkFailure(out[0], kept["test"]); !strings.Contains(s, "--- FAIL: TestWidget") {
				t.Errorf("the failure: %s", s)
			}
		})
	}
	t.Run("no folder", func(t *testing.T) {
		t.Parallel()
		logs := &checkLogs{dir: filepath.Join(t.TempDir(), "gone"), keep: checkLogKeep, max: checkLogMax, now: time.Now}
		lg := logs.open("test")
		err := lg.Close()
		if !errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), ".log") || lg.path != "" {
			t.Errorf("the log that could not be made: %q %v", lg.path, err)
		}
	})
	t.Run("over its limit", func(t *testing.T) {
		t.Parallel()
		g := newLandRig(t, "")
		logs := &checkLogs{dir: t.TempDir(), keep: checkLogKeep, max: 2048, now: time.Now}
		var progress bytes.Buffer
		check := GateCheck{Name: "test", Run: "sh " + suite, Timeout: time.Minute, Required: true}
		if _, _, ok := runChecksLoggedIn(t.Context(), g.env(), g.clone, []GateCheck{check}, &progress, logs); ok {
			t.Fatal("the check passed")
		}
		if p := progress.String(); !strings.Contains(p, "the start and the end of its output are in ") || strings.Contains(p, "whole output") {
			t.Errorf("the progress: %s", p)
		}
	})
}

// A token where the kept tail of the output starts leaves none of itself there.
func TestCheckTailRedactsATokenItCuts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The last maxGateOutput bytes start 20 bytes before the token's end.
	after := "\n" + strings.Repeat(strings.Repeat("x", 999)+"\n", 8)
	after += strings.Repeat("x", maxGateOutput-20-len(after)-1) + "\n"
	text := strings.Repeat("some words ", 100) + "irt_" + strings.Repeat("SECRET", 10) + after
	if err := os.WriteFile(filepath.Join(dir, "out.txt"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	o := runCheck(t.Context(), gateEnv(t), dir, GateCheck{Name: "test", Run: "cat out.txt; exit 1", Timeout: time.Minute, Required: true})
	if o.Result != GateFail || !strings.HasSuffix(o.Output, "xxx\n") || len(o.Output) > maxGateOutput+len("…") {
		t.Fatalf("the check: %s, %d bytes", o.Result, len(o.Output))
	}
	for _, s := range []string{o.Output, checkFailure(o, nil)} {
		if strings.Contains(s, "SECRET") {
			t.Errorf("a piece of the token is left: %q", s[:200])
		}
	}
}

// Each step of a Docker build is read by itself, and only a step's number and time are taken off a line.
func TestFailureScanReadsEachDockerStepByItself(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ out, want string }{
		"a build error": {
			"#5 1.2 # example.com/house/lamp\n#6 1.2 ok  \texample.com/house/attic\t0.1s\n#5 1.3 link: duplicated definition of symbol lamp\n",
			"# example.com/house/lamp\nlink: duplicated definition of symbol lamp",
		},
		"a build error outside Docker": {
			"# example.com/house/lamp\nlamp/lamp.go:3:2: undefined: bulb\n",
			"# example.com/house/lamp\nlamp/lamp.go:3:2: undefined: bulb",
		},
		"files gofmt wants": {
			"#5 1.2 lamp/lamp.go\n#6 1.2 other/other.go\n#6 1.2 fine\n#5 1.2 door/door.go\n#5 1.3 gofmt needed\n",
			"lamp/lamp.go\ndoor/door.go\ngofmt needed",
		},
		"two steps that fail at once": {
			"#5 1.2 --- FAIL: TestLamp (0.1s)\n#6 0.123 --- FAIL: TestDoor (0.1s)\n#5 1.2     lamp_test.go:1: dark\n#6 0.124     door_test.go:1: stuck\nmake: *** [Makefile:1: image] Error 1\n",
			"--- FAIL: TestLamp (0.1s)\n    lamp_test.go:1: dark\n--- FAIL: TestDoor (0.1s)\n    door_test.go:1: stuck\nmake: *** [Makefile:1: image] Error 1",
		},
		"a line redrawn in place": {
			"#5 1.2 10%\r#5 1.3 FAIL\texample.com/house/lamp\t0.1s\n#6 1.2 10%\rFAIL\texample.com/house/door\t0.1s\n",
			"FAIL\texample.com/house/lamp\t0.1s\nFAIL\texample.com/house/door\t0.1s",
		},
		"a warning of Docker's own": {
			"#9 1.2 --- FAIL: TestLamp (0.1s)\n#9 WARN: build warning\n#9 1.3     lamp_test.go:8: dark\n#9 1.3 FAIL\texample.com/house/lamp\t0.1s\n",
			"--- FAIL: TestLamp (0.1s)\n    lamp_test.go:8: dark\nFAIL\texample.com/house/lamp\t0.1s",
		},
		"nothing failed": {"#5 1.2 # Lint\n#5 1.2 all fine\n#5 DONE 1.3s\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &failureScan{}
			_, _ = io.WriteString(s, tt.out)
			s.Close()
			if got := s.summary(); got != tt.want {
				t.Errorf("the summary is\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}
