"""Headless browser check of the SSH targets page (TestSSHTargetsBrowser), on synthetic local data.

Arguments: base URL, cookie name, cookie value, output directory, viewport (desktop or phone).
Environment: SSH_BROWSER_HOST_KEY (a synthetic public host key line), SSH_BROWSER_FINGERPRINT (its
SHA256 fingerprint), SSH_BROWSER_PRIVATE_KEY (a synthetic private key, which must never be sent).

It walks the owner's whole path: the account page's link, the CA status, a private key pasted by
mistake (cleared, never sent), an invalid public key (refused), review with fingerprints and the
independent-verification confirmation, registration, a duplicate (409), a draft changed after its
review, removal after seeing what it ends (a live grant and an open session), a stale removal
(404) and registering the name again. No request carries the private key, and nothing is kept in
the browser's storage. It saves ssh-targets-<viewport>*.png. Exit 77 skips.
"""
import glob
import os
import re
import sys
from pathlib import Path
from urllib.parse import urlparse

try:
    from playwright.sync_api import sync_playwright, expect
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, cookie_name, cookie_val, out_dir, viewport = sys.argv[1:6]
host_key = os.environ["SSH_BROWSER_HOST_KEY"]
fingerprint = os.environ["SSH_BROWSER_FINGERPRINT"]
private_key = os.environ["SSH_BROWSER_PRIVATE_KEY"]
os.makedirs(out_dir, exist_ok=True)
host = urlparse(base).hostname
size = {"width": 390, "height": 844} if viewport == "phone" else {"width": 1100, "height": 900}


def cached_chromium():
    for pat in [
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]:
        found = sorted(glob.glob(str(pat)))
        if found:
            return found[-1]
    return None


