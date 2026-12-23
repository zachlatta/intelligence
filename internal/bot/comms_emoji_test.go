package bot

import "testing"

func TestAReactionIsOneEmoji(t *testing.T) {
	t.Parallel()
	for _, e := range []string{"✅", "👀", "👍", "❤️", "❤", "🎉", "❓", "👍🏽", "👩‍💻", "👩🏽‍❤️‍💋‍👨🏿", "👨‍👩‍👧‍👦", "🏳️‍🌈", "🇺🇳", "1️⃣", "#️⃣", "💯", "⏳", "🫡", "🚀"} {
		if !isEmoji(e) {
			t.Errorf("%q (%+q) is refused", e, e)
		}
	}
	for _, e := range []string{"", " ", "a", "owner;", "ok", "é", "是", "1", "#", "*", ";", ":", "™", "©", "ℹ️", "Ⓜ️", "🅾️", "🆗", "✅✅", "✅ ", " ✅", "✅a", "✅;", "✅\n", "✅\r", "✅\u2028", "✅\u2029", "\u200b", "\u200d", "\ufe0f", "✅\u200b", "✅\u200d", "\u200d✅", "✅\ufe0f\ufe0f",
		"✅\u202e", "\u20e3", "1\ufe0f", "🇺", "🇺🇳🇺", "🏴\U000E0067\U000E007F", "👨‍👩‍👧‍👦‍👦", "\xff", "✅\x00"} {
		if isEmoji(e) {
			t.Errorf("%q (%+q) is taken for an emoji", e, e)
		}
	}
}
