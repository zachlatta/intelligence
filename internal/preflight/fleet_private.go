package preflight

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Files the Intelligence host client writes in ~/.config/intelligence from what the server sends
// (internal/hostclient keeps the same names; a test checks). Nothing here is a committed list: each
// file is the account's own data, rewritten while the host is connected.
const (
	// FleetHostsFile holds the account's hosts: fleet names and machine hostnames.
	FleetHostsFile = "fleet-hosts"
	// PrivateReposFile holds the private repositories (owner/name) the account's hosts report.
	PrivateReposFile = "private-repos"
	// RecentIDsFile holds the account's recent runs, proposals and sessions, a "<kind> <id>" a line.
	RecentIDsFile = "recent-ids"
	// SecretNamesFile holds the names in the account's secret catalog (a --secret ask's, a secret
	// slot's, a broker entry's such as group/NAME), never a value.
	SecretNamesFile = "secret-names"
	// PrivateStringsFile is a person's own private strings, which nothing writes.
	PrivateStringsFile = "private-strings"
)

// LoadPrivate fills o's private strings: this host's name and the account's hosts, the private
// repositories, recent ids and secret names the host client keeps in ~/.config/intelligence, and
// the lines of the file PREFLIGHT_PRIVATE_STRINGS names (default
// ~/.config/intelligence/private-strings).
// Host names too short or too generic to be anyone's in particular are skipped (distinctive).
func (o *Options) LoadPrivate(getenv func(string) string, hostname func() (string, error)) {
	if h, err := hostname(); err == nil {
		h, _, _ = strings.Cut(strings.ToLower(h), ".")
		if distinctive(h) {
			o.Hosts = append(o.Hosts, h)
		}
	}
	dir := ConfigDir(getenv)
	for _, h := range ReadLines(filepath.Join(dir, FleetHostsFile)) {
		if distinctive(h) && !containsFold(o.Hosts, h) {
			o.Hosts = append(o.Hosts, h)
		}
	}
	o.Repos = append(o.Repos, ReadLines(filepath.Join(dir, PrivateReposFile))...)
	o.IDs = append(o.IDs, ReadLines(filepath.Join(dir, RecentIDsFile))...)
	o.Secrets = append(o.Secrets, ReadLines(filepath.Join(dir, SecretNamesFile))...)
	file := getenv("PREFLIGHT_PRIVATE_STRINGS")
	if file == "" {
		file = filepath.Join(dir, PrivateStringsFile)
	}
	// a person's own strings are kept as written: they chose them
	o.Private = append(o.Private, ReadLines(file)...)
}

