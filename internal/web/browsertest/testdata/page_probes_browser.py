"""Headless check of what a page measures while the next one loads (TestOldPageProbesUntilTheNewPageArrives).

Arguments: base URL, cookie name, cookie value. Opens /hosts, clicks what is inside its link to /usage, whose
answer the test holds back, and prints what /usage reports of its load as its last line, for the test to judge.

Chromium closes every HTTP/2 connection when a network interface of the computer comes or goes, as with each
container that starts or ends, and says net::ERR_NETWORK_CHANGED of what was under way. A load that this
happened to, from opening /hosts to the report, is void, and is made again from the start in a context of its
own. Nothing else is tried again.
Exit 77 skips.
"""
import glob
import json
import sys
import time
from pathlib import Path
from urllib.parse import urlparse

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "testdata"))
try:
    from playwright.sync_api import Page, sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)
# Playwright's own: browser_help's loads again at once after a change, while Chromium is still on its way to its error
# page, and the two navigations collide. Here the whole load starts over instead.
goto = Page.goto
from browser_help import NETWORK_CHANGED, PlaywrightError, network_changes  # its import has every context note them

base, cookie_name, cookie_val = sys.argv[1:4]

# While containers come and go, most stretches of two seconds have such a change in them, for minutes. So a load is
# given up as soon as it is void, and there may be many. A computer that is quiet for two seconds needs one more.
VOID_LOADS = 60
REPORT_WITHIN_S = 30


def launch(p):
    try:
        return p.chromium.launch(headless=True)
    except Exception as first:
        found = sorted(glob.glob(str(Path.home() / ".cache/ms-playwright/chromium_headless_shell-*/chrome-headless-shell-*/chrome-headless-shell")))
        if not found:
            print(f"SKIP: chromium unavailable: {first}")
            sys.exit(77)
        return p.chromium.launch(headless=True, executable_path=found[-1])


def load(browser):
    """One load of /usage: the report it sent, or None when the network changed at any point of it."""
    network_changes.clear()
    ctx = browser.new_context(ignore_https_errors=True)
    try:
        ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": urlparse(base).hostname, "path": "/"}])
        page = ctx.new_page()
        reports = []
        page.on("response", lambda r: reports.append(r) if r.url.endswith("/api/page-loads") and "/usage" in (r.request.post_data or "") else None)
        goto(page, base + "/hosts")
        page.evaluate("""() => {
          const link = document.createElement("a");
          link.href = "/usage";
          link.innerHTML = "<b id='open'>Plans</b>";
          document.body.prepend(link);
        }""")
        if network_changes:  # perhaps without the script that probes
            return None
        page.locator("#open").click(no_wait_after=True)
        deadline = time.monotonic() + REPORT_WITHIN_S
        while not reports and not network_changes:
            if time.monotonic() > deadline:
                sys.exit("FAIL: /usage did not report its load")
            page.wait_for_timeout(20)
        page.wait_for_timeout(50)  # a probe that was dropped may be told of after the report
        if network_changes:
            return None
        if reports[0].status != 204:
            sys.exit(f"FAIL: the report was answered {reports[0].status}")
        return json.loads(reports[0].request.post_data)
    except PlaywrightError as err:
        # after a change the error may be of something else, such as of the page that is gone
        if NETWORK_CHANGED in str(err):
            network_changes.append(str(err).splitlines()[0])
        if not network_changes:
            raise
        return None
    finally:
        ctx.close()


with sync_playwright() as p:
    browser = launch(p)
    for n in range(1, VOID_LOADS + 2):
        report = load(browser)
        if report:
            break
        print(f"NETWORK CHANGED, load {n} is void:", network_changes[-1])
        time.sleep(0.3)
    browser.close()
if not report:
    sys.exit(f"FAIL: the computer's network changed during each of {n} loads")
print(json.dumps(report))
