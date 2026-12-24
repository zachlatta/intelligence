"""Headless check of the Proxy secrets page (TestProxySecretsBrowser).

Arguments: base URL, cookie name, cookie value, output directory, viewport name, WIDTHxHEIGHT.
Registers a synthetic proxy secret through the page, reviews and grants it to a V2 workflow, sees a
second tab's stale review refused, revokes the grant, checks the page fits the viewport, and saves
screenshots. Every value is made up. Exit 77 skips.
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

base, cookie_name, cookie_val, out_dir, name, size = sys.argv[1:7]
width, height = (int(x) for x in size.split("x"))
os.makedirs(out_dir, exist_ok=True)
host = urlparse(base).hostname


def cached_chromium():
    for pat in [
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]:
        found = sorted(glob.glob(str(pat)))
        if found:
            return found[-1]
    return None


def fail(msg):
    print("FAIL: " + msg)
    sys.exit(1)


def fits(page, what):
    over = page.evaluate("document.documentElement.scrollWidth - window.innerWidth")
    if over > 1:
        fail(f"{what}: the page is {over}px wider than the {width}px viewport")


def shot(page, what):
    page.wait_for_timeout(200)
    page.screenshot(path=os.path.join(out_dir, f"proxy-secrets-{name}-{what}.png"), full_page=True)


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

    ctx = browser.new_context(viewport={"width": width, "height": height}, device_scale_factor=1, color_scheme="light")
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    # Without JavaScript the register panel submits nothing: Enter and Review leave the URL as it
    # was, and no request carries what was typed.
    nojs = browser.new_context(viewport={"width": width, "height": height}, java_script_enabled=False)
    nojs.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    np = nojs.new_page()
    sent = []
    np.on("request", lambda r: sent.append(r.url + " " + (r.post_data or "")))
    np.goto(base + "/proxy-secrets")
    before = np.url
    np.locator("#ps-register [data-field=vault_item_id]").fill("4f1c2b8e-1d2a-4c3b-9e8f-0a1b2c3d4e5f")
    np.locator("#ps-register [data-field=host]").fill("api.nojs.example.com")
    np.locator("#ps-register [data-field=host]").press("Enter")
    np.locator("#ps-register-review-btn").click()
    np.wait_for_timeout(500)
    if np.url != before:
        fail(f"without JavaScript the page navigated to {np.url}")
    for r in sent[1:]:
        if "4f1c2b8e" in r or "nojs.example.com" in r:
            fail("without JavaScript a request carried the draft: " + r)
    if "4f1c2b8e" in "".join(sent) or "nojs" in "".join(sent):
        fail("the draft reached a request")
    fits(np, "page without JavaScript")
    np.screenshot(path=os.path.join(out_dir, f"proxy-secrets-{name}-nojs.png"), full_page=True)
    nojs.close()

    errors = []
    page = ctx.new_page()
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(base + "/proxy-secrets")
    page.locator("#ps-empty").wait_for(state="visible", timeout=15000)
    if "not proof" not in page.locator("#ps-guide").inner_text():
        fail("the guide does not say an item reference is not proof")
    fits(page, "empty page")

    # Register: fill, review, confirm.
    form = page.locator("#ps-register")
    # A draft does not survive leaving the page and coming back.
    form.locator("[data-field=host]").fill("api.draft.example.com")
    page.goto(base + "/account")
    page.go_back()
    page.locator("#ps-empty").wait_for(state="visible", timeout=15000)
    if page.locator("#ps-register [data-field=host]").input_value() != "":
        fail("a draft survived leaving the page")
    form.locator("[data-field=name]").fill("acme/BILLING_API")
    form.locator("[data-field=vault_item_id]").fill("4f1c2b8e-1d2a-4c3b-9e8f-0a1b2c3d4e5f")
    form.locator("[data-field=host]").fill("api.billing.example.com")
    form.locator("[data-field=path_prefix]").fill("/v1/invoices")
    form.locator("#ps-register-review-btn").click()
    review = page.locator("#ps-register-review")
    review.wait_for(state="visible", timeout=5000)
    text = review.inner_text()
    for want in ["Authorization: Bearer {{value}}", "https://api.billing.example.com/v1/invoices", "not proof", "grants it to nothing"]:
        if want not in text:
            fail(f"register review lacks {want!r}")
    fits(page, "register review")
    shot(page, "register-review")
    review.locator("[data-confirm-register]").click()
    page.wait_for_function("document.getElementById('ps-status').textContent.includes('Registered')", timeout=10000)
    card = page.locator(".ps-entry").first
    card.wait_for(state="visible", timeout=10000)

    # Grant: choose the workflow, review what changes.
    grant = card.locator("[data-grant]")
    grant.locator("[data-field=workflow]").select_option(label="Billing sync")
    grant.locator("[data-review-grant]").click()
    box = grant.locator(".ps-review")
    box.wait_for(state="visible", timeout=5000)
    text = box.inner_text()
    for want in ["What will change", "Billing sync", "not access to one run or one repository", "fixed project", "never enters a run",
                 "only this grant ends", "older gateway", "not one version", "not asked again"]:
        if want not in text:
            fail(f"grant review lacks {want!r}")
    fits(page, "grant review")
    shot(page, "grant-review")

    # A second tab grants first, so this tab's review is stale: refused, and nothing more is granted.
    other = ctx.new_page()
    other.on("pageerror", lambda e: errors.append(str(e)))
    other.goto(base + "/proxy-secrets")
    oform = other.locator(".ps-entry [data-grant]").first
    oform.wait_for(state="visible", timeout=15000)
    oform.locator("[data-field=workflow]").select_option(label="Billing sync")
    oform.locator("[data-review-grant]").click()
    oform.locator("[data-confirm-grant]").click()
    other.wait_for_function("document.getElementById('ps-status').textContent.includes('Granted')", timeout=10000)
    other.close()

    box.locator("[data-confirm-grant]").click()
    page.wait_for_function("document.getElementById('ps-status').textContent.includes('review it again')", timeout=10000)
    shot(page, "stale")

    # The page reloaded: the grant shows; revoke it after its review.
    revoke = page.locator(".ps-entry [data-revoke]").first
    revoke.wait_for(state="visible", timeout=10000)
    if "Billing sync" not in page.locator(".ps-entry .ps-grants").first.inner_text():
        fail("the live grant is not listed")
    revoke.click()
    confirm = page.locator("[data-confirm-revoke]")
    confirm.wait_for(state="visible", timeout=5000)
    if "Ends exactly this grant" not in page.locator(".ps-own").inner_text():
        fail("the revoke review is missing")
    fits(page, "revoke review")
    shot(page, "revoke-review")
    confirm.click()
    page.wait_for_function("document.getElementById('ps-status').textContent.includes('Revoked')", timeout=10000)
    page.wait_for_function("!document.querySelector('.ps-entry [data-revoke]')", timeout=10000)
    fits(page, "after revoke")
    shot(page, "after")

    if errors:
        fail("page errors: " + "; ".join(errors))
    print(f"ok {name} {width}x{height}")
    browser.close()
