package bot

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxAnswerTitle is how long the title of a post made from a turn's final answer may be.
const maxAnswerTitle = 100

// PostAskedWords is SQL for what the owner asked for in message a (bot_messages), as a post that is its outcome
// quotes it: their words, or, when those were an answer to a post, or are a word or three right after one, that
// post's title, without which "Yes" says nothing.
const PostAskedWords = `coalesce(
	(SELECT nullif(q.title, '') FROM bot_owner_posts q WHERE q.answer_message_id IN (a.id, a.copy_of_message_id) ORDER BY q.created_at DESC, q.id LIMIT 1),
	CASE WHEN (SELECT count(*) FROM regexp_matches(left(a.body, 500), '\S+', 'g')) < 4 THEN
		(SELECT nullif(q.title, '') FROM bot_owner_posts q WHERE q.bot_id = a.bot_id
			AND q.message_id = (SELECT max(l.id) FROM bot_messages l WHERE l.thread_id = a.thread_id AND l.id < a.id) LIMIT 1) END,
	a.body)`

var (
	answerHeadingRe = regexp.MustCompile(`^#{1,6}[ \t]+(.*?)[ \t#]*$`)
	// answerBlockRe begins a line that is no sentence: one of a list, a quote, a table, code, HTML, a picture, a file.
	answerBlockRe = regexp.MustCompile("^[ \t]*(?:[-*+][ \t]|[0-9]+[.)][ \t]|>|\\||```|~~~|---|<[a-zA-Z/!]|!\\[|\\[attachment:)")
	boldOrCodeRe  = regexp.MustCompile("`[^`]*`|\\*\\*")
	mdLinkRe      = regexp.MustCompile(`!?\[([^\[\]]*)\]\([^()]*(?:\([^()]*\)[^()]*)*\)`)
	mdAutolinkRe  = regexp.MustCompile(`<(https?://[^<>\s]+)>`)
	mdEmphasisRe  = regexp.MustCompile(`(^|[\s(“"])[*_]([^\s*_](?:[^*_]*[^\s*_])?)[*_]`)
	mdEscapeRe    = regexp.MustCompile("\\\\([\\\\`*_{}\\[\\]()#+.!<>|~-])")
)

// abbreviations end in a period that ends no sentence.
var abbreviations = []string{"mr.", "mrs.", "ms.", "dr.", "st.", "no.", "nr.", "vs.", "e.g.", "i.e.", "approx.", "ca.", "cf.", "a.m.", "p.m."}

// answerPost is the post that a turn's final answer makes: its title, the answer's own first sentence as plain
// text (shortened to maxAnswerTitle runes with "…" for lists and notices when longer); the body, which is
// the rest when the first sentence fits or the whole answer (uncut first sentence plus rest) when the title
// was shortened; and the whole as it stands in the chat, with the entire first sentence uncut on one bold
// line followed by the rest. An answer that starts with no sentence (a list, a table) stands as it is.
func answerPost(answer string) (title, body, text string) {
	answer = strings.TrimSpace(answer)
	head, rest, ok := answerHead(answer)
	title = plainWords(head)
	if !ok || title == "" {
		for line := range strings.Lines(answer) {
			if title = plainWords(strings.TrimSpace(answerBlockRe.ReplaceAllString(line, ""))); title != "" {
				break
			}
		}
		if title == "" {
			title = "The answer"
		}
		return clipText(title, maxAnswerTitle), answer, answer
	}
	restBody := strings.TrimLeft(rest, "\n")
	text = "**" + head + "**"
	if restBody != "" {
		text += "\n\n" + restBody
	}
	if utf8.RuneCountInString(title) > maxAnswerTitle {
		title = clipTitleWords(title, maxAnswerTitle)
		body = head
		if restBody != "" {
			body += "\n\n" + restBody
		}
		return title, body, text
	}
	return title, restBody, text
}

// clipTitleWords shortens plain-text s to at most limit runes, preferring a whole-word boundary
// before appending "…" and falling back to clipText when the first word alone exceeds limit.
func clipTitleWords(s string, limit int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	at := 0
	runes := 0
	for i, r := range s {
		if r == ' ' && runes < limit {
			at = i
		}
		runes++
		if runes >= limit {
			break
		}
	}
	if at > 0 {
		return strings.TrimRight(s[:at], " ") + "…"
	}
	return clipText(s, limit)
}

