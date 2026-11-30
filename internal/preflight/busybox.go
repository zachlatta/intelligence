package preflight

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// The busybox check.
//
// The Docker image's test stage runs `go test ./...` on Alpine, where sha256sum, sed, grep, tar,
// find and the rest are BusyBox's, not GNU's. CI on a GNU host passes a script that uses a
// GNU-only option, and the image build then fails, so nothing deploys. This check reads the lines
// a branch adds to shell scripts that a Go test names, and flags each option BusyBox rejects
// (busyboxMissing, measured against both), with the portable form.

// testStageCommand reproduces the image build's test stage anywhere Docker runs.
const testStageCommand = "docker build --target test ."

// gnuOnlyMarker on a line says it never runs under a test (it runs on a GNU host only).
var gnuOnlyMarker = regexp.MustCompile(`#\s*gnu-only\b`)

func checkBusyBox(g gitRunner, o Options, mergeBase string, changed []string) (Result, error) {
	res := Result{Check: CheckBusyBox}
	scripts := map[string]string{}
	var names []string
	for _, p := range changed {
		data, err := os.ReadFile(filepath.Join(o.Root, filepath.FromSlash(p)))
		if err != nil || bytes.IndexByte(data, 0) >= 0 || !isShellScript(p, data) {
			continue // deleted, a directory link, binary, or not a shell script
		}
		scripts[p] = string(data)
		names = append(names, p)
	}
	if len(names) == 0 {
		res.Status, res.Note = Skip, "no shell script changed"
		return res, nil
	}
	tests, err := testSources(g, o)
	if err != nil {
		return res, err
	}
	under := scriptsUnderTest(names, tests)
	if len(under) == 0 {
		res.Status, res.Note = Skip, fmt.Sprintf("%d shell script%s changed; no Go test names one", len(names), plural(len(names)))
		return res, nil
	}
	untracked, err := g.untracked()
	if err != nil {
		return res, err
	}
	isNew := map[string]bool{}
	for _, p := range untracked {
		isNew[p] = true
	}
	var checked []string
	for _, p := range names {
		test, ok := under[p]
		if !ok {
			continue
		}
		checked = append(checked, p)
		added := map[int]bool{}
		if isNew[p] {
			for i := range strings.Count(scripts[p], "\n") + 1 {
				added[i+1] = true
			}
		} else {
			patch, err := g.run(append(append([]string{"diff"}, patchFlags...), mergeBase, "--", p)...)
			if err != nil {
				return res, err
			}
			for _, l := range parsePatch(patch) {
				added[l.line] = true
			}
		}
		for _, f := range scanScript(scripts[p]) {
			if !f.within(added) {
				continue
			}
			res.Problems = append(res.Problems, Problem{Check: CheckBusyBox, Where: fmt.Sprintf("%s:%d", p, f.line),
				Reason: fmt.Sprintf("`%s`: %s. The Docker image's test stage runs the tests on Alpine, "+
					"whose %s is BusyBox's, and %s runs this script, so the image build fails and nothing deploys, "+
					"though CI on GNU tools passes", f.what, f.why, f.cmd, test),
				Fix: f.fix + " Check it in the test stage with `" + testStageCommand + "`. If the line never runs under a test " +
					"(it runs on a GNU host only), end it with `# gnu-only: <where it runs>`."})
		}
	}
	res.Note = "the lines the branch adds to " + strings.Join(checked, ", ")
	return finish(res), nil
}

// testSources reads every Go test file in the repository, tracked or not, by path.
func testSources(g gitRunner, o Options) (map[string]string, error) {
	out, err := g.run("ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*_test.go")
	if err != nil {
		return nil, err
	}
	tests := map[string]string{}
	for _, p := range splitZ(out) {
		b, err := os.ReadFile(filepath.Join(o.Root, filepath.FromSlash(p)))
		if errors.Is(err, os.ErrNotExist) {
			continue // deleted in the working tree
		} else if err != nil {
			return nil, err
		}
		tests[p] = string(b)
	}
	return tests, nil
}

var goStringLiteral = regexp.MustCompile("\"((?:[^\"\\\\\\n]|\\\\.)*)\"|`([^`]*)`")

