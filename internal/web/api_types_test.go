package web

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var updateAPITypes = flag.Bool("update-api-types", false, "rewrite internal/web/ts/api/types.gen.ts from Go structs")

// TestAPITypesGen checks that internal/web/ts/api/types.gen.ts matches the TypeScript
// definitions generated from the Go JSON/SSE wire structs. If a Go struct or JSON tag
// changes without regenerating types.gen.ts, this test fails immediately.
//
// Run `go test ./internal/web -run TestAPITypesGen -update-api-types` (or `make gen-web-types`)
// after changing any registered Go API or SSE struct.
func TestAPITypesGen(t *testing.T) {
	t.Parallel()
	got, err := generateAPITypesTS()
	if err != nil {
		t.Fatalf("generateAPITypesTS: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("generateAPITypesTS returned empty output")
	}

	// Spot-check that key interfaces and discriminated SSE unions are emitted.
	for _, want := range []string{
		"export interface SQLRequest",
		"export interface SQLResponse",
		"export interface UploadAttachmentRequest",
		"export interface UploadAttachmentResponse",
		"export interface MarkWhatsNewSeenRequest",
		"export interface PageLoadReport",
		"export interface ResolveLoginIncidentRequest",
		"export interface SavePushSubscriptionRequest",
		"export interface GrimmCreateSessionRequest",
		"export interface GrimmCreateSessionResponse",
		"export interface GrimmUpdateSessionRequest",
		"export interface GrimmMessageRequest",
		"export interface GrimmMessageResponse",
		"export interface GrimmStreamStateEvent",
		"export interface GrimmStreamThreadEvent",
		"export interface GrimmThreadDelta",
		"export interface GrimmWorkerStreamEntriesEvent",
		"export type GrimmSessionSSEEvent =",
		"export type GrimmWorkerSSEEvent =",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("generated types.gen.ts missing %q", want)
		}
	}

	target := filepath.Join("ts", "api", "types.gen.ts")
	if *updateAPITypes {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(target), err)
		}
		if err := os.WriteFile(target, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", target, err)
		}
		return
	}

	committed, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read %s (run `make gen-web-types` to create it): %v", target, err)
	}
	if !bytes.Equal(committed, got) {
		t.Fatalf("%s is out of date with Go API/SSE structs; run `make gen-web-types` to update it", target)
	}
}

// TestAPITypesJSONRoundTrip verifies that wire structs marshal with the exact JSON keys
// expected by the browser and existing server tests.
func TestAPITypesJSONRoundTrip(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(grimmWorktreeDiffResponse{CommandID: "cmd-1", NoWorkspace: false})
	if err != nil {
		t.Fatalf("marshal grimmWorktreeDiffResponse: %v", err)
	}
	if string(b) != `{"commandId":"cmd-1"}` {
		t.Errorf("grimmWorktreeDiffResponse = %s, want {\"commandId\":\"cmd-1\"}", b)
	}

	b, err = json.Marshal(grimmWorktreeDiffResponse{CommandID: "", NoWorkspace: true})
	if err != nil {
		t.Fatalf("marshal grimmWorktreeDiffResponse (no workspace): %v", err)
	}
	if string(b) != `{"commandId":"","noWorkspace":true}` {
		t.Errorf("grimmWorktreeDiffResponse (no workspace) = %s, want {\"commandId\":\"\",\"noWorkspace\":true}", b)
	}

	b, err = json.Marshal(grimmStreamThreadEvent{
		Items: []json.RawMessage{json.RawMessage(`{"item_id":"1"}`)},
		Reset: true,
		More:  false,
	})
	if err != nil {
		t.Fatalf("marshal grimmStreamThreadEvent: %v", err)
	}
	if strings.Contains(string(b), `"deltas"`) {
		t.Errorf("grimmStreamThreadEvent unexpectedly included empty deltas: %s", b)
	}
}
