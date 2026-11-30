package web

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// TestGrimmOffersDictationOnlyWithAKey verifies that the Grimm session page wires the shared
// AssemblyAI dictation engine when ASSEMBLYAI_API_KEY is set, and omits dictation controls and
// scripts when no key is configured.
func TestGrimmOffersDictationOnlyWithAKey(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"k", ""} {
		d := dbtest.New(t)
		h := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = key })
		id, _ := readySession(t, h)
		rec := get(t, h, "/grimm/"+id, nil)
		if rec.Code != 200 {
			t.Fatalf("key=%q: status %d: %s", key, rec.Code, rec.Body)
		}
		page := rec.Body.String()
		if strings.Contains(page, "SpeechRecognition") {
			t.Errorf("key=%q: Grimm page should use shared AssemblyAI dictation, not browser SpeechRecognition", key)
		}
		if key == "" {
			for _, bad := range []string{`id="dictate"`, `src="/dictation.js"`, `data-dictation=`} {
				if strings.Contains(page, bad) {
					t.Errorf("without key, Grimm page should not contain %s", bad)
				}
			}
			continue
		}
		for _, want := range []string{
			`data-dictation="/api/dictation/token"`,
			`id="dictate"`,
			`src="/dictation.js"`,
		} {
			if !strings.Contains(page, want) {
				t.Errorf("with key, Grimm page misses %s", want)
			}
		}
		if n := strings.Count(page, `id="dictate"`); n != 1 {
			t.Errorf("with key, Grimm page has %d dictate buttons, want 1", n)
		}
	}
}

// TestGrimmDictationWiringAndCSS checks that grimm.js wires window.dictation to #g-input, #dictate,
// and #g-actions, disables #dictate while sending, and that grimm.css hides #g-actions while the
// dictation bar is open.
func TestGrimmDictationWiringAndCSS(t *testing.T) {
	t.Parallel()
	js := readWebFile(t, "dist/grimm.js")
	css := readWebFile(t, "grimm.css")

	for _, want := range []string{
		`window.dictation(`,
		`tokenPath: composer.dataset.dictation`,
		`row: $("#g-actions")`,
		`$("#dictate")`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("grimm.js misses dictation wiring %q", want)
		}
	}
	for _, want := range []string{
		`.g-actions[hidden]`,
		`.g-box .dictation`,
		`textarea.listening`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("grimm.css misses dictation style %q", want)
		}
	}
}

// TestDictationResumesSuspendedAudioContext checks that dictation.js handles suspended
// AudioContext (iOS Safari) and missing navigator.mediaDevices cleanly.
func TestDictationResumesSuspendedAudioContext(t *testing.T) {
	t.Parallel()
	js := readWebFile(t, "dictation.js")
	if !strings.Contains(js, "ctx.resume()") {
		t.Error("dictation.js should resume a suspended AudioContext for iOS Safari")
	}
	if !strings.Contains(js, "navigator.mediaDevices") {
		t.Error("dictation.js should guard navigator.mediaDevices availability")
	}
}

// TestGrimmMobileLayoutAndKeyboardHandling verifies the mobile-specific layout improvements:
// compact single-row topbar and session bar with expandable details toggle, hidden desktop hint on
// mobile/coarse-pointer viewports, visualViewport keyboard handling, and touch-friendly controls.
func TestGrimmMobileLayoutAndKeyboardHandling(t *testing.T) {
	t.Parallel()
	html := readWebFile(t, "grimm.html")
	css := readWebFile(t, "grimm.css")
	js := readWebFile(t, "dist/grimm.js")

	if !strings.Contains(html, `id="g-bar-toggle"`) {
		t.Error("grimm.html misses mobile header details toggle #g-bar-toggle")
	}
	for _, want := range []string{
		`var(--g-vh, 100dvh)`,
		`.g-bar-toggle`,
		`.g-bar.is-expanded`,
		`.grimm-body.g-kbd`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("grimm.css misses mobile rule %q", want)
		}
	}
	if strings.Contains(css, "max-height: 540px") {
		t.Error("grimm.css must not unconditionally hide nav/tabs via max-height media query when keyboard is closed")
	}
	for _, want := range []string{
		`visualViewport`,
		`--g-vh`,
		`g-kbd`,
		`focused &&`,
		`g-bar-toggle`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("grimm.js misses mobile viewport/toggle handling %q", want)
		}
	}
}

