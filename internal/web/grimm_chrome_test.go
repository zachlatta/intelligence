package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestManifestDisplayOverrideAndWCOStyles(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)

	rec := get(t, h, "/manifest.webmanifest", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest: %d", rec.Code)
	}
	var m struct {
		Display         string   `json:"display"`
		DisplayOverride []string `json:"display_override"`
		ThemeColor      string   `json:"theme_color"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if len(m.DisplayOverride) != 2 || m.DisplayOverride[0] != "window-controls-overlay" || m.DisplayOverride[1] != "standalone" {
		t.Errorf("display_override = %v, want [window-controls-overlay standalone]", m.DisplayOverride)
	}

	css := readWebFile(t, "ui.css")
	for _, want := range []string{
		"@media (display-mode: window-controls-overlay)",
		"env(titlebar-area-height",
		"env(titlebar-area-x",
		"env(titlebar-area-width",
		"-webkit-app-region: drag",
		"-webkit-app-region: no-drag",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("ui.css misses WCO rule %q", want)
		}
	}
}

func TestPageSwitcherAndShortcuts(t *testing.T) {
	t.Parallel()
	h, _ := cmdServer(t)
	c := signInAs(t, h)

	// Switcher appears on every signed-in page, with Proposals badge slot and nav.js loaded.
	for _, tc := range []struct {
		path, label string
	}{
		{"/", "Grimm"},
		{"/hosts", "Hosts"},
		{"/workflows", "Workflows"},
		{"/workflow-proposals", "Proposals"},
		{"/schedules", "Schedules"},
		{"/usage", "Plans"},
		{"/resources", "Host monitoring"},
		{"/whats-new", "What's New"},
		{"/account", "Account"},
	} {
		rec := call(t, h, http.MethodGet, tc.path, "", nil, c)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", tc.path, rec.Code)
		}
		page := rec.Body.String()
		for _, want := range []string{
			`src="/nav.js"`,
			`id="nav-sw-btn"`,
			`id="nav-sw-proposals"`,
			`id="nav-menu"`,
			`class="nav-sw-label">` + tc.label + `<`,
		} {
			if !strings.Contains(page, want) {
				t.Errorf("%s misses %q", tc.path, want)
			}
		}
	}

	// nav.js is served and handles ⌘1-8 (Ctrl on non-Mac) while ignoring typing in inputs.
	navRec := get(t, h, "/nav.js", nil)
	if navRec.Code != http.StatusOK || !strings.Contains(navRec.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("/nav.js: %d %q", navRec.Code, navRec.Header().Get("Content-Type"))
	}

	node := requireNode(t)
	const harness = `
const assert = require("assert"), fs = require("fs");
const src = fs.readFileSync(process.argv[1], "utf8");
const platform = process.argv[2];
const listeners = {};
const links = [
  { href: "/", dataset: { shortcut: "1", kbd: "⌘1" }, getAttribute: (k) => k === "href" ? "/" : null },
  { href: "/hosts", dataset: { shortcut: "2", kbd: "⌘2" }, getAttribute: (k) => k === "href" ? "/hosts" : null },
  { href: "/workflow-proposals", dataset: { shortcut: "4", kbd: "⌘4" }, getAttribute: (k) => k === "href" ? "/workflow-proposals" : null },
];
const menu = {
  hidden: true,
  querySelectorAll: () => links,
  querySelector: (sel) => {
    const m = sel.match(/data-shortcut="(\d)"/);
    return m ? links.find((l) => l.dataset.shortcut === m[1]) || null : null;
  },
  contains: () => false,
};
const btn = {
  attrs: {},
  setAttribute(k, v) { this.attrs[k] = v; },
  addEventListener(k, fn) { (listeners["btn:" + k] ||= []).push(fn); },
  focus() {},
};
const wrap = { contains: () => false };
let navTo = "";
Object.defineProperty(global, "navigator", { value: { platform, userAgent: platform }, configurable: true });
global.location = { get href() { return navTo; }, set href(v) { navTo = v; } };
global.document = {
  readyState: "complete",
  activeElement: null,
  getElementById: (id) => ({ "nav-sw-btn": btn, "nav-menu": menu, "nav-sw": wrap })[id] || null,
  addEventListener(k, fn) { (listeners["doc:" + k] ||= []).push(fn); },
};
eval(src);

function fireKey(opts) {
  let prevented = false;
  const ev = Object.assign({
    key: "2", metaKey: false, ctrlKey: false, altKey: false, shiftKey: false,
    defaultPrevented: false, target: { tagName: "BODY", isContentEditable: false, closest: () => null },
    preventDefault() { prevented = true; },
  }, opts);
  for (const fn of listeners["doc:keydown"] || []) fn(ev);
  return prevented;
}

const isMac = /Mac/i.test(platform);
// Typing inside an input, textarea, select, or contenteditable must NOT navigate.
for (const target of [
  { tagName: "INPUT", isContentEditable: false, closest: () => null },
  { tagName: "TEXTAREA", isContentEditable: false, closest: () => null },
  { tagName: "SELECT", isContentEditable: false, closest: () => null },
  { tagName: "DIV", isContentEditable: true, closest: () => ({}) },
]) {
  navTo = "";
  const p = fireKey({ key: "2", metaKey: isMac, ctrlKey: !isMac, target });
  assert.strictEqual(p, false, "should not preventDefault in " + target.tagName);
  assert.strictEqual(navTo, "", "should not navigate while typing in " + target.tagName);
}

// Pressing Cmd+2 (Mac) or Ctrl+2 (non-Mac) outside an input navigates to /hosts.
navTo = "";
const p = fireKey({ key: "2", metaKey: isMac, ctrlKey: !isMac });
assert.strictEqual(p, true, "expected preventDefault");
assert.strictEqual(navTo, "/hosts", "expected navigation to /hosts, got " + navTo);

// Non-Mac updates kbd labels to Ctrl+N.
if (!isMac) {
  assert.strictEqual(links[1].dataset.kbd, "Ctrl+2");
}
console.log("ok");
`
	for _, plat := range []string{"MacIntel", "Linux x86_64"} {
		out, err := exec.Command(node, "-e", harness, "dist/nav.js", plat).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "ok" {
			t.Fatalf("nav.js (%s): %v\n%s", plat, err, out)
		}
	}
}

func TestGrimmSingleRowHeaderAndComposerMicOrder(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	d := h.(*testServer).d
	srv := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = "k" })
	id, _ := readySession(t, srv)

	page := get(t, srv, "/grimm/"+id, nil).Body.String()
	// Single merged header on Grimm session page.
	if n := strings.Count(page, "<header "); n != 1 {
		t.Errorf("Grimm session page has %d <header> elements, want 1", n)
	}
	bar := gBar(t, page)
	if !strings.Contains(bar, "topbar") {
		t.Errorf("Grimm header should carry both g-bar and topbar classes:\n%s", bar)
	}
	if strings.Contains(bar, `title="Start another session"`) {
		t.Errorf("Grimm header still has standalone + New button:\n%s", bar)
	}
	// Sandbox icon lives inside #g-chip and stays hidden for non-sandbox sessions.
	chipStart := strings.Index(bar, `id="g-chip"`)
	sbxStart := strings.Index(bar, `id="g-sandbox"`)
	if chipStart < 0 || sbxStart < 0 || sbxStart < chipStart {
		t.Errorf("#g-sandbox should be inside #g-chip")
	}
	// Model lives inside #g-pill.
	pillStart := strings.Index(bar, `id="g-pill"`)
	modelStart := strings.Index(bar, `id="g-model"`)
	if pillStart < 0 || modelStart < 0 || modelStart < pillStart {
		t.Errorf("#g-model should be inside #g-pill")
	}
	// Archive all and End session live inside #g-more-pop.
	moreStart := strings.Index(bar, `id="g-more-pop"`)
	archStart := strings.Index(bar, `id="g-archive-all"`)
	endStart := strings.Index(bar, `id="g-end-session"`)
	if moreStart < 0 || archStart < moreStart || endStart < moreStart {
		t.Errorf("#g-archive-all and #g-end-session should be inside #g-more-pop")
	}

	// Hint line folded into placeholder; no separate #g-hint element.
	if strings.Contains(page, `id="g-hint"`) {
		t.Errorf("Grimm page should fold #g-hint into the textarea placeholder")
	}

	// The connection state shows on the header (.g-bar.is-disconnected), so there is no
	// always-hidden #g-conn dot left behind, and no rule for the old plan footer.
	if strings.Contains(page, `id="g-conn"`) {
		t.Errorf("Grimm header still carries the always-hidden #g-conn dot")
	}
	for _, f := range []string{"grimm.css", "dist/grimm.js"} {
		if src := readWebFile(t, f); strings.Contains(src, "g-conn") || strings.Contains(src, "g-q-foot") {
			t.Errorf("%s still references the removed g-conn dot or g-q-foot plan footer", f)
		}
	}

	// Composer action order: attach -> stop -> send -> mic (right-most).
	actionsStart := strings.Index(page, `id="g-actions"`)
	if actionsStart < 0 {
		t.Fatal("missing #g-actions")
	}
	actions := page[actionsStart : actionsStart+1200]
	attachIdx := strings.Index(actions, `id="g-attach-btn"`)
	stopIdx := strings.Index(actions, `id="g-stop"`)
	sendIdx := strings.Index(actions, `id="g-send"`)
	micIdx := strings.Index(actions, `id="dictate"`)
	if !(attachIdx >= 0 && attachIdx < stopIdx && stopIdx < sendIdx && sendIdx < micIdx) {
		t.Errorf("composer action order want attach < stop < send < dictate, got attach=%d stop=%d send=%d dictate=%d", attachIdx, stopIdx, sendIdx, micIdx)
	}

	// CSS: .g-bar never wraps, phone composer buttons are >= 44px (2.75rem).
	css := readWebFile(t, "grimm.css")
	if !strings.Contains(css, "flex-wrap: nowrap") {
		t.Errorf("grimm.css should set flex-wrap: nowrap on .g-bar")
	}
	if !strings.Contains(css, "2.75rem") {
		t.Errorf("grimm.css should size phone composer tap targets to at least 44px (2.75rem)")
	}
}

func TestGrimmPhoneOverflowPopoversNotHiddenByWrapper(t *testing.T) {
	t.Parallel()
	css := readWebFile(t, "grimm.css")
	js := readWebFile(t, "dist/grimm.js")

	const mobileMarker = "@media (max-width: 780px) {"
	idx := strings.Index(css, mobileMarker)
	if idx < 0 {
		t.Fatalf("grimm.css misses %q", mobileMarker)
	}
	mobileCSS := css[idx:]

	// Wrapper containers holding #g-cap-pop and .g-host-card must NOT be display:none on phones.
	for _, bad := range []string{".g-cap-wrap, .g-bar > .g-host, .g-pill-model { display: none", ".g-cap-wrap { display: none", ".g-host { display: none"} {
		if strings.Contains(mobileCSS, bad) {
			t.Errorf("phone CSS must not hide popover wrapper with %q", bad)
		}
	}
	for _, want := range []string{
		".g-bar .g-cap, .g-bar .g-host-btn { display: none; }",
		".g-bar > .g-cap-wrap, .g-bar > .g-host:not([hidden]) { position: absolute; width: 0; height: 0; }",
	} {
		if !strings.Contains(mobileCSS, want) {
			t.Errorf("phone CSS misses %q", want)
		}
	}

	if !strings.Contains(css, "backdrop-filter: none") {
		t.Errorf("grimm.css .g-bar must disable backdrop-filter so position:fixed mobile popovers anchor to the viewport")
	}
	// openCapPopover must fall back to .g-bar's bottom when #g-cap is hidden, and overflow menu
	// clicks must stopPropagation so document click handlers don't immediately close the popover.
	if !strings.Contains(js, `r.height > 0 ? r.bottom`) {
		t.Errorf("grimm.js openCapPopover should fall back to .g-bar bottom when #g-cap is hidden")
	}
}

func TestGrimmHostMeterTextOnlyAtWarnOrCrit(t *testing.T) {
	t.Parallel()
	node := requireNode(t)
	run := func(row string) string {
		t.Helper()
		out, err := exec.Command(node, "-e", grimmHostHarness, "grimm_host.js", row).CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		var res struct{ HTML string }
		if err := json.Unmarshal(out, &res); err != nil {
			t.Fatalf("decode: %v\n%s", err, out)
		}
		btnEnd := strings.Index(res.HTML, "</button>")
		if btnEnd < 0 {
			t.Fatalf("no trigger button in %s", res.HTML)
		}
		return res.HTML[:btnEnd]
	}

	calmRow := `{
		"session_id": "00000000-0000-4000-8000-000000000001",
		"host": "calm-box",
		"host_online": true,
		"has_reading": true,
		"minute": "2026-11-27T23:14:40Z",
		"fresh": true,
		"cpus": 8,
		"cpu_avg_pct": 12.0,
		"mem_used_frac": 0.42,
		"disk_used_frac": 0.35,
		"load1_per_cpu": 0.2,
		"filesystems": [],
		"recent_ooms": [],
		"session_agents": []
	}`
	calmBtn := run(calmRow)
	for _, bad := range []string{"CPU", "MEM", "DSK", "12%", "42%", "35%"} {
		if strings.Contains(calmBtn, ">"+bad+"<") {
			t.Errorf("calm trigger button should not render metric text %q:\n%s", bad, calmBtn)
		}
	}

	warnDiskRow := strings.Replace(calmRow, `"disk_used_frac": 0.35`, `"disk_used_frac": 0.76`, 1)
	warnBtn := run(warnDiskRow)
	if !strings.Contains(warnBtn, "DSK") || !strings.Contains(warnBtn, "76%") {
		t.Errorf("warn trigger button should show DSK 76%%:\n%s", warnBtn)
	}
	if strings.Contains(warnBtn, ">12%<") || strings.Contains(warnBtn, ">42%<") {
		t.Errorf("warn trigger button should omit ok metric values:\n%s", warnBtn)
	}
}

// TestGrimmChromeBrowser boots a local seeded Intelligence instance with throwaway data and runs
// the Playwright capture script at GRIMM_CHROME_SCRIPT. Skipped unless GRIMM_CHROME_SCRIPT is set.
func TestGrimmChromeBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_CHROME_SCRIPT")
	if script == "" {
		t.Skip("GRIMM_CHROME_SCRIPT not set")
	}
	d := dbtest.New(t)
	aai := fakeAssemblyAI(t, "demo-key", "demo-tok")
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = "demo-key"; c.AssemblyAITokenURL = aai.URL })
	id, stream := readySession(t, h)

	// Mark session as sandboxed (running) with realistic title.
	if _, err := d.Owner.Exec(t.Context(), `
		UPDATE grimm_sessions
		SET title = 'desk', container = true, container_image = 'intelligence-sandbox:latest',
		    container_status = 'running', container_id = 'a1b2c3d4e5f6'
		WHERE id = $1`, id); err != nil {
		t.Fatalf("update session sandbox: %v", err)
	}

	// Seed a user message and manager transcript.
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+id+"/messages", `{"text":"Audit the build pipeline and tighten the Grimm header chrome"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("message: %d %s", rec.Code, rec.Body)
	}
	mgr := stream.command()
	succeed(t, stream, mgr, `{"agentId":"mgr-1"}`)

	rep := wfReport()
	rep.Paseo.Providers = []hostclient.Provider{
		{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5"}}},
		{Name: "codex", Available: true, Models: []hostclient.Model{{ID: "gpt-5.4"}}},
		{Name: "antigravity", Available: true, Models: []hostclient.Model{{ID: "gemini-4-neon-medium"}}},
	}
	now := time.Now()
	rep.Paseo.Agents = append(rep.Paseo.Agents,
		hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Model: "claude-opus-5-5", Status: "idle", CreatedAt: now},
		hostclient.Agent{ID: "w-1", WorkspaceID: "w-app", Provider: "claude", Model: "claude-opus-5-5", Status: "running", CreatedAt: now},
		hostclient.Agent{ID: "w-2", WorkspaceID: "w-app", Provider: "codex", Model: "gpt-5.4", Status: "idle", CreatedAt: now},
	)
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	// Seed workers.
	for _, stmt := range []string{
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, host, agent_id, status, task)
		 SELECT id, account_id, 'nova', 'builder', 'claude', 'claude-opus-5-5', host, 'w-1', 'running', 'Implement single-row WCO topbar and compact Plans rows' FROM grimm_sessions WHERE id = $1`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, host, agent_id, status, task)
		 SELECT id, account_id, 'hermes', 'researcher', 'codex', 'gpt-5.4', host, 'w-2', 'idle', 'Measure chrome height before and after across desktop and phone' FROM grimm_sessions WHERE id = $1`,
	} {
		if _, err := d.Owner.Exec(t.Context(), stmt, id); err != nil {
			t.Fatalf("seed worker: %v", err)
		}
	}

	// Seed manager transcript.
	batch := hostclient.TranscriptBatch{Host: "host-1", AgentID: "mgr-1", Epoch: "e1", Replace: true, Entries: []hostclient.TranscriptEntry{
		{SeqStart: 1, SeqEnd: 1, At: now.Add(-2 * time.Minute), Item: json.RawMessage(`{"type":"user_message","text":"Audit the build pipeline and tighten the Grimm header chrome"}`)},
		{SeqStart: 2, SeqEnd: 2, At: now.Add(-110 * time.Second), Item: json.RawMessage(`{"type":"tool_call","name":"Bash","status":"completed","detail":{"type":"shell","command":"intelligence grimm ctl hire --role builder --name nova","output":"hired nova (builder) on claude/claude-opus-5-5"}}`)},
		{SeqStart: 3, SeqEnd: 3, At: now.Add(-90 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"I hired **nova** to tighten the top chrome into a single 40 px WCO-aware row and move the composer mic to the bottom-right corner.\n\n**hermes** is measuring desktop and phone viewport heights to verify the ~125 px chat gain."}`)},
	}}
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &batch}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	// Seed host resources (CPU 14% ok, MEM 48% ok, DSK 78% warn so DSK 78% appears).
	f64 := func(v float64) *float64 { return &v }
	hostRep := resources.Report{
		Minutes: []resources.Minute{{
			Minute:           now.UTC().Truncate(time.Minute),
			Samples:          12,
			CPUs:             16,
			CPUAvgPct:        f64(14.0),
			CPUMaxPct:        f64(28.0),
			Load1:            1.6,
			Load5:            1.4,
			Load15:           1.2,
			MemTotal:         64 << 30,
			MemAvailableMin:  33 << 30,
			DiskTotal:        500 << 30,
			DiskAvailableMin: 110 << 30,
			Filesystems: []resources.Filesystem{
				{Mount: "/", Device: "/dev/nvme0n1p1", Type: "ext4", Total: 500 << 30, Available: 110 << 30},
			},
		}},
	}
	if err := fleet.New(d.Owner).RecordHost(t.Context(), "host-1", hostRep, now.UTC()); err != nil {
		t.Fatalf("record host resources: %v", err)
	}

	// Seed 2 pending workflow proposals so the Proposals badge shows 2.
	hostKey := enrollPushTestHost(t, h, h.cookie, "host-2")
	for i, name := range []string{"Nightly audit", "Release check"} {
		body := `{"operation":"create","summary":"Add ` + name + ` workflow","workflow":` + wfBody(t, name, workflow.Starting) + `}`
		rec := call(t, anon(h), "POST", "/api/workflow-proposals", body, map[string]string{
			"Authorization": "Bearer " + hostKey,
			"Content-Type":  "application/json",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("proposal %d: %d %s", i, rec.Code, rec.Body)
		}
	}

	srv := serve(t, h)
	c := h.cookie
	out := os.Getenv("GRIMM_CHROME_OUT")
	if out == "" {
		out = t.TempDir()
	}
	cmd := exec.CommandContext(t.Context(), "python3", script, srv.URL, id, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	fmt.Println(string(b))
	if err != nil {
		t.Fatalf("browser capture failed: %v", err)
	}
}