// ConfigDir is ~/.config/intelligence, where the host client keeps the files above.
func ConfigDir(getenv func(string) string) string {
	return filepath.Join(getenv("HOME"), ".config", "intelligence")
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// genericNames are machines' default hostnames: no one's in particular.
var genericNames = map[string]bool{"localhost": true, "ubuntu": true, "debian": true, "raspberrypi": true}

// distinctive reports whether a host or repository name is worth flagging: one too short or too
// generic to be anyone's in particular would flag ordinary words in every commit.
func distinctive(h string) bool {
	return len(h) >= 4 && !genericNames[strings.ToLower(h)]
}

// stemMin is the shortest hyphenated host's first label refused: fleet names are often short
// (fox of fox-dev), and the hyphen already marks the label as a name.
const stemMin = 3

// distinctiveStem reports whether a hyphenated host's first label is worth flagging.
func distinctiveStem(stem string) bool {
	return len(stem) >= stemMin && !genericNames[strings.ToLower(stem)]
}

// ReadLines are file's lines but blank ones and # comments; nothing for a file that is not there.
func ReadLines(file string) []string {
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

// scanner finds what must not be published in one line of text.
type scanner struct {
	hygiene bool
	private []string // a person's own: private-string
	hosts   []string // private-host
	stems   []string // a hyphenated host's first label, as a word or a prefix (stem-x): private-host
	repos   []string // owner/name and name: private-repo
	refs    []string // a published private repository name, refused only as a reference (refFindings): private-repo
	secrets []string // secret catalog names: secret-name
	ids     map[string][]recentID
	since   time.Time // a date and time after since (and before until) is a production timestamp
	until   time.Time
}

type recentID struct{ kind, hex string }

// idMin is the shortest id prefix flagged: 8 hex digits, as ids are usually shortened.
const idMin = 8

// productionWindow is how far back a date and time in a message or comment reads as copied from
// production rather than made up for a test.
const productionWindow = 30 * 24 * time.Hour

// Older secret-names files include GitHub addresses from the broker's audit log.
// Match only the form secretbroker.normalizeRepo writes. Private owner/name
// pairs are checked independently through the private repositories list.
var githubRepo = regexp.MustCompile(`^github\.com/[a-z0-9][a-z0-9-]{0,38}/[a-z0-9._-]{1,100}$`)

func brokerRepo(n string) bool {
	return githubRepo.MatchString(n) && !strings.HasSuffix(n, "/.") && !strings.HasSuffix(n, "/..") && !strings.HasSuffix(n, ".git")
}

// scanner is what o says must not be published. A word that tree (the public repository as
// published: the base, or HEAD for a hook; "" for none) already holds is an ordinary word there, or
// a public repository sharing a private fork's name, that every edit of a line holding it would
// otherwise trip, so it is left out: a hyphenated host's first label (quokka of quokka-dev), a bare
// secret name, and a private repository's bare name, which is still refused where it is used as a
// reference to the repository (refFindings). A private repository's owner/name, a host's whole
// name and a group/NAME secret name are always in.
func (o Options) scanner(g gitRunner, tree string) scanner {
	s := scanner{hygiene: !o.NoHygiene, private: o.Private, hosts: o.Hosts, ids: map[string][]recentID{}}
	for _, h := range o.Hosts {
		stem, _, ok := strings.Cut(strings.ToLower(strings.TrimSpace(h)), "-")
		if ok && distinctiveStem(stem) && !containsFold(o.Hosts, stem) && !containsFold(s.stems, stem) && !published(g, tree, stem) {
			s.stems = append(s.stems, stem)
		}
	}
	for _, r := range o.Repos {
		r = strings.ToLower(strings.TrimSpace(r))
		if r == "" {
			continue
		}
		s.repos = append(s.repos, r)
		if _, name, ok := strings.Cut(r, "/"); ok && distinctive(name) {
			if published(g, tree, name) {
				s.refs = append(s.refs, name)
			} else {
				s.repos = append(s.repos, name)
			}
		}
	}
	for _, n := range o.Secrets {
		n = strings.TrimSpace(n)
		// a name with spaces ("Stripe key") is prose, not a catalog entry's name
		if n == "" || strings.ContainsAny(n, " \t") || brokerRepo(n) || containsFold(s.secrets, n) {
			continue
		}
		if group, name, ok := strings.Cut(n, "/"); ok && group != "" && name != "" || distinctive(n) && !published(g, tree, n) {
			s.secrets = append(s.secrets, n)
		}
	}
	for _, line := range o.IDs {
		kind, id, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			kind, id = "run", kind
		}
		hex := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(id), "-", ""))
		if len(hex) < idMin || !isHex(hex) {
			continue
		}
		s.ids[hex[:idMin]] = append(s.ids[hex[:idMin]], recentID{kind: kind, hex: hex})
	}
	if o.Now != nil {
		now := o.Now()
		s.since, s.until = now.Add(-productionWindow), now.Add(24*time.Hour)
	}
	return s
}

// published reports whether tree already holds word, as a whole word in any case, in a text file:
// a short word turns up by chance in an image's compressed bytes (-I skips binary files).
func published(g gitRunner, tree, word string) bool {
	if tree == "" {
		return false
	}
	_, err := g.run("grep", "-q", "-I", "-w", "-i", "-F", "-e", word, tree, "--")
	return err == nil
}

