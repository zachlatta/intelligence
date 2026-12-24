package bot

import (
	"strings"
	"unicode"
)

// A bot ends a reply with its details (README, Bots: Details of a reply): a line with only this word, and
// under it what the owner may also want to know. The message is kept as it was written, so a reader that
// knows nothing of it shows it all, with that line in it. The chat folds what is under the line, and what
// tells the owner of the reply elsewhere (the phone's notice) has only what is above it.
const detailsLine = "Details"

// SplitDetails splits a bot's text at its last details line into what the owner sees at once and the
// details, "" when it has none. The line has the word alone, at its start and unformatted, so a heading, a
// quoted draft or code with the word in it stays in view. So does all of a text with nothing to read above
// the line, or nothing under it.
func SplitDetails(text string) (view, details string) {
	at, end := -1, 0 // where the line starts, and the next one
	fence := ""      // the code block's opening marks, in one
	readable := false
	for pos := 0; pos < len(text); {
		line, _, _ := strings.Cut(text[pos:], "\n")
		next := min(pos+len(line)+1, len(text))
		marks := fenceMarks(line)
		switch {
		case fence != "":
			if len(marks) >= len(fence) && marks[0] == fence[0] && strings.TrimSpace(line) == marks {
				fence = ""
			}
			readable = readable || hasWords(line)
		case marks != "":
			fence = marks
		case strings.TrimRight(line, " \t\r") == detailsLine:
			if readable && strings.TrimSpace(text[next:]) != "" {
				at, end = pos, next
			}
		default:
			readable = readable || hasWords(line)
		}
		pos = next
	}
	if at < 0 {
		return text, ""
	}
	return strings.TrimRight(text[:at], " \t\r\n"), strings.Trim(text[end:], "\r\n")
}

// InView is what the owner sees of a bot's text at once: all but its details.
func InView(text string) string {
	view, _ := SplitDetails(text)
	return view
}

// fenceMarks are the backticks or tildes, three or more, that a line of text starts with: they open a block
// of code, or alone on their line close one.
func fenceMarks(line string) string {
	line = strings.TrimSpace(line)
	for _, mark := range []string{"`", "~"} {
		rest := strings.TrimLeft(line, mark)
		if n := len(line) - len(rest); n >= 3 && (mark == "~" || !strings.Contains(rest, mark)) { // else code within its line
			return line[:n]
		}
	}
	return ""
}

func hasWords(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}
