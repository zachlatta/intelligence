package web

import (
	"strings"
	"testing"
)

// Part D: When a post's title was shortened with "…" and its body starts with the full first
// sentence, Needs you shows the whole sentence smoothly and never repeats its start twice.
func TestNeedsYouDoesNotRepeatShortenedPostTitle(t *testing.T) {
	t.Parallel()
	shortTitle := "The boathouse by the north shore is free on Friday from nine until six, and the keeper will hold it…"
	fullBody := "The boathouse by the north shore is free on Friday from nine until six, and the keeper will hold it for you until noon.\n\nA day costs 120."
	want := "The boathouse by the north shore is free on Friday from nine until six, and the keeper will hold it for you until noon. A day costs 120."

	if got := needsYouText("decision", shortTitle, fullBody); got != want {
		t.Errorf("needsYouText(decision) =\n  %q\nwant:\n  %q", got, want)
	}
	if got := needsYouPost(shortTitle, fullBody); got != want {
		t.Errorf("needsYouPost =\n  %q\nwant:\n  %q", got, want)
	}
	if strings.Count(needsYouText("decision", shortTitle, fullBody), "The boathouse by the north shore") != 1 {
		t.Error("start of sentence was repeated in needsYouText")
	}

	// Normal short title + separate body stays unchanged.
	if got := needsYouText("decision", "Approve the booking?", "Friday costs 120."); got != "Approve the booking? Friday costs 120." {
		t.Errorf("normal decision = %q", got)
	}
}
