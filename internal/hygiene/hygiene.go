// Package hygiene checks that the repository's files carry nothing private: the repository is
// public, so a private address, tailnet name, home-directory path, personal email or credential
// in any file is published. Its test runs in `make test`, CI and the image build.
package hygiene

import (
	"bytes"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// A Finding is one match of a rule in a file.
type Finding struct {
	Path  string
	Line  int
	Rule  string
	Match string
}

func (f Finding) String() string {
	return fmt.Sprintf("%s:%d: %s: %q", f.Path, f.Line, f.Rule, f.Match)
}

var (
	ipv4 = regexp.MustCompile(`\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}`)
	// private ranges, the tailnet's (CGNAT) included; loopback, 0.0.0.0 and the documentation
	// ranges (192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24) are what tests should use
	private = []netip.Prefix{
		netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, 0, 0}), 8),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 16, 0, 0}), 12),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 168, 0, 0}), 16),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10),
	}
	homeAllowed = map[string]bool{"someone": true, "runner": true, "linuxbrew": true}
	emailOK     = regexp.MustCompile(`(?i)@(example\.(com|org|net)|users\.noreply\.github\.com)$`)

	rules = []struct {
		name string
		re   *regexp.Regexp
		ok   func(match []string) bool // nil: every match is a finding
	}{
		{"private-ip", regexp.MustCompile(`(?i)\bfd7a:115c:a1e0:[0-9a-f:]*`), nil},
		{"tailnet-name", regexp.MustCompile(`(?i)[a-z0-9-]+\.ts\.net\b`), nil},
		{"home-path", regexp.MustCompile(`/(?:home|Users)/([A-Za-z0-9._-]+)`),
			func(m []string) bool { return homeAllowed[m[1]] }},
		{"email", regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}\b`),
			func(m []string) bool { return emailOK.MatchString(m[0]) }},
		{"private-key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`), nil},
		{"token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,}|sk-ant-[A-Za-z0-9_-]{20,}|xox[abpr]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{5,}|(?:irt|igt|isql)_[A-Za-z0-9_-]{43,})`), nil},
	}
)

// Scan reports every rule match in data, line by line. Regexps run only on the lines that hold a
// literal every match of the rule must contain (see candidateLines), so a large file costs a few
// byte searches rather than seven regexp passes; the findings are the same.
func Scan(path string, data []byte) []Finding {
	var out []Finding
	cands := candidateLines(data)
	for _, c := range cands {
		line := string(data[c.start:c.end])
		add := func(rule, match string) { out = append(out, Finding{path, c.line, rule, match}) }
		if c.rules&ipv4Bit != 0 {
			for _, loc := range ipv4.FindAllStringIndex(line, -1) {
				// skip a run of four numbers inside a longer dotted run (a version, an OID)
				if loc[0] > 0 && (line[loc[0]-1] == '.' || isDigit(line[loc[0]-1])) ||
					loc[1] < len(line) && (isDigit(line[loc[1]]) || line[loc[1]] == '.' && loc[1]+1 < len(line) && isDigit(line[loc[1]+1])) {
					continue
				}
				addr, err := netip.ParseAddr(line[loc[0]:loc[1]])
				if err != nil {
					continue
				}
				for _, p := range private {
					if p.Contains(addr) {
						add("private-ip", line[loc[0]:loc[1]])
						break
					}
				}
			}
		}
		for i, r := range rules {
			if c.rules&(1<<(i+1)) == 0 {
				continue
			}
			for _, m := range r.re.FindAllStringSubmatch(line, -1) {
				if r.ok == nil || !r.ok(m) {
					add(r.name, m[0])
				}
			}
		}
	}
	return out
}

// Bit 0 is the ipv4 check; bit i+1 is rules[i].
const ipv4Bit = 1

// triggers holds, per entry of rules, literals of which every match of that rule contains at
// least one. They are case-sensitive: where a rule is (?i), the literal is digits or
// punctuation, which do not fold. The '.'-based checks for ipv4 and tailnet-name are in
// candidateLines.
var triggers = [][]string{
	{":115"},              // private-ip: the tailnet IPv6 prefix
	nil,                   // tailnet-name: ".net", any case (n, e and t have no non-ASCII folds)
	{"/home/", "/Users/"}, // home-path
	{"@"},                 // email
	{"-----BEGIN "},       // private-key
	{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "sk-ant-", "xoxa-", "xoxb-", "xoxp-", "xoxr-", "AKIA", "eyJ", "irt_", "igt_", "isql_"}, // token (irt_, igt_, isql_: Intelligence V2 run, gateway and read-only SQL tokens)
}

const tailnetBit = 1 << 2

type candidate struct {
	line       int // 1-based, as strings.Split(data, "\n") numbers them
	start, end int // the line's bytes, without its newline
	rules      uint8
}

