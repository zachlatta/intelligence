package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Check logs (README, Land rule): `intelligence workflow checks` and `land` keep each check's whole
// output, tokens redacted, in a file of the checkout's own git folder, where Git never shows, stages,
// commits or bundles it. A check that fails or is stopped names that file and the lines that name its
// failure; what goes to the server stays the small summary it was.

const (
	checkLogFolder = "intelligence-check-logs" // under git rev-parse --git-path: the worktree's own
	checkLogKeep   = 10                        // the newest logs kept; older ones are removed
	checkLogMax    = 16 << 20                  // a log's size limit; it keeps the start and the end
	failureLines   = 20                        // the lines a failed check names, at most
	failureLineMax = 256                       // bytes of each such line
)

// checkLogs is where one run of a checkout's checks keeps their logs.
type checkLogs struct {
	dir  string
	err  error // the folder could not be had: no log is written
	keep int
	max  int64
	now  func() time.Time
	// openFile makes a new log file at path, readable only by its owner; nil is the file system.
	openFile func(path string) (logFile, error)
}

// openCheckLogs is the folder of check logs in dir's git folder, made readable only by its owner.
func openCheckLogs(ctx context.Context, env []string, dir string) *checkLogs {
	l := &checkLogs{keep: checkLogKeep, max: checkLogMax, now: time.Now}
	p, err := git(ctx, env, dir, "rev-parse", "--git-path", checkLogFolder)
	if err != nil {
		l.err = err
		return l
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	l.dir = p
	if err := os.MkdirAll(p, 0o700); err != nil {
		l.err = err
	} else if err := os.Chmod(p, 0o700); err != nil {
		l.err = err
	}
	return l
}

// checkLogNameRE is the name of a log openCheckLogs keeps: when it started (UTC, so names sort by
// time wherever they are made) and the check's name.
var checkLogNameRE = regexp.MustCompile(`^\d{8}T\d{6}\.\d{9}Z-[a-z0-9._-]+\.log$`)

// open starts the log of check name. Its file is new, and only the newest keep logs stay. A log whose
// file cannot be written still finds the lines that name a failure.
func (l *checkLogs) open(name string) *checkLog {
	c := &checkLog{scan: &failureScan{}}
	var sink io.Writer = c.scan
	if c.err = l.err; c.err == nil {
		var f logFile
		if f, c.path, c.err = l.create(name); c.err == nil {
			c.file = newBoundedLog(f, l.max)
			sink = io.MultiWriter(c.file, c.scan) // neither returns an error
			l.prune(c.path)
		}
	}
	c.redact = &redactWriter{w: sink}
	return c
}

func (l *checkLogs) create(name string) (logFile, string, error) {
	open := l.openFile
	if open == nil {
		open = openLogFile
	}
	safe := []byte(name)
	for i, b := range safe {
		if (b < 'a' || b > 'z') && (b < '0' || b > '9') && b != '.' && b != '_' && b != '-' {
			safe[i] = '-'
		}
	}
	if len(safe) > 64 {
		safe = safe[:64]
	}
	at := l.now().UTC()
	for range 1000 {
		p := filepath.Join(l.dir, at.Format("20060102T150405.000000000")+"Z-"+string(safe)+".log")
		f, err := open(p)
		if errors.Is(err, fs.ErrExist) {
			at = at.Add(time.Nanosecond)
			continue
		}
		if err != nil {
			// There is no file, so neither the path nor the error names one.
			var pe *fs.PathError
			if errors.As(err, &pe) {
				err = fmt.Errorf("%s: %w", pe.Op, pe.Err)
			}
			return nil, "", err
		}
		return f, p, nil
	}
	return nil, "", errors.New("no free name for the log")
}

// lockedLog is a log file with a lock on it while its check runs, so that no other run of checks in
// the checkout removes it (prune). The system drops the lock of a process that dies.
type lockedLog struct{ *os.File }

// Close gives the lock up itself: a child process being started may hold the file a moment longer.
func (f lockedLog) Close() error {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.File.Close()
}

// openLogFile makes the log file at p, readable only by its owner whatever the umask, and locks it.
// It is fs.ErrExist when the name is taken, or another run was just removing the new file.
func openLogFile(p string) (logFile, error) {
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(p)
		return nil, err
	}
	// Where files cannot be locked, prune cannot lock one either, and removes none.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		_ = f.Close()
		return nil, fs.ErrExist
	}
	mine, err := f.Stat()
	if err == nil {
		var there fs.FileInfo
		if there, err = os.Stat(p); err == nil && os.SameFile(mine, there) {
			return lockedLog{f}, nil
		}
	}
	_ = f.Close()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return nil, fs.ErrExist
}

