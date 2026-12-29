"""The owner answers runs' questions from their cards in Bots: with a choice, in words, with a secret, and in
Needs you. A second tap, a second tab, a late or a borrowed panel answers nothing more."""
import http.client
import json
import os
import re
import sys
import time
import urllib.parse
import urllib.request
from pathlib import Path

try:
    from playwright.sync_api import Error as PlaywrightError, expect, sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

expect.set_options(timeout=30000)  # for a loaded machine: it ends as soon as it is met
CARD = "[data-chat] div.bot-mcp-card"


def launch(playwright):
    found = []
    for root in (Path.home() / ".cache", Path.home() / "Library" / "Caches"):
        found += sorted((root / "ms-playwright").glob("chromium_headless_shell-*/chrome-headless-shell-*/chrome-headless-shell"))
    return playwright.chromium.launch(executable_path=str(found[-1])) if found else playwright.chromium.launch()


def post(path, body, headers):
    req = urllib.request.Request(base_url + path, data=json.dumps(body).encode(), method="POST",
                                 headers={"Content-Type": "application/json", **headers})
    with urllib.request.urlopen(req) as resp:
        return resp.headers


def session_cookie(name, password):
    header = post("/api/session", {"username": name, "password": password}, {"Sec-Fetch-Site": "same-origin"}).get("Set-Cookie", "")
    key, value = header.split(";", 1)[0].split("=", 1)
    return {"name": key, "value": value, "url": base_url}


def submit(run, form, cookies, **headers):
    """Posts a panel's form as a program would, with just these cookies. It follows no redirect."""
    where = urllib.parse.urlsplit(base_url)
    conn = http.client.HTTPConnection(where.hostname, where.port, timeout=45)
    conn.request("POST", f"/embed/form/signoffs/{run}/choice/A", urllib.parse.urlencode(form), {
        "Content-Type": "application/x-www-form-urlencoded", "Origin": "null", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe",
        "Cookie": "; ".join(f"{c['name']}={c['value']}" for c in cookies), **{k.replace("_", "-"): v for k, v in headers.items()}})
    status = conn.getresponse().status
    conn.close()
    return status


base_url, username, password, view, raw = sys.argv[1:6]
plan = json.loads(raw)
runs, choices, secret, host_key = plan["runs"], plan["choices"], plan["secret"], plan["hostKey"]
phone = view == "phone"


def context(browser, *cookies):
    ctx = browser.new_context(viewport={"width": 412, "height": 915} if phone else {"width": 1280, "height": 800},
                              is_mobile=phone, has_touch=phone)
    ctx.set_default_timeout(45000)
    ctx.add_cookies(list(cookies))
    ctx.add_init_script("""window.addEventListener('message', e => {
        if (window.deaf && e.data?.method === 'intelligence/check-place') e.stopImmediatePropagation();
        if (e.data?.type === 'intelligence:embed-moved') window.movedAt = performance.now(); });""")  # for deaf and rest; the page's own listener comes after it
    return ctx


def press(button):
    button.tap() if phone else button.click()


# What a panel says of a tap that it did not take. It gives the frames above a second of real time to look where the
# card is. On a slow host that can be too short, and it then says to tap again, as this script does.
EARLY = "Nothing sent. Tap again."
SILENT = "Nothing sent. Tap again. If this happens again, reload the page."
TYPED = "Nothing sent. Clear what you typed, or use Send answer."
TRIES = 3


def until(tab, what, done):
    """Waits for done(), as long as for anything else here."""
    end = time.monotonic() + 45
    while not done():
        assert time.monotonic() < end, f"{view}: waited in vain for {what}"
        tab.wait_for_timeout(50)


# Waits until an element has been in one place for longer than a tap must wait after a move, as its page draws and by its
# clock. In a panel no news of a move of the frames above may have come for as long.
RESTED = """e => new Promise((done, fail) => {
    const end = performance.now() + 45000;
    let was = '', since = performance.now();
    const look = () => {
        const r = e.getBoundingClientRect(), now = [r.x, r.y, r.width, r.height].join(), at = performance.now();
        if (now !== was) [was, since] = [now, at];
        if (at - Math.max(since, window.movedAt ?? 0) >= 650) return done();
        if (at > end) return fail(new Error('it never rested, last at ' + was));
        requestAnimationFrame(look);
    };
    look();
})"""


