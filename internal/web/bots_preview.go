package web

import (
	"cmp"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark/ast"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// botPreviewRunes is how much of a message the roster previews; CSS ellipsizes it to one line.
const botPreviewRunes = 200

// PreviewText is the bot's newest message as its roster row previews it: plain text (botPreviewText).
func (b botRow) PreviewText() string { return botPreviewText(b.LastMessagePreview) }

// botPreviewText turns the Markdown of a message's line (bot_status.last_message_preview) into
// the plain text a reader sees in Bot Chat, which renders it with the same parser (md): emphasis,
// code, links and images keep their words, block markers (#, -, 1., >) go, raw HTML stays as the
// text it was written as (the template escapes it), and whitespace collapses to single spaces. It is
// clamped to botPreviewRunes, with an ellipsis when cut. A table row (a line of |-separated cells)
// reads as its non-empty cells joined with " · ".
func botPreviewText(s string) string {
	var out string
	if cells, ok := botTableCells(s); ok {
		var parts []string
		for _, c := range cells {
			if t := botPlainText(c); t != "" {
				parts = append(parts, t)
			}
		}
		out = strings.Join(parts, " · ")
	} else {
		out = botPlainText(s)
	}
	return clipTo(out, botPreviewRunes)
}

// clipTo clamps s to most characters, with an ellipsis when cut.
func clipTo(s string, most int) string {
	if utf8.RuneCountInString(s) <= most {
		return s
	}
	return strings.TrimRight(string([]rune(s)[:most]), " ") + "…"
}

// botQuestionText is what a goal asks its owner (bot_goals.blocked_reason, Markdown) as plain text,
// each line of it on its own.
func botQuestionText(s string) string {
	var out []string
	for line := range strings.Lines(s) {
		t := botPlainText(line)
		if t != "" {
			out = append(out, t)
		}
	}
	return cmp.Or(strings.Join(out, "\n"), "This goal needs your answer to go on.")
}

// botTableCells splits a one-line Markdown table row into its cells: the line has a pipe outside
// code spans and not escaped (\|), and either starts or ends with one or has two or more, so prose
// with a lone "a | b" stays prose. Pipes inside code spans stay in their cell.
func botTableCells(s string) ([]string, bool) {
	s = strings.TrimSpace(s)
	if strings.ContainsAny(s, "\n\r") {
		return nil, false
	}
	var cells []string
	start, codeRun := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++ // an escaped character, \| included, belongs to its cell
		case '`':
			j := i
			for j < len(s) && s[j] == '`' {
				j++
			}
			switch run := j - i; {
			case codeRun == 0:
				codeRun = run
			case codeRun == run:
				codeRun = 0
			}
			i = j - 1
		case '|':
			if codeRun == 0 {
				cells = append(cells, s[start:i])
				start = i + 1
			}
		}
	}
	if len(cells) == 0 {
		return nil, false
	}
	cells = append(cells, s[start:])
	lead, trail := strings.TrimSpace(cells[0]) == "", strings.TrimSpace(cells[len(cells)-1]) == ""
	if !lead && !trail && len(cells) < 3 {
		return nil, false
	}
	return cells, true
}

// botPlainText is the words of a line of Markdown (botPreviewText), whitespace collapsed.
func botPlainText(s string) string {
	src := []byte(s)
	var b strings.Builder
	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		switch n := n.(type) {
		case *ast.Text:
			v := n.Segment.Value(src)
			if !n.IsRaw() {
				v = util.UnescapePunctuations(util.ResolveNumericReferences(util.ResolveEntityNames(v)))
			}
			b.Write(v)
			if n.SoftLineBreak() || n.HardLineBreak() {
				b.WriteByte(' ')
			}
			return
		case *ast.String:
			b.Write(n.Value)
			return
		case *ast.AutoLink:
			b.Write(n.Label(src))
			return
		case *ast.RawHTML:
			for i := 0; i < n.Segments.Len(); i++ {
				seg := n.Segments.At(i)
				b.Write(seg.Value(src))
			}
			return
		case *ast.Image:
			before := b.Len()
			for c := n.FirstChild(); c != nil; c = c.NextSibling() {
				walk(c)
			}
			if strings.TrimSpace(b.String()[before:]) == "" {
				b.WriteString("image")
			}
			return
		case *extast.TaskCheckBox:
			return
		}
		if n.Type() == ast.TypeBlock && n.FirstChild() == nil {
			// code and HTML blocks keep their lines rather than inline children
			lines := n.Lines()
			for i := 0; i < lines.Len(); i++ {
				seg := lines.At(i)
				b.Write(seg.Value(src))
				b.WriteByte(' ')
			}
		}
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			walk(c)
		}
		if n.Type() == ast.TypeBlock {
			b.WriteByte(' ')
		}
	}
	walk(md.Parser().Parse(text.NewReader(src)))

	return strings.Join(strings.Fields(b.String()), " ")
}