// scriptsUnderTest maps each script that a Go test names to the first such test: a string literal
// in the test that is the script's path relative to the test's directory ("./upload",
// "install/devbox-install", "../../scripts/x") or to the repository's top level.
func scriptsUnderTest(scripts []string, tests map[string]string) map[string]string {
	want := map[string]bool{}
	for _, s := range scripts {
		want[s] = true
	}
	files := make([]string, 0, len(tests))
	for f := range tests {
		files = append(files, f)
	}
	sort.Strings(files)
	under := map[string]string{}
	for _, f := range files {
		dir := path.Dir(f)
		for _, m := range goStringLiteral.FindAllStringSubmatch(tests[f], -1) {
			lit := m[1] + m[2]
			if lit == "" || strings.ContainsAny(lit, " \n\t") {
				continue
			}
			for _, p := range []string{path.Join(dir, lit), path.Clean(lit)} {
				if want[p] && under[p] == "" {
					under[p] = f
				}
			}
		}
	}
	return under
}

var shells = map[string]bool{"sh": true, "bash": true, "dash": true, "ash": true, "ksh": true, "mksh": true}

// isShellScript reports whether a file is a POSIX-family shell script: by its .sh or .bash name,
// or by a #! line naming sh, bash, dash, ash or ksh (directly or through env).
func isShellScript(p string, data []byte) bool {
	switch path.Ext(p) {
	case ".sh", ".bash":
		return true
	}
	first, _, _ := bytes.Cut(data, []byte("\n"))
	rest, ok := bytes.CutPrefix(first, []byte("#!"))
	if !ok {
		return false
	}
	fields := strings.Fields(string(rest))
	if len(fields) == 0 {
		return false
	}
	interp := path.Base(fields[0])
	if interp == "env" {
		interp = ""
		for _, f := range fields[1:] {
			if !strings.HasPrefix(f, "-") && !strings.Contains(f, "=") {
				interp = path.Base(f)
				break
			}
		}
	}
	return shells[interp]
}

// A shellFinding is one GNU-only use in a script: what to show, the command and option, the
// fix, and the lines of the (possibly continued) command it is on.
type shellFinding struct {
	what, why, cmd, fix string
	line, last          int
}

func (f shellFinding) within(lines map[int]bool) bool {
	for l := f.line; l <= f.last; l++ {
		if lines[l] {
			return true
		}
	}
	return false
}

var heredocStart = regexp.MustCompile(`(?:^|[^<])<<(-?)\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?`)

// scanScript scans a shell script's commands, joining continued lines and skipping comments,
// here-document bodies and lines marked gnu-only.
func scanScript(script string) []shellFinding {
	var out []shellFinding
	lines := strings.Split(script, "\n")
	var heredoc []string // terminators still to come, in order
	for i := 0; i < len(lines); i++ {
		if len(heredoc) > 0 {
			if strings.TrimLeft(lines[i], "\t") == heredoc[0] {
				heredoc = heredoc[1:]
			}
			continue
		}
		start := i
		logical := lines[i]
		for strings.HasSuffix(logical, "\\") && i+1 < len(lines) {
			i++
			logical = strings.TrimSuffix(logical, "\\") + " " + lines[i]
		}
		for _, m := range heredocStart.FindAllStringSubmatch(logical, -1) {
			heredoc = append(heredoc, m[2])
		}
		if gnuOnlyMarker.MatchString(logical) {
			continue
		}
		for _, f := range scanShell(logical) {
			f.line, f.last = start+1, i+1
			out = append(out, f)
		}
	}
	return out
}

// scanShell scans one shell command line for options BusyBox rejects.
func scanShell(line string) []shellFinding {
	var out []shellFinding
	for _, seg := range shellSegments(line) {
		out = append(out, scanCommand(seg)...)
	}
	return out
}

// shellKeywords and wrappers come before a command without being it.
var shellKeywords = map[string]bool{"if": true, "then": true, "else": true, "elif": true, "do": true, "while": true,
	"until": true, "!": true, "time": true, "sudo": true, "command": true, "exec": true, "nohup": true, "builtin": true}

// wrappers run the command that follows their own options.
var wrappers = map[string]bool{"xargs": true, "env": true, "timeout": true, "nice": true, "stdbuf": true}

var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