// removeLog removes the log at p unless a check still writes it.
func removeLog(p string) {
	f, err := os.Open(p)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return
	}
	_ = os.Remove(p)
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// prune removes the oldest logs beyond keep, never current or one that another run still writes, and
// nothing that is not a log.
func (l *checkLogs) prune(current string) {
	ents, err := os.ReadDir(l.dir) // sorted by name: oldest first
	if err != nil {
		return
	}
	logs := make([]string, 0, len(ents))
	for _, e := range ents {
		if e.Type().IsRegular() && checkLogNameRE.MatchString(e.Name()) && filepath.Join(l.dir, e.Name()) != current {
			logs = append(logs, e.Name())
		}
	}
	for _, n := range logs[:max(0, len(logs)-(l.keep-1))] {
		removeLog(filepath.Join(l.dir, n))
	}
}

// checkLog is one check's log: its output, tokens redacted, goes to the file and past the scan for
// the lines that name a failure.
type checkLog struct {
	mu     sync.Mutex
	path   string // "" when no file could be made
	err    error  // why the file is not whole, or was never made
	redact *redactWriter
	file   *boundedLog
	scan   *failureScan
	closed bool
}

// Write takes the check's output. It never fails, so the check's own run does not stop for its log.
func (c *checkLog) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		_, _ = c.redact.Write(p)
	}
	return len(p), nil
}

// Close ends the log, and is why its file is not whole, nil when it is.
func (c *checkLog) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return c.err
	}
	c.closed = true
	c.redact.Close()
	c.scan.Close()
	if c.file != nil {
		if err := c.file.Close(); err != nil && c.err == nil {
			c.err = err
		}
	}
	return c.err
}

// leftOut is how many bytes the log left out between its start and its end, to stay in its limit.
func (c *checkLog) leftOut() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.file == nil {
		return 0
	}
	return c.file.cut
}

// failure is the lines of the output that name a failure, "" when there are none.
func (c *checkLog) failure() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scan.summary()
}

// redactWriter passes what is written to w with run and gateway tokens redacted (Redact), also a
// token split over two writes: it holds back the end of what it has until no token can go on from
// there.
type redactWriter struct {
	w       io.Writer
	pend    []byte
	swallow bool // what went out last ended in a token: what goes on from it is the token's too
}

const (
	redactHold     = 64 << 10 // the most it holds back, but for one unbroken run of token characters
	tokenMinLength = 24       // "irt_" and 20 more: the shortest token tokenRE matches
)

var redactedToken = []byte("${1}_…")

