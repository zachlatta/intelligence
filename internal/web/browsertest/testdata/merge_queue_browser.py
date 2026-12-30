"""Headless browser check of the merge queue page (TestMergeQueueBrowser), on synthetic local data.

Arguments: base URL, cookie name, cookie value, output directory, viewport (desktop or phone), state
(planned, testing, stopped, failed, off, on, missing, confirm, stuck, clear or cleared), the title of a change in it.

It checks that a release says its phase, why, its changes, its steps and the stop, that the page fits
its width, and that Stop asks why, stops the queue and leaves only Start. It also checks that Land says
what it misses, asks for the password when nothing else is missing, and shows each refusal beside it;
that Off needs one press; that the owner's list of hosts is saved whole and names no mode; and that a
stuck release has its control; and that a stopped one says what is known now, is cleared with a reason
and the tip that the page showed, and then is neither said to have passed nor to have not landed. It saves
queue-<state>-<viewport>.png. Exit 77 skips.
"""
import glob
import json
import os
import sys
from pathlib import Path
from urllib.parse import urlparse

try:
    from playwright.sync_api import sync_playwright, expect
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, cookie_name, cookie_val, out_dir, viewport, state, change = sys.argv[1:8]
os.makedirs(out_dir, exist_ok=True)
phone = viewport == "phone"
size = {"width": 390, "height": 844} if phone else {"width": 1100, "height": 900}
BADGE = {"testing": "Testing", "stopped": "Stopped", "failed": "Failed", "off": "Landed", "stuck": "Not known if it landed",
         "clear": "Stopped", "cleared": "Landed, then stopped"}
QUEUE = {"planned": "Shadow mode", "testing": "Releases on", "stopped": ["Stopped", "Finishing a release"], "failed": ["Stopped", "Shadow mode"], "off": "Off", "on": "Releases on",
         "missing": "Shadow mode", "confirm": "Shadow mode", "stuck": "Finishing a release", "clear": ["Stopped", "Finishing a release"], "cleared": ["Stopped", "Shadow mode"]}
WHY = {
    "testing": "testing on release worker",
    "stopped": "failed deployment check: post:smoke",
    "failed": "second full check failed: suite",
    "off": "watch passed",
    "stuck": "no proof that the exact tip landed",
    "clear": "Why it stopped: failed deployment check: ci:unit",
    "cleared": "Why it stopped: failed deployment check: ci:unit",
}


def cached_chromium():
    for pat in [
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]:
        found = sorted(glob.glob(str(pat)))
        if found:
            return found[-1]
    return None


def fits(page):
    wide = page.evaluate("document.documentElement.scrollWidth - document.documentElement.clientWidth")
    assert wide <= 0, f"the page is {wide}px wider than the screen"
    cut = page.evaluate("""[...document.querySelectorAll('.card .btn, .card input, .card p, .card li')].filter(e => {
        const box = e.getBoundingClientRect(), card = e.closest('.card').getBoundingClientRect();
        return box.width > 0 && (box.right > card.right + 1 || box.left < card.left - 1);
    }).map(e => e.textContent.trim().slice(0, 60) || e.name)""")
    assert not cut, f"cut off by their card: {cut}"


def answers(page, path, *replies):
    """Answers POST path with each (status, body) in turn, and returns the bodies that were sent."""
    left, sent = list(replies), []

    def answer(route):
        sent.append(json.loads(route.request.post_data))
        status, body = left.pop(0)
        route.fulfill(status=status, content_type="application/json", body=json.dumps(body))

    page.route(base + path, answer)
    return sent