def rest(what):
    what.scroll_into_view_if_needed()
    what.evaluate(RESTED)


def press_at(tab, x, y):
    """A press on a place of the screen, whatever is there now."""
    tab.touchscreen.tap(x, y) if phone else tab.mouse.click(x, y, delay=60)


def still(element, on=True):
    """Stops the clock of an element's page, or lets it go on. A press after a move is then a quick one, however slow
    this host is."""
    element.evaluate("(e, on) => { const now = performance.now(); if (on) performance.now = () => now; else delete performance.now; }", on)


def drawn(element, change):
    """Makes a change to an element e of the page and waits until it was drawn and seen."""
    element.evaluate("async e => { %s; for (let i = 0; i < 3; i++) await new Promise(requestAnimationFrame); }" % change)


def inside(button, at):
    box = button.bounding_box()
    return box["x"] < at[0] < box["x"] + box["width"] and box["y"] < at[1] < box["y"] + box["height"]


def middle(button):
    box = button.bounding_box()
    return box["x"] + box["width"] / 2, box["y"] + box["height"] / 2


# All that a frame holds: its fields, its page, its history entry, and what it has stored.
HELD = """async () => {
    const all = [document.documentElement.outerHTML, location.href, JSON.stringify(history.state)];
    for (const e of document.querySelectorAll('input, textarea, select')) all.push(e.value, e.defaultValue || '');
    for (const kind of ['localStorage', 'sessionStorage']) {
        try { all.push(JSON.stringify({...window[kind]})); } catch { /* a sandboxed frame has none */ }
    }
    let names = [];
    try { names = (await indexedDB.databases()).map(d => d.name); } catch { /* nor this */ }
    const got = r => new Promise((yes, no) => { r.onsuccess = () => yes(r.result); r.onerror = () => no(r.error); });
    for (const name of names) {
        const db = await got(indexedDB.open(name));
        for (const store of db.objectStoreNames) {
            const s = db.transaction(store).objectStore(store);
            all.push(JSON.stringify(await got(s.getAllKeys())), JSON.stringify(await got(s.getAll())));
        }
        db.close();
    }
    return all.join('\\n');
}"""


def holds(tab, words):
    """The kinds of frame of tab that hold words. It never says the words."""
    return [urllib.parse.urlsplit(f.url).path for f in tab.frames if words in f.evaluate(HELD)]


def deaf(tab, on):
    """Has nothing above a panel say where it is, so that a tap in it waits for a second."""
    tab.evaluate("on => { window.deaf = on; }", on)


