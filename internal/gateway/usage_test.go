package gateway

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// manifest is T0.1's testdata/manifest.json: what a correct parser extracts from each fixture.
type manifest struct {
	Fixtures map[string]struct {
		Expect struct {
			Model string `json:"model"`
			Usage struct {
				InputTokens         int64 `json:"input_tokens"`
				CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
				CacheReadTokens     int64 `json:"cache_read_input_tokens"`
				OutputTokens        int64 `json:"output_tokens"`
			} `json:"usage"`
		} `json:"expect"`
		ExpectQuotaHeaders map[string]string `json:"expect_quota_headers"`
	} `json:"fixtures"`
}

func readManifest(t *testing.T) manifest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func gzipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// tapAll feeds body to a tap in small chunks, as a stream arrives, and returns what it parsed.
func tapAll(p *Provider, contentType, encoding string, body []byte, chunk int) (Usage, bool) {
	tp := newTap(p.newParser(), contentType, encoding, nil)
	for len(body) > 0 {
		n := min(chunk, len(body))
		tp.Write(body[:n])
		body = body[n:]
	}
	return tp.Close()
}

func TestAnthropicUsageMatchesFixtures(t *testing.T) {
	t.Parallel()
	m := readManifest(t)
	p := Anthropic(nil)
	for _, name := range []string{"anthropic/messages-tool-use.sse", "anthropic/messages-text.sse"} {
		want := m.Fixtures[name].Expect
		if want.Model == "" {
			t.Fatalf("%s: not in the manifest", name)
		}
		body := fixture(t, name)
		for _, enc := range []string{"", "gzip"} {
			in := body
			if enc == "gzip" {
				in = gzipped(t, body)
			}
			for _, chunk := range []int{1, 7, 4096} {
				u, ok := tapAll(p, "text/event-stream; charset=utf-8", enc, in, chunk)
				if !ok {
					t.Fatalf("%s %q chunk %d: parse did not complete", name, enc, chunk)
				}
				if u.Model != want.Model || u.InputTokens != want.Usage.InputTokens || u.CacheWriteTokens != want.Usage.CacheCreationTokens ||
					u.CacheReadTokens != want.Usage.CacheReadTokens || u.OutputTokens != want.Usage.OutputTokens {
					t.Errorf("%s %q chunk %d: usage %+v, want %+v", name, enc, chunk, u, want)
				}
				// Both captures cached for an hour (cache_creation.ephemeral_1h_input_tokens).
				if u.CacheWrite1hTokens != want.Usage.CacheCreationTokens || u.CacheWrite5mTokens != 0 {
					t.Errorf("%s %q chunk %d: cache writes 1h %d 5m %d, want %d and 0", name, enc, chunk, u.CacheWrite1hTokens, u.CacheWrite5mTokens, want.Usage.CacheCreationTokens)
				}
			}
		}
	}
	// The tool turn reports its thinking as part of its output.
	u, _ := tapAll(p, "text/event-stream", "", fixture(t, "anthropic/messages-tool-use.sse"), 4096)
	if u.ReasoningTokens != 165 {
		t.Errorf("reasoning tokens %d, want 165 (output_tokens_details.thinking_tokens)", u.ReasoningTokens)
	}
}

func TestAnthropicUsageFromAJSONResponse(t *testing.T) {
	t.Parallel()
	body := []byte(`{"id":"msg_1","type":"message","model":"claude-opus-5-5","usage":{"input_tokens":12,"cache_creation_input_tokens":3,"cache_read_input_tokens":40,"output_tokens":9}}`)
	u, ok := tapAll(Anthropic(nil), "application/json", "", body, 5)
	if !ok || u != (Usage{Model: "claude-opus-5-5", InputTokens: 12, CacheWriteTokens: 3, CacheReadTokens: 40, OutputTokens: 9}) {
		t.Fatalf("usage %+v ok %v", u, ok)
	}
}

// Cache writes are split by TTL (cache_creation), streamed or not; a message_delta that leaves the
// split out keeps message_start's.
func TestAnthropicUsageSplitsCacheWritesByTTL(t *testing.T) {
	t.Parallel()
	const usage = `"usage":{"input_tokens":2,"cache_creation_input_tokens":30,"cache_read_input_tokens":4,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":20},"output_tokens":1}`
	want := Usage{Model: "claude-test", InputTokens: 2, CacheWriteTokens: 30, CacheWrite5mTokens: 10, CacheWrite1hTokens: 20, CacheReadTokens: 4, OutputTokens: 1}
	u, ok := tapAll(Anthropic(nil), "application/json", "", []byte(`{"model":"claude-test",`+usage+`}`), 5)
	if !ok || u != want {
		t.Errorf("JSON: usage %+v ok %v, want %+v", u, ok, want)
	}
	stream := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-test\"," + usage + "}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"cache_creation_input_tokens\":30,\"output_tokens\":9}}\n\n"
	want.OutputTokens = 9
	if u, ok = tapAll(Anthropic(nil), "text/event-stream", "", []byte(stream), 7); !ok || u != want {
		t.Errorf("stream: usage %+v ok %v, want %+v", u, ok, want)
	}
}

func TestTapGivesUpOnAnEncodingItCannotRead(t *testing.T) {
	t.Parallel()
	u, ok := tapAll(Anthropic(nil), "text/event-stream", "br", []byte("not brotli"), 4)
	if ok || u != (Usage{}) {
		t.Fatalf("usage %+v ok %v: want no parse", u, ok)
	}
	// Garbage under a known encoding ends the parse, never the caller.
	if _, ok := tapAll(Anthropic(nil), "text/event-stream", "gzip", []byte("not gzip at all"), 3); ok {
		t.Fatal("parsed garbage as gzip")
	}
}

func TestAnthropicQuotaHeadersMatchFixture(t *testing.T) {
	t.Parallel()
	m := readManifest(t)
	const name = "anthropic/messages-oauth.exchange.json"
	want := m.Fixtures[name].ExpectQuotaHeaders
	if len(want) == 0 {
		t.Fatal("no expected quota headers in the manifest")
	}
	var ex struct {
		ResponseHeaders map[string]string `json:"response_headers"`
	}
	if err := json.Unmarshal(fixture(t, name), &ex); err != nil {
		t.Fatal(err)
	}
	h := http.Header{}
	for k, v := range ex.ResponseHeaders {
		h.Set(k, v)
	}
	got := Anthropic(nil).quota(h)
	if len(got) != len(want) {
		t.Errorf("quota headers %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for k := range got {
		if k == "anthropic-organization-id" || k == "anthropic-workspace-id" || k == "anthropic-routing-hint" {
			t.Errorf("account identifier %s kept as quota", k)
		}
	}
}