func tokenByte(b byte) bool {
	return b == '_' || b == '-' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func (r *redactWriter) Write(p []byte) (int, error) {
	n := len(p)
	before := len(r.pend) // what it holds has no newline
	r.pend = append(r.pend, p...)
	// A token has no newline: one ends by the end of each line.
	if i := bytes.LastIndexByte(p, '\n'); i >= 0 {
		i += before
		r.emit(r.pend[:i+1])
		r.pend = append(r.pend[:0], r.pend[i+1:]...)
	}
	if len(r.pend) <= redactHold {
		return n, nil
	}
	// Nor does a token go on past a byte that is in none.
	j := len(r.pend)
	for j > 0 && tokenByte(r.pend[j-1]) {
		j--
	}
	if j > 0 {
		r.emit(r.pend[:j])
		r.pend = append(r.pend[:0], r.pend[j:]...)
	}
	if len(r.pend) <= redactHold {
		return n, nil
	}
	// One unbroken run of token characters: a token in it runs to its end, and goes on with what
	// follows; with none, one can only start in its last bytes.
	if tokenRE.Match(r.pend) {
		r.emit(r.pend)
		r.pend, r.swallow = r.pend[:0], true
		return n, nil
	}
	k := len(r.pend) - (tokenMinLength - 1)
	r.emit(r.pend[:k])
	r.pend = append(r.pend[:0], r.pend[k:]...)
	return n, nil
}

// Close lets out what is held back.
func (r *redactWriter) Close() {
	r.emit(r.pend)
	r.pend = nil
}

func (r *redactWriter) emit(b []byte) {
	if r.swallow {
		i := 0
		for i < len(b) && tokenByte(b[i]) {
			i++
		}
		if b = b[i:]; len(b) == 0 {
			return
		}
		r.swallow = false
	}
	_, _ = r.w.Write(tokenRE.ReplaceAll(b, redactedToken))
}

// boundedLog writes a log file of at most max bytes: once it is full it keeps the first quarter, a
// line that says how much is left out, and the latest of the rest, which it moves up in the file as
// more comes. Everything it has is in the file as it goes. A write that fails (a full disk) stops it,
// and Close says why.
type boundedLog struct {
	f    logFile
	max  int64
	head int64 // the bytes kept from the start
	size int64
	cut  int64 // the bytes left out after the head
	err  error
}

// logFile is what boundedLog writes: an *os.File, or a test's.
type logFile interface {
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
	Close() error
}

func newBoundedLog(f logFile, limit int64) *boundedLog {
	limit = max(limit, 16*int64(len(cutMarker(0))))
	return &boundedLog{f: f, max: limit, head: limit / 4}
}

// cutMarker is the line between the head and the tail; its length does not change with n.
func cutMarker(n int64) string {
	return fmt.Sprintf("\n\n[… %15d bytes left out here: the log keeps its start and its end …]\n\n", n)
}

func (b *boundedLog) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && b.err == nil {
		room := b.max - b.size
		if room == 0 {
			b.compact()
			continue
		}
		chunk := p[:min(int64(len(p)), room)]
		if _, err := b.f.WriteAt(chunk, b.size); err != nil {
			b.err = err
			break
		}
		b.size += int64(len(chunk))
		p = p[len(chunk):]
	}
	return n, nil
}

// compact moves the latest half of the tail up to just after the marker, and leaves out the rest.
func (b *boundedLog) compact() {
	at := b.head + int64(len(cutMarker(0))) // where the tail starts
	keep := (b.max - at) / 2
	from := b.size - keep
	if b.cut == 0 {
		b.cut = from - b.head // the first time, what the marker now covers is left out too
	} else {
		b.cut += from - at
	}
	if _, err := b.f.WriteAt([]byte(cutMarker(b.cut)), b.head); err != nil {
		b.err = err
		return
	}
	buf := make([]byte, 64<<10)
	for off := int64(0); off < keep; {
		n, err := b.f.ReadAt(buf[:min(int64(len(buf)), keep-off)], from+off)
		if n > 0 {
			if _, werr := b.f.WriteAt(buf[:n], at+off); werr != nil {
				b.err = werr
				return
			}
			off += int64(n)
		}
		if err != nil && (off < keep || !errors.Is(err, io.EOF)) {
			b.err = err
			return
		}
	}
	if err := b.f.Truncate(at + keep); err != nil {
		b.err = err
		return
	}
	b.size = at + keep
}

func (b *boundedLog) Close() error {
	if err := b.f.Close(); err != nil && b.err == nil {
		b.err = err
	}
	return b.err
}