class Card:
    """The card of a case's run in its bot's chat, in a tab of its own, ready for a tap."""

    def __init__(self, ctx, case):
        self.run = runs[case]
        self.tab = ctx.new_page()
        self.posts, self.sent = [], []  # the answers to the forms sent, and the forms
        self.tab.on("request", lambda r: self.sent.append(r.url) if f"/embed/form/signoffs/{self.run}/" in r.url else None)
        self.tab.on("response", lambda r: self.posts.append(r.status) if f"/embed/form/signoffs/{self.run}/" in r.url else None)
        self.tab.goto(f"{base_url}/bots/q-{case}", wait_until="domcontentloaded")
        self.app = self.tab.locator(CARD).first.frame_locator("iframe.mcp-app-frame")
        self.frame = self.app.locator("iframe.embed-frame")
        self.panel = self.frame.content_frame
        self.note = self.panel.locator("#answer-note")
        expect(self.panel.locator("#embed")).to_have_attribute("data-run-id", self.run)
        expect(self.panel.locator("#embed")).to_have_attribute("data-signoff-kind", "question")
        expect(self.panel.locator("[data-action=reply]")).to_be_enabled()
        expect(self.app.locator(".embed-slot")).not_to_have_class(re.compile("settling"))
        expect(self.panel.locator("[data-action=approve], [name=password]")).to_have_count(0)

    def fits(self, gap=24):
        """The question comes first, then the reasons, and the answers right under them. Neither frame cuts anything off,
        and no reason is in the part that a long question is cut to."""
        first = self.panel.locator(".choices, .agent-asks, textarea[name=text]").first
        # How far the lowest text, button or field in a frame reaches past its edge. (The chat's frame counts its own
        # border in its height, which only takes from the empty edge under the card. A long question scrolls in a column of its own.)
        cut = "e => Math.max(...[...e.querySelectorAll('body *')].filter(x => !x.childElementCount && !x.closest('.review-column') && x.checkVisibility()).map(x => x.getBoundingClientRect().bottom)) - window.innerHeight"
        end = time.monotonic() + 45
        while True:  # the frames report their height as they settle
            tops = [self.app.locator(s).first.bounding_box()["y"] for s in (".whole-text", ".risk-box")]
            assert tops == sorted(tops) and self.app.locator(".review-column .risk-box").count() == 0, tops
            above, below = self.app.locator(".risk-box").last.bounding_box(), first.bounding_box()
            got = [below["y"] - above["y"] - above["height"], self.panel.locator("html").evaluate(cut), self.app.locator("html").evaluate(cut)]
            if 0 <= got[0] <= gap and got[1] <= 0.5 and got[2] <= 0.5:
                return
            assert time.monotonic() < end, f"{view} {self.run}: gap, panel and card cut off by {got}"
            self.tab.wait_for_timeout(100)

    def choice(self, key):
        return self.panel.locator(f"[data-choice={key}]")

    def form(self):
        """What a tap on choice A would send."""
        return self.choice("A").evaluate("b => Object.fromEntries([...new FormData(b.form), [b.name, b.value]])")

    def rest(self, button):
        """Waits until the card takes a tap on button, with no notice left from the one before."""
        button.scroll_into_view_if_needed()
        self.tab.locator(CARD).first.evaluate(RESTED)
        button.evaluate(RESTED)
        self.note.evaluate("e => { e.textContent = ''; }")

    def said(self):
        """The notice that shows now, "" for none and while the panel goes on to another page."""
        try:
            return self.note.text_content(timeout=1000) or ""
        except PlaywrightError:
            return ""

    def told(self):
        """The notice that comes, when nothing may have been sent."""
        until(self.tab, "a notice", lambda: self.sent or self.said())
        assert self.sent == [], f"{view}: it was sent: {self.sent}"
        return self.said()

    def take(self, button, done, how=press):
        """Presses button until done(), as a person does: again only when the panel says that the look took too long, and
        only while nothing went out."""
        for _ in range(TRIES):
            self.rest(button)
            how(button)
            until(self.tab, "the press or a notice", lambda: done() or self.said())
            if not done():
                said = self.said()
                assert done() or said == SILENT, f"{view} {self.run}: {said}"
                self.tab.wait_for_timeout(1200)  # the second press of a double one may still wait for its own look
            if done():
                return
            print(view, "a tap again: the look took more than a second")
        raise AssertionError(f"{view} {self.run}: {TRIES} taps, and the look took too long each time")

    def refused(self, attempt, words=EARLY):
        """Makes attempt(), which is not taken, and wants words said of it (attempt can give what was said). The same again when the look took too long."""
        for _ in range(TRIES):
            said = attempt() or self.told()
            if said == words:
                return
            assert said == SILENT, f"{view} {self.run}: {said}, not {words}"
            print(view, "an attempt again: the look took more than a second")
        raise AssertionError(f"{view} {self.run}: the look took too long {TRIES} times")

    def tap(self, button, want, how=press):
        self.take(button, lambda: self.sent, how)
        until(self.tab, "the answer to the form", lambda: self.posts)
        assert (self.posts, len(self.sent)) == ([want], 1), (self.run, self.posts, self.sent, want)

    def folded(self, words):
        expect(self.app.locator(".decided-line")).to_contain_text(words)
        expect(self.frame).to_have_count(0)

    def close(self):
        """Each tab keeps streams open, and a browser opens only six connections to one host."""
        self.tab.close()


