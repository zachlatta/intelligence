"""Headless Chromium test of the new Bots app (/bots-next), one part per run (TestBotsNextBrowser).

Arguments: base URL, session cookie name and value, and the part (a function below). The server's
/__test/ routes (bots_next_browser_test.go) play the bots' host and a bad connection. Exit 77 skips
when Playwright or Chromium is unavailable; a failed check exits 1.
"""
import glob
import json
import re
import struct
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import zlib
from pathlib import Path

try:
    from playwright.sync_api import expect, sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, cookie_name, cookie_value, part = sys.argv[1:5]
PIXELS = b"".join(b"\0" + bytes([40, 120, 200]) * 24 for _ in range(16))
PNG = b"\x89PNG\r\n\x1a\n" + b"".join(struct.pack(">I", len(d)) + k + d + struct.pack(">I", zlib.crc32(k + d)) for k, d in [
    (b"IHDR", struct.pack(">IIBBBBB", 24, 16, 8, 2, 0, 0, 0)), (b"IDAT", zlib.compress(PIXELS)), (b"IEND", b"")])
expect.set_options(timeout=10000)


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
    if action == "down":
        time.sleep(0.2)  # its connections close just after this answer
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


def eventually(fn, what, seconds=10):
    end = time.time() + seconds
    while True:
        got = fn()
        if got:
            return got
        check(time.time() < end, f"never: {what}")
        time.sleep(0.05)


class App:
    """One browser page signed in, and the chat it shows."""

    def __init__(self, browser, path="/bots-next", wait=True, **ctx):
        ctx = {"viewport": {"width": 1280, "height": 800}, **ctx}
        self.ctx = browser.new_context(**ctx)
        self.ctx.add_cookies([{"name": cookie_name, "value": cookie_value, "url": base}])
        self.page = self.ctx.new_page()
        self.errors = []
        self.page.on("pageerror", lambda e: self.errors.append(str(e)))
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

    def done(self):
        check(not self.errors, f"page errors: {self.errors}")
        check(self.page.evaluate("window.samePage === true"), "the page was loaded again")
        self.ctx.close()


def sending(browser):
    app = App(browser, "/bots-next/chief")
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


def streaming(browser):
    app = App(browser, "/bots-next/chief", permissions=["clipboard-read", "clipboard-write"])
    chief = main_thread("chief")
    app.send("How is the example launch?")
    expect(app.row("How is the example launch?")).to_have_attribute("data-kind", "message")
    turn = control("start", thread=chief)
    live = app.chat.locator(f"article[data-turn-id='{turn}'][data-role=bot]")
    expect(live).to_contain_text("Thinking…")
    expect(app.chat.locator("[data-status]")).to_have_text("Working…")
    expect(app.roster("chief").locator("[data-preview]")).to_have_text("Working…")
    app.mark(live)

    control("tool", turn=turn, text="git status", status="running")
    steps = live.locator("details[data-tools]")
    expect(steps).to_contain_text("git status")
    steps.locator("summary").click()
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
    expect(app.chat.locator(f"[data-turn-failed='{turn}']")).to_contain_text("the example host went away")

    # code can be copied
    control("say", thread=chief, text="Run this:\n\n```\nmake example\n```")
    app.chat.locator("pre").last.hover()
    app.chat.get_by_role("button", name="Copy code").last.click()
    expect(app.chat.get_by_role("button", name="Copy code").last).to_have_text("Copied")
    check(app.page.evaluate("navigator.clipboard.readText()").strip() == "make example", "Copy copied something else")

    # /goal answers in the chat, and works in a thread of its own: its strip is only there
    expect(app.page.locator("[data-goal-strip]")).to_have_count(0)
    app.send("/goal Tidy the example docs")
    strip = app.chat.locator("[data-goal-strip]")
    expect(app.row("Started goal")).to_have_count(1)
    expect(strip).to_have_count(0)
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
    expect(app.chat.locator("[data-status]")).to_have_text("Working…")
    strip.get_by_role("button", name="Pause").click()
    expect(strip).to_have_count(0)
    app.done()


