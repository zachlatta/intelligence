package agenttext

import (
	"errors"
	"strings"
	"testing"
)

func TestCredentialPatternsAndSafeReferences(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, text string
		reject     bool
	}{
		{"PDW minimum", "pdw_" + strings.Repeat("a", 12) + "_" + strings.Repeat("x", 30), true},
		{"PDW maximum ID", "pdw_" + strings.Repeat("z", 24) + "_" + strings.Repeat("X_-", 20), true},
		{"host key", "ibk_" + strings.Repeat("a", 43), true},
		{"bot device alert key", "ibak_" + strings.Repeat("k", 43), true},
		{"bot device alert key in header", "Authorization: Bearer ibak_" + strings.Repeat("k-_9", 10) + "abc", true},
		{"short bot device alert key", "ibak_" + strings.Repeat("k", 42), false},
		{"MCP key", "imcp_" + strings.Repeat("b", 43), true},
		{"workflow API key", "iwfk_" + strings.Repeat("c", 43), true},
		{"run credential", "irt_" + strings.Repeat("e", 43), true},
		{"gateway token", "igt_" + strings.Repeat("f-_9", 10) + "abc", true},
		{"gateway token in env", "ANTHROPIC_AUTH_TOKEN=igt_" + strings.Repeat("g", 43) + "\n", true},
		{"run credential in a path", "/run/intelligence/irt_" + strings.Repeat("h", 43), true},
		{"short run credential", "irt_" + strings.Repeat("e", 42), false},
		{"identifier ending in irt", "shirt_" + strings.Repeat("size_and_colour", 4), false},
		{"identifier ending in igt", "budget_ledgigt_" + strings.Repeat("x", 50), false},
		{"run token file reference", "Read /run/intelligence/run-token through agent.sock", false},
		{"short non-key", "pdw_" + strings.Repeat("a", 11) + "_" + strings.Repeat("x", 30), false},
		{"env reference", "Read PDW_TOKEN_FILE from your environment", false},
		{"file reference", "Use the 0600 file .factory-scratch/access-key", false},
		{"key inside long text", strings.Repeat("plain words ", 2000) + "iwfk_" + strings.Repeat("d", 43) + " more", true},
		{"prefix without a key", strings.Repeat("ibk_ ibak_ imcp_x iwfk_ pdw_y irt_ igt_z ", 50), false},
		{"long text without any prefix", strings.Repeat(`{"kind":"send_message","text":"hello"} `, 2000), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if redacted := Redact(tc.text); (redacted != tc.text) != tc.reject || Validate(redacted) != nil {
				t.Errorf("Redact leaves %q", redacted)
			}
			got, err := Checked(tc.text)
			if errors.Is(err, ErrCredential) != tc.reject {
				t.Fatal("incorrect credential classification")
			}
			if tc.reject {
				if got != "" || strings.Contains(err.Error(), tc.text) {
					t.Fatal("refusal disclosed the credential")
				}
			} else if err != nil || got != tc.text {
				t.Fatal("safe reference changed")
			}
		})
	}
}