// failureScan reads output line by line for the lines that name a failure: Go's (a failed test with
// what it said, a package that failed, a panic, a data race, a build error), the files gofmt wants,
// make's own errors, and a check's stop. A Docker build's lines are read without the step and the time
// before each, and each of its steps by itself: their lines come mixed.
type failureScan struct {
	line  []byte
	steps map[string]*stepScan // by the step's "#<number>", "" for lines of none
	lines []scanLine
	named int // lines that name a failure, beside the stop
	more  int // such lines left out
}

// scanLine is a line kept, and the step it is of.
type scanLine struct{ step, text string }

// stepScan is where the scan is in the lines of one step.
type stepScan struct {
	recent  []string // the last lines not kept, for what comes before "gofmt needed" or make's error
	context int      // lines after the last one that go with it
	indent  bool
	build   bool // the last one heads a package's build errors
	said    bool // in what a failed test said, which may go on past context
}

var (
	// What a Docker build (BuildKit) puts before a line of a step: "#14 101.2 ", or "#14 " alone.
	dockerStepRE = regexp.MustCompile(`^(#\d{1,4})(?: (\d+\.\d+))?(?: |$)`)
	failureRE    = regexp.MustCompile(`^(FAIL\s+\S|(vet: )?\S+\.go:\d+(:\d+)?: |gofmt needed$|` +
		`package \S+ is not in (std|GOROOT)|(go: )?(cannot find package |cannot find module providing package |no required module provides package ))`)
	makeErrorRE = regexp.MustCompile(`^make(\[\d+\])?: \*\*\* .*Error`)
	// The package go build or go vet heads its errors with. Other tools print such a line too, so it
	// names a failure only when a compiler's or linker's error comes with it (buildErrorRE).
	buildHeadRE  = regexp.MustCompile(`^# (\S+|\[\S+\])( \[\S+\])?$`)
	buildErrorRE = regexp.MustCompile(`^((\S*/)?link: |(\S*/)?ld(\.\w+)?: |(\S*/)?(clang|gcc|cc|collect2|cgo|asm|compile|vet): |\S+\.\w+:\d+(:\d+)?: |` +
		`\S+: relocation target \S+ not defined|function main is undeclared|.*undefined reference to )`)
	// The error a script's traceback ends in, which a test that runs one (a browser check, say) prints.
	testErrorRE  = regexp.MustCompile(`^([A-Za-z_]\w*\.)*[A-Za-z_]*(Error|Exception)(:|$)`)
	failureAnyRE = regexp.MustCompile(`^(--- FAIL|panic: |fatal error: |WARNING: DATA RACE)`)
	contextEndRE = regexp.MustCompile(`^(ok\s|FAIL|PASS|---|===|\?\s)`)
)

const (
	scanLineMax  = 4 << 10
	scanRecent   = 10
	contextLines = 4
	// A line that goes with one before is kept only while this many are, so later failures fit.
	contextRoom = failureLines - 8
)

func (s *failureScan) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if room := scanLineMax - len(s.line); room > 0 {
			s.line = append(s.line, chunk[:min(room, len(chunk))]...)
		}
		if i < 0 {
			break
		}
		s.endLine()
		p = p[i+1:]
	}
	return n, nil
}

// Close reads the last line, when the output does not end in a newline.
func (s *failureScan) Close() {
	if len(s.line) > 0 {
		s.endLine()
	}
}

