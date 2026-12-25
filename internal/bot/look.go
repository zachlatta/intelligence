package bot

import (
	"hash/fnv"
	"slices"
	"strings"
)

// A bot's character: one of 14 shapes in one of 11 colours, drawn with eyes by the Bots app
// (internal/web/ts/bots_next/mascot_shapes.ts) and the Android app (Mascot.kt). bots.avatar_shape and
// bots.avatar_color hold what was chosen, "" for what comes from the slug.

// AvatarShapes are the shapes a bot can have, in the order the pages offer them.
var AvatarShapes = []string{"orb", "cloud", "squircle", "spark", "clover", "heart", "flower", "drop", "pill", "tri", "house", "burst", "hex", "flake"}

// AvatarColors are the colours a bot can have, in the order the pages offer them.
var AvatarColors = []string{"white", "earth", "coral", "orange", "amber", "emerald", "teal", "blue", "violet", "pink", "slate"}

// Look is the character of a bot: the shape and colour chosen for it, and for what was not (or is not known
// here) the primary bot's white orb, or one picked from its slug, the same every time and never white
// or slate, the first and the last colour. The
// pages and the Android app pick alike.
func Look(shape, color, slug string, primary bool) (string, string) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(slug))
	n := h.Sum32()
	shapes, colors := uint32(len(AvatarShapes)), uint32(len(AvatarColors)-2) // #nosec G115 -- short lists
	if !slices.Contains(AvatarShapes, shape) {
		if shape = "orb"; !primary {
			shape = AvatarShapes[n%shapes]
		}
	}
	if !slices.Contains(AvatarColors, color) {
		if color = "white"; !primary {
			color = AvatarColors[1+n/shapes%colors]
		}
	}
	return shape, color
}

// checkLook checks b's shape and colour: ones there are, or "".
func checkLook(b *Bot) error {
	b.AvatarShape, b.AvatarColor = strings.TrimSpace(b.AvatarShape), strings.TrimSpace(b.AvatarColor)
	if b.AvatarShape != "" && !slices.Contains(AvatarShapes, b.AvatarShape) {
		return bad("avatarShape is %s, or empty for the one from its slug, not %q", strings.Join(AvatarShapes, ", "), b.AvatarShape)
	}
	if b.AvatarColor != "" && !slices.Contains(AvatarColors, b.AvatarColor) {
		return bad("avatarColor is %s, or empty for the one from its slug, not %q", strings.Join(AvatarColors, ", "), b.AvatarColor)
	}
	return nil
}