// TestGrimmMobileComposerFullWidth verifies that on narrow mobile viewports (<=780px, including
// ~412px phone screens), the Grimm composer uses a compact single-row layout ([attach] [input] [mic/send])
// with >=44px tap targets, while preserving the two-column desktop composer layout.
func TestGrimmMobileComposerFullWidth(t *testing.T) {
	t.Parallel()
	html := readWebFile(t, "grimm.html")
	css := readWebFile(t, "grimm.css")

	const mobileMarker = "@media (max-width: 780px) {"
	idx := strings.Index(css, mobileMarker)
	if idx < 0 {
		t.Fatalf("grimm.css misses %q", mobileMarker)
	}
	desktopCSS := css[:idx]
	mobileCSS := css[idx:]

	if !strings.Contains(desktopCSS, `.g-box { display: grid; grid-template-columns: minmax(0, 1fr) auto;`) {
		t.Error("desktop grimm.css should preserve the two-column .g-box layout")
	}

	for _, want := range []string{
		`.g-box { display: flex; flex-wrap: wrap; align-items: flex-end;`,
		`.g-actions { display: contents; }`,
		`.g-composer[data-dictation]:not(.has-draft) .g-actions #g-send { display: none; }`,
		`.g-composer[data-dictation].has-draft .g-actions #dictate { display: none; }`,
	} {
		if !strings.Contains(mobileCSS, want) {
			t.Errorf("mobile @media (max-width: 780px) block misses %q", want)
		}
	}

	// Ensure #g-stop immediately precedes #g-send inside #g-actions.
	stopIdx := strings.Index(html, `id="g-stop"`)
	sendIdx := strings.Index(html, `id="g-send"`)
	if stopIdx < 0 || sendIdx < 0 || stopIdx >= sendIdx {
		t.Fatalf("grimm.html must place #g-stop before #g-send inside #g-actions (stop=%d send=%d)", stopIdx, sendIdx)
	}
	between := html[stopIdx:sendIdx]
	if strings.Count(between, "<button") != 1 {
		t.Errorf("expected #g-send to immediately follow #g-stop inside #g-actions, found between: %q", between)
	}
}

// TestGrimmMobileSpacingAndAlignment pins three mobile spacing fixes: the composer textarea's
// :focus/.listening rule carries only the border/outline reset (so its higher specificity cannot
// override the mobile font-size, line-height and padding, which keeps a single line centred against
// the 44px buttons and avoids iOS zoom), the Update pill truncates with an ellipsis (block, not
// inline-flex), and the mobile thread drops the avatar gutter with balanced padding.
func TestGrimmMobileSpacingAndAlignment(t *testing.T) {
	t.Parallel()
	css := readWebFile(t, "grimm.css")

	const mobileMarker = "@media (max-width: 780px) {"
	idx := strings.Index(css, mobileMarker)
	if idx < 0 {
		t.Fatalf("grimm.css misses %q", mobileMarker)
	}
	desktopCSS, mobileCSS := css[:idx], css[idx:]

	for _, want := range []string{
		`.g-box textarea:focus, .g-box textarea.listening, .g-box textarea.listening:focus { border: 0; outline: 0; box-shadow: none; }`,
		`.g-update .g-uline { display: block; min-width: 0;`,
	} {
		if !strings.Contains(desktopCSS, want) {
			t.Errorf("desktop grimm.css misses %q", want)
		}
	}
	if strings.Contains(desktopCSS, `.g-box textarea, .g-box textarea:focus`) {
		t.Error("the :focus textarea selector must not share layout rules with .g-box textarea (it outranks the mobile override)")
	}
	if strings.Contains(desktopCSS, `.g-update .g-uline { display: inline-flex`) {
		t.Error(".g-update .g-uline must not be inline-flex: text-overflow: ellipsis does not apply to flex containers")
	}

	for _, want := range []string{
		`.g-box textarea { order: 2; flex: 1 1 0; min-width: 0; font-size: 16px; line-height: 1.35; max-height: 8.5rem; padding: .7rem .2rem; }`,
		`.g-msg > .g-avatar { display: none; }`,
		`.g-msg.grimm .g-msg-body { max-width: 100%; width: 100%; }`,
		`.g-msg.human .g-msg-body { max-width: 88%; }`,
		`.g-thread { padding: .65rem .75rem .65rem;`,
		`.g-composer { padding: .45rem .6rem`,
		`.grimm-body.g-kbd .g-composer { padding: .4rem .55rem`,
		`border-radius: 26px; }`,
	} {
		if !strings.Contains(mobileCSS, want) {
			t.Errorf("mobile @media (max-width: 780px) block misses %q", want)
		}
	}
}

