"""Headless check of Grimm's large dictation bar (TestGrimmDictationBrowser serves the session).

Chromium's fake microphone feeds the real AudioContext (so the level meter moves); a fake
AssemblyAI stream stands in for the WebSocket. On a 960x640 desktop: a draft, then dictation over
it with the words showing live above the bar, the bar across the composer with Cancel, the timer
and meter, Edit and Send; Send shows the finishing spinner and sends the whole box at once; a
dropped stream leaves Retry and Cancel and keeps the text. On a 390x844 phone the bar fills the
composer with 44px buttons. Writes numbered PNGs to out_dir. Exit 77 skips.
"""
import glob
import os
import re
import sys
from pathlib import Path
from urllib.parse import urlparse

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

url, cookie_name, cookie_val, out_dir = sys.argv[1:5]
os.makedirs(out_dir, exist_ok=True)
host = urlparse(url).hostname

FAKE_STREAM = """
(() => {
  const Real = window.WebSocket;
  window.__socks = [];
  class FakeWS {
    constructor(u) {
      this.url = u; this.readyState = 0; window.__socks.push(this);
      setTimeout(() => { this.readyState = 1; this.onopen && this.onopen(); this.emit({ type: 'Begin' }); }, 500);
    }
    emit(m) { this.onmessage && this.onmessage({ data: JSON.stringify(m) }); }
    send(d) {
      if (typeof d !== 'string') return;
      if (JSON.parse(d).type === 'Terminate') setTimeout(() => this.emit({ type: 'Termination' }), 900);
    }
    close() { this.readyState = 3; }
  }
  FakeWS.OPEN = 1;
  window.WebSocket = function (u, p) { return String(u).startsWith('wss://fake.test/') ? new FakeWS(u) : new Real(u, p); };
  window.WebSocket.OPEN = 1; window.WebSocket.CONNECTING = 0; window.WebSocket.CLOSING = 2; window.WebSocket.CLOSED = 3;
  const last = () => window.__socks[window.__socks.length - 1];
  window.__say = (i, t) => last().emit({ type: 'Turn', turn_order: i, transcript: t });
  window.__drop = () => { const s = last(); s.readyState = 3; s.onclose && s.onclose({ code: 1006, reason: 'the connection dropped' }); };
})();
"""


def cached_chromium():
    for pat in [
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]:
        found = sorted(glob.glob(str(pat)))
        if found:
            return found[-1]
    return None


def check(cond, msg):
    if not cond:
        print("FAIL:", msg)
        sys.exit(1)


n = [0]


def shot(page, name, wait=120):
    page.wait_for_timeout(wait)
    n[0] += 1
    page.screenshot(path=os.path.join(out_dir, f"{n[0]:02d}-{name}.png"))


def state(page):
    return page.eval_on_selector(".g-box .dictation.large", "b => b.hidden ? 'hidden' : (b.dataset.state || '')")


def open_page(browser, viewport):
    ctx = browser.new_context(viewport=viewport, device_scale_factor=1, permissions=["microphone"])
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    ctx.add_init_script(FAKE_STREAM)
    page = ctx.new_page()
    page.route("**/api/dictation/token", lambda r: r.fulfill(status=200, content_type="application/json",
                                                             body='{"token":"demo","url":"wss://fake.test/v3/ws?mode=demo"}'))
    page.goto(url)
    page.wait_for_selector("#g-input")
    page.wait_for_selector("#dictate")
    return page


def size(page, sel):
    return page.eval_on_selector(sel, "e => { const r = e.getBoundingClientRect(); return [r.width, r.height]; }")


