package web

import (
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

// cssColors reads the hex colours a rule sets: the first `selector {` in css after from
// ("" for the start).
func cssColors(t *testing.T, css, from, selector string) map[string]string {
	t.Helper()
	at := 0
	if from != "" {
		if at = strings.Index(css, from); at < 0 {
			t.Fatalf("the style sheet has no %s", from)
		}
	}
	m := regexp.MustCompile(regexp.QuoteMeta(selector) + `\s*\{([^}]*)\}`).FindStringSubmatch(css[at:])
	if m == nil {
		t.Fatalf("the style sheet has no %s rule after %q", selector, from)
	}
	out := map[string]string{}
	for _, v := range regexp.MustCompile(`--([a-z0-9-]+):\s*(#[0-9a-fA-F]{3,6})\b`).FindAllStringSubmatch(m[1], -1) {
		out[v[1]] = v[2]
	}
	return out
}

// luminance is a colour's relative luminance (WCAG 2, relative luminance).
func luminance(t *testing.T, hex string) float64 {
	t.Helper()
	h := strings.TrimPrefix(hex, "#")
	if len(h) == 3 {
		h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
	}
	n, err := strconv.ParseUint(h, 16, 32)
	if err != nil || len(h) != 6 {
		t.Fatalf("colour %q", hex)
	}
	linear := func(c uint64) float64 {
		v := float64(c) / 255
		if v <= 0.04045 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*linear(n>>16&255) + 0.7152*linear(n>>8&255) + 0.0722*linear(n&255)
}

// contrastRatio is the WCAG contrast ratio of two colours, from 1 to 21.
func contrastRatio(t *testing.T, a, b string) float64 {
	t.Helper()
	la, lb := luminance(t, a), luminance(t, b)
	return (max(la, lb) + 0.05) / (min(la, lb) + 0.05)
}

// edgeOf is the colour at a character's edge: its own, but for the white one, which has a line around it.
func edgeOf(c map[string]string, color string) string {
	if color == "white" {
		return c["mascot-edge"]
	}
	return c["mascot-"+color]
}

// TestBotsContrast computes the contrast of what the Bots pages draw with, from the style sheets
// they load (ui.css, then bots_next.css over it), in both modes and on every surface each colour
// sits on. browsertest/testdata/bots_next_browser.py's "contrast" part measures the drawn page itself.
func TestBotsContrast(t *testing.T) {
	t.Parallel()
	const darkMode = "@media (prefers-color-scheme: dark)"
	shared, own := string(uiCSS), string(botsNextCSS)
	characters, err := os.ReadFile("ts/bots_next/mascot.css")
	if err != nil || !strings.Contains(own, "--mascot-eye:") {
		t.Fatalf("bots_next.css has none of mascot.css (%v)", err)
	}
	for _, mode := range []string{"light", "dark"} {
		c := cssColors(t, shared, "", ":root")
		layers := []map[string]string{cssColors(t, own, "", "html.bots-next")}
		if mode == "dark" {
			layers = []map[string]string{cssColors(t, shared, darkMode, ":root"), layers[0], cssColors(t, own, darkMode, "html.bots-next")}
		}
		layers = append(layers, cssColors(t, string(characters), "", ".bots-next-body"))
		if mode == "dark" {
			layers = append(layers, cssColors(t, string(characters), darkMode, ".bots-next-body"))
		}
		for _, layer := range layers {
			for name, value := range layer {
				c[name] = value
			}
		}
		surfaces := []string{"bg", "bg-subtle", "panel", "bg-muted"} // the page, the roster and code, panels, own messages
		for _, check := range []struct {
			what string
			fg   []string
			on   []string
			min  float64
		}{
			{"main text", []string{"fg"}, surfaces, 15},
			{"secondary text", []string{"fg-2", "muted"}, surfaces, 7},
			{"the faintest text", []string{"faint"}, surfaces, 4.5},
			{"coloured text", []string{"link", "green", "orange", "red"}, surfaces, 4.5},
			{"the colours of code", []string{"code-note", "code-key", "code-str", "code-num", "code-fn"}, surfaces, 7},
			{"text on its tint", []string{"green"}, []string{"green-bg"}, 4.5},
			{"text on its tint", []string{"orange", "fg", "muted"}, []string{"orange-bg"}, 4.5},
			{"text on its tint", []string{"red", "fg-2", "muted"}, []string{"red-bg"}, 4.5},
			{"text on a filled control", []string{"panel"}, []string{"accent", "link", "link-hover", "green"}, 4.5},
			{"control borders", []string{"line-strong", "red-line"}, surfaces, 3},
			{"focus rings", []string{"accent"}, surfaces, 3},
			{"status dots", []string{"green", "faint", "orange"}, surfaces, 3},
			{"dividers", []string{"line"}, surfaces, 1.35},
		} {
			for _, fg := range check.fg {
				var said []string
				for _, on := range check.on {
					got := contrastRatio(t, c[fg], c[on])
					said = append(said, fmt.Sprintf("%s %.2f", on, got))
					if got < check.min {
						t.Errorf("%s: %s: --%s (%s) on --%s (%s) is %.2f:1, want at least %g:1", mode, check.what, fg, c[fg], on, c[on], got, check.min)
					}
				}
				t.Logf("%s: %s: --%s %s on %s (at least %g)", mode, check.what, fg, c[fg], strings.Join(said, ", "), check.min)
			}
		}
		// a bot's character: its shape on the page (white on a light page by the edge around it), its eyes on it
		for _, color := range bot.AvatarColors {
			for _, on := range surfaces {
				if got := max(contrastRatio(t, c["mascot-"+color], c[on]), contrastRatio(t, edgeOf(c, color), c[on])); got < 3 {
					t.Errorf("%s: a %s character (%s) on --%s is %.2f:1, want at least 3:1", mode, color, c["mascot-"+color], on, got)
				}
			}
			if got := contrastRatio(t, c["mascot-eye"], c["mascot-"+color]); got < 3.5 {
				t.Errorf("%s: eyes on a %s character are %.2f:1, want at least 3.5:1", mode, color, got)
			}
		}
		if got := contrastRatio(t, c["mascot-eye"], c["mascot-star"]); got < 4.5 {
			t.Errorf("%s: the primary bot's star is %.2f:1", mode, got)
		}
		if mode == "dark" && luminance(t, c["bg"]) > 0.004 {
			t.Errorf("the dark background is %s: not near black", c["bg"])
		}
		if mode == "light" && luminance(t, c["bg"]) < 0.9 {
			t.Errorf("the light background is %s: not light", c["bg"])
		}
		for _, on := range []string{"bg-subtle", "bg-muted"} { // the roster and code, and own messages, stand out from the page
			if got := contrastRatio(t, c[on], c["bg"]); got < 1.08 {
				t.Errorf("%s: --%s (%s) on the page (%s) is %.2f:1: too close to tell apart", mode, on, c[on], c["bg"], got)
			}
		}
		// the phone's status bar is the page's colour
		page := `<meta name="theme-color" content="` + c["bg"] + `" media="(prefers-color-scheme: ` + mode + `)">`
		if !strings.Contains(botsNextHTML, page) {
			t.Errorf("bots_next.html has no %s", page)
		}
	}
}