const dictationWithoutMicHarness = `
const assert = require("assert"), fs = require("fs");
// Verify that grimm.js parses cleanly with Node and that dictation.js guards missing mediaDevices.
const dictationSrc = fs.readFileSync(process.argv[1], "utf8");
const grimmSrc = fs.readFileSync(process.argv[2], "utf8");
new Function(dictationSrc);
new Function(grimmSrc);

function makeEl() {
  const listeners = {};
  const el = {
    value: "", selectionStart: 0, selectionEnd: 0, hidden: false, readOnly: false, textContent: "", title: "",
    classList: { toggle() {}, remove() {}, add() {}, contains: () => false },
    firstChild: { textContent: "" },
    children: {},
    after() {},
    focus() {},
    setSelectionRange() {},
    dispatchEvent() {},
    addEventListener(k, fn) { (listeners[k] ||= []).push(fn); },
    fire(k, ev) { return Promise.all((listeners[k] || []).map((fn) => fn(ev || {}))); },
    querySelector(sel) { return el.children[sel] || (el.children[sel] = makeEl()); },
  };
  return el;
}
globalThis.window = globalThis;
globalThis.document = { createElement: () => makeEl(), addEventListener() {} };
globalThis.fetch = () => new Promise(() => {});
globalThis.navigator = {}; // no mediaDevices (e.g. insecure context)
eval(dictationSrc);

(async () => {
  let warned = "";
  const text = makeEl(), mic = makeEl(), row = makeEl();
  window.dictation({
    text, tokenPath: "/api/dictation/token", mic, row,
    label: () => "Send", send: () => {}, warn: (m) => { warned = m; },
  });
  await mic.fire("click");
  assert.ok(warned.toLowerCase().includes("microphone"), "expected clear microphone warning when mediaDevices is absent, got: " + warned);
  console.log("ok");
})().catch((e) => { console.error(e); process.exit(1); });
`

// TestGrimmDictationMissingMediaDevicesWarning: grimm.js and dictation.js parse, and where the
// browser has no navigator.mediaDevices (an insecure context), the mic warns instead of throwing.
func TestGrimmDictationMissingMediaDevicesWarning(t *testing.T) {
	t.Parallel()
	node := requireNode(t)
	out, err := exec.Command(node, "-e", dictationWithoutMicHarness, "dictation.js", "dist/grimm.js").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("dictation/grimm JS check failed: %v\n%s", err, out)
	}
}

// TestGrimmMobileDictationBrowser serves a seeded Grimm session with dictation enabled and runs
// the Playwright script at GRIMM_MOBILE_SCRIPT against it. Skipped unless set.
func TestGrimmMobileDictationBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_MOBILE_SCRIPT")
	if script == "" {
		t.Skip("GRIMM_MOBILE_SCRIPT not set")
	}
	d := dbtest.New(t)
	aai := fakeAssemblyAI(t, "demo-key", "demo-tok")
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = "demo-key"; c.AssemblyAITokenURL = aai.URL })
	id, stream := readySession(t, h)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+id+"/messages", `{"text":"Build a CSV to Markdown tool with tests"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("message: %d %s", rec.Code, rec.Body)
	}
	mgr := stream.command()
	succeed(t, stream, mgr, `{"agentId":"mgr-1"}`)
	rep := wfReport()
	rep.Paseo.Providers = []hostclient.Provider{{Name: "antigravity", Available: true, Models: []hostclient.Model{{ID: "gemini-4-neon-medium"}}}}
	rep.Paseo.Agents = append(rep.Paseo.Agents,
		hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "antigravity", Status: "idle", CreatedAt: time.Now()},
		hostclient.Agent{ID: "w-1", WorkspaceID: "w-app", Provider: "antigravity", Status: "running", CreatedAt: time.Now()})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	now := time.Now()
	batch := hostclient.TranscriptBatch{Host: "host-1", AgentID: "mgr-1", Epoch: "e1", Replace: true, Entries: []hostclient.TranscriptEntry{
		{SeqStart: 1, SeqEnd: 1, At: now, Item: json.RawMessage(`{"type":"user_message","text":"Build a CSV to Markdown tool with tests"}`)},
		{SeqStart: 2, SeqEnd: 2, At: now.Add(time.Second), Item: json.RawMessage(`{"type":"tool_call","name":"Bash","status":"completed","detail":{"type":"shell","command":"intelligence grimm ctl hire --role builder --name athena","output":"hired athena (builder) on antigravity/gemini-4-neon-medium"}}`)},
		{SeqStart: 3, SeqEnd: 3, At: now.Add(2 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"I hired **athena** to build the CSV-to-Markdown CLI.\n\nShe is implementing:\n- Streaming CSV parser with quoted fields\n- Aligned Markdown table formatter\n- Unit tests covering edge cases\n\nI will ping you as soon as the test suite passes."}`)},
	}}
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &batch}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	srv := serve(t, h)
	c := h.cookie
	out := os.Getenv("GRIMM_MOBILE_OUT")
	if out == "" {
		out = t.TempDir()
	}
	py := os.Getenv("GRIMM_MOBILE_PYTHON")
	if py == "" {
		py = "python3"
	}
	cmd := exec.CommandContext(t.Context(), py, script, srv.URL+"/grimm/"+id, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	fmt.Println(string(b))
	if err != nil {
		t.Fatalf("browser check failed: %v", err)
	}
}