def switching(browser):
    app = App(browser)
    expect(app.page.get_by_role("heading", name="Chief is ready")).to_be_visible()
    app.open("chief")
    expect(app.row("Two things")).to_have_count(1)
    check(app.page.url == base + "/bots-next/chief" and app.page.title().startswith("Chief"), f"at {app.page.url}, {app.page.title()}")
    app.box.fill("A draft for Chief")
    app.open("scout")
    expect(app.row("Please review this example token request.")).to_have_count(1)
    check(app.box.input_value() == "", "Scout's box has Chief's draft")
    app.box.fill("A draft for Scout")

    # an MCP App stays as it is, whatever else happens (its page is loaded once)
    frame = app.chat.locator("iframe.mcp-app-frame")
    expect(frame).to_have_count(1)
    app.chat.frame_locator("iframe.mcp-app-frame").get_by_text("Waiting for your decision").first.wait_for()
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
    check(frame.get_attribute("sandbox") == "allow-scripts allow-forms allow-same-origin", "the review app's sandbox changed")
    app.page.go_forward()
    expect(app.row("Two things")).to_be_visible()

    # the roster is live while another chat is open
    order = lambda: app.page.locator("[data-roster] li").evaluate_all("els => els.slice(0, 2).map(e => e.dataset.bot)")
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
    classic = menu.get_by_role("link", name="Open in classic Bots").get_attribute("href")
    check(classic == "/bots/chief?" + side.split("?")[1], f"classic link {classic}")
    menu.get_by_role("link", name="Main").click()
    expect(app.row("Two things")).to_be_visible()
    app.chat.get_by_role("button", name="Chief: threads").click()
    menu.get_by_role("link", name="weekly-plan").click()
    reader = app.page.locator("[data-reader]")
    expect(reader.locator("strong")).to_have_text("Ship")
    check(app.page.url.endswith("/bots-next/chief/pages/weekly-plan"), f"the page is at {app.page.url}")
    reader.get_by_role("button", name="Back to Chief").click()
    expect(app.row("Two things")).to_be_visible()

    # search, folds, the classic link, an archived bot, an address of nobody
    search = app.page.get_by_role("searchbox", name="Search bots")
    search.fill("feeds")
    expect(app.page.locator("[data-roster] li")).to_have_count(1)
    search.fill("nobody-at-all")
    expect(app.page.get_by_text("No bot matches.")).to_be_visible()
    search.fill("")
    expect(app.page.get_by_role("link", name="Back to classic Bots")).to_have_attribute("href", "/bots")
    app.page.get_by_text("Paused (1)").click()
    app.open("helper")
    expect(app.chat).to_contain_text("This bot is paused")
    app.page.get_by_text("Archived (1)").click()
    app.open("gone")
    expect(app.chat).to_contain_text("This bot is archived")
    expect(app.box).to_have_count(0)
    app.done()

    deep = App(browser, side[len(base):])
    expect(deep.row("A side question")).to_have_count(1)
    deep.page.reload()
    deep.page.evaluate("window.samePage = true")
    expect(deep.row("A side question")).to_have_count(1)
    # its page switcher is the shared one, and other pages do not get the app's styles
    deep.page.locator(".nav-sw-btn").click()
    expect(deep.page.locator("#nav-menu")).to_be_visible()
    deep.done()
    for scheme, bg in [("light", 200), ("dark", 60)]:
        app = App(browser, "/bots-next/chief", color_scheme=scheme)
        shade = app.page.evaluate("Number(getComputedStyle(document.querySelector('section[data-shown]')).backgroundColor.match(/\\d+/)[0])")
        check(shade > bg if scheme == "light" else shade < bg, f"{scheme}: background {shade}")
        app.done()