def modes(page, press):
    card = page.locator("[data-queue-mode]")
    said = card.locator("[data-result]")
    land = card.get_by_role("button", name="Land", exact=True)
    panel = card.locator("[data-land-panel]")
    expect(panel).to_be_hidden()
    for name in ("Off", "Shadow", "Land"):
        box = card.get_by_role("button", name=name, exact=True).bounding_box()
        assert box and box["height"] >= (32 if phone else 24), f"{name} is too small to press: {box}"
    expect(card).to_contain_text("Release checks run without a wall around them")
    expect(card).to_contain_text("Whether the release App can get past the branch's rules: not known.")
    press(land)
    expect(panel).to_be_visible()
    repo = card.get_attribute("data-queue-mode")
    if state == "missing":
        expect(panel).to_contain_text("Land cannot be turned on yet")
        expect(card.locator('input[type="password"]')).to_have_count(0)
        codes = card.locator("[data-need]").evaluate_all("els => els.map(e => e.dataset.need)")
        assert codes == ["server_setup", "no_host", "file_mode", "check_login", "confirm"], codes
        sent = answers(page, "/api/queue/check-login", (200, {"ok": False, "reason": "The release broker is not set up."}))
        with page.expect_navigation():
            press(card.get_by_role("button", name="Check the release login"))
        assert sent == [{"repo": repo}], sent
        return
    password = card.get_by_label("Your password")
    expect(password).to_be_focused()
    confirm = panel.get_by_role("button", name="Turn on landing")
    refusals = [(403, "The password was not accepted."), (429, "Too many tries. Wait 15 minutes."), (409, "Check the release login first.")]
    sent = answers(page, "/api/queue/settings", *[(code, {"message": why}) for code, why in refusals], (200, {"message": "Done."}), (200, {"message": "Done."}))
    for _, why in refusals:
        password.fill("not a real password")
        press(confirm)
        expect(said).to_have_text(why)
        expect(password).to_have_value("")
        fits(page)
    page.screenshot(path=os.path.join(out_dir, f"queue-{state}-refused-{viewport}.png"), full_page=True)
    password.fill("not a real password")
    with page.expect_navigation():
        press(confirm)
    want = {"repo": repo, "mode": "land", "password": "not a real password", "landBinding": "binding-1"}
    assert sent == [want] * 4, sent
    with page.expect_navigation():
        press(card.get_by_role("button", name="Off", exact=True))
    assert sent[4:] == [{"repo": repo, "mode": "off"}], sent


