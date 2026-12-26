package bot

import (
	"regexp"
	"slices"
	"strings"
)

// A loud mention (@slug) costs a turn of the bot it wakes. A bot that writes one in a sentence that says no
// answer is needed is told of @_slug, in the answer to its command; its post stands as it wrote it. The rule
// is narrow: a sentence that asks for something, sets a condition or tells another bot silently is left alone.

var (
	notSaidRe     = regexp.MustCompile(`(?m)^[ \t]*>.*$|"[^"\n]*"|“[^”\n]*”`) // quoted, so not the sender's own words
	sentenceEndRe = regexp.MustCompile(`[.!?…]+["')\]*_]*(?:\s+|$)|\n+`)
	noAnswerRe    = regexp.MustCompile(`(?i)\bfyi\b|\bfor (?:your )?information\b|\bnothing (?:is )?needed from you\b|\bno need to (?:answer|reply|respond)\b|` +
		`\bno (?:answer|reply|response)(?: (?:to me|from you|here))?(?: is)? (?:needed|required|necessary|expected)\b`)
	yetAsksRe = regexp.MustCompile(`(?i)\?|\b(?:please|(?:can|could|will|would) you|unless|until|before|if)\b|\bnot (?:[a-z]+ ){0,2}(?:fyi|for information)\b`)
)

// toldAloud is the names that text mentions aloud in a sentence that itself says no answer is needed, each once, in order.
func toldAloud(text string) []string {
	var out []string
	text = notSaidRe.ReplaceAllString(codeRe.ReplaceAllString(text, " ` "), " ` ")
	for from := 0; from < len(text); {
		to := len(text)
		if end := sentenceEndRe.FindStringIndex(text[from:]); end != nil {
			to = from + end[1]
		}
		sentence := text[from:to]
		from = to
		if !noAnswerRe.MatchString(sentence) || yetAsksRe.MatchString(sentence) {
			continue
		}
		if loud, silent := parseMentions(sentence); len(silent) == 0 {
			for _, name := range loud {
				if !slices.Contains(out, name) {
					out = append(out, name)
				}
			}
		}
	}
	return out
}

// loudWarning is what a bot is told of its post text, which mentions the bots called woken aloud: "" when each may be to answer.
func loudWarning(text string, woken []string) string {
	var loud, silent []string
	for _, name := range toldAloud(text) {
		if slices.Contains(woken, name) {
			loud, silent = append(loud, "@"+name), append(silent, "`@_"+name+"`")
		}
	}
	if len(loud) == 0 {
		return ""
	}
	return "Posted. It says that no answer is needed, yet mentions " + strings.Join(loud, ", ") + " aloud, which asks for a turn. Where there is nothing to do, write " +
		strings.Join(silent, ", ") + " next time: that tells without waking."
}