def scrolling(browser):
    app = App(browser, "/bots-next/chief")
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
    app.page.wait_for_timeout(150)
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
    control("reply", turn=turn, text=text)
    control("finish", turn=turn, status="succeeded")
    control("say", thread=chief, text="And another message")
    expect(app.row("And another message")).to_have_count(1)
    app.page.set_viewport_size({"width": 1280, "height": 700})
    app.page.wait_for_timeout(200)
    moved = app.page.evaluate("window.moved")
    check(moved <= 1, f"what was being read moved {moved} px")
    button = app.page.locator("section[data-shown] [data-to-end]")
    expect(button).to_have_text("New messages")

    # the place is kept: over another chat, and over a reload
    app.page.mouse.wheel(0, -1500)
    app.page.wait_for_timeout(200)
    place = """b => { const top = b.getBoundingClientRect().top;
        const el = [...b.querySelectorAll('article')].find(a => a.getBoundingClientRect().bottom > top + 1);
        return [el.textContent.slice(0, 30), Math.round(el.getBoundingClientRect().top - top)]; }"""
    was = app.scroller(place)
    app.open("scout")
    expect(app.row("Please review")).to_be_visible()
    control("say", thread=chief, text="Said while away")
    app.open("chief")
    expect(app.row("Said while away")).to_have_count(1)
    now = app.scroller(place)
    check(now[0] == was[0] and abs(now[1] - was[1]) <= 1, f"after another chat: {was} became {now}")
    app.page.reload()
    app.page.evaluate("window.samePage = true")
    expect(app.row("Said while away")).to_have_count(1)
    app.page.wait_for_timeout(200)
    now = app.scroller(place)
    check(now[0] == was[0] and abs(now[1] - was[1]) <= 1, f"after a reload: {was} became {now}")

    button.click()
    eventually(lambda: app.scroller(left) <= 1, "back at the end")
    expect(button).to_have_count(0)
    # a draft of several lines makes the box taller: at the end, the chat goes on following
    app.box.click()
    for n in range(4):
        app.page.keyboard.type(f"line {n}")
        app.page.keyboard.press("Shift+Enter")
        app.page.wait_for_timeout(60)
        check(app.scroller(left) <= 1, f"line {n} of a draft left the chat {app.scroller(left)} px from its end")
    expect(button).to_have_count(0)
    control("say", thread=chief, text="Said over a long draft")
    expect(app.row("Said over a long draft")).to_be_visible()
    eventually(lambda: app.scroller(left) <= 1, "following over a long draft")
    # and scrolled up, typing does not move what is read
    app.chat.locator("[data-chat]").hover()
    app.page.mouse.wheel(0, -700)
    app.page.wait_for_timeout(200)
    was = app.scroller(place)
    app.box.focus()
    for key in ["a", "Shift+Enter", "b", "Backspace", "Backspace"]:
        app.page.keyboard.press(key)
        app.page.wait_for_timeout(60)
    now = app.scroller(place)
    check(now[0] == was[0] and abs(now[1] - was[1]) <= 1, f"typing moved {was} to {now}")

    # after 2 minutes without a move, the next message goes to the end; live activity does not
    app.page.evaluate("() => { const real = Date.now; Date.now = () => real() + 125000; }")
    app.page.wait_for_timeout(200)
    check(app.scroller(left) > 100, "it moved with no new message")
    control("say", thread=chief, text="Said after two minutes")
    expect(app.row("Said after two minutes")).to_be_visible()
    eventually(lambda: app.scroller(left) <= 1, "an inactive reader is taken to a new message")
    app.box.fill("")
    # a move counts: the next one leaves the reader alone
    app.chat.locator("[data-chat]").hover()
    app.page.mouse.wheel(0, -900)
    app.page.wait_for_timeout(200)
    control("say", thread=chief, text="Said to an active reader")
    expect(app.row("Said to an active reader")).to_have_count(1)
    check(app.scroller(left) > 100, "an active reader was moved")

    # sending goes to the end from anywhere
    app.page.mouse.wheel(0, -900)
    eventually(lambda: app.scroller(left) > 100, "scrolled up again")
    app.send("From up here")
    eventually(lambda: app.scroller(left) <= 1, "a sent message is in view")
    app.done()


