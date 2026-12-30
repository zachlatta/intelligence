"""What the browser tests of the Bots pages share: how they wait, and what a failed part leaves behind.
sitecustomize.py also loads it into every other browser driver, for the one retry of a load that a network change dropped.

A test waits for a text, a state, the focus or a finished request (expect, eventually), and once those are there for the page
to be drawn (drawn) or to stand still (still). A fixed wait is only for showing that nothing happens, or for a time that is itself
what is tested, and says so where it is.
"""
import os
import re
import sys
import tempfile
import time
from contextlib import contextmanager
from functools import partial
from pathlib import Path
from weakref import WeakSet

try:
    from playwright.sync_api import Browser, BrowserContext, Page
    from playwright.sync_api import Error as PlaywrightError
except Exception:
    Browser = None  # each test says so itself, and is skipped

# When a network interface of the computer comes or goes, as with every container that starts or ends, Chromium drops all requests
# under way with this error, and has no switch against it. It says nothing of the page that is tested.
NETWORK_CHANGED = "net::ERR_NETWORK_CHANGED"
ERROR_PAGE = "chrome-error://chromewebdata/"
LOAD_CHANGED = re.compile(r"^(?:Page\.(?:goto|reload): )?" + re.escape(NETWORK_CHANGED) + r"(?:\s|$)")
network_changes = []  # when it was seen, and on what, of the whole part: only what starts a part clears it
refusals = []  # what a page's own Content-Security-Policy stopped in it: a page of ours must not ask for that
offline = set()  # the contexts that a test has in offline mode
contexts = WeakSet()


def network_changed(what):
    network_changes.append(f"{time.strftime('%H:%M:%S')} {what}")


def loads_again(load):
    """A load that the test itself starts is done once more after exactly that error, and says so. Nothing else is tried again, and
    not this either in offline mode: then a load that fails is what is tested."""
    def loaded(page, *args, **kwargs):
        try:
            return load(page, *args, **kwargs)
        except PlaywrightError as err:
            if page.context in offline or not LOAD_CHANGED.match(str(err)):
                raise
            network_changed(f"a load by the test, now done once more: {str(err).splitlines()[0]}")
            print("NETWORK CHANGED", network_changes[-1])
            # Chromium's pending error page can interrupt an immediate retry. Once it
            # opens, a native reload still targets the URL that failed.
            try:
                page.wait_for_url(ERROR_PAGE, timeout=5000)
            except PlaywrightError:
                pass  # Still try once if the error page never arrives.
            return load(page, *args, **kwargs)
    return loaded


@contextmanager
def page_navigation(page, target):
    """Expect the page itself to open target. Never repeat the action that triggered it."""
    def document(request):
        return (request.is_navigation_request() and request.resource_type == "document"
                and request.frame == page.main_frame and request.method == "GET"
                and request.url == target.split("#", 1)[0])

    # Ignore the initial hash change. Wait for the new document (including Chromium's
    # error page) before making another Playwright call, outside the event handlers.
    def committed(frame):
        return frame == page.main_frame and frame.url in (target, ERROR_PAGE)

    with page.expect_request(document) as expected, page.expect_event("framenavigated", predicate=committed):
        yield
    if page.url == ERROR_PAGE:
        failure = expected.value.failure
        if failure != NETWORK_CHANGED or page.context in offline:
            raise PlaywrightError(f"Navigation to {target} failed: {failure}")
        # At commit Chromium can still be attaching the error page.
        page.wait_for_load_state("load")
        network_changed(f"a load by the page, now done once more: {failure} at {target}")
        print("NETWORK CHANGED", network_changes[-1])
        # Chromium retains the requested fragment. Bypass the test's own retry.
        native_reload(page)
    if page.url != target:
        raise PlaywrightError(f"Expected {target}, reached {page.url}")


def notes_offline(set_offline):
    def noted(ctx, off):
        if off:
            offline.add(ctx)
        set_offline(ctx, off)  # in which Playwright may still tell of what failed offline
        if not off:
            offline.discard(ctx)
    return noted


def request_failed(ctx, request):
    print("requestfailed", request.method, request.url, request.failure, file=sys.stderr)
    if request.failure == NETWORK_CHANGED and ctx not in offline:  # offline, a request that fails is what is tested
        network_changed(f"{request.method} {request.url}")


def changed_until_now(browser):
    """Whether the computer's network changed, as far as Chromium has said by now. Playwright tells of a failed request only inside
    its own calls, so this makes one that leaves the page alone."""
    for page in [page for ctx in browser.contexts for page in ctx.pages][:1]:
        try:
            page.wait_for_timeout(0)
        except PlaywrightError:
            pass  # the page is gone, and what was told before is known
    return bool(network_changes)