// mergeSubject is git's own subject for a merge: the branches, tag or commit merged, where from,
// and the branch merged into. A workflow branch's name holds its run's id, so the names are git's,
// not the author's.
var mergeSubject = regexp.MustCompile(`^Merge (?:remote-tracking )?(?:branch(?:es)?|tags?|commit) ` +
	`('[^']*'(?:(?:, | and )'[^']*')*)( of \S+)?( into \S+)?\s*$`)

// ownWords is the subject line with the branch names git wrote in a merge subject left out (kept
// as spaces, so positions do not move); any other line is returned as is.
func ownWords(line string) string {
	m := mergeSubject.FindStringSubmatchIndex(line)
	if m == nil {
		return line
	}
	b := []byte(line)
	for _, g := range []int{1, 3} { // the names merged and the branch merged into; " of <where>" stays checked
		if m[2*g] >= 0 {
			for i := m[2*g]; i < m[2*g+1]; i++ {
				b[i] = ' '
			}
		}
	}
	return string(b)
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if !hexByte(s[i]) {
			return false
		}
	}
	return true
}

func hexByte(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F'
}

func alnum(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

// idFindings are the recent ids text names by a prefix of 8 hex digits or more: dashes may be
// kept or dropped (a1b2c3d4-e5f6 or a1b2c3d4e5f6), and a branch or worktree name holding one
// (wf-task-a1b2c3d4e5f6) counts. A hex word only starting with an id's prefix (a commit hash) does not.
func (sc scanner) idFindings(text string) []finding {
	if len(sc.ids) == 0 {
		return nil
	}
	var out []finding
	for i := 0; i < len(text); i++ {
		if !hexByte(text[i]) || i > 0 && alnum(text[i-1]) {
			continue
		}
		var hex []byte
		j := i
		for j < len(text) && len(hex) < 32 {
			if hexByte(text[j]) {
				hex = append(hex, lowerByte(text[j]))
			} else if text[j] != '-' || j+1 >= len(text) || !hexByte(text[j+1]) {
				break
			}
			j++
		}
		if len(hex) < idMin || j < len(text) && alnum(text[j]) {
			continue
		}
		for _, id := range sc.ids[string(hex[:idMin])] {
			if strings.HasPrefix(id.hex, string(hex)) {
				out = append(out, finding{id.kind + "-id", fmt.Sprintf("%s id %q", id.kind, text[i:j])})
				break
			}
		}
		i = j
	}
	return out
}

func lowerByte(b byte) byte {
	if 'A' <= b && b <= 'Z' {
		return b + 'a' - 'A'
	}
	return b
}

// dateTime is a date and a time of day: 2024-01-02T03:04:05Z, 2024-01-02 03:04 UTC, 2024-01-02 at 03:04.
var dateTime = regexp.MustCompile(`\b(\d{4})-(\d{2})-(\d{2})(?:T| at | )(\d{2}):(\d{2})(?::\d{2}(?:\.\d+)?)?(?:Z|[+-]\d{2}:?\d{2}| ?UTC)?`)

// timeFindings are the dates and times in text from the recent past: a production timestamp.
func (sc scanner) timeFindings(text string) []finding {
	if sc.since.IsZero() {
		return nil
	}
	var out []finding
	for _, m := range dateTime.FindAllStringSubmatch(text, -1) {
		n := make([]int, 5)
		for i := range n {
			n[i], _ = strconv.Atoi(m[i+1])
		}
		if n[1] < 1 || n[1] > 12 || n[2] < 1 || n[2] > 31 || n[3] > 23 || n[4] > 59 {
			continue
		}
		at := time.Date(n[0], time.Month(n[1]), n[2], n[3], n[4], 0, 0, time.UTC)
		if at.Before(sc.since) || at.After(sc.until) {
			continue
		}
		out = append(out, finding{"production-time", fmt.Sprintf("dated production timestamp %q", m[0])})
	}
	return out
}

// wordFindings are the whole-word, any-case matches of each of list in text, as rule.
func wordFindings(text, rule, what string, list []string) []finding {
	var out []finding
	for _, s := range list {
		for _, m := range wordMatches(text, s, false) {
			out = append(out, finding{rule, fmt.Sprintf("%s %q", what, text[m[0]:m[1]])})
		}
	}
	return out
}

// wordMatches are where s is in text as a whole word, any case: [start, end) pairs. With prefix, a
// match may also run on into a hyphen (s-x).
func wordMatches(text, s string, prefix bool) [][2]int {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return nil
	}
	lower := strings.ToLower(text)
	if len(lower) != len(text) {
		lower = text // a case change that moves bytes: match as written
	}
	var out [][2]int
	for i := 0; ; {
		j := strings.Index(lower[i:], s)
		if j < 0 {
			return out
		}
		at := i + j
		end := at + len(s)
		if (at == 0 || !wordByte(lower[at-1])) && (end == len(lower) || !wordByte(lower[end]) || prefix && lower[end] == '-') {
			out = append(out, [2]int{at, end})
		}
		i = at + 1
	}
}