func (s *failureScan) endLine() {
	step, timed, line := dockerStep(strings.TrimRight(string(s.line), " \t\r"))
	s.line = s.line[:0]
	if i := strings.LastIndexByte(line, '\r'); i >= 0 { // a line redrawn in place: its last state
		line = line[i+1:]
		if again, at, rest := dockerStep(line); again != "" {
			step, timed, line = again, at, rest
		}
	}
	if step != "" && !timed && (line == "..." || strings.HasPrefix(line, "[") || strings.HasPrefix(line, "WARN:")) {
		return // Docker's own line: a warning, or where it turns from a step or back to it
	}
	st := s.steps[step]
	if st == nil {
		if s.steps == nil {
			s.steps = map[string]*stepScan{}
		}
		st = &stepScan{}
		s.steps[step] = st
	}
	trimmed := strings.TrimLeft(line, " \t")
	kept := len(s.lines)
	head, said := st.build, st.said
	st.build, st.said = false, false
	switch {
	case failureAnyRE.MatchString(trimmed) || failureRE.MatchString(line):
		if line == "gofmt needed" {
			// gofmt -l lists the files first.
			i := len(st.recent)
			for i > 0 && strings.HasSuffix(st.recent[i-1], ".go") {
				i--
			}
			for _, f := range st.recent[i:] {
				s.add(step, f, true)
			}
		}
		s.add(step, line, true)
		st.context, st.indent = 0, false
		switch {
		case strings.HasPrefix(trimmed, "--- FAIL"):
			st.context, st.indent, st.said = contextLines, true, true // what the test said, indented below it
		case failureAnyRE.MatchString(trimmed):
			st.context = contextLines
		}
	case makeErrorRE.MatchString(line):
		if s.named == 0 {
			// Nothing known names the failure (another tool's, say): what came just before may.
			for _, l := range st.recent {
				if l != "" {
					s.add(step, l, false)
				}
			}
		}
		s.add(step, line, true)
		st.context = 0
	case buildHeadRE.MatchString(line):
		if len(s.lines) < contextRoom {
			s.add(step, line, false)
		}
		st.context, st.indent, st.build = contextLines, false, true
	case strings.HasPrefix(line, "[stopped after "):
		s.add(step, line, false)
		st.context = 0
	case st.context > 0:
		st.said = said && (trimmed == "" || trimmed != line)
		if trimmed == "" {
			st.build = head
			break
		}
		if contextEndRE.MatchString(trimmed) || (st.indent && trimmed == line) {
			st.context = 0
			break
		}
		st.context--
		st.build = head
		if head && buildErrorRE.MatchString(trimmed) {
			s.add(step, line, true)
		} else if len(s.lines) < contextRoom {
			s.add(step, line, false)
		}
	case said && (trimmed == "" || trimmed != line):
		st.said = true
		if testErrorRE.MatchString(trimmed) && len(s.lines) < contextRoom {
			s.add(step, line, false)
		}
	}
	if len(s.lines) > kept {
		st.recent = st.recent[:0]
	} else if st.recent = append(st.recent, line); len(st.recent) > scanRecent {
		st.recent = st.recent[1:]
	}
}

// dockerStep takes the step and the time a Docker build puts before a line off it. step is "" when it
// has none.
func dockerStep(line string) (step string, timed bool, rest string) {
	m := dockerStepRE.FindStringSubmatchIndex(line)
	if m == nil {
		return "", false, line
	}
	return line[m[2]:m[3]], m[4] >= 0, line[m[1]:]
}

// add keeps a line. One of a Docker build's step goes after the last one kept of that step.
func (s *failureScan) add(step, line string, names bool) {
	if names {
		s.named++
	}
	if len(s.lines) >= failureLines-1 { // the last line says how many more there are
		s.more++
		return
	}
	if len(line) > failureLineMax {
		line = strings.ToValidUTF8(line[:failureLineMax], "") + "…"
	}
	at := len(s.lines)
	if step != "" {
		for i := at; i > 0; i-- {
			if s.lines[i-1].step == step {
				at = i
				break
			}
		}
	}
	s.lines = slices.Insert(s.lines, at, scanLine{step, line})
}

// summary is the lines found, "" when none of them names a failure.
func (s *failureScan) summary() string {
	if s.named == 0 {
		return ""
	}
	texts := make([]string, 0, len(s.lines))
	for _, l := range s.lines {
		texts = append(texts, l.text)
	}
	out := strings.Join(texts, "\n")
	if s.more > 0 {
		out += fmt.Sprintf("\n[… %d more such lines]", s.more)
	}
	return out
}