with sync_playwright() as p:
    try:
        browser = p.chromium.launch(headless=True)
    except Exception:
        exe = cached_chromium()
        if not exe:
            print("SKIP: chromium unavailable")
            sys.exit(77)
        try:
            browser = p.chromium.launch(headless=True, executable_path=exe)
        except Exception as exc:
            print(f"SKIP: chromium could not start: {exc}")
            sys.exit(77)
    ctx = browser.new_context(viewport=size, has_touch=phone, is_mobile=phone)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": urlparse(base).hostname, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(base + "/queue/releases", wait_until="load")
    release = page.locator("[data-release]")
    press = (lambda b: b.tap()) if phone else (lambda b: b.click())
    expect(page.locator("section[data-queue] .card-head .badge")).to_have_text(QUEUE[state])
    if state in ("planned", "on", "missing", "confirm"):
        expect(release).to_have_count(0)
        expect(page.locator(".badge", has_text="Planned")).to_have_count(1)
        expect(page.get_by_role("link", name=change)).to_be_visible()
    else:
        expect(release).to_have_count(1)
        expect(release.locator(".card-head .badge")).to_have_text(BADGE[state])
        expect(release).to_contain_text(WHY[state])
        expect(release.get_by_role("link", name=change)).to_be_visible()
        steps = release.locator("details")
        if state in ("testing", "off", "stuck", "cleared"):
            press(steps.locator("summary"))
        expect(steps.get_by_text("make preflight")).to_be_visible()
        expect(steps.get_by_text("Full suite")).to_be_visible()
        expect(release.locator('[data-act="first"], [data-act="remove"]')).to_have_count(0)
    fits(page)
    page.screenshot(path=os.path.join(out_dir, f"queue-{state}-{viewport}.png"), full_page=True)
    if phone:  # the narrowest phone too
        page.set_viewport_size({"width": 320, "height": 640})
        fits(page)
        page.set_viewport_size(size)

    stop = page.get_by_role("button", name="Stop the queue")
    start = page.get_by_role("button", name="Start the queue")
    if state == "testing":
        button = release.get_by_role("button", name="Stop the queue")
        box = button.bounding_box()
        assert box and box["height"] >= (32 if phone else 24), f"the stop is too small to press: {box}"
        page.once("dialog", lambda d: d.dismiss())
        press(button)
        expect(stop.first).to_be_enabled()  # saying nothing stops nothing
        page.once("dialog", lambda d: d.accept("checks look wrong"))
        with page.expect_navigation():
            press(button)
        expect(stop).to_have_count(0)
        expect(start).to_have_count(1)
        expect(page.locator("main")).to_contain_text("checks look wrong")
        fits(page)
        page.screenshot(path=os.path.join(out_dir, f"queue-{state}-stopped-by-owner-{viewport}.png"), full_page=True)
    elif state in ("stopped", "failed", "cleared"):
        expect(stop).to_have_count(0)
        expect(start).to_have_count(1)
    elif state in ("missing", "confirm"):
        modes(page, press)
        fits(page)
        page.screenshot(path=os.path.join(out_dir, f"queue-{state}-mode-{viewport}.png"), full_page=True)
    elif state == "on":
        card = page.locator("[data-queue-hosts]")
        expect(card).to_contain_text("Land stays on")
        expect(card).to_contain_text("takes back every change handed over")
        release_hosts, run_hosts = card.get_by_label("Release host"), card.get_by_label("May also test runs from")
        expect(release_hosts).to_have_count(2)
        expect(release_hosts.first).to_have_value("builder")
        expect(run_hosts.first).to_have_value("runner-1")
        sent = answers(page, "/api/queue/settings", (400, {"message": "invalid host name"}), (200, {"message": "Done."}))
        run_hosts.first.fill("runner-1, runner-2")
        release_hosts.last.fill("second")
        run_hosts.last.fill("runner-3")
        save = card.get_by_role("button", name="Save hosts")
        press(save)
        expect(card.locator("[data-result]")).to_have_text("invalid host name")
        fits(page)
        want = {"repo": card.get_attribute("data-queue-hosts"),
                "unwalledHostAllowlist": {"builder": ["runner-1", "runner-2"], "second": ["runner-3"]}}
        with page.expect_navigation():
            press(save)
        assert sent == [want] * 2, sent
        expect(page.locator("section[data-queue] .card-head .badge").first).to_have_text("Releases on")
    elif state == "stuck":
        expect(page.locator("[data-notices]")).to_contain_text("One push was already sent. It cannot be called back.")
        resolve = release.get_by_role("button", name="Check main and resolve stuck release")
        sent = answers(page, f"/api/queue/trains/{release.get_attribute('data-release')}/resolve",
                       (409, {"message": "The push may still be under way."}), (200, {"message": "Done."}))
        press(resolve)
        expect(release.locator("[data-result]")).to_have_text("The push may still be under way.")
        with page.expect_navigation():
            press(resolve)
        assert sent == [{}, {}], sent
    elif state == "clear":
        box = release.locator("[data-clear]")
        for words in ("It is at d4d4d4d4d4d4, and has the release.", "unit: failed", "No. The time in which its push could be taken is over.",
                      "The queue stays stopped."):
            expect(box).to_contain_text(words)
        expect(box.locator("dd time")).to_have_count(3)  # each says when it was read
        expect(start).to_have_count(1)
        sent = answers(page, "/api/queue/settings", (409, {"message": "The branch moved since you looked at it."}), (200, {"message": "Done."}))
        clear = box.get_by_role("button", name="Clear this release")
        size_of = clear.bounding_box()
        assert size_of and size_of["height"] >= (32 if phone else 24), f"too small to press: {size_of}"
        press(clear)
        expect(box.locator("[data-result]")).to_have_text("Write why it can be cleared.")
        assert sent == [], sent
        box.get_by_label("Why it can be cleared").fill("the job passed on a second run")
        press(clear)
        expect(box.locator("[data-result]")).to_have_text("The branch moved since you looked at it.")
        fits(page)
        page.screenshot(path=os.path.join(out_dir, f"queue-{state}-refused-{viewport}.png"), full_page=True)
        with page.expect_navigation():
            press(clear)
        want = {"repo": box.get_attribute("data-repo"), "resolveLease": box.get_attribute("data-clear"), "observedTip": "d4" * 20,
                "sendersDrained": True, "resolution": "the job passed on a second run"}
        assert sent == [want] * 2, sent
    if state in ("clear", "cleared"):
        expect(page.locator("main")).not_to_contain_text("still watched to the end")
    if state == "cleared":
        expect(release).to_contain_text("CI on its commit was green.")
        expect(release.locator("[data-clear]")).to_have_count(0)
        for words in ("will not land", "passed the watch"):
            expect(release).not_to_contain_text(words)
    assert not errors, errors
    print(f"ok {state} {viewport}")
    browser.close()