def picture(tab, name, card=None):
    """Keeps a picture of tab, and of the card in it, when QUESTION_SHOT_OUT names a folder."""
    if not os.environ.get("QUESTION_SHOT_OUT"):
        return
    out = Path(os.environ["QUESTION_SHOT_OUT"])
    out.mkdir(parents=True, exist_ok=True)
    tab.screenshot(path=out / f"{view}-{name}.png")
    if card:  # whole, with nothing of the page over it
        size = tab.viewport_size
        tab.set_viewport_size({"width": size["width"], "height": 1600})
        card.scroll_into_view_if_needed()
        tab.wait_for_timeout(500)
        card.screenshot(path=out / f"{view}-{name}-card.png")
        tab.set_viewport_size(size)
        tab.wait_for_timeout(700)  # that moved it


def answers(ctx):
    card = Card(ctx, "choice")
    card.fits()
    picture(card.tab, "choices", card.tab.locator(CARD).first)
    expect(card.app.locator(".whole-text")).to_have_text("Which way for the rose beds?")
    expect(card.app.locator(".risk-box")).to_contain_text("Only you can answer this")
    expect(card.app.locator("details.card-details")).not_to_have_attribute("open", "")
    for c in choices:
        expect(card.choice(c["key"])).to_have_text(c["text"])  # whole
        box = card.choice(c["key"]).bounding_box()
        assert box["height"] >= 44 and box["x"] >= 0 and box["x"] + box["width"] <= card.tab.viewport_size["width"], box
    other = Card(ctx, "choice")  # open in a second tab all the while
    card.tap(card.choice("A"), 303, press if phone else lambda button: button.dblclick())
    card.folded("Answered")
    other.folded("Answered")
    assert card.posts == [303] and other.posts == [], (card.posts, other.posts)
    picture(card.tab, "answered", card.tab.locator(CARD).first)
    card.close()
    other.close()
    print(view, "a choice, once, and the card folded in both tabs")

    card = Card(ctx, "typed")
    card.fits()
    expect(card.panel.locator("[data-choice]")).to_have_count(0)
    words, send = card.panel.locator("textarea[name=text]"), card.panel.locator("[data-action=reply]")
    # with nothing written the browser says so, at the field
    card.take(send, lambda: words.evaluate("e => e === document.activeElement"))
    assert words.evaluate("e => e.validity.valueMissing") and card.sent == [], card.sent

    def edited():
        words.fill("Only the")
        card.rest(send)
        press(send)
        words.fill("Only the west bed.")  # while the tap waits
    deaf(card.tab, True)
    card.refused(edited)
    deaf(card.tab, False)
    card.note.evaluate("e => { e.textContent = ''; }")
    picture(card.tab, "typed", card.tab.locator(CARD).first)
    card.tap(card.panel.locator("[data-action=reply]"), 303)
    card.folded("Answered")
    card.close()
    print(view, "typed words")

    card = Card(ctx, "secret")
    field = card.panel.locator('input[name^="secret:"]')
    expect(field).to_have_attribute("type", "password")
    card.fits()
    send, box = card.panel.locator("[data-action=reply]"), card.panel.locator("#without-secrets")
    deaf(card.tab, True)
    for before, change in ((lambda: field.fill("tok_EXAMPLE_FIRST"), lambda: field.fill(secret)), (box.uncheck, box.check), (box.check, box.uncheck)):
        def edited():
            before()
            card.rest(send)
            press(send)
            change()  # while the tap waits
        card.refused(edited)
    deaf(card.tab, False)
    card.note.evaluate("e => { e.textContent = ''; }")
    picture(card.tab, "secret", card.tab.locator(CARD).first)
    card.tap(card.panel.locator("[data-action=reply]"), 303)
    card.folded("Answered")
    assert holds(card.tab, secret) == []
    card.tab.goto(base_url + "/agent-tokens", wait_until="domcontentloaded")
    assert holds(card.tab, secret) == []
    card.tab.go_back(wait_until="domcontentloaded")
    card.folded("Answered")
    assert holds(card.tab, secret) == []
    card.close()
    print(view, "a secret")

    card = Card(ctx, "long")
    card.fits()
    expect(card.app.locator(".risk-box")).to_be_in_viewport(ratio=1)  # with the question still cut
    picture(card.tab, "cut", card.tab.locator(CARD).first)
    toggle = card.app.locator("[data-action=whole]")
    expect(toggle).to_be_visible()
    press(toggle)
    card.app.locator(".whole-text").evaluate("e => { const c = e.closest('.review-column'); c.scrollTop = c.scrollHeight; }")
    column, words = card.app.locator(".review-column").bounding_box(), card.app.locator(".whole-text").bounding_box()
    assert words["y"] + words["height"] <= column["y"] + column["height"] + 1, (column, words)
    expect(card.panel.locator("[data-choice]")).to_have_count(6)
    picture(card.tab, "long", card.tab.locator(CARD).first)
    card.close()

    card = Card(ctx, "error")
    card.panel.locator('input[name^="secret:"]').fill(secret)
    card.panel.locator("textarea[name=text]").fill("It is " + secret)
    card.tap(card.panel.locator("[data-action=reply]"), 303)
    expect(card.panel.locator("#err")).to_contain_text("Nothing was sent")
    card.fits(gap=24 + 60)  # the message is between them
    picture(card.tab, "error", card.tab.locator(CARD).first)
    card.close()
    print(view, "a long question, two-line choices and an error fit")