// answerHead splits an answer after its first sentence, without its bold marks. The rest starts with a newline
// when the sentence ended its paragraph. ok is false when the answer starts with something else.
func answerHead(answer string) (head, rest string, ok bool) {
	if answerBlockRe.MatchString(answer) {
		return "", "", false
	}
	line, after, more := strings.Cut(answer, "\n")
	if more {
		after = "\n" + after
	}
	if m := answerHeadingRe.FindStringSubmatch(line); m != nil {
		return withoutBold(m[1]), after, true
	}
	if inner, tail, found := strings.Cut(strings.TrimPrefix(line, "**"), "**"); found && strings.HasPrefix(line, "**") {
		stop := len(tail) - len(strings.TrimLeft(tail, ".?!…"))
		next := strings.TrimLeft(tail[stop:], " \t")
		whole := next == "" || (stop > 0 || strings.ContainsRune(".?!…", lastRune(inner))) && next != tail[stop:]
		if s := strings.TrimSpace(inner) + tail[:stop]; whole && (utf8.RuneCountInString(plainWords(s)) <= maxAnswerTitle || sentenceEnd(s) == len(s)) {
			return s, next + after, true
		}
		answer = inner + tail + after
	}
	end := 0 // of the paragraph
	for l := range strings.Lines(answer) {
		if strings.TrimSpace(l) == "" || end > 0 && (answerBlockRe.MatchString(l) || answerHeadingRe.MatchString(strings.TrimSpace(l))) {
			break
		}
		end += len(l)
	}
	par := strings.TrimRight(answer[:end], " \t\r\n")
	n := sentenceEnd(par)
	rest = answer[n:]
	if n < len(par) {
		rest = strings.TrimLeft(rest, " \t\r\n")
	} else {
		rest = strings.TrimLeft(rest, " \t\r")
	}
	return withoutBold(oneLineText(par[:n])), rest, true
}

// sentenceEnd is where the first sentence of paragraph s ends.
func sentenceEnd(s string) int {
	for i, r := range s {
		if !strings.ContainsRune(".?!…", r) {
			continue
		}
		j := i + utf8.RuneLen(r)
		for j < len(s) {
			c, n := utf8.DecodeRuneInString(s[j:])
			if !strings.ContainsRune(`.?!…"'”’)]*_`, c) {
				break
			}
			j += n
		}
		if j == len(s) {
			return j
		}
		next := strings.TrimLeft(s[j:], " \t\r\n")
		if next == s[j:] || !closed(s[:j]) {
			continue
		}
		if c, _ := utf8.DecodeRuneInString(next); unicode.IsLower(c) {
			continue
		}
		words := strings.Fields(s[:i+utf8.RuneLen(r)])
		last := strings.ToLower(strings.TrimLeft(words[len(words)-1], `("'“‘*_`))
		if r == '.' && (slices.Contains(abbreviations, last) || utf8.RuneCountInString(last) == 2 && unicode.IsLetter([]rune(last)[0])) {
			continue // or an initial
		}
		return j
	}
	return len(s)
}

// closed says that no link, code or emphasis is open at the end of s.
func closed(s string) bool {
	return strings.Count(s, "[") <= strings.Count(s, "]") && strings.Count(s, "(") <= strings.Count(s, ")") &&
		strings.Count(s, "`")%2 == 0 && strings.Count(s, "*")%2 == 0 && strings.Count(s, "**")%2 == 0 && strings.Count(s, "~~")%2 == 0
}

func lastRune(s string) rune {
	r, _ := utf8.DecodeLastRuneInString(strings.TrimSpace(s))
	return r
}

func withoutBold(s string) string {
	return strings.TrimSpace(boldOrCodeRe.ReplaceAllStringFunc(s, func(m string) string {
		if m == "**" {
			return ""
		}
		return m
	}))
}

// plainWords is one line of Markdown as plain text.
func plainWords(s string) string {
	s = mdLinkRe.ReplaceAllString(neutralizeAttachments(withoutBold(s)), "$1")
	s = mdEmphasisRe.ReplaceAllString(mdAutolinkRe.ReplaceAllString(s, "$1"), "$1$2")
	return oneLineText(mdEscapeRe.ReplaceAllString(strings.NewReplacer("`", "", "~~", "").Replace(s), "$1"))
}