def shot(page, name, full=True):
    page.screenshot(path=os.path.join(out_dir, f"ssh-targets-{viewport}-{name}.png"), full_page=full)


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

    # Without JavaScript nothing on the page can send a draft: no form, no named field, no submit.
    nojs = browser.new_context(viewport=size, java_script_enabled=False)
    nojs.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    np = nojs.new_page()
    nojs_sent = []
    np.goto(base + "/ssh-targets")
    np.on("request", lambda req: nojs_sent.append((req.method, req.url, req.post_data or "")))
    url_before = np.url
    np.fill("#ssh-name", "web-1")
    np.fill("#ssh-address", "web-1.example.com")
    np.fill("#ssh-hostkeys", private_key)
    np.press("#ssh-name", "Enter")
    np.press("#ssh-address", "Enter")
    np.locator("#ssh-review-btn").click(force=True)
    np.wait_for_timeout(500)
    assert np.url == url_before, f"the draft navigated without JS: {np.url}"
    assert not nojs_sent, f"requests without JS: {nojs_sent}"
    assert np.locator("form").count() == 0
    nojs.close()

    ctx = browser.new_context(viewport=size, device_scale_factor=2, color_scheme="light",
                              is_mobile=viewport == "phone", has_touch=viewport == "phone")
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    errors, sent, foreign = [], [], []
    page.on("pageerror", lambda e: errors.append(str(e)))

    def on_request(req):
        sent.append((req.method, req.url, req.post_data or ""))
        if urlparse(req.url).hostname != host:
            foreign.append(req.url)

    page.on("request", on_request)

    # From Account settings.
    page.goto(base + "/account")
    page.locator('a[href="/ssh-targets"]').click()
    page.wait_for_url("**/ssh-targets")
    expect(page.locator("#what-it-does")).to_contain_text("grants no access")
    expect(page.locator("#what-it-does")).to_contain_text("intelligence ssh")
    expect(page.locator("#what-it-does")).to_contain_text("not tested")
    if viewport == "desktop":
        expect(page.locator("#ca-configured")).to_be_visible()
    else:
        expect(page.locator("#ca-missing")).to_be_visible()
    expect(page.locator('article.target[data-target-name="db-1"]')).to_be_visible()
    shot(page, "list")

    def fill_draft(name, key_text, address=None):
        page.fill("#ssh-name", name)
        page.fill("#ssh-address", address or f"{name}.example.com")
        page.fill("#ssh-port", "2222")
        page.fill("#ssh-login", "ops")
        page.fill("#ssh-principal", f"intelligence-target-{name}")
        page.fill("#ssh-max", "30")
        page.fill("#ssh-hostkeys", key_text)

    progress = page.locator("#ssh-progress")

    # A private key pasted by mistake: cleared at once, never sent, nothing stored.
    before = len(sent)
    fill_draft("web-1", private_key)
    expect(page.locator("#ssh-hostkeys")).to_have_value("")
    expect(progress).to_contain_text("cleared and nothing was sent")
    page.fill("#ssh-principal", "ghp_" + "A1b2C3d4" * 4)
    expect(page.locator("#ssh-principal")).to_have_value("")
    assert len(sent) == before, "typing the draft sent a request"
    storage = page.evaluate("() => localStorage.length + sessionStorage.length")
    assert storage == 0, f"the page kept {storage} items in browser storage"

    # An invalid public key: refused by the server, without repeating it.
    for bad in ["ssh-ed25519 AAAAnotbase64", "hunter2hunter2", "passphrase: correct horse"]:
        before = len(sent)
        fill_draft("web-1", bad)
        page.locator("#ssh-review-btn").click()
        expect(progress).to_contain_text("nothing was sent")
        assert bad not in progress.inner_text()
        assert all(bad not in u and bad not in b for _, u, b in sent), f"{bad!r} left the browser"
        expect(page.locator("#ssh-hostkeys")).to_have_value("")
        expect(page.locator("#ssh-review")).to_be_hidden()
        assert len(sent) == before, f"{bad!r} reached the network"

    # A review answer held until after the draft changed fills nothing and cannot be registered:
    # after an edit, after Clear, after a newer review.
    held = []
    page.route("**/api/ssh-targets/review", lambda route: held.append(route))

    def release_all():
        while held:
            r = held.pop(0)
            try:
                r.continue_()
            except Exception:
                pass  # the page aborted it, as it should
        page.wait_for_timeout(500)

    for invalidate in ["edit", "clear", "newer review"]:
        fill_draft("web-1", host_key)
        page.locator("#ssh-review-btn").click()
        page.wait_for_timeout(300)
        assert len(held) == 1, (invalidate, held)
        if invalidate == "edit":
            page.fill("#ssh-address", "198.51.100.10")
        elif invalidate == "clear":
            page.locator("#ssh-clear").click()
        else:
            first = held.pop(0)
            page.fill("#ssh-address", "198.51.100.10")
            page.unroute("**/api/ssh-targets/review")
            page.locator("#ssh-review-btn").click()
            expect(page.locator("#ssh-review")).to_contain_text("198.51.100.10")
            try:
                first.continue_()
            except Exception:
                pass
            page.wait_for_timeout(500)
            expect(page.locator("#ssh-review")).to_contain_text("198.51.100.10")
            expect(page.locator("#ssh-review")).not_to_contain_text("web-1.example.com")
            page.route("**/api/ssh-targets/review", lambda route: held.append(route))
            page.locator("#ssh-clear").click()
            continue
        release_all()
        expect(page.locator("#ssh-review")).to_be_hidden()
        expect(page.locator("#ssh-register-btn")).to_be_disabled()
        if invalidate == "clear":
            expect(page.locator("#ssh-name")).to_have_value("")
        else:
            expect(page.locator("#ssh-address")).to_have_value("198.51.100.10")
        page.locator("#ssh-clear").click()
    page.unroute("**/api/ssh-targets/review")

    # Review, confirm, register.
    fill_draft("web-1", host_key + " root@web-1")
    page.locator("#ssh-review-btn").click()
    review = page.locator("#ssh-review")
    expect(review).to_be_visible()
    expect(review).to_contain_text(fingerprint)
    expect(review).to_contain_text("web-1.example.com port 2222")
    expect(review).to_contain_text("30m")
    assert "root@web-1" not in review.inner_text(), "the review shows the dropped key comment"
    review_bodies = [b for m, u, b in sent if m == "POST" and u.endswith("/api/ssh-targets/review")]
    assert review_bodies and host_key.split()[1] in review_bodies[-1], "no review request with the key"
    assert all("root@web-1" not in b for b in review_bodies), "a key comment left the browser"
    expect(page.locator("#ssh-register-btn")).to_be_disabled()
    page.locator("#ssh-verified").check()
    expect(page.locator("#ssh-register-btn")).to_be_enabled()
    review.scroll_into_view_if_needed()
    page.locator("#register").screenshot(path=os.path.join(out_dir, f"ssh-targets-{viewport}-review.png"))
    page.locator("#ssh-register-btn").click()
    web1 = page.locator('article.target[data-target-name="web-1"]')
    expect(web1).to_be_visible()
    expect(web1).to_contain_text(fingerprint)
    first_id = web1.get_attribute("data-target-id")
    expect(page.locator("#ssh-name")).to_have_value("")

    # A duplicate name: refused as a conflict.
    fill_draft("web-1", host_key)
    page.locator("#ssh-review-btn").click()
    expect(page.locator("#ssh-review")).to_be_visible()
    page.locator("#ssh-verified").check()
    page.locator("#ssh-register-btn").click()
    expect(progress).to_contain_text("already has this name")

    # A draft changed after its review needs a new review.
    fill_draft("web-2", host_key)
    page.locator("#ssh-review-btn").click()
    expect(page.locator("#ssh-review")).to_be_visible()
    page.fill("#ssh-address", "198.51.100.10")
    expect(page.locator("#ssh-review")).to_be_hidden()
    expect(progress).to_contain_text("review it again")
    page.locator("#ssh-clear").click()

    # Removing db-1 shows, first, what it ends.
    db1 = page.locator('article.target[data-target-name="db-1"]')
    db1.locator('button[data-act="remove"]').click()
    impact = db1.locator("[data-impact]")
    expect(impact).to_be_visible()
    expect(impact).to_contain_text("revokes 1 live grant")
    expect(impact).to_contain_text("1 open session")
    db1.screenshot(path=os.path.join(out_dir, f"ssh-targets-{viewport}-remove.png"))
    db1.locator('button[data-act="confirm-remove"]').click()
    expect(page.locator('article.target[data-target-name="db-1"]')).to_have_count(0)
    expect(page.locator("#removed-targets")).to_contain_text("db-1")

    # A stale removal: web-1 removed elsewhere after its impact was shown.
    web1 = page.locator('article.target[data-target-name="web-1"]')
    web1.locator('button[data-act="remove"]').click()
    expect(web1.locator("[data-impact]")).to_be_visible()
    status = page.evaluate("id => fetch('/api/ssh-targets/' + id, {method: 'DELETE'}).then(r => r.status)", first_id)
    assert status == 204, status
    web1.locator('button[data-act="confirm-remove"]').click()
    expect(progress).to_contain_text("stale")
    expect(page.locator('article.target[data-target-name="web-1"]')).to_have_count(0, timeout=10000)

    # Registering the name again makes a new target.
    fill_draft("web-1", host_key)
    page.locator("#ssh-review-btn").click()
    page.locator("#ssh-verified").check()
    page.locator("#ssh-register-btn").click()
    web1 = page.locator('article.target[data-target-name="web-1"]')
    expect(web1).to_be_visible()
    assert web1.get_attribute("data-target-id") != first_id
    page.evaluate("() => window.scrollTo(0, 0)")
    shot(page, "final")

    assert any(m == "POST" and u.endswith("/api/ssh-targets/review") for m, u, _ in sent), "no review was exercised"
    for method, url, body in sent:
        for needle in ["PRIVATE KEY", private_key.splitlines()[1], "ghp_A1b2", "correct horse", "hunter2", "root@"]:
            assert needle not in body, f"{method} {url} carried a secret"
    assert not foreign, f"requests left the local server: {foreign}"
    assert not errors, f"page errors: {errors}"
    storage = page.evaluate("() => localStorage.length + sessionStorage.length")
    assert storage == 0, f"the page kept {storage} items in browser storage"
    browser.close()
    print(f"ok: {viewport}: {len(sent)} requests, none with a secret")