// candidateLines lists, in order, the lines that may hold a match and which checks may match
// there. A line is left out only when it holds none of a check's required literals, so running
// the checks on just these lines finds exactly what running them on every line finds.
func candidateLines(data []byte) []candidate {
	type hit struct {
		off  int
		rule uint8
	}
	var hits []hit
	for i, lits := range triggers {
		for _, lit := range lits {
			for off := 0; ; {
				j := bytes.Index(data[off:], []byte(lit))
				if j < 0 {
					break
				}
				hits = append(hits, hit{off + j, 1 << (i + 1)})
				off += j + 1
			}
		}
	}
	// every ipv4 match holds digit '.' digit; every tailnet-name match holds ".net" in any case
	for off := 0; ; {
		j := bytes.IndexByte(data[off:], '.')
		if j < 0 {
			break
		}
		p := off + j
		if p > 0 && p+1 < len(data) && isDigit(data[p-1]) && isDigit(data[p+1]) {
			hits = append(hits, hit{p, ipv4Bit})
		}
		if p+3 < len(data) && data[p+1]|0x20 == 'n' && data[p+2]|0x20 == 'e' && data[p+3]|0x20 == 't' {
			hits = append(hits, hit{p, tailnetBit})
		}
		off = p + 1
	}
	if len(hits) == 0 {
		return nil
	}
	sort.Slice(hits, func(a, b int) bool { return hits[a].off < hits[b].off })
	var out []candidate
	line, pos := 1, 0 // pos: offset up to which newlines are counted into line
	for _, h := range hits {
		if n := len(out); n > 0 && h.off < out[n-1].end {
			out[n-1].rules |= h.rule // a literal can end past a line's end only if it spans '\n', which none do
			continue
		}
		line += bytes.Count(data[pos:h.off], []byte{'\n'})
		pos = h.off
		start := bytes.LastIndexByte(data[:h.off], '\n') + 1
		end := len(data)
		if k := bytes.IndexByte(data[h.off:], '\n'); k >= 0 {
			end = h.off + k
		}
		out = append(out, candidate{line, start, end, h.rule})
	}
	return out
}

func isDigit(b byte) bool { return '0' <= b && b <= '9' }

// outputDirs are top-level folders agents keep their output in; dataExt are data files. Neither
// belongs in a public repository: reports, metrics and exports would be published.
var (
	outputDirs = map[string]bool{"work": true, "scratch": true, ".factory-scratch": true, ".factory-evidence": true}
	dataExt    = map[string]bool{".csv": true, ".tsv": true, ".xlsx": true, ".xls": true, ".parquet": true,
		".duckdb": true, ".sqlite": true, ".sqlite3": true, ".jsonl": true, ".ndjson": true}
)

// TrackedOutput lists the files git tracks under root that are agent output (work/, scratch/,
// .factory-scratch/, .factory-evidence/) or data files (CSV, spreadsheets, Parquet, DuckDB,
// SQLite, JSON Lines), sorted. Ignored, untracked files there are fine: they are never pushed.
func TrackedOutput(root string) ([]string, error) {
	out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	return outputPaths(strings.Split(string(out), "\x00")), nil
}

// OutgoingOutput lists the agent output and data files that any commit in base..HEAD adds, merge
// commits included, sorted
// and once each. A file added and deleted again before a push is still in the pushed history, so
// the final tree alone (TrackedOutput) does not show it.
func OutgoingOutput(root, base string) ([]string, error) {
	// -m: merge commits' diffs too (against each parent); git log leaves them out by default.
	out, err := exec.Command("git", "-C", root, "log", "-m", "--no-renames", "--diff-filter=A", "--name-only",
		"--format=", "-z", base+"..HEAD").Output()
	if err != nil {
		return nil, fmt.Errorf("git log %s..HEAD: %w", base, err)
	}
	return outputPaths(strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 || r == '\n' })), nil
}

// outputPaths keeps the paths that are agent output or data files, sorted and once each.
func outputPaths(paths []string) []string {
	seen := map[string]bool{}
	var found []string
	for _, p := range paths {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		if IsOutput(p) {
			found = append(found, p)
		}
	}
	sort.Strings(found)
	return found
}

// IsOutput reports whether the repository path p (slash-separated, from the root) is agent output
// (under work/, scratch/, .factory-scratch/ or .factory-evidence/) or a data file.
func IsOutput(p string) bool {
	first, _, _ := strings.Cut(p, "/")
	return (outputDirs[first] && first != p) || dataExt[strings.ToLower(path.Ext(p))]
}

// skipped holds directories that are not part of the repository's contents: git's own, the
// git-ignored scratch and work directories (TrackedOutput checks nothing in them is tracked), and
// the git-ignored node_modules that `make typecheck` installs (third-party files, not ours).
var skipped = map[string]bool{".git": true, ".factory-scratch": true, "work": true, "node_modules": true}

// ScanTree scans every text file under root, except skipped directories and the built binary.
// Files are read and scanned on every CPU; findings come back in walk order.
func ScanTree(root string) ([]Finding, error) {
	var paths, rels []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if p != root && skipped[d.Name()] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil // a worktree's .git file
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() || rel == "intelligence" {
			return nil
		}
		paths, rels = append(paths, p), append(rels, rel)
		return nil
	})
	found := make([][]Finding, len(paths))
	errs := make([]error, len(paths))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), len(paths)) {
		wg.Go(func() {
			for i := range next {
				data, err := os.ReadFile(paths[i])
				if err != nil {
					errs[i] = err
					continue
				}
				if bytes.IndexByte(data, 0) >= 0 { // binary
					continue
				}
				found[i] = Scan(rels[i], data)
			}
		})
	}
	for i := range paths {
		next <- i
	}
	close(next)
	wg.Wait()
	var out []Finding
	for i := range paths {
		if errs[i] != nil {
			return out, errs[i] // as the walk would have: findings before the failing file
		}
		out = append(out, found[i]...)
	}
	return out, err
}