def moves(ctx):
    """A tap aimed at a place that another answer has just come to sends nothing, and says so."""
    card = Card(ctx, "moves")
    size = card.tab.viewport_size
    card.tab.set_viewport_size({"width": size["width"], "height": 1600})  # all of the chat is in view, so nothing scrolls
    note, chat = card.note, card.tab.locator(CARD).first
    choice, send = card.choice, card.panel.locator("[data-action=reply]")

    def ready(quick=False, frames=True, undo="e.style.transform = 'none'"):
        """Puts the card where it was, as every frame knows, and waits until it takes a tap. Then its clock stops if the
        press is to be quick, and the chat's page draws no more frames if it is to be slow to see a move."""
        still(note, False)
        drawn(chat, undo)
        card.rest(choice("B"))
        still(note, quick)
        if not frames:
            card.tab.evaluate("() => { window.frames0 = [window.requestAnimationFrame, []]; window.requestAnimationFrame = f => window.frames0[1].push(f); }")

    def frames_again():
        card.tab.evaluate("() => { const [draw, late] = window.frames0; window.requestAnimationFrame = draw; late.forEach(f => draw.call(window, f)); }")

    # A picture above the card is there at last, or the card is drawn elsewhere: A comes to where B was. The reader
    # presses where B was.
    chat.evaluate("e => { const p = document.createElement('div'); p.id = 'late-picture'; e.before(p); }")
    for undo, change in (("document.getElementById('late-picture').style.height = '0px'", "document.getElementById('late-picture').style.height = by + 'px'"),
                         ("e.style.transform = 'none'", "e.style.transform = `translateY(${by}px)`")):
        def above():
            ready(quick=True, undo=undo)
            old = middle(choice("B"))
            by = old[1] - middle(choice("A"))[1]
            drawn(chat, f"const by = {by}; {change}")
            assert inside(choice("A"), old), (old, choice("A").bounding_box())
            press_at(card.tab, *old)
        card.refused(above)

    # Held while the card moves away and back, and let go when all has been still for longer than the pause.
    away_and_back = ("e.style.transform = 'translateY(300px)'", "e.style.transform = 'none'")

    def held():
        ready()
        card.tab.mouse.move(*middle(choice("B")))
        card.tab.mouse.down()
        for change in away_and_back:
            drawn(chat, change)
        card.tab.wait_for_timeout(600)
        card.tab.mouse.up()
    card.refused(held)
    if phone:  # a touch too; held for longer it would be a long press, which is no tap
        ready()
        x, y = middle(choice("B"))
        cdp = ctx.new_cdp_session(card.tab)
        cdp.send("Input.dispatchTouchEvent", {"type": "touchStart", "touchPoints": [{"x": x, "y": y}]})
        for change in away_and_back:
            drawn(chat, change)
        cdp.send("Input.dispatchTouchEvent", {"type": "touchEnd", "touchPoints": []})
        card.tab.wait_for_timeout(1300)  # longer than a tap waits for its look
        assert card.sent == [], card.sent

    # The chat's page is slow to see a move: the press gets to the panel first, and is found out before it is sent.
    def unseen():
        ready(quick=True, frames=False)
        old = middle(choice("B"))
        by = old[1] - middle(choice("A"))[1]
        chat.evaluate("(e, by) => { e.style.transform = `translateY(${by}px)`; }", by)
        press_at(card.tab, *old)
        assert inside(choice("A"), old), old
        said = card.told()
        frames_again()
        return said
    card.refused(unseen)

    # And when nothing above says where the card is, nothing is sent.
    def unheard():
        ready()
        press_at(card.tab, *middle(choice("B")))
    deaf(card.tab, True)
    card.refused(unheard, SILENT)
    deaf(card.tab, False)

    # Send answer comes to a place that was pressed.
    def send_unseen():
        ready(quick=True, frames=False)
        x, y = middle(send)
        chat.evaluate("e => { e.style.transform = 'translateY(90px)'; }")
        press_at(card.tab, x, y + 90)
        assert inside(send, (x, y + 90)), (x, y)
        said = card.told()
        frames_again()
        return said
    card.panel.locator("textarea[name=text]").fill("Only the west bed.")
    card.refused(send_unseen)
    card.panel.locator("textarea[name=text]").fill("")

    # its buttons moved in the panel, and the notice, which has two lines here, moves none of them
    def narrower():
        card.tab.set_viewport_size({"width": size["width"], "height": 1600})
        ready(quick=True)
        card.tab.set_viewport_size({"width": 300, "height": 1600})
        press_at(card.tab, *middle(choice("B")))
    card.refused(narrower)
    still(note, False)

    # typed words are not lost to a choice
    words = card.panel.locator("textarea[name=text]")
    words.fill("Only the west bed.")
    card.rest(card.choice("A"))
    places = [card.panel.locator(b).bounding_box() for b in ("[data-choice=C]", "[data-action=reply]")] + [chat.bounding_box()]
    press(card.choice("A"))
    assert card.told() == TYPED
    assert places == [card.panel.locator(b).bounding_box() for b in ("[data-choice=C]", "[data-action=reply]")] + [chat.bounding_box()], places
    expect(words).to_have_value("Only the west bed.")
    assert card.posts == [], card.posts
    card.fits()
    picture(card.tab, "note", card.tab.locator(CARD).first)
    words.fill("")
    card.tap(card.choice("A"), 303)
    card.folded("Answered")
    assert card.posts == [303], card.posts
    card.close()
    print(view, "early taps, held ones and a choice beside typed words sent nothing, and said so")

    # A login that only the words ask for comes with choices too. The browser says that its field is filled.
    card = Card(ctx, "guard")
    field = card.panel.locator('input[name^="secret:"]')
    field.fill(secret)
    card.rest(card.choice("A"))
    press(card.choice("A"))
    assert card.told() == TYPED
    assert field.evaluate("e => e.value.length") == len(secret)
    field.fill("")
    card.tap(card.choice("A"), 303)
    card.folded("Answered")
    card.close()
    print(view, "a choice beside a filled secret field sent nothing")


