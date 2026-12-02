"""Headless check of launch secrets on Grimm proposal cards (TestGrimmLaunchSecretsBrowser serves it).

On a 1000x900 desktop: the Needs you card of the proposal that declares secret slots says
"2 secrets requested", names each slot with its purpose, and has a password field for the
single-line slot and a masked text area for the multiline one; the two plain cards have none.
The message's Approve all bar groups the two plain ones and says one asks for secrets. Typing
the secrets never puts them in the page's markup; Approve & start approves the proposal and its
card leaves the tray. Writes numbered PNG frames to out_dir. Exit 77 skips.
"""
import glob
import os
import sys
from pathlib import Path
from urllib.parse import urlparse

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

url, cookie_name, cookie_val, out_dir, secret_id, plain_id = sys.argv[1:7]
os.makedirs(out_dir, exist_ok=True)
host = urlparse(url).hostname
CARD = f'#g-needs-tray .gw-tray-item[data-item-key="{secret_id}"]'
PLAIN = f'#g-needs-tray .gw-tray-item[data-item-key="{plain_id}"]'
BAR = ".g-msg.grimm .gw-msg-actions .gw-batch"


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
        print("FAIL:", msg)
        sys.exit(1)


frame = [0]


def shot(page, name, hold=1):
    page.wait_for_timeout(250)
    for _ in range(hold):
        frame[0] += 1
        page.screenshot(path=os.path.join(out_dir, f"{frame[0]:02d}-{name}.png"))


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
            print(f"SKIP: chromium does not start: {exc}")
            sys.exit(77)

    ctx = browser.new_context(viewport={"width": 1000, "height": 900}, device_scale_factor=1)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(url)
    page.wait_for_selector(CARD + " .gw-launch-secrets", timeout=20000)

    box = page.locator(CARD + " .gw-launch-secrets").inner_text()
    for want in ["2 secrets requested", "Optional", "Billing API key", "Read last month's invoices",
                 "demo-billing", "Mirror deploy key", "Push the export to the mirror"]:
        check(want.lower() in box.lower(), f"secret box misses {want!r}: {box!r}")
    check(page.locator(CARD + ' input[type="password"].gw-launch-secret-input').count() == 1, "no password field for the single-line slot")
    check(page.locator(CARD + " textarea.gw-launch-secret-input.masked").count() == 1, "no masked text area for the multiline slot")
    check(page.locator(CARD + " .gw-tag-secret").inner_text().strip().lower() == "2 secrets", "card head misses the secrets tag")
    check(page.locator(PLAIN + " .gw-launch-secrets").count() == 0, "plain card shows a secrets box")
    check(page.locator(PLAIN + " .gw-tag-secret").count() == 0, "plain card shows a secrets tag")
    # A thread card for the same proposal, if the chat shows one, offers the same fields.
    thread = page.locator(f'#g-items .gw-card[data-proposal-id="{secret_id}"]')
    if thread.count():
        check(thread.locator(".gw-launch-secrets").count() == 1, "thread card misses the secrets box")
    bar = page.locator(BAR)
    if bar.count():
        text = bar.inner_text()
        check("Approve all (2)" in text, f"bar reads {text!r}")
        check("1 asks for secrets" in text and "individual review" not in text, f"bar misses the secrets note: {text!r}")
        check("Sync invoices" not in page.locator(BAR + " .gw-batch-list").inner_text(), "the secret proposal is in the group")

    page.locator(CARD).scroll_into_view_if_needed()
    shot(page, "card", 4)
    page.locator(CARD + ' input[type="password"].gw-launch-secret-input').click()
    page.keyboard.type("demo-secret-billing", delay=40)
    shot(page, "typed-key", 2)
    page.locator(CARD + " textarea.gw-launch-secret-input").click()
    page.keyboard.type("-----BEGIN DEMO KEY-----", delay=20)
    page.keyboard.press("Enter")
    page.keyboard.type("demo-secret-mirror", delay=20)
    page.keyboard.press("Enter")
    page.keyboard.type("-----END DEMO KEY-----", delay=20)
    shot(page, "typed-pem", 2)
    approve = page.locator(CARD + " .gw-approve").inner_text()
    check("(2 secrets)" in approve, f"approve button reads {approve!r}")
    check("demo-secret" not in page.content(), "a secret value is in the page markup")
    shot(page, "ready", 3)
    page.locator(CARD + " .gw-approve").click()
    page.wait_for_selector(CARD, state="detached", timeout=20000)
    check("demo-secret" not in page.content(), "a secret value is in the page markup after approval")
    page.locator(PLAIN).scroll_into_view_if_needed()
    shot(page, "approved", 4)
    check(not errors, f"page errors: {errors}")
    ctx.close()
    browser.close()
print("ok: secret slots shown inline, sent with Approve & start, plain cards compact")
