"""Headless check of Markdown tables in a Grimm chat message (TestGrimmMarkdownTableBrowser).

At 390x844 (phone) and 1280x860 (desktop): every rendered table sits in a .g-table-wrap that
scrolls sideways (overflow-x: auto); the wide table's columns keep readable widths (no column
squeezed to a letter or two, header words never broken) and padded cells, and no cell's text (a
long URL, inline code, an unbroken word) spills past its cell; on the phone the wide
table is wider than its wrapper and scrolls inside it, while the page, the message and the
wrapper stay inside the viewport. The narrow table never scrolls. Writes PNG frames to out_dir.
Exit 77 skips.
"""
import glob
import json
import os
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


def cached_chromium():
    for pat in [
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]:
        found = sorted(glob.glob(str(pat)))
        if found:
            return found[-1]
    return None


failures = []


def check(cond, msg):
    if not cond:
        failures.append(msg)
        print("FAIL:", msg)


MEASURE = """() => {
  const vw = document.documentElement.clientWidth;
  const wraps = [...document.querySelectorAll('.g-msg.grimm .g-md .g-table-wrap')];
  return {
    vw,
    docScroll: document.documentElement.scrollWidth,
    bodyScroll: document.body.scrollWidth,
    bareTables: document.querySelectorAll('.g-msg.grimm .g-md table').length - wraps.length,
    wraps: wraps.map((w) => {
      const cs = getComputedStyle(w);
      const msg = w.closest('.g-msg-body').getBoundingClientRect();
      const wr = w.getBoundingClientRect();
      const t = w.querySelector('table');
      const cells = [...t.querySelectorAll('th, td')].map((c) => {
        const s = getComputedStyle(c);
        const r = c.getBoundingClientRect();
        return { text: c.textContent, w: r.width, h: r.height, scrollW: c.scrollWidth, clientW: c.clientWidth, padL: parseFloat(s.paddingLeft), padT: parseFloat(s.paddingTop),
                 lineH: parseFloat(s.lineHeight) || parseFloat(s.fontSize) * 1.4 };
      });
      return { overflowX: cs.overflowX, touch: cs.webkitOverflowScrolling || '', left: wr.left, right: wr.right,
               msgLeft: msg.left, msgRight: msg.right, clientW: w.clientWidth, scrollW: w.scrollWidth,
               tableW: t.getBoundingClientRect().width, cells };
    }),
  };
}"""


def verify(page, name):
    m = page.evaluate(MEASURE)
    print(name, json.dumps({k: v for k, v in m.items() if k != "wraps"}),
          [{"clientW": w["clientW"], "scrollW": w["scrollW"], "tableW": w["tableW"]} for w in m["wraps"]])
    vw = m["vw"]
    check(m["bareTables"] == 0, f"{name}: a table is not inside .g-table-wrap")
    check(len(m["wraps"]) == 2, f"{name}: want 2 wrapped tables, got {len(m['wraps'])}")
    check(m["docScroll"] <= vw and m["bodyScroll"] <= vw, f"{name}: page scrolls sideways ({m['docScroll']}/{m['bodyScroll']} > {vw})")
    if len(m["wraps"]) != 2:
        return m
    wide, narrow = m["wraps"]
    for label, w in (("wide", wide), ("narrow", narrow)):
        check(w["overflowX"] == "auto", f"{name}: {label} wrapper overflow-x = {w['overflowX']}")
        check(w["left"] >= -0.5 and w["right"] <= vw + 0.5, f"{name}: {label} wrapper {w['left']}..{w['right']} outside viewport {vw}")
        check(w["right"] <= w["msgRight"] + 0.5, f"{name}: {label} wrapper wider than its message")
        check(w["msgRight"] <= vw + 0.5, f"{name}: message body overflows the viewport ({w['msgRight']} > {vw})")
        for c in w["cells"]:
            check(c["padL"] >= 6 and c["padT"] >= 3, f"{name}: {label} cell {c['text']!r} padding {c['padL']}/{c['padT']}")
            check(c["w"] >= 40, f"{name}: {label} cell {c['text']!r} squeezed to {c['w']:.0f}px")
            check(c["scrollW"] <= c["clientW"] + 1, f"{name}: {label} cell {c['text'][:40]!r} text overflows its cell ({c['scrollW']} > {c['clientW']})")
    # Headers and short values stay on one line: a squeezed column breaks them across lines.
    for c in wide["cells"][:7]:
        check(c["h"] <= c["lineH"] + 2 * c["padT"] + 4, f"{name}: header {c['text']!r} wraps ({c['h']:.0f}px tall)")
    notes = [c for c in wide["cells"] if c["text"].startswith("Disk is filling")]
    check(bool(notes) and notes[0]["w"] >= 160, f"{name}: notes column too narrow to read")
    check(narrow["scrollW"] <= narrow["clientW"], f"{name}: the narrow table scrolls")
    return m


with sync_playwright() as p:
    try:
        browser = p.chromium.launch(headless=True)
    except Exception:
        exe = cached_chromium()
        if not exe:
            print("SKIP: chromium unavailable")
            sys.exit(77)
        try:
            browser = p.chromium.launch(headless=True, executable_path=exe)
        except Exception as exc:
            print(f"SKIP: chromium does not start: {exc}")
            sys.exit(77)

    for name, w, h, mobile in (("phone", 390, 844, True), ("desktop", 1280, 860, False)):
        ctx = browser.new_context(viewport={"width": w, "height": h}, device_scale_factor=2 if mobile else 1,
                                  is_mobile=mobile, has_touch=mobile)
        ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
        page = ctx.new_page()
        errors = []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.goto(url)
        try:
            page.wait_for_selector(".g-msg.grimm .g-md .g-table-wrap table", timeout=15000)
        except Exception:
            page.screenshot(path=os.path.join(out_dir, f"{name}-0-timeout.png"))
            print(f"FAIL: {name}: no wrapped table in a Grimm message; messages:",
                  page.evaluate("() => [...document.querySelectorAll('.g-msg')].map((m) => m.className + ': ' + m.innerHTML.slice(0, 300))"))
            sys.exit(1)
        page.wait_for_timeout(300)
        page.locator(".g-table-wrap").first.scroll_into_view_if_needed()
        page.screenshot(path=os.path.join(out_dir, f"{name}-1-table.png"))
        m = verify(page, name)
        if name == "phone" and len(m["wraps"]) == 2:
            wide = m["wraps"][0]
            check(wide["scrollW"] > wide["clientW"] + 40, f"phone: wide table does not extend past its wrapper ({wide['scrollW']} vs {wide['clientW']})")
            moved = page.evaluate("""() => { const w = document.querySelector('.g-msg.grimm .g-table-wrap');
              w.scrollLeft = 200; return w.scrollLeft; }""")
            check(moved > 0, "phone: wide table wrapper does not scroll")
            page.wait_for_timeout(200)
            page.screenshot(path=os.path.join(out_dir, f"{name}-2-scrolled.png"))
            check(page.evaluate("() => document.documentElement.scrollLeft + window.scrollX") == 0, "phone: scrolling the table moved the page")
        check(not errors, f"{name}: page errors {errors}")
        ctx.close()
    browser.close()

if failures:
    sys.exit(1)
print("OK")
