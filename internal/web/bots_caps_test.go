package web

import (
	"strings"
	"testing"
)

// Bots get full PDW access without per-bot capability checkboxes: neither New bot nor a bot's
// settings has a PDW capabilities box, which are both forms of the app's script.
func TestBotFormsOmitPDWCapabilitiesBox(t *testing.T) {
	t.Parallel()
	for _, forbidden := range []string{`pdwCapabilities`, `PDW capabilities`, `pdw_read`, `skills_read`, `skills_write`} {
		if strings.Contains(string(botsNextJS), forbidden) {
			t.Errorf("the Bots app should not contain %q", forbidden)
		}
	}
}
