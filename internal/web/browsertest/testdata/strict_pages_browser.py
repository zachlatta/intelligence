"""Every page of the site in Chromium, with the strict page policy on and off (TestStrictPagesBrowser): on, nothing a page does by
itself is stopped, and what someone put into it does not run; off, the same does run, so the test would see it. Exit 77 skips."""
import json
import sys

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

from browser_help import no_refusals, refusals

base, cookie_name, cookie_value, strict, paths = sys.argv[1:6]
strict, paths = strict == "on", json.loads(paths)

# As markup that some hole let in: a script element, a handler, and a javascript: address that is followed.
INJECT = """() => {
    window.ran = [];
    const s = document.createElementNS('http://www.w3.org/1999/xhtml', 'script');
    s.textContent = "window.ran.push('script')";
    document.documentElement.append(s);
    if (!document.body) return;
    const d = document.createElement('div');
    d.innerHTML = `<img src="data:," onerror="window.ran.push('handler')"><a href="javascript:void window.ran.push('address')">x</a>`;
    document.body.append(d);
    d.querySelector('a').click();
}"""

with sync_playwright() as p:
    try:
        browser = p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    ctx = browser.new_context(viewport={"width": 1100, "height": 900})
    signed_out = browser.new_context()
    ctx.add_cookies([{"name": cookie_name, "value": cookie_value, "url": base}])
    bad = []
    for path in paths + ["/login"]:
        page = (signed_out if path == "/login" else ctx).new_page()
        errors = []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.goto(base + path, wait_until="load")
        page.wait_for_timeout(300)  # what a page starts once it has loaded
        try:
            no_refusals()
        except AssertionError as err:
            bad.append(f"{path}: {err}")
        if errors:
            bad.append(f"{path}: {errors}")
        page.evaluate(INJECT)
        page.wait_for_timeout(100)  # for nothing to happen
        ran = page.evaluate("window.ran")
        own = path.startswith("/embed/")  # the panels have had a policy of their own all along
        if strict or own:
            if ran:
                bad.append(f"{path}: injected {ran} ran")
        elif "script" not in ran or (page.evaluate("document.contentType") == "text/html" and "handler" not in ran):
            bad.append(f"{path}: without the policy only {ran} ran, so this test shows nothing")
        refusals.clear()
        page.close()
    assert not bad, "\n".join(bad)
    print(f"{len(paths) + 1} pages, strict {strict}")
    browser.close()
