"""Parts that fail with and without a change of the computer's network (TestPartRunsOnceMoreInTheBrowser).

Nothing but the network itself makes Chromium give its error for that. So in the worker that loads this, which no other test
uses, each request for /dropped that fails says that error.
"""
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest.mock import patch

from playwright.sync_api import Request

import bots_next_browser as bots
import browser_help

failure = Request.failure.fget
Request.failure = property(lambda request: browser_help.NETWORK_CHANGED if request.url.endswith("/dropped") else failure(request))
tries = {}  # the servers that each part ran on


def begins(browser, part):
    """Which try of part this is."""
    bots.check(not browser.contexts, "a context of the run before is still open")
    tries.setdefault(part, []).append(bots.base)
    return len(tries[part])


def opened(browser, part):
    begins(browser, part)
    page = browser.new_context().new_page()
    page.goto(bots.base + "/__test/held")
    return page


def drop(page):
    """A request that the page itself starts fails."""
    bots.control("down")
    with page.expect_event("requestfailed"):
        page.evaluate("url => { fetch(url).catch(() => {}); }", bots.base + "/dropped")


def fail(part):
    raise AssertionError(f"{part} failed in try {len(tries[part])}")


def once(browser):
    page = opened(browser, "once")
    if len(set(tries["once"])) == 2:  # on a new server
        return
    drop(page)
    fail("once")


def twice(browser):
    drop(opened(browser, "twice"))
    fail("twice")


def unchanged(browser):
    opened(browser, "unchanged")
    fail("unchanged")


def offline(browser):
    page = opened(browser, "offline")
    page.context.set_offline(True)
    drop(page)
    page.context.set_offline(False)
    fail("offline")


def untold(browser):
    """The change comes before the failure, and Playwright has not told of it yet. The page itself says when its request has
    failed, to a server here, since Playwright would tell of that request in any call that waits for it."""
    page = opened(browser, "untold")
    if len(tries["untold"]) == 2:
        return
    asked, failed = threading.Event(), threading.Event()

    class Page(BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path == "/start":
                asked.wait()  # until evaluate, a call of Playwright's, is over
            elif self.path == "/failed":
                failed.set()
            self.send_response(204)
            self.end_headers()

    bots.control("down")
    with ThreadingHTTPServer(("127.0.0.1", 0), Page) as server:
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            page.evaluate("""here => { (async () => {
                await fetch(here + '/start', { mode: 'no-cors' });
                await fetch('/dropped').catch(() => fetch(here + '/failed', { mode: 'no-cors' }));
            })(); }""", f"http://127.0.0.1:{server.server_port}")
            asked.set()
            bots.check(failed.wait(30), "the page's request did not fail")
        finally:
            asked.set()  # release /start even if evaluate raised
            server.shutdown()
    bots.check(not browser_help.network_changes, "it was told of already")
    fail("untold")


def scene(browser):
    """The real part device, whose first scene fails after a change, and the scene done once more fails without another one."""
    if begins(browser, "scene") == 2:
        return
    scenes = []

    def soon(app, *_):  # what the scene of the slow server begins with
        scenes.append(app)
        if len(scenes) == 1:
            drop(app.page)
            app.page.evaluate("window.saidOffline = true")
            raise AssertionError("the first scene failed")
        bots.check(len(scenes) == 2 and app is not scenes[0], "the scene is done once more, in a new browser")
        fail("scene")

    with patch.object(bots, "soon", soon):
        bots.device(browser)
