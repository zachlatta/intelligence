package workflow

import (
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
	// statusRunDigits is a run's first eight digits, alone or with more of its id, after the word run.
	// Longer and shorter numbers are other things, such as the id of a build on another service.
	statusRunDigits = regexp.MustCompile("(?i)\\bruns?(?:[\\s_-]+ids?)?[\\s:=#\"'`(]+([0-9]{8})(?:-[0-9a-f]{1,12}){0,4}(?:[^\\w.-]|[.-](?:\\W|$)|$)")
)

// plainStatusRule is how to write a status line: in every run's instructions, and in the refusal of one.
const plainStatusRule = `Write for someone who has not read the plan: what the work changes for people, not the test command, tool, role or plan label. "Builder running db tests for M1 fix" becomes "Testing the fix for lost bot messages".`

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

// plainStatus refuses a status line that holds a commit code or a run id, and says what to write. Which
// of the two a short code is cannot be told, so the answer serves both.
func plainStatus(line string) error {
	if !codeInStatus(line) {
		return nil
	}
	return bad("The status line holds a commit code or a run id, which people cannot read. %s The id of a run you wait for goes in --waiting-on. Nothing changed: send the line again.", plainStatusRule)
}
