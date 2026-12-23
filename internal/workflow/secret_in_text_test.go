package workflow

import "testing"

func TestSecretInText(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		text, value string
		want        bool
	}{
		"same":                              {"key: a-secret.", "a-secret", true},
		"CRLF text, LF value":               {"key:\r\none\r\ntwo\r\n", "one\ntwo", true},
		"LF text, CRLF value":               {"key:\none\ntwo", "one\r\ntwo\r\n", true},
		"value with outer whitespace":       {"a-secret", " \ta-secret\n\n", true},
		"not repeated":                      {"one two", "one\ntwo", false},
		"short, as before":                  {"the pin is 1234", "1234", false},
		"short but for whitespace":          {"the pin is 1234", "1234\n\n", false},
		"short, its whitespace in the text": {"pin 1234  here", " 1234 ", true},
		"empty":                             {"text", "", false},
	} {
		if got := secretInText(tc.text, tc.value); got != tc.want {
			t.Errorf("%s: secretInText(%q, %q) = %v, want %v", name, tc.text, tc.value, got, tc.want)
		}
	}
}
