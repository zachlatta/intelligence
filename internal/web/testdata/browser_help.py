"""What the browser tests of the Bots pages share: how they wait, and what a failed part leaves behind.

A test waits for a text, a state, the focus or a finished request (expect, eventually), and once those are there for the page
to be drawn (drawn) or to stand still (still). A fixed wait is only for showing that nothing happens, or for a time that is itself
what is tested, and says so where it is.
"""
import os
import re
import tempfile
import time
import traceback
from contextlib import contextmanager
from pathlib import Path

# Ends once the page has drawn twice: what an event, a scroll or a size did to it is in it by then.
DRAWN = "() => new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done)))"

# Ends once FRAMES frames in a row have what scrolls, the rows of Needs you, the frames and the boxes in the same place, with no
# transition running. It counts frames, not time: a busy computer draws fewer of them.
FRAMES = 12
STILL = """frames => new Promise(done => {
    const places = () => [scrollY, innerWidth, innerHeight, ...[...document.querySelectorAll('[data-chat], [data-roster] nav, [data-thread], [data-topics], [role=tabpanel], [data-need], [data-post], iframe, textarea, dialog[open], .topbar')]
        .flatMap(e => { const r = e.getBoundingClientRect(); return [r.x, r.y, r.width, r.height, e.scrollTop, e.scrollHeight]; })].join();
    const moves = () => document.getAnimations().some(a => a.playState === 'running' && a.effect.getComputedTiming().endTime !== Infinity && !a.effect.target?.closest('.dmeter'));
    let was = '', same = 0;
    const look = () => {
        const now = places();
        same = now === was && !moves() ? same + 1 : 0;
        was = now;
        same >= frames ? done() : requestAnimationFrame(look);
    };
    look();
})"""

def frame_fits(frame, card, frames=FRAMES):
    """Waits until frame (an app's iframe, as a locator) has the height of card, what is in it, and keeps it."""
    given, needs = "e => parseFloat(e.style.height)", "e => Math.ceil(e.getBoundingClientRect().height)"
    eventually(lambda: frame.evaluate(given) == card.locator("html").evaluate(needs), "the card has its height")
    still(frame.page, frames)


def drawn(page):
    page.evaluate(DRAWN)


def still(page, frames=FRAMES):
    """Waits until nothing in the page moves any more. What was asked of the server is to be waited for before."""
    page.evaluate(STILL, frames)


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


def pictures(name, contexts):
    """Prints where each open page is and the path of a picture of it, which stays after the test: in BROWSER_FAILURES, else in
    .factory-scratch/browser-failures of the repository, which Git ignores. It never hides the failure it is called for."""
    print(f"FAILED {name} at {time.strftime('%H:%M:%S')}: {traceback.format_exc(limit=-1).strip().splitlines()[-1]}")
    out = Path(os.environ.get("BROWSER_FAILURES") or Path(__file__).resolve().parents[3] / ".factory-scratch" / "browser-failures")
    try:
        out.mkdir(parents=True, exist_ok=True)
    except OSError:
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
