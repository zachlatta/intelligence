package web

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

// TestCharactersAreTheSameEverywhere: the server, the Bots app and the Android app have the same shapes and
// colours in the same order (which one a slug gives goes by it), the two apps draw the same outlines with the
// same face, and the Android app's colours are the Bots app's dark ones.
func TestCharactersAreTheSameEverywhere(t *testing.T) {
	t.Parallel()
	read := func(path ...string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(path...))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	type character struct{ name, path, face string }
	names := func(cs []character) (out []string) {
		for _, c := range cs {
			out = append(out, c.name)
		}
		return out
	}

	ts := read("ts", "bots_next", "mascot_shapes.ts")
	var web, phone []character
	for _, m := range regexp.MustCompile(`(?m)^  (\w+): \{ d: "([^"]+)", face: \[([^\]]+)\], tilt: ([^ ]+) \}`).FindAllStringSubmatch(ts, -1) {
		web = append(web, character{m[1], m[2], m[3] + ", " + m[4]})
	}
	if !slices.Equal(names(web), bot.AvatarShapes) {
		t.Errorf("the Bots app's shapes are %v, want %v", names(web), bot.AvatarShapes)
	}
	quoted := func(s string) (out []string) {
		for _, m := range regexp.MustCompile(`"([^"]*)"`).FindAllStringSubmatch(s, -1) {
			out = append(out, m[1])
		}
		return out
	}
	list := regexp.MustCompile(`COLORS = \[([^\]]+)\]`).FindString(ts)
	if got := quoted(list); !slices.Equal(got, bot.AvatarColors) {
		t.Errorf("the Bots app's colours are %v, want %v", got, bot.AvatarColors)
	}

	kt := read("..", "..", "android", "app", "src", "main", "java", "com", "zachlatta", "intelligence", "Mascot.kt")
	for _, m := range regexp.MustCompile(`(?s)"(\w+)" to Shape\((.*?),\n\s+([^"\n]+),\n\s+\)`).FindAllStringSubmatch(kt, -1) {
		phone = append(phone, character{m[1], strings.Join(quoted(m[2]), ""), strings.ReplaceAll(m[3], "f", "")})
	}
	if !slices.Equal(phone, web) {
		t.Errorf("the Android app draws\n%v\nand the Bots app\n%v", phone, web)
	}
	css := read("ts", "bots_next", "mascot.css")
	dark := cssColors(t, css, "@media (prefers-color-scheme: dark)", ".bots-next-body")
	var colors []string
	for _, m := range regexp.MustCompile(`"(\w+)" to 0xFF([0-9A-F]{6})`).FindAllStringSubmatch(kt, -1) {
		colors = append(colors, m[1])
		if want := dark["mascot-"+m[1]]; !strings.EqualFold("#"+m[2], want) {
			t.Errorf("the Android app's %s is #%s, want %s", m[1], m[2], want)
		}
	}
	if !slices.Equal(colors, bot.AvatarColors) {
		t.Errorf("the Android app's colours are %v, want %v", colors, bot.AvatarColors)
	}
}