def policy_refusal(message):
    # Who may frame a page (frame-ancestors) is no need of the page's, and tests try it on purpose. A test's own page
    # (about:blank), in the place of another app, has that app's policy.
    if message.page and message.page.url == "about:blank":
        return
    if message.type == "error" and "Content Security Policy" in message.text and "frame-ancestors" not in message.text:
        refusals.append(f"{message.page.url if message.page else ''} (at {(message.location or {}).get('url')}): {message.text[:400]}")


def refused_on_purpose(what):
    """Forgets what a policy stopped until now, which must be something: the test has just tried it."""
    assert refusals, f"no policy stopped {what}"
    refusals.clear()


def no_refusals():
    """Fails when a policy stopped anything in a page since the last call, but for what a test tried on purpose."""
    found, refusals[:] = list(refusals), []
    if found:
        raise AssertionError("a page's policy stopped what the page does:\n" + "\n".join(found[:10]))


def report_on_failure(exit_playwright):
    def exit_driver(driver, *args):
        # Before Playwright shuts down, even a hung page has a last committed URL.
        if args and args[0] is not None:
            for context in contexts:
                for page in context.pages:
                    print("Page URL:", page.url, file=sys.stderr)
        left = exit_playwright(driver, *args)
        if not args or args[0] is None:
            no_refusals()
        return left
    return exit_driver


def as_function(wait):
    """Playwright evaluates a bare expression as a string in the page, which a page's policy can refuse. A function it does not."""
    def waited(page, expression, **kwargs):
        return wait(page, expression if "=>" in expression else f"() => ({expression})", **kwargs)
    return waited


def listens(new_context):
    def made(browser, **kwargs):
        ctx = new_context(browser, **kwargs)
        if kwargs.get("offline"):
            offline.add(ctx)
        contexts.add(ctx)
        ctx.on("requestfailed", partial(request_failed, ctx))
        ctx.on("console", policy_refusal)
        return ctx
    return made


if Browser:
    from playwright.sync_api import PlaywrightContextManager

    PlaywrightContextManager.__exit__ = report_on_failure(PlaywrightContextManager.__exit__)
    native_reload = Page.reload
    Page.wait_for_function = as_function(Page.wait_for_function)
    Page.goto, Page.reload = loads_again(Page.goto), loads_again(Page.reload)
    Browser.new_context, BrowserContext.set_offline = listens(Browser.new_context), notes_offline(BrowserContext.set_offline)

# Ends once the page has drawn twice: what an event, a scroll or a size did to it is in it by then.
DRAWN = """() => new Promise((done, fail) => {
    requestAnimationFrame(() => requestAnimationFrame(done));
    setTimeout(() => fail(new Error('the page has not drawn for 30 s')), 30_000);
})"""

# Ends once FRAMES frames in a row have what scrolls, the rows of Needs you, the frames and the boxes in the same place, with no
# transition running. It counts frames, not time: a busy computer draws fewer of them.
FRAMES = 12
STILL = """([frames, limit]) => new Promise((done, fail) => {
    const moving = '[data-chat], [data-roster] nav, [data-thread], [data-topics], [role=tabpanel], [data-need], [data-post], iframe, textarea, dialog[open], .topbar';
    const name = e => e.tagName.toLowerCase() + [...e.attributes].filter(a => /^(data-|name$|role$|class$)/.test(a.name)).slice(0, 2).map(a => `[${a.name}="${a.value.slice(0, 40)}"]`).join('');
    const places = () => new Map([[document.documentElement, [scrollY, innerWidth, innerHeight].join()], ...[...document.querySelectorAll(moving)]
        .map(e => { const r = e.getBoundingClientRect(); return [e, [r.x, r.y, r.width, r.height, e.scrollTop, e.scrollHeight].join()]; })]);
    const fades = () => document.getAnimations().filter(a => a.playState === 'running' && a.effect.getComputedTiming().endTime !== Infinity && !a.effect.target?.closest('.dmeter'))
        .map(a => name(a.effect.target) + ' has a transition');
    let was = new Map(), same = 0, last = [], over = false;
    const look = () => {
        if (over) return;
        const now = places(), moved = [...now].filter(([e, at]) => was.get(e) !== at).map(([e, at]) => `${name(e)} from ${was.get(e)} to ${at}`)
            .concat([...was.keys()].filter(e => !now.has(e)).map(e => name(e) + ' went'), fades());
        if (moved.length) last = moved;
        same = moved.length ? 0 : same + 1;
        was = now;
        if (same < frames) return requestAnimationFrame(look);
        over = true;
        done();
    };
    look();
    setTimeout(() => { over = true; fail(new Error(`never stood still in ${limit} ms, last: ${last.slice(0, 5).join('; ')}`)); }, limit);
})"""
# Far longer than a page takes to come to rest: only what never does is stopped by it.
LIMIT_MS = 30_000


