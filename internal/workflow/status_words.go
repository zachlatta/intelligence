package workflow

import (
	"fmt"
	"regexp"
	"strings"
)

// A status line is read by people, on a phone too: a commit's code or a run's id tells them nothing.

var (
	statusRunID = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	statusCode  = regexp.MustCompile(`\b[0-9a-f]{7,40}\b`)
	// statusWords are codes by their letters alone: numbers, and words and months with a number
	// ("25dec2026", "feed2024", "face2face"), and the kind of key ed25519.
	statusWords = regexp.MustCompile(`^(?:[0-9]+|ed25519|added|add|bad|bead|bed|beef|bee|cab|cafe|dad|dead|deaf|decade|dec|deed|facade|faced|face|faded|fade|feb|feed|fed|fee)+$`)
	statusDay   = regexp.MustCompile(`^20[0-9]{6}$`)
	statusFile  = regexp.MustCompile(`\.[A-Za-z][A-Za-z0-9]{0,9}$`)
	// statusRange is two commits with ".." or "..." between them, not a file ("../notes.md" is one).
	statusRange = regexp.MustCompile(`[^.]\.{2,3}[^./]`)
	// statusLineOf is the line of a file ("worker.go:42").
	statusLineOf = regexp.MustCompile(`(?::[0-9]+)+$`)
	// statusRunDigits is a run's first eight digits, alone or with more of its id, after the word run.
	// Longer and shorter numbers are other things, such as the id of a build on another service.
	statusRunDigits = regexp.MustCompile("(?i)\\bruns?(?:[\\s_-]+ids?)?[\\s:=#\"'`(]+([0-9]{8})(?:-[0-9a-f]{1,12}){0,4}(?:[^\\w.-]|[.-](?:\\W|$)|$)")
)

// plainStatusRule is how to write a status line: in every run's instructions, and in the refusal of one.
const plainStatusRule = `Write for someone who has not read the plan: what the work changes for people, not the test command, tool, role or plan label. "Builder running db tests for M1 fix" becomes "Testing the fix for lost bot messages".`

// statusLabels are names that only the plan's readers know, each told for certain: a label that is also
// an ordinary name is left alone (V2, F1, Part 2, T3), and so is one with the words in "but" beside it.
var statusLabels = []struct {
	what string
	is   *regexp.Regexp // its first group is the label
	but  *regexp.Regexp // tried on the words from just before the label to just after it
}{
	{"a plan label", regexp.MustCompile(`(?:^|[^\w.#])((?:M[1-9]|T[12])[a-d]?)(?:[^\w.]|\.(?:\D|$)|$)`),
		regexp.MustCompile(`(?i)\b(?:mac\w*|imac|ipad|apple|chips?|silicon|processors?|pro|max|ultra|motorway|screws?|bolts?|terminal|airport|flights?)\b`)},
	{"a plan label", regexp.MustCompile(`\b((?:Parts?|Phases?|Batch(?:es)?) [A-H]|Phases? [0-9]{1,2}[A-H])(?:\W|$)`),
		regexp.MustCompile(`(?i)\b(?:medicare|form|schedule|trials?|stud(?:y|ies))\b|\b[A-H] of\b`)},
	{"a test count", regexp.MustCompile(`(?:^|[^\w.])([0-9]{1,3}x)(?:[\s/]+[^\s,;.]+){0,3}?[\s/]+[\w/-]*(?:race|repeats?|loops?|stress|tests?)\b`),
		regexp.MustCompile(`(?i)[0-9]x\s+(?:\w+er|more|less|as|the|a|an|per|daily|weekly)\b`)},
}

// statusSource is a source file's name. The names of programs and sites that end like one ("p5.js",
// "bun.sh") have no "/", "_" or "-", so for those endings a name needs one.
var statusSource = regexp.MustCompile(`(?i)^[\w@./+-]*\w\.(?:go|sql|html|css|tsx?|jsx|mjs|kt|java|swift|rb)$|^[\w@./+-]*[/_-][\w@.+-]*\w\.(?:js|py|sh|rs)$`)

// labelInStatus is the first plan label, count of test runs or source file name in line and what it
// is, or "" when it has none.
func labelInStatus(line string) (found, what string) {
	for _, l := range statusLabels {
		for _, m := range l.is.FindAllStringSubmatchIndex(line, -1) {
			if !l.but.MatchString(around(line, m[2], m[3])) {
				return line[m[2]:m[3]], l.what
			}
		}
	}
	for word := range strings.FieldsSeq(line) {
		word = statusLineOf.ReplaceAllString(strings.Trim(word, ".,;:!?()[]{}<>\"'`*"), "")
		site, _, path := strings.Cut(word, "/")
		if statusSource.MatchString(word) && (!path || !strings.Contains(strings.Trim(site, "."), ".") || statusSource.MatchString(site)) {
			return word, "a source file"
		}
	}
	return "", ""
}

// around is line[from:to] with the two words before it and the two after it.
func around(line string, from, to int) string {
	before, after := strings.Fields(line[:from]), strings.Fields(line[to:])
	return strings.Join(before[max(0, len(before)-2):], " ") + " " + line[from:to] + " " + strings.Join(after[:min(2, len(after))], " ")
}

// codeInStatus reports whether line holds a commit's code or a run's id, which are told apart from
// words, dates, issue numbers and file names: a code has digits and letters, unless the word before it
// says it is a commit or a run.
func codeInStatus(line string) bool {
	for _, m := range statusRunDigits.FindAllStringSubmatch(line, -1) {
		if !statusDay.MatchString(m[1]) {
			return true
		}
	}
	before := ""
	for word := range strings.FieldsSeq(line) {
		word = strings.Trim(word, ".,;:!?()[]{}<>\"'`*")
		led := strings.ToLower(before)
		before = word
		if !strings.Contains(word, "://") && !statusRange.MatchString(word) && statusFile.MatchString(word) {
			continue
		}
		if statusRunID.MatchString(word) {
			return true
		}
		for _, code := range statusCode.FindAllString(word, -1) {
			if strings.ContainsAny(code, "0123456789") && !statusWords.MatchString(code) {
				return true
			}
			if (led == "commit" || led == "commits" || led == "sha") && code == word && strings.Trim(code, "0123456789") == "" && !statusDay.MatchString(code) {
				return true
			}
		}
	}
	return false
}

// plainStatus refuses a status line that holds a commit code, a run id or a label of the plan, and says
// what to write. Which of the first two a short code is cannot be told, so one answer serves both.
func plainStatus(line string) error {
	holds, runID := "", ""
	if codeInStatus(line) {
		holds, runID = "a commit code or a run id, which people cannot read", " The id of a run you wait for goes in --waiting-on."
	} else if found, what := labelInStatus(line); found != "" {
		holds = fmt.Sprintf("%s (%s), which people do not know", what, truncate(found, 60))
	} else {
		return nil
	}
	return bad("The status line holds %s. %s%s Nothing changed: send the line again.", holds, plainStatusRule, runID)
}