def open_need(ctx, case, page=None):
    if not page:
        page = ctx.new_page()
        page.goto(base_url + "/bots", wait_until="domcontentloaded")
    page.locator("[data-needs] li").first.wait_for()
    row = page.locator(f'li[data-need-id="{runs[case]}"]')
    more = page.locator("[data-needs-more]")
    if row.count() == 0 and more.count():
        press(more)
    rest(row)
    press(row.locator("[data-answer-run]"))
    expect(row.locator("[data-choice]")).to_have_count(len(choices))
    expect(row.locator("[data-answer-input]")).to_be_visible()
    rest(row.locator("[data-choice]").first)
    return page, row


def swapped(ctx, api):
    """A key or a button held on one question's choice, and let go on the next question's, answers neither."""
    page, row = open_need(ctx, "swap")
    sent = []
    page.on("request", lambda r: sent.append(r.url) if r.url.endswith(f'/api/workflow-runs/{runs["swap"]}/reply') else None)
    choice = row.locator("[data-choice=A]")
    for question, hold, let_go in (
        ("And the hedges?", lambda: (choice.focus(), page.keyboard.down("Space")), lambda: page.keyboard.up("Space")),
        ("And the lawn?", lambda: (page.mouse.move(*middle(choice)), page.mouse.down()), page.mouse.up),
    ):
        rest(choice)
        hold()
        answer_and_ask_again(runs["swap"], api, question, choices)
        expect(row.locator("[data-whole-text]")).to_have_text(question)
        expect(choice).to_be_visible()
        choice.evaluate(RESTED)  # past the pause of new buttons, so that only their being new stops it
        let_go()
        page.wait_for_timeout(300)
        assert sent == [], sent
    page.close()
    print(view, "a press held while the question changed answered neither")


