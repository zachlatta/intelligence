package webpush

import (
	"net/url"
	"regexp"
	"strings"
)

var (
	reFenceLine   = regexp.MustCompile("^\\s*(?:```|~~~).*$")
	reHRule       = regexp.MustCompile(`^\s*([-*_]\s*){3,}$`)
	reTableSep    = regexp.MustCompile(`^\s*\|?(?:\s*:?-{3,}:?\s*\|)+\s*:?-{3,}:?\s*\|?\s*$`)
	reHeading     = regexp.MustCompile(`^\s{0,3}#{1,6}\s+`)
	reBlockquote  = regexp.MustCompile(`^\s*(?:>\s*)+`)
	reTaskBullet  = regexp.MustCompile(`^\s*[-*+]\s+\[[ xX]\]\s+`)
	reBullet      = regexp.MustCompile(`^\s*[-*+]\s+`)
	reMDImage     = regexp.MustCompile(`!\[([^\]]*)\]\(([^)\s]+(?:\s+"[^"]*")?)\)`)
	reMDLink      = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+(?:\s+"[^"]*")?)\)`)
	reInlineCode  = regexp.MustCompile("`([^`]+)`")
	reBoldStar    = regexp.MustCompile(`\*\*([^\n*](?:[^\n]*?[^\n*])?)\*\*`)
	reBoldUnder   = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])__([^\n_](?:[^\n]*?[^\n_])?)__(?:$|[^A-Za-z0-9_])`)
	reStrike      = regexp.MustCompile(`~~([^\n~](?:[^\n]*?[^\n~])?)~~`)
	reItalicStar  = regexp.MustCompile(`(?:^|[^\\*A-Za-z0-9])\*([^\s*](?:[^\n*]*?[^\s*])?)\*(?:$|[^*A-Za-z0-9])`)
	reItalicUnder = regexp.MustCompile(`(?:^|[^\\_A-Za-z0-9])_([^\s_](?:[^\n_]*?[^\s_])?)_(?:$|[^_A-Za-z0-9])`)
	reBareURL     = regexp.MustCompile(`https?://[^\s<>()\[\]"']+`)
	reEscapedMD   = regexp.MustCompile(`\\([\\` + "`" + `*_~\[\]()#+\-.!|>])`)
	reMultiSpace  = regexp.MustCompile(`[ \t]{2,}`)
	reHTMLBreak   = regexp.MustCompile(`(?i)<br\s*/?>`)
)

// PlainText strips Markdown formatting and replaces bare URLs with their hostname so mobile and
// web notifications read as clean plain text without raw Markdown marks or long links.
func PlainText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = reHTMLBreak.ReplaceAllString(s, "\n")

	rawLines := strings.Split(s, "\n")
	outLines := make([]string, 0, len(rawLines))
	inFence := false

	for _, line := range rawLines {
		if reFenceLine.MatchString(line) {
			inFence = !inFence
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !inFence {
			if reHRule.MatchString(trimmed) || reTableSep.MatchString(trimmed) {
				continue
			}
			line = stripLineMarkdown(trimmed)
		} else {
			line = shortenBareURLs(trimmed)
		}
		line = strings.TrimSpace(reMultiSpace.ReplaceAllString(line, " "))
		if line != "" {
			outLines = append(outLines, line)
		}
	}
	return strings.TrimSpace(strings.Join(outLines, "\n"))
}

// PlainTitle formats s as a single-line plain-text notification title.
func PlainTitle(s string) string {
	return strings.Join(strings.Fields(PlainText(s)), " ")
}

func stripLineMarkdown(line string) string {
	// Strip blockquotes, headings, task lists, and bullets at line start.
	line = reBlockquote.ReplaceAllString(line, "")
	line = reHeading.ReplaceAllString(line, "")
	line = reTaskBullet.ReplaceAllString(line, "")
	line = reBullet.ReplaceAllString(line, "")

	// Convert Markdown table rows (| a | b |) into "a · b".
	if strings.HasPrefix(line, "|") && strings.HasSuffix(line, "|") && strings.Count(line, "|") >= 2 {
		inner := strings.Trim(line, "|")
		parts := strings.Split(inner, "|")
		cells := make([]string, 0, len(parts))
		for _, p := range parts {
			if c := strings.TrimSpace(p); c != "" {
				cells = append(cells, c)
			}
		}
		line = strings.Join(cells, " · ")
	}

	// Replace images ![alt](url) -> alt, links [label](url) -> label.
	line = reMDImage.ReplaceAllString(line, "$1")
	line = reMDLink.ReplaceAllString(line, "$1")

	// Strip inline code ticks.
	line = reInlineCode.ReplaceAllString(line, "$1")

	// Strip bold, strikethrough, italic (preserving snake_case identifiers).
	line = reBoldStar.ReplaceAllString(line, "$1")
	line = strings.ReplaceAll(line, "**", "")
	line = stripBoundedDelim(line, reBoldUnder, "__")
	line = reStrike.ReplaceAllString(line, "$1")
	line = stripBoundedDelim(line, reItalicStar, "*")
	line = stripBoundedDelim(line, reItalicUnder, "_")

	// Shorten any remaining bare URLs to their host.
	line = shortenBareURLs(line)

	// Unescape backslash-escaped Markdown punctuation.
	line = reEscapedMD.ReplaceAllString(line, "$1")

	return line
}

// stripBoundedDelim removes delimiter pairs matched by re where the match may include a leading
// and/or trailing boundary character that must be preserved.
func stripBoundedDelim(s string, re *regexp.Regexp, delim string) string {
	for {
		next := re.ReplaceAllStringFunc(s, func(m string) string {
			sub := re.FindStringSubmatchIndex(m)
			if len(sub) < 4 {
				return m
			}
			// sub[2]:sub[3] is the captured inner text; keep everything before the opening delim
			// and after the closing delim.
			openStart := sub[2] - len(delim)
			closeEnd := sub[3] + len(delim)
			if openStart < 0 || closeEnd > len(m) {
				return m
			}
			return m[:openStart] + m[sub[2]:sub[3]] + m[closeEnd:]
		})
		if next == s {
			return s
		}
		s = next
	}
}

func shortenBareURLs(s string) string {
	return reBareURL.ReplaceAllStringFunc(s, func(raw string) string {
		// Peel off trailing sentence punctuation that is not part of the URL.
		trimmed := strings.TrimRight(raw, ".,;:!?")
		trail := raw[len(trimmed):]
		u, err := url.Parse(trimmed)
		if err != nil || u.Host == "" {
			return raw
		}
		host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
		return host + trail
	})
}
