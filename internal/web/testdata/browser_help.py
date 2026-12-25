"""What the browser tests of the Bots pages share: how they wait, and what a failed part leaves behind.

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
from pathlib import Path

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


def frame_fits(frame, card, frames=FRAMES):
    """Waits until frame (an app's iframe, as a locator) has the height of card, what is in it, and keeps it."""
    given, needs = "e => parseFloat(e.style.height)", "e => Math.ceil(e.getBoundingClientRect().height)"
    eventually(lambda: frame.evaluate(given) == card.locator("html").evaluate(needs), "the card has its height")
    still(frame.page, frames)


def drawn(page):
    page.evaluate(DRAWN)


def still(page, frames=FRAMES):
    """Waits until nothing in the page moves any more, and fails with what still does when that never comes. What was asked of the server is to be waited for before."""
    page.evaluate(STILL, [frames, LIMIT_MS])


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
