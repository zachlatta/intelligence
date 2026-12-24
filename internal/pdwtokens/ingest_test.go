package pdwtokens

import (
	"strings"
	"testing"
)

func TestParseIngest(t *testing.T) {
	t.Parallel()
	const key = "test-ingest-key-aaaaaaaaaaaaaaaaaaaaa"
	env := func(over map[string]string) func(string) string {
		m := map[string]string{"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_INGEST_SECRET": key, "DEVBOXES_PDW_INGEST_ACCOUNT": "person@example.com"}
		for k, v := range over {
			m[k] = v
		}
		return func(k string) string { return m[k] }
	}
	if c, err := ParseIngest(env(map[string]string{"DEVBOXES_PDW_INGEST_SECRET": "", "DEVBOXES_PDW_INGEST_ACCOUNT": ""})); err != nil || c != nil {
		t.Fatalf("unset: %v %v", c, err)
	}
	c, err := ParseIngest(env(nil))
	if err != nil || c == nil || c.BaseURL != "https://pdw.example.com" || c.Secret != key || c.Account != "person@example.com" {
		t.Fatalf("set: %v %v", c, err)
	}
	if c, err = ParseIngest(env(map[string]string{"DEVBOXES_PDW_URL": "https://other.example.com/"})); err != nil || c.BaseURL != "https://other.example.com" {
		t.Fatalf("own origin: %v %v", c, err)
	}
	for name, over := range map[string]map[string]string{
		"short key":            {"DEVBOXES_PDW_INGEST_SECRET": "short-ingest-key"},
		"key with a newline":   {"DEVBOXES_PDW_INGEST_SECRET": key + "\nPDW_SECRET_TOKEN=x"},
		"key with a quote":     {"DEVBOXES_PDW_INGEST_SECRET": key + `"`},
		"no url":               {"PDW_URL": ""},
		"http":                 {"PDW_URL": "http://pdw.example.com"},
		"no account":           {"DEVBOXES_PDW_INGEST_ACCOUNT": ""},
		"account with a space": {"DEVBOXES_PDW_INGEST_ACCOUNT": "person@example.com x"},
		"the issuer token":     {"DEVBOXES_PDW_ISSUER_TOKEN": key},
		"the voice memo key":   {"PDW_API_KEY": key},
		"the notify key":       {"PDW_NOTIFY_KEY": key},
		"the master token":     {"PDW_SECRET_TOKEN": key},
		"a named token":        {"PDW_SECRET_TOKEN": "one:another-token, two:" + key},
	} {
		c, err := ParseIngest(env(over))
		if err == nil || c != nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		for _, v := range []string{key, "short-ingest-key"} {
			if strings.Contains(err.Error(), v) {
				t.Errorf("%s: the error carries the key: %v", name, err)
			}
		}
	}
}
