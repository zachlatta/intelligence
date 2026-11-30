import glob
import os
import sys
import urllib.request
from pathlib import Path
from urllib.parse import quote, urlparse

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

url, cookie_name, cookie_val, out_dir, push_url = sys.argv[1:6]
os.makedirs(out_dir, exist_ok=True)
parsed = urlparse(url)

older_sql_calls = 0


def find_cached_chromium():
    patterns = [
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]
    for pat in patterns:
        matches = sorted(glob.glob(str(pat)))
        if matches:
            return matches[-1]
    return None


with sync_playwright() as p:
    launch_opts = {"headless": True}
    try:
        browser = p.chromium.launch(**launch_opts)
    except Exception:
        cached = find_cached_chromium()
        if not cached:
            print("SKIP: chromium executable unavailable")
            sys.exit(77)
        launch_opts["executable_path"] = cached
        try:
            browser = p.chromium.launch(**launch_opts)
        except Exception as exc:
            # a cached Chromium that cannot start (such as missing system libraries) is unavailable too
            print(f"SKIP: chromium cannot start: {str(exc).splitlines()[0]}")
            sys.exit(77)

    ctx = browser.new_context(
        viewport={"width": 412, "height": 915},
        user_agent="Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/128.0.0.0 Mobile Safari/537.36",
        has_touch=True,
        is_mobile=True,
    )
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": parsed.hostname, "path": "/"}])
    page = ctx.new_page()

    def on_request(req):
        global older_sql_calls
        if req.url.endswith("/api/sql") and req.post_data and "grimm_thread" in req.post_data:
            older_sql_calls += 1

    page.on("request", on_request)

    # 1. Cold load at Pixel width (412x915) on 359-row session
    page.goto(url, wait_until="domcontentloaded")
    page.wait_for_function(
        """() => {
            const t = document.querySelector('#g-thread');
            const items = document.querySelectorAll('#g-items > *');
            return t && !t.classList.contains('g-loading') && items.length >= 200;
        }""",
        timeout=15000,
    )
    page.wait_for_timeout(400)

    state1 = page.evaluate("""() => {
        const t = document.querySelector('#g-thread');
        const items = document.querySelectorAll('#g-items > *');
        const last = items[items.length - 1];
        const tRect = t.getBoundingClientRect();
        const lRect = last.getBoundingClientRect();
        return {
            count: items.length,
            scrollTop: t.scrollTop,
            scrollHeight: t.scrollHeight,
            clientHeight: t.clientHeight,
            distFromBottom: t.scrollHeight - t.scrollTop - t.clientHeight,
            lastText: last.textContent,
            lastVisible: lRect.bottom <= tRect.bottom + 4 && lRect.top >= tRect.top - 4,
            scrollBehavior: getComputedStyle(t).scrollBehavior,
            overflowAnchor: getComputedStyle(t).overflowAnchor,
        };
    }""")
    print("COLD LOAD:", state1, "older_sql_calls:", older_sql_calls)
    assert state1["count"] == 200, f"expected 200 initial rows, got {state1['count']}"
    assert state1["distFromBottom"] <= 2, f"not at bottom on cold load: dist={state1['distFromBottom']}"
    assert "Row 359" in state1["lastText"], f"newest row not last: {state1['lastText']}"
    assert state1["lastVisible"], "newest row not visible in viewport"
    assert state1["scrollBehavior"] == "auto", f"scroll-behavior still {state1['scrollBehavior']}"
    assert state1["overflowAnchor"] != "none", f"overflow-anchor must not be none: {state1['overflowAnchor']}"
    assert older_sql_calls == 0, f"loadOlder fired on cold load! count={older_sql_calls}"
    page.screenshot(path=os.path.join(out_dir, "pixel-cold-load.png"))

    # 2. Simulate workflow card attaching + async image loading (>350px growth at bottom)
    page.evaluate("""() => {
        const items = document.querySelectorAll('#g-items > *');
        const last = items[items.length - 1];
        const card = document.createElement('div');
        card.style.height = '260px';
        card.style.background = '#e2e8f0';
        card.textContent = 'Simulated workflow card';
        last.appendChild(card);

        const img = document.createElement('div');
        img.style.height = '140px';
        img.style.background = '#cbd5e1';
        img.textContent = 'Simulated async image';
        last.appendChild(img);
    }""")
    page.wait_for_timeout(200)
    state2 = page.evaluate("""() => {
        const t = document.querySelector('#g-thread');
        return {
            scrollTop: t.scrollTop,
            scrollHeight: t.scrollHeight,
            clientHeight: t.clientHeight,
            distFromBottom: t.scrollHeight - t.scrollTop - t.clientHeight,
        };
    }""")
    print("AFTER GROWTH (+400px):", state2)
    assert state2["distFromBottom"] <= 2, f"did not stay pinned after +400px growth: dist={state2['distFromBottom']}"

    # 3. Scroll up to mid-thread -> unpins; grow content ABOVE viewport and verify drift < 2px
    page.evaluate("""() => {
        const t = document.querySelector('#g-thread');
        t.scrollTop = Math.max(0, t.scrollTop - 1200);
    }""")
    page.wait_for_timeout(150)

    above_before = page.evaluate("""() => {
        const t = document.querySelector('#g-thread');
        const tTop = t.getBoundingClientRect().top;
        const box = document.querySelector('#g-items');
        let visible = null;
        let above = null;
        for (const ch of box.children) {
            const r = ch.getBoundingClientRect();
            if (r.bottom < tTop - 10) {
                above = ch;
            } else if (!visible && r.top >= tTop) {
                visible = ch;
                break;
            }
        }
        const grow = document.createElement('div');
        grow.style.height = '80px';
        grow.textContent = 'Async thumbnail above viewport';
        const beforeTop = visible.getBoundingClientRect().top - tTop;
        above.appendChild(grow);
        return { id: visible.dataset.id, beforeTop };
    }""")
    page.wait_for_timeout(150)
    above_after = page.evaluate("""(vid) => {
        const t = document.querySelector('#g-thread');
        const tTop = t.getBoundingClientRect().top;
        const el = document.querySelector('#g-items [data-id="' + vid + '"]');
        return { afterTop: el.getBoundingClientRect().top - tTop };
    }""", above_before["id"])
    above_drift = abs(above_after["afterTop"] - above_before["beforeTop"])
    print("ABOVE-VIEWPORT GROWTH (+80px):", "before=", above_before, "after=", above_after, "drift_px=", above_drift)
    assert above_drift < 2.0, f"visible item jumped when content grew above viewport! drift={above_drift}px"

    # 4. Scroll near top -> triggers IntersectionObserver loadOlder without a jump
    page.evaluate("""() => {
        const t = document.querySelector('#g-thread');
        t.scrollTop = 200;
    }""")
    page.wait_for_timeout(100)
    assert older_sql_calls == 0, f"loadOlder fired too early at scrollTop=200: {older_sql_calls}"

    anchor_at_trigger = page.evaluate("""() => {
        const t = document.querySelector('#g-thread');
        t.scrollTop = 10;
        const tTop = t.getBoundingClientRect().top;
        const box = document.querySelector('#g-items');
        let anchor = null;
        for (const ch of box.children) {
            if (ch.getBoundingClientRect().bottom > tTop) { anchor = ch; break; }
        }
        return { id: anchor.dataset.id, top: anchor.getBoundingClientRect().top - tTop };
    }""")
    page.wait_for_function(
        "() => document.querySelectorAll('#g-items > *').length === 359",
        timeout=15000,
    )
    page.wait_for_timeout(200)
    anchor_after = page.evaluate("""(aid) => {
        const t = document.querySelector('#g-thread');
        const tTop = t.getBoundingClientRect().top;
        const el = document.querySelector('#g-items [data-id="' + aid + '"]');
        return {
            count: document.querySelectorAll('#g-items > *').length,
            scrollTop: t.scrollTop,
            top: el ? el.getBoundingClientRect().top - tTop : null,
        };
    }""", anchor_at_trigger["id"])
    drift = abs(anchor_after["top"] - anchor_at_trigger["top"])
    print("LOAD OLDER:", "calls=", older_sql_calls, "before=", anchor_at_trigger, "after=", anchor_after, "drift_px=", drift)
    assert older_sql_calls == 1, f"expected 1 loadOlder call, got {older_sql_calls}"
    assert anchor_after["count"] == 359, f"expected 359 rows after loadOlder, got {anchor_after['count']}"
    assert drift < 2.0, f"scroll jumped on prepend! drift={drift}px"
    page.screenshot(path=os.path.join(out_dir, "pixel-scrolled-up.png"))

    # 5. While scrolled up, push 2 new messages via server -> '↓ 2 new' pill appears, no scroll jump
    scroll_before_push = page.evaluate("() => document.querySelector('#g-thread').scrollTop")
    for msg in ["Live message 360", "Live message 361"]:
        req = urllib.request.Request(f"{push_url}?text={quote(msg)}", method="POST")
        with urllib.request.urlopen(req) as resp:
            assert resp.status == 204

    page.wait_for_function(
        """() => {
            const p = document.querySelector('#g-new-pill');
            return p && !p.hidden && p.textContent === '↓ 2 new';
        }""",
        timeout=10000,
    )
    scroll_after_push = page.evaluate("() => document.querySelector('#g-thread').scrollTop")
    pill_info = page.evaluate("""() => {
        const p = document.querySelector('#g-new-pill');
        return { text: p.textContent, hidden: p.hidden, rect: p.getBoundingClientRect().toJSON() };
    }""")
    print("NEW PILL:", pill_info, "scroll_before=", scroll_before_push, "scroll_after=", scroll_after_push)
    assert abs(scroll_after_push - scroll_before_push) < 2.0, "scrolled when new messages arrived while scrolled up!"
    page.screenshot(path=os.path.join(out_dir, "pixel-new-pill.png"))

    # 6. Click '↓ 2 new' pill -> jumps to bottom, hides pill, shows Live message 361
    page.click("#g-new-pill")
    page.wait_for_timeout(150)
    state6 = page.evaluate("""() => {
        const t = document.querySelector('#g-thread');
        const p = document.querySelector('#g-new-pill');
        const items = document.querySelectorAll('#g-items > *');
        const last = items[items.length - 1];
        return {
            pillHidden: p.hidden,
            distFromBottom: t.scrollHeight - t.scrollTop - t.clientHeight,
            lastText: last.textContent,
        };
    }""")
    print("AFTER PILL CLICK:", state6)
    assert state6["pillHidden"], "pill did not hide after click"
    assert state6["distFromBottom"] <= 2, f"did not jump to bottom on pill click: dist={state6['distFromBottom']}"
    assert "Live message 361" in state6["lastText"], f"newest live message not at bottom: {state6['lastText']}"

    browser.close()
    print("ALL PIXEL HEADLESS CHECKS PASSED!")