def two_open(ctx):
    """The upper of two open rows grows: what comes under the finger in the lower one takes no press."""
    page, row = open_need(ctx, "needs")
    page, other = open_need(ctx, "swap", page)
    upper, lower = sorted((row, other), key=lambda r: r.bounding_box()["y"])
    sent = []
    page.on("request", lambda r: sent.append(r.url) if r.url.endswith("/reply") else None)
    page.set_viewport_size({"width": 320, "height": page.viewport_size["height"]})  # the longest notice has two lines
    lower.evaluate("e => { for (; e; e = e.parentElement) e.style.overflowAnchor = 'none'; }")  # or the browser makes up for it
    lower.locator("[data-choice=B]").evaluate("e => e.scrollIntoView({block: 'center'})")
    lower.locator("[data-choice=B]").evaluate(RESTED)
    still(lower)
    old = middle(lower.locator("[data-choice=B]"))
    by = old[1] - middle(lower.locator("[data-choice=A]"))[1]
    drawn(upper, f"e.style.paddingBottom = parseFloat(getComputedStyle(e).paddingBottom) + {by} + 'px'")
    assert inside(lower.locator("[data-choice=A]"), old), old
    press_at(page, *old)
    expect(lower.locator("[data-answer-note]")).to_have_text("Nothing sent. Tap again.")
    assert sent == [], sent
    still(lower, False)
    # Nor does a notice move anything, the long one too.
    lower.locator("[data-answer-input]").fill("Only the west bed.")
    rest(lower.locator("[data-choice=A]"))
    places = "e => [...e.querySelectorAll('button, textarea')].map(b => Object.values(b.getBoundingClientRect().toJSON()).map(Math.round))"
    before = lower.evaluate(places)
    press(lower.locator("[data-choice=A]"))
    expect(lower.locator("[data-answer-note]")).to_have_text("Nothing sent. Clear what you typed, or use Send answer.")
    assert lower.evaluate(places) == before
    assert sent == [], sent
    lower.locator("[data-answer-input]").fill("")  # the next cases open these rows without a draft
    page.close()
    print(view, "a row that grew put no other answer under the finger")


def needs(ctx):
    page, row = open_need(ctx, "needs")
    row.locator("[data-choices]").evaluate("e => e.scrollIntoView({block: 'center'})")
    row.locator("[data-choice=B]").evaluate(RESTED)  # they moved
    picture(page, "needs", row)
    rest(row.locator("[data-choice=B]"))
    with page.expect_response(lambda r: r.url.endswith(f'/api/workflow-runs/{runs["needs"]}/reply')) as sent:
        press(row.locator("[data-choice=B]"))
    assert sent.value.status == 204
    expect(row).to_have_count(0)
    page.close()
    print(view, "a choice in Needs you")


