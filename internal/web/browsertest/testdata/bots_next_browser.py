"""Headless Chromium test of the Bots app (/bots), one part per run (TestBotsNextBrowser).

Arguments: base URL, session cookie name and value, and the part (a function below). The server's
/__test/ routes (bots_next_browser_test.go) play the bots' host and a bad connection. Exit 77 skips
when Playwright or Chromium is unavailable; a failed check exits 1.
"""
import base64
import contextlib
import glob
import importlib
import io
import json
import os
import re
import struct
import sys
import time
import traceback
import urllib.error
import urllib.parse
import urllib.request
import zlib
from pathlib import Path

try:
    from playwright.sync_api import Locator, expect, sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

sys.dont_write_bytecode = True
sys.path.append(str(Path(__file__).resolve().parent))  # internal/web/browsertest/testdata
import browser_help  # noqa: E402
from browser_help import DRAWN, LIMIT_MS, drawn, eventually, pictures, still  # noqa: E402

if sys.argv[1:] == ["--worker"]:
    base = cookie_name = cookie_value = part = ""
else:
    base, cookie_name, cookie_value, part = sys.argv[1:5]
PIXELS = b"".join(b"\0" + bytes([40, 120, 200]) * 24 for _ in range(16))
PNG = b"\x89PNG\r\n\x1a\n" + b"".join(struct.pack(">I", len(d)) + k + d + struct.pack(">I", zlib.crc32(k + d)) for k, d in [
    (b"IHDR", struct.pack(">IIBBBBB", 24, 16, 8, 2, 0, 0, 0)), (b"IDAT", zlib.compress(PIXELS)), (b"IEND", b"")])
expect.set_options(timeout=30000)  # for a loaded machine: it ends as soon as it is met
ROOT = "/bots"  # where the app is
OUT = os.environ.get("BOTS_NEXT_OUT")  # a directory for screenshots of a run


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
        raise AssertionError(msg)


def control(action, **fields):
    req = urllib.request.Request(f"{base}/__test/{action}", data=urllib.parse.urlencode(fields).encode(), method="POST")
    try:
        with urllib.request.urlopen(req) as resp:
            out = json.load(resp)["out"]
    except urllib.error.HTTPError as err:
        raise AssertionError(err.read().decode()) from err
    return out


def api(method, path, body=None):
    req = urllib.request.Request(base + path, data=json.dumps(body or {}).encode(), method=method, headers={
        "Content-Type": "application/json", "Sec-Fetch-Site": "same-origin", "Cookie": f"{cookie_name}={cookie_value}"})
    with urllib.request.urlopen(req) as resp:
        return json.load(resp)


def sql(query):
    return api("POST", "/api/sql", {"query": query})["rows"]


def main_thread(slug):
    return sql(f"SELECT th.id::text FROM bot_threads th JOIN bots b ON b.id = th.bot_id WHERE b.slug = '{slug}' AND th.is_default")[0][0]


# The page's own report of how long a chat took to open: it goes out once the page has nothing better to do, so at any time.
TIMING = "/api/bot-chat-openings"


def posts(app, *but, to=""):
    """The POSTs made from now on, wherever they go (or only to addresses that begin with to), as they are made. Left out are the report
    of how long a chat took to open and those to an address of the app's server that is, whole, one of but."""
    made, own = [], re.compile(re.escape(base) + "(?:" + "|".join([re.escape(TIMING), *but]) + ")")
    app.page.on("request", lambda r: made.append(f"{r.method} {r.url}") if r.method == "POST" and r.url.startswith(to) and not own.fullmatch(r.url) else None)
    return made


READS = ("/api/sql", "/api/bots/[^/]+/read", "/api/bots/mcp/tools/call")


RESTED = """limit => new Promise((done, fail) => {
    let was, since = 0, before = "", over = false;
    const look = () => {
        if (over) return;
        const now = [...document.querySelectorAll('[data-need-id], [data-whole-text]')].map(e => e.dataset.needId ?? e.textContent).join('|'), at = performance.now();
        if (now !== was) [before, was, since] = [was, now, at];
        if (at - since <= 550) return requestAnimationFrame(look);
        over = true;
        done();
    };
    look();
    setTimeout(() => { over = true; fail(new Error(`the rows of Needs you never rested in ${limit} ms, last from ${String(before).slice(0, 300)} to ${was.slice(0, 300)}`)); }, limit);
})"""


CALM = {}  # by page, the App whose presses wait for the page's answers


def calmly(press):
    def pressed(locator, *args, **kwargs):
        if app := CALM.get(locator.page):
            app.settled()
        return press(locator, *args, **kwargs)
    return pressed


for name in ["click", "dblclick", "tap"]:
    setattr(Locator, name, calmly(getattr(Locator, name)))


class App:
    """One browser page signed in, and the chat it shows."""

    def __init__(self, browser, path=ROOT, wait=True, ahead=True, calm=False, shares=None, **ctx):
        """shares: answers for the file shares (SHARED), from the first load on; for a part that shows their pictures, as no test asks them.
        calm: before each press the page has the answers to all it asked (settled); for parts that keep no request waiting.
        ahead: the page saves the chats of the other bots on the device by itself, 1.5 s after a chat is live (ahead.ts); not in a browser that is asked to save data."""
        ctx = {"viewport": {"width": 1280, "height": 800}, **ctx}
        self.ctx = browser.new_context(**ctx)
        self.ctx.add_cookies([{"name": cookie_name, "value": cookie_value, "url": base}])
        if shares:
            self.ctx.route(lambda url: url in SHARED.values(), shares)
        if not ahead:
            self.ctx.add_init_script("Object.defineProperty(navigator, 'connection', { value: { saveData: true } })")
        self.page = self.ctx.new_page()
        self.errors, self.asks = [], set()
        if calm:
            CALM[self.page] = self
        self.page.on("pageerror", lambda e: self.errors.append(str(e)))
        self.page.on("request", self.asked)
        for ended in ["requestfinished", "requestfailed"]:
            self.page.on(ended, self.asks.discard)
        self.page.goto(base + path, wait_until="domcontentloaded")
        if wait:
            self.page.locator("[data-roster]").wait_for(state="attached")
        self.page.evaluate("window.samePage = true")

    @property
    def chat(self):
        return self.page.locator("section[data-shown]")

    @property
    def box(self):
        return self.chat.locator("textarea[name=text]")

    @property
    def rows(self):
        return self.chat.locator("article[data-key]")

    def row(self, text):
        return self.rows.filter(has_text=text)

    def roster(self, slug):
        return self.page.locator(f"li[data-bot={slug}]")

    def open(self, slug):
        self.roster(slug).locator("a").click()

    def send(self, text):
        self.box.fill(text)
        self.box.press("Enter")

    def mark(self, locator, name="kept"):
        locator.evaluate(f"el => {{ el.{name} = true }}")

    def marked(self, locator, name="kept"):
        return locator.evaluate(f"el => el.{name} === true")

    def scroller(self, js):
        return self.chat.locator("[data-chat]").evaluate(js)

    def card_settled(self):
        """Waits until the card in Scout's chat is as tall as what is in it. Until then it grows, and moves what is
        below it: a press aimed there lands in the card, and one of this chat's buttons does nothing."""
        outer = self.chat.locator("iframe.mcp-app-frame")
        card = outer.content_frame
        inner = card.locator("iframe.embed-frame:not(.pending)")
        panel = inner.content_frame
        expect(panel.get_by_role("button", name="Approve")).to_be_visible()
        given, needs = "e => parseFloat(e.style.height)", "e => Math.ceil(e.getBoundingClientRect().height)"
        eventually(lambda: inner.evaluate(given) == panel.locator("html").evaluate(needs)
                   and outer.evaluate(given) == card.locator("html").evaluate(needs), "the card has its height")

    def drawn(self):
        """Waits until what was just done here has been drawn."""
        drawn(self.page)

    def still(self):
        """Waits until nothing here moves any more."""
        still(self.page)

    def until(self, fn, what):
        """Waits for fn, which looks at what the page asked for."""
        return eventually(fn, what, page=self.page)

    def asked(self, request):
        if request.is_navigation_request():
            if request.frame == self.page.main_frame:
                self.asks.clear()  # the page before is gone, with what it asked
        elif "/api/" in request.url and "/stream" not in request.url:
            self.asks.add(request)

    def settled(self):
        """Waits until the page has the answers to all it asked, and has drawn them. A list, a menu or a note shows the last answer
        it had first: the newer one may move what is under it, and a press aimed at where a button was does nothing."""
        def rests():
            if self.asks:
                return False
            self.drawn()
            return not self.asks
        self.until(rests, "the page has all its answers")

    def live(self):
        """Waits until the live chat is here, not its saved copy, with all of its rows drawn (rows.ts), and stands still. Before its stream
        has answered there is only "Loading…": what is scrolled then is an empty box, and the chat opens at its own place after that."""
        expect(self.chat.locator("[data-chat] > [role=log]").filter(has_not_text=re.compile(r"^Loading…$"))).to_have_count(1)
        expect(self.chat.locator("[data-updating], [data-saved-card], [role=log][aria-live=off]")).to_have_count(0)
        self.still()

    def wheel(self, by):
        """Turns the mouse wheel over the chat, and waits until that has scrolled it."""
        was = self.scroller("b => b.scrollTop")
        self.page.mouse.wheel(0, by)
        eventually(lambda: self.scroller("b => b.scrollTop") != was, f"the wheel scrolled by {by}")
        self.still()

    def rested(self):
        """Waits until the rows of Needs you have been as they are for longer than a tap must wait after they moved (needsyou.tsx, MOVED_MS), by the page's own clock."""
        self.page.evaluate(RESTED, LIMIT_MS)

    def styled(self):
        """Waits until the page has its style sheets: the rules of one that did not come cannot be read."""
        self.page.wait_for_function("""() => [...document.querySelectorAll('link[rel=stylesheet]')].every(l => { try { return l.sheet.cssRules.length; } catch { return false; } })""")

    def measure(self):
        """What MEASURE sees, once nothing fades or slides in any more (what goes on for ever, as .breathe does, is let be, and so is the level of the microphone)."""
        self.styled()
        self.page.wait_for_function("() => !document.body.innerText.includes('Loading…')")
        self.drawn()
        return self.page.wait_for_function(f"""() => !document.getAnimations().some(a => a.playState === 'running' && a.effect.getComputedTiming().endTime !== Infinity && !a.effect.target?.closest('.dmeter'))
            && ({MEASURE})()""").json_value()

    def done(self):
        check(not self.errors, f"page errors: {self.errors}")
        check(self.page.evaluate("window.samePage === true"), "the page was loaded again")
        self.ctx.close()


def refused_files(browser):
    """A batch can contain both accepted and refused files."""
    for _, app, press in screens(browser):
        picker = app.chat.locator("input[type=file]")
        picker.set_input_files([{"name": f"note{i}.txt", "mimeType": "text/plain", "buffer": b"a"} for i in range(1, 11)])
        alert = app.chat.locator("[data-composer] [role=alert]")
        expect(alert).to_contain_text("note9.txt, note10.txt")
        expect(alert).to_contain_text("8 files, 4 MiB each, 8 MiB total")
        expect(app.chat.get_by_role("list", name="Attached files").locator("li")).to_have_count(8)
        press(app.chat.get_by_role("button", name="Remove note8.txt"))
        picker.set_input_files([{"name": "note9.txt", "mimeType": "text/plain", "buffer": b"a"}])
        expect(alert).to_have_count(0)


def sending(browser):
    app = App(browser, f"{ROOT}/chief")
    expect(app.row("Two things")).to_have_count(1)

    # it shows at once, however slow the server is, and is the same row once the server has it
    control("posts", slow=1500)
    app.box.fill("Book the example room")
    t = app.page.evaluate("""() => new Promise(done => {
        const el = document.querySelector('section[data-shown] textarea[name=text]'), at = performance.now();
        el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
        const look = () => [...document.querySelectorAll('section[data-shown] article')].some(a => a.textContent.includes('Book the example room'))
            ? done(performance.now() - at) : requestAnimationFrame(look);
        look();
    })""")
    check(t < 200, f"the message took {t} ms to show")
    mine = app.row("Book the example room")
    expect(mine.locator("[data-out=sending]")).to_have_text("Sending…")
    check(app.box.input_value() == "", "the box is not empty after a send")
    app.mark(mine)
    expect(mine).to_have_attribute("data-kind", "message")
    check(app.marked(mine), "the sent message was drawn again, not updated in place")
    expect(mine).to_have_count(1)
    control("posts")

    # keys: Shift+Enter is a line; an empty box sends nothing; Cmd+Enter sends once
    app.box.fill("One")
    app.box.press("Shift+Enter")
    app.box.type("Two")
    check(app.box.input_value() == "One\nTwo", "Shift+Enter did not add a line")
    app.box.press("Control+Enter")
    expect(app.row("One")).to_have_count(1)
    before = app.rows.count()
    app.box.press("Enter")
    expect(app.rows).to_have_count(before)
    expect(app.chat.get_by_role("button", name="Stop")).to_be_visible()  # turns are queued and the box is empty
    app.box.fill("x")
    expect(app.chat.get_by_role("button", name="Send")).to_be_enabled()
    app.box.fill("")

    # refused: the words stay, with Retry, also over a reload; sent again, they are posted once
    control("posts", refuse=1)
    app.send("Order the example cake")
    cake = app.row("Order the example cake")
    expect(cake.locator("[data-out=failed]")).to_contain_text("Not sent")
    app.page.reload()
    app.page.evaluate("window.samePage = true")
    expect(cake.locator("[data-out=failed]")).to_contain_text("Not sent")
    cake.get_by_role("button", name="Retry").click()
    expect(cake).to_have_attribute("data-kind", "message")

    # the answer is lost after the server took it: trying again must not post it twice
    control("posts", lose=1)
    app.send("Call the example vendor")
    vendor = app.row("Call the example vendor")
    eventually(lambda: vendor.get_attribute("data-kind") == "message" or vendor.locator("[data-out=failed]").count(), "an answer about the lost one")
    if vendor.locator("[data-out=failed]").count():
        vendor.get_by_role("button", name="Retry").click()
    expect(vendor).to_have_attribute("data-kind", "message")
    for text in ["Book the example room", "Order the example cake", "Call the example vendor"]:
        n = sql(f"SELECT count(*) FROM bot_messages WHERE body = '{text}'")[0][0]
        check(int(n) == 1, f"{text!r} was posted {n} times")
        expect(app.row(text)).to_have_count(1)

    # a failed one can be edited or dropped
    control("posts", refuse=2)
    app.send("First words")
    app.row("First words").get_by_role("button", name="Edit").click()
    check(app.box.input_value() == "First words", "Edit did not put the words back")
    app.box.press("Enter")
    app.row("First words").get_by_role("button", name="Discard").click()
    expect(app.row("First words")).to_have_count(0)
    control("posts")

    # files: by button, paste and drop, with a preview and a way out; then with the message
    app.chat.locator("input[type=file]").set_input_files([{"name": "plan.png", "mimeType": "image/png", "buffer": PNG}, {"name": "notes.txt", "mimeType": "text/plain", "buffer": b"example notes"}])
    chips = app.chat.get_by_role("list", name="Attached files").locator("li")
    expect(chips).to_have_count(2)
    expect(chips.first.locator("img")).to_be_visible()
    for kind in ["paste", "drop"]:
        app.box.evaluate("""(el, kind) => {
            const d = new DataTransfer();
            d.items.add(new File(['x'], kind + '.txt', { type: 'text/plain' }));
            el.dispatchEvent(kind === 'paste' ? new ClipboardEvent('paste', { clipboardData: d, bubbles: true, cancelable: true })
                : new DragEvent('drop', { dataTransfer: d, bubbles: true, cancelable: true }));
        }""", kind)
        expect(chips.filter(has_text=f"{kind}.txt")).to_have_count(1)
        app.chat.get_by_role("button", name=f"Remove {kind}.txt").click()
    expect(chips).to_have_count(2)
    app.send("Look at these")
    seen = app.row("Look at these")
    expect(seen).to_have_attribute("data-kind", "message")
    expect(chips).to_have_count(0)
    expect(seen.locator(".bot-attachment img")).to_be_visible()
    with app.page.expect_download() as dl:
        seen.get_by_role("button", name="notes.txt").click()
    check(Path(dl.value.path()).read_bytes() == b"example notes", "the download is not the file")

    # what the server rendered is all the HTML there is
    app.send("<img src=x onerror=alert(1)> **bold**")
    expect(app.row("bold").locator("strong")).to_have_text("bold")
    check(app.row("onerror").locator("img").count() == 0, "raw HTML was put in the page")
    app.done()


def edit_files(browser):
    """A rejected post keeps its uploads. A cut connection leaves the original files for Edit too."""
    for size, app, press in screens(browser):
        page = app.page
        picker = app.chat.locator("input[type=file]")
        chips = app.chat.get_by_role("list", name="Attached files")
        send = app.chat.get_by_role("button", name="Send", exact=True)
        image = {"name": "lake.png", "mimeType": "image/png", "buffer": PNG}
        notes = {"name": "notes.txt", "mimeType": "text/plain", "buffer": b"read me"}
        uploads = []
        page.on("request", lambda req: uploads.append(req.post_data_json["name"]) if req.url.endswith("/api/attachments") else None)

        def reload():
            page.reload()
            page.evaluate("window.samePage = true")
            app.live()

        text = f"Lake plans for {size}"
        control("posts", refuse=1)
        app.box.fill(text)
        picker.set_input_files([image, notes])
        press(send)
        failed = app.row(text).locator("[data-out=failed]")
        expect(failed).to_be_visible()
        reload()
        app.box.fill("Also")
        picker.set_input_files([{**notes, "name": "map.txt"}])
        # Keep one file read pending while a different thread and draft take the screen.
        page.evaluate("""() => {
            const read = Blob.prototype.arrayBuffer;
            Blob.prototype.arrayBuffer = async function() {
                Blob.prototype.arrayBuffer = read;
                await new Promise(resolve => { window.finishRead = resolve; });
                return read.call(this);
            };
        }""")
        press(failed.get_by_role("button", name="Edit"))
        page.wait_for_function("() => !!window.finishRead")
        press(app.chat.get_by_role("button", name="New chat"))
        page.wait_for_url(re.compile("thread="))
        app.box.fill("Other draft")
        page.evaluate("finishRead()")
        expect(page.locator("[data-out=failed]")).to_have_count(0)
        expect(app.box).to_have_value("Other draft")
        expect(chips).to_have_count(0)
        page.go_back()
        expect(app.box).to_have_value("Also\n\n" + text)
        names = ["map.txt", "lake.png", "notes.txt"]
        expect(chips.locator("[title]")).to_have_text(names)
        expect(failed).to_have_count(0)
        reload()
        expect(chips.locator("[title]")).to_have_text(names)
        expect(app.box).to_have_value("Also\n\n" + text)
        control("posts", refuse=1)
        press(send)
        press(failed.get_by_role("button", name="Retry"))
        sent = app.row(text)
        expect(sent).to_have_attribute("data-kind", "message")
        expect(sent.locator("[data-attachment-id]")).to_have_count(3)
        check(sent.locator("[data-attachment-id]").evaluate_all("els => els.map(e => e.dataset.name)") == names, "sent file order")
        check(uploads == ["lake.png", "notes.txt", "map.txt"], f"duplicate uploads: {uploads}")

        app.ctx.set_offline(True)
        picker.set_input_files([notes, image])
        app.box.fill("Lost connection")
        press(send)
        waiting = app.row("Lost connection").locator("[data-out=waiting]")
        press(waiting.get_by_role("button", name="Edit"))
        expect(chips.locator("[title]")).to_have_text(["notes.txt", "lake.png"])
        expect(app.box).to_have_value("Lost connection")
        app.ctx.set_offline(False)
        expect(waiting).to_have_count(0)
        check(int(sql("SELECT count(*) FROM bot_messages WHERE body LIKE 'Lost connection%'")[0][0]) == 0, "edited message went out")


def draft_note(name):
    return {"name": name, "mimeType": "text/plain", "buffer": name.encode()}


def edit_interrupted(browser):
    """Interrupt the message POST after both uploads. The new post must reuse both references."""
    for size, app, press in screens(browser):
        text = f"Picnic list for {size}"
        page = app.page
        sent = app.row(text)
        send = app.chat.get_by_role("button", name="Send", exact=True)
        uploads, cut = [], []
        page.on("request", lambda req: uploads.append(req.post_data_json["name"]) if req.url.endswith("/api/attachments") else None)
        path = "**/api/bots/*/messages"

        def disconnect(route):
            cut.append(route.request.post_data_json["text"])
            route.abort("connectionreset")

        page.route(path, disconnect)
        names = ["lake.png", "picnic.txt"]
        app.chat.locator("input[type=file]").set_input_files([
            {"name": names[0], "mimeType": "image/png", "buffer": PNG}, draft_note(names[1])])
        app.box.fill(text)
        press(send)
        waiting = sent.locator("[data-out=waiting]")
        press(waiting.get_by_role("button", name="Edit"))
        expect(app.box).to_have_value(text)
        expect(app.chat.locator("[data-composer] li [title]")).to_have_text(names)
        expect(waiting).to_have_count(0)
        page.unroute(path, disconnect)
        app.box.fill(text + " revised")
        press(send)
        expect(sent).to_have_attribute("data-kind", "message")
        attachments = sent.locator("[data-attachment-id]")
        expect(attachments).to_have_count(2)
        check(attachments.evaluate_all("els => els.map(e => e.dataset.name)") == names, "wrong attachments after Edit")
        check(uploads == names, f"upload attempts after Edit: {uploads}")
        rows = sql(f"SELECT body FROM bot_messages WHERE body LIKE '{text}%'")
        check(cut and rows == [[cut[0].replace(text, text + " revised", 1)]], "sent body or attachment references changed")


def edit_full(browser):
    """Use the keyboard to edit into a full box, remove two files and try again."""
    for size, app, press in screens(browser):
        picker = app.chat.locator("input[type=file]")
        chips = app.chat.get_by_role("list", name="Attached files")
        control("posts", refuse=1)
        picker.set_input_files([draft_note("map.txt"), draft_note("list.txt")])
        app.box.fill("Trip notes")
        press(app.chat.get_by_role("button", name="Send", exact=True))
        edit = app.row("Trip notes").locator("[data-out=failed]").get_by_role("button", name="Edit")
        expect(edit).to_be_visible()
        app.box.fill("Already here")
        names = [f"{i}.txt" for i in range(8)]
        picker.set_input_files([draft_note(n) for n in names])
        expect(chips.locator("[title]")).to_have_text(names)
        edit.focus()
        app.still()
        if OUT:
            app.page.screenshot(path=f"{OUT}/{size}-full-before.png", scale="css")
        app.page.keyboard.press("Enter")
        toast = app.page.locator("[data-toast]")
        expect(toast).to_contain_text("No room for map.txt, list.txt")
        expect(toast).to_contain_text("8 files, 4 MiB each, 8 MiB total")
        expect(edit).to_be_visible()
        expect(app.box).to_have_value("Already here")
        expect(chips.locator("[title]")).to_have_text(names)
        if OUT:
            app.page.screenshot(path=f"{OUT}/{size}-full-after.png", scale="css")
        for name in names[:2]:
            chips.get_by_role("button", name=f"Remove {name}").press("Space")
        expect(chips.locator("[title]")).to_have_text(names[2:])
        edit.press("Enter")
        expect(edit).to_have_count(0)
        expect(app.box).to_have_value("Already here\n\nTrip notes")
        expect(chips.locator("[title]")).to_have_text(names[2:] + ["map.txt", "list.txt"])


def edit_missing(browser):
    """Only the middle file has disappeared from the browser's store."""
    for size, app, press in screens(browser):
        page = app.page
        text = f"Recover the plan for {size}"
        names = ["first.txt", "missing.txt", "last.txt"]
        control("posts", refuse=1)
        app.chat.locator("input[type=file]").set_input_files([draft_note(n) for n in names])
        app.box.fill(text)
        press(app.chat.get_by_role("button", name="Send", exact=True))
        edit = app.row(text).locator("[data-out=failed]").get_by_role("button", name="Edit")
        expect(edit).to_be_visible()
        page.evaluate("""() => new Promise((resolve, reject) => {
            const open = indexedDB.open("intelligence-outbox");
            open.onerror = () => reject(open.error);
            open.onsuccess = () => {
                const db = open.result;
                const tx = db.transaction("files", "readwrite");
                const cursor = tx.objectStore("files").openCursor();
                cursor.onsuccess = () => {
                    const row = cursor.result;
                    if (!row || row.value[1]?.name !== "missing.txt") return tx.abort();
                    const files = row.value;
                    delete files[1];
                    row.update(files);
                };
                tx.oncomplete = () => { db.close(); resolve(); };
                tx.onabort = () => { db.close(); reject(new Error("no stored batch")); };
            };
        })""")
        page.reload()
        page.evaluate("window.samePage = true")
        app.live()
        press(edit)
        notice = app.chat.locator("[data-composer] [role=alert]")
        for visit in range(2):
            if visit:
                page.reload()
                page.evaluate("window.samePage = true")
                app.live()
            expect(app.box).to_have_value(text)
            expect(app.chat.locator("[data-composer] li [title]")).to_have_text([names[0], names[2]])
            expect(edit).to_have_count(0)
            expect(notice).to_contain_text("Could not read missing.txt")
            expect(notice).not_to_contain_text("last.txt")


def draft_retry(browser):
    """A single failed read must not let typing, attaching or submitting destroy a saved batch."""
    for size, app, press in screens(browser):
        page = app.page
        text = f"Restore after a busy database on {size}"
        picker = app.chat.locator("input[type=file]")
        send = app.chat.get_by_role("button", name="Send", exact=True)
        control("posts", refuse=1)
        picker.set_input_files([draft_note("keep.txt")])
        app.box.fill(text)
        press(send)
        press(app.row(text).locator("[data-out=failed]").get_by_role("button", name="Edit"))
        expect(app.box).to_have_value(text)
        page.add_init_script("""(() => {
            const get = IDBObjectStore.prototype.get;
            IDBObjectStore.prototype.get = function(key) {
                if (this.transaction.db.name === "intelligence-outbox" && this.name === "files") {
                    IDBObjectStore.prototype.get = get;
                    throw new Error("store busy");
                }
                return get.call(this, key);
            };
        })()""")
        page.reload()
        page.evaluate("window.samePage = true")
        app.live()
        notice = app.chat.locator("[data-composer] [role=alert]")
        expect(notice).to_contain_text("keep.txt")
        expect(send).to_be_disabled()
        app.box.fill(text + " edited")
        app.box.press("Control+Enter")
        picker.set_input_files([draft_note("extra.txt")])
        expect(app.box).to_have_value(text + " edited")
        press(notice.get_by_role("button", name="Retry"))
        expect(app.chat.locator("[data-composer] li [title]")).to_have_text(["keep.txt"])
        expect(send).to_be_enabled()
        expect(notice).to_have_count(0)


def streaming(browser):
    app = App(browser, f"{ROOT}/chief", permissions=["clipboard-read", "clipboard-write"], calm=True)
    chief = main_thread("chief")
    app.send("How is the example launch?")
    expect(app.row("How is the example launch?")).to_have_attribute("data-kind", "message")
    turn = control("start", thread=chief)
    live = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
    expect(live).to_contain_text("Thinking…")
    expect(app.chat.locator("[data-status]")).to_have_text("Thinking…")
    expect(app.roster("chief").locator("[data-preview]")).to_have_text("Working…")
    app.mark(live)

    # what it does is said in plain words, never as the command
    control("tool", turn=turn, text="git status", status="running")
    steps = live.locator("details[data-doing]")
    expect(steps.locator("[data-step]")).to_have_text(["Checking the code"])
    steps.locator("summary").click()
    expect(steps.locator("summary")).to_contain_text("Checking the code")
    steps.locator("summary").click()  # opened by hand, it stays open
    expect(live.get_by_role("link", name="Open the live transcript")).to_be_visible()
    control("retool", turn=turn, text="git status", status="completed")
    control("write", turn=turn, text="The notes are **drafted**.")
    expect(live.locator(":scope > .prose strong")).to_have_text("drafted")
    first = live.locator(":scope > .prose > p").first
    app.mark(first)
    for n in range(2, 7):
        control("rewrite", turn=turn, text="The notes are **drafted**.\n\n" + "\n\n".join(f"Point {i} is done." for i in range(2, n + 1)))
        expect(live).to_contain_text(f"Point {n} is done.")
    check(app.marked(first), "a finished paragraph was drawn again while the reply grew")
    check(steps.evaluate("d => d.open"), "the opened steps closed while the reply grew")
    height = live.evaluate("el => el.getBoundingClientRect().height")

    final = "The notes are **drafted**.\n\n" + "\n\n".join(f"Point {i} is done." for i in range(2, 7))
    control("reply", turn=turn, text=final)
    expect(live).to_have_attribute("data-kind", "message")
    expect(live).to_have_count(1)
    check(app.marked(live) and app.marked(first), "the posted reply was drawn anew, not in place")
    check(steps.evaluate("d => d.open"), "the steps closed when the reply was posted")
    steps.locator("summary").click()
    control("finish", turn=turn, status="succeeded")
    expect(live.locator("[data-transcript]")).to_have_attribute("href", re.compile("bot-agent-1"))
    expect(app.row("Point 6 is done.")).to_have_count(1)
    check(height > 0, "the live reply had no height")

    # Stop, and a turn that fails without a reply
    app.send("Try the example build")
    expect(app.row("Try the example build")).to_have_attribute("data-kind", "message")
    control("start", thread=chief)
    expect(app.chat.locator("[data-kind=live]")).to_have_count(1)
    app.chat.get_by_role("button", name="Stop").click()
    expect(app.chat.locator("[data-kind=live]")).to_have_count(0)
    app.send("Try it again")
    expect(app.row("Try it again")).to_have_attribute("data-kind", "message")
    turn = control("start", thread=chief)
    control("finish", turn=turn, status="failed", error="the example host went away")
    failed = app.chat.locator(f"[data-turn-failed='{turn}']")
    expect(failed).to_contain_text("Not answered.")
    expect(failed.get_by_text("the example host went away")).to_be_hidden()
    failed.locator("summary").click()
    expect(failed.get_by_text("the example host went away")).to_be_visible()

    # code can be copied
    control("say", thread=chief, text="Run this:\n\n```\nmake example\n```")
    app.chat.locator("pre").last.hover()
    app.chat.get_by_role("button", name="Copy code").last.click()
    expect(app.chat.get_by_role("button", name="Copy code").last).to_have_text("Copied")
    check(app.page.evaluate("navigator.clipboard.readText()").strip() == "make example", "Copy copied something else")

    # /goal answers in the chat, and works in a thread of its own: its strip in the main chat leads there
    expect(app.page.locator("[data-goal-strip]")).to_have_count(0)
    app.send("/goal Tidy the example docs")
    strip = app.chat.locator("[data-goal-strip]")
    expect(app.row("Started goal")).to_have_count(1)
    expect(strip.get_by_role("button", name="Goal: Tidy the example docs. Open its thread")).to_be_visible()
    goal = eventually(lambda: sql("SELECT thread_id::text FROM bot_goals WHERE title = 'Tidy the example docs'"), "the goal")[0][0]
    check(goal != chief, "the goal works in the main chat")
    app.chat.get_by_role("button", name="Chief: threads").click()
    app.page.locator("[data-thread-menu]").get_by_role("link", name="Tidy the example docs").click()
    expect(strip).to_contain_text("Tidy the example docs")
    app.chat.get_by_role("button", name="New chat").click()
    expect(app.chat.get_by_text("No messages in this thread yet")).to_be_visible()
    expect(strip).to_have_count(0)
    app.page.wait_for_url(re.compile("thread="))
    app.send("Meanwhile, in the side thread")
    expect(app.row("Meanwhile")).to_have_attribute("data-kind", "message")

    # one thread's work is not another's: its reply and state show only there
    turn = control("start", thread=goal)
    control("write", turn=turn, text="Goal thread words")
    expect(app.roster("chief").locator("[data-preview]")).to_contain_text("Goal: Tidy the example docs")
    expect(app.chat.locator("[data-status]")).to_have_text("Queued")
    expect(app.row("Goal thread words")).to_have_count(0)
    app.page.go_back()
    expect(app.row("Goal thread words")).to_have_count(1)
    expect(app.chat.locator("[data-status]")).to_have_text("Writing its reply")
    strip.get_by_role("button", name="Pause").click()
    expect(strip).to_have_count(0)
    app.done()


def switching(browser):
    app = App(browser, calm=True)
    expect(app.page.get_by_role("heading", name="Chief is ready")).to_be_visible()
    app.open("chief")
    expect(app.row("Two things")).to_have_count(1)
    check(app.page.url == base + ROOT + "/chief" and app.page.title().startswith("Chief"), f"at {app.page.url}, {app.page.title()}")
    app.box.fill("A draft for Chief")
    app.open("scout")
    expect(app.row("Please review this example token request.")).to_have_count(1)
    check(app.box.input_value() == "", "Scout's box has Chief's draft")
    app.box.fill("A draft for Scout")

    # an MCP App stays as it is, whatever else happens (its page is loaded once)
    frame = app.chat.locator("iframe.mcp-app-frame")
    expect(frame).to_have_count(1)
    app.chat.frame_locator("iframe.mcp-app-frame").locator(".card-summary").first.wait_for()
    app.chat.frame_locator("iframe.mcp-app-frame").frame_locator("iframe.embed-frame").get_by_role("button", name="Approve").wait_for()
    loads = []
    app.page.on("framenavigated", lambda f: loads.append(f.url) if f != app.page.main_frame else None)
    app.mark(frame)
    scout = main_thread("scout")
    control("say", thread=scout, text="One more thing")
    expect(app.row("One more thing")).to_have_count(1)

    # seen chats are there in the same frame, from memory
    ms = app.page.evaluate("""() => new Promise(done => {
        const at = performance.now();
        document.querySelector('li[data-bot=chief] a').click();
        const look = () => document.querySelector('section[data-shown]')?.textContent.includes('Two things') ? done(performance.now() - at) : requestAnimationFrame(look);
        look();
    })""")
    check(ms < 200, f"switching took {ms} ms")
    check(app.box.input_value() == "A draft for Chief", "Chief's draft is gone")
    expect(app.box).to_be_focused()
    app.page.go_back()
    expect(app.row("One more thing")).to_be_visible()
    check(app.box.input_value() == "A draft for Scout", "Scout's draft is gone")
    check(app.marked(frame) and not loads, f"the MCP App was loaded again: {loads}")
    check(frame.get_attribute("sandbox") == "allow-scripts allow-forms", "the review app's sandbox changed")
    app.page.go_forward()
    expect(app.row("Two things")).to_be_visible()

    # the roster is live while another chat is open
    order = lambda: app.page.locator("[data-roster] li[data-bot]").evaluate_all("els => els.slice(0, 2).map(e => e.dataset.bot)")
    control("say", thread=scout, text="The **example feed** changed")
    expect(app.roster("scout").locator("[data-preview]")).to_have_text("The example feed changed")
    expect(app.roster("scout").locator("[data-unread]")).to_have_text("1")
    check(order() == ["chief", "scout"], f"order {order()}: the primary is first")
    app.open("scout")
    expect(app.roster("scout").locator("[data-unread]")).to_have_count(0)
    expect(app.row("The example feed changed")).to_have_count(1)

    # threads: the menu, a deep link, a reload
    app.open("chief")
    app.chat.get_by_role("button", name="New chat").click()
    app.page.wait_for_url(re.compile("thread="))
    app.send("A side question")
    expect(app.row("A side question")).to_have_attribute("data-kind", "message")
    side = app.page.url
    check("?thread=" in side, f"a new chat is at {side}")
    app.chat.get_by_role("button", name="Chief: threads").click()
    menu = app.page.locator("[data-thread-menu]")
    expect(menu.locator("a[aria-current=page]")).to_contain_text("Thread")
    menu.get_by_role("link", name="Main").click()
    expect(app.row("Two things")).to_be_visible()
    app.chat.get_by_role("button", name="Chief: threads").click()
    menu.get_by_role("link", name="weekly-plan").click()
    reader = app.page.locator("[data-reader]")
    expect(reader.locator("strong")).to_have_text("Ship")
    check(app.page.url.endswith(f"{ROOT}/chief/pages/weekly-plan"), f"the page is at {app.page.url}")
    reader.get_by_role("button", name="Back to Chief").click()
    expect(app.row("Two things")).to_be_visible()

    # search, folds, an archived bot, an address of nobody
    search = app.page.get_by_role("searchbox", name="Search bots")
    search.fill("feeds")
    expect(app.page.locator("[data-roster] li")).to_have_count(1)
    search.fill("nobody-at-all")
    expect(app.page.get_by_text("No matches.")).to_be_visible()
    search.fill("")
    check(app.page.get_by_role("link", name=re.compile("classic", re.I)).count() == 0, "a link to another Bots app")
    app.page.get_by_text("Paused (1)").click()
    app.open("helper")
    expect(app.chat).to_contain_text("This bot is paused")
    app.page.get_by_text("Archived (1)").click()
    app.open("gone")
    expect(app.chat).to_contain_text("This bot is archived")
    expect(app.box).to_have_count(0)
    app.done()

    deep = App(browser, side[len(base):], calm=True)
    expect(deep.row("A side question")).to_have_count(1)
    deep.page.reload()
    deep.page.evaluate("window.samePage = true")
    expect(deep.row("A side question")).to_have_count(1)
    # its page switcher is the shared one, and other pages do not get the app's styles
    deep.page.locator(".nav-sw-btn").click()
    expect(deep.page.locator("#nav-menu")).to_be_visible()
    deep.done()
    for scheme, bg in [("light", 200), ("dark", 60)]:
        app = App(browser, f"{ROOT}/chief", color_scheme=scheme, calm=True)
        shade = app.page.evaluate("Number(getComputedStyle(document.querySelector('section[data-shown]')).backgroundColor.match(/\\d+/)[0])")
        check(shade > bg if scheme == "light" else shade < bg, f"{scheme}: background {shade}")
        app.done()


def scrolling(browser):
    api("POST", "/api/bots/chief/read")
    app = App(browser, f"{ROOT}/chief")
    chief = main_thread("chief")
    expect(app.row("Two things")).to_be_visible()
    left = "b => Math.round(b.scrollHeight - b.clientHeight - b.scrollTop)"
    eventually(lambda: app.scroller(left) <= 1, "the chat opens at its end")
    app.send("Tell me about the launch")
    expect(app.row("Tell me about the launch")).to_have_attribute("data-kind", "message")
    turn = control("start", thread=chief)
    control("write", turn=turn, text="Starting.")
    expect(app.row("Starting.")).to_be_visible()

    # at the end, it follows
    text = "Starting."
    for n in range(8):
        text += f"\n\nLine {n} of the answer."
        control("rewrite", turn=turn, text=text)
    expect(app.row("Line 7 of the answer.")).to_be_visible()
    eventually(lambda: app.scroller(left) <= 1, "following the reply")

    # scrolled up, even a little, nothing moves what is being read
    app.chat.locator("[data-chat]").hover()
    app.page.mouse.wheel(0, -120)
    eventually(lambda: app.scroller(left) > 60, "scrolled up")
    app.still()
    app.page.evaluate("""() => {
        const b = document.querySelector('section[data-shown] [data-chat]'), top = b.getBoundingClientRect().top;
        const el = [...b.querySelectorAll('article')].find(a => a.getBoundingClientRect().bottom > top + 1);
        window.moved = 0;
        const was = el.getBoundingClientRect().top;
        const look = () => { window.moved = Math.max(window.moved, Math.abs(el.getBoundingClientRect().top - was)); window.looking = requestAnimationFrame(look); };
        look();
    }""")
    for n in range(8, 16):
        text += f"\n\nLine {n} of the answer."
        control("rewrite", turn=turn, text=text)
    expect(app.row("Line 15 of the answer.")).to_have_count(1)
    # a reply the reader has seen begin is not new as it grows
    expect(app.page.locator("section[data-shown] [data-to-end]")).to_have_text("Latest")
    control("reply", turn=turn, text=text)
    control("finish", turn=turn, status="succeeded")
    control("say", thread=chief, text="And another message")
    expect(app.row("And another message")).to_have_count(1)
    app.page.set_viewport_size({"width": 1280, "height": 700})
    app.page.wait_for_function("innerHeight === 700")
    app.still()
    moved = app.page.evaluate("window.moved")
    check(moved <= 1, f"what was being read moved {moved} px")
    button = app.page.locator("section[data-shown] [data-to-end]")
    expect(button).to_have_text("New messages")

    # the place is kept: over another chat, and over a reload
    app.wheel(-1500)
    place = """b => { const top = b.getBoundingClientRect().top;
        const el = [...b.querySelectorAll('article')].find(a => a.getBoundingClientRect().bottom > top + 1);
        return [el.textContent.slice(0, 30), Math.round(el.getBoundingClientRect().top - top)]; }"""
    was = app.scroller(place)
    app.open("scout")
    expect(app.row("Please review")).to_be_visible()
    app.open("chief")
    expect(app.chat).to_have_attribute("data-pane", chief)
    app.live()
    now = app.scroller(place)
    check(now[0] == was[0] and abs(now[1] - was[1]) <= 1, f"after another chat: {was} became {now}")
    app.open("scout")
    expect(app.row("Please review")).to_be_visible()
    control("say", thread=chief, text="Said while away")
    app.page.go_back()  # the browser's back is to where they were, whatever is new
    expect(app.row("Said while away")).to_have_count(1)
    now = app.scroller(place)
    check(now[0] == was[0] and abs(now[1] - was[1]) <= 1, f"back from another chat: {was} became {now}")
    eventually(lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'chief'")[0][0] == 0, "read")
    app.page.reload()
    app.page.evaluate("window.samePage = true")
    expect(app.row("Said while away")).to_have_count(1)
    app.live()
    now = app.scroller(place)
    check(now[0] == was[0] and abs(now[1] - was[1]) <= 1, f"after a reload: {was} became {now}")

    button.click()
    eventually(lambda: app.scroller(left) <= 1, "back at the end")
    expect(button).to_have_count(0)
    # it goes as well once the reader scrolls there
    app.chat.locator("[data-chat]").hover()
    app.page.mouse.wheel(0, -900)
    eventually(lambda: app.scroller(left) > 100, "scrolled up")
    control("say", thread=chief, text="Said above the end")
    expect(button).to_have_text("New messages")
    app.page.mouse.wheel(0, 9000)
    eventually(lambda: app.scroller(left) <= 1, "scrolled to the end")
    expect(button).to_have_count(0)
    # a draft of several lines makes the box taller: at the end, the chat goes on following
    app.box.click()
    for n in range(4):
        app.page.keyboard.type(f"line {n}")
        app.page.keyboard.press("Shift+Enter")
        app.drawn()
        check(app.scroller(left) <= 1, f"line {n} of a draft left the chat {app.scroller(left)} px from its end")
    expect(button).to_have_count(0)
    control("say", thread=chief, text="Said over a long draft")
    expect(app.row("Said over a long draft")).to_be_visible()
    eventually(lambda: app.scroller(left) <= 1, "following over a long draft")
    # and scrolled up, typing does not move what is read
    app.chat.locator("[data-chat]").hover()
    app.wheel(-700)
    was = app.scroller(place)
    app.box.focus()
    for key in ["a", "Shift+Enter", "b", "Backspace", "Backspace"]:
        app.page.keyboard.press(key)
        app.drawn()
    now = app.scroller(place)
    check(now[0] == was[0] and abs(now[1] - was[1]) <= 1, f"typing moved {was} to {now}")

    # after 2 minutes without a move, the next message goes to the end; live activity does not
    app.page.evaluate("() => { const real = Date.now; Date.now = () => real() + 125000; }")
    app.page.wait_for_timeout(200)  # nothing may happen: with no new message the chat stays
    check(app.scroller(left) > 100, "it moved with no new message")
    control("say", thread=chief, text="Said after two minutes")
    expect(app.row("Said after two minutes")).to_be_visible()
    eventually(lambda: app.scroller(left) <= 1, "an inactive reader is taken to a new message")
    app.box.fill("")
    # a move counts: the next one leaves the reader alone
    app.chat.locator("[data-chat]").hover()
    app.wheel(-900)
    control("say", thread=chief, text="Said to an active reader")
    expect(app.row("Said to an active reader")).to_have_count(1)
    check(app.scroller(left) > 100, "an active reader was moved")

    # sending goes to the end from anywhere
    app.wheel(-900)
    eventually(lambda: app.scroller(left) > 100, "scrolled up again")
    app.send("From up here")
    eventually(lambda: app.scroller(left) <= 1, "a sent message is in view")
    app.done()


def hear(ws):
    """AssemblyAI's stream: it hears three words."""
    ws.send(json.dumps({"type": "Begin"}))
    ws.send(json.dumps({"type": "Turn", "turn_order": 0, "transcript": "Said out loud"}))
    ws.on_message(lambda m: ws.send(json.dumps({"type": "Termination"})) if isinstance(m, str) and "Terminate" in m else None)


# what a thumb would miss
SMALL = """() => [...document.querySelectorAll('#bots-next button, #bots-next a, #bots-next summary, #bots-next input, #bots-next select, #bots-next textarea, .topbar button')]
        .filter(e => e.checkVisibility({ visibilityProperty: true, opacityProperty: false }) && !e.closest('.prose') && e.type !== 'checkbox' && e.type !== 'radio' && !e.closest('[inert]'))
        .map(e => [e.getAttribute('aria-label') || e.textContent.trim().slice(0, 40) || e.name, e.getBoundingClientRect()])
        .filter(([, r]) => r.width > 0 && (r.height < 43.5 || r.width < 40)).map(([n, r]) => `${n}: ${Math.round(r.width)}x${Math.round(r.height)}`)"""


def phone(browser):
    app = App(browser, viewport={"width": 390, "height": 844}, is_mobile=True, has_touch=True, device_scale_factor=2, permissions=["microphone"], calm=True)
    chief = main_thread("chief")
    app.page.route_web_socket(re.compile("assemblyai"), hear)

    # the roster is the whole screen; a tap opens a chat; back returns
    expect(app.page.locator("[data-roster]")).to_be_visible()
    app.page.locator("[data-roster]").get_by_role("link", name="Chief, your primary bot").tap()
    expect(app.row("Two things")).to_be_visible()
    expect(app.page.locator("[data-roster]")).to_be_hidden()
    check(app.box.evaluate("el => document.activeElement !== el"), "opening a chat opened the keyboard")
    app.chat.get_by_role("button", name="Back to Bots").tap()
    expect(app.page.locator("[data-roster]")).to_be_visible()
    app.roster("scout").tap()
    expect(app.row("Please review")).to_be_visible()
    app.page.go_back()
    expect(app.page.locator("[data-roster]")).to_be_visible()

    check(not app.page.evaluate(SMALL), f"small targets in the roster: {app.page.evaluate(SMALL)}")
    app.page.goto(base + ROOT + "/chief")
    app.page.evaluate("window.samePage = true")
    expect(app.row("Two things")).to_be_visible()
    check(not app.page.evaluate(SMALL), f"small targets in a chat: {app.page.evaluate(SMALL)}")
    check(app.page.evaluate(FITS), "the page is wider than the screen")

    # Back to Bots is the roster, however the chat was reached
    roster, back = app.page.locator("[data-roster]"), app.chat.get_by_role("button", name="Back to Bots")

    def home(after):
        back.tap()
        expect(roster).to_be_visible(timeout=3000)
        check(app.page.url == base + ROOT, f"{after}, Back to Bots went to {app.page.url}")
        roster.get_by_role("link", name="Chief, your primary bot").tap()
        expect(app.row("Two things")).to_be_visible()
    for _ in range(2):
        at = app.page.url
        app.chat.get_by_role("button", name="New chat").tap()
        app.page.wait_for_function("at => location.href !== at", arg=at)
    home("after two new chats")
    menu = app.page.locator("[data-thread-menu]")
    app.chat.get_by_role("button", name="Chief: threads").tap()
    menu.get_by_role("link", name="Thread").first.tap()
    app.chat.get_by_role("button", name="Chief: threads").tap()
    menu.get_by_role("link", name="Main").tap()
    home("after switching threads")
    app.chat.get_by_role("button", name="Chief: threads").tap()
    menu.get_by_role("link", name="weekly-plan").tap()
    app.page.get_by_role("button", name="Back to Chief").tap()
    home("after a living page")

    # Enter is a line where the keyboard is on the screen
    app.box.tap()
    app.page.keyboard.type("One")
    app.page.keyboard.press("Enter")
    app.page.keyboard.type("Two")
    check(app.box.input_value() == "One\nTwo", "Enter did not add a line on a phone")
    app.chat.get_by_role("button", name="Send").tap()
    expect(app.row("One")).to_have_attribute("data-kind", "message")
    expect(app.box).to_be_focused()  # typing goes on: the keyboard stays

    # the composer is above the keyboard, whether it resizes the page or only the visual viewport (iOS)
    composer = "() => document.querySelector('section[data-shown] [data-composer]').getBoundingClientRect().bottom"
    app.page.set_viewport_size({"width": 390, "height": 500})
    eventually(lambda: app.page.evaluate(composer) <= 500, "the composer above the keyboard")
    header = app.page.evaluate("document.querySelector('section[data-shown] header').getBoundingClientRect().top")
    check(header >= 0, f"the header is off the screen: {header}")
    app.page.set_viewport_size({"width": 390, "height": 844})
    app.page.evaluate("""() => {
        Object.defineProperty(visualViewport, 'height', { value: 480, configurable: true });
        Object.defineProperty(visualViewport, 'offsetTop', { value: 60, configurable: true });
        visualViewport.dispatchEvent(new Event('resize'));
    }""")
    eventually(lambda: app.page.evaluate(composer) <= 540, "the composer above an iOS keyboard")
    top = app.page.evaluate("document.querySelector('section[data-shown] header').getBoundingClientRect().top")
    check(abs(top - 60) <= 1, f"the header is not at the top of what is visible: {top}")
    app.page.evaluate("""() => { delete visualViewport.height; delete visualViewport.offsetTop; visualViewport.dispatchEvent(new Event('resize')); }""")

    # a voice note: sent or cancelled, the keyboard stays closed
    app.box.evaluate("el => el.blur()")
    expect(app.chat.locator(".dictation")).to_be_hidden()
    for how in ["Send", "Cancel dictation"]:
        app.chat.get_by_role("button", name="Dictate").tap()
        expect(app.box).to_have_value("Said out loud")
        app.chat.locator(".dictation").get_by_role("button", name=how).tap()
        expect(app.chat.locator(".dictation")).to_be_hidden()
        check(app.box.evaluate("el => document.activeElement !== el"), f"{how}: the keyboard opened")
        check(app.box.input_value() == "", f"{how}: the box is not empty")
    expect(app.row("Said out loud")).to_have_count(1)

    # the workspace and the New bot form fill the screen
    app.chat.get_by_role("button", name="Workspace").tap()
    drawer = app.page.locator("[data-workspace]")
    for tab in ["Goals", "Pages", "Memory", "Skills", "Routines", "Settings"]:
        drawer.get_by_role("tab", name=tab).tap()
        expect(drawer.get_by_role("tab", name=tab)).to_have_attribute("aria-selected", "true")
        expect(drawer.get_by_role("tabpanel")).not_to_contain_text("Loading…")
        app.still()
        check(not app.page.evaluate(SMALL), f"small targets in {tab}: {app.page.evaluate(SMALL)}")
        wide = drawer.get_by_role("tabpanel").evaluate("e => e.scrollWidth - e.clientWidth")
        check(wide <= 0, f"{tab} is {wide} px too wide")
    app.page.go_back()
    expect(drawer).to_have_count(0)
    expect(app.row("Two things")).to_have_count(1)
    app.chat.get_by_role("button", name="Back to Bots").tap()
    app.page.get_by_role("button", name="New bot").tap()
    expect(app.page.get_by_role("dialog", name="Create new Bot")).to_be_visible()
    check(not app.page.evaluate(SMALL), f"small targets in New bot: {app.page.evaluate(SMALL)}")
    check(chief, "no thread")
    app.done()


def workspace(browser):
    app = App(browser, f"{ROOT}/chief", calm=True)
    app.page.on("dialog", lambda d: d.accept())
    app.chat.get_by_role("button", name="Workspace").click()
    drawer = app.page.locator("[data-workspace]")
    tab = lambda name: drawer.get_by_role("tab", name=name).click()
    toast = app.page.locator("[data-toast]")

    # pages: rendered, edited, made
    check(app.page.url.endswith("#pages"), f"the workspace is at {app.page.url}")
    drawer.get_by_role("button", name="Edit pages/weekly-plan.md").click()
    editor = drawer.locator("[data-editor]")
    text = editor.get_by_role("textbox", name="File content")
    expect(text).to_have_value(re.compile("Weekly plan"))
    text.fill("# Weekly plan\n\nMine")
    control("file", bot="chief", path="pages/weekly-plan.md", content="# Weekly plan\n\nThe bot's")
    editor.get_by_role("button", name="Save").click()
    expect(editor.get_by_role("alert")).to_contain_text("What you wrote is still here")
    expect(text).to_have_value("# Weekly plan\n\nMine")
    editor.get_by_role("button", name="Load latest").click()
    expect(text).to_have_value("# Weekly plan\n\nThe bot's")
    text.fill("# Weekly plan\n\nOurs")
    editor.get_by_role("button", name="Save").click()
    expect(toast).to_contain_text("Saved pages/weekly-plan.md")
    drawer.get_by_role("button", name="Edit pages/weekly-plan.md").click()
    editor.get_by_role("button", name="History").click()
    expect(editor.locator("[data-revisions] li")).to_have_count(3)
    editor.get_by_role("button", name="rev 1").click()
    expect(text).to_have_value(re.compile("example launch"))
    editor.get_by_role("button", name="Close").click()
    drawer.get_by_role("textbox", name="New page name").fill("Trip plan")
    drawer.get_by_role("button", name="New page").click()
    text.fill("# Trip plan\n\nPack")
    editor.get_by_role("button", name="Save").click()
    expect(drawer.get_by_role("link", name="pages/Trip-plan.md")).to_be_visible()

    # memory: search, a new note, delete; skills
    tab("Memory")
    drawer.get_by_role("searchbox", name="Search the bot's files").fill("prefers short")
    drawer.get_by_role("button", name="Search").click()
    expect(drawer.locator("[data-hits] mark").first).to_be_visible()
    drawer.locator("[data-hits]").get_by_role("button", name="memory/2026-12-20.md").click()
    expect(text).to_have_value("Example owner prefers short notes.")
    editor.get_by_role("button", name="Delete").click()
    expect(toast).to_contain_text("Deleted memory/2026-12-20.md")
    expect(drawer.get_by_role("button", name="memory/2026-12-20.md", exact=True)).to_have_count(0)
    tab("Skills")
    expect(drawer.get_by_role("tabpanel")).to_contain_text("SKILL.md")
    expect(drawer.get_by_role("tabpanel")).to_contain_text("skill library")

    # goals
    tab("Goals")
    drawer.get_by_role("button", name="+ New goal").click()
    drawer.get_by_label("Objective").fill("Tidy the example docs")
    drawer.get_by_label(re.compile("^Title")).fill("Tidy docs")
    drawer.get_by_role("button", name="Start goal").click()
    goal = drawer.locator("[data-goal]").filter(has_text="Tidy docs")
    expect(goal).to_contain_text("Working")
    expect(toast).to_have_text("Goal created: it works in a thread of its own.")
    thread = sql("SELECT thread_id::text FROM bot_goals WHERE title = 'Tidy docs'")[0][0]
    check(thread != main_thread("chief"), "the goal works in the main chat, not in a thread of its own")
    goal.get_by_text("Activity timeline").click()
    expect(goal.locator("li").first).to_be_visible()
    goal.get_by_role("button", name="Pause").click()
    expect(goal).to_contain_text("Paused")
    goal.get_by_role("button", name="Resume").click()
    expect(goal).to_contain_text("Working")
    goal.get_by_role("button", name="Cancel").click()
    expect(drawer.get_by_text("Completed & canceled (1)")).to_be_visible()
    # a goal's title, open or not, leads to its thread
    api("POST", "/api/bots/chief/goals", {"title": "Plan the launch", "objective": "Plan it"})
    launch = sql("SELECT thread_id::text FROM bot_goals WHERE title = 'Plan the launch'")[0][0]
    drawer.get_by_text("Completed & canceled (1)").click()
    for title, its in [("Tidy docs", thread), ("Plan the launch", launch)]:
        link = drawer.locator("[data-goal]").get_by_role("link", name=title, exact=True)
        expect(link).to_have_attribute("href", f"{ROOT}/chief?thread={its}")
    link.click()
    expect(drawer).to_have_count(0)
    app.page.wait_for_url(f"**{ROOT}/chief?thread={launch}")
    expect(app.chat.get_by_role("heading", name="Chief").locator("..")).to_contain_text("Plan the launch")
    expect(app.row("Plan it")).to_be_visible()
    app.page.go_back()
    expect(drawer).to_be_visible()

    # routines: what one says, its log, a gate test, an edit, a new one
    tab("Routines")
    card = drawer.locator("[data-routine]").filter(has_text="Morning sweep")
    expect(card).to_contain_text("daily at 07:00 (UTC)")
    expect(card).to_contain_text("test -s queue.txt")
    card.get_by_text("Firing log").click()
    expect(card).to_contain_text("gate skipped · no model run")
    expect(card).to_contain_text("gate timed out")
    result = {"ok": True, "wakeAgent": False, "validJson": True, "exitCode": 0, "durationMs": 12, "host": "host-1", "error": "", "summary": "Queue empty", "data": None, "stdout": "{\"wakeAgent\": false}", "stderr": "a warning"}
    asked = []

    def gate(route):
        asked.append((route.request.url, route.request.post_data))
        route.fulfill(json=result)
    app.page.route("**/test-gate", gate)
    card.get_by_role("button", name="Test gate").click()
    expect(card.locator("[data-gate-result]")).to_contain_text("Skips: no model run")
    expect(card.locator("[data-gate-result]")).to_contain_text("valid JSON · wakeAgent false · exit 0 · 12 ms · on host-1")
    expect(card.get_by_text("a warning")).to_be_visible()
    card.get_by_role("button", name="Run now").click()
    expect(toast).to_contain_text("Queued: its turn runs next.")
    card.get_by_role("button", name="Pause").click()
    expect(card).to_contain_text("paused")
    card.get_by_role("button", name="Resume").click()
    expect(card.get_by_role("button", name="Pause")).to_be_visible()
    card.get_by_role("button", name="Edit").click()
    form = drawer.get_by_role("form", name="Edit Morning sweep")
    form.get_by_label("Gate command").fill("test -s other.txt")
    form.get_by_role("button", name="Test gate").click()
    expect(form.locator("[data-gate-result]")).to_be_visible()
    check(json.loads(asked[-1][1]) == {"gateCommand": "test -s other.txt"} and "/routines/" not in asked[-1][0], f"asked {asked[-1]}")
    result.update(wakeAgent=True, summary="2 new files", data={"files": [1, 2]}, stderr="")
    form.get_by_role("button", name="Test gate").click()
    for text in ["Wakes the agent", "2 new files", '{"files":[1,2]}']:
        expect(form.locator("[data-gate-result]")).to_contain_text(text)
    result.update(ok=False, wakeAgent=False, validJson=False, exitCode=2, error="gate exited 2", summary="", data=None, stdout="", stderr="sh: Syntax error")
    form.get_by_role("button", name="Test gate").click()
    for text in ["Fails: the routine would not run", "not valid JSON", "exit 2", "gate exited 2", "sh: Syntax error", "(empty)"]:
        expect(form.locator("[data-gate-result]")).to_contain_text(text)
    form.get_by_label("Gate command").fill(" ")
    form.get_by_role("button", name="Test gate").click()
    expect(toast).to_contain_text("Write a gate command to test first.")
    check(len(asked) == 4, f"an empty gate was tested: {asked}")
    form.get_by_label("Gate command").fill("test -s other.txt")
    isolated = form.locator("input[name=isolatedSession]")
    check(isolated.is_checked(), "the routine is isolated, and its form does not say so")
    isolated.uncheck()
    form.get_by_text("every", exact=True).click()
    form.locator("input[name=every]").fill("90m")
    form.get_by_role("button", name="Save routine").click()
    expect(card).to_contain_text("every 1h30m")
    card.get_by_role("button", name="Edit").click()
    form = drawer.get_by_role("form", name="Edit Morning sweep")
    check(not isolated.is_checked(), "the routine is no longer isolated, and its form says it is")
    check(form.locator("input[name=every]").input_value() == "1h30m", "the form does not show how often it runs")
    form.get_by_role("button", name="Cancel").click()
    drawer.get_by_role("button", name="+ New routine").click()
    form = drawer.get_by_role("form", name="New routine")
    check(form.locator("input[name=isolatedSession]").is_checked(), "a new routine is not isolated by default")
    form.get_by_label("Name", exact=True).fill("Evening sweep")
    form.get_by_label("Instructions").fill("Check the example queue again.")
    form.locator("input[name=cron]").fill("0 18 * * 1-5")
    form.get_by_role("button", name="Save routine").click()
    evening = drawer.locator("[data-routine]").filter(has_text="Evening sweep")
    expect(evening).to_contain_text("weekdays at 18:00")
    evening.get_by_role("button", name="Delete").click()
    expect(evening).to_have_count(0)

    # settings, live on the page behind
    tab("Settings")
    form = drawer.get_by_role("form", name="Bot settings")
    check(form.locator("input[name=model]").input_value() == "claude/claude-opus-5-5", "the model is not in its field")
    check(form.get_by_label("Primary bot").is_checked(), "the primary box is not ticked")
    form.get_by_label("Name", exact=True).fill("Chief Example")
    form.get_by_label("Quiet from").fill("22:00")
    form.get_by_label("Quiet until").fill("07:00")
    form.get_by_role("button", name="Save settings").click()
    expect(toast).to_contain_text("Saved.")
    expect(app.roster("chief")).to_contain_text("Chief Example")
    check(sql("SELECT quiet_hours->>'start' FROM bots WHERE slug = 'chief'")[0][0] == "22:00", "quiet hours were not saved")
    # its own model first, a group as the backup, and what the fields say once opened again
    first = form.get_by_label(re.compile("^Use first \\("))
    check(first.input_value() == "group", "a bot prefers its model unasked")
    form.get_by_label(re.compile("^Foreground model group")).select_option(label="S Tier")
    first.select_option("model")
    form.get_by_role("button", name="Save settings").click()
    eventually(lambda: sql("SELECT prefer_model, bg_prefer_model FROM bots WHERE slug = 'chief'")[0] == [True, False], "the preference was not saved")
    tab("Memory")
    tab("Settings")
    expect(first).to_have_value("model")
    form.get_by_role("button", name="Pause bot").click()
    expect(form.get_by_role("button", name="Resume bot")).to_be_visible()
    form.get_by_role("button", name="Resume bot").click()
    expect(form.get_by_role("button", name="Pause bot")).to_be_visible()

    # closing: Escape, a click beside it, and back
    app.page.keyboard.press("Escape")
    expect(drawer).to_have_count(0)
    check("#" not in app.page.url, f"closed, at {app.page.url}")
    app.chat.get_by_role("button", name="Bot settings").click()
    expect(drawer).to_be_visible()
    app.page.mouse.click(300, 400)
    expect(drawer).to_have_count(0)
    app.done()

    # a living page's own address
    app = App(browser, f"{ROOT}/chief/pages/weekly-plan", calm=True)
    reader = app.page.locator("[data-reader=weekly-plan]")
    expect(reader).to_contain_text("Ours")
    expect(reader).to_contain_text("rev 3")
    control("file", bot="chief", path="pages/weekly-plan.md", content="# Weekly plan\n\nNewer")
    control("say", thread=main_thread("chief"), text="I changed the plan")
    expect(reader).to_contain_text("Newer")
    reader.get_by_role("button", name="Edit").click()
    expect(app.page.get_by_role("textbox", name="File content")).to_have_value(re.compile("Newer"))
    app.done()


def creating(browser):
    app = App(browser, f"{ROOT}?new=1", calm=True)
    form = app.page.get_by_role("dialog", name="Create new Bot")
    check(form.get_by_label("Primary bot").count() == 0, "there is a primary already")
    # a starting point fills in the emoji and the role
    form.get_by_text("Advanced", exact=True).click()
    form.get_by_role("button", name="🧭 Chief of staff").click()
    check(form.get_by_label("Emoji").input_value() == "🧭" and "my week" in form.get_by_label("What should this bot do?").input_value(), "the starting point filled in nothing")
    form.get_by_role("button", name="🤖 Blank").click()
    check(form.get_by_label("What should this bot do?").input_value() == "", "Blank kept the other's role")
    form.get_by_label("Name", exact=True).fill("Example Gardener")
    form.get_by_label("What should this bot do?").fill("Waters the example plants.")
    slug = form.get_by_label(re.compile("^Slug"))
    expect(slug).to_have_value("example-gardener")
    slug.fill("gardener")
    form.get_by_label("Name", exact=True).fill("Gardener")
    expect(slug).to_have_value("gardener")
    group = form.get_by_label(re.compile("^Foreground model group"))
    check(group.evaluate("s => s.selectedOptions[0].textContent") == "S Tier", f"S Tier is not chosen: {group.inner_text()}")
    expect(form.get_by_label(re.compile("^Turns at once"))).to_have_value("2")
    expect(form.get_by_role("checkbox", name="Topics in Channels may wake it")).to_be_checked()
    form.get_by_label("Emoji").fill("🌱")
    form.get_by_role("button", name="Create", exact=True).click()
    expect(form).to_have_count(0)
    expect(app.chat.get_by_role("heading", name="Gardener")).to_be_visible()
    check(app.page.url == base + ROOT + "/gardener", f"at {app.page.url}")
    check(sql("SELECT max_turns FROM bots WHERE slug = 'gardener'")[0][0] == 2, "new bot did not default to max_turns = 2")
    check(sql("SELECT comms_wakes_enabled FROM bots WHERE slug = 'gardener'")[0][0] is True, "new bot was not let into Channels")
    expect(app.roster("gardener")).to_contain_text("Waters the example plants.")
    # taken: the form stays and says so
    app.page.get_by_role("button", name="New bot").click()
    form.get_by_label("Name", exact=True).fill("Gardener")
    form.get_by_role("button", name="Create", exact=True).click()
    expect(form.get_by_role("alert")).to_be_visible()
    app.page.keyboard.press("Escape")
    expect(form).to_have_count(0)
    # the primary box shows only while there is no primary
    api("PUT", "/api/bots/chief", {"primary": False})
    app.page.reload()
    app.page.evaluate("window.samePage = true")
    app.page.get_by_role("button", name="New bot").first.click()
    expect(form.get_by_label("Primary bot")).to_be_visible()
    app.page.keyboard.press("Escape")
    app.open("gardener")
    app.chat.get_by_role("button", name="Bot settings").click()
    # what it learns by itself: on or off, how often, and now
    box = app.page.get_by_role("region", name="Reflection")
    expect(box).to_contain_text("Not reflected yet.")
    learns = box.get_by_label("Learn in the background")
    was = learns.is_checked()
    learns.set_checked(not was)
    box.get_by_label("At most every").fill("48")
    app.page.get_by_role("button", name="Save settings").click()
    eventually(lambda: sql("SELECT reflect_enabled, reflect_every_hours FROM bots WHERE slug = 'gardener'")[0] == [not was, 48], "the reflection settings saved")
    box.get_by_role("button", name="Reflect now").click()
    expect(box).to_contain_text("Reflection queued.")
    expect(box.get_by_role("button", name="Reflect now")).to_be_disabled()
    check(sql("SELECT count(*) FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE b.slug = 'gardener' AND t.kind = 'reflect'")[0][0] == 1, "Reflect now queued one reflection")
    app.page.keyboard.press("Escape")
    # archive it: out of the way, still readable
    app.page.on("dialog", lambda d: d.accept())
    app.open("gardener")
    app.chat.get_by_role("button", name="Bot settings").click()
    app.page.get_by_role("button", name="Archive", exact=True).click()
    expect(app.page.get_by_text("Archived (2)")).to_be_visible()
    app.done()


CHARACTER = """el => { const svg = el.matches('svg') ? el : el.querySelector('svg.mascot'); const b = svg.getBoundingClientRect();
  return { shape: svg.dataset.mascot, color: svg.dataset.color, mood: svg.dataset.mood, size: Math.round(b.width), top: b.top, bottom: b.bottom,
    fill: getComputedStyle(svg.querySelector('.mascot-shape')).fill, moves: svg.getAnimations({ subtree: true }).filter((a) => a.playState === 'running').length }; }"""


def studio(browser):
    """Making a bot is choosing its character: it changes as it is chosen, fits a phone with its keyboard open, and is then everywhere the bot is."""
    for screen in [{**SMALL_PHONE, "color_scheme": "light"}, {**SMALL_PHONE, "color_scheme": "dark"}, {"color_scheme": "light"}]:
        app = App(browser, f"{ROOT}?new=1", **screen)
        form = app.page.get_by_role("dialog", name="Create new Bot")
        hero = form.locator(".studio-hero")
        create = form.get_by_role("button", name="Create", exact=True)
        expect(hero.locator("svg.mascot")).to_be_visible()
        check(hero.evaluate(CHARACTER)["size"] == 132 and hero.evaluate(CHARACTER)["moves"] > 0, f"the character is not large and alive: {hero.evaluate(CHARACTER)}")
        check(form.get_by_role("radiogroup", name="Shape").get_by_role("radio").count() == 14 and form.get_by_role("radiogroup", name="Colour").get_by_role("radio").count() == 11, "not 14 shapes and 11 colours")
        rows = form.get_by_role("radiogroup", name="Colour").evaluate("el => new Set([...el.querySelectorAll('label')].map((l) => Math.round(l.getBoundingClientRect().top))).size")
        check(rows == 2, f"the colours are in {rows} rows")
        expect(create).to_be_disabled()
        form.get_by_role("radio", name="Flower").check(force=True)
        form.get_by_role("radio", name="pink").check(force=True)
        now = hero.evaluate(CHARACTER)
        check((now["shape"], now["color"]) == ("flower", "pink"), f"picked a pink flower, and it is {now}")
        tints = form.get_by_role("radiogroup", name="Shape").evaluate("el => [...new Set([...el.querySelectorAll('.mascot-shape')].map((p) => getComputedStyle(p).fill))]")
        check(tints == [now["fill"]], f"the shapes are {tints}, and the character {now['fill']}")
        # the arrow keys choose too
        form.get_by_role("radio", name="Flower").focus()
        app.page.keyboard.press("ArrowRight")
        check(hero.evaluate(CHARACTER)["shape"] != "flower", "an arrow key chose no other shape")
        form.get_by_role("radio", name="Flower").check(force=True)
        name = form.get_by_role("textbox", name="Name", exact=True)
        name.fill("Example Petal")
        expect(create).to_be_enabled()
        wide = form.evaluate("el => Math.max(...[el, ...el.querySelectorAll('*')].filter((e) => getComputedStyle(e).overflowY === 'auto').map((e) => e.scrollWidth - e.clientWidth))")
        check(wide <= 0, f"the page is {wide} px too wide")
        if "has_touch" in screen:
            check(not app.page.evaluate(SMALL), f"small targets: {app.page.evaluate(SMALL)}")
            # its keyboard open: the character makes room, and name, shapes and button are all in reach
            app.page.set_viewport_size({"width": 390, "height": 500})
            name.focus()
            eventually(lambda: hero.evaluate(CHARACTER)["size"] == 44, "the character made room for the keyboard")
            for what in [name, create, form.get_by_role("radio", name="Flower")]:
                expect(what).to_be_in_viewport(ratio=.9)
            app.page.set_viewport_size(screen["viewport"])
            eventually(lambda: hero.evaluate(CHARACTER)["size"] == 132, "the character grew again")
        app.done()

    # made, it has its character in the roster, over its chat, and on the server
    app = App(browser, f"{ROOT}?new=1", calm=True, reduced_motion="reduce")
    form = app.page.get_by_role("dialog", name="Create new Bot")
    form.get_by_role("textbox", name="Name", exact=True).fill("Example Petal")
    form.get_by_role("radio", name="Flower").check(force=True)
    form.get_by_role("radio", name="pink").check(force=True)
    form.get_by_role("button", name="Create", exact=True).click()
    expect(form).to_have_count(0)
    row = sql("SELECT avatar_shape, avatar_color, max_turns, owner_main FROM bots WHERE slug = 'example-petal'")[0]
    check(list(row) == ["flower", "pink", 2, True], f"made {row}")
    for where in [app.roster("example-petal"), app.chat]:
        got = where.locator("svg.mascot").first.evaluate(CHARACTER)
        check((got["shape"], got["color"]) == ("flower", "pink"), f"the bot looks like {got}")
        check(got["moves"] == 0, f"{got['moves']} parts of it move for a reader who asked for less motion")
    # and is given another
    app.page.goto(f"{base}{ROOT}/example-petal#settings")
    app.page.evaluate("window.samePage = true")
    app.page.get_by_role("button", name="Edit look").click()
    edit = app.page.get_by_role("dialog", name="Edit Bot")
    expect(edit.get_by_role("radio", name="Flower")).to_be_checked()
    edit.get_by_role("radio", name="Clover").check(force=True)
    edit.get_by_role("textbox", name="Name", exact=True).fill("Example Clover")
    edit.get_by_role("button", name="Save", exact=True).click()
    expect(edit).to_have_count(0)
    eventually(lambda: list(sql("SELECT name, avatar_shape, avatar_color FROM bots WHERE slug = 'example-petal'")[0]) == ["Example Clover", "clover", "pink"], "the change saved")
    eventually(lambda: app.roster("example-petal").locator("svg.mascot").first.evaluate(CHARACTER)["shape"] == "clover", "the roster shows it")
    # a bot at work thinks, one paused sleeps
    api("PUT", "/api/bots/example-petal", {"status": "paused"})
    eventually(lambda: app.roster("example-petal").locator("svg.mascot").first.evaluate(CHARACTER)["mood"] == "paused", "a paused bot sleeps")
    app.done()


def details(browser):
    chief, scout = main_thread("chief"), main_thread("scout")
    # who wrote what; a goal that asks; a turn that waits
    for role, origin, text in [("user", "external_untrusted", "From an agent"), ("user", "bot", "From the chief"), ("bot", "routine", "From a routine"), ("system", "system", "A system note")]:
        control("sql", q=f"INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) SELECT account_id, bot_id, id, '{role}', '{origin}', 'seed', '{text}' FROM bot_threads WHERE id = '{scout}'")
    api("POST", "/api/bots/chief/goals", {"title": "Pick a room", "objective": "Pick a room", "threadId": chief})
    control("sql", q="UPDATE bot_goals SET status = 'needs_input', blocked_reason = 'Which floor?'")
    api("POST", "/api/bots/scout/messages", {"text": "Waiting for its turn"})
    app = App(browser, f"{ROOT}/scout", calm=True)
    fold = app.chat.locator("[data-fold]")
    expect(fold).to_contain_text("An agent and Another bot")
    app.card_settled()  # the app above it moves it while it loads
    app.still()
    fold.locator("button").click()
    for text, who in [("From an agent", "An agent"), ("From the chief", "Another bot"), ("From a routine", "Routine")]:
        expect(app.chat.locator("article[data-message-id]").filter(has_text=text)).to_contain_text(who)
    expect(app.row("A system note")).to_have_attribute("data-role", "system")
    expect(app.roster("scout").get_by_title("Queued")).to_be_visible()
    expect(app.roster("chief").locator("[data-preview]")).to_have_text("Which floor?")
    app.open("chief")
    strip = app.chat.locator("[data-goal-strip]")
    expect(strip).to_contain_text("Needs your answer")
    expect(strip).to_contain_text("Which floor?")
    strip.get_by_role("button", name=re.compile("Open goals")).click()
    drawer = app.page.locator("[data-workspace]")
    expect(drawer.get_by_role("tab", name="Goals")).to_have_attribute("aria-selected", "true")

    # new files of each kind; a routine that runs once
    text = drawer.get_by_role("textbox", name="File content")
    for tab, kind, path in [("Memory", "New note", "memory/trip.md"), ("Skills", "New skill", "SKILL.md")]:
        drawer.get_by_role("tab", name=tab).click()
        drawer.get_by_role("textbox", name=f"{kind} name").fill("trip")
        drawer.get_by_role("button", name=kind).click()
        text.fill("# Trip")
        drawer.get_by_role("button", name="Save").click()
        expect(drawer.get_by_role("tabpanel").locator("li").filter(has_text=path).first).to_be_visible()
    drawer.get_by_role("tab", name="Routines").click()
    drawer.get_by_role("button", name="+ New routine").click()
    form = drawer.get_by_role("form", name="New routine")
    form.get_by_label("Name").fill("One time")
    form.get_by_label("Instructions").fill("Check once.")
    form.get_by_text("once", exact=True).click()
    form.locator("input[name=at]").fill("2036-01-02T09:30")
    form.get_by_label("Too late after").fill("2036-01-02T11:00")
    form.locator("select[name=overlapPolicy]").select_option("queue")
    form.locator("select[name=modelClass]").select_option("foreground")
    form.locator("input[name=maxConsecutiveFailures]").fill("5")
    form.get_by_role("button", name="Save routine").click()
    card = drawer.locator("[data-routine]").filter(has_text="One time")
    expect(card).to_contain_text("once at Jan 2")
    expect(card).to_contain_text("too late after Jan 2")
    card.get_by_role("button", name="Edit").click()
    form = drawer.get_by_role("form", name="Edit One time")
    expect(form.get_by_label("Too late after")).to_have_value("2036-01-02T11:00")
    form.get_by_label("Too late after").fill("")
    form.get_by_role("button", name="Save routine").click()
    expect(card).not_to_contain_text("too late after")
    row = sql("SELECT overlap_policy, model_class, max_consecutive_failures FROM bot_routines WHERE name = 'One time'")[0]
    check([str(x) for x in row] == ["queue", "foreground", "5"], f"the routine was saved as {row}")
    app.page.keyboard.press("Escape")

    # the box grows to a limit; an input method's Enter and a held Enter do not send
    small = app.box.evaluate("e => e.offsetHeight")
    app.box.fill("\n".join("line" for _ in range(40)))
    tall = app.box.evaluate("e => [e.offsetHeight, e.scrollHeight]")
    check(small < tall[0] <= 176 < tall[1], f"the box went from {small} to {tall}")
    app.box.fill("Being composed")
    app.box.evaluate("""e => { for (const o of [{ isComposing: true }, { repeat: true }])
        e.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true, ...o })); }""")
    app.drawn()  # a message sent is drawn at once
    check(app.box.input_value() == "Being composed" and app.row("Being composed").count() == 0, "an Enter that is not one sent the message")
    # files alone
    app.box.fill("")
    app.chat.locator("input[type=file]").set_input_files([{"name": "alone.png", "mimeType": "image/png", "buffer": PNG}])
    app.chat.get_by_role("button", name="Send").click()
    expect(app.chat.locator(".bot-attachment img[alt='alone.png']")).to_be_visible()
    app.done()

    # no bots at all
    control("sql", q="UPDATE bots SET status = 'archived', deleted_at = now(), is_primary = false")
    app = App(browser, calm=True)
    expect(app.page.get_by_role("heading", name="Make your first bot")).to_be_visible()
    app.done()
    check(chief, "no thread")


def reading(browser):
    scout, chief = main_thread("scout"), main_thread("chief")
    unread = lambda: int(sql("SELECT unread_count FROM bot_status WHERE slug = 'scout'")[0][0])
    control("file", bot="scout", path="pages/notes.md", content="# Notes")
    control("say", thread=scout, text="Not seen yet")
    before = unread()
    check(before == 2, f"{before} unread to begin with")

    # a living page's address, opened directly: its bot's chat is not on the screen, so not read
    app = App(browser, f"{ROOT}/scout/pages/notes", calm=True)
    expect(app.page.locator("[data-reader=notes]")).to_contain_text("Notes")
    app.page.wait_for_timeout(600)  # nothing may happen: what the page reads it says at once
    check(unread() == before, f"opening a page marked {before - unread()} messages read")
    app.page.get_by_role("button", name="Back to Scout").click()
    expect(app.row("Not seen yet")).to_be_visible()
    eventually(lambda: unread() == 0, "read once the chat shows")

    # a message that comes while a page covers the chat waits until the page closes
    app.chat.get_by_role("button", name="Scout: threads").click()
    app.page.locator("[data-thread-menu]").get_by_role("link", name="notes").click()
    expect(app.page.locator("[data-reader=notes]")).to_be_visible()
    control("say", thread=scout, text="Said behind the page")
    expect(app.roster("scout").locator("[data-unread]")).to_have_text("1")
    app.page.wait_for_timeout(600)  # nothing may happen, as above
    check(unread() == 1, "a message behind a page was marked read")
    app.page.get_by_role("button", name="Back to Scout").click()
    expect(app.row("Said behind the page")).to_be_visible()
    eventually(lambda: unread() == 0, "read once the page closes")
    expect(app.roster("scout").locator("[data-unread]")).to_have_count(0)
    app.done()


def tabs(browser):
    a = App(browser, f"{ROOT}/chief")

    def second(path):  # another tab of the same browser
        b = App.__new__(App)
        b.ctx, b.page, b.errors, b.asks = a.ctx, a.ctx.new_page(), [], set()
        b.page.on("pageerror", lambda e: b.errors.append(str(e)))
        b.page.goto(base + path)
        expect(b.rows.first).to_be_visible()
        return b
    expect(a.row("Two things")).to_have_count(1)
    control("posts", refuse=1)
    a.send("Failed in tab A")
    expect(a.row("Failed in tab A").locator("[data-out=failed]")).to_be_visible()
    a.box.fill("A draft in tab A")

    # tab B writes in the same thread and in another: tab A's words are its own
    b = second(f"{ROOT}/chief")
    expect(b.row("Failed in tab A")).to_have_count(0)
    b.send("Sent from tab B")
    expect(b.row("Sent from tab B")).to_have_attribute("data-kind", "message")
    b.open("scout")
    b.box.fill("A draft in tab B")
    a.page.reload()
    a.page.evaluate("window.samePage = true")
    expect(a.row("Failed in tab A").locator("[data-out=failed]")).to_be_visible()
    check(a.box.input_value() == "A draft in tab A", f"tab A's draft became {a.box.input_value()!r}")
    b.page.reload()
    expect(b.row("Please review")).to_be_visible()
    check(b.box.input_value() == "A draft in tab B", f"tab B's draft became {b.box.input_value()!r}")

    # what one tab is still sending is not another's failure
    b.page.close()  # HTTP/1.1, as here, has six connections for a browser's tabs: two streams each, and what a third loads
    control("posts", slow=2500)
    a.box.fill("")
    a.send("Slowly from tab A")
    expect(a.row("Slowly from tab A").locator("[data-out=sending]")).to_be_visible()
    c = second(f"{ROOT}/chief")
    c.page.wait_for_timeout(400)  # nothing may happen: it looks at what is unsent as it opens
    check(c.page.get_by_text("Not sent").count() == 0, "a new tab says another tab's message was not sent")
    for app in (a, c):
        expect(app.row("Slowly from tab A")).to_have_attribute("data-kind", "message")
        expect(app.row("Slowly from tab A")).to_have_count(1)
    control("posts")

    # once its tab is closed, an unsent message waits for the next one opened
    a.page.close()
    d = second(f"{ROOT}/chief")
    failed = d.row("Failed in tab A")
    expect(failed.locator("[data-out=failed]")).to_be_visible()
    failed.get_by_role("button", name="Retry").click()
    expect(failed).to_have_attribute("data-kind", "message")
    n = sql("SELECT count(*) FROM bot_messages WHERE body = 'Failed in tab A'")[0][0]
    check(int(n) == 1, f"posted {n} times")
    check(not (a.errors + b.errors + c.errors + d.errors), f"page errors: {a.errors + b.errors + c.errors + d.errors}")
    a.ctx.close()


def reconnecting(browser):
    # the seeded question did not wait: it is read before the answer
    control("sql", q="UPDATE bot_turns t SET finished_at = m.created_at FROM bot_messages m WHERE m.turn_id = t.id AND t.status = 'canceled'")
    app = App(browser, f"{ROOT}/chief")
    chief, scout = main_thread("chief"), main_thread("scout")
    expect(app.row("Two things")).to_have_count(1)
    shown = "() => [...document.querySelectorAll('section[data-shown] article')].map(a => a.dataset.messageId)"
    app.live()
    app.mark(app.row("Two things"))
    turns = []
    for round in (1, 2):
        control("down")
        control("say", thread=chief, text=f"Said while away {round}")
        control("say", thread=scout, text=f"Scout while away {round}")
        app.send(f"Written while offline {round}")
        mine = app.row(f"Written while offline {round}")
        expect(mine.locator("[data-out=waiting]")).to_be_visible()
        if round == 1:
            expect(app.chat.locator("[data-status]")).to_have_text("Reconnecting…")
        control("up")
        expect(app.row(f"Said while away {round}")).to_have_count(1, timeout=20000)
        expect(app.roster("scout").locator("[data-preview]")).to_have_text(f"Scout while away {round}")
        expect(mine).to_have_attribute("data-kind", "message", timeout=10000)
        turns.append(control("start", thread=chief))
        control("write", turn=turns[-1], text=f"Answer {round} begins")
        expect(app.row(f"Answer {round} begins")).to_have_count(1)
        control("down")  # in the middle of a reply, which is posted meanwhile
        control("reply", turn=turns[-1], text=f"Answer {round} begins and ends")
        control("finish", turn=turns[-1], status="succeeded")
        control("up")
        expect(app.row(f"Answer {round} begins and ends")).to_have_count(1, timeout=20000)
        expect(app.chat.locator("[data-kind=live]")).to_have_count(0)
    expect(app.chat.locator("[data-status]")).not_to_have_text("Reconnecting…")
    ids = app.page.evaluate(shown)
    want = [str(r[0]) for r in sql(f"SELECT id FROM bot_messages WHERE thread_id = '{chief}' ORDER BY id")]
    check(ids == want, f"shown {ids}, posted {want}")
    check(app.marked(app.row("Two things")), "reconnecting drew the chat again")
    app.done()


def add(thread, role, origin, author, body):
    """A message, put straight in the thread; its id."""
    body = body.replace("'", "''")
    control("sql", q=f"INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) SELECT account_id, bot_id, id, '{role}', '{origin}', '{author}', '{body}' FROM bot_threads WHERE id = '{thread}'")
    return sql(f"SELECT max(id) FROM bot_messages WHERE thread_id = '{thread}'")[0][0]


def add_goal(slug, title, status, question=""):
    """A goal with a thread of its own; its id and the thread's."""
    control("sql", q=f"""WITH th AS (INSERT INTO bot_threads (account_id, bot_id, title, created_by) SELECT account_id, id, '{title}', 'seed' FROM bots WHERE slug = '{slug}' RETURNING *)
        INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, created_by, blocked_reason, round_count) SELECT account_id, bot_id, id, '{title}', 'x', '{status}', 'owner', '{question}', 2 FROM th""")
    return sql(f"SELECT id::text, thread_id::text FROM bot_goals WHERE title = '{title}'")[0]


def waiting(browser):
    """A goal that waits shows its question and Answer, also while another runs; the answer sets it going."""
    scout = main_thread("scout")
    control("sql", q="UPDATE bots SET max_goals = 1 WHERE slug = 'scout'")
    running, _ = add_goal("scout", "Sort the photos", "active")
    for n, screen in enumerate([TALL, {}]):
        control("sql", q=f"UPDATE bot_goals SET status = 'active' WHERE id = '{running}'")
        goal, side = add_goal("scout", f"Plan picnic {n}", "needs_input", "Which **day**: Saturday or Sunday?")
        status = lambda: sql(f"SELECT status FROM bot_goals WHERE id = '{goal}'")[0][0]
        app = App(browser, calm=True, **screen)
        row = app.roster("scout")
        expect(row.locator("[data-preview]")).to_have_text("Which day: Saturday or Sunday?")
        expect(row.get_by_role("button", name="Resume")).to_have_count(0)
        check(app.page.evaluate(FITS), "the page is wider than the screen")

        # in the main chat too, beside the running goal's own thread
        app.open("scout")
        strip = app.chat.locator(f"[data-goal-strip='{goal}']")
        expect(strip.locator("[data-question]")).to_have_text("Which day: Saturday or Sunday?")
        expect(app.chat.get_by_role("button", name="Resume")).to_have_count(0)
        app.page.goto(base + ROOT)
        app.page.evaluate("window.samePage = true")

        # Answer goes to the goal's thread, its box ready; the running goal is not disturbed
        row.get_by_role("button", name="Answer").click()
        expect(app.chat).to_have_attribute("data-pane", side)
        expect(app.box).to_be_focused()
        expect(app.chat.locator("[data-answering]")).to_contain_text(f"Plan picnic {n}")
        app.page.keyboard.type("Sunday, please")
        app.chat.get_by_role("button", name="Send").click()
        expect(app.row("Sunday, please")).to_have_attribute("data-kind", "message")
        expect(strip).to_have_count(0)
        expect(app.chat.locator("[data-answering]")).to_have_count(0)
        expect(app.row("goes on with your answer as soon as Sort the photos is done")).to_have_count(1)
        check(status() == "queued", f"the goal is {status()}")
        expect(app.page.locator("li[data-bot=scout] [data-answer]")).to_have_count(0)

        # nothing else runs: its round is made at once, with the answer
        control("sql", q=f"UPDATE bot_goals SET status = 'canceled' WHERE id = '{running}'")
        control("sql", q=f"UPDATE bot_goals SET status = 'needs_input', blocked_reason = 'And the shelter?' WHERE id = '{goal}'")
        control("wake", thread=side)
        strip.get_by_role("button", name="Answer").click()
        expect(app.box).to_be_focused()
        app.page.keyboard.type("Yes, book it")
        app.chat.get_by_role("button", name="Send").click()
        eventually(lambda: status() == "active", "the goal goes on")
        got = sql(f"SELECT t.kind, t.status, m.body FROM bot_turns t JOIN bot_messages m ON m.turn_id = t.id WHERE t.goal_id = '{goal}' AND m.body = 'Yes, book it'")
        check(got == [["goal", "queued", "Yes, book it"]], f"its round: {got}")
        control("sql", q=f"UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE goal_id = '{goal}'")
        control("sql", q=f"UPDATE bot_goals SET status = 'canceled' WHERE id = '{goal}'")
        app.done()
    check(scout, "no thread")


def two_goals(browser):
    """Two goals run and a third waits: the chat, the bot list and the Goals tab show both, each a way to its thread, and Settings says how many run."""
    threads = {}
    for title, status, progress in [("Sort the photos", "active", "Sorted 120 of 300"), ("Plan the picnic", "auditing", "Checking the list"), ("Water the plants", "queued", "")]:
        goal, threads[title] = add_goal("scout", title, status)
        control("sql", q=f"UPDATE bot_goals SET last_progress = '{progress}', objective = '{title} for the example club', round_count = {2 if progress else 0} WHERE id = '{goal}'")
    limit = lambda: sql("SELECT max_goals FROM bots WHERE slug = 'scout'")[0][0]
    for name, screen in [("phone", TALL), ("desktop", {})]:
        app = App(browser, calm=True, **screen)
        expect(app.roster("scout").locator("[data-preview]")).to_have_text("2 goals: Sort the photos · Plan the picnic")
        for title in ["Sort the photos", "Plan the picnic"]:
            app.open("scout")
            strips = app.chat.locator("[data-goal-strip]")
            expect(strips).to_have_count(2)
            expect(strips.nth(0)).to_contain_text("Sort the photos")
            expect(strips.nth(1)).to_contain_text("Plan the picnic")
            check(app.page.evaluate(FITS), "the page is wider than the screen")
            if OUT and title == "Sort the photos":
                app.card_settled()
                app.still()
                app.page.screenshot(path=f"{OUT}/two-goals-chat-{name}.png")
            strips.get_by_role("button", name=f"Goal: {title}. Open its thread").click()
            expect(app.chat).to_have_attribute("data-pane", threads[title])
            expect(strips).to_have_count(1)
            expect(strips).to_contain_text(title)
            app.page.goto(base + ROOT)
            app.page.evaluate("window.samePage = true")
        app.page.goto(f"{base}{ROOT}/scout#goals")
        app.page.evaluate("window.samePage = true")
        drawer = app.page.locator("[data-workspace]")
        expect(drawer.locator("[data-goals-at-once]")).to_contain_text("Working on 2 of at most 2 goals at once; the others wait, oldest first.")
        cards = drawer.locator("[data-goal]")
        expect(cards).to_have_count(3)
        for title, badge in [("Sort the photos", "Working"), ("Plan the picnic", "Auditing"), ("Water the plants", "Queued")]:
            expect(cards.filter(has_text=title).locator(".badge").first).to_contain_text(badge)
            expect(cards.get_by_role("link", name=title, exact=True)).to_have_attribute("href", re.compile(threads[title]))
        app.still()
        if OUT:
            app.page.screenshot(path=f"{OUT}/two-goals-tab-{name}.png")
            cards.nth(2).scroll_into_view_if_needed()
            app.still()
            app.page.screenshot(path=f"{OUT}/two-goals-tab-waiting-{name}.png")

        # the setting, and why a bot with a repository keeps to one
        drawer.get_by_role("link", name="Change it in Settings").click()
        most = drawer.get_by_label("Goals at once")
        expect(most).to_have_value("")
        expect(most).to_have_attribute("placeholder", "2 (default)")
        why = drawer.locator("[data-one-goal]")
        expect(why).to_have_count(0)
        drawer.get_by_label("Attached repository").fill("/srv/example")
        expect(why).to_contain_text("one goal at a time")
        why.scroll_into_view_if_needed()
        app.still()
        if OUT:
            app.page.screenshot(path=f"{OUT}/two-goals-settings-{name}.png")
        drawer.get_by_label("Attached repository").fill("")
        expect(why).to_have_count(0)
        for value, kept in [("3", 3), ("", None)]:
            most.fill(value)
            drawer.get_by_role("button", name="Save settings").click()
            eventually(lambda: limit() == kept, f"{kept} goals at once")
        app.done()


def questions(browser):
    """Answer stays in view and the question can be read, however long it is and however many goals wait; × answers nothing."""
    words = "I compared the parks and need one choice from you before I book. " * 200
    see = """el => { const r = el.getBoundingClientRect(), at = document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2);
        return r.height > 0 && r.top >= 0 && r.bottom <= innerHeight && [[r.x + 9, r.y + r.height / 2], [r.right - 9, r.y + r.height / 2], [r.x + r.width / 2, r.y + 2], [r.x + r.width / 2, r.bottom - 2]].every(([x, y]) => el.contains(document.elementFromPoint(x, y))) && el.contains(at); }"""
    control("sql", q="UPDATE bot_goals SET status = 'canceled'")
    api("POST", "/api/bots/scout/read")
    for n, screen in enumerate([TALL, {}]):
        first, side = add_goal("scout", f"Plan picnic {n}", "needs_input", "x")
        app = App(browser, f"{ROOT}/scout", calm=True, **screen)
        strip = lambda goal: app.chat.locator(f"[data-goal-strip='{goal}']")
        answer = lambda goal: strip(goal).locator("[data-answer]")
        for size in [60, 300, 600, 1000, 8000]:
            text = words[:size - 5] + " END."
            control("sql", q=f"UPDATE bot_goals SET blocked_reason = '{text}' WHERE id = '{first}'")
            control("wake", thread=side)
            q = strip(first).locator("[data-question]")
            expect(q).to_have_text(re.sub(r"\s+", " ", text))
            app.still()
            check(answer(first).evaluate(see), f"{size} characters: Answer is not in view")
            whole = "e => e.scrollHeight <= e.clientHeight + 1"
            more = strip(first).get_by_role("button", name="Show the whole question")
            if size == 60:
                check(q.evaluate(whole), "a short question is cut")
            expect(more).to_have_count(0 if q.evaluate(whole) else 1)
            if size < 600:
                continue
            expect(strip(first).get_by_text("Show all")).to_be_visible()
            if OUT and size == 600:
                app.page.screenshot(path=f"{OUT}/question-{'phone' if screen else 'desktop'}.png")
            more.click()
            check(answer(first).evaluate(see), f"{size} characters, opened: Answer is not in view")
            expect(app.box).to_be_visible()
            check(app.box.evaluate(see), f"{size} characters, opened: the box is not in view")
            q.evaluate("e => { e.scrollTop = e.scrollHeight }")
            end = q.evaluate("""e => { const t = e.firstChild, r = document.createRange(); r.setStart(t, t.length - 4); r.setEnd(t, t.length);
                const a = r.getBoundingClientRect(), b = e.getBoundingClientRect(); return a.bottom <= b.bottom + 1 && a.top >= b.top - 1; }""")
            check(end, f"{size} characters, opened: its last words cannot be reached")
            if OUT and size == 600:
                app.page.screenshot(path=f"{OUT}/question-open-{'phone' if screen else 'desktop'}.png")
            strip(first).get_by_role("button", name="Show less").click()

        # two that wait, both long, both in view with their Answer, and the chat keeps its room
        control("sql", q=f"UPDATE bot_goals SET blocked_reason = '{words[:600]}' WHERE id = '{first}'")
        second, other = add_goal("scout", f"Order cake {n}", "needs_input", words[:600])
        control("wake", thread=side)
        expect(strip(second)).to_have_count(1)
        app.still()
        for goal in [first, second]:
            check(answer(goal).evaluate(see), "two goals wait: an Answer is not in view")
            expect(strip(goal).get_by_text("Show all")).to_be_visible()
        tall = app.chat.locator("[data-goal-strips]").evaluate("e => e.getBoundingClientRect().height")
        check(tall <= 200, f"two goals take {tall} px")
        if OUT:
            app.page.screenshot(path=f"{OUT}/questions-two-{'phone' if screen else 'desktop'}.png")
        # more than two: the others are a tap away
        third, _ = add_goal("scout", f"Pick music {n}", "needs_input", words[:600])
        control("wake", thread=side)
        more = app.chat.locator("[data-more-goals]")
        expect(more).to_have_text("2 more goals need your answer")
        more.click()
        for goal in [first, second, third]:
            answer(goal).scroll_into_view_if_needed()
            check(answer(goal).evaluate(see), "three goals wait: an Answer cannot be reached")
        check(app.page.evaluate(FITS), "the page is wider than the screen")
        control("sql", q=f"UPDATE bot_goals SET status = 'canceled' WHERE id IN ('{second}', '{third}')")
        control("wake", thread=side)
        expect(more).to_have_count(0)

        # Answer, then ×: what is sent is an ordinary message, and the goal goes on waiting
        asked = lambda: sql(f"SELECT status, blocked_reason <> '' FROM bot_goals WHERE id = '{first}'")[0]
        line = app.chat.locator("[data-answering]")
        answer(first).click()
        expect(app.chat).to_have_attribute("data-pane", side)
        expect(line).to_contain_text(f"Plan picnic {n}")
        line.get_by_role("button", name="Do not answer this goal").click()
        expect(line).to_have_count(0)
        for text in ["Unrelated: what is the weather?", "And tomorrow?"]:
            app.box.fill(text)
            app.chat.get_by_role("button", name="Send").click()
            expect(app.row(text)).to_have_attribute("data-kind", "message")
            check(asked() == ["needs_input", True], f"after {text!r} the goal is {asked()}")
            check(sql(f"SELECT goal_id IS NULL FROM bot_messages WHERE thread_id = '{side}' AND body = '{text}'") == [[True]], f"{text!r} is saved as the answer")
        expect(line).to_have_count(0)
        expect(app.row("goes on with your answer")).to_have_count(0)
        expect(answer(first)).to_be_visible()
        # opened anew, the box says that what is sent answers the goal, and it does
        app.page.reload()
        app.page.evaluate("window.samePage = true")
        expect(line).to_contain_text(f"Plan picnic {n}")
        app.box.fill("Sunday")
        app.chat.get_by_role("button", name="Send").click()
        eventually(lambda: asked()[0] != "needs_input", "the goal is answered")
        expect(line).to_have_count(0)
        control("sql", q=f"UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE thread_id = '{side}'")
        control("sql", q=f"UPDATE bot_goals SET status = 'canceled' WHERE id = '{first}'")
        app.done()


LONG = "**Book the Lakeside room.**\n\n" + "It seats forty people and has a kitchen. " * 80
LONG = LONG[:2999] + "."
# where the first message with these words starts, in parts of the screen's height, and how far the chat is from its end
START = """text => { const box = document.querySelector('section[data-shown] [data-chat]'), row = [...box.querySelectorAll('article')].find(a => a.textContent.includes(text)), line = box.querySelector('[data-new-line]');
    return row && { at: row.getBoundingClientRect().top / innerHeight, line: line && line.getBoundingClientRect().bottom <= row.getBoundingClientRect().top && line.nextElementSibling === row, left: box.scrollHeight - box.clientHeight - box.scrollTop }; }"""


def unread(browser):
    """A chat opens at its first unread message, however it is opened, and otherwise at its end or where it was."""
    chief, scout = main_thread("chief"), main_thread("scout")
    check(len(LONG) == 3000, "not a long reply")
    for screen in [TALL, {}]:
        seen = lambda: api("POST", "/api/bots/chief/read")
        seen()
        app = App(browser, calm=True, **screen)

        def opens(text, how):
            expect(app.row(text)).to_have_count(1)
            app.live()
            got = app.page.evaluate(START, text)
            check(got["line"] and 0 <= got["at"] <= 1 / 3, f"{how}: {got}")
        # nothing unread: at the end, with no line
        app.open("chief") if not screen else app.page.locator("[data-hero] a").click()
        expect(app.row("Answer 40.")).to_be_visible()
        eventually(lambda: app.page.evaluate(START, "Answer 40.")["left"] <= 2, "at the end")
        expect(app.chat.locator("[data-new-line]")).to_have_count(0)

        # from the list, with the chat still on the page
        app.page.goto(base + ROOT + "/scout")
        app.page.evaluate("window.samePage = true")
        expect(app.row("Please review")).to_be_visible()
        control("say", thread=chief, text="First. " + LONG[7:])
        control("say", thread=chief, text="And a second one")
        if screen:
            app.chat.get_by_role("button", name="Back to Bots").click()
            app.page.locator("[data-hero] a").click()
        else:
            app.open("chief")
        opens("First. ", "from the list")
        eventually(lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'chief'")[0][0] == 0, "read")

        # a chat being read does not move, whatever comes
        place = app.scroller("b => b.scrollTop")
        control("say", thread=chief, text="Third. " + LONG[7:])
        expect(app.row("Third. ")).to_have_count(1)
        app.still()
        check(app.scroller("b => b.scrollTop") == place, "a new message moved a chat being read")
        eventually(lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'chief'")[0][0] == 0, "read")

        # a cold start
        app.done()
        control("say", thread=chief, text="Fourth. " + LONG[8:])
        app = App(browser, f"{ROOT}/chief", calm=True, **screen)
        opens("Fourth. ", "a cold start")

        # back from sleep at its end, and a notification tapped from the middle of the chat
        show = "v => { Object.defineProperty(document, 'visibilityState', { get: () => v, configurable: true }); document.dispatchEvent(new Event('visibilitychange')); }"
        app.scroller("b => { b.scrollTop = b.scrollHeight }")
        eventually(lambda: app.chat.locator("[data-to-end]").count() == 0, "at the end")
        eventually(lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'chief'")[0][0] == 0, "read")
        app.page.evaluate(show, "hidden")
        control("say", thread=chief, text="Fifth. " + LONG[7:])
        expect(app.row("Fifth. ")).to_have_count(1)
        app.page.evaluate(show, "visible")
        opens("Fifth. ", "back from sleep")
        app.scroller("b => { b.scrollTop -= 900 }")
        app.still()
        app.page.evaluate(show, "hidden")
        control("say", thread=chief, text="Sixth. " + LONG[7:])
        expect(app.row("Sixth. ")).to_have_count(1)
        app.page.evaluate(show, "visible")
        check(not 0 <= app.page.evaluate(START, "Sixth. ")["at"] <= 1 / 3, "waking moved the middle of the chat")
        app.page.evaluate("() => navigator.serviceWorker.dispatchEvent(Object.assign(new Event('message'), { data: { type: 'open', path: '/bots/chief' }, ports: [] }))")
        opens("Sixth. ", "a notification for the chat already open")
        eventually(lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'chief'")[0][0] == 0, "read")

        # first unread among more than a page of them, older than what a chat starts with
        app.done()
        add(chief, "bot", "bot", "seed", "Where it began")
        control("sql", q=f"INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) SELECT account_id, bot_id, id, 'bot', 'bot', 'seed', 'Later ' || n FROM bot_threads, generate_series(1, 180) n WHERE id = '{chief}' ORDER BY n")
        app = App(browser, f"{ROOT}/chief", calm=True, **screen)
        opens("Where it began", "many unread")
        eventually(lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'chief'")[0][0] == 0, "read")
        control("sql", q=f"DELETE FROM bot_messages WHERE thread_id = '{chief}' AND id > (SELECT max(id) FROM bot_messages WHERE thread_id = '{chief}' AND body LIKE 'Answer 40.%')")
        app.done()
    check(scout, "no thread")


def senders(browser):
    """Only the owner's words are on their side, or are called theirs; the primary bot's row reads as any other."""
    chief, scout = main_thread("chief"), main_thread("scout")
    turn = "11111111-1111-4111-8111-111111111111"
    control("sql", q=f"INSERT INTO bot_turns (id, account_id, bot_id, thread_id, kind, status, host, finished_at) SELECT '{turn}', account_id, bot_id, id, 'message', 'succeeded', 'host-1', now() FROM bot_threads WHERE id = '{chief}'")
    add(scout, "user", "owner", "account:ann", "Mine to say")
    add(scout, "user", "bot", f"bot:chief:turn:{turn}", "Chief has a request")
    api("POST", "/api/bots/chief/read")
    for screen in [TALL, {}]:
        app = App(browser, f"{ROOT}/scout", calm=True, **screen)
        sides = "a => { const b = a.closest('[role=log]').getBoundingClientRect(), r = a.getBoundingClientRect(); return r.left - b.left < b.right - r.right ? 'left' : 'right'; }"
        expect(app.row("Mine to say")).to_have_count(1)
        check(app.row("Mine to say").evaluate(sides) == "right", "the owner's message is not on their side")
        fold = app.chat.locator("[data-fold]")
        expect(fold.locator("[data-fold-who]")).to_have_text("Chief")
        app.card_settled()
        fold.locator("button").click()
        other = app.chat.locator("[data-from=other]").filter(has_text="Chief has a request")
        expect(other).to_have_count(1)
        check(other.evaluate(sides) == "left", "another bot's message is on the owner's side")
        expect(other.locator("[data-sender]")).to_have_text("Chief")
        check("on-raised" not in other.inner_html(), "it is in the owner's bubble")
        if screen:
            app.page.goto(base + ROOT)
            app.page.evaluate("window.samePage = true")
        expect(app.roster("scout").locator("[data-preview]")).to_have_text("Chief: Chief has a request")
        top = app.page.locator("[data-hero]" if screen else "li[data-bot=chief]")
        expect(top.locator("[data-preview]")).to_be_visible()
        expect(top.locator("[data-preview]")).to_contain_text("Answer 40.")
        control("say", thread=chief, text="News for the owner")
        expect(top.locator("[data-preview]")).to_have_text("News for the owner")
        expect(top.locator("[data-unread]")).to_have_text("1")
        add(chief, "user", "owner", "account:ann", "Thanks")
        control("wake", thread=chief)
        expect(top.locator("[data-preview]")).to_have_text("You: Thanks")
        api("POST", "/api/bots/chief/read")
        control("sql", q=f"DELETE FROM bot_messages WHERE thread_id = '{chief}' AND body IN ('News for the owner', 'Thanks')")
        app.done()


# watches the row at the top of the view, over every frame, between scrolls
WATCH = """() => { const b = document.querySelector('section[data-shown] [data-chat]'), at = () => b.getBoundingClientRect().top;
    window.moved = 0; let el, was;
    const look = () => {
        if (window.scrolling) el = null; // also when what loaded above made up for just as much
        if (!el || !el.isConnected) { el = [...b.querySelectorAll('article')].find(a => a.getBoundingClientRect().bottom > at() + 1); was = el.getBoundingClientRect().top; window.scrolling = false; }
        window.moved = Math.max(window.moved, Math.abs(el.getBoundingClientRect().top - was)); requestAnimationFrame(look); };
    look(); }"""


def scroll_up(app):
    """The reader scrolls up most of a screen; at the top, where older messages load by themselves, it waits for them, or to hear that they did not come."""
    app.page.evaluate("() => { const b = document.querySelector('section[data-shown] [data-chat]'); const was = b.scrollTop; b.scrollTop = Math.max(0, was - 700); window.scrolling = b.scrollTop !== was; }")
    app.drawn()
    app.page.wait_for_function("""() => { const c = document.querySelector('section[data-shown]'), older = c.querySelector('[data-older]');
        return !older || older.dataset.older === 'failed' || c.querySelector('[data-chat]').scrollTop > 0; }""", timeout=10000)


def folds(browser):
    """Talk between bots is one line that opens in place; what is linked or unread in it shows, and scrolling back past many holds still."""
    chief = main_thread("chief")
    control("sql", q=f"DELETE FROM bot_messages WHERE thread_id = '{chief}'")
    # 125 exchanges, every tenth the owner's, each with its turn
    control("sql", q=f"""WITH x AS (SELECT n, gen_random_uuid() AS turn, n % 10 = 0 AS own, now() - interval '1 day' + n * interval '5 minutes' AS at FROM generate_series(1, 125) n),
        t AS (INSERT INTO bot_turns (id, account_id, bot_id, thread_id, lane_id, kind, status, created_by, created_at, started_at, finished_at, host)
            SELECT turn, account_id, bot_id, th.id, th.id, 'message', 'succeeded', 'seed', at, at, at + interval '50 seconds', 'host-1' FROM x, bot_threads th WHERE th.id = '{chief}' RETURNING id)
        INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, turn_id, body, created_at)
            SELECT account_id, bot_id, th.id, role, CASE WHEN role = 'bot' OR NOT own THEN 'bot' ELSE 'owner' END, CASE WHEN own THEN 'account:ann' ELSE 'bot:scout' END, turn,
                CASE WHEN role = 'user' THEN 'Ask ' ELSE 'Reply ' END || n || E'.\\n\\n- One\\n- Two\\n- Three', at + s * interval '40 seconds'
            FROM x, bot_threads th, (VALUES (0, 'user'), (1, 'bot')) AS r(s, role) WHERE th.id = '{chief}' ORDER BY n, s""")
    control("sql", q="UPDATE bot_turns t SET trigger_message_id = (SELECT min(id) FROM bot_messages WHERE turn_id = t.id) WHERE created_by = 'seed'")
    api("POST", "/api/bots/chief/read")
    ids = [str(r[0]) for r in sql(f"SELECT id FROM bot_messages WHERE thread_id = '{chief}' ORDER BY id")]
    inside = sql(f"SELECT id::text FROM bot_messages WHERE thread_id = '{chief}' AND body LIKE 'Reply 33.%'")[0][0]
    for screen in [TALL, {}]:
        app = App(browser, f"{ROOT}/chief", calm=True, **screen)
        expect(app.row("Reply 120.")).to_have_count(1)
        fold = app.chat.locator("[data-fold]").last
        expect(fold.locator("[data-fold-who]")).to_have_text("Scout")
        expect(fold.locator("[data-fold-about]")).to_have_text("Ask 125.")
        expect(fold.locator("[data-fold-count]")).to_have_text("10 messages")
        expect(app.row("Reply 125.")).to_have_count(0)
        check(app.page.evaluate(FITS), "a fold is wider than the screen")
        app.live()

        # it opens and closes in place
        y = lambda: fold.bounding_box()["y"]
        # where it is as the press arrives: Playwright may scroll the chat itself before that, when its first try at a click fails
        fold.evaluate("f => f.addEventListener('pointerdown', () => { window.pressedAt = f.getBoundingClientRect().y; }, { once: true, capture: true })")
        fold.locator("button").click()
        expect(app.row("Reply 125.")).to_have_count(1)
        was = app.page.evaluate("window.pressedAt")
        check(abs(y() - was) <= 1, f"opening a fold moved it from {was} to {y()}")
        app.chat.locator("[data-fold-close]").scroll_into_view_if_needed()
        app.still()  # at the chat's end the page puts its place right, which moves the button for some frames
        app.chat.locator("[data-fold-close]").click()
        expect(app.row("Reply 125.")).to_have_count(0)
        expect(fold).to_be_in_viewport()

        # back to the first message, opening folds on the way: what is read stays where it is
        app.page.evaluate("() => { const b = document.querySelector('section[data-shown] [data-chat]'); b.scrollTop = b.scrollHeight; }")
        app.still()
        app.page.evaluate(WATCH)
        opened = 0
        for _ in range(300):
            if app.chat.locator("[data-older]").count() == 0 and app.scroller("b => b.scrollTop") == 0:
                break
            if opened < 4:  # one that is whole in the view
                opened += app.page.evaluate("""() => { const b = document.querySelector('section[data-shown] [data-chat]').getBoundingClientRect();
                    const f = [...document.querySelectorAll('section[data-shown] [data-fold=closed] button')].find(e => { const r = e.getBoundingClientRect(); return r.top > b.top + 80 && r.bottom < b.bottom; });
                    if (!f) return 0;
                    const was = f.getBoundingClientRect().top; f.click(); return new Promise(d => requestAnimationFrame(() => requestAnimationFrame(() => d(Math.abs(f.getBoundingClientRect().top - was) <= 1 ? 1 : 100)))); }""")
            scroll_up(app)
        check(opened == 4, f"opened {opened} folds: more than 4 is one that moved")
        expect(app.row("Ask 10.")).to_have_count(1)
        moved = app.page.evaluate("window.moved")
        check(moved <= 1, f"what was read moved {moved} px")
        for _ in range(20):  # all are there, in order
            if app.chat.locator("[data-fold=closed]").count() == 0:
                break
            app.chat.locator("[data-fold=closed] button").first.evaluate("e => e.click()")
        got = app.page.evaluate("() => [...document.querySelectorAll('section[data-shown] article[data-message-id]')].map(a => a.dataset.messageId)")
        check(got == ids, f"{len(got)} messages of {len(ids)}, or out of order")
        app.done()

        # a link to a message in a fold, an old one, shows it
        app = App(browser, f"{ROOT}/chief?message={inside}", calm=True, **screen)
        linked = app.chat.locator(f"article[data-message-id='{inside}']")
        expect(linked).to_contain_text("Reply 33.")
        expect(linked).to_be_in_viewport()
        app.done()

        # what is unread between bots' talk is not in a fold
        add(chief, "user", "bot", "bot:scout", "A last ask")
        control("say", thread=chief, text="News for the owner")
        add(chief, "user", "bot", "bot:scout", "Another ask")
        app = App(browser, f"{ROOT}/chief", calm=True, **screen)
        expect(app.row("News for the owner")).to_be_in_viewport()
        app.done()
        api("POST", "/api/bots/chief/read")
        control("sql", q=f"DELETE FROM bot_messages WHERE thread_id = '{chief}' AND id > {ids[-1]}")


def thousand(browser):
    """A chat of 1,000 messages between bots opens with few requests, says so, and gives the rest to who goes up; one open keeps its place as more come."""
    chief = main_thread("chief")
    control("sql", q=f"DELETE FROM bot_messages WHERE thread_id = '{chief}'")
    talk = lambda first, last, status: control("sql", q=f"""WITH x AS (SELECT n, gen_random_uuid() AS turn, now() - interval '1 day' + n * interval '1 minute' AS at FROM generate_series({first}, {last}) n),
        t AS (INSERT INTO bot_turns (id, account_id, bot_id, thread_id, lane_id, kind, status, created_by, created_at, started_at, finished_at, host)
            SELECT turn, account_id, bot_id, th.id, th.id, 'message', '{status}', 'seed', at, at, at + interval '50 seconds', 'host-1' FROM x, bot_threads th WHERE th.id = '{chief}' RETURNING id)
        INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, turn_id, body, created_at)
            SELECT account_id, bot_id, th.id, role, 'bot', 'bot:scout', turn, CASE WHEN role = 'user' THEN 'Ask ' ELSE 'Reply ' END || n || E'.\\n\\n- One\\n- Two', at + s * interval '40 seconds'
            FROM x, bot_threads th, (VALUES (0, 'user'), (1, 'bot')) AS r(s, role) WHERE th.id = '{chief}' ORDER BY n, s""")
    talk(1, 500, "succeeded")
    trigger = "UPDATE bot_turns t SET trigger_message_id = (SELECT min(id) FROM bot_messages WHERE turn_id = t.id) WHERE created_by = 'seed' AND trigger_message_id IS NULL"
    control("sql", q=trigger)
    api("POST", "/api/bots/chief/read")
    more = 501
    for screen in [TALL, {}]:
        app = App(browser, ahead=False, **screen)  # it opens as one this browser never had
        asked = []
        app.page.on("request", lambda r: asked.append(r.url) if "/api/bots/" in r.url and "/stream?" in r.url and f"thread={chief}" in r.url else None)
        if screen:  # a phone's connection
            net = app.ctx.new_cdp_session(app.page)
            net.send("Network.enable")
            net.send("Network.emulateNetworkConditions", {"offline": False, "latency": 150, "downloadThroughput": 200_000, "uploadThroughput": 90_000})
            app.page.locator("[data-hero] a").click()
        else:
            app.open("chief")
        began = time.time()
        fold = app.chat.locator("[data-fold]")
        expect(fold).to_have_count(1)
        first = time.time() - began
        waits = app.chat.locator("[data-older=waits]")
        expect(waits).to_be_visible()
        took = time.time() - began
        app.page.wait_for_timeout(1000)  # nothing may happen: it asks for no more by itself
        check(len(asked) == 3, f"opening took {len(asked)} requests: {asked}")
        expect(fold.locator("[data-fold-count]")).to_have_text("200 messages")
        check(waits.bounding_box()["height"] == 44, "the row for older messages changed height")
        print("phone" if screen else "desktop", f"{len(asked)} requests; its line after {first:.2f} s, all settled after {took:.2f} s")

        # more on a tap, and with the wheel, though nothing can be scrolled
        waits.get_by_role("button", name="Load older messages").click()
        expect(fold.locator("[data-fold-count]")).to_have_text("300 messages")
        if not screen:
            app.chat.locator("[data-chat]").hover()
            app.page.mouse.wheel(0, -300)
            expect(fold.locator("[data-fold-count]")).to_have_text("400 messages")
        app.still()

        # open, and read in its middle: what bots write meanwhile moves nothing and closes nothing
        fold.locator("button").click()
        expect(app.row("Reply 500.")).to_have_count(1)
        app.scroller("b => { b.scrollTop = b.scrollHeight / 2; }")
        app.still()
        rows = app.rows.count()
        app.page.evaluate(WATCH)
        for n in (more, more + 1):
            talk(n, n, "succeeded")
            control("sql", q=trigger)
            control("wake", thread=chief)
            expect(app.row(f"Reply {n}.")).to_have_count(1)
        more += 2
        app.still()
        moved = app.page.evaluate("window.moved")
        check(moved <= 1, f"what was read moved {moved} px as more came into an open fold")
        expect(app.chat.locator("[data-fold=open]")).to_have_count(1)
        check(app.rows.count() == rows + 4, f"{rows} rows became {app.rows.count()}")
        print("moved", moved)
        app.done()


def following(browser):
    """What a bot is doing, in plain words; the next message below it; a turn that failed, tried again once."""
    chief = main_thread("chief")
    for screen in [TALL, {}]:
        n = "phone" if screen else "desktop"
        app = App(browser, f"{ROOT}/chief", calm=True, **screen)
        expect(app.row("Two things")).to_have_count(1)

        def post(text):
            app.box.fill(text)
            app.chat.get_by_role("button", name="Send").click()
            expect(app.row(text)).to_have_attribute("data-kind", "message")
        post(f"First {n}")
        turn = control("start", thread=chief)
        live = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
        control("write", turn=turn, kind="user_message", text="--- Turn (bot chief) ---\n\nSecret prompt words")
        for text in ["cat MEMORY.md", "intelligence sql 'SELECT 1'"]:
            control("tool", turn=turn, text=text, status="completed")
        doing = live.locator("[data-doing]")
        now, lines = doing.locator("summary"), doing.locator("[data-step]")
        expect(lines).to_have_text(["Reading its notes", "Checking the database"])
        expect(now).to_contain_text("Working")
        expect(now.locator("[data-elapsed]")).to_have_text(re.compile(r"\d+s"))
        control("write", turn=turn, text="Counting the example seeds first.")
        control("tool", turn=turn, text="intelligence sql 'SELECT 2'", status="running")
        expect(lines).to_have_count(4)
        now.click()  # folded, its line says what it does now
        expect(now).to_contain_text("Counting the example seeds first.")
        check(now.bounding_box()["height"] <= 48, "what it does is more than a line")
        now.click()
        expect(lines.first).to_have_text("Reading its notes")
        seen = app.chat.inner_text()
        check(not re.search(r"SELECT|MEMORY|Secret prompt|--- Turn", seen), f"a command or the prompt shows: {seen[-500:]}")
        expect(live.locator("[data-live-transcript]")).to_have_attribute("href", re.compile("bot-agent-"))

        # the next message waits below; when it starts, only its mark goes
        post(f"Second {n}")
        second = app.row(f"Second {n}")
        expect(second.locator("[data-next]")).to_be_visible()
        order = "() => [...document.querySelectorAll('section[data-shown] article')].slice(-3).map(a => a.dataset.kind + ':' + a.dataset.role)"
        check(app.page.evaluate(order) == ["message:user", "live:bot", "message:user"], f"{app.page.evaluate(order)}")
        control("reply", turn=turn, text=f"First answer {n}")
        control("finish", turn=turn, status="succeeded")
        expect(live).to_have_attribute("data-kind", "message")
        app.still()
        app.mark(second)
        gap = "a => a.getBoundingClientRect().top - a.previousElementSibling.getBoundingClientRect().bottom"
        was = second.evaluate(gap)
        turn = control("start", thread=chief)
        expect(app.chat.locator("[data-kind=live]")).to_have_count(1)
        expect(second.locator("[data-next]")).to_have_count(0)
        check(app.marked(second) and abs(second.evaluate(gap) - was) <= 1, "the message was moved or drawn again when it started")

        # it fails: a plain sentence, the raw error behind Details, and a Retry that answers it once
        raw = 'API Error: 529 {"type":"error","error":{"type":"overloaded_error"}}'
        control("finish", turn=turn, status="failed", error=raw)
        failed = app.chat.locator(f"[data-turn-failed='{turn}']")
        expect(failed).to_contain_text("The model was too busy to answer.")
        expect(failed.locator("[data-raw-error]")).to_be_hidden()
        failed.locator("summary").click()
        expect(failed.locator("[data-raw-error]")).to_have_text(raw)
        button = failed.get_by_role("button", name="Retry")
        check(not screen or button.bounding_box()["height"] >= 43.5, "Retry is too small for a finger")
        check(app.page.evaluate(FITS), "the page is wider than the screen")
        button.dblclick()
        expect(failed).to_have_count(0)
        made = sql(f"SELECT count(*) FROM bot_turns WHERE retry_of_turn_id = '{turn}'")[0][0]
        check(int(made) == 1, f"Retry made {made} turns")
        turn = control("start", thread=chief)
        control("reply", turn=turn, text=f"Second answer {n}")
        control("finish", turn=turn, status="succeeded")
        expect(app.row(f"Second answer {n}")).to_have_count(1)
        expect(second).to_have_count(1)
        app.done()


def older(browser):
    """Scrolling up loads what is older, to the first message, and what is read stays where it is."""
    chief = main_thread("chief")
    control("sql", q=f"DELETE FROM bot_messages WHERE thread_id = '{chief}'")
    control("sql", q=f"""INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) SELECT account_id, bot_id, id, CASE WHEN n % 2 = 0 THEN 'bot' ELSE 'user' END,
        CASE WHEN n % 2 = 0 THEN 'bot' ELSE 'owner' END, 'seed', 'Entry ' || n || E'.\n\n- One\n- Two\n- Three' FROM bot_threads, generate_series(1, 250) n WHERE id = '{chief}' ORDER BY n""")
    # an old reply came from the backup model
    control("sql", q=f"""WITH t AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, created_by, created_at, finished_at, status, host, provider, model, backup_for)
        SELECT account_id, bot_id, id, id, 'message', 'test', now(), now(), 'succeeded', 'host-1', 'codex', 'gpt-example', 'claude/claude-opus-5-5' FROM bot_threads WHERE id = '{chief}' RETURNING id)
        UPDATE bot_messages SET turn_id = t.id FROM t WHERE thread_id = '{chief}' AND body LIKE 'Entry 2.%'""")
    api("POST", "/api/bots/chief/read")
    ids = [str(r[0]) for r in sql(f"SELECT id FROM bot_messages WHERE thread_id = '{chief}' ORDER BY id")]
    shown = "() => [...document.querySelectorAll('section[data-shown] article')].map(a => a.dataset.messageId)"
    for screen in [TALL, {}]:
        app = App(browser, f"{ROOT}/chief", calm=True, **screen)
        expect(app.row("Entry 250.")).to_be_visible()
        app.live()
        app.page.wait_for_timeout(300)  # nothing may happen: it loads no more by itself
        check(len(app.page.evaluate(shown)) == 100, "opening loaded more than it shows")
        expect(app.chat.locator("[data-backup]")).to_have_count(0)
        app.page.evaluate(WATCH)

        def up(until):
            for _ in range(200):
                if until():
                    return
                scroll_up(app)
            check(False, "scrolling up never got there")
        up(lambda: len(app.page.evaluate(shown)) > 100)

        # the connection goes: it says so, and goes on by itself once back
        control("down")
        up(lambda: app.chat.locator("[data-older=failed]").count() > 0)
        control("up")
        expect(app.chat.locator("[data-older=failed]")).to_have_count(0, timeout=20000)
        control("say", thread=chief, text="Said after the connection came back")
        expect(app.row("Said after the connection came back")).to_have_count(1, timeout=20000)
        up(lambda: app.page.evaluate(shown)[0] == ids[0] and app.scroller("b => b.scrollTop") == 0)
        check(app.page.evaluate(shown)[:250] == ids, "messages are missing, twice there or out of order")
        expect(app.chat.locator("[data-older]")).to_have_count(0)
        expect(app.row("Entry 1.").first).to_be_visible()
        expect(app.row("Entry 2.").locator("[data-backup]")).to_have_text("Answered by the backup model codex/gpt-example: claude/claude-opus-5-5 could not run.")
        moved = app.page.evaluate("window.moved")
        check(moved <= 1, f"what was read moved {moved} px")

        # opened again at an old message, it has what is around it, and goes on from there
        app.page.evaluate("() => { window.scrolling = true; document.querySelector('section[data-shown] [data-chat]').scrollTop = 9000; }")
        app.still()
        place = """b => { const top = b.getBoundingClientRect().top, el = [...b.querySelectorAll('article')].find(a => a.getBoundingClientRect().bottom > top + 1);
            return [el.dataset.messageId, Math.round(el.getBoundingClientRect().top - top)]; }"""
        was = app.scroller(place)
        app.page.reload()
        app.page.evaluate("window.samePage = true")
        expect(app.chat.locator(f"[data-message-id='{was[0]}']")).to_have_count(1)
        app.live()
        now = app.scroller(place)
        check(now[0] == was[0] and abs(now[1] - was[1]) <= 1, f"after a reload {was} became {now}")
        up(lambda: app.page.evaluate(shown)[0] == ids[0])
        check(app.page.evaluate(shown)[:250] == ids, "messages are missing after a reload")
        app.done()
        api("POST", "/api/bots/chief/read")
        control("sql", q=f"DELETE FROM bot_messages WHERE thread_id = '{chief}' AND body LIKE 'Said after%'")


TALL = {"viewport": {"width": 412, "height": 915}, "is_mobile": True, "has_touch": True, "device_scale_factor": 2}
PHONE = {"viewport": {"width": 390, "height": 844}, "is_mobile": True, "has_touch": True, "device_scale_factor": 2}
# as wide as the screen, with nothing beside the chat or the roster to scroll to
FITS = "() => document.documentElement.scrollWidth <= innerWidth && [...document.querySelectorAll('section[data-shown] [data-chat], [data-roster] nav')].every(e => e.scrollWidth <= e.clientWidth)"


def fail_start(message, kind="message", **over):
    """The turn of a posted message, or a new one of another kind, is given up on without a start."""
    given = {"status": "'failed'", "outcome": "'failed'", "finished_at": "now()", "start_failed": "true", "start_failures": "5", "start_retry_at": "NULL",
             "start_uncertain": "false", "error": "'could not start: No eligible model in main'", **over}
    sets = ", ".join(f"{k} = {v}" for k, v in given.items())
    control("sql", q=f"UPDATE bot_turns SET {sets} WHERE id = (SELECT turn_id FROM bot_messages WHERE body = '{message}')")
    control("wake", thread=sql(f"SELECT thread_id::text FROM bot_messages WHERE body = '{message}'")[0][0])


def starts(browser):
    # the seeded messages, in the order they were written
    control("sql", q="UPDATE bot_messages SET created_at = created_at - interval '3 hours' WHERE body LIKE 'Two things%' OR body LIKE 'What needs me%'")
    for screen in [{}, PHONE]:
        phone = bool(screen)
        n = "phone" if phone else "desktop"
        app = App(browser, f"{ROOT}/chief", calm=True, **screen)
        chief = main_thread("chief")
        expect(app.row("Two things")).to_be_visible()

        def post(text):
            api("POST", "/api/bots/chief/messages", {"text": text})
            expect(app.row(text)).to_have_attribute("data-kind", "message")

        # one that is waiting to be tried again says when; given up on, it has a Retry, and says so once
        post(f"Ask {n}")
        mine = app.row(f"Ask {n}")
        fail_start(f"Ask {n}", status="'queued'", outcome="''", finished_at="NULL", start_failed="false", start_retry_at="now() + interval '5 minutes'")
        line = mine.locator("[data-start]")
        expect(line).to_contain_text("Not answered yet: no model was available. Trying again at ")
        expect(line.locator("time")).to_have_count(1)
        check(line.get_attribute("title") == "could not start: No eligible model in main", "the line has no detail")
        expect(line.get_by_role("button")).to_have_count(0)
        fail_start(f"Ask {n}")
        expect(line).to_contain_text("Not answered: no model was available.")
        expect(app.chat.locator("[data-turn-failed]")).to_have_count(0)
        retry = line.get_by_role("button", name="Retry")
        size = retry.bounding_box()
        check(not phone or size["height"] >= 43.5, f"Retry is {size['height']} px high on a phone")
        check(app.page.evaluate(FITS), "the page is wider than the screen")

        # a Retry that fails can be pressed again; one that works says it is being tried
        app.page.route("**/retry", lambda r: r.fulfill(status=503, json={"error": "the example server is restarting"}))
        retry.click()
        expect(app.page.locator("[data-toast]")).to_contain_text("the example server is restarting")
        expect(retry).to_be_enabled()
        app.page.unroute("**/retry")
        retry.click()
        expect(line).to_contain_text("Trying again now.")
        expect(retry).to_have_count(0)
        turn = control("start", thread=chief)
        expect(mine.locator("[data-start]")).to_have_count(0)
        control("reply", turn=turn, text=f"Answer {n}")
        control("finish", turn=turn, status="succeeded")
        expect(app.row(f"Answer {n}")).to_have_count(1)

        # one that may have started says to look first
        post(f"Unsure {n}")
        fail_start(f"Unsure {n}", start_uncertain="true")
        expect(app.row(f"Unsure {n}").locator("[data-start]")).to_contain_text("It may have started, so it was not tried again by itself: check before you retry.")

        # a routine's is a notice at its time, and moves nothing a reader who has scrolled up sees
        app.scroller("b => { b.scrollTop = b.scrollHeight - b.clientHeight - 60; }")
        app.still()
        place = "b => { const top = b.getBoundingClientRect().top; const el = [...b.querySelectorAll('article')].find(a => a.getBoundingClientRect().bottom > top + 1); return [el.dataset.key, Math.round(el.getBoundingClientRect().top - top)]; }"
        was = app.scroller(place)
        control("sql", q=f"""INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id, status, outcome, finished_at, start_failed, start_failures, error, created_at)
            SELECT r.account_id, r.bot_id, '{chief}', 'routine', r.id, 'failed', 'failed', now(), true, 5, 'could not start: no connected host', (SELECT created_at + interval '1 ms' FROM bot_messages WHERE body = 'Question 9') FROM bot_routines r WHERE r.name = 'Morning sweep'""")
        control("wake", thread=chief)
        notice = app.chat.locator("article[data-kind=start]")
        expect(notice).to_have_count(1)
        expect(notice).to_contain_text("Morning sweep did not run: no computer was connected to run it.")
        after = notice.evaluate("e => [e.previousElementSibling?.dataset.kind, e.nextElementSibling?.dataset.kind]")
        check(after == ["message", "message"], f"the notice is between {after}")
        check(notice.bounding_box()["y"] < 0, "the notice is not above what is read, so this tests nothing")
        now = app.scroller(place)
        check(now[0] == was[0] and abs(now[1] - was[1]) <= 1, f"the notice moved {was} to {now}")
        control("sql", q="DELETE FROM bot_turns WHERE kind = 'routine'")
        control("wake", thread=chief)
        expect(notice).to_have_count(0)
        now = app.scroller(place)
        check(now[0] == was[0] and abs(now[1] - was[1]) <= 1, f"its going moved {was} to {now}")
        app.done()


def threads(browser):
    chief = main_thread("chief")
    side = {}
    for title in ["Idle talk", "Asked before", "Busy talk"]:
        side[title] = api("POST", "/api/bots/chief/threads", {"title": title})["id"]
    api("POST", f"/api/bots/chief/messages", {"text": "An old question", "threadId": side["Asked before"]})
    control("sql", q=f"UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE thread_id = '{side['Asked before']}'")
    for screen in [{}, PHONE]:
        app = App(browser, f"{ROOT}/chief", calm=True, **screen)
        expect(app.row("Two things")).to_be_visible()
        app.chat.get_by_role("button", name="Chief: threads").click()
        menu = app.page.locator("[data-thread-menu]")
        row = lambda name: menu.get_by_role("link").filter(has_text=name)
        for name in ["Main", *side]:
            expect(row(name)).to_have_count(1)
            check(not re.search("Queued|Working", row(name).inner_text()), f"idle, the menu says {row(name).inner_text()!r}")

        # what changes while the menu is open shows in it
        api("POST", "/api/bots/chief/messages", {"text": "Do this", "threadId": side["Busy talk"]})
        expect(row("Busy talk")).to_contain_text("Queued")
        turn = control("start", thread=side["Busy talk"])
        expect(row("Busy talk")).to_contain_text("Working")
        api("POST", "/api/bots/chief/messages", {"text": "And this", "threadId": side["Idle talk"]})
        expect(row("Idle talk")).to_contain_text("Queued")
        expect(row("Asked before")).not_to_contain_text("Queued")
        control("start", thread=side["Idle talk"])  # while the other still works
        expect(row("Idle talk")).to_contain_text("Working")
        expect(row("Busy talk")).to_contain_text("Working")
        control("reply", turn=turn, text="Done")
        control("finish", turn=turn, status="succeeded")
        expect(row("Busy talk")).not_to_contain_text("Working")
        control("finish", turn=sql(f"SELECT id::text FROM bot_turns WHERE thread_id = '{side['Idle talk']}' AND status = 'running'")[0][0], status="canceled")
        expect(row("Idle talk")).not_to_contain_text("Working")
        check(app.page.evaluate(FITS), "the page is wider than the screen")
        app.done()

    # a thread older than the 100 the menu lists is in it while it is the one shown
    control("sql", q=f"INSERT INTO bot_threads (account_id, bot_id, title, created_at) SELECT account_id, id, 'Talk ' || n, now() - n * interval '1 hour' FROM bots, generate_series(1, 130) n WHERE slug = 'chief'")
    old = sql("SELECT id::text FROM bot_threads WHERE title = 'Talk 130'")[0][0]
    app = App(browser, f"{ROOT}/chief?thread={old}", calm=True)
    expect(app.chat.get_by_text("No messages in this thread yet")).to_be_visible()
    app.chat.get_by_role("button", name="Chief: threads").click()
    menu = app.page.locator("[data-thread-menu]")
    expect(menu.get_by_role("link", name="Talk 130")).to_have_attribute("aria-current", "page")
    expect(app.chat.get_by_role("heading", name="Chief").locator("..")).to_contain_text("Talk 130")
    menu.get_by_role("link").filter(has_text="Main").click()
    expect(app.row("Two things")).to_be_visible()
    app.chat.get_by_role("button", name="Chief: threads").click()
    expect(menu.get_by_role("link", name="Talk 130")).to_have_count(0)
    app.done()
    check(chief, "no thread")


TABLE = "| Option | Price each month | What it covers | Notes | Cancellation |\n| --- | --- | --- | --- | --- |\n| Starter | $1,200.00 | Support on weekdays | Renewal in the spring, with notice in writing | Thirty days |\n| Everything | $4,800.00 | Support every day | More than the example team needs | Whenever |"
CODE = "```\nexample-tool compare --from starter --to standard --include-taxes --output comparison.md --verbose --no-color\nexample-tool open\n```"


def reply(browser):
    """What a bot writes: wide tables and long lines of code, on a phone and a wide screen."""
    scout = main_thread("scout")
    # a reply from the backup model says so, in one line; the one before it does not
    control("sql", q="""WITH t AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, created_by, created_at, finished_at, status, host, provider, model, backup_for)
        SELECT account_id, bot_id, id, id, 'message', 'test', now(), now(), 'succeeded', 'host-1', 'codex', 'gpt-example', 'claude/claude-opus-5-5' FROM bot_threads WHERE id = '%s' RETURNING *)
        INSERT INTO bot_messages (account_id, bot_id, thread_id, turn_id, role, origin_class, author, body, created_at)
        SELECT account_id, bot_id, thread_id, id, 'bot', 'bot', 'scout', 'From the backup', now() FROM t""" % scout)
    app = App(browser, f"{ROOT}/scout", calm=True)
    expect(app.row("From the backup").locator("[data-backup]")).to_have_text("Answered by the backup model codex/gpt-example: claude/claude-opus-5-5 could not run.")
    expect(app.chat.locator("[data-backup]")).to_have_count(1)
    app.done()
    control("say", thread=scout, text=f"{TABLE}\n\n{CODE}\n\nA-very-long-word-" + "x" * 120)
    # a word is whole when its letters are on one line
    split = """t => { const out = [], r = document.createRange(), walk = document.createTreeWalker(t, 4);
        while (walk.nextNode()) for (const m of walk.currentNode.data.matchAll(/\\S+/g)) {
            r.setStart(walk.currentNode, m.index); r.setEnd(walk.currentNode, m.index + m[0].length);
            if (new Set([...r.getClientRects()].map(b => Math.round(b.top))).size > 1) out.push(m[0]);
        } return out; }"""
    for screen in [{}, PHONE]:
        phone = bool(screen)
        app = App(browser, f"{ROOT}/scout", permissions=["clipboard-read", "clipboard-write"], calm=True, **screen)
        table = app.chat.locator(".prose table").first
        expect(table).to_contain_text("$1,200.00")
        check(not table.evaluate(split), f"split words: {table.evaluate(split)}")
        check(app.page.evaluate(FITS), "the page is wider than the screen")
        wide = table.evaluate("t => t.scrollWidth - t.clientWidth")
        check(wide > 40 if phone else wide <= 0, f"the table scrolls {wide} px")
        # its shaded edges say there is more to the side
        check(table.evaluate("t => getComputedStyle(t).backgroundAttachment") == "local, local, scroll, scroll", "the table has no shaded edges")
        table.evaluate("t => { t.scrollLeft = 9999; }")
        check(not phone or table.evaluate("t => t.scrollLeft") > 40, "the table does not scroll")

        pre, copy = app.chat.locator(".prose pre").first, app.chat.get_by_role("button", name="Copy code").first
        if phone:
            for left in [0, 200]:
                pre.evaluate(f"p => {{ p.scrollLeft = {left}; }}")
                # all three at one moment: the chat may still be scrolling to its end
                a, b, box = pre.evaluate("""p => [p.querySelector('.code-copy'), p.querySelector('code'), p].map(e => {
                    const { x, y, width, height } = e.getBoundingClientRect(); return { x, y, width, height }; })""")
                check(a["y"] + a["height"] <= b["y"] + .5, f"Copy ({a}) covers the code ({b})")
                check(a["height"] >= 43.5 and a["width"] >= 43.5, f"Copy is {a['width']}x{a['height']}")
                check(a["x"] >= box["x"] - .5 and a["x"] + a["width"] <= box["x"] + box["width"] + .5, f"Copy ({a}) is not in view in {box}")
            copy.tap()
        else:
            pre.hover()
            copy.click()
        expect(copy).to_have_text("Copied")
        got = app.page.evaluate("navigator.clipboard.readText()")
        check(got.startswith("example-tool compare") and got.strip().endswith("example-tool open"), f"copied {got!r}")
        app.done()


# Every piece of text on the screen, and every control's border, with its contrast against what is
# really drawn behind it: [ratio, colour, background, words].
MEASURE = """() => {
    const c = document.createElement('canvas').getContext('2d', { willReadFrequently: true });
    const rgba = (css) => { c.clearRect(0, 0, 1, 1); c.fillStyle = css; c.fillRect(0, 0, 1, 1); const d = c.getImageData(0, 0, 1, 1).data; return [d[0], d[1], d[2], d[3] / 255]; };
    const over = (a, b) => [0, 1, 2].map(i => a[i] * a[3] + b[i] * (1 - a[3])).concat(1);
    const light = ([r, g, b]) => { const f = v => (v /= 255) <= .04045 ? v / 12.92 : ((v + .055) / 1.055) ** 2.4; return .2126 * f(r) + .7152 * f(g) + .0722 * f(b); };
    const ratio = (a, b) => { const [x, y] = [light(a), light(b)].sort((m, n) => n - m); return (x + .05) / (y + .05); };
    const chain = (e) => { const out = []; for (; e; e = e.parentElement) out.push(e); return out; };
    const behind = (e) => chain(e).reverse().reduce((at, x) => over(rgba(getComputedStyle(x).backgroundColor), at), [255, 255, 255, 1]);
    const seen = (e) => e.checkVisibility({ visibilityProperty: true }) && !e.closest('.avatar, [inert], svg, iframe');
    const row = (color, bg, words) => [+ratio(color, bg).toFixed(2), color.slice(0, 3).map(Math.round).join(' '), bg.slice(0, 3).map(Math.round).join(' '), words];
    const top = document.querySelector('dialog[open]') ?? document.body;
    const text = [], borders = [], walk = document.createTreeWalker(top, NodeFilter.SHOW_TEXT);
    while (walk.nextNode()) {
        const e = walk.currentNode.parentElement, words = walk.currentNode.data.trim();
        if (!words || !seen(e) || e.closest('script, style, template, :disabled')) continue;
        const r = document.createRange(); r.selectNodeContents(walk.currentNode);
        const b = r.getBoundingClientRect(); if (b.width < 2 || b.height < 2) continue;
        const dim = chain(e).reduce((o, x) => o * (x.matches('.breathe') ? 1 : getComputedStyle(x).opacity), 1); // one that breathes, at its brightest
        if (dim < .05) continue;
        const bg = behind(e), color = rgba(getComputedStyle(e).color); color[3] *= dim;
        text.push([...row(over(color, bg), bg, words.slice(0, 40)), !!e.closest('.prose') && !e.closest('th, blockquote, .code-copy, .bot-attachment, [class^=tok-]')]);
    }
    for (const e of top.querySelectorAll('input:not([type=checkbox], [type=radio]), textarea')) if (seen(e) && e.placeholder) {
        const bg = behind(e); text.push([...row(over(rgba(getComputedStyle(e, '::placeholder').color), bg), bg, e.placeholder), false]);
    }
    for (const e of top.querySelectorAll('button, .btn, select, textarea, input:not([type=checkbox], [type=radio], [type=file])')) {
        const s = getComputedStyle(e), line = rgba(s.borderBottomColor);
        line[3] *= chain(e).reduce((o, x) => o * getComputedStyle(x).opacity, 1);
        if (!seen(e) || e.disabled || !parseFloat(s.borderTopWidth) || line[3] < .05) continue; // no border on top: a divider under it
        const bg = behind(e.parentElement); borders.push(row(over(line, bg), bg, e.getAttribute('aria-label') || e.textContent || e.name));
    }
    return { text, borders, page: rgba(getComputedStyle(document.body).backgroundColor).slice(0, 3), bar: [...document.querySelectorAll('meta[name=theme-color]')].find(m => matchMedia(m.media).matches)?.content };
}"""


# the ring the search box's pill has, and what it is on
RING = """() => {
    const box = document.querySelector('[data-roster] input[type=search]'), pill = box.closest('label'), s = getComputedStyle(pill);
    return { focused: document.activeElement === box, ring: s.outlineStyle === 'none' ? 0 : parseFloat(s.outlineWidth), color: s.outlineColor,
        fill: getComputedStyle(pill).backgroundColor, page: getComputedStyle(pill.closest('[data-roster]')).backgroundColor };
}"""


DETAILS_TEXT = """The greenhouse pump is on again. Shall I leave it on tonight?

Details

- Checked: the pump at noon and again at two
- Not confirmed: the *second* valve

```
pump status
```"""


def _reply_details_screens(browser, screens):
    chief = main_thread("chief")
    for screen in screens:
        app = App(browser, f"{ROOT}/chief", permissions=["clipboard-read", "clipboard-write"], **screen)
        app.box.fill("Is the pump on?")
        app.chat.get_by_role("button", name="Send").click()  # Enter is a new line on touch
        expect(app.row("Is the pump on?").last).to_have_attribute("data-kind", "message")
        turn = control("start", thread=chief)
        live = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
        control("write", turn=turn, text=DETAILS_TEXT[:90])
        more, line = live.locator("details[data-reply-details]"), live.locator("details[data-reply-details] > summary")
        expect(line).to_have_text("Details")
        line.click()
        control("rewrite", turn=turn, text=DETAILS_TEXT)
        expect(more.locator("em")).to_be_visible()
        app.mark(more)
        control("reply", turn=turn, text=DETAILS_TEXT)
        control("finish", turn=turn, status="succeeded")
        expect(live).to_have_attribute("data-kind", "message")
        check(app.marked(more) and more.evaluate("d => d.open"), "what the reader opened closed as the reply was posted")
        line.click()
        expect(more.locator("em")).to_be_hidden()
        expect(live).to_contain_text("Shall I leave it on tonight?")
        check(live.evaluate("el => [...el.querySelectorAll('.prose')].map(p => p.innerText).join().includes('Details')") is False, "the line is there twice")
        expect(more.get_by_role("button", name="Copy code", include_hidden=True)).to_have_count(1)
        app.still()

        # it opens where it is, also at the chat's end, and closes the same
        y = lambda: line.bounding_box()["y"]
        check(line.bounding_box()["height"] >= (43.5 if screen else 20), f"the line is {line.bounding_box()['height']} high")
        for state in [True, False, True, False]:
            # where it is as the press arrives, as Playwright may scroll the chat itself before that
            line.evaluate("l => l.addEventListener('pointerdown', () => { window.pressedAt = l.getBoundingClientRect().y; }, { once: true, capture: true })")
            line.click()
            was = app.page.evaluate("window.pressedAt")
            check(more.evaluate("d => d.open") is state, "the line does not open and close it")
            app.still()
            check(abs(y() - was) <= 1 or not state, f"opening the details moved their line from {was} to {y()}")
        check(app.page.evaluate(FITS), "the page is wider than the screen")
        end = app.scroller("b => b.scrollHeight - b.clientHeight - b.scrollTop <= 2")
        expect(app.chat.locator("[data-to-end]")).to_have_count(0 if end else 1)

        # selected whole and copied while closed, the reply has its details; one paragraph alone has not
        copied = """([el, inside]) => {
            const r = document.createRange();
            if (inside) r.selectNodeContents(el.querySelector('.prose p')); else r.selectNodeContents(el);
            getSelection().removeAllRanges(); getSelection().addRange(r);
            document.execCommand('copy');
            return navigator.clipboard.readText();
        }"""
        text = app.page.evaluate(copied, [live.element_handle(), False])
        check("tonight?" in text and "Details" in text and "second valve" in text, f"copied {text!r}")
        text = app.page.evaluate(copied, [live.element_handle(), True])
        check("tonight?" in text and "valve" not in text, f"copied of one paragraph {text!r}")
        check(not more.evaluate("d => d.open"), "a copy left the details open")

        # a search hit in them opens them; one in view does not; going to the same hit again does
        page, box = app.page, app.page.get_by_role("searchbox", name="Search bots")
        id = live.get_attribute("data-message-id")
        for words, opens in [("pump", False), ("second", True)]:
            page.goto(base + ROOT)
            box.fill(words)  # the box keeps the words before, and their hits until these have theirs
            hit = page.locator(f"[data-search-message='{id}'] a[href$='find={words}']")
            hit.click()
            target = app.chat.locator(f"article[data-message-id='{id}']")
            expect(target).to_have_attribute("data-highlighted", "true")
            app.live()
            check(target.locator("details[data-reply-details]").evaluate("d => d.open") is opens, f"a hit for {words!r}: open is not {opens}")
        if not screen:  # the list is beside the chat
            target.locator("details[data-reply-details] > summary").click()
            expect(target.locator("details[data-reply-details] em")).to_be_hidden()
            hit.click()
            expect(target.locator("details[data-reply-details] em")).to_be_visible()
        page.evaluate("window.samePage = true")
        app.done()


def _reply_details_saved(browser):
    chief = main_thread("chief")
    # in a chat that fits its screen, open or closed, there is nothing to scroll to
    control("sql", q=f"DELETE FROM bot_messages WHERE thread_id = '{chief}'")
    add(chief, "bot", "bot", "seed", DETAILS_TEXT)
    app = App(browser, f"{ROOT}/chief", **TALL)
    app.chat.locator("details[data-reply-details] > summary").tap()
    expect(app.chat.locator("details[data-reply-details] em")).to_be_visible()
    expect(app.chat.locator("[data-to-end]")).to_have_count(0)
    app.done()

    # a chat's saved copy, shown while its stream is slow, folds them too, and what the reader opens in it stays
    # open as the live chat takes over; a copy saved before replies had details shows all of the reply
    for older in [False, True]:
        app = App(browser, f"{ROOT}/chief", **TALL)
        more = app.chat.locator("details[data-reply-details]")
        expect(more).to_have_count(1)
        app.page.goto(base + ROOT)  # which saves what was read
        if older:
            app.page.goto(base + "/workflows")  # no Bots page is here to save it again
            changed = app.page.evaluate("""() => Object.keys(localStorage).filter(k => k.includes('cache:thread:')).filter(k => {
                const was = localStorage.getItem(k), now = was.replaceAll('<div data-details><p>Details</p>', '<p>Details</p>').replaceAll(/,"rev":"[^"]*"/g, '');
                localStorage.setItem(k, now);
                return was !== now;
            }).length""")
            check(changed == 1, f"{changed} saved chats have details")
        held, slow = [], [True]
        app.page.route(re.compile(r"/api/bots/[^/]+/stream\?"), lambda route: held.append(route) if slow[0] else route.continue_())
        app.page.goto(base + ROOT)
        app.page.evaluate("window.samePage = true")
        app.page.locator("[data-hero] a").tap()
        expect(app.chat.locator("[data-status]")).to_have_text("Updating…")
        if older:
            expect(more).to_have_count(0)
            expect(app.row("Shall I leave it on tonight?").locator("em")).to_be_visible()
            check("\nDetails\n" in app.row("Shall I leave it on tonight?").inner_text(), "the saved reply lacks its line")
        else:
            expect(more.locator("em")).to_be_hidden()
            more.locator("summary").tap()
            expect(more.locator("em")).to_be_visible()
        app.until(lambda: held, "the stream was asked for")
        slow[0] = False
        for route in held:
            route.continue_()
        expect(app.chat.locator("[data-updating]")).to_have_count(0)
        expect(more).to_have_count(1)
        app.still()
        check(more.evaluate("d => d.open") is not older, f"with the live chat, open is {older}")
        app.done()

    # the owner's own words are as they were written
    add(chief, "user", "owner", "account:ann", "My note\n\nDetails\n\nmine alone")
    app = App(browser, f"{ROOT}/chief")
    expect(app.row("mine alone")).to_be_visible()
    expect(app.row("mine alone").locator("details")).to_have_count(0)
    # what the server sends, to an app that does not know of details: all of it, with the line
    page = app.ctx.new_page()
    page.set_content('<p>In view</p><div data-details><p>Details</p><p>the rest</p></div>')
    check(page.evaluate("document.body.innerText").split() == ["In", "view", "Details", "the", "rest"], page.evaluate("document.body.innerText"))
    app.done()


def reply_details_phone(browser):
    _reply_details_screens(browser, [TALL])


def reply_details_desktop(browser):
    _reply_details_screens(browser, [{}])


def reply_details_saved(browser):
    _reply_details_saved(browser)


def reply_details(browser):
    """A reply's details are one quiet line that opens in place, live and posted; a copy and a search have what is in them."""
    _reply_details_screens(browser, [TALL, {}])
    _reply_details_saved(browser)


def luminance(css):
    f = lambda v: v / 12.92 if v <= .04045 else ((v + .055) / 1.055) ** 2.4
    r, g, b = (f(int(v) / 255) for v in re.match(r"rgb\((\d+), (\d+), (\d+)\)$", css).groups())
    return .2126 * r + .7152 * g + .0722 * b


def ratio(a, b):
    a, b = sorted((luminance(a), luminance(b)))
    return (b + .05) / (a + .05)


def _contrast(browser, schemes, notice_views):
    chief, scout = main_thread("chief"), main_thread("scout")
    api("POST", "/api/bots/chief/goals", {"title": "Pick a room", "objective": "Pick a room", "threadId": main_thread("chief")})
    control("sql", q="UPDATE bot_goals SET status = 'needs_input', blocked_reason = 'Which floor?'")
    control("say", thread=scout, text=f"Hello **there** with `code` and [a link](https://example.com)\n\n> Quoted\n\n{TABLE}\n\n{CODE}")
    api("POST", "/api/bots/scout/messages", {"text": "Asked of Scout"})
    fail_start("Asked of Scout")
    control("say", thread=chief, text="From Chief")
    # a fold with a message not answered, a turn that failed, and one at work with a message after it
    add(scout, "user", "bot", "bot:chief", "Asked by Chief")
    for text, status in [("Failed ask", "failed"), ("Live ask", "running"), ("Next ask", "queued")]:
        api("POST", "/api/bots/scout/messages", {"text": text})
        control("sql", q=f"""UPDATE bot_turns SET status = '{status}', host = 'host-1', error = '{'exit status 1' if status == 'failed' else ''}', started_at = {'NULL' if status == 'queued' else 'now()'},
            finished_at = {'now()' if status == 'failed' else 'NULL'} WHERE id = (SELECT turn_id FROM bot_messages WHERE body = '{text}')""")
    worst = {}
    for scheme in schemes:
        for screen in [{}, PHONE]:
            app = App(browser, f"{ROOT}/scout", color_scheme=scheme, permissions=["microphone"], calm=True, **screen)
            app.page.route_web_socket(re.compile("assemblyai"), hear)
            where = f"{scheme} {'phone' if screen else 'desktop'}"

            def look(what):
                got = app.measure()
                check(len(got["text"]) > 3, f"{where} {what}: only {len(got['text'])} texts seen")
                low = [t for t in got["text"] if t[0] < (15 if t[4] else 4.5)] + [["border", *b] for b in got["borders"] if b[0] < 3]
                check(not low, f"{where} {what}: too little contrast: {low[:12]}")
                worst.setdefault(scheme, []).append((min(t[0] for t in got["text"]), min([b[0] for b in got["borders"]] or [21])))
                return got
            expect(app.row("Asked of Scout").locator("[data-start]")).to_be_visible()
            expect(app.chat.locator("[data-fold]")).to_be_visible()
            expect(app.chat.locator("[data-next]")).to_be_visible()
            app.chat.locator("iframe.mcp-app-frame").scroll_into_view_if_needed()  # a card loads once it is near
            app.card_settled()
            app.chat.locator("[data-turn-failed] summary").click()
            got = look("a chat")
            check(max(got["page"]) <= 12 if scheme == "dark" else min(got["page"]) >= 240, f"{where}: the page is {got['page']}")
            hexed = "#" + "".join(f"{v:02x}" for v in got["page"])
            check(got["bar"] == hexed, f"{where}: the status bar is {got['bar']} and the page {hexed}")
            bordered = lambda got: {b[3]: b[0] for b in got["borders"]}
            if not screen:
                app.chat.locator(".prose pre").last.hover()
                got = bordered(look("a code block pointed at"))
                check("Copy code" in got, f"{where}: Copy was not measured: {got}")
                copy = got["Copy code"]
                app.page.locator(".nav-sw-btn").click()
                expect(app.page.locator("#nav-menu")).to_be_visible()
                look("the page switcher")
                app.page.keyboard.press("Escape")
            app.chat.get_by_role("button", name="Dictate").click()
            expect(app.box).to_have_value("Said out loud")
            got = bordered(look("dictation"))
            check({"Cancel dictation", "Edit"} <= got.keys(), f"{where}: dictation's buttons were not measured: {got}")
            print(where, {k: got[k] for k in ["Cancel dictation", "Edit"]}, {} if screen else {"Copy code": copy})
            app.chat.get_by_role("button", name="Cancel dictation").click()
            app.chat.get_by_role("button", name="Scout: threads").click()
            expect(app.page.locator("[data-thread-menu]")).to_be_visible()
            look("the thread menu")
            app.page.keyboard.press("Escape")
            app.page.goto(f"{base}{ROOT}/chief")
            app.page.evaluate("window.samePage = true")
            expect(app.chat.locator("[data-goal-strip]")).to_be_visible()
            look("a goal that asks")
            app.chat.get_by_role("button", name="Workspace").click()
            drawer = app.page.locator("[data-workspace]")
            for tab in ["Goals", "Pages", "Memory", "Skills", "Routines", "Settings"]:
                drawer.get_by_role("tab", name=tab).click()
                expect(drawer.get_by_role("tab", name=tab)).to_have_attribute("aria-selected", "true")
                if tab == "Routines":
                    drawer.get_by_text("Firing log").click()
                look(tab)
            app.page.goto(f"{base}{ROOT}/chief/pages/weekly-plan")
            app.page.evaluate("window.samePage = true")
            expect(app.page.locator("[data-reader] strong")).to_be_visible()
            look("a living page")
            app.page.goto(base + ROOT)
            app.page.evaluate("window.samePage = true")
            expect(app.page.locator("[data-roster]")).to_be_visible()
            look("the roster")
            check(app.page.evaluate(RING)["ring"] == 0, f"{where}: the search box has a ring before it is focused")
            app.page.get_by_role("searchbox", name="Search bots").focus()
            got = app.page.evaluate(RING)
            check(got["focused"] and got["ring"] >= 2, f"{where}: the focused search box has no ring: {got}")
            low = min(ratio(got["color"], got["page"]), ratio(got["color"], got["fill"]))
            check(low >= 3, f"{where}: the search box's ring is {low:.2f}:1: {got}")
            print(where, f"search ring {low:.2f}")
            look("the search box")
            app.page.get_by_role("button", name="New bot").first.click()
            expect(app.page.get_by_role("dialog", name="Create new Bot")).to_be_visible()
            app.page.get_by_role("dialog", name="Create new Bot").get_by_text("Advanced", exact=True).click()
            look("New bot")
            app.done()
    # the notice of a broken login, which is above every page
    control("sql", q="INSERT INTO login_incidents (host, provider, login, reason, source, opened_at, last_seen_at) VALUES ('host-1', 'codex', 'sam@example.com', 'login_expired', 'transcript', now(), now())")
    for scheme, screen in notice_views:
        app = App(browser, ROOT, color_scheme=scheme, calm=True, **screen)
        lost = []  # its own style sheet, the first time, as when the network changes while the page loads
        app.page.route("**/bots_next.css", lambda route: route.continue_() if lost else (lost.append(route.request.url), route.abort("connectionreset")))
        app.page.reload(wait_until="domcontentloaded")
        app.page.evaluate("window.samePage = true")
        notice = app.page.locator(".login-alert")
        expect(notice).to_contain_text("sam@example.com")
        app.styled()
        check(len(lost) == 1, f"lost {lost}")
        app.still()
        a, b, c = (app.page.locator(x).bounding_box() for x in [".login-alerts", ".nav-sw-btn", "[data-roster] input"])
        check(a["y"] + a["height"] <= b["y"] and abs((b["y"] + b["height"] / 2) - (c["y"] + c["height"] / 2)) < 2, f"the notice {a}, the page switcher {b} and the search box {c} are out of place")
        got = app.measure()
        low = [t for t in got["text"] if t[0] < 4.5] + [b for b in got["borders"] if b[0] < 3]
        check(not low, f"the notice, {scheme}: too little contrast: {low}")
        app.open("scout") if not screen else app.roster("scout").tap()
        expect(app.row("From Chief")).to_have_count(0)
        expect(app.row("Asked of Scout")).to_be_visible()
        check(app.page.title() == "⚠ Login broken · Scout · Intelligence", f"the title is {app.page.title()!r}")
        check(app.box.bounding_box()["y"] + app.box.bounding_box()["height"] <= app.page.viewport_size["height"], "the box is off the screen")
        if OUT:
            app.page.screenshot(path=f"{OUT}/notice-{scheme}-{'phone' if screen else 'desktop'}.png")
        app.done()
    print({k: {"text": min(t for t, _ in v), "borders": min(b for _, b in v)} for k, v in worst.items()})


def contrast_dark(browser):
    _contrast(browser, ["dark"], [("dark", PHONE), ("dark", {})])


def contrast_light(browser):
    _contrast(browser, ["light"], [("light", PHONE)])


def contrast(browser):
    _contrast(browser, ["dark", "light"], [("dark", PHONE), ("dark", {}), ("light", PHONE)])


def settle_all():
    """Nothing the demo was seeded with waits on the reader any more."""
    control("sql", q="DELETE FROM workflow_schedules WHERE status = 'pending_approval'")
    control("sql", q="UPDATE agent_approval_tokens SET request_expires_at = now() WHERE status = 'pending'")
    control("sql", q="UPDATE workflow_proposals SET expires_at = now() WHERE status = 'pending'")
    control("sql", q="UPDATE workflow_runs SET status = 'canceled'")


def addresses(browser):
    """Every address people and notifications already have opens what it names."""
    chief = main_thread("chief")
    side = api("POST", "/api/bots/chief/threads", {"title": "Side plan"})["id"]
    control("say", thread=side, text="Said in the side thread")

    def shows(app, to):
        what, text = to
        if what == "chat":
            expect(app.row(text)).to_have_count(1)
        elif what == "page":
            expect(app.page.locator("[data-reader]")).to_contain_text("Weekly plan")
        elif what == "tab":
            expect(app.page.locator("[data-workspace]").get_by_role("tab", name=text)).to_have_attribute("aria-selected", "true")
        elif what == "form":
            expect(app.page.get_by_role("dialog", name="Create new Bot")).to_be_visible()
        else:
            expect(app.page.locator("[data-roster]")).to_be_visible()

    places = {
        "": ("roster", ""), "?new=1": ("form", ""), "/chief": ("chat", "Two things"), f"/chief?thread={side}": ("chat", "Said in the side thread"),
        f"/chief?thread={side.upper()}": ("chat", "Said in the side thread"), "/chief/pages/weekly-plan": ("page", ""),
        "/chief#goals": ("tab", "Goals"), f"/chief?thread={chief}#routines": ("tab", "Routines"),
    }
    # an old link, and the same one from when the app was at /bots-next
    for tail, to in places.items():
        for start in ["/bots", "/bots-next"]:
            app = App(browser, start + tail, calm=True)
            shows(app, to)
            at = app.page.url[len(base):]
            check(at.lower() == f"/bots{tail}".lower() or to[0] == "form" and at == "/bots", f"{start}{tail} went to {at}")
            app.done()

    # a notification, tapped: the real service worker, with an open app that has moved since it was loaded
    app = App(browser, f"{ROOT}/chief", calm=True)
    app.box.fill("A draft for Chief")
    app.open("scout")
    expect(app.row("Please review")).to_be_visible()
    app.page.evaluate("navigator.serviceWorker.ready.then(() => navigator.serviceWorker.controller || new Promise(done => navigator.serviceWorker.addEventListener('controllerchange', done))).then(() => true)")
    worker = app.ctx.service_workers[0]
    # a headless browser shows no notifications, and lets a window be focused only for a real tap
    worker.evaluate("WindowClient.prototype.focus = function () { return Promise.resolve(this); }")

    def tap(url):
        worker.evaluate("""async url => {
            const e = Object.assign(new ExtendableEvent('notificationclick'), { action: '', notification: { data: { url }, close() {} } });
            let work;
            e.waitUntil = p => { work = p; };
            self.dispatchEvent(e);
            await work;
        }""", url)
    tap("/bots/chief")
    expect(app.row("Two things")).to_be_visible()
    check(app.page.url == f"{base}/bots/chief" and app.box.input_value() == "A draft for Chief", f"at {app.page.url}, draft {app.box.input_value()!r}")
    tap(f"/bots/chief?thread={side}")
    expect(app.row("Said in the side thread")).to_be_visible()
    check(app.page.evaluate("window.samePage === true"), "a tapped notification loaded the page again")
    # from another page of Intelligence it is loaded there
    app.page.goto(base + "/workflows")
    tap("/bots/scout")
    app.page.wait_for_url(base + "/bots/scout")
    expect(app.row("Please review")).to_be_visible()

    # other pages' menu goes to Bots, and counts what needs the reader, else what is unread in it
    control("say", thread=chief, text="News from Chief")
    lost = []  # each count's first read, as when the network changes while the page loads

    def lose(route):
        if route.request.url in lost:
            route.continue_()
        else:
            lost.append(route.request.url)
            route.abort("connectionreset")
    counts = re.compile(r"/api/sql\?q=SELECT%20(?:count|(?:%28|\()SELECT%20count)")
    app.page.route(counts, lose)
    app.page.goto(base + "/workflows")
    n = int(sql("SELECT count(*) FROM needs_you WHERE NOT older")[0][0])
    n += int(sql("SELECT count(*) FROM workflow_schedules WHERE status = 'pending_approval'")[0][0])
    expect(app.page.locator("#nav-sw-bots")).to_have_attribute("title", f"{n} things need you")
    check(len(lost) == 3, f"lost {lost}")
    app.page.unroute(counts)
    settle_all()
    app.page.goto(base + "/workflows")
    expect(app.page.locator("#nav-sw-bots")).to_have_attribute("title", "1 bot with unread messages")
    expect(app.page.locator("#nav-sw-bots")).to_have_text("1")
    app.page.locator(".nav-sw-btn").click()
    app.page.locator("#bots-nav").click()
    app.page.wait_for_url(base + "/bots")
    app.page.evaluate("window.samePage = true")
    expect(app.roster("chief").locator("[data-unread]")).to_have_text("1")
    app.open("chief")
    expect(app.row("News from Chief")).to_be_visible()
    expect(app.roster("chief").locator("[data-unread]")).to_have_count(0)
    app.done()


def propose_run(summary, slots="", prompt=""):
    """Scout proposes a run, which nothing tells the page of; its id."""
    control("propose", bot="scout", summary=summary, input=prompt)
    if slots:
        control("sql", q=f"UPDATE workflow_proposals SET secret_slots = '{slots}' WHERE summary = '{summary}'")
    return sql(f"SELECT id::text FROM workflow_proposals WHERE summary = '{summary}'")[0][0]


def review_app(row):
    row.scroll_into_view_if_needed()
    return row.frame_locator("iframe.mcp-app-frame")


def decision_panel(row):
    return review_app(row).frame_locator("iframe.embed-frame")


def needs_fold(browser):
    """With 7 rows waiting the first request fits on a phone's first screen, and a row in use is never folded away."""
    settle_all()
    control("sql", q="UPDATE bot_goals SET status = 'canceled' WHERE status NOT IN ('completed', 'canceled')")
    # the tallest there is: a primary bot that asks on 3 lines, and two lines and two buttons in each of the newest rows
    add_goal("chief", "Plan the garden day", "needs_input", "Which day should I plan the garden day for, and who should bring the seeds, the tools and the lunch? " * 3)
    for i in range(3):
        add_goal("scout", f"Sort the shelf {i}", "needs_input", f"Which shelf should I sort first, number {i}, or one of the others in the shed?")
    ids = [propose_run(f"Print the garden signs in size {i}") for i in range(3)]
    app = App(browser, "/account", wait=False, **TALL)
    page = app.page
    held = []
    page.route("**/api/bots/stream", lambda route: held.append(route), times=1)
    page.goto(base + ROOT, wait_until="domcontentloaded")
    page.evaluate("window.samePage = true")
    asks = page.locator("[data-needs] li[data-need]")
    need = lambda i: page.locator(f"li[data-need-id='{i}']")
    more = page.locator("[data-needs-more]")
    press = lambda button: (app.rested(), button.tap())
    expect(page.locator("[data-needs-count]")).to_have_text("7")
    expect(asks).to_have_count(3)
    expect(more).to_have_text("Show 4 more")
    # The address arrives on the stream. Loading the app must leave the next row in place.
    eventually(lambda: len(held) > 0, "the page asked for the roster", page=page)
    before = asks.nth(1).bounding_box()["y"]
    held[0].continue_()
    # Check the first screen before scrolling to any later, lazy-loaded card.
    expect(asks.first.frame_locator("iframe.mcp-app-frame").frame_locator("iframe.embed-frame").locator("[data-action=approve]")).to_be_visible()
    measure = lambda: page.evaluate("""() => { const at = e => { const r = e.getBoundingClientRect(); return [Math.round(r.top), Math.round(r.bottom)]; };
        const bots = [document.querySelector('[data-hero]'), ...document.querySelectorAll('[data-roster] li[data-bot]')].filter(e => e && e.offsetParent && e.getBoundingClientRect().height);
        return {height: innerHeight, scrolled: document.querySelector('[data-roster] nav').scrollTop, rows: [...document.querySelectorAll('[data-needs] li[data-need]')].map(at), more: at(document.querySelector('[data-needs-more]')), bots: bots.slice(0, 2).map(at),
            targets: [...document.querySelectorAll('[data-needs] li button:not([data-expand]), [data-needs] li a[data-review], [data-needs] li a[data-answer-run], [data-needs-more]')].map(e => Math.round(e.getBoundingClientRect().height * 10) / 10)}; }""")
    seen = measure()
    check(abs(seen["rows"][1][0] - before) <= 1, f"loading the first request moved the second from {before} to {seen['rows'][1][0]}")
    print("7 rows at 412x915:", json.dumps(seen))
    check(seen["height"] == 915 and seen["scrolled"] == 0 and seen["rows"][0][1] <= 915, f"first request is not on the first screen: {seen}")
    check(min(seen["targets"]) >= 44, f"touch targets: {seen['targets']}")
    check(page.evaluate(FITS), "the page is wider than the screen")
    if OUT:
        page.screenshot(path=f"{OUT}/needs-7rows.png")

    # opened, it stays open through what the stream brings and while a chat or a search is in front
    more.tap()
    expect(asks).to_have_count(7)
    small = measure()["targets"]
    check(min(small) >= 44, f"touch targets of all the rows: {small}")
    ids.append(propose_run("Print the garden signs in size 3"))
    expect(asks).to_have_count(8, timeout=5000)
    page.get_by_role("searchbox", name="Search bots").fill("scout")
    expect(asks).to_have_count(0)
    page.get_by_role("searchbox", name="Search bots").fill("")
    expect(asks).to_have_count(8)
    more.tap()
    expect(asks).to_have_count(3)
    expect(more).to_have_text("Show 5 more")

    # a row open for reading stays, and open, when newer ones arrive above it
    big = propose_run("Print the big garden signs", prompt="Paint every sign green. " * 40)
    expect(need(big)).to_be_visible(timeout=5000)
    press(review_app(need(big)).locator("[data-action=whole]"))
    expect(review_app(need(big)).locator("[data-whole].expanded")).to_be_visible()
    newer = [propose_run(f"Fold the garden signs {i}") for i in range(4)]
    expect(more).to_have_text("Show 9 more", timeout=5000)
    expect(asks).to_have_count(4)
    expect(review_app(need(big)).locator("[data-whole].expanded")).to_be_visible()
    # closed, it is not taken away either, until the reader folds the list
    press(review_app(need(big)).locator("[data-action=whole]"))
    expect(review_app(need(big)).locator("[data-whole].expanded")).to_have_count(0)
    expect(need(big)).to_be_visible()
    more.tap()
    more.tap()
    expect(asks).to_have_count(3)

    # nor one whose button was just pressed, while the server has yet to answer, or when it refuses
    held = []
    page.route("**/embed/form/workflow-proposals/*/approve", lambda route: held.append(route))
    press(decision_panel(need(newer[1])).get_by_role("button", name="Approve"))
    app.until(lambda: len(held) == 1, "the approval was sent")
    for i in range(4, 8):
        propose_run(f"Fold the garden signs {i}")
    expect(page.locator("[data-needs-count]")).to_have_text("17", timeout=5000)
    expect(need(newer[1])).to_be_visible()
    expect(asks).to_have_count(4)
    # The request changes while the approval is on its way: the server's own conflict document
    # comes back, nothing is decided, and the panel is drawn again for the new version.
    req = held[0].request
    check("revision=1" in req.post_data, "the panel did not name the revision")
    with page.expect_response(lambda r: r.url == req.url and r.request.method == "POST") as reply:
        control("sql", q=f"UPDATE workflow_proposals SET revision = 2 WHERE id = '{newer[1]}'")
        held[0].continue_()
    check(reply.value.status == 409, f"the stale version was answered {reply.value.status}")
    check(sql(f"SELECT status FROM workflow_proposals WHERE id = '{newer[1]}'") == [["pending"]], "the stale version was decided")
    redrawn = decision_panel(need(newer[1]))
    try:
        expect(redrawn.get_by_role("button", name="Approve")).to_be_enabled()
    except AssertionError:
        print("After conflict:", review_app(need(newer[1])).locator(".embed-slot").evaluate(
            "e => [e.className, e.textContent, e.querySelector('iframe')?.className]"))
        print("Panel states:", [f.locator("#embed").get_attribute("data-state") for f in page.frames if f.locator("#embed").count()])
        raise
    expect(redrawn.locator("#approve-form input[name=revision]")).to_have_value("2")
    expect(need(newer[1])).to_be_visible()
    page.unroute("**/embed/form/workflow-proposals/*/approve")
    app.done()


def needs_cut(browser):
    """The same panel handles long and short requests across rotations, with and without advice."""
    settle_all()
    control("sql", q="UPDATE bot_goals SET status = 'canceled' WHERE status NOT IN ('completed', 'canceled')")
    long_plain = propose_run(
        "Run the full release checklist across every repository and verify all deployment gates pass before tagging the candidate release",
    )
    short_plain = propose_run("Restart worker")
    long_advised = propose_run(
        "Audit every standing permission across the staging cluster and rotate any expiring service credentials before the weekly freeze",
    )
    short_advised = propose_run("Water beds")
    # Attach primary-bot advice to long_advised and short_advised via workflow_prefill_entries.
    control("sql", q=f"""
        INSERT INTO workflow_prefill_entries (account_id, proposal_id, target_kind, recommendation, note, created_by, revision, bot_id, status, created_at, updated_at)
        SELECT p.account_id, p.id, 'proposal', 'approve', 'Routine check; all tests green.', 'bot:chief', p.revision, b.id, 'pending', now(), now()
        FROM workflow_proposals p
        JOIN bots b ON b.account_id = p.account_id AND b.slug = 'chief'
        WHERE p.id IN ('{long_advised}'::uuid, '{short_advised}'::uuid)
    """)

    app = App(browser, **TALL)
    page = app.page
    need = lambda i: page.locator(f"li[data-need-id='{i}']")
    # Show all 4 rows so both advised and unadvised clipped/fitting pairs are visible together.
    expect(page.locator("[data-needs-more]")).to_be_visible()
    page.locator("[data-needs-more]").tap()
    expect(page.locator("[data-needs] li[data-need]")).to_have_count(4)

    for width, height in [(412, 915), (915, 412), (412, 915)]:
        page.set_viewport_size({"width": width, "height": height})
        # These rows load as they come into view. Read from the top so each
        # earlier frame has its measured height before locating the next.
        for pid in (short_advised, long_advised, short_plain, long_plain):
            row = need(pid)
            panel = decision_panel(row)
            expect(panel.locator("[data-action=approve]")).to_be_visible()
            expect(panel.locator("[data-action=reject]")).to_be_visible()
            expect(row.locator("[data-approve], [data-look]")).to_have_count(0)
        for pid in (long_advised, short_advised):
            expect(review_app(need(pid)).locator("[data-advice]")).to_contain_text("Approve.")
    app.done()


def _needs(browser, screens):
    """The Needs you list: a row for each ask, on at most 3 lines, settled there in a tap or two; it follows what happens elsewhere."""
    settle_all()
    for n, screen in screens:
        app = App(browser, **screen)
        page = app.page
        asks = page.locator("[data-needs] li[data-need]")
        need = lambda i: page.locator(f"li[data-need-id='{i}']")
        press = lambda button: (button.scroll_into_view_if_needed(), app.rested(), button.tap() if screen else button.click())  # a tap just after the rows moved, or were scrolled, is not taken
        expect(page.locator("[data-needs-none]")).to_have_text("Nothing needs you")
        expect(asks).to_have_count(0)

        # each kind of ask shows by itself within 5 seconds, though nothing tells the page
        began = time.time()
        plain = propose_run(f"Print {n}")
        expect(need(plain)).to_be_visible(timeout=5000)
        expect(page.locator("[data-needs-more]")).to_have_count(0)
        check(time.time() - began < 5, f"a new ask took {time.time() - began:.1f} s to show")
        secret = propose_run(f"Post the garden signs {n}", '[{"name":"EXAMPLE_TOKEN"}]')
        add_goal("scout", f"Water the beds {n}", "active")
        goal, side = add_goal("scout", f"Plan the beds {n}", "needs_input", "Which **bed** should I plant first, and should I keep the old labels? " + "The north one gets the sun and the south one the rain. " * 6)
        control("sql", q=f"""INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, bot_id)
            SELECT account_id, 'host-1', 'bot:scout', 'Answer the made-up runs {n}', 'all', ARRAY['approve', 'input'], 604800, 'x{n}', now() + interval '1 day', id FROM bots WHERE slug = 'scout'""")
        wide = sql(f"SELECT id::text FROM agent_approval_tokens WHERE reason = 'Answer the made-up runs {n}'")[0][0]
        control("sql", q=f"""INSERT INTO workflow_runs (account_id, workflow_id, version, host, orchestrator_id, title, task_summary, input, status, note, created_at, updated_at)
            SELECT account_id, id, 1, 'host-1', 'bot-agent-1', 'x', CASE WHEN o THEN 'Old job {n} ' || i ELSE 'Paint the shed {n}' END, 'in', 'waiting', 'Green or blue?', now() - interval '20 days',
                now() - CASE WHEN o THEN interval '8 days' ELSE interval '3 hours' END FROM workflows, (SELECT i, i <= 6 AS o FROM generate_series(1, 7) i) x WHERE name = 'Task from Intelligence'""")
        run = sql(f"SELECT id::text FROM workflow_runs WHERE task_summary = 'Paint the shed {n}'")[0][0]
        control("sql", q=f"INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text) SELECT id, account_id, updated_at, 'ask', 0, note FROM workflow_runs WHERE id = '{run}'")
        api("POST", "/api/bots/chief/messages", {"text": f"Order the seeds {n}"})
        failed = sql(f"SELECT turn_id::text FROM bot_messages WHERE body = 'Order the seeds {n}'")[0][0]
        control("sql", q=f"UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = 'its computer went away', finished_at = now() WHERE id = '{failed}'")
        prompt = f"Print the big garden signs {n}.\n\n" + "\n".join(f"{i}. Then paint sign number {i} green." for i in range(1, 41)) + "\nLast, tidy the shed."
        big = propose_run(f"Print the big garden signs {n}", prompt=prompt)
        reason = "I would like to answer what this run asks while you garden. " * 5 + "That is all."
        control("sql", q=f"""INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, bot_id)
            SELECT account_id, 'host-1', 'bot:scout', '{reason}', 'run', '{run}', ARRAY['input'], 7200, 'y{n}', now() + interval '1 day', id FROM bots WHERE slug = 'scout'""")
        narrow = sql(f"SELECT id::text FROM agent_approval_tokens WHERE claim_hash = 'y{n}'")[0][0]
        expect(page.locator("[data-needs-count]")).to_have_text("8", timeout=5000)

        # the 3 newest show; one line opens the rest, the old ones last, and closes them again
        more = page.locator("[data-needs-more]")
        expect(asks).to_have_count(3)
        expect(more).to_have_text("Show 5 more")
        expect(page.locator("[data-needs-older]")).to_have_count(0)
        more.click()
        expect(more).to_have_text("Show fewer")
        expect(asks).to_have_count(8 + 6)
        more.click()
        expect(asks).to_have_count(3)
        more.click()
        for i in [secret, goal, wide, run, failed, big, narrow]:
            expect(need(i)).to_be_visible(timeout=5000)
        expect(asks).to_have_count(8 + 6)  # the six old runs are folded
        expect(page.locator("[data-needs-count]")).to_have_text("8")

        # the menu's badge and its title follow the list
        badge = page.locator("#nav-sw-bots")
        def badge_says(count, title):
            expect(badge).to_have_text(count, timeout=5000)
            expect(badge).to_have_attribute("title", title, timeout=5000)
        badge_says("8", "8 things need you")
        first_label = page.locator("#bots-unread").evaluate("e => e.parentElement.getAttribute('aria-label')")
        check(first_label == "Bots, 8 need you", f"the menu says {first_label}")

        # who, what and how long, on at most 3 lines, and nothing wider than the screen
        expect(need(run).locator("[data-ask]")).to_have_text(f"Paint the shed {n}: Green or blue?")
        expect(need(run).locator("time")).to_have_text("3h")
        expect(need(goal).locator("[data-asker]")).to_have_text("Scout")
        tall = page.evaluate("""() => [...document.querySelectorAll('[data-needs] > ul [data-need]')].flatMap(row => {
            if (row.querySelector("iframe")) return [];
            const lines = s => { const e = row.querySelector(s); return Math.round(e.getBoundingClientRect().height / parseFloat(getComputedStyle(e).lineHeight)); };
            const n = lines('[data-asker]') + lines('[data-ask]');
            return n > 3 ? [row.innerText + ' ' + n] : []; })""")
        check(not tall, f"rows over 3 lines: {tall}")
        check(page.evaluate(FITS), "the page is wider than the screen")

        # Secrets and broad permissions are reviewed inside the app.
        for i, url in [(secret, f"/workflow-proposals/{secret}"), (wide, f"/agent-tokens#token-{wide}")]:
            need(i).scroll_into_view_if_needed()
            expect(need(i).locator("[data-approve]")).to_have_count(0)
            expect(review_app(need(i)).locator(".card-summary")).to_be_visible()
        # a plain question on a waiting run opens in place, Cancel and header collapse close it even with a draft,
        # and it keeps its typed draft across waiting -> running -> waiting (new ask) before answering in the row
        press(need(run).locator("[data-answer-run]"))
        expect(need(run).locator("[data-whole-text]")).to_have_text("Green or blue?")
        expect(need(run).locator("[data-page]")).to_have_attribute("href", f"/workflow-runs/{run}")
        need(run).locator("[data-answer-input]").fill("Green")
        # Cancel closes the row and keeps it closed even with a non-empty draft
        need(run).get_by_role("button", name="Cancel").click()
        expect(need(run).locator("[data-whole]")).to_have_count(0)
        expect(need(run).locator("[data-answer-run]")).to_be_visible()
        # Reopening restores the draft, and collapsing via header also closes and keeps it closed
        press(need(run).locator("[data-answer-run]"))
        expect(need(run).locator("[data-answer-input]")).to_have_value("Green")
        need(run).locator("[data-expand]").click()
        expect(need(run).locator("[data-whole]")).to_have_count(0)
        press(need(run).locator("[data-answer-run]"))
        expect(need(run).locator("[data-answer-input]")).to_have_value("Green")
        # run goes running (row leaves Needs you), then asks a new question: draft is preserved with stale notice
        control("sql", q=f"UPDATE workflow_runs SET status = 'running', note = '', updated_at = now() WHERE id = '{run}'")
        expect(need(run)).to_have_count(0, timeout=6000)
        control("sql", q=f"INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text) SELECT id, account_id, now(), 'ask', 0, 'Sage or slate?' FROM workflow_runs WHERE id = '{run}'")
        control("sql", q=f"UPDATE workflow_runs SET status = 'waiting', note = 'Sage or slate?', updated_at = now() WHERE id = '{run}'")
        expect(need(run).locator("[data-whole-text]")).to_have_text("Sage or slate?", timeout=6000)
        expect(need(run).locator("[data-answer-input]")).to_have_value("Green")
        expect(need(run).locator("[data-stale-ask]")).to_have_text("This question was answered. Here is the new one.")
        press(need(run).locator("[data-send-answer]"))
        expect(need(run)).to_have_count(0)
        check(sql(f"SELECT status FROM workflow_runs WHERE id = '{run}'") != [["waiting"]], "the run was not answered")

        # A waiting request in the list uses the same panel as in chat.
        for i, words in [(narrow, reason), (big, prompt)]:
            row = need(i)
            row.scroll_into_view_if_needed()
            expect(row.locator("[data-approve], [data-not-now]")).to_have_count(0)
            expect(decision_panel(row).locator("[data-action=approve]")).to_be_visible()
            app_card = review_app(row)
            expect(app_card.locator("[data-whole]")).to_contain_text(words)
            check(page.evaluate(FITS), "an open row is wider than the screen")
        press(review_app(need(big)).locator("[data-action=whole]"))
        box = review_app(need(big)).locator("[data-whole]")
        check(box.evaluate("e => e.scrollHeight > e.clientHeight"), "a long prompt does not scroll inside its row")
        if OUT:
            need(big).screenshot(path=f"{OUT}/needs-open-{'phone' if screen else 'desktop'}.png")
        # news of others does not close it
        control("sql", q=f"UPDATE agent_approval_tokens SET status = 'denied', decided_at = now() WHERE id = '{narrow}'")
        expect(need(narrow)).to_have_count(0, timeout=5000)
        press(decision_panel(need(big)).locator("[data-action=approve]"))
        expect(need(big)).to_have_count(0)
        check(sql(f"SELECT status FROM workflow_proposals WHERE id = '{big}'") == [["applied"]], "the run was not started")
        control("sql", q="UPDATE workflow_runs SET status = 'canceled' WHERE title <> 'x'")
        badge_says("5", "5 things need you")  # run answered inline, narrow settled elsewhere, big approved here

        # the old ones are one line until opened
        older = page.locator("[data-needs-older]")
        expect(older.locator("summary")).to_have_text("6 older requests")
        expect(older.locator("li").first).to_be_hidden()
        older.locator("summary").click()
        expect(older.locator("li").first).to_be_visible()
        older.locator("summary").click()

        # one tap settles a plain ask, and the server has the decision
        if OUT:
            page.screenshot(path=f"{OUT}/needs-{'phone' if screen else 'desktop'}.png")
        need(plain).scroll_into_view_if_needed()
        if n == 0:
            press(decision_panel(need(plain)).get_by_role("button", name="Not now"))
            want = "rejected"
        else:
            press(decision_panel(need(plain)).get_by_role("button", name="Approve"))
            want = "applied"
        expect(need(plain)).to_have_count(0)
        check(sql(f"SELECT status FROM workflow_proposals WHERE id = '{plain}'") == [[want]], f"the proposal is not {want}")

        # Never mind takes a failed message off for good
        press(need(failed).get_by_role("button", name="Never mind"))
        expect(need(failed)).to_have_count(0)
        check(sql(f"SELECT dismissed_at IS NOT NULL FROM bot_turns WHERE id = '{failed}'") == [[True]], "Never mind is not kept on the server")

        # Retry has the bot take the message on again
        api("POST", "/api/bots/chief/messages", {"text": f"Order the bulbs {n}"})
        failed = sql(f"SELECT turn_id::text FROM bot_messages WHERE body = 'Order the bulbs {n}'")[0][0]
        control("sql", q=f"UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = 'its computer went away', finished_at = now() WHERE id = '{failed}'")
        expect(need(failed)).to_be_visible(timeout=5000)
        press(need(failed).get_by_role("button", name="Retry"))
        expect(need(failed)).to_have_count(0)
        check(sql(f"SELECT status FROM bot_turns WHERE retry_of_turn_id = '{failed}'") == [["queued"]], "the message is not tried again")

        # Answer goes to the goal's chat, its box ready; answered, its row goes
        press(need(goal).get_by_role("button", name="Answer"))
        expect(app.chat).to_have_attribute("data-pane", side)
        expect(app.box).to_be_focused()
        control("posts", refuse=1)
        page.keyboard.type(f"The north one {n}")
        app.chat.get_by_role("button", name="Send").click()
        expect(app.row(f"The north one {n}").locator("[data-out=failed]")).to_be_visible()

        # that answer was not sent: it is a row too, sent again from there
        if screen:
            app.chat.get_by_role("button", name="Back to Bots").tap()
        unsent = page.locator("li[data-need=unsent]")
        expect(unsent.locator("[data-asker]")).to_have_text("To Scout")
        expect(unsent.locator("[data-ask]")).to_have_text(f"Not sent: “The north one {n}”")
        control("posts")
        press(unsent.get_by_role("button", name="Retry"))
        expect(unsent).to_have_count(0)
        expect(need(goal)).to_have_count(0)
        eventually(lambda: sql(f"SELECT count(*) FROM bot_messages WHERE body = 'The north one {n}'") == [["1"]] or sql(f"SELECT count(*) FROM bot_messages WHERE body = 'The north one {n}'") == [[1]], "the answer was sent once")

        # what is settled elsewhere goes within 5 seconds, down to nothing
        began = time.time()
        control("sql", q=f"UPDATE workflow_proposals SET status = 'rejected', decided_at = now() WHERE id = '{secret}'")
        expect(need(secret)).to_have_count(0, timeout=5000)
        check(time.time() - began < 5, f"a settled ask took {time.time() - began:.1f} s to go")
        control("sql", q=f"UPDATE agent_approval_tokens SET status = 'denied', decided_at = now() WHERE id = '{wide}'")
        control("sql", q=f"UPDATE workflow_runs SET status = 'canceled' WHERE id = '{run}'")
        expect(page.locator("[data-needs] h2")).to_have_text("Nothing new needs you")
        unread = lambda: sql("SELECT count(*) FROM bot_status WHERE deleted_at IS NULL AND unread_count > 0")[0][0]
        main = main_thread("scout")
        control("say", thread=main, text=f"Said while nothing waits {n}")
        check(int(unread()) > 0, "no bot has unread messages")
        badge_says(str(unread()), f"{unread()} {'bot' if int(unread()) == 1 else 'bots'} with unread messages")
        for slug in [r[0] for r in sql("SELECT slug FROM bot_status WHERE deleted_at IS NULL AND unread_count > 0")]:
            api("POST", f"/api/bots/{slug}/read", {})
        expect(badge).to_be_hidden(timeout=5000)
        control("sql", q="UPDATE workflow_runs SET status = 'canceled' WHERE status = 'waiting'")
        expect(page.locator("[data-needs-none]")).to_have_text("Nothing needs you")
        control("sql", q=f"UPDATE bot_goals SET status = 'canceled' WHERE status NOT IN ('completed', 'canceled')")
        app.done()


def needs(browser):
    _needs(browser, [(0, TALL), (1, {})])


def needs_phone(browser):
    _needs(browser, [(0, TALL)])


def needs_desktop(browser):
    _needs(browser, [(1, {})])


def offline(browser):
    """Phone-sized (412x915) end-to-end test of offline outbox auto-retry, refusals, 12h expiry,
    persisted attachments, Needs you filtering, and offline cached app opening."""
    phone = {"viewport": {"width": 412, "height": 915}, "has_touch": True, "is_mobile": True}
    app = App(browser, f"{ROOT}/chief", **phone)
    expect(app.row("Question 40").or_(app.row("Answer 40"))).to_have_count(1)
    # Wait for SW registration & install so offline shell assets are cached.
    app.page.evaluate("() => navigator.serviceWorker?.ready")
    eventually(lambda: app.page.evaluate("() => caches.match('/bots-shell').then(Boolean)"), "shell assets cached")

    # 1. Offline send: two messages show "Will send when you're back online", stay out of Needs you,
    # and auto-send in order, exactly once, within 10s even while viewing another chat.
    app.ctx.set_offline(True)
    app.box.fill("First offline note")
    app.box.press("Control+Enter")
    app.box.fill("Second offline note")
    app.box.press("Control+Enter")
    for text in ["First offline note", "Second offline note"]:
        expect(app.row(text).locator("[data-out=waiting]")).to_contain_text("Will send when you're back online")

    # Go to roster: waiting messages must NOT appear in Needs you.
    app.chat.get_by_role("button", name="Back to Bots").click()
    expect(app.page.locator("li[data-need=unsent]")).to_have_count(0)

    # Open another chat (Scout) while still offline, then reconnect.
    app.open("scout")
    expect(app.chat.locator("h1")).to_have_text("Scout")
    began = time.time()
    app.ctx.set_offline(False)

    def both_in_order():
        rows = sql("SELECT id, body FROM bot_messages WHERE body IN ('First offline note', 'Second offline note') ORDER BY id")
        return rows if len(rows) == 2 else None

    rows = eventually(both_in_order, "offline messages auto-sent while in another chat", seconds=10)
    check(time.time() - began < 10, f"auto-send took {time.time() - began:.1f}s")
    check([r[1] for r in rows] == ["First offline note", "Second offline note"], f"wrong order: {rows}")

    # 2. Server restarting (503) is retried automatically within 10s.
    app.chat.get_by_role("button", name="Back to Bots").click()
    app.page.locator("[data-hero] a").click()
    control("posts", unavailable=1)
    app.box.fill("Sent during restart")
    app.box.press("Control+Enter")
    restart_row = app.row("Sent during restart")
    expect(restart_row.locator("[data-out=waiting]")).to_contain_text("Will send when you're back online")
    expect(restart_row).to_have_attribute("data-kind", "message", timeout=10000)
    check(int(sql("SELECT count(*) FROM bot_messages WHERE body = 'Sent during restart'")[0][0]) == 1, "restart message sent more than once")

    # 3. Server-refused (400) is NOT auto-retried, shows Retry/Edit/Discard, and appears in Needs you.
    control("posts", refuse=1)
    app.box.fill("Refused message")
    app.box.press("Control+Enter")
    refused = app.row("Refused message")
    expect(refused.locator("[data-out=failed]")).to_contain_text("Not sent.")
    expect(refused.get_by_role("button", name="Retry")).to_be_visible()
    expect(refused.get_by_role("button", name="Edit")).to_be_visible()
    expect(refused.get_by_role("button", name="Discard")).to_be_visible()
    app.chat.get_by_role("button", name="Back to Bots").click()
    expect(app.page.locator("li[data-need=unsent]")).to_have_count(1)
    app.page.locator("[data-hero] a").click()
    refused.get_by_role("button", name="Discard").click()
    expect(refused).to_have_count(0)
    control("posts")

    # 4. Attached file persists across reload while offline and sends with the message once online.
    app.ctx.set_offline(True)
    app.chat.locator("input[type=file]").set_input_files([{"name": "lift.txt", "mimeType": "text/plain", "buffer": b"chairlift memo"}])
    app.box.fill("With attachment offline")
    app.box.press("Control+Enter")
    att_row = app.row("With attachment offline")
    expect(att_row.locator("[data-out=waiting]")).to_contain_text("Will send when you're back online")
    app.ctx.set_offline(False)
    offline_page = app.page.reload()
    assert offline_page.headers.get("x-frame-options") == "SAMEORIGIN"
    assert "frame-ancestors 'self'" in offline_page.headers.get("content-security-policy", "")
    assert "frame-src 'self'" in app.page.locator('meta[http-equiv="Content-Security-Policy"]').get_attribute("content")
    app.page.evaluate("window.samePage = true")
    expect(app.row("With attachment offline")).to_have_attribute("data-kind", "message", timeout=10000)
    expect(app.row("With attachment offline").get_by_role("button", name="lift.txt")).to_be_visible()

    # 5. Message older than 12 hours is NOT auto-sent on reload; it asks first and appears in Needs you.
    chief_id = sql("SELECT id::text FROM bots WHERE slug = 'chief'")[0][0]
    chief_th = main_thread("chief")
    app.page.evaluate("""([botId, threadId]) => {
        const old = new Date(Date.now() - 13 * 3600 * 1000).toISOString();
        const tabKey = Object.keys(localStorage).find(k => k.startsWith('bots-next:out:'))?.split(':')[2] || 'stale-tab';
        localStorage.setItem('bots-next:out:' + tabKey + ':old-msg-1', JSON.stringify({
            clientId: 'old-msg-1', botId, threadId, text: 'Yesterday reminder', body: 'Yesterday reminder',
            files: [], status: 'waiting', error: '', createdAt: old, serverId: 0
        }));
    }""", [chief_id, chief_th])
    app.page.reload()
    app.page.evaluate("window.samePage = true")
    old_row = app.row("Yesterday reminder")
    expect(old_row.locator("[data-out=failed]")).to_contain_text("Older than 12 hours")
    expect(old_row.get_by_role("button", name="Retry")).to_be_visible()
    check(int(sql("SELECT count(*) FROM bot_messages WHERE body = 'Yesterday reminder'")[0][0]) == 0, "12h+ message was auto-sent")
    old_row.get_by_role("button", name="Discard").click()

    # 6. Offline app open: opening /bots offline shows cached bot list and last-read chat within 1s,
    # marked "Offline. Last updated ...", nothing looks live, and sign-out deletes the cached copy.
    app.ctx.set_offline(True)
    p2 = app.ctx.new_page()
    t0 = time.time()
    p2.goto(base + ROOT, wait_until="domcontentloaded")
    banner = p2.locator("[data-roster] [data-offline-banner]")
    expect(banner).to_be_visible(timeout=2000)
    elapsed_s = time.time() - t0
    check(elapsed_s < 2.0, f"offline open took {elapsed_s:.2f}s")
    expect(banner).to_contain_text("Offline. Last updated ")
    expect(p2.locator("[data-roster] li[data-bot=scout]")).to_be_visible()
    expect(p2.locator("[data-roster] button[aria-label='New bot']")).to_be_disabled()
    # Open Chief's cached chat offline
    p2.locator("[data-hero] a").click()
    chat_banner = p2.locator("section[data-shown] [data-offline-banner]")
    expect(chat_banner).to_contain_text("Offline. Last updated ")
    expect(p2.locator("section[data-shown] article").filter(has_text="Answer 40")).to_have_count(1)
    expect(p2.locator("section[data-shown] button[aria-label='New chat']")).to_be_disabled()
    expect(p2.locator("section[data-shown] button[aria-label='Bot settings']")).to_be_disabled()
    check(p2.locator("section[data-shown] .breathe").count() == 0, "live breathing indicator shown offline")
    p2.close()

    # Sign out via /account deletes cached copy & shell cache.
    app.ctx.set_offline(False)
    p3 = app.ctx.new_page()
    p3.goto(base + "/account", wait_until="domcontentloaded")
    p3.locator("#sign-out").click()
    p3.wait_for_url("**/login**")
    leftover = p3.evaluate("() => Object.keys(localStorage).filter(k => k.startsWith('bots-next:cache:'))")
    check(leftover == [], f"cache keys left after sign-out: {leftover}")
    shell_left = p3.evaluate("() => caches.match('/bots-shell').then(Boolean)")
    check(not shell_left, "bots shell asset left after sign-out")
    app.ctx.set_offline(True)
    p3.goto(base + ROOT, wait_until="domcontentloaded")
    check("could not reach the server" in p3.content(), "signed-out offline page did not fall back to plain offline message")
    p3.close()
    app.done()


SMALL_PHONE = {"viewport": {"width": 390, "height": 844}, "has_touch": True, "is_mobile": True, "device_scale_factor": 2}


def shoot(app, name):
    if OUT:
        app.still()
        app.page.screenshot(path=f"{OUT}/{name}.png")


def instant(browser):
    """A chat read before opens from this device's copy at once, on a connection whose stream is slow, and is replaced in place."""
    chief = main_thread("chief")
    api("POST", "/api/bots/chief/read")
    app = App(browser, f"{ROOT}/chief", **SMALL_PHONE)
    expect(app.row("Answer 40.")).to_have_count(1)
    expect(app.chat.locator("[data-status]")).not_to_have_text("Updating…")
    status = lambda: app.chat.locator("[data-status]")
    unread = lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'chief'")[0][0]
    reads, held, slow = [], [], [False]
    app.page.on("request", lambda r: reads.append(r.url) if r.url.endswith("/read") else None)
    app.page.route(re.compile(r"/api/bots/[^/]+/stream\?"), lambda route: held.append(route) if slow[0] else route.continue_())

    def visit(before=None):
        """Open the app anew at its list, then the chat, whose stream does not answer yet; ms until its words show."""
        slow[0] = False
        app.page.goto(base + ROOT)  # which saves what was read
        app.page.evaluate("window.samePage = true")
        expect(app.page.locator("[data-hero] a")).to_be_visible()
        if before:
            before()
        reads.clear()
        slow[0] = True
        control("lag", ms=3000)
        got, own = processor(app, lambda: app.page.evaluate("""() => new Promise(done => {
            const at = performance.now();
            let loading = false;
            document.querySelector('[data-hero] a').click();
            const look = () => {
                const el = document.querySelector('section[data-shown]');
                loading ||= Boolean(el?.textContent.includes('Loading…'));
                if (el?.querySelector('article')) done({ ms: performance.now() - at, loading });
                else if (performance.now() - at > 5000) done({ ms: 5000, loading });
                else requestAnimationFrame(look);
            };
            look();
        })"""))
        got["at once"] = at_once(app, "a saved copy", got["ms"], own, got["loading"], 3000)
        control("lag", ms=0)
        return got

    def release():
        app.until(lambda: held, "the stream was asked for")
        slow[0] = False
        for route in held:
            route.continue_()
        held.clear()
        expect(app.chat.locator("[data-updating]")).to_have_count(0)

    got = visit(lambda: control("say", thread=chief, text="Said while away"))
    check(got["at once"] and not got["loading"], f"the saved copy: {got}")
    print("saved copy shown in", got)
    expect(status()).to_have_text("Updating…")
    expect(app.row("Answer 40.")).to_be_visible()
    expect(app.row("Said while away")).to_have_count(0)
    shoot(app, "instant-updating")
    # the box works, and what is sent goes out; nothing counts as read
    app.box.fill("Sent before it caught up")
    app.chat.get_by_role("button", name="Send").tap()
    expect(app.row("Sent before it caught up")).to_have_count(1)
    eventually(lambda: int(sql("SELECT count(*) FROM bot_messages WHERE body = 'Sent before it caught up'")[0][0]) == 1, "sent")
    app.page.evaluate("window.dispatchEvent(new Event('focus'))")
    app.page.wait_for_timeout(4000)  # nothing may happen: past the 3 s after which the app looks for what it sent (engine.ts, ECHO_MS)
    expect(status()).to_have_text("Updating…")
    mine = [r.request.url for r in held if f"thread={chief}" in r.request.url]
    check(len(mine) == 1, f"the stream was asked for {len(mine)} times")
    check(not reads and unread() == 1, f"read from a saved copy: {reads}, {unread()} unread")
    release()
    expect(app.row("Said while away")).to_have_count(1)
    expect(app.row("Sent before it caught up")).to_have_count(1)
    expect(app.row("Sent before it caught up")).to_have_attribute("data-kind", "message")
    ids = app.page.evaluate("() => [...document.querySelectorAll('section[data-shown] article[data-message-id]')].map(a => a.dataset.messageId)")
    check(len(ids) == len(set(ids)), f"shown twice: {ids}")
    eventually(lambda: unread() == 0, "read once it caught up")

    # a reader who scrolled up in the copy is not moved
    visit(lambda: control("say", thread=chief, text="Said while scrolled"))
    app.still()
    app.scroller("b => { b.scrollTop -= 900 }")
    app.still()
    was = app.page.evaluate(AT)
    release()
    expect(app.row("Said while scrolled")).to_have_count(1)
    app.live()
    now = app.page.evaluate(AT)
    check(now[0] == was[0] and abs(now[1] - was[1]) <= 1, f"catching up moved {was} to {now}")

    # a copy saved by an older version, without what later ones save, opens all the same
    older = """() => {
        const at = 'bots-next:cache:', meta = JSON.parse(localStorage.getItem(at + 'meta'));
        localStorage.setItem(at + 'meta', JSON.stringify({ accountId: meta.accountId, roster: meta.roster.map(b => ({ id: b.id, slug: b.slug })), threads: meta.threads.map(t => ({ threadId: t.threadId, botId: t.botId })) }));
        for (const t of meta.threads) {
            const { messages } = JSON.parse(localStorage.getItem(at + 'thread:' + t.threadId));
            localStorage.setItem(at + 'thread:' + t.threadId, JSON.stringify({ ready: true, messages: messages.map(m => ({ id: m.id, threadId: m.threadId, role: m.role, html: m.html, createdAt: m.createdAt })) }));
        }
    }"""
    got = visit(lambda: app.page.evaluate(older))
    check(got["at once"] and not got["loading"], f"the older copy: {got}")
    expect(status()).to_have_text("Updating…")
    expect(app.row("Answer 40.")).to_have_count(1)
    release()
    expect(app.row("Answer 40.")).to_have_count(1)
    expect(app.page.locator("[data-broken]")).to_have_count(0)
    app.done()


def saved_cards(browser):
    """In a chat shown from its saved copy no approval card and no Stop works until the live chat is here; a card answered meanwhile never does."""
    chief = main_thread("chief")
    add(chief, "bot", "bot", "seed", "Two requests wait for you")
    for reason in ["Open request", "Request answered meanwhile"]:
        control("sql", q=f"""WITH t AS (INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
                SELECT account_id, 'host-1', 'ag-1', '{reason}', 'all', '', ARRAY['approve'], 3600, 'claim-{reason}', now() + interval '1 hour', now() FROM bot_threads WHERE id = '{chief}' RETURNING *),
            m AS (SELECT * FROM bot_messages WHERE thread_id = '{chief}' AND body = 'Two requests wait for you')
            INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
            SELECT m.account_id, m.bot_id, m.thread_id, m.id, 'intelligence', 'ui://intelligence/review', 'show_agent_token', jsonb_build_object('id', t.id, 'agentTokenURL', '{base}/agent-tokens#token-' || t.id) FROM m, t""")
    token = lambda reason: sql(f"SELECT id::text, status FROM agent_approval_tokens WHERE reason = '{reason}'")[0]
    open_id, answered_id = token("Open request")[0], token("Request answered meanwhile")[0]
    api("POST", "/api/bots/chief/messages", {"text": "Work on the example notes"})
    turn = control("start", thread=chief)
    control("tool", turn=turn, text="go test ./...", status="running")
    turn_status = lambda: sql(f"SELECT status FROM bot_turns WHERE id = '{turn}'")[0][0]

    app = App(browser, f"{ROOT}/chief", **SMALL_PHONE)
    cards = app.chat.locator("iframe.mcp-app-frame")
    inside = lambda n: app.chat.frame_locator("iframe.mcp-app-frame").nth(n)
    approve = lambda n: inside(n).frame_locator("iframe.embed-frame").get_by_role("button", name="Approve")
    stop = app.chat.get_by_role("button", name="Stop")
    # live, both can be used: so the copy that is saved has them open, with the turn at work
    expect(cards).to_have_count(2)
    here, gone = order = [0, 1]  # in the order they were made
    for n in order:
        cards.nth(n).scroll_into_view_if_needed()
        expect(approve(n)).to_be_visible()
        check(cards.nth(n).evaluate("f => !f.closest('[inert]')"), "a live card cannot be used")
    expect(app.chat.locator("[data-live-status]")).to_be_visible()

    asked, held, slow = posts(app, *READS), [], [False]
    app.page.route(re.compile(r"/api/bots/[^/]+/stream\?"), lambda route: held.append(route) if slow[0] else route.continue_())
    app.page.goto(base + ROOT)
    app.page.evaluate("window.samePage = true")
    expect(app.page.locator("[data-hero] a")).to_be_visible()
    # nor does a turn that a copy says is at work, as none of ours does, bring Stop
    app.page.evaluate("""([thread, turn]) => {
        const at = 'bots-next:cache:thread:' + thread, t = JSON.parse(localStorage.getItem(at));
        localStorage.setItem(at, JSON.stringify({ ...t, turns: [{ id: turn, status: 'running', messageIds: [], startedAt: new Date().toISOString() }],
            live: { [turn]: { turnId: turn, text: '', html: '', doing: 'Running tests', steps: [] } }, bot: { ...t.bot, activeTurnId: turn, activeTurnStatus: 'running' } }));
    }""", [chief, turn])
    slow[0] = True
    app.page.locator("[data-hero] a").scroll_into_view_if_needed()
    app.still()
    app.page.locator("[data-hero] a").tap()
    expect(app.chat.locator("[data-status]")).to_have_text("Updating…")
    expect(cards).to_have_count(2)
    api("POST", f"/api/agent-tokens/{answered_id}/deny", {"note": "Not now"})
    asked.clear()
    for n in order:
        frame = cards.nth(n)
        frame.evaluate("f => f.scrollIntoView({ block: 'center' })")
        if n == here:
            expect(inside(n).locator(".card-summary")).to_be_visible()
            expect(inside(n).locator("iframe.embed-frame")).to_have_count(0)
        else:
            expect(inside(n).locator(".decided-line")).to_be_visible()
        app.still()
        if n == here:
            shoot(app, "saved-cards-held")
        check(frame.evaluate("f => Boolean(f.closest('[inert]'))"), "a card of a saved copy can be used")
        # each place in it, by finger and by mouse, and by keyboard
        box = frame.bounding_box()
        spots = [approve(n).bounding_box()] if approve(n).count() else []
        for x, y in [(s["x"] + s["width"] / 2, s["y"] + s["height"] / 2) for s in spots] + [(box["x"] + box["width"] * i / 6, box["y"] + box["height"] * j / 6) for i in range(1, 6) for j in range(1, 6)]:
            app.page.touchscreen.tap(x, y)
            app.page.mouse.click(x, y)
        for _ in range(12):
            app.page.keyboard.press("Tab")
            check(app.page.evaluate("() => document.activeElement?.tagName !== 'IFRAME'"), "the keyboard reaches a card of a saved copy")
        app.box.evaluate("el => el.blur()")
    expect(stop).to_have_count(0)
    expect(app.chat.locator("[data-live-status], [data-live-log]")).to_have_count(0)
    # only the box works
    app.box.fill("Written meanwhile")
    expect(app.chat.get_by_role("button", name="Send")).to_be_enabled()
    app.box.fill("")
    app.page.wait_for_timeout(300)  # nothing may happen: a tap that worked would have asked by now
    expect(app.chat.locator("[data-status]")).to_have_text("Updating…")
    check(not asked, f"asked from a saved copy: {asked}")
    check(token("Open request")[1] == "pending" and token("Request answered meanwhile")[1] == "denied" and turn_status() == "running", "something was decided or stopped from a saved copy")

    # live: the open one and Stop work, and the answered one says so with nothing to approve
    for n in order:
        app.mark(cards.nth(n), "copy")
    app.until(lambda: held, "the stream was asked for")
    slow[0] = False
    for route in held:
        route.continue_()
    expect(app.chat.locator("[data-updating]")).to_have_count(0)
    expect(cards).to_have_count(2)
    for n in order:
        check(not app.marked(cards.nth(n), "copy") and cards.nth(n).evaluate("f => !f.closest('[inert]')"), "the saved copy's card is still here, or cannot be used")
    cards.nth(gone).evaluate("f => f.scrollIntoView({ block: 'center' })")
    expect(inside(gone).locator(".decided-line")).to_contain_text("Denied")
    app.page.wait_for_timeout(500)  # nothing may happen: no buttons come after it says so
    check(inside(gone).locator("iframe.embed-frame").count() == 0 and approve(gone).count() == 0 and inside(gone).get_by_role("button", name=re.compile("Approve|Not now")).count() == 0, "an answered card can be answered again")
    expect(app.chat.locator("[data-live-status]")).to_be_visible()
    app.chat.locator("[data-live-status]").tap()
    app.chat.locator("[data-live-stop]").tap()
    eventually(lambda: turn_status() == "canceled", "Stop works once live")
    cards.nth(here).evaluate("f => f.scrollIntoView({ block: 'center' })")
    approve(here).tap()
    eventually(lambda: token("Open request")[1] == "approved", "the open card works once live")
    expect(inside(here).locator(".decided-line")).to_contain_text("Approved")
    check(token("Request answered meanwhile")[1] == "denied", "the answered request changed")
    app.done()


# What the page itself says of its paints, apart from the app: when it was tapped (or went back), the first frame from then on
# that has the words of another chat than before (and the first with no saved copy's), a moment after each that no right time of
# it can be past, and the browser's own times of what it painted. That moment is a timer set in the next frame: it runs after
# any set in the frame itself, which is what the app takes its time in, however busy the machine is.
LOOK = """() => {
    const look = window.look = { tap: 0, from: '', loading: false, shown: 0, shownBy: 0, live: 0, liveBy: 0, events: [], lcp: 0 };
    const pane = () => document.querySelector('section[data-shown]')?.dataset.pane ?? '';
    let taps = 0;
    const went = e => { if (e.isTrusted) Object.assign(look, { tap: e.timeStamp, from: pane(), shown: 0, shownBy: 0, live: 0, liveBy: 0 }), taps++; };
    addEventListener('click', went, true);
    addEventListener('popstate', went, true);
    const mark = (name, at, tap = taps) => {
        look[name] = at;
        requestAnimationFrame(() => setTimeout(() => { if (tap === taps) look[name + 'By'] = performance.now(); }));
    };
    new PerformanceObserver(l => look.events.push(...l.getEntries().filter(e => e.name === 'click').map(e => [e.startTime, e.duration]))).observe({ type: 'event', durationThreshold: 16, buffered: true });
    new PerformanceObserver(l => l.getEntries().forEach(e => { if (e.element?.closest('section[data-shown] article, section[data-shown] [role=log]')) look.lcp ||= e.renderTime; })).observe({ type: 'largest-contentful-paint', buffered: true });
    const frame = () => {
        const chat = document.querySelector('section[data-shown]'), at = performance.now();
        const there = chat && pane() !== look.from && (chat.querySelector('article[data-message-id]') || chat.textContent.includes('No messages in this thread yet'));
        if (!look.shown && chat?.textContent.includes('Loading…')) look.loading = true;
        if (there && !look.shown) mark('shown', at);
        if (there && !look.live && !chat.querySelector('[data-updating]')) mark('live', at);
        requestAnimationFrame(frame);
    };
    requestAnimationFrame(frame);
}"""


def openings(browser):
    """Each opening of a chat is one row of times that agree with what the browser says of its paints, however it was opened and whatever it showed first; so is one left early, and one that failed. Nothing of the chat is in them."""
    phone = {"viewport": {"width": 412, "height": 915}, "has_touch": True, "is_mobile": True}
    rows = lambda: sql("SELECT opened, source, outcome, shown_ms, ready_ms, ended_ms FROM bot_chat_openings ORDER BY id")
    sent, unsent, seen, close = [], [], [0], []

    def start(path):
        app = App(browser, "/account", wait=False, ahead=False, **phone)  # what a chat shows first is up to this part alone
        app.page.add_init_script(f"({LOOK})()")
        app.page.on("request", lambda r: sent.append(r.post_data) if r.url.endswith("/api/bot-chat-openings") else None)
        app.page.on("requestfailed", lambda r: unsent.append(r.post_data) if r.url.endswith("/api/bot-chat-openings") else None)
        visit(app, path)
        return app

    def visit(app, path):
        app.page.goto(base + path)
        app.page.evaluate("window.samePage = true")

    def back(app):
        app.chat.get_by_role("button", name="Back to Bots").tap()
        expect(app.page.locator("[data-hero] a")).to_be_visible()

    def tap(app, slug):
        app.page.locator("[data-hero] a" if slug == "chief" else f"li[data-bot={slug}] a").first.tap()

    def one(app, what, want):
        """The next row, which is want and the only new one, and when it was seen. Its times are the page's own: not before the frame that has the rows, nor past the moment after it (both clocks round, so within 1 ms)."""
        app.until(lambda: len(rows()) > seen[0], f"a row for {what}")
        came = time.monotonic()
        app.page.wait_for_timeout(300)  # nothing may happen: there is no second row
        new = rows()[seen[0]:]
        check(len(new) == 1 and new[0][:3] == want, f"{what}: {new}, want one {want}")
        seen[0] += 1
        _, _, outcome, shown, ready, ended = new[0]
        line = f"{what}: recorded shown {shown} ready {ready} ended {ended}"
        for name, got in [("shown", shown), ("live", ready if want[1] != "memory" else None)]:
            if got is None:
                continue
            app.page.wait_for_function(f"window.look.{name}By")
            look = app.page.evaluate("window.look")
            start = 0 if want[0] == "load" else look["tap"]
            first, last = look[name] - start, look[f"{name}By"] - start
            line += f"; frames say {name} {first:.1f}, by {last:.1f}"
            close.append(got - first)
            check(first - 2 <= got <= last + 1, f"{line}: {name} is not between them")
            if name == "shown":
                # the browser says when what was painted got to the screen, in steps of up to 8 ms: not before that frame
                paint = [("tap to next paint", d) for at, d in look["events"] if want[0] == "switch" and want[1] != "stream" and at == look["tap"]]
                paint += [("largest paint", look["lcp"])] if want[0] == "load" and look["lcp"] else []
                for whose, at in paint:
                    line += f"; the browser's {whose} {at:.1f}"
                    check(at >= first - 8, f"{line}: painted before the frame that has the rows")
        print(line)
        return new[0], came

    def waited(what, got, least, began, by):
        """The time waited is at least what this test waited, and at most what passed here from before the tap until it had ended."""
        most = (by - began) * 1000
        print(f"{what}: waited {got[5]}, of {least} to {most:.1f}")
        check(least <= got[5] <= most, f"{what}: waited {got[5]}, not {least} to {most:.1f}")

    chief, scout = lambda a: a.row("Two things"), lambda a: a.row("Please review this example token request.")
    app = start(f"{ROOT}/chief")
    expect(chief(app)).to_have_count(1)
    one(app, "a page loaded at a chat", ["load", "stream", "ready"])
    back(app)
    tap(app, "scout")
    expect(scout(app)).to_have_count(1)
    one(app, "a switch to one not seen before", ["switch", "stream", "ready"])
    back(app)
    tap(app, "chief")
    one(app, "a switch to one seen before", ["switch", "memory", "ready"])
    app.page.go_back()
    app.page.go_back()
    expect(scout(app)).to_be_visible()
    one(app, "the browser's Back", ["switch", "memory", "ready"])
    visit(app, ROOT)
    tap(app, "chief")
    one(app, "a switch to a saved copy", ["switch", "saved", "ready"])
    lost = []

    def lose(route):  # the server has the report, and the page never hears so
        if not lost:
            lost.append(route.fetch().status)
            route.abort()
        else:
            route.continue_()
    app.page.route(f"**{TIMING}", lose)
    visit(app, f"{ROOT}/chief")
    one(app, "a page loaded at a chat with a saved copy, whose report's answer is lost", ["load", "saved", "ready"])
    before = len(sent)
    back(app)
    tap(app, "chief")
    one(app, "the next opening, with which that report is sent again", ["switch", "memory", "ready"])
    check(lost == [204] and len(sent) == before + 2 and sent[before - 1] in sent[before:], f"it was not sent again: {lost}, {sent[before - 1:]}")
    app.done()

    # the stream is slow: a chat with a copy shows at once and is live late, one without shows late
    how, held = [""], []

    def slowly(route):
        if how[0] == "hold":
            held.append(route)
        elif how[0] == "fail":
            route.abort()
        else:
            route.continue_()

    def late(app, copy):
        """Open Chief, whose stream comes 1.5 s late, and not before a saved copy shows; when it was let through, from the tap."""
        how[0] = "hold"
        tap(app, "chief")
        app.page.wait_for_timeout(1500)  # the time that is tested: how late the stream is
        if copy:
            app.page.wait_for_function("window.look.shownBy")
        app.until(lambda: held, "the stream was asked for")
        how[0] = ""
        at = app.page.evaluate("performance.now() - window.look.tap")
        for route in held:
            route.continue_()
        held.clear()
        return at

    app = start(ROOT)
    app.page.route(re.compile(r"/api/bots/[^/]+/stream\?"), slowly)
    let = late(app, copy=False)
    got, _ = one(app, "a switch over a stream 1.5 s late", ["switch", "stream", "ready"])
    check(1500 <= let <= got[3], f"the stream let through at {let} is not in {got}")
    visit(app, ROOT)
    let = late(app, copy=True)
    got, _ = one(app, "a switch to a saved copy over a stream 1.5 s late", ["switch", "saved", "ready"])
    check(got[3] <= let <= got[4] and got[4] >= 1500, f"not shown before the stream was let through at {let}, and live after: {got}")
    back(app)

    # left before its messages show
    how[0] = "hold"
    began = time.monotonic()
    tap(app, "scout")
    app.page.wait_for_timeout(700)  # the time that is tested: how long they waited
    back(app)
    by = time.monotonic()
    got, _ = one(app, "one left after 0.7 s", ["switch", "stream", "left"])
    waited("one left", got, 700, began, by)
    # the page is hidden before they do: another app, say
    began = time.monotonic()
    tap(app, "scout")
    app.page.wait_for_timeout(400)  # as above
    app.page.evaluate("""() => {
        Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'hidden' });
        document.dispatchEvent(new Event('visibilitychange'));
        delete document.visibilityState;
        document.dispatchEvent(new Event('visibilitychange'));
    }""")
    by = time.monotonic()
    got, _ = one(app, "one hidden after 0.4 s", ["switch", "stream", "hidden"])
    waited("one hidden", got, 400, began, by)
    back(app)
    # another page of Intelligence is opened before they do
    began = time.monotonic()
    tap(app, "scout")
    app.page.wait_for_timeout(300)  # as above
    app.page.goto(base + "/account")
    by = time.monotonic()
    visit(app, ROOT)  # the next Bots page reports it
    got, _ = one(app, "one left for another page after 0.3 s", ["switch", "stream", "left"])
    waited("one left for another page", got, 300, began, by)
    # its stream cannot be reached
    how[0] = "fail"
    began = time.monotonic()
    tap(app, "scout")
    got, came = one(app, "one that failed", ["switch", "stream", "failed"])
    waited("one that failed", got, 1300, began, came)
    # nor can the server: it says so once it is back
    back(app)
    how[0] = ""
    control("down")
    before = len(unsent)
    began = time.monotonic()
    tap(app, "scout")
    app.until(lambda: len(unsent) > before, "a report that the server away did not get")
    by = time.monotonic()
    control("up")
    got, _ = one(app, "one that failed with the server away, reported after", ["switch", "stream", "failed"])
    waited("one that failed with the server away", got, 1300, began, by)
    expect(scout(app)).to_have_count(1)
    back(app)
    # an empty chat
    app.page.get_by_text("Paused (1)").tap()
    tap(app, "helper")
    expect(app.chat).to_contain_text("No messages in this thread yet")
    one(app, "an empty chat", ["switch", "stream", "ready"])
    # a new chat counts from the tap that made it
    app.chat.get_by_role("button", name="New chat").tap()
    app.page.wait_for_url(re.compile("thread="))
    one(app, "a new chat", ["switch", "stream", "ready"])
    check(app.page.evaluate("window.samePage === true"), "the page was loaded again")
    app.ctx.close()

    # fixed words and times, and nothing else
    for body in sent:
        check(re.fullmatch(r'\{"reportId":"[0-9a-f-]{36}","opened":"(load|switch)","source":"(memory|saved|stream)","outcome":"(ready|left|hidden|failed)"(,"(shown|ready|ended)Ms":\d+(\.\d+)?)+\}', body), f"sent {body}")
    stored = json.dumps(sql("SELECT row_to_json(o)::text FROM bot_chat_openings o"))
    told = sql("SELECT b.slug, b.name, b.id::text, th.id::text FROM bots b JOIN bot_threads th ON th.bot_id = b.id")
    for secret in {w for row in told for w in row} | {"Two things", "Answer 40", "/bots", "example token"}:
        check(secret.lower() not in (stored + "".join(sent)).lower(), f"{secret!r} was sent or stored")
    print(f"recorded minus the page's own: {min(close):.1f} to {max(close):.1f} ms over {len(close)} times")
    print("by kind and source:", sql("SELECT opened, source, openings, never_shown, round(shown_p50_ms::numeric, 1)::float8, round(shown_p95_ms::numeric, 1)::float8, never_ready, round(ready_p50_ms::numeric, 1)::float8, round(ready_p95_ms::numeric, 1)::float8 FROM bot_chat_opening_times ORDER BY 1, 2"))


def typed_card(browser):
    """A panel keeps its note across Latest, sending from chat and a refused card message."""
    chief = main_thread("chief")
    control("sql", q=f"DELETE FROM bot_messages WHERE thread_id = '{chief}'")
    control("sql", q=f"""INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
        SELECT account_id, bot_id, id, CASE WHEN n % 2 = 1 THEN 'user' ELSE 'bot' END, CASE WHEN n % 2 = 1 THEN 'owner' ELSE 'bot' END, 'seed', 'Example line ' || n || '.', now() - interval '2 days' + n * interval '1 minute'
        FROM bot_threads, generate_series(1, 130) n WHERE id = '{chief}'""")
    at = lambda n: int(sql(f"SELECT id FROM bot_messages WHERE thread_id = '{chief}' AND body = 'Example line {n}.'")[0][0])
    # the card is in a turn's reply that both the window around line 25 and the newest 100 messages have
    control("sql", q=f"""WITH t AS (INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
            SELECT account_id, 'host-1', 'ag-1', 'Example request', 'all', '', ARRAY['approve'], 3600, 'claim-typed', now() + interval '1 hour', now() FROM bot_threads WHERE id = '{chief}' RETURNING *),
        turn AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, status, host, outcome, replied, created_by, created_at, started_at, finished_at)
            SELECT account_id, bot_id, id, 'message', 'foreground', 'succeeded', 'host-1', 'replied', true, 'seed', now() - interval '2 days', now() - interval '2 days', now() - interval '2 days' FROM bot_threads WHERE id = '{chief}' RETURNING *),
        m AS (UPDATE bot_messages SET turn_id = (SELECT id FROM turn) WHERE id = {at(44)} RETURNING *)
        INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
        SELECT m.account_id, m.bot_id, m.thread_id, m.id, 'intelligence', 'ui://intelligence/review', 'show_agent_token', jsonb_build_object('id', t.id, 'agentTokenURL', '{base}/agent-tokens#token-' || t.id) FROM m, t""")
    was = at(130)

    def latest(app, _):
        app.chat.locator("[data-to-end]").tap()

    def send(app, words):
        app.box.fill(words)
        app.chat.get_by_role("button", name="Send").tap()

    def panel_message(app, words):
        reply = app.chat.frame_locator("iframe.mcp-app-frame").locator("#app").evaluate("""(_, text) => new Promise(resolve => {
            function receive(event) {
                if (event.source !== parent || event.data?.id !== 'typed-card') return;
                removeEventListener('message', receive);
                clearTimeout(timeout);
                resolve(event.data.error?.code);
            }
            const timeout = setTimeout(() => resolve(null), 5000);
            addEventListener('message', receive);
            parent.postMessage({ jsonrpc: '2.0', id: 'typed-card', method: 'ui/message', params: { content: [{ type: 'text', text }] } }, '*');
        })""", words)
        check(reply == -32601, "a session panel has no thread messaging")
        check(not sql(f"SELECT id FROM bot_messages WHERE thread_id='{chief}' AND id>{was} AND role='user' AND body='{words}'"), "expected no thread message")
        latest(app, words)

    lost = []
    for copy in [True, False]:
        for leave in [latest, send, panel_message]:
            what = f"{leave.__name__}, {'with' if copy else 'without'} a saved copy"
            app = App(browser, f"{ROOT}/chief" if copy else ROOT, ahead=copy, viewport={"width": 412, "height": 915}, has_touch=True, is_mobile=True)
            if copy:
                expect(app.row(f"Example line 130.")).to_have_count(1)
                expect(app.chat.locator("[data-updating]")).to_have_count(0)
            app.page.goto(f"{base}{ROOT}/chief?message={at(25)}")
            app.page.evaluate("window.samePage = true")
            expect(app.chat.locator("[data-newer], [data-to-end]").first).to_be_attached()
            frame = app.chat.locator("iframe.mcp-app-frame")
            expect(frame).to_have_count(1)
            card = app.chat.frame_locator("iframe.mcp-app-frame").frame_locator("iframe.embed-frame")

            def reached():  # the chat may still be on its way to the message it was opened at; a card's panel loads near the screen
                frame.evaluate("f => f.scrollIntoView({ block: 'center' })")
                return card.get_by_text("Narrow or add note").count() == 1
            eventually(reached, "the card's panel loads once it is on screen", 20)
            card.get_by_text("Narrow or add note").tap()
            card.get_by_label("Note").fill("Only for the example notes")
            check(app.chat.locator(f"article[data-message-id='{was}']").count() == 0, f"{what}: the newest message is in the window already")
            app.mark(frame)
            loads = []
            app.page.on("framenavigated", lambda f: loads.append(f.url) if f != app.page.main_frame else None)
            leave(app, f"Sent by {what}")
            expect(app.chat.locator(f"article[data-message-id='{was}']")).to_have_count(1)
            expect(app.chat.locator("[data-updating]")).to_have_count(0)
            app.page.wait_for_timeout(500)  # nothing may happen: a frame drawn again would have loaded by now
            expect(frame).to_have_count(1)
            same = app.marked(frame) and not loads
            note = card.get_by_label("Note").input_value(timeout=5000) if same else None
            print(f"{what}: same frame {same}, loaded again {len(loads)} times, typed {note!r}")
            if note != "Only for the example notes" or not frame.evaluate("f => !f.closest('[inert]')"):
                lost.append(what)
            app.done()
    check(not lost, f"the card was drawn again on: {lost}")


def saved_posts(browser):
    """In a chat shown from its saved copy a post in the main chat cannot be answered or dismissed until the live chat is here; one closed meanwhile never can."""
    api("PUT", "/api/bots/scout", {"ownerMain": True})
    back = sql("SELECT background_thread_id::text FROM bot_status WHERE slug = 'scout'")[0][0]
    api("POST", "/api/bots/scout/messages", {"text": "Look into both", "threadId": back})
    turn = control("start", thread=back)
    for post in [{"title": "Which place for the picnic?", "body": "Maple Park or the boathouse?", "reason": "decision", "new": True, "kind": "money"}, {"title": "The van needs its form today", "body": "The office closes at 18:00.", "reason": "urgent"}]:
        control("host", turn=turn, path="notify", body=json.dumps(post))
    app = App(browser, f"{ROOT}/scout", **SMALL_PHONE)
    decision, urgent = app.chat.locator("[data-post=decision]"), app.chat.locator("[data-post=urgent]")
    line = app.chat.locator("[data-background-line]")
    expect(decision.get_by_role("button", name="Dismiss")).to_be_enabled()
    expect(line).to_have_count(1)

    held, slow = [], [True]
    app.page.goto(base + ROOT)
    app.page.evaluate("window.samePage = true")
    expect(app.roster("scout")).to_be_visible()
    app.page.route(re.compile(r"/api/bots/[^/]+/stream\?"), lambda route: held.append(route) if slow[0] else route.continue_())
    asked = posts(app, "/api/sql", "/api/bots/mcp/tools/call")  # a card's fixed reads change nothing
    app.roster("scout").locator("a").tap()
    expect(app.chat.locator("[data-status]")).to_have_text("Updating…")
    expect(line).to_have_count(0)
    buttons = [decision.get_by_role("button", name="Answer"), decision.get_by_role("button", name="Dismiss"), urgent.get_by_role("button", name="Reply")]
    for b in buttons:
        expect(b).to_be_disabled()
        b.scroll_into_view_if_needed()
        box = b.bounding_box()
        app.page.touchscreen.tap(box["x"] + box["width"] / 2, box["y"] + box["height"] / 2)
    shoot(app, "saved-posts-held")
    # dismissed on another device
    post = sql("SELECT id::text FROM bot_owner_posts WHERE reason = 'decision'")[0][0]
    req = urllib.request.Request(f"{base}/api/bots/scout/posts/{post}/dismiss", data=b"{}", method="POST", headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin", "Cookie": f"{cookie_name}={cookie_value}"})
    with urllib.request.urlopen(req) as resp:
        check(resp.status == 204, f"dismiss answered {resp.status}")
    app.page.wait_for_timeout(300)  # nothing may happen: a tap that worked would have asked by now
    expect(app.chat.locator("[data-answering]")).to_have_count(0)
    check(not asked, f"asked from a saved copy: {asked}")

    slow[0] = False
    for route in held:
        route.continue_()
    expect(app.chat.locator("[data-updating]")).to_have_count(0)
    expect(decision).to_have_attribute("data-post-status", "dismissed")
    expect(decision.locator("button:not(.copy-message)")).to_have_count(0)
    expect(line).to_have_count(1)
    urgent.get_by_role("button", name="Reply").tap()
    expect(app.chat.locator("[data-answering]")).to_contain_text("The van needs its form today")
    app.done()


def live(browser):
    """The chat's header says what the bot is doing now; a tap on it shows the steps, with Stop, wherever the chat is scrolled."""
    chief = main_thread("chief")
    app = App(browser, f"{ROOT}/chief", calm=True, **SMALL_PHONE)
    expect(app.row("Answer 40.")).to_have_count(1)
    status, button, log = app.chat.locator("[data-status]"), app.chat.locator("[data-live-status]"), app.chat.locator("[data-live-log]")
    expect(status).to_have_text(re.compile("claude"))
    expect(button).to_have_count(0)
    height = "() => document.querySelector('section[data-shown] header').offsetHeight"
    idle = app.page.evaluate(height)
    app.send("Get the example notes ready")
    app.chat.get_by_role("button", name="Send").tap()
    expect(app.row("Get the example notes ready")).to_have_attribute("data-kind", "message")
    expect(status).to_have_text("Queued")
    turn = control("start", thread=chief)
    expect(status).to_have_text("Thinking…")
    check(app.page.evaluate(height) == idle, "the header changed its height")
    for text in ["cat example/SKILL.md", "git status", "go test ./..."]:
        control("tool", turn=turn, text=text, status="completed")
    expect(status).to_have_text("Running tests")
    app.scroller("b => { b.scrollTop = 0 }")
    app.still()
    place = app.scroller("b => b.scrollTop")
    button.tap()
    expect(button).to_have_attribute("aria-expanded", "true")
    expect(log.locator("li").last).to_have_text("Running tests")
    check(log.locator("li").count() == 3, f"steps: {log.locator('li').all_inner_texts()}")
    expect(log.locator("[data-elapsed]")).to_be_visible()
    box = log.bounding_box()
    check(box["x"] >= 0 and box["x"] + box["width"] <= 390, f"the steps are off the screen: {box}")
    check(app.scroller("b => b.scrollTop") == place, "opening the steps moved the chat")
    check(app.page.evaluate(FITS), "the page is wider than the screen")
    shoot(app, "live-status")
    # it goes on as the turn does; what is too long is cut on one line
    long = "Going through every one of the example notes to see which of them still need a date"
    control("write", turn=turn, text=long)
    control("tool", turn=turn, text="git log", status="running")
    expect(status).to_have_text(long)
    expect(log).to_contain_text(long)
    line = app.chat.locator("[data-live-text]").evaluate("e => [e.scrollWidth > e.clientWidth, e.getBoundingClientRect().height, e.getBoundingClientRect().right]")
    check(line[0] and line[1] < 24 and line[2] < 390 - 3 * 44, f"the long step is not cut on one line: {line}")
    app.page.touchscreen.tap(200, 500)
    expect(log).to_have_count(0)
    # the name still opens the threads, and each half of the title is its own button
    menu = app.chat.get_by_role("button", name="Chief: threads")
    a, b = menu.bounding_box(), button.bounding_box()
    check(a["y"] + a["height"] <= b["y"] + .5 and min(a["height"], b["height"]) >= 27 and b["width"] > 150, f"the two buttons: {a}, {b}")
    menu.tap()
    expect(app.page.locator("[data-thread-menu]")).to_be_visible()
    button.tap()
    expect(app.page.locator("[data-thread-menu]")).to_have_count(0)
    log.get_by_role("button", name="Stop").tap()
    expect(button).to_have_count(0)
    expect(log).to_have_count(0)
    check(sql(f"SELECT status FROM bot_turns WHERE id = '{turn}'")[0][0] == "canceled", "Stop did not cancel the turn")
    expect(status).to_have_text(re.compile("claude"))

    # a turn in another thread
    side = api("POST", "/api/bots/chief/threads", {"title": "Side plan"})["id"]
    api("POST", "/api/bots/chief/messages", {"text": "On the side", "threadId": side})
    turn = control("start", thread=side)
    expect(app.roster("chief").locator("[data-preview]")).to_have_text("Working…")
    expect(status).to_have_text(re.compile("claude"))
    expect(button).to_have_count(0)
    control("finish", turn=turn, status="succeeded")

    # with a background, its line says so, once; this chat's own step stays in the header, and each opens its own
    line = app.chat.locator("[data-background-line]")
    api("PUT", "/api/bots/chief", {"ownerMain": True})
    back = eventually(lambda: sql("SELECT background_thread_id::text FROM bot_status WHERE slug = 'chief' AND background_thread_id IS NOT NULL"), "the background")[0][0]
    api("POST", "/api/bots/chief/messages", {"text": "For the background", "threadId": back})
    aside = control("start", thread=back)
    expect(line).to_have_text("Working in the background")
    expect(status).to_have_text(re.compile("claude"))
    check(app.chat.get_by_text(re.compile("in (the )?background", re.I)).count() == 1, "the background is said twice")
    api("POST", "/api/bots/chief/messages", {"text": "And here"})
    here = control("start", thread=chief)
    control("tool", turn=here, text="git status", status="running")
    expect(status).to_have_text("Checking the code")
    expect(line).to_have_count(1)
    button.tap()
    expect(log.locator("li")).to_have_text(["Checking the code"])
    shoot(app, "live-and-background")
    app.page.keyboard.press("Escape")
    control("tool", turn=aside, text="go test ./...", status="running")
    line.tap()
    expect(app.chat).to_have_attribute("data-pane", back)
    expect(status).to_have_text("Running tests")
    check(app.page.evaluate(FITS), "the page is wider than the screen")
    app.done()


def search(browser):
    """Searching on /bots finds bots first, then messages (owner/replies before between-bots, newest first),
    across all threads and archived bots, opens at the message in the top third highlighted, opens folds,
    hides Needs you while searching, and loads both older and newer messages on scroll (phone 412x915 and desktop)."""
    chief = main_thread("chief")
    gone_id = sql("SELECT id::text FROM bots WHERE slug = 'gone'")[0][0]
    gone_th = sql(f"SELECT id::text FROM bot_threads WHERE bot_id = '{gone_id}' AND is_default")[0][0]
    chief_id = sql("SELECT id::text FROM bots WHERE slug = 'chief'")[0][0]
    side = api("POST", f"/api/bots/{chief_id}/threads", {"title": "Side search"})["id"]

    # Seed 320 messages in chief's main thread so target #160 is outside the 100-message tail,
    # with plenty of older (#1..#159) AND newer (#161..#320) messages around it.
    control("sql", q=f"DELETE FROM bot_messages WHERE thread_id = '{chief}'")
    control("sql", q=f"""INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
        SELECT account_id, bot_id, id,
               CASE WHEN n % 2 = 1 THEN 'user' ELSE 'bot' END,
               CASE WHEN n % 2 = 1 THEN 'owner' ELSE 'bot' END,
               CASE WHEN n % 2 = 1 THEN 'account:demo' ELSE 'turn:00000000-0000-0000-0000-000000000000' END,
               CASE WHEN n = 160 THEN 'Booked north ridge lantern pass ref-9941 at https://example.org/lot/9941'
                    ELSE 'Chat line #' || n || ' for the weekend checklist.' END,
               now() - interval '15 days' + n * interval '1 hour'
        FROM bot_threads, generate_series(1, 320) n WHERE id = '{chief}'""")
    target_id = int(sql(f"SELECT id FROM bot_messages WHERE thread_id = '{chief}' AND body LIKE '%ref-9941%'")[0][0])

    # Add a side-thread owner message (newer than target_id).
    control("sql", q=f"""INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
        SELECT account_id, bot_id, id, 'user', 'owner', 'account:demo', 'Side thread lantern spare bulbs', now() - interval '2 hours'
        FROM bot_threads WHERE id = '{side}'""")
    side_msg_id = int(sql(f"SELECT id FROM bot_messages WHERE thread_id = '{side}' AND body LIKE '%spare bulbs%'")[0][0])

    # Add an archived bot message.
    control("sql", q=f"""INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
        SELECT account_id, bot_id, id, 'bot', 'bot', 'turn:00000000-0000-0000-0000-000000000000', 'Archived lantern box in shed', now() - interval '1 day'
        FROM bot_threads WHERE id = '{gone_th}'""")
    arch_msg_id = int(sql(f"SELECT id FROM bot_messages WHERE thread_id = '{gone_th}' AND body LIKE '%lantern box%'")[0][0])

    # Add a between-bots fold in chief's main thread (newest timestamp, must sort AFTER owner/reply hits).
    control("sql", q=f"""WITH t AS (
        INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, status, host, outcome, replied, created_by, created_at, started_at, finished_at)
        SELECT account_id, bot_id, id, 'message', 'foreground', 'succeeded', 'host-1', 'replied', true, 'seed', now() - interval '5 minutes', now() - interval '5 minutes', now() - interval '4 minutes'
        FROM bot_threads WHERE id = '{chief}' RETURNING id, account_id, bot_id, thread_id
    ), m1 AS (
        INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, turn_id, body, created_at)
        SELECT account_id, bot_id, thread_id, 'user', 'bot', 'bot:scout', id, 'Between bots lantern handoff note', now() - interval '5 minutes' FROM t RETURNING id, turn_id
    )
    UPDATE bot_turns SET trigger_message_id = m1.id FROM m1 WHERE bot_turns.id = m1.turn_id""")
    between_msg_id = int(sql(f"SELECT id FROM bot_messages WHERE thread_id = '{chief}' AND body LIKE '%handoff note%'")[0][0])

    phone_412 = {"viewport": {"width": 412, "height": 915}, "is_mobile": True, "has_touch": True}
    for label, screen in [("phone", phone_412), ("desktop", {})]:
        app = App(browser, calm=True, **screen)
        page = app.page
        box = page.get_by_role("searchbox", name="Search bots")

        # Needs you visible before search, hidden while searching
        expect(page.locator("[data-needs]")).to_be_visible()
        box.fill("LANT")
        expect(page.locator("[data-needs]")).to_have_count(0)

        # Matching messages appear with highlighted <mark>, ordered: owner/replies newest first, then between-bots
        hits = page.locator("[data-search-message]")
        expect(hits).to_have_count(4)
        got_ids = [int(hits.nth(i).get_attribute("data-search-message")) for i in range(4)]
        check(got_ids == [side_msg_id, arch_msg_id, target_id, between_msg_id], f"{label}: order {got_ids}, want {[side_msg_id, arch_msg_id, target_id, between_msg_id]}")
        expect(hits.first.locator("mark")).to_have_text(re.compile("^lant$", re.I))

        # Pasted URL and ID match target_id
        box.fill("https://example.org/lot/9941")
        expect(hits).to_have_count(1)
        check(int(hits.first.get_attribute("data-search-message")) == target_id, f"{label}: URL hit mismatch")

        # Tapping target opens chat at target_id in the top third, highlighted for a moment
        hits.first.locator("a").click()
        target_el = app.chat.locator(f"article[data-message-id='{target_id}']")
        expect(target_el).to_be_visible()
        expect(target_el).to_have_attribute("data-highlighted", "true")
        pos = page.evaluate(f"""() => {{
            const b = document.querySelector('section[data-shown] [data-chat]').getBoundingClientRect();
            const m = document.querySelector("section[data-shown] article[data-message-id='{target_id}']").getBoundingClientRect();
            return {{ top: m.top - b.top, height: b.height }};
        }}""")
        check(0 <= pos["top"] <= pos["height"] / 3 + 20, f"{label}: target not in top third: {pos}")

        # Both older and newer messages load around target_id as user scrolls
        expect(app.chat.locator("[data-older]")).to_have_count(1)
        expect(app.chat.locator("[data-newer]")).to_have_count(1)
        app.live()
        before_ids = page.evaluate("() => [...document.querySelectorAll('section[data-shown] article[data-message-id]')].map(a => Number(a.dataset.messageId))")
        first_before, last_before = min(before_ids), max(before_ids)
        # Scroll up -> loads older messages
        def scroll_up_loaded():
            page.evaluate("() => { const b = document.querySelector('section[data-shown] [data-chat]'); b.scrollTop = 0; b.dispatchEvent(new WheelEvent('wheel', { deltaY: -300 })); }")
            return page.evaluate("() => Math.min(...[...document.querySelectorAll('section[data-shown] article[data-message-id]')].map(a => Number(a.dataset.messageId)))") < first_before
        eventually(scroll_up_loaded, f"{label}: older messages did not load on scroll up")
        # Scroll down -> loads newer messages
        def scroll_down_loaded():
            page.evaluate("() => { const b = document.querySelector('section[data-shown] [data-chat]'); b.scrollTop = b.scrollHeight; b.dispatchEvent(new WheelEvent('wheel', { deltaY: 300 })); }")
            return page.evaluate("() => Math.max(...[...document.querySelectorAll('section[data-shown] article[data-message-id]')].map(a => Number(a.dataset.messageId)))") > last_before
        eventually(scroll_down_loaded, f"{label}: newer messages did not load on scroll down")

        # Opening a between-bots result shows it (unfolded)
        if screen:
            app.chat.get_by_role("button", name="Back to Bots").click()
        # the result for these words, not the one of the search before, which stays until its answer is here
        box.fill("handoff note")
        page.locator(f"[data-search-message='{between_msg_id}'] a").click()
        between_el = app.chat.locator(f"article[data-message-id='{between_msg_id}']")
        expect(page).to_have_url(re.compile(f"message={between_msg_id}&find=handoff%20note$"))
        expect(between_el).to_be_in_viewport()
        expect(between_el).to_contain_text("handoff note")

        # Opening an archived bot result opens the archived bot's chat
        if screen:
            app.chat.get_by_role("button", name="Back to Bots").click()
        box.fill("lantern box")
        expect(hits).to_have_count(1)
        expect(hits.first).to_contain_text("Archived")
        hits.first.locator("a").click()
        expect(app.chat.locator(f"article[data-message-id='{arch_msg_id}']")).to_be_visible()

        # Coming back preserves search query and scroll position in a long results list (phone),
        # pagination loads past 50 results (M6), and typing another letter resets scroll to top (M7)
        if screen:
            app.chat.get_by_role("button", name="Back to Bots").click()
            box.fill("checklist")
            expect(hits).to_have_count(50)
            more_btn = page.locator("[data-search-more]")
            expect(more_btn).to_be_visible()
            more_btn.click()
            expect(hits).to_have_count(100)
            page.evaluate("() => { document.querySelector('[data-roster] nav').scrollTop = 260; }")
            app.drawn()
            hits.nth(10).locator("a").click()
            expect(app.chat).to_be_visible()
            app.chat.get_by_role("button", name="Back to Bots").click()
            expect(box).to_have_value("checklist")
            restored_top = page.evaluate("() => document.querySelector('[data-roster] nav').scrollTop")
            check(restored_top >= 200, f"{label}: Back did not restore list scrollTop ({restored_top})")
            # Typing another letter resets list scroll to top (M7)
            box.fill("checklist #")
            expect(hits).to_have_count(50)
            check(page.evaluate("() => document.querySelector('[data-roster] nav').scrollTop") == 0, f"{label}: typing did not reset list scrollTop to 0")

            # M1 & M3 & M8: Reading an old message and on from it, but not to the end, does NOT mark 3 unread messages read,
            # and the bottom button stays "Latest" (not "New messages") when nothing new arrived
            box.fill("")
            control("sql", q=f"INSERT INTO bot_reads (account_id, bot_id, last_read_message_id) SELECT account_id, id, (SELECT max(id) FROM bot_messages WHERE bot_id = bots.id) FROM bots WHERE slug = 'chief' ON CONFLICT (account_id, bot_id) DO UPDATE SET last_read_message_id = EXCLUDED.last_read_message_id")
            for k in range(3):
                control("say", thread=chief, text=f"Unread news {k}")
            expect(page.locator("[data-hero] [data-unread], li[data-bot='chief'] [data-unread]").first).to_have_text("3")
            box.fill("ref-9941")
            expect(hits).to_have_count(1)
            hits.first.locator("a").click()
            expect(app.chat.locator(f"article[data-message-id='{target_id}']")).to_be_in_viewport()
            # Scroll partway down, still far from the bottom (all the newer messages are here already, so nothing loads): button stays "Latest" (M3) and unread stays 3 (M1)
            page.evaluate("() => { const b = document.querySelector('section[data-shown] [data-chat]'); b.scrollTop += 600; }")
            app.live()
            expect(app.chat.locator("[data-to-end]")).to_have_text("Latest")
            app.chat.get_by_role("button", name="Back to Bots").click()
            box.fill("")
            expect(page.locator("[data-hero] [data-unread], li[data-bot='chief'] [data-unread]").first).to_have_text("3")
            # R2: Opening a result near the end (unread already loaded) and tapping "Latest" clears unread
            box.fill("ref-9941")
            expect(hits).to_have_count(1)
            hits.first.locator("a").click()
            expect(app.chat.locator(f"article[data-message-id='{target_id}']")).to_be_in_viewport()
            expect(app.chat.locator("[data-to-end]")).to_be_visible()
            app.chat.locator("[data-to-end]").click()
            # R1: Latest scrolls all the way to the bottom (hides Latest button) and clears unread, once the live
            # chat is there: the saved copy it shows until then may lack the unread messages, and reads nothing
            expect(app.row("Unread news 2")).to_be_in_viewport()
            expect(app.chat.locator("[data-updating]")).to_have_count(0)
            expect(app.chat.locator("[data-to-end]")).to_have_count(0)
            dist = page.evaluate("() => { const b = document.querySelector('section[data-shown] [data-chat]'); return b.scrollHeight - b.clientHeight - b.scrollTop; }")
            check(dist <= 5, f"{label}: Latest did not scroll to the end (dist={dist})")
            app.chat.get_by_role("button", name="Back to Bots").click()
            box.fill("")
            expect(page.locator("[data-hero] [data-unread], li[data-bot='chief'] [data-unread]")).to_have_count(0)

            # M2 + R1: Offline, "Latest" from an old window does NOT empty the chat and scrolls to end
            box.fill("ref-9941")
            expect(hits).to_have_count(1)
            hits.first.locator("a").click()
            expect(app.chat.locator(f"article[data-message-id='{target_id}']")).to_be_in_viewport()
            expect(app.chat.locator("[data-to-end]")).to_be_visible()
            app.ctx.set_offline(True)
            app.chat.locator("[data-to-end]").click()
            app.still()
            check(app.chat.locator("article[data-message-id]").count() > 0, f"{label}: offline Latest emptied the chat")
            dist_off = page.evaluate("() => { const b = document.querySelector('section[data-shown] [data-chat]'); return b.scrollHeight - b.clientHeight - b.scrollTop; }")
            check(dist_off <= 5, f"{label}: offline Latest did not scroll to the end (dist={dist_off})")
            app.chat.get_by_role("button", name="Back to Bots").click()

            # Offline search still filters bots and says messages need a connection
            box.fill("scout")
            expect(page.locator("li[data-bot='scout']")).to_be_visible()
            expect(page.get_by_text("Message search needs a connection.")).to_be_visible()
            app.ctx.set_offline(False)
            box.fill("")
        app.done()


# pages of the stream that the app has been given, by address: this listens before the app does
ANSWERED = """() => {
    window.answered = [];
    const Real = EventSource;
    window.EventSource = class extends Real {
        constructor(url) { super(url); this.addEventListener("ready", () => answered.push(this.url)); }
    };
}"""


def jumps(browser):
    """Where the reader last asked to go is where the chat goes, however late the answers come: each is held, or
    dropped, on purpose. One that is slow says so, and one that does not come can be tried again."""
    chief = main_thread("chief")
    control("sql", q=f"DELETE FROM bot_messages WHERE thread_id = '{chief}'")
    control("sql", q=f"""INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
        SELECT account_id, bot_id, id, 'user', 'owner', 'account:demo',
               'Row ' || n || CASE n WHEN 100 THEN ' cedar' WHEN 200 THEN ' maple' WHEN 560 THEN ' birch' ELSE '' END, now() - interval '30 days' + n * interval '1 hour'
        FROM bot_threads, generate_series(1, 600) n WHERE id = '{chief}'""")
    for label, screen in [("phone", PHONE), ("desktop", {})]:
        app = App(browser, f"{ROOT}/chief", **screen)
        page = app.page
        jump = app.chat.locator("[data-jump]")
        latest = app.chat.locator("[data-to-end]")
        end = app.row(re.compile(r"Row 600\b"))
        held, holds = [], ""  # what waits for answer(), and which requests do
        gone, drops, once = [], "", False  # what was dropped, which requests are, and whether only the first

        def gate(route):
            what = route.request.url + (route.request.post_data or "")
            if holds and re.search(holds, what):
                held.append(route)
            elif drops and re.search(drops, what) and not (once and gone):
                gone.append(what)
                route.abort("connectionreset")
            else:
                route.continue_()

        def answer(how="continue_"):
            """answer lets what is held go on, until the app has it and has drawn; or aborts it."""
            nonlocal holds
            holds = ""
            urls = [route.request.url for route in held]
            while held:
                getattr(held.pop(), how)()
            if how == "continue_":
                page.wait_for_function("urls => urls.every(url => answered.includes(url))", arg=urls)
                page.evaluate(DRAWN)

        def asked():
            app.until(lambda: held, "the request that is held")

        def tap(word):
            if screen and app.chat.count():
                app.chat.get_by_role("button", name="Back to Bots").click()
            page.get_by_role("searchbox", name="Search bots").fill(word)
            page.locator("[data-search-message]").filter(has_text=word).locator("a").click()

        def shows(row):
            expect(row).to_be_in_viewport()
            expect(jump).to_have_count(0)

        page.route("**/api/**", gate)

        # a link's chat is still coming, and the reader taps Latest: the link does not take them back
        expect(end).to_be_in_viewport()
        page.evaluate(ANSWERED)
        app.scroller("b => { b.scrollTop -= 1200; }")
        expect(latest).to_be_visible()
        if not screen:
            app.open("scout")  # on a phone, tap goes back to the list
            expect(app.chat).to_have_attribute("data-pane", main_thread("scout"))
        holds = r"/stream\?.*after_event_id="
        tap("birch")
        asked()
        latest.click()
        expect(end).to_be_in_viewport()
        answer()
        shows(end)
        expect(latest).to_have_count(0)

        # a message far back: loading, then not loaded, then tried again
        holds = "around_event_id"
        tap("cedar")
        expect(jump).to_have_text("Loading that message…")
        drops = "around_event_id"
        answer("abort")
        expect(jump).to_contain_text("That message did not load.")
        check(page.evaluate(FITS), "the page is wider than the screen")
        if OUT:
            page.screenshot(path=f"{OUT}/jump-failed-{label}.png")
        drops = ""
        jump.get_by_role("button", name="Retry").click()
        shows(app.row("cedar"))

        # two messages tapped: the older one's answer comes last
        latest.click()
        expect(end).to_be_in_viewport()
        expect(app.chat.locator("[data-updating]")).to_have_count(0)
        holds = "around_event_id"
        tap("maple")
        asked()
        holds = ""
        tap("cedar")
        expect(app.row("cedar")).to_be_in_viewport()
        answer()
        shows(app.row("cedar"))

        # a search whose connection is lost, as when a phone changes networks, is asked for again
        once = True
        gone.clear()
        drops = "search_bot_messages"
        tap("birch")
        check(len(gone) == 1, f"{label}: {len(gone)} searches were lost")
        expect(app.row("birch")).to_be_in_viewport()
        app.done()


PHONE = {"viewport": {"width": 412, "height": 915}, "has_touch": True, "is_mobile": True}
BOOT = "() => JSON.parse(document.getElementById('bots-next-data')?.textContent ?? '{}')"
# the message at the top of what is read, and where it is
AT = """() => {
    const b = document.querySelector('section[data-shown] [data-chat]'), top = b.getBoundingClientRect().top;
    const el = [...b.querySelectorAll('article')].find(a => a.getBoundingClientRect().bottom > top + 1);
    return [el.dataset.key, Math.round(el.getBoundingClientRect().top - top)];
}"""


def forget_kept(app, then=""):
    """A chat kept on the device (the part "device"), as it is after a few seconds, opens from there. In the parts on pages that the browser kept it must not: this drops it, and does then at once."""
    drop = "caches.delete('intelligence-shell-v1')"
    app.page.evaluate(f"() => void {drop}.then(() => {{ {then} }})" if then else drop)


def store_old(app, path):
    """The browser keeps an older version's page of path. Were the chat opened from the device, the server's page would be cut off as it comes, and might not be kept."""
    control("oldpages", on=1)
    with app.page.expect_navigation(url=base + path):  # at once: a page of the app that stays open keeps its chats again
        forget_kept(app, f"location.href = {json.dumps(path)}")
    control("oldpages")
    got = app.page.evaluate(BOOT).get("version", "missing version")
    check(got == "older", f"{path}: the page to keep is not the older one, but {got}")


def stored(browser):
    """Going back to a page that the browser kept from an older version shows the chat, where it was left."""
    chief = main_thread("chief")
    side = api("POST", "/api/bots/chief/threads", {"title": "Side plan"})["id"]
    # a card in each thread
    control("sql", q=f"""INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
        SELECT account_id, bot_id, id, 'bot', 'bot', 'seed', 'Side answer ' || n || E'\n\nMore\n\nwords', now() - interval '1 hour' + n * interval '1 second' FROM bot_threads, generate_series(1, 30) n WHERE id = '{side}'""")
    control("sql", q=f"""INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
        SELECT m.account_id, m.bot_id, m.thread_id, m.id, i.server, i.resource_uri, i.tool_name, i.tool_result
        FROM bot_mcp_app_invocations i, bot_messages m WHERE m.id IN (SELECT max(id) FROM bot_messages WHERE thread_id IN ('{chief}', '{side}') GROUP BY thread_id)""")
    control("propose", bot="chief", summary="Tidy the example shelf")
    api("POST", "/api/bots/chief/read")
    named = sql(f"SELECT id FROM bot_messages WHERE thread_id = '{chief}' AND body = 'Question 21'")[0][0]
    for path in ["/bots/chief", f"/bots/chief?thread={side}", f"/bots/chief?message={named}", "/bots"]:
        # its old copies were dropped before (the part "dropped"), and yet it has one
        app = App(browser, wait=False, **PHONE)
        app.ctx.add_cookies([{"name": "intelligence_pages", "value": "1", "url": base}])
        store_old(app, path)
        # in the app a chat's address is only set, so the copy stays as old as it is
        if path != ROOT:
            app.page.goto(base + ROOT)
        expect(app.page.locator("[data-roster] li[data-need]")).not_to_have_count(0)
        at = None
        if path != ROOT:
            app.page.evaluate("path => navigator.serviceWorker.dispatchEvent(new MessageEvent('message', { data: { type: 'open', path } }))", path)
            if "message=" in path:
                expect(app.row("Question 21")).to_be_in_viewport()
            else:
                expect(app.rows).not_to_have_count(0)
                expect(app.chat.locator("iframe.mcp-app-frame")).not_to_have_count(0)
                app.live()
                app.scroller("b => b.scrollBy(0, -900)")
            app.still()
            at = app.page.evaluate(AT)
        app.page.goto(base + "/workflows")
        forget_kept(app)
        app.errors.clear()
        app.page.go_back()
        boot = app.page.evaluate(BOOT)
        check(boot.get("version") == "older" and "needs" not in boot,
              f"{path}: the page is not the stored one after Back (version {boot.get('version')!r}, needs present: {'needs' in boot})")
        app.page.evaluate("window.samePage = true")
        expect(app.page.locator("#bots-next > *").first).to_be_attached()
        app.still()
        shown = app.page.locator("#bots-next").evaluate("el => el.childElementCount")
        check(shown and not app.errors, f"{path}: after going back the app shows {shown} elements, and failed with {app.errors}")
        if path == ROOT:
            expect(app.page.locator("[data-roster] li[data-need]")).not_to_have_count(0)
            expect(app.roster("scout")).to_be_visible()
            # what the old page lacks was fetched
            app.page.get_by_role("button", name="New bot").first.click()
            expect(app.page.get_by_role("dialog", name="Create new Bot").get_by_text("Chief of staff").first).to_be_attached()
        else:
            expect(app.rows).not_to_have_count(0)
            if "message=" in path:
                expect(app.row("Question 21")).to_be_in_viewport()
            else:
                expect(app.chat.locator("iframe.mcp-app-frame")).not_to_have_count(0)
                eventually(lambda: app.page.evaluate(AT)[0] == at[0] and abs(app.page.evaluate(AT)[1] - at[1]) <= 2, f"{path}: back where it was left, {at}")
            expect(app.box).to_be_visible()
        app.done()


def dropped(browser):
    """The first page after the deploy drops the pages the browser kept, once, and nothing else it keeps."""
    app = App(browser, wait=False, **PHONE)
    store_old(app, "/bots/chief")
    app.page.evaluate("() => navigator.serviceWorker.ready.then(() => true)")
    store_old(app, "/bots/chief")
    app.page.evaluate("""async () => {
        localStorage.setItem('kept', '1'); sessionStorage.setItem('kept', '1');
        await (await caches.open('kept')).put('/kept', new Response('1'));
        await new Promise(done => { const r = indexedDB.open('kept'); r.onsuccess = () => { r.result.close(); done(); }; });
    }""")
    app.ctx.add_cookies([{"name": "kept", "value": "1", "url": base}])
    # the app has fetched a page of today for what the old one lacked, which drops them too
    app.page.goto("about:blank")
    app.ctx.clear_cookies(name="intelligence_pages")
    first = app.page.goto(base + "/bots")
    check(first.from_service_worker, "the first /bots page did not come through the service worker, as on the phone")
    forget_kept(app, "history.go(-2)")
    app.page.wait_for_url(base + "/bots/chief")
    check("needs" in app.page.evaluate(BOOT), "the old copy was shown")
    expect(app.rows).not_to_have_count(0)
    kept = app.page.evaluate("""async () => [localStorage.getItem('kept'), sessionStorage.getItem('kept'), Boolean(await caches.match('/kept')),
        (await indexedDB.databases()).some(d => d.name === 'kept'), Boolean((await navigator.serviceWorker.getRegistration())?.active)]""")
    check(kept == ["1", "1", True, True, True], f"it dropped more than the cache: {kept}")
    names = {c["name"] for c in app.ctx.cookies()}
    check({"kept", cookie_name, "intelligence_pages"} <= names, f"cookies left: {names}")

    # non-/bots navigations bypass the service worker completely and send exactly 1 server request
    # (no discarded navigationPreload double-fetch); /bots navigations also send 1 server request
    control("navhits", reset="1")
    for _ in range(3):
        hosts_res = app.page.goto(base + "/hosts")
        check(not hosts_res.from_service_worker, "non-/bots navigation unexpectedly went through the service worker")
    hosts_hits = int(control("navhits", path="/hosts"))
    check(hosts_hits == 3, f"expected 3 server GET /hosts requests for 3 navigations, got {hosts_hits}")
    for _ in range(3):
        bots_res = app.page.goto(base + "/bots")
        check(bots_res.from_service_worker, "/bots navigation did not go through the service worker")
    bots_hits = int(control("navhits", path="/bots"))
    check(bots_hits == 3, f"expected 3 server GET /bots requests for 3 navigations, got {bots_hits}")

    # offline, the app still opens, and a message written there is sent later, also after going back
    app.page.goto(base + "/bots/chief")
    expect(app.rows).not_to_have_count(0)
    eventually(lambda: app.page.evaluate("() => caches.match('/bots-shell').then(Boolean)"), "shell assets cached")
    app.ctx.set_offline(True)
    app.box.fill("Written on the lift")
    app.box.press("Control+Enter")
    expect(app.row("Written on the lift").locator("[data-out=waiting]")).to_be_visible()
    app.page.goto(base + "/bots")
    expect(app.page.locator("[data-roster] [data-offline-banner]")).to_be_visible()
    app.page.go_back()
    expect(app.row("Written on the lift").locator("[data-out=waiting]")).to_be_visible()
    app.ctx.set_offline(False)
    eventually(lambda: int(sql("SELECT count(*) FROM bot_messages WHERE body = 'Written on the lift'")[0][0]) == 1, "the offline message is sent once", 20)
    app.ctx.close()


# A chat that is on the device opens in less than this, in ms.
AT_ONCE = 500


def processor(app, does):
    """What does() gives, and the ms of processor time that the page's main thread took for it: other programs on the computer add nothing to that."""
    cdp = app.ctx.new_cdp_session(app.page)
    cdp.send("Performance.enable", {"timeDomain": "threadTicks"})  # counts from here, or from the new process that a load begins
    got = does()
    took = {m["name"]: m["value"] for m in cdp.send("Performance.getMetrics")["metrics"]}["TaskDuration"] * 1000
    cdp.detach()
    return got, took


def starved(app):
    """How many times longer than its processor time a fixed piece of work takes in the page now: 1 on a computer that has nothing else to do."""
    clock, own = processor(app, lambda: app.page.evaluate("() => { const at = performance.now(); let x = 0; for (let i = 0; i < 1.5e8; i++) x = (x + i) | 0; return performance.now() - at + 0 * x; }"))
    return max(1, clock / own)


def at_once(app, what, ms, own, loading, answers):
    """Whether a chat on the device was shown at once: ms by the clock is under AT_ONCE. On a computer too busy for that it may be more
    only if nothing but the computer was slow. So the page's own processor time (own) is under AT_ONCE; no answer to what it asked
    could have come before (answers: the ms for which the test's server holds each); it never said Loading; and it took no longer
    than the computer is slower now, or a page that merely waits would pass."""
    if ms < AT_ONCE:
        return True
    times = starved(app)
    ok = own < AT_ONCE and ms < answers and not loading and ms / times < AT_ONCE
    print(f"BUSY COMPUTER {what}: {ms:.0f} ms by the clock, {own:.0f} ms of processor time, the computer {times:.1f} times slower, answers held {answers} ms, Loading shown: {loading}: {'at once' if ok else 'TOO SLOW'}")
    return ok


def ask(app, path):
    """Opens path anew, and answers what showed: ms from the navigation's start until a message was painted, and whether an offline notice ever was."""
    app.page.goto(base + path, wait_until="commit")
    app.page.evaluate("window.samePage = true")
    app.page.wait_for_function("window.look.shownBy")
    return app.page.evaluate("window.look")


def soon(app, path, answers):
    """The first of up to three openings of path that is at once, in ms: a busy host can make any one of them late. answers is for how many ms the test's server holds each answer."""
    took = []
    while len(took) < 3:
        app.page.goto("about:blank")
        if took:  # what the opening before asked for has the browser's six connections until it is answered: the next would wait for those, not only for the server
            quiet = lambda: not control("held") and not app.page.wait_for_timeout(200) and not control("held")  # what waited for a connection in the browser comes as soon as one is free
            eventually(quiet, "all that the opening before asked for has ended", 60)
        look, own = processor(app, lambda: ask(app, path))
        took.append(look["shownBy"])
        if at_once(app, path, took[-1], own, look["loading"], answers):
            return took[-1]
    check(False, f"{path} took {took} ms")


def dropped_requests(since=0):
    """In words, whether the browser dropped requests because the computer's network changed (browser_help.network_changes, from since on)."""
    dropped = browser_help.network_changes[since:]
    if not dropped:
        return "no change of the computer's network was recorded"
    return f"the computer's network changed, and the browser dropped {len(dropped)} requests for it: {'; '.join(dropped[:10])}"


def says_network(part):
    """A failure of part says whether the computer's network changed during it, also when it did not."""
    def told(browser):
        try:
            part(browser)
        except Exception:
            print(f"FAILED {part.__name__}: during it {dropped_requests()}")
            raise
    return told


@says_network
def device(browser):
    """A chat saved on the device opens from there at once, whatever the server does, and is live once it answers; it is
    gone as soon as the server says that nobody, or somebody else, is signed in. What was written stays."""
    chief = main_thread("chief")
    api("POST", "/api/bots/chief/read")

    def opened():
        app = App(browser, f"{ROOT}/chief", **PHONE)
        app.page.add_init_script(f"({LOOK})()")
        app.page.add_init_script("""addEventListener('DOMContentLoaded', () => new MutationObserver(() => {
            if (document.querySelector('[data-offline-banner]')) window.saidOffline = true;
            const says = document.querySelector('section[data-shown] [data-status]')?.textContent, said = window.said ??= [];
            if (says === 'Reconnecting…') window.saidOffline = true;
            if (says && says !== said.at(-1)?.[1]) said.push([performance.now(), says]);
        }).observe(document.body, { childList: true, subtree: true, characterData: true }));""")
        expect(app.row("Answer 40.")).to_have_count(1)
        kept_chat(app, "chief")
        return app

    app = opened()
    local = lambda: app.page.evaluate("() => Object.keys(localStorage).filter(k => k.startsWith('bots-next:'))")
    drafts = lambda: app.page.evaluate("() => Object.entries(localStorage).filter(([k]) => /^bots-next:(draft|out):/.test(k)).map(([, v]) => v).join()")

    # the server takes 10 s for each answer
    def slow_server(meanwhile, written):
        app.page.goto("about:blank")  # which saves what was read
        control("say", thread=chief, text=meanwhile)
        control("lag", ms=10000)
        began = time.monotonic()
        print(f"shown after {soon(app, f'{ROOT}/chief', 10000):.0f} ms with the server 10 s away")
        app.box.fill(written)
        app.chat.get_by_role("button", name="Send").tap()
        app.box.fill("half a thought")
        app.page.wait_for_timeout(6000)  # nothing may happen: past what a hung server is given on another page
        said = app.page.evaluate("window.said")
        check(said[0][1] == "Updating…" and all(at > 9500 for at, _ in said[1:]), f"while the server had not answered, it said {said}")
        check(app.page.evaluate("!window.saidOffline"), "it said it was offline")
        expect(app.chat.get_by_role("button", name="Bot settings")).to_be_enabled()
        expect(app.row(meanwhile)).to_have_count(1, timeout=20000)
        check(time.monotonic() - began > 9, "the server was not slow")
        control("lag", ms=0)
        expect(app.row(written)).to_have_attribute("data-kind", "message", timeout=20000)
        check(app.page.evaluate("!window.saidOffline"), "it said it was offline")
        check(int(sql(f"SELECT count(*) FROM bot_messages WHERE body = '{written}'")[0][0]) == 1, "sent once")
        check(app.box.input_value() == "half a thought", "the draft is kept")

    began_with, words = len(browser_help.network_changes), "Written before the server answered"
    try:
        slow_server("Said meanwhile", words)
    except AssertionError as err:
        # A request that the browser itself drops, as the computer's network changes, fails as if the server were away, and the page
        # is right to say so. Only then is the scene done again, once, in a new browser with other messages. A page that says so by
        # itself fails.
        if not browser_help.network_changes[began_with:] or not app.page.evaluate("window.saidOffline"):
            raise
        print(f"DONE ONCE MORE: the scene of the slow server failed ({str(err).splitlines()[0]}), and during it {dropped_requests(began_with)}")
        control("lag", ms=0)
        control("up")
        control("sql", q="UPDATE credentials SET expires_at = now() + interval '1 day' WHERE kind = 'session'")
        if app.row(words).count():  # what was written is sent all the same, and once
            expect(app.row(words)).to_have_attribute("data-kind", "message", timeout=30000)
            check(int(sql(f"SELECT count(*) FROM bot_messages WHERE body = '{words}'")[0][0]) == 1, "sent once, though requests were dropped")
        check(not app.errors, f"page errors: {app.errors}")
        app.ctx.close()
        app = opened()
        slow_server("Said in the second try", "Written in the second try")
    # what the page of the server has is here too: its menu, dictation, presets, and what needs the reader
    expect(app.chat.get_by_role("button", name="Dictate")).to_be_visible()
    control("propose", bot="chief", summary="Tidy the example shelf")
    app.chat.get_by_role("button", name="Back to Bots").tap()
    expect(app.page.locator("[data-roster] li[data-need]")).not_to_have_count(0)
    app.page.locator("#nav-sw-btn").tap()
    expect(app.page.locator("#nav-menu").get_by_role("link", name="Workflows")).to_be_visible()
    app.page.keyboard.press("Escape")
    app.page.get_by_role("button", name="New bot").first.tap()
    expect(app.page.get_by_role("dialog", name="Create new Bot").get_by_text("Chief of staff").first).to_be_attached()

    # what is not a saved chat comes from the server: its page has the data in it
    from_server = lambda: app.page.evaluate("Boolean(document.getElementById('bots-next-data'))")
    named = sql(f"SELECT id FROM bot_messages WHERE thread_id = '{chief}' AND body = 'Question 21'")[0][0]
    gone = sql(f"SELECT min(id) FROM bot_messages WHERE thread_id = '{main_thread('scout')}'")[0][0]
    for path, server in [(ROOT, True), (f"{ROOT}?about=1", True), (f"{ROOT}/channels", True), (f"{ROOT}/chief/pages/weekly-plan", True), (f"{ROOT}/helper", True),
                         (f"{ROOT}/chief?message={gone}", True), (f"{ROOT}/chief?message={named}", False), (f"{ROOT}/chief", False)]:
        app.page.goto(base + path)
        check(from_server() is server, f"{path} came from the {'device' if server else 'server'}")
        if "message=" in path and not server:
            expect(app.row("Question 21")).to_be_in_viewport()

    # offline, it says so at once, and what is written waits
    app.live()
    app.ctx.set_offline(True)
    soon(app, f"{ROOT}/chief", float("inf"))  # there is no connection
    expect(app.chat.locator("[data-offline-banner]")).to_contain_text("Offline. Last updated", timeout=1000)
    check(app.box.input_value() == "half a thought", "the draft is kept offline")
    app.box.fill("Written offline")
    app.chat.get_by_role("button", name="Send").tap()
    expect(app.row("Written offline").locator("[data-out=waiting]")).to_be_visible()
    app.box.fill("another thought")

    # the server is away, though the phone has a connection: it says so too
    control("down")
    app.ctx.set_offline(False)
    ask(app, f"{ROOT}/chief")
    expect(app.chat.locator("[data-offline-banner]")).to_contain_text("Offline. Last updated", timeout=3000)
    expect(app.row("Written offline").locator("[data-out=waiting]")).to_be_visible()

    # signed out elsewhere: the chat goes, sign-in shows, nothing of the chats stays but the reader's own words
    control("sql", q="CREATE TABLE signed_out AS SELECT * FROM credentials WHERE kind = 'session'; DELETE FROM credentials WHERE kind = 'session'")
    control("up")
    app.page.goto(base + f"{ROOT}/chief", wait_until="commit")
    app.page.wait_for_url(re.compile(r"/login\?next=%2Fbots%2Fchief$"), timeout=10000)
    check(not [k for k in local() if ":cache:" in k], f"left behind: {local()}")
    check(not app.page.evaluate("async () => (await (await caches.open('intelligence-shell-v1')).keys()).some(r => r.url.includes('has_copy'))"), "the chats are still said to be saved")
    check("Written offline" in drafts() and "another thought" in drafts(), f"the reader's words: {drafts()}")
    control("sql", q="INSERT INTO credentials SELECT * FROM signed_out")
    app.page.goto(base + f"{ROOT}/chief")
    expect(app.row("Written offline")).to_have_attribute("data-kind", "message", timeout=10000)
    eventually(lambda: app.box.input_value() == "another thought", "the draft is back")

    # another account signs in on the same device: the saved chat goes, and what the server says of the address shows
    kept_chat(app, "chief")
    app.box.fill("a third thought")
    eventually(lambda: "a third thought" in drafts(), "the draft is on the device")
    app.page.goto("about:blank")
    app.ctx.add_cookies([{"name": cookie_name, "value": control("other"), "url": base}])
    app.page.goto(base + f"{ROOT}/chief", wait_until="commit")
    expect(app.page.locator("body")).to_contain_text("404 page not found")  # which waits across the loading of the page again
    check(app.page.locator("article").count() == 0, "a chat of the other account shows")
    check(not [k for k in local() if ":cache:" in k], f"left behind: {local()}")
    check("a third thought" in drafts(), "the first reader's draft")
    check(not app.errors, f"page errors: {app.errors}")
    app.ctx.close()


# from the first message shown on: whether ever a frame had none, and what the header said until the message that the address names was there
NOTICE = """() => {
    const seen = window.seen = { gaps: 0, said: [], at: 0 }, want = new URL(location.href).searchParams.get('message');
    const frame = () => {
        const chat = document.querySelector('section[data-shown]'), rows = chat?.querySelectorAll('article[data-message-id]').length ?? 0;
        if (rows) seen.at ||= performance.now();
        if (seen.at && !rows) seen.gaps++;
        const there = [...chat?.querySelectorAll('article[data-message-id]') ?? []].some(a => a.dataset.messageId === want);
        const says = chat?.querySelector('[data-updating], [data-status]')?.textContent ?? '';
        if (rows && !there && seen.said.at(-1) !== says) seen.said.push(says);
        requestAnimationFrame(frame);
    };
    requestAnimationFrame(frame);
}"""


def notice(browser):
    """A new message's notice opens its chat from the device at once, though the message is not saved there: what is saved shows as not
    up to date, nothing counts as read, and the message is gone to once it is here. One that never comes is said not to have loaded."""
    chief = main_thread("chief")
    api("POST", "/api/bots/chief/read")
    app = App(browser, f"{ROOT}/chief", **PHONE)
    app.page.add_init_script(f"({LOOK})()")
    app.page.add_init_script(f"({NOTICE})()")
    expect(app.row("Answer 40.")).to_have_count(1)
    kept_chat(app, "chief")
    reads = []
    app.page.on("request", lambda r: reads.append(r.url) if r.url.endswith("/read") else None)
    unread = lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'chief'")[0][0]
    row = app.chat.locator("article[data-message-id]")
    for address in [f"{ROOT}/chief?", f"{ROOT}/chief?thread={chief}&"]:
        app.page.goto("about:blank")  # which saves what was read
        reads.clear()
        was = sql(f"SELECT max(id) FROM bot_messages WHERE thread_id = '{chief}'")[0][0]
        long = "\n\n".join(f"Line {n} of the news" for n in range(60))  # more than a screen follows its start
        control("say", thread=chief, text=f"The shelf is tidy.\n\n{long}")
        new = sql(f"SELECT max(id) FROM bot_messages WHERE thread_id = '{chief}'")[0][0]
        control("lag", ms=5000)
        print(f"{address}: shown after {soon(app, f'{address}message={new}', 5000):.0f} ms with the server 5 s away")
        check(app.page.evaluate("document.getElementById('bots-next').dataset.offlineShell") == "saved", "it is not the static page")
        expect(app.chat.locator("[data-status]")).to_have_text("Updating…")
        expect(app.chat.locator(f"article[data-message-id='{was}']")).to_have_count(1)
        expect(app.chat.locator(f"article[data-message-id='{new}']")).to_have_count(0)
        app.page.evaluate("window.dispatchEvent(new Event('focus'))")
        shoot(app, "notice-updating")
        check(not reads and unread() == 1, f"read before it was here: {reads}, {unread()} unread")
        expect(app.chat.locator(f"article[data-message-id='{new}']")).to_have_count(1, timeout=30000)
        control("lag", ms=0)
        app.live()
        top = app.chat.locator(f"article[data-message-id='{new}']").evaluate("a => a.getBoundingClientRect().top - a.closest('[data-chat]').getBoundingClientRect().top")
        check(0 <= top <= 120, f"the message's start is {top} px below the chat's top")
        expect(app.chat.locator("[data-jump]")).to_have_count(0)
        seen = app.page.evaluate("window.seen")
        check(seen["gaps"] == 0 and seen["said"][0] == "Updating…" and set(seen["said"]) <= {"Updating…", "Reconnecting…"}, f"on the way it was {seen}")
        app.until(lambda: unread() == 0, "read once it is here")
        eventually(lambda: new in app.page.evaluate("async () => (await (await caches.match('/__offline_has_copy')).json()).chats.flatMap(c => c.messages)"), "the new message is saved")
    # one that is not there, as when it was deleted, or the id is wrong
    app.page.goto("about:blank")
    ask(app, f"{ROOT}/chief?message={new + 100000}")
    check(app.page.evaluate("document.getElementById('bots-next').dataset.offlineShell") == "saved", "it is not the static page")
    app.live()
    expect(app.chat.locator("[data-jump]")).to_contain_text("That message did not load.")
    expect(row).not_to_have_count(0)
    check(not app.errors, f"page errors: {app.errors}")
    app.ctx.close()


def kept_chat(app, slug):
    """Waits until the static page and slug's chat are kept, as the service worker sees it."""
    kept = lambda: app.page.evaluate("""async () => [Boolean(await caches.match('/bots-shell')), ((await (await caches.match('/__offline_has_copy'))?.json())?.chats ?? []).flatMap(c => c.bots)]""")
    try:
        eventually(lambda: kept()[0] and slug in kept()[1], f"{slug} is kept")
    except AssertionError as err:
        raise AssertionError(f"{err}: the static page and the chats of {kept()} are") from None


def deployed(browser):
    """After a deploy a saved chat opens with the version there was, whole, and works; the next time with the new one, whole."""
    app = App(browser, f"{ROOT}/chief", **PHONE)
    expect(app.row("Answer 40.")).to_have_count(1)
    kept_chat(app, "chief")
    # the static page the browser keeps, which names the version of each of its files; what it opens next is that
    kept = lambda: app.page.evaluate("async () => (await caches.match('/bots-shell'))?.text()")
    on_device = lambda words: app.page.evaluate("words => Object.entries(localStorage).some(([k, v]) => k.startsWith('bots-next:draft:') && v.includes(words))", words)
    app.box.fill("half a thought")
    eventually(lambda: on_device("half a thought"), "the draft is on the device")
    first = kept()
    version = lambda: app.page.evaluate("""() => [document.documentElement.dataset.js ?? '1', getComputedStyle(document.documentElement).getPropertyValue('--css').trim() || '1']""")
    loads = []
    app.page.on("framenavigated", lambda f: loads.append(f.url) if f == app.page.main_frame else None)
    app.page.goto("about:blank")  # a page that is open has the browser fetch the new version when it is idle, so the next would open with that
    loads.clear()
    control("deploy", version=2)
    app.page.goto(base + f"{ROOT}/chief")
    app.page.evaluate("window.samePage = true")
    check(version() == ["1", "1"], f"opened with {version()}")
    expect(app.chat.locator("[data-updating]")).to_have_count(0)
    app.page.wait_for_timeout(500)  # nothing may happen: the page is not loaded again
    check(len(loads) == 1 and app.page.evaluate("window.samePage === true"), f"it was loaded again: {loads}")
    # the old script goes on with the new server
    control("say", thread=main_thread("chief"), text="News after the deploy")
    expect(app.row("News after the deploy")).to_have_count(1)
    check(app.box.input_value() == "half a thought", "the draft")
    eventually(lambda: kept() != first, "the new version is kept, for the next time")
    app.ctx.set_offline(True)
    app.box.fill("Written across versions")
    app.box.press("Control+Enter")
    expect(app.row("Written across versions").locator("[data-out=waiting]")).to_be_visible()
    app.box.fill("another half")
    eventually(lambda: on_device("another half"), "the draft is on the device")
    app.page.goto("about:blank")
    app.ctx.set_offline(False)
    app.page.goto(base + f"{ROOT}/chief")
    app.page.evaluate("window.samePage = true")
    check(version() == ["2", "2"], f"the next time, opened with {version()}")
    expect(app.row("Written across versions")).to_have_attribute("data-kind", "message", timeout=10000)
    check(app.box.input_value() == "another half", "the draft")
    # opened right after one another, and closed at once, it is still one version each time, and soon the new one
    second = kept()
    app.page.goto("about:blank")  # as above
    control("deploy", version=3)
    seen = []
    for n in range(6):
        if n == 5:  # by then the browser is to have the new version, however long it took to fetch it
            app.page.goto(base + "/account")  # a page that asks for nothing of it
            eventually(lambda: kept() != second, "the newest version is kept")
        app.page.goto(base + f"{ROOT}/chief")
        seen.append(version())
        app.page.goto("about:blank")
        app.page.wait_for_timeout(100)  # the time that is tested: how soon it is opened again
    check(all(js == css for js, css in seen), f"mixed: {seen}")
    check(seen[0] == ["2", "2"] and seen[-1] == ["3", "3"], f"versions: {seen}")
    # one whose files are kept neither here nor there starts over, once, with the server's
    eventually(lambda: not control("held"), "the browser has fetched all it was at")  # else it may keep the new version over what is put there below
    control("deploy", version=4)
    app.page.evaluate("1")
    app.page.goto(base + "/account")
    app.page.evaluate("""async () => { const c = await caches.open('intelligence-shell-v1');
        window.kept = await c.match('/bots-shell').then(r => r.text());
        const html = window.kept.replaceAll(/shell=[0-9a-f]{16}/g, 'shell=0000000000000000');
        await c.put('/bots-shell', new Response(html, { headers: { 'Content-Type': 'text/html' } }));
        for (const m of html.matchAll(/"(\\/[\\w.-]+\\?shell=0{16})"/g)) if (!m[1].includes('bots_next.js')) await c.put(m[1], new Response(''));
        await c.put('/bots_next.js?shell=0000000000000000', new Response("caches.delete('intelligence-shell-v1').then(() => { const s = document.createElement('script'); s.src = '/bots_next.js?shell=0000000000000000'; document.head.append(s); })")); }""")
    loads.clear()
    app.page.goto(base + f"{ROOT}/chief")
    expect(app.rows).not_to_have_count(0)
    check(version() == ["4", "4"] and len(loads) == 2, f"opened with {version()} after {loads}")
    check(app.box.input_value() == "another half", "the draft")
    check(not app.errors, f"page errors: {app.errors}")
    app.ctx.close()


def newest_first(browser):
    """A chat of 100 long messages draws its newest rows first and the rest after, without moving what is read."""
    scout = main_thread("scout")
    control("sql", q=f"""INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
        SELECT account_id, bot_id, id, 'bot', 'bot', 'seed', 'Report ' || n || E'.\n\n' || repeat(E'- A line of the example report that goes on for a while.\n', 25), now() + n * interval '1 second' - interval '1 hour'
        FROM bot_threads, generate_series(1, 100) n WHERE id = '{scout}' ORDER BY n""")
    api("POST", "/api/bots/scout/read")
    app = App(browser, f"{ROOT}/chief", **PHONE)
    expect(app.row("Answer 40.")).to_have_count(1)
    for saved in (False, True):
        app.page.goto(base + ROOT)
        # what is on screen from the first row on, frame by frame; a third of a second in, the reader scrolls up a little
        app.page.evaluate("""up => { window.frames = []; const look = () => {
            const b = document.querySelector('section[data-shown] [data-chat]'), rows = b ? b.querySelectorAll('article') : [];
            if (rows.length) {
                const box = b.getBoundingClientRect(), low = [...rows].find(r => r.getBoundingClientRect().bottom > box.top + 200);
                window.frames.push([rows.length, low.dataset.messageId, Math.round(low.getBoundingClientRect().top - box.top)]);
                if (window.frames.length === 2) b.scrollTop -= up;
            }
            if (window.frames.at(-1)?.[0] !== 100) requestAnimationFrame(look); else window.whole = true; };
            requestAnimationFrame(look); }""", 300 if saved else 0)
        app.roster("scout").locator("a").tap()
        app.page.wait_for_function("window.whole")
        frames = app.page.evaluate("window.frames")
        check(frames[0][0] < 40, f"drew {frames[0][0]} rows first")
        where = {tuple(f[1:]) for f in frames[3:]}
        check(len({m for m, _ in where}) == 1 and max(y for _, y in where) - min(y for _, y in where) <= 1, f"what is read moved while the rest was drawn: {where}")
        if not saved:  # the second time it is there from the first
            eventually(lambda: app.page.evaluate("Object.entries(localStorage).some(([k, v]) => k.startsWith('bots-next:cache:thread:') && v.includes('Report 100.'))"), "the chat is saved")
    app.page.locator("section[data-shown] [data-to-end]").tap()
    expect(app.row("Report 100.")).to_be_in_viewport()
    check(not app.errors, f"page errors: {app.errors}")
    app.ctx.close()


def ahead(browser):
    """Other chats are saved once the open one is ready, marking nothing read, so each opens from there at once."""
    _, goal = add_goal("scout", "Plan a walk", "active")
    control("say", thread=goal, text="The path by the lake is open.")
    control("say", thread=main_thread("scout"), text="Unread in Scout")
    unread = lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'scout'")[0][0]
    initial = int(unread())
    app = App(browser, f"{ROOT}/chief", **PHONE)
    expect(app.row("Answer 40.")).to_have_count(1)
    kept_chat(app, "scout")
    saved = lambda: app.page.evaluate("() => JSON.parse(localStorage.getItem('bots-next:cache:meta')).threads.map(t => t.threadId)")
    eventually(lambda: goal in saved() and main_thread("scout") in saved(), "both Scout chats saved")
    check(initial >= 2 and int(unread()) == initial, f"{unread()} unread in Scout")
    check(main_thread("helper") not in saved(), "a paused bot's chat is saved too")
    # it stays up to date
    control("say", thread=main_thread("scout"), text="And another")
    app.page.evaluate("Date.now = (now => () => now() + 61_000)(Date.now)")
    control("say", thread=main_thread("scout"), text="And a third")
    eventually(lambda: "And a third" in app.page.evaluate("() => Object.values(localStorage).join()"), "what was said since is saved", 15)
    check(int(unread()) == initial + 2, f"{unread()} unread in Scout")
    # opened for the first time, it shows at once and with no wait for its stream
    app.page.add_init_script(f"({LOOK})()")
    control("lag", ms=3000)
    soon(app, f"{ROOT}/scout", 3000)
    control("lag", ms=0)
    expect(app.row("And a third")).to_be_visible()
    eventually(lambda: int(unread()) == 0, "read once it is live")
    eventually(lambda: sql("SELECT opened, source FROM bot_chat_openings ORDER BY id DESC LIMIT 1") == [["load", "saved"]], "recorded as a load from a saved copy")
    app.chat.get_by_role("button", name="Scout: threads").tap()
    app.page.locator(f'[data-thread-menu] a[href*="{goal}"]').tap()
    expect(app.row("The path by the lake is open.")).to_be_visible()
    eventually(lambda: sql("SELECT opened, source FROM bot_chat_openings ORDER BY id DESC LIMIT 1") == [["switch", "saved"]], "the goal opened from its saved copy")
    check(not app.errors, f"page errors: {app.errors}")
    app.ctx.close()


def broken(browser):
    """An app that fails to draw says so with a Reload button, tries again once, and reports it without what it was drawing."""
    app = App(browser, wait=False, **PHONE)
    reports = []
    app.page.on("request", lambda r: reports.append(r.post_data_json) if r.url.endswith("/api/page-errors") else None)
    # what needs the reader cannot be read, for the first ms from when it is first drawn
    app.page.add_init_script("""(() => {
        const ms = Number(sessionStorage.getItem('broken') || 0), parse = JSON.parse;
        let first = 0;
        JSON.parse = (text, ...rest) => {
            const v = parse(text, ...rest);
            if (!v || !Array.isArray(v.items) || !('recent' in v)) return v;
            const items = v.items;
            return { ...v, get items() {
                first ||= performance.now();
                if (performance.now() - first < ms) throw new TypeError('No such thing as "the example secret" here');
                return items;
            } };
        };
    })()""")
    line = app.page.locator("[data-broken]")

    # it passes: drawn again by itself, on the same page
    app.page.evaluate("sessionStorage.setItem('broken', '300')")
    app.page.goto(base + "/bots/chief")
    app.page.evaluate("window.samePage = true")
    app.until(lambda: len(reports) >= 1, "a report")
    expect(app.rows).not_to_have_count(0)
    expect(line).to_have_count(0)
    check(app.page.evaluate("window.samePage === true"), "it was loaded again")
    check(len(reports) == 1, f"{reports}")
    check("Views < Roster" in reports[0]["component"], f"which component? {reports}")  # the first that reads the broken list

    # it does not: one line, not an empty page, and Reload once it can work
    reports.clear()
    app.page.evaluate("sessionStorage.setItem('broken', '1e9')")
    app.page.goto(base + "/bots/chief")
    expect(line).to_be_visible()
    app.until(lambda: len(reports) >= 2, "a report of each try")
    app.page.wait_for_timeout(2500)  # nothing may happen: past two more of its tries, a second apart (guard.tsx, RETRY_MS)
    check(len(reports) == 2, f"it did not stop trying: {len(reports)}")
    expect(line).to_contain_text("Bots could not be shown")
    check("example secret" not in json.dumps(reports), f"the report has what was drawn: {reports}")
    app.page.evaluate("sessionStorage.removeItem('broken')")
    line.get_by_role("button", name="Reload").click()
    expect(app.rows).not_to_have_count(0)
    expect(line).to_have_count(0)
    app.ctx.close()


def about(browser):
    """What the bots know about the owner: read, edited, kept by the primary bot, and reverted, on a wide screen and a phone."""
    for narrow in (False, True):
        size = {"viewport": {"width": 390, "height": 844}, "is_mobile": True, "has_touch": True, "device_scale_factor": 2} if narrow else {}
        shot = "phone" if narrow else "desktop"
        app = App(browser, calm=True, **size)
        roster, page = app.page.locator("[data-roster]"), app.page.locator("[data-about]")
        text, history = page.locator("[data-about-text]"), page.locator("[data-about-history]")
        roster.get_by_role("button", name="About you").click()
        check(app.page.url == base + ROOT + "?about=1", f"at {app.page.url}")
        expect(page.get_by_role("heading", name="About you")).to_be_visible()
        expect(page.locator("[data-about-subtitle]")).to_have_text("Shared across your bots — managed automatically by Chief, or edit here")
        (expect(roster).to_be_hidden if narrow else expect(roster).to_be_visible)()

        # nothing yet: how it comes to be, and a first text of the owner's own
        if not narrow:
            expect(text).to_contain_text("Tell Chief about yourself")
            page.get_by_role("button", name="Write it").click()
        else:
            page.get_by_role("button", name="Edit", exact=True).click()
        box = page.get_by_role("textbox", name="About you")
        box.fill("## At home\n\n- Lives by the sea.")
        page.get_by_role("button", name="Save").click()
        expect(text.get_by_role("heading", name="At home")).to_be_visible()
        expect(text.get_by_role("listitem")).to_have_text(["Lives by the sea."])
        expect(history.locator("[data-update]").first).to_contain_text("You")

        # the owner tells another bot something for all of them: it waits for Chief
        said = api("POST", "/api/bots/scout/messages", {"text": "Metric units please, all of you."})
        turn = control("start", thread=main_thread("scout"))
        control("host", turn=turn, path="owner-profile", body=json.dumps({"op": "note", "text": "Prefers metric units."}))
        control("finish", turn=turn, status="succeeded", error="")
        waiting = page.locator("[data-about-waiting]")
        expect(waiting).to_contain_text("Prefers metric units. (from Scout)")
        note = sql("SELECT id FROM bot_owner_profile_notes WHERE status = 'pending'")[0][0]

        # Chief adds it in its next turn, and the page follows, with who, why and what changed
        api("POST", "/api/bots/chief/messages", {"text": "Good morning."})
        turn = control("start", thread=main_thread("chief"))
        control("host", turn=turn, path="owner-profile", body=json.dumps({"op": "append", "text": "Prefers metric units.", "reason": "You asked for metric units everywhere", "notes": [note]}))
        control("finish", turn=turn, status="succeeded", error="")
        expect(text.get_by_role("listitem")).to_have_text(["Lives by the sea.", "Prefers metric units."])
        expect(waiting).to_have_count(0)
        update = history.locator("[data-update]").first
        expect(update).to_contain_text("Chief")
        expect(update).to_contain_text("You asked for metric units everywhere")
        expect(update).to_contain_text("You told Scout: “Metric units please, all of you.”")
        expect(update.locator("ins")).to_have_count(1)
        expect(update.locator("ins")).to_contain_text("Prefers metric units.")
        expect(update.locator("del")).to_have_count(0)
        check(app.page.evaluate(FITS), "the page is wider than the screen")
        if narrow:
            check(not app.page.evaluate(SMALL), f"small targets: {app.page.evaluate(SMALL)}")
        if OUT:
            app.page.screenshot(path=f"{OUT}/about-{shot}.png")

        # one click takes it out again, as an update of its own
        update.get_by_role("button", name="Revert").click()
        expect(text.get_by_role("listitem")).to_have_text(["Lives by the sea."])
        expect(app.page.locator("[data-toast]")).to_contain_text("Reverted.")
        expect(history.locator("[data-update]").first).to_contain_text("Reverted: You asked for metric units everywhere")
        expect(history.locator("[data-update]").first.locator("del")).to_contain_text("Prefers metric units.")
        check(sql("SELECT actor LIKE 'account:%' FROM bot_owner_rule_revisions ORDER BY revision DESC LIMIT 1")[0][0], "the revert is not the owner's")

        # an edit never goes over a newer text, and is never lost
        page.get_by_role("button", name="Edit", exact=True).click()
        expect(box).to_have_value("## At home\n\n- Lives by the sea.")
        box.fill("- Mine.")
        api("PUT", "/api/bots/profile", {"content": "- Newer."})
        page.get_by_role("button", name="Save").click()
        expect(page.get_by_role("alert")).to_contain_text("What you wrote is still here")
        if narrow:
            check(not app.page.evaluate(SMALL), f"small targets in the editor: {app.page.evaluate(SMALL)}")
        page.get_by_role("button", name="Back to Bots").click()
        expect(page).to_have_count(0)
        roster.get_by_role("button", name="About you").click()
        expect(box).to_have_value("- Mine.")
        app.page.once("dialog", lambda d: d.accept())
        page.get_by_role("button", name="Cancel").click()
        expect(text.get_by_role("listitem")).to_have_text(["Newer."])

        # the update whose lines a later one took: it goes with all after it
        first = history.locator("[data-update]").filter(has_text="Lives by the sea.").last
        first.get_by_role("button", name="Revert").click()
        expect(first.get_by_role("alert")).to_contain_text("changed or undone since")
        if OUT:
            app.page.screenshot(path=f"{OUT}/about-stuck-{shot}.png")
        first.get_by_role("button", name="Go back to before it").click()
        expect(history.locator("[data-update]").first).to_contain_text("and every update after it")

        # what it was told on: the owner's own message, in its chat
        history.get_by_role("link", name="Scout").first.click()
        expect(app.chat.locator("article[data-key]").filter(has_text="Metric units please").first).to_be_visible()
        check(f"message={said['id']}" in app.page.url, f"at {app.page.url}")
        app.page.go_back()
        expect(page).to_be_visible()
        page.get_by_role("button", name="Back to Bots").click()
        expect(roster).to_be_visible()
        app.done()

        # its address opens it
        api("PUT", "/api/bots/profile", {"content": "- Likes tea."})
        app = App(browser, path=ROOT + "?about=1", calm=True, **size)
        page = app.page.locator("[data-about]")
        expect(page.locator("[data-about-text]")).to_contain_text("Likes tea.")
        expect(page.locator("[data-about-subtitle]")).to_contain_text("managed automatically by Chief")
        app.done()


def owner_main(browser):
    """With "Only you and the bot in the main chat" on, other work is in the background: the main chat has posts that say why, and their answers go back."""
    scout, chief = main_thread("scout"), main_thread("chief")
    app = App(browser, f"{ROOT}/scout#settings", calm=True)
    switch = app.page.get_by_role("checkbox", name="Only you and the bot in the main chat")
    expect(switch).not_to_be_checked()
    switch.check()
    app.page.get_by_role("button", name="Save settings").click()
    eventually(lambda: sql("SELECT owner_main FROM bots WHERE slug = 'scout'")[0][0] is True, "the switch is on")
    # what was there counts as read once the server hears of it, which may be after the page would close
    eventually(lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'scout'")[0][0] == 0, "the main chat is read")
    app.done()
    back = sql("SELECT background_thread_id::text FROM bot_status WHERE slug = 'scout'")[0][0]

    # what the owner asks is in the main chat; what Chief asks is in the background
    asked = api("POST", "/api/bots/scout/messages", {"text": "What does the harbor tour cost for four?"})
    first = control("start", thread=scout)
    control("reply", turn=first, text="I will ask them and tell you here.")
    control("finish", turn=first, status="succeeded")

    def work(text, reply=""):
        api("POST", "/api/bots/chief/messages", {"text": "Please have Scout look into it."})
        ask = control("start", thread=chief)
        control("host", turn=ask, path="delegate", body=json.dumps({"to": "scout", "text": text, "noAnswer": True}))
        control("finish", turn=ask, status="succeeded")
        turn = control("start", thread=back)
        if reply:
            control("reply", turn=turn, text=reply)
        return turn

    notify = lambda turn, **n: control("host", turn=turn, path="notify", body=json.dumps(n))
    turn = work("The harbor office wrote back about the tour. Read it, and tell whoever asked.", "The tour is $96 for four, and Friday still has places. I told the owner.")
    notify(turn, title="The harbor tour is $96 for four", body="Friday at 10:00 and 14:00 still have places. Booking closes Thursday evening.", reason="asked", asked=asked["id"])
    control("finish", turn=turn, status="succeeded")
    turn = work("The van for Saturday is not confirmed. Check it.", "The rental office needs the form today, so I asked the owner.")
    notify(turn, title="The van is lost unless the form is sent today", body="The office closes at 18:00. The form is ready: it only needs your signature.", reason="urgent")
    control("finish", turn=turn, status="succeeded")
    turn = work("Book the picnic place for the example team.")
    notify(turn, title="Which place for the picnic?", body="**Maple Park** is free and 10 minutes away. **The boathouse** has a roof, for $60.\n\nI would take the boathouse: rain is likely.", reason="decision", new=True, kind="money")
    control("finish", turn=turn, status="succeeded")
    turn = work("Pick the picnic music.")
    notify(turn, title="Which music?", body="Jazz or folk?", reason="decision", new=True, kind="money")  # it waits behind the first

    # Chief's advice on a request, from its background, stands beside the decision
    api("POST", "/api/bots/chief/messages", {"text": "Look at what waits."})
    turn = control("start", thread=chief)
    request = sql("SELECT id::text FROM needs_you WHERE kind = 'permission' AND NOT from_primary_bot LIMIT 1")[0][0]
    control("host", turn=turn, path="advise", body=json.dumps({"id": request, "revision": 0, "verdict": "look_first", "reason": "It covers every run, not only this deploy."}))
    control("finish", turn=turn, status="succeeded")

    for name, screen in [("phone", PHONE), ("desktop", {})]:
        app = App(browser, calm=True, **screen)
        row = app.roster("scout")
        expect(row.locator("[data-preview]")).to_contain_text("Which place for the picnic?")
        need = app.page.locator("[data-need=decision]")
        expect(need).to_have_count(1)
        expect(need.locator("[data-ask]")).to_contain_text("Which place for the picnic? Maple Park is free")
        expect(need.locator("[data-more-waiting]")).to_have_text("1 more waits")
        expect(need.locator("[data-advice]")).to_have_count(0)
        permission = app.page.locator(f'[data-need=permission][data-need-id="{request}"]')
        expect(review_app(permission).locator("[data-advice]")).to_have_text("Chief: Look first. It covers every run, not only this deploy.")
        if name == "phone":
            expect(row.locator("[data-unread]")).to_have_text("4")  # its answer and three posts, none from the background
        if OUT:
            app.page.screenshot(path=f"{OUT}/bot-list-{name}.png")
        app.open("scout")
        posts = app.chat.locator("[data-post]")
        expect(posts).to_have_count(3)
        check([p.get_attribute("data-post") for p in posts.all()] == ["asked", "urgent", "decision"], "the posts")
        expect(app.chat.locator("[data-background-line]")).to_contain_text("Working in the background")
        expect(app.row("The van for Saturday is not confirmed")).to_have_count(0)
        expect(app.chat.locator("[data-answering]")).to_have_count(0)  # until Answer is tapped
        check(app.page.evaluate(FITS), "the page is wider than the screen")
        if OUT:
            app.still()
            app.page.screenshot(path=f"{OUT}/main-chat-{name}.png")
            app.chat.locator("[data-chat]").evaluate("e => e.scrollTo(0, e.scrollHeight)")
            app.still()
            app.page.screenshot(path=f"{OUT}/main-chat-end-{name}.png")
            posts.nth(0).scroll_into_view_if_needed()
            app.chat.locator("[data-chat]").evaluate("e => e.scrollTo(0, 0)")
            app.still()
            app.page.screenshot(path=f"{OUT}/main-chat-top-{name}.png")

        # the message it is about, where it is; and back
        posts.nth(2).get_by_role("link", name="See the background").click()
        expect(app.chat).to_have_attribute("data-pane", back)
        expect(app.row("Book the picnic place")).to_have_attribute("data-highlighted", "true")
        expect(app.rows.filter(has_text="messages")).to_have_count(0)  # nothing is folded there
        expect(app.row("The tour is $96 for four, and Friday")).to_be_visible()
        expect(app.chat.locator("[data-answering]")).to_have_count(0)
        check(app.page.evaluate(FITS), "the page is wider than the screen")
        if OUT:
            expect(app.row("Book the picnic place")).not_to_have_attribute("data-highlighted", "true")
            app.still()
            app.page.screenshot(path=f"{OUT}/background-{name}.png")
        app.chat.get_by_role("link", name="Main chat").click()
        expect(app.chat).to_have_attribute("data-pane", scout)

        # the quiet line and the thread menu open it too
        app.chat.locator("[data-background-line]").click()
        expect(app.chat).to_have_attribute("data-pane", back)
        app.chat.get_by_role("button", name="Scout: threads").click()
        menu = app.page.locator("[data-thread-menu]")
        expect(menu.get_by_role("link").nth(1)).to_contain_text("Background")
        if OUT:
            app.page.screenshot(path=f"{OUT}/thread-menu-{name}.png")
        menu.get_by_role("link").filter(has_text="Main").click()
        expect(app.chat).to_have_attribute("data-pane", scout)

        # what they asked for links to their words
        posts.nth(0).get_by_role("link", name="What does the harbor tour cost").click()
        expect(app.row("What does the harbor tour cost for four?").first).to_have_attribute("data-highlighted", "true")
        app.done()

    # reading the main chat read it all, though the background got more since
    eventually(lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'scout'")[0][0] == 0, "read")

    # words just typed are an ordinary message; a tap on Answer, in the list or on the post, has them go to the thread that asked
    app = App(browser, f"{ROOT}/scout", calm=True, **PHONE)
    app.box.fill("Is it raining now?")
    app.chat.get_by_role("button", name="Send").click()
    expect(app.row("Is it raining now?")).to_have_attribute("data-kind", "message")
    chat = control("start", thread=scout)
    control("reply", turn=chat, text="Not yet. It starts at about three.")
    control("finish", turn=chat, status="succeeded")
    app.page.goto(base + "/bots")
    app.page.evaluate("window.samePage = true")
    app.rested()
    app.page.locator("[data-need=decision]").get_by_role("button", name="Answer").click()
    answering = app.chat.locator("[data-answering]")
    expect(answering).to_contain_text("Which place for the picnic?")
    expect(app.box).to_be_focused()
    app.chat.get_by_role("button", name="Do not answer this post").click()
    expect(answering).to_have_count(0)
    decision = app.chat.locator("[data-post=decision]").first
    expect(decision).to_have_attribute("data-post-status", "posted")
    decision.get_by_role("button", name="Answer").click()
    expect(answering).to_contain_text("Which place for the picnic?")
    expect(app.box).to_be_focused()
    if OUT:
        app.still()
        app.page.screenshot(path=f"{OUT}/answering-phone.png")
    app.box.fill("The boathouse, please.")
    app.chat.get_by_role("button", name="Send").click()
    expect(decision).to_have_attribute("data-post-status", "answered")
    expect(app.chat.locator("[data-answering]")).to_have_count(0)
    got = sql(f"SELECT body FROM bot_messages WHERE thread_id = '{back}' AND copy_of_message_id IS NOT NULL")
    check(got == [["The boathouse, please."]], f"passed on: {got}")
    expect(decision).to_contain_text("Answered")
    idle = sql(f"SELECT count(*) FROM bot_turns WHERE thread_id = '{scout}' AND status IN ('queued', 'starting', 'running')")
    check(int(idle[0][0]) == 0, "the answer needs nothing more in the main chat, and starts no turn there")
    control("pass")
    expect(app.row("Which music?")).to_be_visible()  # the next decision
    if OUT:
        app.still()
        app.page.screenshot(path=f"{OUT}/answered-phone.png")
    app.chat.locator("[data-background-line]").click()
    copy = app.row("The boathouse, please.")
    expect(copy).to_have_attribute("data-role", "user")
    copy.get_by_role("link", name="Your answer in the main chat").click()
    expect(app.chat).to_have_attribute("data-pane", scout)

    # an urgent post takes a reply too, and a search finds the background where it is
    app.chat.locator("[data-post=urgent]").get_by_role("button", name="Reply").click()
    app.box.fill("Signed and sent.")
    app.chat.get_by_role("button", name="Send").click()
    expect(app.chat.locator("[data-post=urgent]")).to_have_attribute("data-post-status", "answered")
    app.done()
    app = App(browser, calm=True)
    app.page.get_by_role("searchbox", name="Search bots").fill("van for Saturday")
    app.page.locator("[data-search-message]").first.locator("a").click()
    expect(app.chat).to_have_attribute("data-pane", back)

    # a decision the owner will not answer is dismissed, in the list as on the post
    app.page.goto(f"{base}{ROOT}/scout")
    app.page.evaluate("window.samePage = true")
    app.page.get_by_role("searchbox", name="Search bots").fill("")
    need = app.page.locator("[data-need=decision]")
    expect(need).to_contain_text("Which music?")
    expect(need.locator("[data-more-waiting]")).to_have_count(0)
    app.rested()
    need.get_by_role("button", name="Dismiss").click()
    expect(app.chat.locator("[data-post=decision]").last).to_have_attribute("data-post-status", "dismissed")
    expect(need).to_have_count(0)
    expect(app.chat.locator("[data-answering]")).to_have_count(0)

    # off again: nothing is gone
    before = sql("SELECT count(*) FROM bot_messages m JOIN bots b ON b.id = m.bot_id WHERE b.slug = 'scout'")
    api("PUT", "/api/bots/scout", {"ownerMain": False})
    expect(app.chat.locator("[data-background-line]")).to_have_count(0)
    check(before == sql("SELECT count(*) FROM bot_messages m JOIN bots b ON b.id = m.bot_id WHERE b.slug = 'scout'"), "messages")
    app.done()


def requests(browser):
    """A bot's question about a request that waits by itself is one row, the request's own with the bot's words, and its post in the
    chat has the request's buttons. Settled anywhere, both go, the post says what came of it, and the next question comes up."""
    settle_all()
    api("PUT", "/api/bots/scout", {"ownerMain": True})
    main = main_thread("scout")
    back = sql("SELECT background_thread_id::text FROM bot_status WHERE slug = 'scout'")[0][0]
    for screen, size in [("phone", TALL), ("desktop", {})]:
        app = App(browser, calm=True, **size)
        page = app.page
        press = lambda button: (app.rested(), button.tap() if size else button.click())  # a tap just after the rows moved is not taken
        shot = lambda name: OUT and (app.still(), page.screenshot(path=f"{OUT}/{screen}-{name}.png"))
        asks = page.locator("[data-needs] li[data-need]")

        def ask(title, body, request=""):
            api("POST", "/api/bots/scout/messages", {"text": "Look after the garden.", "threadId": back})
            turn = control("start", thread=back)
            control("host", turn=turn, path="notify", body=json.dumps({"title": title, "body": body, "reason": "decision", "new": True, "kind": "money", **({"request": request} if request else {})}))
            control("finish", turn=turn, status="succeeded")

        def fits(what):
            check(page.evaluate(FITS), f"{what}: the page is wider than the screen")
            small = page.locator("[data-need] button, [data-need] a[data-review], [data-post-request] button, [data-post-request] a").evaluate_all(
                "list => list.filter(e => e.offsetParent).map(e => [e.innerText, e.getBoundingClientRect().height])")
            check(not size or all(h >= 44 for _, h in small), f"{what}: touch targets {small}")

        lines = [f"Print sign {i} for vegetable bed {i}." for i in range(1, 13)]
        signs = propose_run(f"Print the garden signs ({screen})", prompt="\n".join(lines) + "\n\nUse the weatherproof card, and leave the back blank so that they can be turned next year.")
        labels = propose_run(f"Order plant labels ({screen})")
        # the first names no request, but links to it; the second names it
        ask("Print the new signs?", f"The old ones cannot be read any more. Twelve cost 30, and are ready by Friday. I would do it before the open day. [The proposal]({base}/workflow-proposals/{signs})")
        ask("Order the labels too?", "Forty cost 18, and the seedlings need them this week.", labels)
        expect(asks).to_have_count(2, timeout=6000)
        row = page.locator(f"li[data-need-id='{signs}']")
        expect(row).to_have_attribute("data-need", "proposal")
        expect(review_app(row).locator("[data-whole]")).to_contain_text(f"Print the garden signs ({screen})")
        expect(row.locator("[data-post-words]")).to_contain_text("Print the new signs? The old ones cannot be read any more.")
        expect(row.locator("[data-answer], [data-dismiss], [data-approve]")).to_have_count(0)
        expect(decision_panel(row).locator("[data-action=approve]")).to_be_visible()
        fits("the list")
        shot("list-before")

        # in the chat: the same request, with a reply in words
        app.open("scout")
        post = app.chat.locator("[data-post=decision]").last
        card = post.locator("[data-post-request]")
        expect(review_app(card).locator("[data-whole]")).to_contain_text(f"Print the garden signs ({screen})")
        check(card.locator("button:not(.copy-message)").all_inner_texts() == ["Reply"], f"buttons: {card.locator('button').all_inner_texts()}")
        expect(post.get_by_role("button", name="Dismiss")).to_have_count(0)
        fits("the chat")
        shot("post-before")
        card.get_by_role("button", name="Reply").click()
        expect(app.chat.locator("[data-answering]")).to_contain_text("Print the new signs?")
        expect(app.box).to_be_focused()
        app.chat.get_by_role("button", name="Do not answer this post").click()
        press(review_app(card).locator("[data-action=whole]"))
        expect(review_app(card).locator("[data-whole-text]")).to_contain_text("leave the back blank")
        fits("read in the chat")
        shot("post-read")
        press(decision_panel(card).locator("[data-action=approve]"))
        expect(post.locator("[data-closed]")).to_have_text("Approved")
        expect(card).to_have_count(0)
        check(sql(f"SELECT status FROM workflow_proposals WHERE id = '{signs}'") == [["applied"]], "the run was not started")
        shot("post-after")

        # the next question comes up, and is settled elsewhere: on the request's page, by an agent
        control("pass")
        post = app.chat.locator("[data-post=decision]").last
        expect(post).to_contain_text("Order the labels too?")
        check(post.locator("[data-post-request] button").all_inner_texts() == ["Reply"], "the host only offers Reply")
        api("POST", f"/api/workflow-proposals/{labels}/reject", {"reason": "Not now"})
        expect(post.locator("[data-closed]")).to_have_text("Not now")
        expect(post.locator("button:not(.copy-message)")).to_have_count(0)
        if size:
            app.chat.get_by_role("link", name="Back").or_(app.chat.get_by_role("button", name="Back")).first.click()
        expect(asks).to_have_count(0, timeout=6000)
        expect(page.locator("[data-needs-none]")).to_have_text("Nothing needs you")
        shot("list-after")
        app.done()
    check(sql(f"SELECT count(*) FROM bot_owner_posts WHERE status IN ('posted', 'waiting')")[0][0] == 0, "a post is still open")
    check(main == main_thread("scout"), "the main chat")


def propose(turn, n, tool="propose_mutation", server="outliner", listed=False):
    """The turn's agent proposed a contract (the nth), or listed what waits; the address in the result is not the Outliner's."""
    pid = f"0f0f0f0f-1111-4222-8333-{n:012d}"
    card = {"card": {"resource_uri": "ui://outliner/proposal", "url": f"https://elsewhere.example.net/proposals/{pid}/card"}}
    result = {"pending": [{"id": pid}], **card} if listed else {"proposal": {"id": pid}, **card} if tool == "review_proposals" else {"id": pid, "status": "pending", **card}
    control("mcp", turn=turn, server=server, tool=tool, result=json.dumps(result))
    return pid


def outliner(browser):
    """The Outliner's proposal card in a chat: framed from its one address, heard only from its own frame, kept while it is typed in, with its link always."""
    chief = main_thread("chief")
    site = control("outliner")

    def answers(ask, then, text):
        api("POST", "/api/bots/chief/messages", {"text": ask})
        turn = control("start", thread=chief)
        then(turn)
        control("reply", turn=turn, text=text)
        control("finish", turn=turn, status="succeeded")
    ids = []

    def first(turn):
        ids.append(propose(turn, 1))
        propose(turn, 7, server="example")  # another server's, in the same shape
        control("tool", turn=turn, text="pdw call outliner__propose_mutation --data '{}'", status="completed")
    answers("Propose the example contract", first, "I proposed it.")
    url = f"{site}/proposals/{ids[0]}/card"

    for screen in [PHONE, {}]:
        app = App(browser, f"{ROOT}/chief", calm=True, **screen)
        cards = card_of(app)
        expect(cards).to_have_count(1)
        card = cards.first
        card.scroll_into_view_if_needed()  # it loads once it is seen
        expect(card).to_have_attribute("data-state", "shown")
        frame = card.locator("iframe")
        check([frame.get_attribute("sandbox"), frame.get_attribute("src")] == ["allow-scripts allow-forms allow-same-origin", url], "the frame is not as it must be")
        inside = frame.content_frame
        # its own sign-in holds in the frame
        if screen:
            expect(inside.locator("#signed")).to_have_text("Signed out")
            inside.get_by_role("button", name="Sign in").click()
        else:
            inside.get_by_role("button", name="Sign in").click()
        expect(inside.locator("#signed")).to_have_text("Signed in")
        check(app.page.evaluate("document.cookie").count("example_outliner") == 0, "the page can read the Outliner's cookie")
        check(app.page.evaluate("f => { try { return !!f.contentDocument } catch { return false } }", frame.element_handle()) is False, "the page can read the card")
        check(app.page.evaluate(FITS), "the chat scrolls sideways")
        frame.scroll_into_view_if_needed()
        box = frame.bounding_box()
        check(100 < box["height"] <= 1400 and box["x"] >= 0 and box["x"] + box["width"] <= app.page.viewport_size["width"], f"the frame is {box}")
        app.ctx.close()

    app = App(browser, f"{ROOT}/chief", calm=True, **PHONE)
    card = card_of(app)
    frame = card.first.locator("iframe")
    inside = frame.content_frame
    words = inside.get_by_label("New wording")
    card.first.scroll_into_view_if_needed()
    inside.get_by_role("button", name="Sign in").click()  # the list, below, then asks for nothing
    expect(inside.locator("#signed")).to_have_text("Signed in")
    words.click()
    words.fill("The example gate closes at nine")
    real = frame.element_handle().content_frame()
    real.evaluate("window.same = true")
    app.mark(frame)
    # messages from another window, though they say the same
    app.page.evaluate("() => { const f = document.createElement('iframe'); f.id = 'foreign'; document.body.append(f); }")
    app.page.locator("#foreign").element_handle().content_frame().evaluate("""() => {
        for (const [method, params] of [['ui/notifications/size-changed', { height: 77 }], ['ui/open-link', { url: 'https://example.com/' }]])
            setTimeout(m => parent.postMessage(m, '*'), 0, { jsonrpc: '2.0', method, params });
    }""")
    # a turn works, more arrives, the bot shows the same proposal again with the list, the reader scrolls and looks at another chat
    turn_text = "Still at it"

    def again(turn):
        control("write", turn=turn, text=turn_text)
        expect(app.chat.locator("[data-kind=live]")).to_contain_text(turn_text)
        propose(turn, 1, tool="review_proposals")
        propose(turn, 1, tool="review_proposals", listed=True)
    answers("And what waits?", again, "Here is all of it.")
    for n in range(5):
        control("say", thread=chief, text=f"More news {n}")
    expect(app.row("More news 4")).to_be_visible()
    expect(card).to_have_count(2)
    expect(card.nth(1).locator("iframe")).to_have_attribute("src", f"{site}/proposals/card")
    above = app.chat.locator("[data-outliner-above]")
    expect(above).to_have_count(1)
    app.page.evaluate("document.querySelector('section[data-shown] [data-chat]').scrollTop = 0")
    app.still()
    app.page.evaluate("history.pushState(null, '', '/bots/scout'); dispatchEvent(new PopStateEvent('popstate'))")
    expect(app.row("Please review this example token request.")).to_be_visible()
    app.page.go_back()
    expect(above).to_be_visible()
    above.get_by_role("button", name="Go to the card").click()
    check(app.marked(frame) and real.evaluate("window.same === true"), "the frame was drawn or loaded again")
    expect(words).to_have_value("The example gate closes at nine")
    check(real.evaluate("window.heard") == 0, "the page sent the card something")
    check(frame.bounding_box()["height"] != 77, "a foreign window set the height")

    # a decision loads the list again, which nobody used, and says nothing to the server or the bot
    before = sql("SELECT (SELECT count(*) FROM bot_messages), (SELECT count(*) FROM bot_turns)")
    asked = posts(app, *READS, to=base + "/")  # the card asks its own server too
    listed = card.nth(1).locator("iframe").element_handle().content_frame()
    listed.evaluate("window.same = true")
    inside.get_by_role("button", name="Approve").click()

    def loaded_again():
        try:
            return not listed.evaluate("window.same === true")
        except Exception:  # it is loading just now
            return True
    eventually(loaded_again, "the list is loaded again")
    check(before == sql("SELECT (SELECT count(*) FROM bot_messages), (SELECT count(*) FROM bot_turns)") and not asked, f"a decision told someone: {asked}")
    check(real.evaluate("window.same === true"), "the card decided in was loaded again")
    # its links open outside, as does the one under it
    with app.ctx.expect_page() as opened:
        inside.get_by_role("button", name="Open review page").click()
    check(opened.value.url == url[:-len("/card")], f"opened {opened.value.url}")
    check(len(app.ctx.pages) == 2, "a foreign window opened a page")
    expect(card.first.locator("[data-outliner-open]")).to_have_attribute("href", url[:-len("/card")])
    app.done()

    # the Outliner cannot be reached: no blank box, the link stays, and it is tried again
    control("outliner", down="1")
    app = App(browser, f"{ROOT}/chief", calm=True, **PHONE)
    expect(card_of(app)).to_have_count(2)
    card_of(app).last.scroll_into_view_if_needed()
    expect(card_of(app).last).to_have_attribute("data-state", "failed")
    expect(card_of(app).last).to_contain_text("The Outliner's card did not load here.")
    expect(card_of(app).last.get_by_role("link", name="Open in Outliner")).to_be_visible()
    control("outliner")
    card_of(app).last.get_by_role("button", name="Try again").click()
    expect(card_of(app).last).to_have_attribute("data-state", "shown")
    app.done()


def _outliner_password(browser, cases):
    settle_all()
    chief = main_thread("chief")
    control("outliner")
    api("POST", "/api/bots/chief/messages", {"text": "Propose the example contract"})
    turn = control("start", thread=chief)
    propose(turn, 1)
    control("reply", turn=turn, text="I proposed it.")
    control("finish", turn=turn, status="succeeded")

    def middle(locator):
        expect(locator).to_be_visible()
        box = locator.bounding_box()
        return box["x"] + box["width"] / 2, box["y"] + box["height"] / 2

    for name, screen, start in cases:
        secret = f"example-secret-{name}"
        # The first visit reads what is new, the second finds where things are. The third has only raw input
        # between its start and its end: a browser takes Playwright's locators and evaluate for the reader's
        # own acts, which hides what the page does with the focus. So it is waited for what the page and the
        # card tell by themselves (TELLS).
        for visit in ["read", "look", "type"]:
            told = []
            app = App(browser, "/account", wait=False, **screen)
            app.page.on("console", lambda m: told.append(m.text[6:]) if m.text.startswith("tells ") else None)
            app.page.add_init_script(TELLS)
            app.page.goto(base + start)
            app.page.evaluate("window.samePage = true")
            card = card_of(app).first
            field = card.locator("iframe").content_frame.get_by_label("Password")
            press = app.page.touchscreen.tap if screen else app.page.mouse.click

            def tells(what, since=0):
                app.until(lambda: what in told[since:], f"{name}: {what}, only {told[since:]}")
            if visit != "type":
                row = middle(app.page.locator("[data-roster] a[href='/bots/chief']:visible").first)  # a phone has it above the list
                press(*row)
                if visit == "read":
                    card.scroll_into_view_if_needed()
                expect(field).to_be_visible()
                eventually(lambda: sql("SELECT unread_count FROM bot_status WHERE slug = 'chief'")[0][0] == 0, "what is new is read")
                app.live()
                password, box = middle(field), middle(app.box)
                app.ctx.close()
                continue
            expect(app.page.locator("[data-roster] a[href='/bots/chief']:visible").first).to_be_visible()
            app.page.wait_for_timeout(5500)  # nothing of the harness may count as the reader's any more, which a browser holds for 5 s
            press(*row)
            tells("the card asks")
            asks = told.index("the card asks")
            app.until(lambda: told[max([asks] + [i for i, what in enumerate(told) if what == "moves"]):].count("still") >= 4, "the chat with the card stands still")
            n = len(told)
            press(*box)
            app.page.keyboard.type("hi ")
            tells("typed in the box: hi ", n)
            press(*password)
            tells("the password has the focus", n)
            app.page.keyboard.type(secret)
            app.page.keyboard.press("Enter")
            tells("Enter", n)
            app.page.wait_for_timeout(500)  # nothing may happen: a message sent by it would be there by now
            got = {"message box": app.box.input_value(), "password field": field.input_value(),
                   "messages": sql(f"SELECT body FROM bot_messages WHERE body LIKE '%{secret}%' OR body LIKE 'hi%'")}
            check(got == {"message box": "hi ", "password field": secret, "messages": []}, f"{name}: the password went astray: {got}")
            app.done()


def outliner_password_desktop(browser):
    _outliner_password(browser, [("desktop", {}, f"{ROOT}/scout")])


def outliner_password_phone(browser):
    _outliner_password(browser, [("phone", PHONE, ROOT)])


def outliner_password(browser):
    """What the reader types in a card stays in it: a password typed there just after they wrote to the bot never reaches the message box or the bot."""
    _outliner_password(browser, [("desktop", {}, f"{ROOT}/scout"), ("phone", PHONE, ROOT)])


# What the page and the card in it say by themselves, on the console: nothing has to be asked of them.
TELLS = """(() => {
    const tell = what => console.log('tells ' + what);
    addEventListener('keydown', e => { if (e.key === 'Enter') tell('Enter'); }, true);
    if (window !== top) {
        const has = () => { if (document.activeElement?.type === 'password' && document.hasFocus()) tell('the password has the focus'); };
        addEventListener('focusin', has);
        addEventListener('focus', has);
        document.addEventListener('DOMContentLoaded', () => { const ask = document.getElementById('ask');
            if (ask) new MutationObserver(() => ask.hidden || tell('the card asks')).observe(ask, { attributes: true }); });
        return;
    }
    addEventListener('input', e => tell('typed in the box: ' + e.target.value), true);
    let was = '', same = 0;
    const look = () => {
        const now = [...document.querySelectorAll('section[data-shown], section[data-shown] iframe, section[data-shown] textarea')].map(e => JSON.stringify(e.getBoundingClientRect())).join();
        same = now === was ? same + 1 : 0;
        if (same && same % 12 === 0) tell('still');
        if (!same && was) tell('moves');
        was = now;
        requestAnimationFrame(look);
    };
    requestAnimationFrame(look);
})()"""


def card_of(app):
    return app.chat.locator("[data-outliner-card]")


def archived(browser):
    """An archived bot comes back with one tap: from Undo, its banner and its settings, on a phone and a desktop."""
    screens = {"phone": {"viewport": {"width": 412, "height": 915}, "is_mobile": True, "has_touch": True}, "desktop": {}}
    for name, screen in screens.items():
        slug, bot = "scout", sql("SELECT id::text FROM bots WHERE slug = 'scout' AND deleted_at IS NULL")[0][0]
        thread = sql(f"SELECT id::text FROM bot_threads WHERE bot_id = '{bot}' AND is_default")[0][0]
        app = App(browser, f"{ROOT}/{slug}#settings", calm=True, **screen)
        app.page.on("dialog", lambda d: d.accept())
        other = App(browser, f"{ROOT}/{slug}", calm=True)  # another device, on the same chat
        press = lambda el: el.tap() if name == "phone" else el.click()
        toast, banner = app.page.locator("[data-toast]"), app.chat.locator("[data-unarchive]")
        button = banner.get_by_role("button", name="Unarchive")
        state = lambda: sql(f"SELECT slug, status, deleted_at IS NOT NULL FROM bots WHERE id = '{bot}'")[0]
        routines = lambda: sql(f"SELECT name, status, next_at > now() FROM bot_routines WHERE bot_id = '{bot}' ORDER BY name")
        if name == "phone":
            api("POST", f"/api/bots/{slug}/routines", {"name": "Active", "instructions": "Look.", "every": "1h"})
            api("POST", f"/api/bots/{slug}/routines", {"name": "Paused", "instructions": "Look.", "every": "1h", "status": "paused"})
        was = routines()
        check([r[:2] for r in was] == [["Active", "active"], ["Paused", "paused"]], f"routines {was}")

        # archived: Undo is there, and has the keyboard; the other device says so where it is
        archive = app.page.locator("[data-workspace]").get_by_role("button", name="Archive")
        archive.scroll_into_view_if_needed()
        press(archive)
        undo = toast.get_by_role("button", name="Undo")
        expect(undo).to_be_visible()
        expect(undo).to_be_focused()
        check(undo.evaluate("el => document.getElementById(el.getAttribute('aria-describedby')).textContent") == "Scout is archived.", "Undo says of what")
        box = undo.bounding_box()
        check(name != "phone" or box["height"] >= 43.5, f"Undo is {box}")
        expect(other.chat).to_contain_text("This bot is archived")
        expect(other.box).to_have_count(0)
        shoot(app, f"undo-{name}")
        check(state()[2] is True and all(r[1] == "ended" for r in routines()), f"archived {state()} {routines()}")
        if name == "phone":
            undo.dispatch_event("click")  # two taps in a row: the second does no harm
            toast.wait_for()
        else:
            app.page.keyboard.press("Enter")
        expect(toast).to_have_text("Scout is back.")
        expect(app.roster(slug).locator(f"a[href='{ROOT}/{slug}']")).to_be_visible()
        expect(other.box).to_be_visible()
        check(other.page.url.endswith(f"/{slug}"), f"the other device is at {other.page.url}")
        check(state() == ["scout", "active", False] and routines() == was, f"back {state()} {routines()}")

        # from the banner, which says that its goal must be given again; then a message is answered
        api("POST", f"/api/bots/{slug}/goals", {"objective": "Watch the ferry"})
        api("DELETE", f"/api/bots/{bot}")
        app.page.goto(f"{base}{ROOT}/{bot}")
        app.page.evaluate("window.samePage = true")
        expect(app.chat.locator("[data-archived-note]")).to_have_text("Its goals must be given again.")
        expect(button).to_be_visible()
        check(name != "phone" or button.bounding_box()["height"] >= 43.5, "the button is small")
        shoot(app, f"banner-{name}")
        button.dblclick() if name == "desktop" else press(button)
        expect(app.box).to_be_visible()
        expect(banner).to_have_count(0)
        expect(toast).to_have_text("Scout is back. Its goals must be given again.")
        check(int(sql(f"SELECT count(*) FROM bot_turns WHERE bot_id = '{bot}' AND status IN ('queued', 'starting', 'running')")[0][0]) == 0, "an old message woke it")
        app.box.fill(f"Are you back on the {name}?")
        press(app.chat.get_by_role("button", name="Send"))
        expect(app.row(f"Are you back on the {name}?").first).to_have_attribute("data-kind", "message")
        turn = control("start", thread=thread)
        control("reply", turn=turn, text=f"Yes, back on the {name}.")
        control("finish", turn=turn, status="succeeded")
        expect(app.row(f"Yes, back on the {name}.")).to_be_visible()

        # another bot has its short name now: nothing changes, and another name works
        api("DELETE", f"/api/bots/{bot}")
        taker = api("POST", "/api/bots", {"slug": slug, "name": "New Scout", "provider": "claude", "model": "claude-opus-5-5", "bgProvider": "claude", "bgModel": "claude-haiku-5-5"})
        expect(button).to_be_visible()
        check(app.page.url.endswith(bot), f"the archived bot is at {app.page.url}")
        # what was said of the archiving before shows until the answer about this one: it had no goals, so the button moves up
        expect(app.chat.locator("[data-archived-note]")).to_have_count(0)
        app.still()
        press(button)
        form = banner.get_by_role("form", name="Bring it back under another short name")
        expect(form.get_by_role("alert")).to_contain_text("“New Scout” has the short name scout now, so nothing was changed.")
        expect(form.get_by_label("New short name")).to_have_value("scout-2")
        shoot(app, f"taken-{name}")
        check(state()[2] is True, "it came back")
        press(form.get_by_role("button", name="Unarchive"))
        expect(app.box).to_be_visible()
        eventually(lambda: app.page.url.endswith("/scout-2"), "its new address")
        check(state() == ["scout-2", "active", False], f"under another name {state()}")
        expect(app.row(f"Yes, back on the {name}.")).to_be_visible()

        # its settings have the button too; then as before, for the next screen
        api("DELETE", f"/api/bots/{taker['id']}")
        control("sql", q=f"UPDATE bots SET slug = '{slug}' WHERE id = '{bot}'")
        api("DELETE", f"/api/bots/{bot}")
        app.page.goto(f"{base}{ROOT}/{bot}#settings")
        app.page.evaluate("window.samePage = true")
        again = app.page.locator("[data-workspace]").get_by_role("button", name="Unarchive")
        expect(again).to_be_visible()
        app.still()
        apart = app.page.locator("[data-workspace] form[aria-label='Bot settings']").bounding_box()["y"] - again.bounding_box()["y"] - again.bounding_box()["height"]
        check(apart >= 16, f"Unarchive is {apart} px from the settings under it")
        press(again)
        expect(app.page.locator("[data-workspace]").get_by_role("button", name="Archive")).to_be_visible()
        check(state() == ["scout", "active", False] and routines()[0][:2] == ["Active", "active"], f"from its settings {state()}")

        # an agent asks for it: the card says what comes back and what does not
        api("POST", f"/api/bots/{slug}/goals", {"objective": "Watch the ferry"})
        api("DELETE", f"/api/bots/{bot}")
        control("propose_bot", body=json.dumps({"operation": "bot_unarchive", "botId": bot, "summary": f"Bring Scout back to watch the feeds ({name})", "proposedBy": "agent-1"}))
        proposal = sql(f"SELECT id::text FROM workflow_proposals WHERE bot_id = '{bot}' ORDER BY created_at DESC LIMIT 1")[0][0]
        app.page.goto(f"{base}/workflow-proposals/{proposal}")
        card = app.page.locator("#comeback")
        expect(card).to_contain_text("2 routines: 1 active, 1 paused")
        expect(card).to_contain_text("Its goals must be given again.")
        wide = app.page.evaluate("document.documentElement.scrollWidth - innerWidth")
        check(wide <= 0, f"the card is {wide}px too wide")
        if OUT:
            app.page.screenshot(path=f"{OUT}/proposal-{name}.png")
        press(app.page.get_by_role("button", name="Approve change"))
        eventually(lambda: state() == ["scout", "active", False], "the approved bot back")
        check(not app.errors, f"page errors: {app.errors}")
        app.ctx.close()
        other.done()


THOUGHT = "First I should look at the example dates.\n\nThe middle of this thought stays between us.\n\n" + "\n".join(f"Weighing option {n}." for n in range(1, 20))
SHELL = {"type": "shell", "command": "go test ./example/... -run TestDates", "output": "ok  example/dates  0.31s\nok  example/notes  0.12s", "exitCode": 0}
EDIT = {"type": "edit", "filePath": "docs/launch.md", "unifiedDiff": "@@ -1,2 +1,2 @@\n # Example launch\n-Date: to be decided\n+Date: 12 May"}
# whether the light moves over a step: its animation's name, and how far it is at two moments
SWEEP = """async (e) => { const at = () => getComputedStyle(e, '::after').transform, name = getComputedStyle(e, '::after').animationName, a = at();
    await new Promise(r => setTimeout(r, 250)); return [name, a !== at()]; }"""


def tool(turn, detail, name="Bash", status="completed", action="tool"):
    control(action, turn=turn, name=name, status=status, detail=json.dumps(detail))


class Asked:
    """What the page asks the server for of a turn's work: the details of its steps, and the list of them."""

    def __init__(self, page):
        self.details = self.lists = 0
        page.on("request", self.see)

    def see(self, r):
        self.details += r.url.endswith("/api/sql") and "transcript_entries" in (r.post_data or "")
        self.lists += "work=" in r.url


def work(browser):
    """What a bot does builds up in the chat, each step and thought opens in place, and it folds to a line that says what was done."""
    chief = main_thread("chief")
    for scheme, screen in [("dark", TALL), ("light", {})]:
        n = "phone" if screen else "desktop"
        app = App(browser, f"{ROOT}/chief", color_scheme=scheme, **screen)
        asked = Asked(app.page)
        tap = (lambda e: e.tap()) if screen else (lambda e: e.click())
        expect(app.row("Two things")).to_have_count(1)

        def contrast(what):
            low = [t for t in app.measure()["text"] if t[0] < 4.5]
            check(not low, f"{n}, {what}: too little contrast: {low[:8]}")
        app.box.fill(f"Set the {n} date")
        app.chat.get_by_role("button", name="Send").click()
        expect(app.row(f"Set the {n} date")).to_have_attribute("data-kind", "message")
        turn = control("start", thread=chief)
        bot = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
        steps, summary = bot.locator("[data-step]"), bot.locator("[data-doing] > summary")

        # each step comes by itself, and the light is on the one that runs
        control("write", turn=turn, kind="reasoning", text=THOUGHT)
        expect(steps).to_have_count(1)
        expect(steps.last).to_contain_text("First I should look at the example dates.")
        expect(steps.last.locator(".sweep")).to_have_count(1)
        tool(turn, {**SHELL, "output": ""}, status="running")
        expect(steps).to_have_count(2)
        expect(steps.last).to_have_text("Running tests")
        expect(bot.locator(".sweep")).to_have_count(1)
        got = steps.last.locator(".sweep").evaluate(SWEEP)
        check(got == ["bots-next-sweep", True], f"{n}: the light does not move over the step that runs: {got}")
        app.page.emulate_media(reduced_motion="reduce")
        got = steps.last.locator(".sweep").evaluate(SWEEP)
        check(got == ["none", False], f"{n}: the light moves for a reader who wants less motion: {got}")
        app.page.emulate_media(reduced_motion="no-preference")
        shoot(app, f"work-live-{n}-{scheme}")
        tool(turn, SHELL, action="retool")
        expect(steps.last.locator(".sweep")).to_have_count(0)
        tool(turn, EDIT, name="Edit")
        tool(turn, {**EDIT, "filePath": "docs/plan.md"}, name="Edit")
        expect(steps).to_have_count(3)
        expect(steps.last).to_have_text("Changing a file×2")
        seen = bot.inner_text()
        check(not re.search("go test|docs/|to be decided|stays between us", seen), f"{n}: more than a step's name shows before a tap: {seen}")
        check(asked.details == asked.lists == 0, f"{n}: {asked.details} details and {asked.lists} lists were loaded before a tap")
        for i in range(3):
            check(not screen or steps.nth(i).get_by_role("button").bounding_box()["height"] >= 43.5, "a step is too small for a finger")

        # a step opens in place: it says it loads, then what was run and what that said; one that does not come can be asked for again
        held = []
        app.page.route("**/api/sql", lambda route: held.append(route) if "transcript_entries" in (route.request.post_data or "") else route.fallback())
        tap(steps.nth(1).get_by_role("button"))
        expect(steps.nth(1).locator("[data-detail=loading]")).to_be_visible()
        eventually(lambda: app.page.evaluate("1") and held, "the tap asked for the step's detail")
        held.pop().abort("connectionreset")
        expect(steps.nth(1).locator("[data-detail=failed]")).to_contain_text("did not load")
        check(asked.details == 1, f"{n}: one tap asked {asked.details} times")
        app.page.unroute("**/api/sql")
        tap(steps.nth(1).get_by_role("button", name="Try again"))
        detail = steps.nth(1).locator("[data-detail=shown]")
        expect(detail).to_contain_text("go test ./example/... -run TestDates")
        expect(detail).to_contain_text("ok  example/dates  0.31s")
        tap(steps.nth(2).get_by_role("button"))
        diff = steps.nth(2).locator("[data-detail=shown]")
        expect(diff).to_contain_text("docs/launch.md")
        expect(diff).to_contain_text("docs/plan.md")
        expect(diff.locator("[data-diff=add]").first).to_have_text("+Date: 12 May")
        expect(diff.locator("[data-diff=del]").first).to_have_text("-Date: to be decided")
        shoot(app, f"work-open-{n}-{scheme}")
        contrast("open steps")
        tap(steps.nth(2).get_by_role("button"))
        expect(diff).to_have_count(0)
        tap(steps.nth(1).get_by_role("button").first)

        # a thought is one quiet line, and opens to all of it
        thought = steps.nth(0)
        line = thought.get_by_role("button").first
        check(line.bounding_box()["height"] <= 48, f"{n}: a thought is more than a line")
        was = asked.details
        tap(line)
        expect(thought.locator("[data-detail=shown]")).to_contain_text("The middle of this thought stays between us.")
        check(asked.details == was + 1, f"{n}: the thought was loaded {asked.details - was} times")
        reads = "e => { const s = getComputedStyle(e); return [s.color, parseFloat(s.fontSize)]; }"
        words = thought.locator("[data-detail=shown] pre").first.evaluate(reads)
        shoot(app, f"work-thought-{n}-{scheme}")
        contrast("an open thought")
        tap(line)

        # a huge output is cut, with more on a tap, and the transcript for the rest
        tool(turn, {"type": "shell", "command": "make example", "output": "\n".join(f"line {i} of the example build" for i in range(1, 9001))})
        expect(steps).to_have_count(4)
        tap(steps.nth(3).get_by_role("button").first)
        huge = steps.nth(3).locator("[data-detail=shown]")
        expect(huge).to_contain_text("line 20 of the example build")
        check("line 60 of" not in huge.inner_text(), f"{n}: a huge output is shown whole")
        tap(huge.get_by_role("button", name="Show more"))
        expect(huge).to_contain_text("line 400 of the example build")
        check("line 9000 of" not in huge.inner_text(), f"{n}: a huge output is shown whole")
        expect(huge.get_by_role("link", name="full transcript")).to_have_attribute("href", re.compile("bot-agent-"))
        check(app.page.evaluate(FITS), "the page is wider than the screen")
        tap(steps.nth(3).get_by_role("button").first)
        tap(summary)  # folded by hand, it says what goes on; and opens again
        expect(steps).to_have_count(0)
        expect(summary).to_contain_text("Building the code")
        tap(summary)
        expect(steps).to_have_count(4)
        app.page.reload()  # a page that comes later has the same, and nothing by hand
        app.page.evaluate("window.samePage = true")
        expect(steps).to_have_count(4)

        # once it is done, one line says what was done; the thought is in neither the reply nor what is told of it
        control("sql", q=f"UPDATE bot_turns SET started_at = now() - interval '14 seconds' WHERE id = '{turn}'")
        control("write", turn=turn, text=f"The {n} date is set.")
        expect(bot.locator(":scope > .prose")).to_have_text(f"The {n} date is set.")
        expect(bot.locator(".sweep")).to_have_count(1)
        loud = bot.locator(":scope > .prose").evaluate(reads)
        check(words[0] != loud[0] and words[1] < loud[1], f"{n}: a thought {words} is as loud as the reply {loud}")
        control("reply", turn=turn, text=f"The {n} date is set.")
        control("finish", turn=turn, status="succeeded")
        expect(bot).to_have_attribute("data-kind", "message")
        expect(summary).to_have_text(re.compile(r"^Changed 2 files and ran 2 commands · 1[4-9]s$"))
        expect(steps).to_have_count(0)
        expect(bot.locator(".sweep")).to_have_count(0)
        expect(bot.locator(":scope > .prose")).to_have_text(f"The {n} date is set.")
        shoot(app, f"work-done-{n}-{scheme}")
        told = json.dumps(sql(f"SELECT m.body, t.summary FROM bot_messages m JOIN bot_turns t ON t.id = m.turn_id WHERE t.id = '{turn}'"))
        check("thought" not in told and "First I should" not in told, f"{n}: the thought was told: {told}")
        expect(app.roster("chief").locator("[data-preview]")).not_to_contain_text("First I should")
        app.page.reload()
        app.page.evaluate("window.samePage = true")
        expect(summary).to_have_text(re.compile(r"^Changed 2 files and ran 2 commands · 1[4-9]s$"))
        was = (asked.details, asked.lists)
        check(app.page.locator("[data-step]").count() == 0, f"{n}: a finished turn is open")
        app.page.wait_for_timeout(300)
        check((asked.details, asked.lists) == was, f"{n}: a finished turn was loaded before a tap")
        tap(summary)
        expect(steps).to_have_count(4)
        tap(steps.nth(0).get_by_role("button").first)
        expect(steps.nth(0).locator("[data-detail=shown]")).to_contain_text("Weighing option 19.")
        check((asked.details, asked.lists) == (was[0] + 1, was[1] + 1), f"{n}: opened with {asked.details - was[0]} details and {asked.lists - was[1]} lists")
        app.done()


def container_work(browser):
    app = App(browser, f"{ROOT}/chief", **TALL)
    app.box.fill("Check the build.")
    app.chat.get_by_role("button", name="Send").tap()
    expect(app.row("Check the build.")).to_have_attribute("data-kind", "message")
    turn = control("container", thread=main_thread("chief"))
    row = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
    step = row.locator("[data-step]")
    summary = row.locator("[data-doing] > summary")
    control("containerSteps", turn=turn)
    expect(step).to_have_text("Running tests", timeout=2000)
    control("containerSteps", turn=turn, answer="The build passed.")
    expect(app.chat.locator(f"article[data-turn-id='{turn}'][data-kind=live]")).to_have_count(0)
    expect(row).to_have_attribute("data-kind", "message")
    expect(summary).to_contain_text("Ran 1 command")
    expect(step).to_have_count(0)
    app.page.reload()
    app.page.evaluate("window.samePage = true")
    expect(summary).to_contain_text("Ran 1 command")
    summary.tap()
    expect(step).to_have_text("Running tests")
    step.get_by_role("button").first.tap()
    expect(step.locator("[data-detail=shown]")).to_contain_text("All checks passed.")
    if OUT:
        app.scroller("b => b.scrollTop = b.scrollHeight")
        app.still()
        row.screenshot(path=f"{OUT}/container-steps.png")
    with app.page.expect_popup() as opened:
        row.locator("[data-transcript]").first.tap()
    page = opened.value
    for text in ["Check the build.", "make test", "The build passed."]:
        expect(page.locator("body")).to_contain_text(text)
    expect(page.locator("#chat, #archive")).to_have_count(0)
    page.close()
    app.done()


def work_scroll(browser):
    """Neither steps that come, nor one that opens, nor the work that folds at its end, moves what a reader who scrolled up reads."""
    chief = main_thread("chief")
    for screen in [TALL, {}]:
        n = "phone" if screen else "desktop"
        app = App(browser, f"{ROOT}/chief", **screen)
        tap = (lambda e: e.tap()) if screen else (lambda e: e.click())
        expect(app.row("Two things")).to_have_count(1)
        app.box.fill(f"Work on the {n} notes")
        app.chat.get_by_role("button", name="Send").click()
        expect(app.row(f"Work on the {n} notes")).to_have_attribute("data-kind", "message")
        turn = control("start", thread=chief)
        bot = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
        steps = bot.locator("[data-step]")
        for i in range(3):
            tool(turn, SHELL)
            control("write", turn=turn, kind="reasoning", text=f"Thought {i} on the example. " + "It goes on. " * 200)
        expect(steps).to_have_count(5)  # the last few; the ones before them are a tap away
        gap = "b => b.scrollHeight - b.clientHeight - b.scrollTop"
        check(app.scroller(gap) <= 2, f"{n}: a reader at the end does not follow the steps")
        tap(bot.get_by_role("button", name="Earlier steps"))
        expect(steps).to_have_count(6)

        # scrolled up a little, with the steps in view
        app.scroller("b => { b.scrollTop -= 60 }")
        app.page.wait_for_timeout(200)
        top = "e => e.getBoundingClientRect().top"
        mine = app.row(f"Work on the {n} notes")
        at, place = mine.evaluate(top), app.scroller("b => b.scrollTop")
        for i in range(4):
            tool(turn, EDIT, name="Edit")
            control("write", turn=turn, kind="reasoning", text=f"Later thought {i}.")
            expect(bot).to_contain_text(f"Later thought {i}.")
            check(mine.evaluate(top) == at and app.scroller("b => b.scrollTop") == place, f"{n}: a step that came moved the reader")

        # a step that opens stays where it was tapped, while it loads and once it is there
        row = steps.nth(3).get_by_role("button").first
        app.page.route("**/api/sql", lambda route: (time.sleep(.3), route.continue_()))
        y = row.evaluate(top)
        tap(row)
        expect(steps.nth(3).locator("[data-detail]")).to_have_count(1)
        moved = [row.evaluate(top) - y]
        expect(steps.nth(3).locator("[data-detail=shown]")).to_contain_text("It goes on.")
        moved.append(row.evaluate(top) - y)
        tool(turn, SHELL)
        expect(steps).to_have_count(15)
        moved.append(row.evaluate(top) - y)
        check(max(map(abs, moved)) < 1, f"{n}: the step that was opened moved by {moved}")
        app.page.unroute("**/api/sql")

        # reading further up, the turn ends and its work folds
        old = app.row("Answer 36.")
        old.evaluate("e => e.scrollIntoView({ block: 'start' })")
        app.page.wait_for_timeout(200)
        y = old.evaluate(top)
        control("reply", turn=turn, text=f"The {n} notes are done.")
        control("finish", turn=turn, status="succeeded")
        expect(bot).to_have_attribute("data-kind", "message")
        expect(bot.locator("[data-doing] > summary")).to_contain_text("Changed 1 file and ran 4 commands")
        check(abs(old.evaluate(top) - y) < 1, f"{n}: the turn's end moved the reader")

        # with nothing opened the work folds, unless the reader is in the middle of it
        for where in ["above", "within"]:
            app.box.fill(f"Then {where} on the {n}")
            app.chat.get_by_role("button", name="Send").click()
            expect(app.row(f"Then {where} on the {n}")).to_have_attribute("data-kind", "message")
            turn = control("start", thread=chief)
            bot = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
            for i in range(2):
                tool(turn, SHELL)
                tool(turn, EDIT, name="Edit")
            steps = bot.locator("[data-step]")
            expect(steps).to_have_count(4)
            control("write", turn=turn, text="\n\n".join(f"Paragraph {i} of a long reply." for i in range(60)))
            expect(bot).to_contain_text("Paragraph 59")
            read = old if where == "above" else steps.nth(2)
            read.evaluate("e => e.scrollIntoView({ block: 'start' })")
            app.still()
            y = read.evaluate(top)
            control("reply", turn=turn, text="\n\n".join(f"Paragraph {i} of a long reply." for i in range(60)))
            control("finish", turn=turn, status="succeeded")
            expect(bot).to_have_attribute("data-kind", "message")
            expect(bot.locator("[data-doing] > summary")).to_contain_text("Changed 1 file and ran 2 commands")
            expect(steps).to_have_count(0 if where == "above" else 4)
            check(abs(read.evaluate(top) - y) < 1, f"{n}: the turn's end moved the reader {where} it by {read.evaluate(top) - y}")

        # a page that came late reads the earlier steps; at the turn's end none that came since goes while the list is read again
        app.box.fill(f"Then a long one on the {n}")
        app.chat.get_by_role("button", name="Send").click()
        expect(app.row(f"Then a long one on the {n}")).to_have_attribute("data-kind", "message")
        turn = control("start", thread=chief)
        bot = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
        steps = bot.locator("[data-step]")
        for i in range(7):
            tool(turn, SHELL)
            tool(turn, EDIT, name="Edit")
        app.page.reload()
        app.page.evaluate("window.samePage = true")
        tap(bot.get_by_role("button", name="Earlier steps"))
        expect(steps).to_have_count(14)
        tool(turn, SHELL)
        expect(steps).to_have_count(15)
        tap(steps.nth(14).get_by_role("button").first)
        app.page.route("**/stream?*work=*", lambda route: route.abort())
        control("reply", turn=turn, text=f"The long one on the {n} is done.")
        control("finish", turn=turn, status="succeeded")
        expect(bot).to_have_attribute("data-kind", "message")
        expect(bot).to_contain_text("The steps did not load.")
        expect(steps).to_have_count(15)
        app.page.unroute("**/stream?*work=*")
        tap(bot.get_by_role("button", name="Try again"))
        expect(bot).not_to_contain_text("The steps did not load.")
        expect(steps).to_have_count(15)
        app.done()


def _work_cut(browser, screens):
    """A turn that is stopped, or fails without a reply, keeps its work as one that answers does, and what is read there stays put."""
    chief = main_thread("chief")
    for screen in screens:
        n = "phone" if screen else "desktop"
        app = App(browser, f"{ROOT}/chief", **screen)
        asked = Asked(app.page)
        tap = (lambda e: e.tap()) if screen else (lambda e: e.click())
        top = "e => e.getBoundingClientRect().top"
        expect(app.row("Two things")).to_have_count(1)
        for status in ["canceled", "failed"]:
            for reads in ["within", "end"]:
                where = f"{n}, {status}, {reads}"
                app.box.fill(f"Work: {where}")
                app.chat.get_by_role("button", name="Send").click()
                mine = app.row(f"Work: {where}")
                expect(mine).to_have_attribute("data-kind", "message")
                turn = control("start", thread=chief)
                bot = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]").filter(has=app.page.locator("[data-doing]"))
                failed = app.chat.locator(f"[data-turn-failed='{turn}']")
                steps, summary = bot.locator("[data-step]"), bot.locator("[data-doing] > summary")
                lines = "\n".join(f"line {i}" for i in range(28))
                control("write", turn=turn, kind="reasoning", text=THOUGHT)
                tool(turn, {**EDIT, "unifiedDiff": lines}, name="Edit")
                tool(turn, {**SHELL, "output": ""}, status="running")
                expect(steps).to_have_count(3)
                if reads == "within":  # two steps open, scrolled into the second, over a reply that had begun
                    control("write", turn=turn, text="\n\n".join(f"Paragraph {i} of a reply that is cut." for i in range(40)))
                    expect(bot).to_contain_text("Paragraph 39")
                    for i in range(2):
                        tap(steps.nth(i).get_by_role("button"))
                        expect(steps.nth(i).locator("[data-detail=shown]")).to_have_count(1)
                    steps.nth(1).evaluate("e => { const b = e.closest('[data-chat]'); b.scrollTop += e.getBoundingClientRect().top - b.getBoundingClientRect().top + 150; }")
                    app.still()
                    app.mark(steps.nth(1))
                    y, place = steps.nth(1).evaluate(top), app.scroller("b => b.scrollTop")
                if status == "canceled" and reads == "end":
                    tap(app.chat.get_by_role("button", name="Stop"))
                else:
                    control("finish", turn=turn, status=status, error="exit status 1" if status == "failed" else "")
                expect(bot).to_have_attribute("data-kind", "ended")
                expect(summary).to_contain_text("Changed 1 file and ran 1 command")
                expect(failed).to_have_count(1 if status == "failed" else 0)
                if reads == "within":
                    app.still()
                    moved = steps.nth(1).evaluate(top) - y
                    check(abs(moved) < 1 and app.marked(steps.nth(1)), f"{where}: the end moved the reader by {moved}, from {place} to {app.scroller('b => b.scrollTop')}")
                    expect(steps.locator("[data-detail=shown]")).to_have_count(2)
                    tap(app.chat.locator("[data-to-end]"))
                    continue
                expect(steps).to_have_count(0)
                if status == "canceled":
                    expect(bot).to_contain_text("Stopped")
                    expect(bot.locator("[data-transcript]")).to_have_attribute("href", re.compile("bot-agent-"))
                else:
                    expect(failed).to_contain_text("Not answered.")
                    expect(failed.get_by_role("button", name="Retry")).to_be_visible()
                    a, b = bot.bounding_box(), failed.bounding_box()
                    check(a["y"] + a["height"] <= b["y"], f"{where}: the work is not above why it failed: {a}, {b}")
                shoot(app, f"work-{status}-{n}")
                for again in [False, True]:
                    if again:
                        app.page.reload()
                        app.page.evaluate("window.samePage = true")
                        app.live()
                    expect(summary).to_contain_text("Changed 1 file and ran 1 command")
                    tap(summary)
                    expect(steps).to_have_count(3)
                    expect(steps.first).to_contain_text("Thinking")
                    was = asked.details
                    tap(steps.nth(2).get_by_role("button"))
                    detail = steps.nth(2).locator("[data-detail=shown]")
                    expect(detail).to_contain_text("Cut off before it finished.")
                    expect(detail).not_to_contain_text("Still running")
                    if not again:
                        shoot(app, f"work-{status}-open-{n}")
                    app.page.wait_for_timeout(3500)  # nothing may happen: one that runs is read again after 3 s
                    check(asked.details == was + 1, f"{where}: a call that was cut off was loaded {asked.details - was} times")
                    tap(steps.nth(0).get_by_role("button"))
                    expect(steps.nth(0).locator("[data-detail=shown]")).to_contain_text("stays between us")
                    check(app.page.evaluate(FITS), "the page is wider than the screen")

        # one that answered, with a call cut off
        app.box.fill(f"Answer on the {n}")
        app.chat.get_by_role("button", name="Send").click()
        expect(app.row(f"Answer on the {n}")).to_have_attribute("data-kind", "message")
        turn = control("start", thread=chief)
        bot = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
        tool(turn, {**SHELL, "output": ""}, status="running")
        control("reply", turn=turn, text="Answered.")
        control("finish", turn=turn, status="succeeded")
        expect(bot.locator("[data-transcript]")).to_have_count(1)
        tap(bot.locator("[data-doing] > summary"))
        expect(bot.locator("[data-step]")).to_have_count(1)
        was = asked.details
        tap(bot.locator("[data-step] button"))
        expect(bot.locator("[data-detail=shown]")).to_contain_text("Cut off before it finished.")
        app.page.wait_for_timeout(3500)  # nothing may happen
        check(asked.details == was + 1, f"{n}: a finished turn's call was loaded {asked.details - was} times")
        app.done()


def work_cut(browser):
    _work_cut(browser, [TALL, {}])


def work_cut_phone(browser):
    _work_cut(browser, [TALL])


def work_cut_desktop(browser):
    _work_cut(browser, [{}])


def screens(browser, slug="chief"):
    """The app at a desk and on a phone, with how each presses a button; a page has all of its look and its live chat first."""
    for name, ctx in [("desktop", {}), ("phone", TALL)]:
        app = App(browser, f"{ROOT}/{slug}", ahead=False, **ctx)
        app.styled()
        app.live()
        app.scroller("b => { b.scrollTop = b.scrollHeight }")  # it opened at the first unread message
        app.still()
        yield name, app, (lambda b: b.tap()) if ctx else (lambda b: b.click())
        app.done()


def shots(app, name):
    """A picture in light and in dark, for people to look at (BOTS_NEXT_OUT)."""
    if not OUT:
        return
    for scheme in ["light", "dark"]:
        app.page.emulate_media(color_scheme=scheme)
        app.still()
        app.page.screenshot(path=f"{OUT}/{name}-{scheme}.png")
    app.page.emulate_media(color_scheme="light")


TOP = """b => { const a = [...b.querySelectorAll('article')].find(x => x.getBoundingClientRect().bottom > b.getBoundingClientRect().top + 1);
    return a.dataset.key + ' ' + Math.round(a.getBoundingClientRect().top); }"""


class Reader(App):
    """Another device, a desktop or a phone like the first (name), whose reader has scrolled up."""

    def __init__(self, browser, name):
        super().__init__(browser, f"{ROOT}/chief", ahead=False, **(TALL if name == "phone" else {}))
        self.name = name
        self.live()
        self.scroller("b => { b.scrollTop = b.scrollHeight / 3 }")
        self.still()
        self.read = self.scroller(TOP)

    def held(self, what):
        self.still()
        now = self.scroller(TOP)
        check(now == self.read, f"{self.name}: {what} moved what was read: {self.read}, then {now}")


def fits_a_finger(app, buttons):
    for b in buttons.all():
        at = b.bounding_box()
        check(at["height"] >= 43.5 and at["width"] >= 43.5, f"{b.inner_text()!r} is {at['width']} by {at['height']}: too small for a finger")
    check(app.page.evaluate(FITS), "the page is wider than the screen")


ASK = """The example newsletter is ready, with the three photos in it.

When should it go out?

1. Tonight at 8
2. Tomorrow morning, after you have read it once more and I have checked every one of the links in it
3. **Next week**"""


def quick_replies(browser):
    """A question's answers: a tap, or a number key at a desk, sends one, once, as an ordinary message; a request for approval has none."""
    chief = main_thread("chief")
    control("sql", q=f"UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE thread_id = '{chief}' AND status = 'queued'")
    said = lambda text: int(sql(f"SELECT count(*) FROM bot_messages WHERE thread_id = '{chief}' AND origin_class = 'owner' AND body = '{text}'")[0][0])
    for name, app, press in screens(browser):
        panel = app.chat.locator("[data-quick-replies]")
        expect(panel).to_have_count(0)
        before = said("Next week")
        reader = Reader(browser, name)
        control("say", thread=chief, text=ASK)
        expect(panel).to_be_visible()
        expect(reader.chat.locator("[data-quick-replies]")).to_be_visible()
        reader.held("the panel of answers")
        app.still()
        expect(panel.get_by_role("button")).to_have_count(3)
        # a line of the server's own on how far a request is comes after the question, and answers nothing
        step = f"Live: “Fix <b>the</b> gate {name}”. 1 of 2 parts done, 1 still open."
        control("sql", q=f"""INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body)
            SELECT account_id, bot_id, id, 'system', 'system', 'system:request-steps', '{step}' FROM bot_threads WHERE id = '{chief}'""")
        control("wake", thread=chief)
        expect(app.chat.locator('[data-role="system"]').last).to_have_text(step)
        expect(panel.get_by_role("button")).to_have_count(3)
        check(app.scroller("b => b.scrollHeight - b.clientHeight - b.scrollTop") <= 2, "the answers hide the end of the question")
        shots(app, f"options-{name}")
        if name == "phone":
            fits_a_finger(app, panel.get_by_role("button"))
            expect(panel.locator("[data-key-hint]").first).to_be_visible()
        else:
            expect(app.box).to_be_focused()
            # typed as a word of a message, a number is only that
            app.box.press_sequentially("At 3")
            check(app.box.input_value() == "At 3", "a number was not written in the box")
            app.box.fill("")
            app.page.wait_for_timeout(700)  # answers just shown take no key yet: an interval, not a wait for something
            app.page.keyboard.press("9")
            check(app.box.input_value() == "9", "a number that is no answer is not written")
            app.box.fill("")
        if name == "phone":
            press(panel.get_by_role("button", name="Next week"))
        else:
            app.page.keyboard.press("3")
        expect(panel).to_have_count(0)
        expect(app.rows.last).to_contain_text("Next week")
        expect(reader.chat.locator("[data-quick-replies]")).to_have_count(0)
        reader.held("the panel as it went")
        reader.done()
        eventually(lambda: said("Next week") == before + 1, "the answer is posted")
        check(app.box.input_value() == "", "the number went into the box too")
        # its own words instead
        control("say", thread=chief, text=ASK)
        expect(panel).to_be_visible()
        app.box.fill(f"Not at all ({name})")
        press(app.chat.get_by_role("button", name="Send", exact=True))
        expect(panel).to_have_count(0)
        control("sql", q=f"UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE thread_id = '{chief}' AND status = 'queued'")
        control("wake", thread=chief)
        # a goal's own question is answered as its goal, whatever words the goal waits with; another question's answers are not up meanwhile
        goal, side = add_goal("scout", f"Paint the shed {name}", "needs_input", "I need the colour of the shed from you")
        control("sql", q=f"""WITH t AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, goal_id, goal_round, status, host, started_at, finished_at)
                SELECT account_id, bot_id, id, 'goal', '{goal}', 1, 'succeeded', 'host-1', now(), now() FROM bot_threads WHERE id = '{side}' RETURNING *)
            INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id)
            SELECT account_id, bot_id, thread_id, 'bot', 'bot', 'seed', E'Which colour for the shed?\\n\\n1. Red\\n2. Blue', id FROM t""")
        app.page.goto(f"{base}{ROOT}/scout?thread={side}")
        app.page.evaluate("window.samePage = true")
        app.live()
        expect(app.chat.locator("[data-answering]")).to_contain_text(f"Paint the shed {name}")
        press(panel.get_by_role("button", name="Red"))
        eventually(lambda: sql(f"SELECT count(*) FROM bot_messages WHERE goal_id = '{goal}' AND body = 'Red'")[0][0] in (1, "1"), "the goal has its answer")
        eventually(lambda: sql(f"SELECT status FROM bot_goals WHERE id = '{goal}'")[0][0] != "needs_input", "the goal goes on")
        control("sql", q=f"UPDATE bot_goals SET status = 'canceled' WHERE id = '{goal}'")
        control("sql", q=f"UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE thread_id = '{side}' AND status = 'queued'")
        other, side = add_goal("scout", f"Pick a month {name}", "needs_input", "Which month: November or May?")
        control("say", thread=side, text="Shall I also order more paint?\n\n1. No\n2. Yes")
        app.page.goto(f"{base}{ROOT}/scout?thread={side}")
        app.page.evaluate("window.samePage = true")
        app.live()
        expect(app.row("order more paint")).to_be_visible()
        expect(panel).to_have_count(0)
        press(app.chat.get_by_role("button", name="Do not answer this goal"))
        press(panel.get_by_role("button", name="No"))
        eventually(lambda: sql(f"SELECT count(*) FROM bot_messages WHERE thread_id = '{side}' AND body = 'No' AND goal_id IS NULL")[0][0] in (1, "1"), "an ordinary message")
        check(sql(f"SELECT status FROM bot_goals WHERE id = '{other}'")[0][0] == "needs_input", "another question's answer went to the goal")
        control("sql", q=f"UPDATE bot_goals SET status = 'canceled' WHERE id = '{other}'")
    # a bot's list beside a request for approval gives no buttons that could be taken for it
    scout = main_thread("scout")
    control("sql", q=f"UPDATE bot_messages SET body = E'Which colour for the token?\\n\\n1. Red\\n2. Blue' WHERE thread_id = '{scout}'")
    app = App(browser, f"{ROOT}/scout")
    app.card_settled()
    expect(app.row("Which colour for the token?")).to_be_visible()
    expect(app.chat.locator("[data-quick-replies]")).to_have_count(0)
    app.done()


def waiting_message(browser):
    """A message that waits is edited, removed and sent now, on every device; when the bot has it already, nothing is lost or said twice."""
    chief = main_thread("chief")
    control("sql", q=f"UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE thread_id = '{chief}' AND status = 'queued'")
    turn_of = lambda text: sql(f"SELECT t.status, t.id::text, count(*) OVER () FROM bot_messages m JOIN bot_turns t ON t.id = m.turn_id WHERE m.body = '{text}'")
    for name, app, press in screens(browser):
        def post(text):
            app.box.fill(text)
            press(app.chat.get_by_role("button", name="Send", exact=True))
            expect(app.row(text)).to_have_attribute("data-kind", "message")
        post(f"First {name}")
        turn = control("start", thread=chief)
        control("sql", q=f"UPDATE bot_turns SET runtime = 'paseo', replied = true WHERE id = '{turn}'")
        control("write", turn=turn, kind="user_message", text="--- Turn (bot chief) ---")
        control("tool", turn=turn, text="cat MEMORY.md", status="completed")
        for text in [f"Water the ferns {name}", f"Order the seeds {name}", f"Paint the shed {name}"]:
            post(text)
        control("sql", q=f"UPDATE bot_turns SET replied = false WHERE id = '{turn}'")
        control("wake", thread=chief)
        other = Reader(browser, name)
        ferns, seeds, shed = app.row(f"Water the ferns {name}"), app.row(f"Order the seeds {name}"), app.row(f"Paint the shed {name}")
        expect(seeds.locator("[data-waiting]")).to_be_visible()
        app.still()
        if name == "phone":
            fits_a_finger(app, seeds.locator("[data-waiting] button"))
        shots(app, f"waiting-{name}")

        # edited: the same row, here and on the other device
        row = app.chat.locator(f"article[data-message-id='{ferns.get_attribute('data-message-id')}']")
        press(row.get_by_role("button", name="Edit"))
        field = row.get_by_role("textbox")
        expect(field).to_be_focused()
        check(field.input_value() == f"Water the ferns {name}", "the edit box has other words")
        check(field.bounding_box()["height"] <= 52, f"the edit box of one line is {field.bounding_box()['height']} px tall")
        field.fill(f"Water the mosses {name}")
        app.still()
        if name == "phone":
            fits_a_finger(app, row.locator("[data-edit] button"))
        shots(app, f"editing-{name}")
        press(row.get_by_role("button", name="Save"))
        expect(row.locator(".prose")).to_have_text(f"Water the mosses {name}")
        expect(row.locator("[data-edit]")).to_have_count(0)
        expect(other.row(f"Water the mosses {name}")).to_have_count(1)
        expect(other.row(f"Water the ferns {name}")).to_have_count(0)
        other.held("an edit")

        # removed, and its words can come back
        press(seeds.get_by_role("button", name="Remove"))
        expect(seeds).to_have_count(0)
        expect(other.row(f"Order the seeds {name}")).to_have_count(0)
        other.held("a removal")
        press(app.page.get_by_role("button", name="Put it in the box"))
        expect(app.box).to_have_value(f"Order the seeds {name}")
        app.box.fill("")

        # sent now: it joins the turn at work, over the one still waiting, and the bot is sent it once
        press(shed.get_by_role("button", name="Send now"))
        expect(shed.locator("[data-next]")).to_have_count(0)
        check(turn_of(f"Paint the shed {name}") == [["running", turn, 1]], f"{turn_of(f'Paint the shed {name}')}")
        n = sql(f"SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'text' LIKE '%Paint the shed {name}%'")[0][0]
        check(int(n) == 1, f"it was sent {n} times")
        expect(other.row(f"Paint the shed {name}").locator("[data-next]")).to_have_count(0)
        other.held("a message sent now")
        order = "() => [...document.querySelectorAll('section[data-shown] article')].slice(-3).map(a => a.dataset.kind + ':' + a.dataset.role)"
        eventually(lambda: app.page.evaluate(order) == ["message:user", "live:bot", "message:user"], "the sent one is over the reply under way")

        # the turn takes the last one while it is being changed here: what was typed stays, and goes as a new message
        press(row.get_by_role("button", name="Edit"))
        field.fill(f"Water the cacti {name}")
        control("reply", turn=turn, text=f"First answer {name}")
        control("finish", turn=turn, status="succeeded")
        taken = []

        def start_first(route):  # the turn starts while the edit is on its way
            taken.append(control("start", thread=chief))
            route.continue_()
        app.page.route("**/messages/*", start_first)
        press(row.get_by_role("button", name="Save"))
        expect(row.locator("[data-edit-note]")).to_contain_text("already has this message")
        expect(field).to_have_value(f"Water the cacti {name}")
        shots(app, f"too-late-{name}")
        app.page.unroute("**/messages/*")
        check(turn_of(f"Water the mosses {name}") == [["running", taken[0], 1]], "the message was changed or lost")
        press(row.get_by_role("button", name="Send as a new message"))
        expect(row.locator(".prose")).to_have_text(f"Water the mosses {name}")
        expect(app.row(f"Water the cacti {name}")).to_have_count(1)
        eventually(lambda: turn_of(f"Water the cacti {name}") != [], "the new message is posted")
        check(turn_of(f"Water the cacti {name}")[0][2] == 1, "it was posted twice")
        other.done()
        control("sql", q=f"UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE thread_id = '{chief}' AND status IN ('queued', 'running')")
        control("wake", thread=chief)


def stopped(browser):
    """Stopping a turn leaves a mark, over a reload and on another device, and moves nothing for who has scrolled up; a turn that fails leaves none."""
    chief = main_thread("chief")
    control("sql", q=f"UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE thread_id = '{chief}' AND status = 'queued'")
    for name, app, press in screens(browser):
        app.box.fill(f"Sort the example photos ({name})")
        press(app.chat.get_by_role("button", name="Send", exact=True))
        expect(app.row(f"photos ({name})")).to_have_attribute("data-kind", "message")
        turn = control("start", thread=chief)
        control("write", turn=turn, kind="user_message", text="--- Turn (bot chief) ---")
        control("write", turn=turn, text="Sorting the photos by day.\n\nThis is a longer reply that is still being written.")
        expect(app.chat.locator("[data-kind=live]")).to_contain_text("longer reply")
        other = Reader(browser, name)
        press(app.chat.get_by_role("button", name="Stop"))
        mark = f"[data-stopped='{turn}']"
        expect(app.chat.locator(mark)).to_contain_text("Stopped by you")
        expect(app.chat.locator("[data-kind=live]")).to_have_count(0)
        check(app.rows.last.get_attribute("data-key") == f"stop-{turn}", "the mark is not under the message")
        expect(other.chat.locator(mark)).to_have_count(1)
        other.held("the mark")
        other.done()

        # many turns later, and after a full reload, it is still there, in its place
        control("sql", q=f"""INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, error, host, started_at, finished_at)
            SELECT account_id, bot_id, id, 'message', 'failed', 'boom', 'host-1', now(), now() FROM bot_threads, generate_series(1, 12) WHERE id = '{chief}'""")
        control("say", thread=chief, text=f"Something else entirely ({name})")
        app.page.reload()
        app.page.evaluate("window.samePage = true")
        app.styled()
        app.live()
        expect(app.chat.locator(mark)).to_be_visible()
        expect(app.chat.locator("[data-stopped]")).to_have_count(1 if name == "desktop" else 2)
        check(app.row(f"photos ({name})").evaluate("a => a.nextElementSibling.dataset.key") == f"stop-{turn}", "the mark is somewhere else")
        shots(app, f"stopped-{name}")


def picture(width, height):
    """A PNG of width by height, with a stripe so that a move of it shows."""
    rows = b"".join(b"\0" + b"".join(bytes([240, 170, 60] if (x // 40 + y // 40) % 2 else [40, 90, 160]) for x in range(width)) for y in range(height))
    return b"\x89PNG\r\n\x1a\n" + b"".join(struct.pack(">I", len(d)) + k + d + struct.pack(">I", zlib.crc32(k + d)) for k, d in [
        (b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)), (b"IDAT", zlib.compress(rows)), (b"IEND", b"")])


def attach(name, data):
    """Stores a file and answers its reference."""
    return api("POST", "/api/attachments", {"name": name, "data": base64.b64encode(data).decode()})["reference"]


# the file shares, the only other sites whose pictures a message shows: the desktop part has one, the phone part the other
SHARED = {"desktop": "https://files.hackclub.com/example-harbour.png", "phone": "https://files.zachlatta.com/example-harbour.png"}
# how large the open picture is drawn, and where its middle is
PLACED = "e => { const r = e.getBoundingClientRect(); return { w: Math.round(r.width), x: Math.round(r.x + r.width / 2), y: Math.round(r.y + r.height / 2) }; }"


def picked_picture(browser):
    """Open the second picture at its center, with the chat scrolled back, before sending anything."""
    for size, app, press in screens(browser):
        page = app.page
        page.evaluate("""() => {
            window.freed = [];
            const revoke = URL.revokeObjectURL;
            URL.revokeObjectURL = url => { freed.push(url); revoke(url); };
        }""")
        app.box.fill("Which pattern?")
        app.chat.locator("input[type=file]").set_input_files([
            {"name": "sky.png", "mimeType": "image/png", "buffer": PNG},
            {"name": "notes.txt", "mimeType": "text/plain", "buffer": b"notes"},
            {"name": "tiles.png", "mimeType": "image/png", "buffer": picture(360, 180)},
        ])
        chips = app.chat.get_by_role("list", name="Attached files")
        thumb = chips.locator("img").last
        url = thumb.get_attribute("src")
        app.scroller("b => { b.scrollTop = b.scrollHeight / 3 }")
        app.still()
        app.settled()
        place = app.scroller(TOP)
        requests = []
        page.on("request", lambda req: requests.append(f"{req.method} {req.url}") if req.url.startswith(base) else None)
        view = page.locator("dialog[data-lightbox]")
        opener = chips.get_by_role("button", name="Open tiles.png")
        for how in ["outside", "Close", "Back", "Escape"]:
            if how == "Escape":
                opener.press("Enter")
            else:
                press(thumb)
            expect(view).to_have_attribute("aria-label", "tiles.png")
            expect(view.locator('[data-picture=shown] img')).to_have_attribute("src", url)
            expect(view.locator(".lightbox-bar")).to_contain_text("tiles.png")
            check(page.evaluate("freed") == [], "released a picture in the viewer")
            if how == "outside":
                stage = view.locator(".lightbox-stage")
                (stage.tap if size == "phone" else stage.click)(position={"x": 8, "y": 8})
            elif how == "Close":
                press(view.get_by_role("button", name="Close"))
            elif how == "Back":
                page.go_back()
            else:
                page.keyboard.press("Escape")
            expect(view).to_have_count(0)
            expect(opener).to_be_focused()
            expect(app.box).to_have_value("Which pattern?")
            expect(chips.locator("[title]")).to_have_text(["sky.png", "notes.txt", "tiles.png"])
            app.still()
            check(place == app.scroller(TOP), f"{size}: closing by {how} moved the chat")
        # a card on the page reads by itself, at any time: how its request stands, and its own frames; nothing else may be asked
        asked, cards = list(requests), {f"POST {base}/api/bots/mcp/tools/call", f"GET {base}/embed/embed.js"}
        for card in page.locator("iframe.mcp-app-frame").all():
            cards.add("GET " + card.evaluate("f => f.src"))
            cards.update("GET " + src for src in card.content_frame.locator("iframe.embed-frame").evaluate_all("all => all.map(f => f.src)"))
        extra = [r for r in asked if r not in cards]
        check(not extra, f"preview made requests: {extra}")
        if size == "phone":
            fits_a_finger(app, chips.get_by_role("button"))
        press(chips.get_by_role("button", name="Remove tiles.png"))
        expect(chips.locator("[title]")).to_have_text(["sky.png", "notes.txt"])
        check(page.evaluate("freed") == [url], "Remove should release just that preview")


def lightbox(browser):
    """A picture opens over the chat, not in a new tab: zoom, ways to close it, and what shows while it loads or when it does not."""
    chief = main_thread("chief")
    ref = attach("harbour.png", picture(1200, 800))
    for screen in [{}, PHONE]:
        phone, where = bool(screen), "phone" if screen else "desktop"
        from_share = SHARED[where]
        control("say", thread=chief, text=f"The harbour today.\n\n{ref}\n\n![The harbour from above]({from_share})\n\nThat is all.")
        fails = [True]
        app = App(browser, ROOT, shares=lambda route: route.abort() if fails[0] else route.fulfill(body=picture(600, 400), content_type="image/png"), **screen)
        page, tabs = app.page, []
        app.ctx.on("page", lambda p: tabs.append(p.url))
        press = lambda at, **options: at.tap(**options) if phone else at.click(**options)

        # until it is there its place says so; one that does not come says that, with a way to try again and the file itself
        held = []
        page.route("**/api/sql", lambda route: held.append(route) if "FROM attachments" in (route.request.post_data or "") else route.continue_())
        page.goto(f"{base}{ROOT}/chief")
        page.evaluate("window.samePage = true")
        row = app.row("The harbour today.").last
        chip = row.locator(".bot-attachment")
        expect(chip).to_have_attribute("data-picture", "loading")
        expect(chip).to_contain_text("Loading harbour.png")
        eventually(lambda: held, "the picture was asked for", page=page)
        shoot(app, f"picture-loading-{where}")
        for route in held:
            route.fulfill(status=500, json={"error": "the example server is away"})
        expect(chip).to_have_attribute("data-picture", "failed")
        expect(chip).to_contain_text("harbour.png did not load")
        for each in [chip.get_by_role("button", name="Retry"), chip.get_by_role("button", name="Download")]:
            check(not phone or each.bounding_box()["height"] >= 43.5, f"{each} is small on a phone")
        page.unroute("**/api/sql")
        shared = row.locator("[data-picture]").nth(1)
        shared.scroll_into_view_if_needed()
        expect(shared).to_have_attribute("data-picture", "failed")
        expect(shared.get_by_role("link", name="Open the file")).to_have_attribute("href", from_share)
        check(page.evaluate(FITS), "the page is wider than the screen")
        shoot(app, f"picture-failed-{where}")
        fails[0] = False
        # Both buttons are in view. If the first picture moves the second button during
        # Playwright's stability check, its next attempt would scroll the button to the bottom.
        for each in [chip, shared]:
            press(each.get_by_role("button", name="Retry"), scroll="none")
            expect(each).to_have_attribute("data-picture", "shown")
        app.drawn()
        check(app.scroller("b => b.scrollHeight - b.clientHeight - b.scrollTop") <= 1, "Retry moved the chat off the end")
        expect(app.chat.locator("[data-to-end]")).to_have_count(0)

        # a chat opened at its end stays there as its pictures come
        page.goto(f"{base}{ROOT}/chief")
        page.evaluate("window.samePage = true")
        for each in [chip, shared]:
            expect(each).to_have_attribute("data-picture", "shown")
        app.live()
        check(app.scroller("b => b.scrollHeight - b.clientHeight - b.scrollTop") <= 1, "the pictures left the chat short of its end")

        # reading in the middle of the chat, with the picture in view: opening and closing it moves nothing
        opens = chip.get_by_role("button", name="Open harbour.png")
        opens.evaluate("e => e.scrollIntoView({ block: 'center' })")  # all of it, or the press itself would scroll to it
        app.still()
        view = page.locator("dialog[data-lightbox]")
        whole = view.locator("img")
        was = page.evaluate(AT)

        def opened():
            press(opens)
            expect(view).to_be_visible()
            expect(view).to_have_attribute("aria-label", "harbour.png")
            expect(view).to_have_attribute("data-zoom", "1")

        def closed(how):
            expect(view).to_have_count(0)
            app.still()
            check(page.evaluate(AT) == was, f"{how}: the chat went from {was} to {page.evaluate(AT)}")
            check(opens.evaluate("e => e === document.activeElement"), f"{how}: the focus is not back on the picture")
            check(page.url == f"{base}{ROOT}/chief", f"{how}: the page is at {page.url}")

        opened()
        shoot(app, f"picture-open-{where}")
        page.keyboard.press("Escape")
        closed("Escape")
        opened()
        press(view.get_by_role("button", name="Close"))
        closed("Close")
        opened()
        page.touchscreen.tap(12, 880) if phone else page.mouse.click(12, 780)
        closed("a tap beside it")
        opened()
        page.go_back()
        closed("Back")

        # zoom: where the pointer or the fingers are, and back
        opened()
        size = page.viewport_size
        fitted = whole.evaluate(PLACED)
        check(fitted["w"] <= size["width"] and abs(fitted["x"] - size["width"] / 2) <= 1, f"it opens at {fitted}")
        zoom = lambda: float(view.get_attribute("data-zoom"))
        at = (fitted["x"] + 60, fitted["y"] + 30)
        if phone:
            tap2 = lambda: (page.touchscreen.tap(*at), page.touchscreen.tap(*at))
            tap2()
        else:
            page.mouse.click(*at)
        eventually(lambda: zoom() > 1.5, "a closer look")
        app.still()
        near = whole.evaluate(PLACED)
        check(near["w"] > fitted["w"] * 1.5, f"zoomed from {fitted} to {near}")
        if not phone:
            check(near["x"] < fitted["x"], f"it did not go closer to where it was pressed: {near}")
        shoot(app, f"picture-zoomed-{where}")
        # dragged, it moves, and stays open
        if phone:
            cdp = app.ctx.new_cdp_session(page)
            fingers = lambda kind, *points: cdp.send("Input.dispatchTouchEvent", {"type": kind, "touchPoints": [{"x": x, "y": y, "id": i} for i, (x, y) in enumerate(points)]})
            fingers("touchStart", at)
            fingers("touchMove", (at[0] + 40, at[1]))
            fingers("touchMove", (at[0] + 80, at[1]))
            fingers("touchEnd")
        else:
            page.mouse.move(*at)
            page.mouse.down()
            page.mouse.move(at[0] + 40, at[1], steps=4)
            page.mouse.up()
        app.still()
        check(whole.evaluate(PLACED)["x"] > near["x"] + 20 and zoom() > 1.5, f"dragged from {near} to {whole.evaluate(PLACED)}")
        if phone:
            page.wait_for_timeout(400)  # so that these are two taps of their own, not a third and a fourth
            tap2()
            eventually(lambda: zoom() == 1, "the whole picture again")
            fingers("touchStart", (180, 450), (230, 450))
            for n in range(1, 6):
                fingers("touchMove", (180 - 14 * n, 450), (230 + 14 * n, 450))
            fingers("touchEnd")
            check(2 < zoom() < 6, f"two fingers zoomed to {zoom()}")
            check(page.evaluate("visualViewport.scale") == 1, "the fingers zoomed the page itself")
        else:
            page.mouse.click(*at)
            eventually(lambda: zoom() == 1, "the whole picture again")
            page.mouse.wheel(0, -300)
            eventually(lambda: zoom() > 1.2, "the wheel zooms in")
            page.mouse.wheel(0, 3000)
            eventually(lambda: zoom() == 1, "the wheel zooms out, to the whole picture")
        # and by its buttons, which the keyboard reaches
        view.get_by_role("button", name="Zoom in").focus()
        page.keyboard.press("Enter")
        check(zoom() > 1, "Zoom in did nothing")
        press(view.get_by_role("button", name="Whole picture"))
        check(zoom() == 1, "the whole picture does not come back")
        for name in ["Zoom in", "Zoom out", "Close"]:
            box = view.get_by_role("button", name=name).bounding_box()
            check(not phone or min(box["width"], box["height"]) >= 43.5, f"{name} is {box}")
        page.keyboard.press("Escape")
        closed("after the zoom")

        # one that a message links to opens the same way
        shared.get_by_role("button").scroll_into_view_if_needed()
        press(shared.get_by_role("button", name="Open The harbour from above"))
        expect(view).to_have_attribute("aria-label", "The harbour from above")
        page.keyboard.press("Escape")
        expect(view).to_have_count(0)

        # and so does one the owner sent
        sent = app.rows.filter(has=page.get_by_role("button", name="Open mine.png"))
        before = sent.count()  # the phone's chat has the desktop's
        app.chat.locator("input[type=file]").set_input_files([{"name": "mine.png", "mimeType": "image/png", "buffer": PNG}])
        press(app.chat.get_by_role("button", name="Send"))
        expect(sent).to_have_count(before + 1)
        mine = sent.last
        expect(mine).to_have_attribute("data-role", "user")
        press(mine.get_by_role("button", name="Open mine.png"))
        expect(view).to_be_visible()
        # what comes meanwhile is there afterwards, and the picture stays open
        said = app.row("Said behind the picture").count()
        control("say", thread=chief, text="Said behind the picture")
        expect(app.row("Said behind the picture")).to_have_count(said + 1)
        expect(view).to_be_visible()
        page.keyboard.press("Escape")
        expect(view).to_have_count(0)
        check(not tabs, f"new tabs opened: {tabs}")

        # a tapped notification goes to its chat, not behind the picture, and Back comes from there
        press(mine.get_by_role("button", name="Open mine.png"))
        expect(view).to_be_visible()
        page.evaluate("() => navigator.serviceWorker.dispatchEvent(new MessageEvent('message', { data: { type: 'open', path: '/bots/scout' } }))")
        expect(view).to_have_count(0)
        check(page.url == f"{base}{ROOT}/scout", f"the notification led to {page.url}")
        page.go_back()
        expect(app.row("Said behind the picture").last).to_be_visible()
        check(page.url == f"{base}{ROOT}/chief", f"Back led to {page.url}")
        app.done()


# the running fades of a live reply's own blocks: which, how long, and from when
FADES = """a => [...a.querySelectorAll('.prose > *')].map(e => [e.textContent.slice(0, 20), e.getAnimations().map(x => [x.effect.getComputedTiming().duration, x.effect.getComputedTiming().iterations, Math.round(x.currentTime)]), getComputedStyle(e).animationName, getComputedStyle(e).animationDuration])"""


def arriving(browser):
    """A block that is new in a reply fades in; what was there does not fade again, and nothing moves."""
    chief = main_thread("chief")
    for screen in [{}, PHONE]:
        app = App(browser, f"{ROOT}/chief", **screen)
        expect(app.row("Answer 40.").first).to_be_visible()
        check(not app.scroller("b => [...b.querySelectorAll('.prose, .prose *')].filter(e => e.getAnimations().length).length"), "what a chat opens with fades in")
        api("POST", "/api/bots/chief/messages", {"text": "What is left?"})
        expect(app.row("What is left?").last).to_be_visible()
        turn = control("start", thread=chief)
        live = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
        expect(live).to_be_visible()
        said = ["The first thing is the hall."]
        # every fade that starts, by the words it starts on
        live.evaluate("""a => { window.fades = []; a.closest('[data-chat]').addEventListener('animationstart', e => { if (e.animationName === 'bots-next-arrive') fades.push(e.target.textContent); }); }""")
        control("write", turn=turn, text=said[0])
        first = live.locator(".prose > p").first
        expect(first).to_have_text(said[0])
        app.page.wait_for_function("fades.length === 1")
        app.mark(first)
        app.still()
        app.page.evaluate("getSelection().selectAllChildren(document.querySelector('section[data-shown] article[data-kind=live] .prose > p'))")
        for more in ["The second is the menu.", "The third is the music."]:
            said.append(more)
            control("rewrite", turn=turn, text="\n\n".join(said))
            expect(live).to_contain_text(more)
            got = live.evaluate(FADES)
            check(got[-1][1] and got[-1][1][0][0] == 600 and got[-1][1][0][1] == 1, f"the new block does not fade once for 0.6 s: {got}")
            check(not got[0][1], f"the first block fades again: {got}")
            app.still()
        check(app.page.evaluate("fades") == said, f"fades: {app.page.evaluate('fades')}")
        check(app.marked(first), "the first block was drawn again")
        check(app.page.evaluate("getSelection().toString()").strip() == said[0], "the selection was lost")
        check(all(not f[1] for f in live.evaluate(FADES)), "a fade goes on")
        print("fades" + (" on a phone" if screen else ""), app.page.evaluate("fades"))

        # one that grows while it fades goes on where it was, and does not start over
        said.append("The fourth")
        control("rewrite", turn=turn, text="\n\n".join(said))
        expect(live).to_contain_text("The fourth")
        app.page.wait_for_timeout(250)  # into its fade, which is what is measured
        before = live.evaluate("a => +getComputedStyle(a.querySelector('.prose > :last-child')).opacity")
        said[-1] = "The fourth is the lights."
        control("rewrite", turn=turn, text="\n\n".join(said))
        expect(live).to_contain_text("the lights.")
        after = live.evaluate("a => +getComputedStyle(a.querySelector('.prose > :last-child')).opacity")
        check(after >= before, f"a block that grew went from {before} back to {after}")

        # scrolled up, what is read stays where it is as blocks come
        app.still()
        app.scroller("b => { b.scrollTop -= 700 }")
        app.still()
        was = app.page.evaluate(AT)
        for n in range(5, 9):
            said.append(f"Thing {n} is small.")
            control("rewrite", turn=turn, text="\n\n".join(said))
            expect(live).to_contain_text(f"Thing {n} is small.")
            check(app.page.evaluate(AT) == was, f"block {n} moved {was} to {app.page.evaluate(AT)}")

        # the reply that is posted takes over with no fade; for who wants no motion there is none at all
        app.still()
        app.page.evaluate("fades.length = 0")
        control("reply", turn=turn, text="\n\n".join(said))
        control("finish", turn=turn, status="succeeded")
        expect(live).to_have_attribute("data-kind", "message")
        app.drawn()
        check(app.page.evaluate("fades") == [], "the posted reply faded in again")
        app.done()

        app = App(browser, f"{ROOT}/chief", reduced_motion="reduce", **screen)
        api("POST", "/api/bots/chief/messages", {"text": "And now?"})
        turn = control("start", thread=chief)
        live = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
        expect(live).to_contain_text("Thinking…")
        control("write", turn=turn, text="One.")
        expect(live).to_contain_text("One.")
        control("rewrite", turn=turn, text="One.\n\nTwo.")
        expect(live).to_contain_text("Two.")
        got = live.evaluate(FADES)
        check(len(got) == 2 and all(not f[1] and f[2] == "none" for f in got), f"with reduced motion: {got}")
        check(live.locator(".prose > .arriving").count() >= 1, "the new block was not marked as new, so this proves nothing")
        print("reduced motion" + (" on a phone" if screen else ""), got)
        control("finish", turn=turn, status="succeeded")
        app.done()


def _copying(browser, screens):
    chief = main_thread("chief")
    ref = attach("menu.txt", b"tea")
    body = "Two options, with **prices**:\n\n| Option | Price |\n| --- | --- |\n| Tea | $2.00 |\n| `Cocoa` with cream | $3.50 |\n\n- Order by Friday\n\n```sh\norder tea\n```"
    for screen in screens:
        phone, where = bool(screen), "phone" if screen else "desktop"
        control("say", thread=chief, text=f"{body}\n\n{ref}\n\nDetails\n\nPrices are from {where}.")
        api("POST", "/api/bots/chief/messages", {"text": f"Copy me,\nboth lines ({where})"})
        app = App(browser, f"{ROOT}/chief", permissions=["clipboard-read", "clipboard-write"], **screen)
        clip = lambda: app.page.evaluate("navigator.clipboard.readText()")
        reply, mine = app.row("Two options").last, app.row("Copy me,").last
        expect(mine).to_be_visible()
        seen = lambda e: e.evaluate("e => { let o = 1; for (; e; e = e.parentElement) o *= getComputedStyle(e).opacity; return o; }")
        for row, want in [(mine, f"Copy me,\nboth lines ({where})"), (reply, f"{body}\n\nmenu.txt\n\nDetails\n\nPrices are from {where}.")]:
            copy = row.get_by_role("button", name="Copy message")
            expect(copy).to_have_count(1)
            copy.scroll_into_view_if_needed()
            height = row.evaluate("e => e.offsetHeight")
            if phone:
                check(seen(copy) == 1, "on touch, Copy does not show by itself")
                box = copy.evaluate("""e => { const r = e.getBoundingClientRect(), hit = (x, y) => e.contains(document.elementFromPoint(x, y)), x = r.x + r.width / 2, y = r.y + r.height / 2;
                    let [l, t, b, w] = [0, 0, 0, 0]; while (hit(x - l - 1, y)) l++; while (hit(x + w + 1, y)) w++; while (hit(x, y - t - 1)) t++; while (hit(x, y + b + 1)) b++; return [l + w, t + b]; }""")
                check(min(box) >= 42, f"a finger has {box} px for Copy")
                shoot(app, f"copy-message-{where}")
                copy.tap()
            else:
                app.page.mouse.move(5, 5)
                eventually(lambda: seen(copy) == 0, "Copy is quiet")
                row.hover()
                eventually(lambda: seen(copy) == 1, "Copy shows on hover")
                shoot(app, f"copy-message-{where}")
                copy.click()
            done = row.locator("[data-copied]")
            expect(done).to_have_attribute("aria-label", "Copied")
            check(clip() == want, f"copied {clip()!r}, not {want!r}")
            check(row.evaluate("e => e.offsetHeight") == height, "the tick changed the row's height")
            shoot(app, f"copied-message-{where}")
            expect(copy).to_have_count(1, timeout=4000)

        table, pre = reply.locator(".prose table"), reply.locator(".prose pre")
        for what, name, want in [(table, "Copy table", "Option\tPrice\nTea\t$2.00\nCocoa with cream\t$3.50"), (pre, "Copy code", "order tea\n")]:
            copy = reply.get_by_role("button", name=name)
            what.scroll_into_view_if_needed()
            if phone:
                check(seen(copy) == 1 and copy.bounding_box()["height"] >= 43.5, f"{name} on touch: {copy.bounding_box()}")
                a, b = copy.bounding_box(), what.locator("th, code").first.bounding_box()
                check(a["y"] + a["height"] <= b["y"] + 1, f"{name} ({a}) covers what it copies ({b})")
                copy.tap()
            else:
                app.page.mouse.move(5, 5)
                eventually(lambda: seen(copy) == 0, f"{name} is quiet")
                what.hover()
                if what is table:
                    a, b = copy.bounding_box(), what.locator("th").last.evaluate("e => { const r = document.createRange(); r.selectNodeContents(e); return r.getBoundingClientRect().top; }")
                    check(a["y"] + a["height"] <= b, f"{name} ({a}) covers a heading at {b}")
                shoot(app, f"{name.lower().replace(' ', '-')}-{where}")
                copy.click()
            expect(copy).to_have_text("Copied")
            expect(copy.locator("svg")).to_be_visible()
            check(clip() == want, f"copied {clip()!r}, not {want!r}")
            shoot(app, f"{name.lower().replace(' ', '-')}-done-{where}")
            expect(copy).to_have_text("Copy", timeout=4000)
        check(app.page.evaluate(FITS), "the page is wider than the screen")

        # by the keyboard; and a clipboard that refuses is not a tick
        app.page.evaluate("() => { navigator.clipboard.writeText = () => Promise.reject(new Error('no')); }")
        copy = reply.get_by_role("button", name="Copy message")
        copy.focus()
        check(phone or eventually(lambda: seen(copy) == 1, "Copy shows on focus"), "")
        app.page.keyboard.press("Enter")
        expect(reply.get_by_role("button", name="Copy failed")).to_have_count(1)
        expect(reply.locator("[data-copied]")).to_have_count(0)
        app.done()


def copying_desktop(browser):
    _copying(browser, [{}])


def copying_phone(browser):
    _copying(browser, [PHONE])


def copying(browser):
    """A whole message, a table and code each have a Copy, which ticks once it has worked."""
    _copying(browser, [{}, PHONE])


CODES = {
    "go": ('// tally counts\nfunc tally(n int) string {\n\treturn "about " + name(n, 12)\n}', {"note": "// tally counts", "key": "func", "str": '"about "', "num": "12", "fn": "tally"}),
    "python": ('# greet\ndef greet(name):\n    return f"hello {name}", 3', {"note": "# greet", "key": "def", "str": 'f"hello {name}"', "num": "3", "fn": "greet"}),
    "json": ('{"name": "tea", "price": 2.5, "hot": true}', {"fn": '"name"', "str": '"tea"', "num": "2.5", "key": "true"}),
}
PATCH = "diff --git a/menu.txt b/menu.txt\n--- a/menu.txt\n+++ b/menu.txt\n@@ -1,4 +1,4 @@\n tea\n-coffee\n--- milk\n+cocoa\n juice\n"


def coloured(browser):
    """Code and diffs are coloured, after the chat shows, in both themes; the words and the layout stay as they were."""
    chief = main_thread("chief")
    text = "\n\n".join(f"```{lang}\n{code}\n```" for lang, (code, _) in CODES.items())
    control("say", thread=chief, text=f"The change:\n\n```diff\n{PATCH}```\n\n{text}\n\n```\nplain words, 12\n```")
    seen = {}
    for scheme in ["dark", "light"]:
        for screen in [{}, PHONE]:
            app = App(browser, ROOT, color_scheme=scheme, permissions=["clipboard-read", "clipboard-write"], **screen)
            where = f"{scheme}-{'phone' if screen else 'desktop'}"
            # the words are on the screen before any of them is coloured, and nothing moves when they are
            app.page.add_init_script("""(() => { window.steps = []; const look = () => {
                const row = [...document.querySelectorAll('section[data-shown] article')].find(a => a.textContent.includes('The change:'));
                if (row) steps.push([row.querySelectorAll('[class^=tok-]').length, row.offsetHeight]);
                if (steps.length < 200) requestAnimationFrame(look); }; requestAnimationFrame(look); })()""")
            app.page.goto(f"{base}{ROOT}/chief")
            app.page.evaluate("window.samePage = true")
            row = app.row("The change:").last
            diff = row.locator("pre code.language-diff")
            expect(diff.locator(".tok-add")).to_have_text("+cocoa\n")
            check(diff.locator(".tok-del").all_text_contents() == ["-coffee\n", "--- milk\n"], f"removed: {diff.locator('.tok-del').all_text_contents()}")
            check(diff.locator(".tok-hunk").all_text_contents() == ["@@ -1,4 +1,4 @@\n"], "the hunk's line")
            check(len(diff.locator(".tok-meta").all_text_contents()) == 3, f"the diff's head: {diff.locator('.tok-meta').all_text_contents()}")
            check(diff.evaluate("e => e.textContent") == PATCH, "the diff's words changed")
            for lang, (code, wants) in CODES.items():
                at = row.locator(f"pre code.language-{lang}")
                for kind, words in wants.items():
                    expect(at.locator(f".tok-{kind}").first).to_have_text(words)
                check(at.evaluate("e => e.textContent") == code + "\n", f"{lang}: the words changed")
            check(row.locator("pre").last.locator("[class^=tok-]").count() == 0, "code of no language is coloured")
            steps = app.page.evaluate("steps")
            check(steps[0][0] == 0, f"the chat waited for the colours: {steps[:4]}")
            check(len({h for _, h in steps}) == 1, f"the colours moved the chat: {[s for i, s in enumerate(steps) if not i or s != steps[i - 1]]}")
            # each kind is told from the others, and all can be read
            colors = {k: row.locator(f".tok-{k}").first.evaluate("e => getComputedStyle(e).color") for k in ["note", "key", "str", "num", "fn", "add", "del", "hunk", "meta"]}
            check(len({colors[k] for k in ["note", "key", "str", "num", "fn"]}) == 5 and colors["add"] != colors["del"], f"{where}: {colors}")
            fills = [row.locator(f".tok-{k}").first.evaluate("e => getComputedStyle(e).backgroundColor") for k in ["add", "del"]]
            check(len(set(fills)) == 2 and "rgba(0, 0, 0, 0)" not in fills, f"{where}: the lines are not tinted: {fills}")
            low = [t for t in app.measure()["text"] if t[0] < 4.5]
            check(not low, f"{where}: too little contrast: {low}")
            code = [t[0] for t in app.measure()["text"] if t[3] and any(t[3].strip() in w for c, w in [(0, "// tally counts func return tally name + cocoa - coffee")])]
            check(min(code or [21]) >= 7, f"{where}: the code's least contrast is {min(code)}")
            seen.setdefault(scheme, colors)
            check(app.page.evaluate(FITS), "the page is wider than the screen")
            row.locator("pre").first.scroll_into_view_if_needed()
            shoot(app, f"code-{where}")
            # what is copied, or selected, is the words alone
            button = row.get_by_role("button", name="Copy code").first
            button.tap() if screen else (row.locator("pre").first.hover(), button.click())
            expect(button).to_have_text("Copied")
            check(app.page.evaluate("navigator.clipboard.readText()") == PATCH, "Copy took something else")
            app.done()
    check(seen["dark"] != seen["light"], "both themes have the same colours")

    # in a reply that is being written the colours do not come and go
    api("POST", "/api/bots/chief/messages", {"text": "Write some code"})
    app = App(browser, f"{ROOT}/chief")
    turn = control("start", thread=chief)
    live = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
    expect(live).to_contain_text("Thinking…")
    control("write", turn=turn, text="The code:\n\n```go\nfunc one() {}\n```")
    expect(live.locator(".tok-key")).to_have_count(1)
    live.evaluate("""a => { window.bare = 0; const look = () => { if (a.querySelector('pre') && !a.querySelector('.tok-key')) bare++; requestAnimationFrame(look); }; look(); }""")
    for n in range(2, 6):
        control("rewrite", turn=turn, text="The code:\n\n```go\n" + "func one() {}\n" * n + "```")
        expect(live.locator(".tok-key")).to_have_count(n)
    check(app.page.evaluate("bare") == 0, "the colours went away while the code grew")
    app.done()


def run(parts):
    """run runs the part asked for, a function of parts, in a browser of its own."""
    with sync_playwright() as p:
        exe = cached_chromium()
        args = ["--use-fake-device-for-media-stream", "--use-fake-ui-for-media-stream"]
        try:
            chromium = p.chromium.launch(executable_path=exe, args=args) if exe else p.chromium.launch(args=args)
        except Exception as exc:
            print(f"SKIP: chromium unavailable: {exc}")
            sys.exit(77)
        began = time.time()
        try:
            parts[part](chromium)
        except Exception:
            pictures(part, chromium.contexts)
            raise
        print(f"ok {part} in {time.time() - began:.1f}s")
        chromium.close()


def run_worker(parts):
    """run_worker keeps one Chromium browser open and runs JSON-line part requests from stdin,
    closing all contexts after each part so parallel subtests reuse a warm browser without
    spawning uv, Python, Playwright, and Chromium per part."""
    global base, cookie_name, cookie_value, part
    proto_out = sys.stdout
    sys.modules.setdefault("bots_next_browser", sys.modules[__name__])  # what the other suites import is this one
    suites = {"": parts}
    with sync_playwright() as p:
        exe = cached_chromium()
        args = ["--use-fake-device-for-media-stream", "--use-fake-ui-for-media-stream"]
        try:
            chromium = p.chromium.launch(executable_path=exe, args=args) if exe else p.chromium.launch(args=args)
        except Exception as exc:
            print(f"SKIP: chromium unavailable: {exc}", file=proto_out, flush=True)
            sys.exit(77)
        print(json.dumps({"ready": True}), file=proto_out, flush=True)
        try:
            for line in sys.stdin:
                line = line.strip()
                if not line:
                    continue
                req = json.loads(line)
                base = req["url"]
                cookie_name = req["cookie_name"]
                cookie_value = req["cookie_value"]
                part = req["part"]
                suite = req.get("suite", "")
                browser_help.network_changes.clear()
                browser_help.offline.clear()
                browser_help.refusals.clear()
                buf = io.StringIO()
                began = time.time()
                ok = True
                changed = False  # the computer's network, before the part failed
                err_text = ""
                try:
                    with contextlib.redirect_stdout(buf), contextlib.redirect_stderr(buf):
                        if suite not in suites:  # a module beside this one
                            suites[suite] = vars(importlib.import_module(suite))
                        suites[suite][part](chromium)
                        browser_help.no_refusals()
                        print(f"ok {part} in {time.time() - began:.1f}s")
                except Exception:
                    ok = False
                    err_text = traceback.format_exc()
                    with contextlib.redirect_stdout(buf), contextlib.redirect_stderr(buf):
                        changed = browser_help.changed_until_now(chromium)
                        try:
                            pictures(part, chromium.contexts)
                        except Exception:
                            pass
                finally:
                    for ctx in list(chromium.contexts):
                        try:
                            ctx.close()
                        except Exception:
                            pass
                print(json.dumps({"ok": ok, "out": buf.getvalue(), "err": err_text, "networkChanged": changed}), file=proto_out, flush=True)
        finally:
            try:
                chromium.close()
            except Exception:
                pass


if __name__ == "__main__":
    if sys.argv[1:] == ["--worker"]:
        run_worker(globals())
    else:
        run(globals())
