package web

import (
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
// clamped to botPreviewRunes, with an ellipsis when cut.
func botPreviewText(s string) string {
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

	out := strings.Join(strings.Fields(b.String()), " ")
	if utf8.RuneCountInString(out) <= botPreviewRunes {
		return out
	}
	return strings.TrimRight(string([]rune(out)[:botPreviewRunes]), " ") + "…"
}