func scanCommand(words []string) []shellFinding {
	for len(words) > 0 && (shellKeywords[words[0]] || assignment.MatchString(words[0])) {
		words = words[1:]
	}
	if len(words) == 0 {
		return nil
	}
	switch words[0] {
	case "for", "case", "select", "echo", "printf", "log", "die", "[", "test", "local", "export", "readonly":
		return nil // words, not commands
	}
	cmd := path.Base(words[0])
	missing, known := busyboxMissing[cmd]
	var out []shellFinding
	for i := 1; i < len(words); i++ {
		w := words[i]
		if w == "--" {
			break
		}
		if wrappers[cmd] && !strings.HasPrefix(w, "-") {
			if _, ok := busyboxMissing[path.Base(w)]; ok {
				return append(out, scanCommand(words[i:])...)
			}
		}
		if !known || len(w) < 2 || w[0] != '-' {
			continue
		}
		if cmd == "date" && (w == "-d" || w == "--date" || strings.HasPrefix(w, "--date=")) {
			arg, ok := strings.CutPrefix(w, "--date=")
			if !ok && i+1 < len(words) {
				arg = words[i+1]
			}
			if !strings.Contains(arg, "$") && strings.ContainsFunc(arg, func(r rune) bool { return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' }) {
				f := optionFinding(cmd, "-d "+arg, fixDateRelative)
				f.why = "BusyBox date -d reads only absolute times, not " + arg
				out = append(out, f)
			}
			continue
		}
		if cmd == "find" || strings.HasPrefix(w, "--") {
			name, _, _ := strings.Cut(w, "=")
			if short, ok := missing[name]; ok {
				out = append(out, optionFinding(cmd, name, fixFor(cmd, name, short)))
			}
			continue
		}
		letters := w[1:]
		if !allIn(letters, busyboxShort[cmd]+missingShort(missing)) {
			continue // an option with its value attached (-n5, -t,), or not an option
		}
		for _, c := range letters {
			opt := "-" + string(c)
			if _, ok := missing[opt]; ok {
				out = append(out, optionFinding(cmd, opt, fixFor(cmd, opt, "")))
			}
		}
	}
	return out
}

func optionFinding(cmd, opt, fix string) shellFinding {
	return shellFinding{what: cmd + " " + opt, why: fmt.Sprintf("BusyBox %s has no %s", cmd, opt), cmd: cmd, fix: fix}
}

func allIn(s, set string) bool {
	for _, c := range s {
		if !strings.ContainsRune(set, c) {
			return false
		}
	}
	return true
}

func missingShort(missing map[string]string) string {
	var b strings.Builder
	for o := range missing {
		if len(o) == 2 && o[0] == '-' {
			b.WriteByte(o[1])
		}
	}
	return b.String()
}

const fixDateRelative = "BusyBox date reads only absolute times (`@SECONDS`, `YYYY-MM-DD hh:mm:ss`): do the arithmetic in " +
	"seconds, for example `date -d @$(( $(date +%s) - 86400 ))`."

// sumCommands share sha256sum's fixes.
var sumCommands = map[string]bool{"sha256sum": true, "sha1sum": true, "sha512sum": true, "md5sum": true}

// fixes are the portable forms of the GNU options people reach for, by "command option".
var fixes = map[string]string{
	"sum --quiet":                "drop --quiet and send the check's output away: `%s -c FILE >/dev/null` (a mismatch still fails and still prints its error).",
	"sum --status":               "drop --status and send all output away: `%s -c FILE >/dev/null 2>&1`.",
	"sum --ignore-missing":       "check only the files that are there: filter the sum list first (`grep` the names you have) and pipe it to `%s -c -`.",
	"sum --strict":               "drop --strict; check the sum file's format separately if it matters.",
	"sum --tag":                  "use the default output (`SUM  FILE`) and reformat it with awk if you need the BSD form.",
	"grep -P":                    "use -E: write \\d as [0-9] and \\s as [[:space:]]; there are no lookarounds.",
	"grep --perl-regexp":         "use -E: write \\d as [0-9] and \\s as [[:space:]]; there are no lookarounds.",
	"grep --include":             "choose the files with find: `find DIR -name '*.go' -exec grep PATTERN {} +`.",
	"grep --exclude":             "choose the files with find: `find DIR ! -name 'PATTERN' -type f -exec grep PATTERN {} +`.",
	"grep --exclude-dir":         "choose the files with find: `find DIR -path DIR/skip -prune -o -type f -exec grep PATTERN {} +`.",
	"sed -z":                     "turn NULs into newlines first (`tr '\\0' '\\n' | sed ...`), or use awk.",
	"sed --null-data":            "turn NULs into newlines first (`tr '\\0' '\\n' | sed ...`), or use awk.",
	"xargs -d":                   "make the input NUL-separated and use -0: `tr '\\n' '\\0' | xargs -0 ...`.",
	"xargs --delimiter":          "make the input NUL-separated and use -0: `tr '\\n' '\\0' | xargs -0 ...`.",
	"xargs --null":               "use -0.",
	"readlink -e":                "use `readlink -f` (then `[ -e \"$p\" ]` if the file must exist).",
	"readlink -m":                "use `readlink -f`, which resolves what exists.",
	"readlink --canonicalize":    "use `readlink -f`.",
	"find -printf":               "print the paths (`-print` or `-exec stat -c FORMAT {} +`) and format them after.",
	"find -newermt":              "make a reference file with `touch -d 'YYYY-MM-DD hh:mm:ss' REF` and use `-newer REF`.",
	"find -regextype":            "use -name, -path or BusyBox's -regex (basic regular expressions).",
	"find -iregex":               "use -iname or -ipath, or -regex with both cases in the pattern.",
	"find -execdir":              "use -exec with `sh -c 'cd \"${1%/*}\" && ...' sh {} \\;`.",
	"find -ls":                   "use `-exec ls -ld {} +`.",
	"tar --sort":                 "BusyBox tar cannot order or rewrite entries: build reproducible archives where GNU tar runs, and keep the test off that path.",
	"tar --mtime":                "BusyBox tar cannot rewrite entry times: `touch -d @0` the files before archiving them, or keep the test off that path.",
	"tar --owner":                "BusyBox tar cannot rewrite owners: use --numeric-owner, or keep the test off that path.",
	"tar --group":                "BusyBox tar cannot rewrite groups: use --numeric-owner, or keep the test off that path.",
	"tar --zstd":                 "pipe through zstd: `tar -cf - DIR | zstd -o x.tar.zst`, `zstd -dc x.tar.zst | tar -xf -`.",
	"tar -I":                     "pipe through the compressor: `tar -cf - DIR | zstd -o x.tar.zst`, `zstd -dc x.tar.zst | tar -xf -`.",
	"tar --use-compress-program": "pipe through the compressor: `tar -cf - DIR | zstd -o x.tar.zst`, `zstd -dc x.tar.zst | tar -xf -`.",
	"tar --transform":            "lay the files out under the names you want (a temporary directory) before archiving them.",
	"tar --wildcards":            "list the names (`tar -tf`), filter them with grep, and pass them with -T.",
	"date --iso-8601":            "use `date -I` for the date, or a format: `date -u +%Y-%m-%dT%H:%M:%SZ`.",
	"date --rfc-3339":            "use a format: `date -u '+%Y-%m-%d %H:%M:%S+00:00'`.",
	"ln -r":                      "write the relative target yourself: `ln -s ../dir/file link`.",
	"ln --relative":              "write the relative target yourself: `ln -s ../dir/file link`.",
	"sort -R":                    "use `shuf`.",
	"sort --random-sort":         "use `shuf`.",
	"sort --version-sort":        "use -V.",
	"mktemp --suffix":            "make a directory and name the file in it: `d=$(mktemp -d) && f=$d/out.json`.",
	"cp --preserve":              "use -p (mode, owner and times), or -a.",
	"cp --no-preserve":           "copy with plain cp (it does not keep the mode's special bits or the owner) and chmod after.",
	"du --apparent-size":         "use -b (apparent size in bytes).",
	"du --max-depth":             "use -d N.",
	"stat --printf":              "use -c FORMAT (it ends each file's output with a newline).",
	"realpath":                   "BusyBox realpath takes no options: use `readlink -f`, or compute the path in the script.",
	"env -S":                     "write the arguments out on the command line.",
	"timeout --foreground":       "drop --foreground; run the command in the foreground without timeout if it needs the terminal.",
	"seq -f":                     "format the numbers with printf: `for i in $(seq 1 3); do printf '%02d\\n' \"$i\"; done`.",
	"cut --complement":           "select the fields you keep (`cut -f2-`) instead.",
	"cut --output-delimiter":     "replace the delimiter after with tr or sed.",
	"wc --files0-from":           "pass the names as arguments: `xargs -0 wc < list`.",
}

func fixFor(cmd, opt, short string) string {
	if short != "" {
		return fmt.Sprintf("use %s, which GNU and BusyBox %s both take.", short, cmd)
	}
	key := cmd + " " + opt
	if sumCommands[cmd] {
		key = "sum " + opt
	}
	if f, ok := fixes[key]; ok {
		if strings.Contains(f, "%s") {
			return fmt.Sprintf(f, cmd)
		}
		return f
	}
	if f, ok := fixes[cmd]; ok {
		return f
	}
	return fmt.Sprintf("use an option both GNU and BusyBox %s take (`docker run --rm alpine busybox %s --help` lists BusyBox's), "+
		"or do it another way.", cmd, cmd)
}

// shellSegments splits a command line into simple commands: at ; | & ( ) { } and newlines, and
// into the commands inside $( ) and backquotes, also within double quotes. Quoted words are kept
// whole (a quoted string is an argument, not a command), redirections and their targets are
// dropped, and a # that starts a word ends the line.
func shellSegments(line string) [][]string {
	var segs [][]string
	var cur []string
	var word strings.Builder
	inWord, skipNext := false, false
	// modes: 'c' command text, '"' double quotes, '`' a backquoted command; ')' a $( ) command.
	stack := []byte{'c'}
	endWord := func() {
		if inWord {
			if skipNext {
				skipNext = false
			} else {
				cur = append(cur, word.String())
			}
		}
		word.Reset()
		inWord = false
	}
	endSeg := func() {
		endWord()
		if len(cur) > 0 {
			segs = append(segs, cur)
		}
		cur = nil
	}
	// saved holds the outer command's words while a substitution's command is read.
	var saved [][]string
	push := func(mode byte) {
		endWord()
		saved = append(saved, cur)
		cur = nil
		stack = append(stack, mode)
	}
	pop := func() {
		endSeg()
		stack = stack[:len(stack)-1]
		if len(saved) > 0 {
			cur = saved[len(saved)-1]
			saved = saved[:len(saved)-1]
		}
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		mode := stack[len(stack)-1]
		if mode == '"' {
			switch {
			case c == '\\' && i+1 < len(line):
				word.WriteByte(line[i+1])
				i++
			case c == '"':
				stack = stack[:len(stack)-1]
			case c == '$' && i+1 < len(line) && line[i+1] == '(' && !(i+2 < len(line) && line[i+2] == '('):
				i++
				push(')')
			case c == '`':
				push('`')
			default:
				word.WriteByte(c)
				inWord = true
			}
			continue
		}
		switch {
		case c == '\\' && i+1 < len(line):
			word.WriteByte(line[i+1])
			inWord = true
			i++
		case c == '\'':
			j := strings.IndexByte(line[i+1:], '\'')
			if j < 0 {
				j = len(line) - i - 1
			}
			word.WriteString(line[i+1 : i+1+j])
			inWord = true
			i += j + 1
		case c == '"':
			inWord = true
			stack = append(stack, '"')
		case c == '#' && !inWord:
			endSeg()
			for len(stack) > 1 {
				pop()
			}
			return segs
		case c == '$' && i+1 < len(line) && line[i+1] == '(' && !(i+2 < len(line) && line[i+2] == '('):
			i++
			push(')')
		case c == '$' && i+1 < len(line) && line[i+1] == '{':
			j := strings.IndexByte(line[i:], '}')
			if j < 0 {
				j = len(line) - i - 1
			}
			word.WriteString(line[i : i+j+1])
			inWord = true
			i += j
		case c == '`' && mode == '`':
			pop()
		case c == '`':
			push('`')
		case c == ')' && mode == ')':
			pop()
		case c == ' ' || c == '\t':
			endWord()
		case c == '>' || c == '<':
			if inWord && strings.Trim(word.String(), "0123456789") == "" {
				word.Reset()
				inWord = false // a file descriptor: 2>
			}
			endWord()
			for i+1 < len(line) && strings.IndexByte("<>&|-", line[i+1]) >= 0 {
				i++
			}
			if i+1 < len(line) && line[i+1] == '(' {
				continue // process substitution: its command follows
			}
			for i+1 < len(line) && (line[i+1] == ' ' || line[i+1] == '\t') {
				i++
			}
			skipNext = true
		case strings.IndexByte(";|&(){}\n", c) >= 0:
			endSeg()
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	for len(stack) > 1 {
		if stack[len(stack)-1] == '"' {
			stack = stack[:len(stack)-1]
			continue
		}
		pop()
	}
	endSeg()
	return segs
}
