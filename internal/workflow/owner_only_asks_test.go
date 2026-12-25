package workflow

import "testing"

// TestOwnerOnlyBlockedByLine: the reason only Zach can answer is read back from an ask's note by the
// very line askBlockedBy put there, wherever another ask or a broken hold carries it.
func TestOwnerOnlyBlockedByLine(t *testing.T) {
	t.Parallel()
	for _, by := range BlockedByReasons {
		line, err := blockedByLine(by, "the brief is unclear")
		if err != nil {
			t.Fatal(err)
		}
		want := ""
		if OwnerOnlyBlockedBy(by) {
			want = by
		}
		for name, note := range map[string]string{
			"first":        line + "\n\nMay I go on?",
			"carried":      "Which region?\n\n---\n\n**Still open, asked earlier for step 3 (Land):**\n\n" + line + "\n\nMay I go on?",
			"after a hold": brokenHold + "it failed.** Approve again." + brokenHoldEnd + line + "\n\nMay I go on?",
			"crlf":         line + "\r\n\r\nMay I go on?",
		} {
			if got := ownerOnlyReasonIn(note); got != want {
				t.Errorf("%s, %s: ownerOnlyReasonIn = %q, want %q", by, name, got, want)
			}
		}
	}
	for _, note := range []string{"", "Is this about money?", "The money (spending money) is fine.", "He said **Blocked by:** money (spending money) before."} {
		if got := ownerOnlyReasonIn(note); got != "" {
			t.Errorf("ownerOnlyReasonIn(%q) = %q, want none", note, got)
		}
	}
}
