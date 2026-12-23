package web

import "testing"

// TestMCPAppColorsMatchBots: the review card's fallbacks and its framed panels' colours are the Bots
// pages' (html.bots-next), light and dark, however the dark ones are chosen (the host's theme or the
// system's), so a card in a bot's chat shows no other gray, before its host has spoken or after.
func TestMCPAppColorsMatchBots(t *testing.T) {
	t.Parallel()
	const darkMode = "@media (prefers-color-scheme: dark)"
	names := map[string]string{ // the app's name: the Bots pages'
		"i-fg": "fg", "i-border": "line", "i-control": "line-strong", "i-muted": "muted", "i-primary": "accent",
		"i-primary-fg": "panel", "i-bad": "red", "i-ok": "green", "i-warn": "orange", "i-info": "link",
	}
	for file, doc := range map[string]struct {
		css  string
		also map[string]map[string]string // mode: names of its own
	}{
		"review.html": {mcpAppShell, map[string]map[string]string{
			"light": {"i-bg": "bg", "i-card": "panel", "i-muted-bg": "bg-subtle"},
			"dark":  {"i-bg": "bg", "i-card": "panel", "i-muted-bg": "bg-muted"},
		}},
		"embed_proposal.html": {embedProposalHTML, map[string]map[string]string{
			"light": {"i-input": "bg", "i-surface": "bg-subtle"},
			"dark":  {"i-input": "bg", "i-surface": "bg-muted"},
		}},
	} {
		for _, rule := range []struct{ mode, from, selector string }{
			{"light", "", ":root"},
			{"dark", darkMode, `:root:not([data-theme="light"])`},
			{"dark", "", `:root[data-theme="dark"]`},
		} {
			from := ""
			if rule.mode == "dark" {
				from = darkMode
			}
			bots, got := cssColors(t, string(botsNextCSS), from, "html.bots-next"), cssColors(t, doc.css, rule.from, rule.selector)
			for _, set := range []map[string]string{names, doc.also[rule.mode]} {
				for name, theirs := range set {
					if got[name] == "" || shortHex(got[name]) != shortHex(bots[theirs]) {
						t.Errorf("%s %s: --%s is %q, want the Bots pages' --%s %q", file, rule.selector, name, got[name], theirs, bots[theirs])
					}
				}
			}
		}
	}
}

// shortHex is a colour as a minifier may write it: #ffffff is #fff.
func shortHex(hex string) string {
	if len(hex) == 7 && hex[1] == hex[2] && hex[3] == hex[4] && hex[5] == hex[6] {
		return "#" + string([]byte{hex[1], hex[3], hex[5]})
	}
	return hex
}