args = ["--use-fake-device-for-media-stream", "--use-fake-ui-for-media-stream", "--autoplay-policy=no-user-gesture-required"]
with sync_playwright() as p:
    try:
        browser = p.chromium.launch(headless=True, args=args)
    except Exception:
        exe = cached_chromium()
        if not exe:
            print("SKIP: chromium unavailable")
            sys.exit(77)
        try:
            browser = p.chromium.launch(headless=True, executable_path=exe, args=args)
        except Exception as exc:
            print(f"SKIP: chromium does not start: {exc}")
            sys.exit(77)

    # Desktop: dictate over a draft, then Send it all at once.
    page = open_page(browser, {"width": 960, "height": 640})
    page.click("#g-input")
    page.keyboard.type("Fix the flaky login test", delay=25)
    shot(page, "draft")
    page.click("#dictate")
    shot(page, "starting", 80)
    page.wait_for_function("document.querySelector('.g-box .dictation.large')?.dataset.state === 'listening'")
    check(page.is_visible("#g-input"), "the box hides while dictating")
    check(page.eval_on_selector("#g-input", "t => t.readOnly"), "the box is not read-only while dictating")
    check(not page.is_visible("#g-actions"), "the composer's own buttons show beside the bar")
    for act in ["cancel", "edit", "send"]:
        check(page.is_visible(f".g-box .dictation.large [data-act={act}]"), f"{act} is not offered over a draft")
        w, h = size(page, f".g-box .dictation.large [data-act={act}]")
        check(w >= 44 and h >= 44, f"{act} is {w}x{h}, under 44px")
    bw, bh = size(page, ".g-box .dictation.large")
    boxw, _ = size(page, "#g-box")
    check(bh >= 70, f"the bar is {bh}px tall")
    check(bw >= boxw - 40, f"the bar is {bw}px wide in a {boxw}px composer")
    words = ["and then", "and then run the whole", "and then run the whole suite", "and then run the whole suite again."]
    for i, w in enumerate(words):
        page.evaluate("w => window.__say(0, w)", w)
        shot(page, f"live-{i}", 380)
    value = page.input_value("#g-input")
    check(value == "Fix the flaky login test and then run the whole suite again.", f"live text is {value!r}")
    check(re.fullmatch(r"\d\d:\d\d", page.inner_text(".g-box .dictation.large .dtime")), "no mm:ss timer")
    level = page.eval_on_selector(".g-box .dictation.large", "b => parseFloat(b.style.getPropertyValue('--level') || '0')")
    print("meter level", level)
    page.click(".g-box .dictation.large [data-act=send]")
    shot(page, "finishing", 150)
    check(state(page) == "finishing", "no finishing state after Send")
    check(page.is_visible(".g-box .dictation.large .dspin"), "no finishing spinner")
    page.wait_for_function("document.querySelector('.g-box .dictation.large').hidden")
    page.wait_for_function("!document.querySelector('#g-input').value")
    check("run the whole suite again" in page.inner_text("#g-thread"), "the message did not go to the thread")
    shot(page, "sent", 500)

    # A dropped stream: Retry and Cancel, the words kept.
    page.click("#g-input")
    page.keyboard.type("Draft stays", delay=10)
    page.click("#dictate")
    page.wait_for_function("document.querySelector('.g-box .dictation.large')?.dataset.state === 'listening'")
    page.evaluate("window.__say(0, 'half a thought')")
    page.evaluate("window.__drop()")
    page.wait_for_function("document.querySelector('.g-box .dictation.large')?.dataset.state === 'failed'")
    check(page.is_visible(".g-box .dictation.large [data-act=retry]"), "no Retry after a failure")
    check(page.is_visible(".g-box .dictation.large [data-act=cancel]"), "no Cancel after a failure")
    check(page.input_value("#g-input") == "Draft stays half a thought", "the failure lost the text")
    shot(page, "failed", 300)
    page.click(".g-box .dictation.large [data-act=cancel]")
    check(state(page) == "hidden", "Cancel did not close the failed bar")
    check(page.input_value("#g-input") == "Draft stays half a thought", "Cancel after a failure lost the text")

    # Edit keeps the words to change.
    page.click("#dictate")
    page.wait_for_function("document.querySelector('.g-box .dictation.large')?.dataset.state === 'listening'")
    page.evaluate("window.__say(0, 'and more')")
    page.click(".g-box .dictation.large [data-act=edit]")
    page.wait_for_function("document.querySelector('.g-box .dictation.large').hidden")
    check(page.input_value("#g-input") == "Draft stays half a thought and more", "Edit lost the text")
    check(page.evaluate("document.activeElement && document.activeElement.id") == "g-input", "Edit did not focus the box")
    check(not page.eval_on_selector("#g-input", "t => t.readOnly"), "Edit left the box read-only")
    page.context.close()

    # Phone: the bar fills the composer with 44px buttons.
    page = open_page(browser, {"width": 390, "height": 844})
    page.click("#dictate")
    page.wait_for_function("document.querySelector('.g-box .dictation.large')?.dataset.state === 'listening'")
    page.evaluate("window.__say(0, 'Check the deploy logs and tell me what broke.')")
    bw, bh = size(page, ".g-box .dictation.large")
    boxw, _ = size(page, "#g-box")
    check(bw >= boxw - 20 and bh >= 70, f"phone bar is {bw}x{bh} in {boxw}")
    for act in ["cancel", "edit", "send"]:
        w, h = size(page, f".g-box .dictation.large [data-act={act}]")
        check(w >= 44 and h >= 44, f"phone {act} is {w}x{h}")
    check(page.is_visible("#g-input"), "phone hides the live text")
    shot(page, "phone", 600)
    page.context.close()
    browser.close()
print("OK")
