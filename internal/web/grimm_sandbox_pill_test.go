package web

import (
	"bytes"
	"strings"
	"testing"
)

func TestGrimmSandboxPillHiddenWhenNoSandbox(t *testing.T) {
	t.Parallel()
	if !strings.Contains(string(grimmCSS), ".g-sandbox[hidden]") {
		t.Fatalf("grimm.css must define .g-sandbox[hidden] { display: none } so the hidden attribute overrides display: inline-flex")
	}

	var nonSandbox bytes.Buffer
	if err := grimmTmpl.Execute(&nonSandbox, map[string]any{
		"Title":          "Grimm",
		"Nav":            "/grimm",
		"Session":        "00000000-0000-4000-8000-000000000001",
		"CurrentStatus":  "active",
		"CurrentSandbox": false,
		"CapLimit":       20,
	}); err != nil {
		t.Fatalf("render non-sandbox grimmPage: %v", err)
	}
	html := nonSandbox.String()
	if !strings.Contains(html, `id="g-sandbox" data-status="" hidden`) {
		t.Errorf("non-sandbox session should render #g-sandbox with hidden attribute; got:\n%s", html)
	}
	if strings.Contains(html, "Starting sandbox…") {
		t.Errorf("non-sandbox session must not render 'Starting sandbox…' label")
	}

	var sandbox bytes.Buffer
	if err := grimmTmpl.Execute(&sandbox, map[string]any{
		"Title":                "Grimm",
		"Nav":                  "/grimm",
		"Session":              "00000000-0000-4000-8000-000000000002",
		"CurrentStatus":        "active",
		"CurrentSandbox":       true,
		"CurrentSandboxStatus": "pending",
		"CapLimit":             20,
	}); err != nil {
		t.Fatalf("render sandbox grimmPage: %v", err)
	}
	sbxHTML := sandbox.String()
	if strings.Contains(sbxHTML, `id="g-sandbox" data-status="pending" hidden`) {
		t.Errorf("sandbox session should not hide #g-sandbox")
	}
	if !strings.Contains(sbxHTML, "Starting sandbox…") {
		t.Errorf("pending sandbox session should render 'Starting sandbox…' label")
	}
}