def phone(browser):
    app = App(browser, viewport={"width": 390, "height": 844}, is_mobile=True, has_touch=True, device_scale_factor=2, permissions=["microphone"])
    chief = main_thread("chief")
    said = []

    def speech(ws):  # AssemblyAI's stream: it hears three words
        ws.send(json.dumps({"type": "Begin"}))
        ws.send(json.dumps({"type": "Turn", "turn_order": 0, "transcript": "Said out loud"}))
        ws.on_message(lambda m: (said.append(m), ws.send(json.dumps({"type": "Termination"}))) if isinstance(m, str) and "Terminate" in m else None)
    app.page.route_web_socket(re.compile("assemblyai"), speech)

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

    small = """() => [...document.querySelectorAll('#bots-next button, #bots-next a, #bots-next summary, #bots-next input, #bots-next select, #bots-next textarea, .topbar button')]
        .filter(e => e.checkVisibility({ visibilityProperty: true, opacityProperty: false }) && !e.closest('.prose') && e.type !== 'checkbox' && e.type !== 'radio' && !e.closest('[inert]'))
        .map(e => [e.getAttribute('aria-label') || e.textContent.trim().slice(0, 40) || e.name, e.getBoundingClientRect()])
        .filter(([, r]) => r.width > 0 && (r.height < 43.5 || r.width < 40)).map(([n, r]) => `${n}: ${Math.round(r.width)}x${Math.round(r.height)}`)"""
    fits = "() => document.documentElement.scrollWidth <= innerWidth && [...document.querySelectorAll('section[data-shown] [data-chat], [data-roster] nav')].every(e => e.scrollWidth <= e.clientWidth)"
    check(not app.page.evaluate(small), f"small targets in the roster: {app.page.evaluate(small)}")
    app.page.goto(base + "/bots-next/chief")
    app.page.evaluate("window.samePage = true")
    expect(app.row("Two things")).to_be_visible()
    check(not app.page.evaluate(small), f"small targets in a chat: {app.page.evaluate(small)}")
    check(app.page.evaluate(fits), "the page is wider than the screen")

    # Back to Bots is the roster, however the chat was reached
    roster, back = app.page.locator("[data-roster]"), app.chat.get_by_role("button", name="Back to Bots")

    def home(after):
        back.tap()
        expect(roster).to_be_visible(timeout=3000)
        check(app.page.url == base + "/bots-next", f"{after}, Back to Bots went to {app.page.url}")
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
        app.page.wait_for_timeout(250)
        check(not app.page.evaluate(small), f"small targets in {tab}: {app.page.evaluate(small)}")
        wide = drawer.get_by_role("tabpanel").evaluate("e => e.scrollWidth - e.clientWidth")
        check(wide <= 0, f"{tab} is {wide} px too wide")
    app.page.go_back()
    expect(drawer).to_have_count(0)
    expect(app.row("Two things")).to_have_count(1)
    app.chat.get_by_role("button", name="Back to Bots").tap()
    app.page.get_by_role("button", name="New bot").tap()
    expect(app.page.get_by_role("dialog", name="New bot")).to_be_visible()
    check(not app.page.evaluate(small), f"small targets in New bot: {app.page.evaluate(small)}")
    check(chief, "no thread")
    app.done()