def frame_fits(frame, card):
    """Waits until frame (an app's iframe, as a locator) has the height of card, what is in it, and keeps it."""
    given, needs = "e => parseFloat(e.style.height)", "e => Math.ceil(e.getBoundingClientRect().height)"
    eventually(lambda: frame.evaluate(given) == card.locator("html").evaluate(needs), "the card has its height")
    still(frame.page)


def drawn(page):
    page.evaluate(DRAWN)


def still(page):
    """Waits until nothing in the page moves any more, and fails with what still does when that never comes. What was asked of the server is to be waited for before."""
    page.evaluate(STILL, [FRAMES, LIMIT_MS])


def eventually(fn, what, seconds=10, page=None):
    """Waits for fn() to be true. Playwright tells of requests, and runs route handlers, only inside its own calls: give page when fn looks at what those note."""
    end = time.time() + seconds
    while True:
        got = fn()
        if got:
            return got
        if time.time() >= end:
            raise AssertionError(f"never: {what}")
        if page:
            page.wait_for_timeout(20)  # the step between two looks
        else:
            time.sleep(0.05)


# Pictures of earlier failures that stay in the usual directory.
KEPT = 50


def pictures(name, contexts):
    """Prints where each open page is and the path of a picture of it, which stays after the test: in BROWSER_FAILURES, else in
    .factory-scratch/browser-failures of the repository, which Git ignores. It never hides the failure it is called for."""
    print(f"FAILED {name} at {time.strftime('%H:%M:%S')}: {type(sys.exc_info()[1]).__name__}: {str(sys.exc_info()[1]).splitlines()[0]}")
    if network_changes:
        print(f"THE COMPUTER'S NETWORK CHANGED during this part, {len(network_changes)} requests were dropped by the browser for it. The failure may be only that:")
        print("\n".join(network_changes[-10:]))
    given = os.environ.get("BROWSER_FAILURES")
    out = Path(given or Path(__file__).resolve().parents[3] / ".factory-scratch" / "browser-failures")
    try:
        out.mkdir(parents=True, exist_ok=True)
        if not os.access(out, os.W_OK | os.X_OK):
            raise PermissionError(out)
        if not given:  # the newest ones stay
            for old in sorted(out.glob("*.png"), key=lambda f: f.stat().st_mtime, reverse=True)[KEPT:]:
                old.unlink(missing_ok=True)
    except OSError:  # it cannot be written, or another part cleaned up at the same moment
        if not os.access(out, os.W_OK | os.X_OK):
            out = Path(tempfile.mkdtemp(prefix="browser-failures-"))
    n = 0
    for ctx in contexts:
        for page in ctx.pages:
            n += 1
            path = out / f"{re.sub(r'[^a-z0-9_]+', '-', name.lower())}-{time.strftime('%Y%m%d-%H%M%S')}-{os.getpid()}-{n}.png"
            try:
                page.screenshot(path=str(path), timeout=10000)
                print("PICTURE", path)
            except Exception as err:
                print("NO PICTURE", page.url, str(err).splitlines()[0])
            try:
                print("AT", page.url, page.evaluate("[...document.querySelectorAll('main section, dialog[open], [data-toast]')].map(e => e.innerText).join(' | ').slice(-300).replace(/\\n+/g, ' / ')"))
            except Exception as err:
                print("AT", page.url, str(err).splitlines()[0])


@contextmanager
def pictured(name):
    """Within it a failure leaves pictures of the pages of each browser put in the list it gives."""
    browsers = []
    try:
        yield browsers
    except Exception:
        pictures(name, [ctx for b in browsers for ctx in b.contexts])
        raise


def confirm_after_double_click(page, button, label, touch=False):
    """Only the separate press after the confirmation settles can submit."""
    posts = []
    action = button.evaluate("b => b.form.action")

    def record(request):
        if request.method == "POST" and request.url == action:
            posts.append(request)

    page.on("request", record)
    try:
        button.dblclick()
        assert button.inner_text() == label
        assert not posts, "two quick clicks must not submit"
        page.wait_for_timeout(410)
        assert not posts, "the second click must not queue a submission"
        with page.expect_response(lambda r: r.url == action and r.request.method == "POST") as answer:
            button.tap() if touch else button.click()
        assert answer.value.status == 303 and len(posts) == 1
        print(label, "two quick clicks, then one confirmed POST")
    finally:
        page.remove_listener("request", record)