def refusals(browser, ctx, cookie):
    first, second = Card(ctx, "tabs"), Card(ctx, "tabs")
    # Both tabs' forms are on their way before either gets to the server; the run takes one.
    held = []
    for card, key in ((first, "A"), (second, "B")):
        card.tab.route(re.compile(r"/embed/form/signoffs/"), lambda route: held.append(route))
        card.choice(key).evaluate("b => setTimeout(() => b.click(), 0)")
        until(card.tab, "the form of each tab", lambda: len(held) == (1 if card is first else 2))
    assert len(held) == 2, len(held)
    for route in held:
        route.continue_()
    first.folded("Answered")
    second.folded("Answered")
    until(first.tab, "the answer to each form", lambda: len(first.posts + second.posts) == 2)
    first.tab.wait_for_timeout(500)  # no more of them
    codes = sorted(first.posts + second.posts)
    assert codes == [303, 409], codes
    first.close()
    second.close()

    # Something else happens to the run while its card is open: what its button would send decides nothing.
    api = {"Sec-Fetch-Site": "same-origin", "Cookie": f"{cookie['name']}={cookie['value']}"}
    events = {
        "page": lambda run: post(f"/api/workflow-runs/{run}/reply", {"text": "Answered on the page."}, api),
        "again": lambda run: answer_and_ask_again(run, api),
        "canceled": lambda run: post(f"/api/workflow-runs/{run}/cancel", {}, api),
    }
    for case, change in events.items():
        card = Card(ctx, case)
        form = card.form()
        change(card.run)
        assert submit(card.run, form, ctx.cookies(base_url + "/embed/")) == 409, case
        card.folded("Canceled" if case == "canceled" else "Answered")
        card.close()
        print(view, case, "decided nothing")

    for case, spoil in {"novalue": "b => b.removeAttribute('name')", "wrongvalue": "b => { b.value = 'example'; }"}.items():
        card = Card(ctx, case)
        card.choice("A").evaluate(spoil)
        card.tap(card.choice("A"), 403)
        card.close()

    # The panel's address and form, sent from elsewhere.
    card = Card(ctx, "elsewhere")
    source, form, own = card.frame.get_attribute("src"), card.form(), ctx.cookies(base_url + "/embed/")
    assert any(c["name"] == "intelligence_panel_proof" for c in own)
    assert submit(card.run, form, own, Origin="https://evil.example") == 403
    assert submit(card.run, form, own, Authorization="Bearer example") == 401
    for name in (None, username, "visitor"):
        stranger = context(browser, *([session_cookie(name, password)] if name else []))
        tab = stranger.new_page()
        if name:
            tab.goto(base_url + "/bots", wait_until="domcontentloaded")
        tab.goto(source, wait_until="domcontentloaded")
        expect(tab.locator("form, button")).to_have_count(0)
        assert submit(card.run, form, stranger.cookies(base_url + "/embed/")) == 403
        stranger.close()
    card.close()
    print(view, "no value, a wrong one, another origin, an Authorization header, another browser and account refused")

    out = context(browser, session_cookie(username, password))
    card = Card(out, "signedout")
    card.tab.route(re.compile(re.escape(base_url) + r"/login(?:\?.*)?$"), lambda route: route.fulfill(status=204))
    assert card.tab.evaluate("async () => (await fetch('/api/session', {method: 'DELETE'})).status") == 204
    card.tap(card.choice("A"), 401)
    out.close()
    print(view, "an ended session refused")


def answer_and_ask_again(run, api, question="And the hedges?", offers=None):
    # The open card is for the first of the two questions.
    post(f"/api/workflow-runs/{run}/reply", {"text": "Answered on the page."}, api)
    post(f"/api/workflow-runs/{run}/moves", {"move": "ask", "note": question, "blockedBy": "security", **({"choices": offers} if offers else {})},
         {"Authorization": "Bearer " + host_key})


with sync_playwright() as p:
    try:
        browser = launch(p)
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    cookie = session_cookie(username, password)
    ctx = context(browser, cookie)
    answers(ctx)
    moves(ctx)
    two_open(ctx)
    needs(ctx)
    swapped(ctx, {"Sec-Fetch-Site": "same-origin", "Cookie": f"{cookie['name']}={cookie['value']}"})
    refusals(browser, ctx, cookie)
    browser.close()