def workspace(browser):
    app = App(browser, "/bots-next/chief")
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
    form.get_by_text("every", exact=True).click()
    form.locator("input[name=every]").fill("90m")
    form.get_by_role("button", name="Save routine").click()
    expect(card).to_contain_text("every 1h30m")
    drawer.get_by_role("button", name="+ New routine").click()
    form = drawer.get_by_role("form", name="New routine")
    check(form.get_by_role("checkbox").is_checked(), "a new routine is not isolated by default")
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

    # a living page's own address, in the new app
    app = App(browser, "/bots-next/chief/pages/weekly-plan")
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
    app = App(browser, "/bots-next?new=1")
    form = app.page.get_by_role("dialog", name="New bot")
    check(form.get_by_label("Primary bot").count() == 0, "there is a primary already")
    form.get_by_role("button", name="🤖 Blank").click()
    form.get_by_label("Name", exact=True).fill("Example Gardener")
    form.get_by_label("What should this bot do?").fill("Waters the example plants.")
    form.get_by_text("Advanced settings").click()
    slug = form.get_by_label(re.compile("^Slug"))
    expect(slug).to_have_value("example-gardener")
    slug.fill("gardener")
    form.get_by_label("Name", exact=True).fill("Gardener")
    expect(slug).to_have_value("gardener")
    group = form.get_by_label(re.compile("^Foreground model group"))
    check(group.evaluate("s => s.selectedOptions[0].textContent") == "Frontier Models", f"Frontier Models is not chosen: {group.inner_text()}")
    form.get_by_label("Emoji").fill("🌱")
    form.get_by_role("button", name="Create bot").click()
    expect(form).to_have_count(0)
    expect(app.chat.get_by_role("heading", name="Gardener")).to_be_visible()
    check(app.page.url == base + "/bots-next/gardener", f"at {app.page.url}")
    expect(app.roster("gardener")).to_contain_text("Waters the example plants.")
    # taken: the form stays and says so
    app.page.get_by_role("button", name="New bot").click()
    form.get_by_label("Name", exact=True).fill("Gardener")
    form.get_by_role("button", name="Create bot").click()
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
    # archive it: out of the way, still readable
    app.page.on("dialog", lambda d: d.accept())
    app.open("gardener")
    app.chat.get_by_role("button", name="Bot settings").click()
    app.page.get_by_role("button", name="Archive", exact=True).click()
    expect(app.page.get_by_text("Archived (2)")).to_be_visible()
    app.done()


def details(browser):
    chief, scout = main_thread("chief"), main_thread("scout")
    # who wrote what; a goal that asks; a turn that waits
    for role, origin, text in [("user", "external_untrusted", "From an agent"), ("user", "bot", "From the chief"), ("bot", "routine", "From a routine"), ("system", "system", "A system note")]:
        control("sql", q=f"INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) SELECT account_id, bot_id, id, '{role}', '{origin}', 'seed', '{text}' FROM bot_threads WHERE id = '{scout}'")
    api("POST", "/api/bots/chief/goals", {"title": "Pick a room", "objective": "Pick a room", "threadId": chief})
    control("sql", q="UPDATE bot_goals SET status = 'needs_input', blocked_reason = 'Which floor?'")
    api("POST", "/api/bots/scout/messages", {"text": "Waiting for its turn"})
    app = App(browser, "/bots-next/scout")
    for text, who in [("From an agent", "agent"), ("From the chief", "Chief of Staff"), ("From a routine", "Routine")]:
        expect(app.row(text)).to_contain_text(who)
    expect(app.row("A system note")).to_have_attribute("data-role", "system")
    expect(app.roster("scout").get_by_title("Queued")).to_be_visible()
    expect(app.roster("chief").locator("[data-preview]")).to_have_text("Needs input · Pick a room")
    app.open("chief")
    strip = app.chat.locator("[data-goal-strip]")
    expect(strip).to_contain_text("Needs input")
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
    form.locator("select[name=overlapPolicy]").select_option("queue")
    form.locator("select[name=modelClass]").select_option("foreground")
    form.locator("input[name=maxConsecutiveFailures]").fill("5")
    form.get_by_role("button", name="Save routine").click()
    card = drawer.locator("[data-routine]").filter(has_text="One time")
    expect(card).to_contain_text("once at Jan 2")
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
    app.page.wait_for_timeout(100)
    check(app.box.input_value() == "Being composed" and app.row("Being composed").count() == 0, "an Enter that is not one sent the message")
    # files alone
    app.box.fill("")
    app.chat.locator("input[type=file]").set_input_files([{"name": "alone.png", "mimeType": "image/png", "buffer": PNG}])
    app.chat.get_by_role("button", name="Send").click()
    expect(app.chat.locator(".bot-attachment img[alt='alone.png']")).to_be_visible()
    app.done()

    # no bots at all
    control("sql", q="UPDATE bots SET status = 'archived', deleted_at = now(), is_primary = false")
    app = App(browser)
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
    app = App(browser, "/bots-next/scout/pages/notes")
    expect(app.page.locator("[data-reader=notes]")).to_contain_text("Notes")
    app.page.wait_for_timeout(600)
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
    app.page.wait_for_timeout(600)
    check(unread() == 1, "a message behind a page was marked read")
    app.page.get_by_role("button", name="Back to Scout").click()
    expect(app.row("Said behind the page")).to_be_visible()
    eventually(lambda: unread() == 0, "read once the page closes")
    expect(app.roster("scout").locator("[data-unread]")).to_have_count(0)
    app.done()