// stemFindings are a hyphenated host's first label in text: as a word (quokka) or the start of a
// hyphenated one (quokka-hash), but not where a whole host's name already matched (quokka-dev).
func (sc scanner) stemFindings(text string) []finding {
	var out []finding
	for _, stem := range sc.stems {
		for _, m := range wordMatches(text, stem, true) {
			end := m[1]
			for end < len(text) && wordByte(text[end]) {
				end++
			}
			if !sc.hostAt(text, m[0]) {
				out = append(out, finding{"private-host", fmt.Sprintf("host %q", text[m[0]:end])})
			}
		}
	}
	return out
}

// hostAt reports whether one of the hosts' whole names is in text as a word starting at at.
func (sc scanner) hostAt(text string, at int) bool {
	for _, h := range sc.hosts {
		for _, m := range wordMatches(text, h, false) {
			if m[0] == at {
				return true
			}
		}
	}
	return false
}

// refFindings are the published private repository names in text used as references to the
// repository: in backticks (`name`), joined to a path (name/docs), or followed by a path (name
// work/), a section mark (name §2) or a number (name 03).
func (sc scanner) refFindings(text string) []finding {
	var out []finding
	for _, name := range sc.refs {
		for _, m := range wordMatches(text, name, false) {
			if repoReference(text, m[0], m[1]) {
				out = append(out, finding{"private-repo", fmt.Sprintf("private repository %q used as a reference", text[m[0]:m[1]])})
			}
		}
	}
	return out
}

func repoReference(text string, at, end int) bool {
	if at > 0 && text[at-1] == '`' {
		return true
	}
	rest := text[end:]
	if strings.HasPrefix(rest, "`") || strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, "§") {
		return true
	}
	next := strings.TrimLeft(rest, " \t")
	if len(next) == len(rest) || next == "" {
		return false // not followed by a space and a word
	}
	if f := strings.Fields(next); len(f) > 0 {
		next = strings.TrimRight(f[0], ".,;:)]`'\"")
	}
	return strings.HasPrefix(next, "§") || next != "" && '0' <= next[0] && next[0] <= '9' || pathLike(next)
}

// pathLike reports whether word reads as a path: work/, docs/plan.md, a/b/c; not and/or.
func pathLike(word string) bool {
	i := strings.LastIndexByte(word, '/')
	return i >= 0 && (i == len(word)-1 || strings.Count(word, "/") >= 2 || strings.Contains(word[i+1:], "."))
}

// comment reports whether a line of a file at path is prose a person wrote, where a date and time
// is a timestamp copied from somewhere rather than test data: a comment, or Markdown.
func comment(path, text string) bool {
	if strings.HasSuffix(path, ".md") {
		return true
	}
	t := strings.TrimSpace(text)
	for _, p := range []string{"//", "#", "--", "/*", "* ", "<!--"} {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return t == "*" || strings.Contains(t, " // ") || strings.Contains(t, " # ") || strings.Contains(t, " -- ")
}
