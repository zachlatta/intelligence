package web

import (
	"regexp"
	"strings"
	"testing"
)

// cssDecls returns the declarations of every rule in css whose selector list contains selector
// exactly, as property -> value (later rules win, as in the cascade).
func cssDecls(css, selector string) map[string]string {
	css = regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(css, "")
	out := map[string]string{}
	for _, m := range regexp.MustCompile(`([^{}]+)\{([^{}]*)\}`).FindAllStringSubmatch(css, -1) {
		match := false
		for _, s := range strings.Split(m[1], ",") {
			if strings.Join(strings.Fields(s), " ") == selector {
				match = true
			}
		}
		if !match {
			continue
		}
		for _, d := range strings.Split(m[2], ";") {
			k, v, ok := strings.Cut(d, ":")
			if ok {
				out[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	return out
}

// TestGrimmMarkdownTablesScrollInTheirOwnWrapper: a wide Markdown table in a Grimm chat message
// once squeezed its columns to one character on a phone, because .g-md's overflow-wrap: anywhere
// let every cell break between letters. The table now sits in a .g-table-wrap that scrolls
// sideways by itself, inside the message's width, and its cells keep words whole and have room.
// testdata/grimm_md_table_browser.py checks the rendered result at 390px and on desktop.
func TestGrimmMarkdownTablesScrollInTheirOwnWrapper(t *testing.T) {
	t.Parallel()
	css := readWebFile(t, "grimm.css")

	wrap := cssDecls(css, ".g-md .g-table-wrap")
	for prop, want := range map[string]string{
		"overflow-x":                 "auto",
		"max-width":                  "100%",
		"-webkit-overflow-scrolling": "touch",
		"overscroll-behavior-x":      "contain",
	} {
		if wrap[prop] != want {
			t.Errorf(".g-md .g-table-wrap { %s: %q }, want %q", prop, wrap[prop], want)
		}
	}

	table := cssDecls(css, ".g-md table")
	if table["display"] == "block" {
		t.Errorf(".g-md table is display: block; keep it a real table inside .g-table-wrap so columns size to their content")
	}
	if table["width"] != "max-content" {
		t.Errorf(".g-md table { width: %q }, want max-content so columns keep readable widths and the wrapper scrolls", table["width"])
	}

	for _, sel := range []string{".g-md th", ".g-md td"} {
		cell := cssDecls(css, sel)
		// break-word, not anywhere: anywhere lowers a column's min-content to one letter, which
		// squeezed every column on a phone; break-word only breaks a string too long for the
		// cell's 22rem cap (a URL, an identifier), so it wraps instead of spilling into the next cell.
		if cell["overflow-wrap"] != "break-word" || cell["word-break"] != "normal" {
			t.Errorf("%s needs overflow-wrap: break-word and word-break: normal (got %q, %q)", sel, cell["overflow-wrap"], cell["word-break"])
		}
		if cell["padding"] == "" {
			t.Errorf("%s has no padding", sel)
		}
		if cell["max-width"] == "" {
			t.Errorf("%s has no max-width, so a long cell stretches the table to one endless line", sel)
		}
		if cell["min-width"] == "" {
			t.Errorf("%s has no min-width", sel)
		}
	}
}

func TestGrimmMarkdownTableWrapperJS(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm_markdown.test.ts", "horizontal scroll wrapper")
}