def tabs(browser):
    a = App(browser, "/bots-next/chief")

    def second(path):  # another tab of the same browser
        b = App.__new__(App)
        b.ctx, b.page, b.errors = a.ctx, a.ctx.new_page(), []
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
    b = second("/bots-next/chief")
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
    control("posts", slow=2500)
    a.box.fill("")
    a.send("Slowly from tab A")
    expect(a.row("Slowly from tab A").locator("[data-out=sending]")).to_be_visible()
    c = second("/bots-next/chief")
    c.page.wait_for_timeout(400)
    check(c.page.get_by_text("Not sent").count() == 0, "a new tab says another tab's message was not sent")
    for app in (a, c):
        expect(app.row("Slowly from tab A")).to_have_attribute("data-kind", "message")
        expect(app.row("Slowly from tab A")).to_have_count(1)
    control("posts")

    # once its tab is closed, an unsent message waits for the next one opened
    a.page.close()
    c.page.close()  # HTTP/1.1, as here, has six connections for a browser's tabs: two streams each
    d = second("/bots-next/chief")
    failed = d.row("Failed in tab A")
    expect(failed.locator("[data-out=failed]")).to_be_visible()
    failed.get_by_role("button", name="Retry").click()
    expect(failed).to_have_attribute("data-kind", "message")
    n = sql("SELECT count(*) FROM bot_messages WHERE body = 'Failed in tab A'")[0][0]
    check(int(n) == 1, f"posted {n} times")
    check(not (a.errors + b.errors + c.errors + d.errors), f"page errors: {a.errors + b.errors + c.errors + d.errors}")
    a.ctx.close()


def reconnecting(browser):
    app = App(browser, "/bots-next/chief")
    chief, scout = main_thread("chief"), main_thread("scout")
    expect(app.row("Two things")).to_have_count(1)
    shown = "() => [...document.querySelectorAll('section[data-shown] article')].map(a => a.dataset.messageId)"
    app.page.wait_for_timeout(500)
    app.mark(app.row("Two things"))
    turns = []
    for round in (1, 2):
        control("down")
        control("say", thread=chief, text=f"Said while away {round}")
        control("say", thread=scout, text=f"Scout while away {round}")
        app.send(f"Written while offline {round}")
        mine = app.row(f"Written while offline {round}")
        expect(mine.locator("[data-out=failed]")).to_be_visible()
        if round == 1:
            expect(app.chat.locator("[data-status]")).to_have_text("Reconnecting…")
        control("up")
        expect(app.row(f"Said while away {round}")).to_have_count(1, timeout=20000)
        expect(app.roster("scout").locator("[data-preview]")).to_have_text(f"Scout while away {round}")
        mine.get_by_role("button", name="Retry").click()
        expect(mine).to_have_attribute("data-kind", "message")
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
        globals()[part](chromium)
    except Exception:
        for ctx in chromium.contexts:
            for page in ctx.pages:
                print("AT", page.url, page.evaluate("[...document.querySelectorAll('main section, dialog[open], [data-toast]')].map(e => e.innerText).join(' | ').slice(-300).replace(/\\n+/g, ' / ')"))
        raise
    print(f"ok {part} in {time.time() - began:.1f}s")
    chromium.close()
