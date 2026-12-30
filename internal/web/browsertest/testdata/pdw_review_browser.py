"""PDW's own review app in a bot's chat, in Chromium against a stand-in for PDW (TestPDWReviewBrowser). Exit 77 skips."""
import json
import ssl
import sys
import urllib.request

try:
    from playwright.sync_api import expect, sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

from browser_help import eventually, no_refusals

base, pdw, cookie_name, cookie_value = sys.argv[1:5]
SIGN_IN = "Sign in to PDW to review here"
TOKENS = "localStorage['pdw-review:tokens']"
open_ssl = ssl.create_default_context()
open_ssl.check_hostname, open_ssl.verify_mode = False, ssl.CERT_NONE


def control(query=""):
    with urllib.request.urlopen(f"{pdw}/__test?{query}", context=open_ssl) as r:
        return json.load(r)


def card(page, request):
    return page.locator(f"[data-pdw-card={request}]")


def says(page, request):
    return card(page, request).frame_locator("iframe.mcp-app-frame").locator("#says")


def decide(page, request, word):
    card(page, request).frame_locator("iframe.mcp-app-frame").frame_locator("iframe").get_by_role("button", name=word).click()


def sign_in(page):
    page.get_by_role("button", name=SIGN_IN).first.click()
    page.wait_for_url(pdw + "/oauth/authorize**")
    page.locator("[name=secret_token]").fill("wrong")
    page.get_by_role("button", name="Sign in").click()
    page.wait_for_url(pdw + "/oauth/authorize")
    page.locator("[name=secret_token]").fill("example")
    page.get_by_role("button", name="Sign in").click()


with sync_playwright() as p:
    try:
        browser = p.chromium.launch(args=["--use-fake-device-for-media-stream", "--use-fake-ui-for-media-stream"])
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    ctx = browser.new_context(ignore_https_errors=True, viewport={"width": 1100, "height": 1000})
    ctx.set_default_timeout(20000)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_value, "url": base}])
    page = ctx.new_page()

    # Signed out: each request's link and one button. The sign-in comes back to the chat, and one step back is
    # the page before it, not PDW's form.
    page.goto(base + "/account")
    page.goto(base + "/bots/chief")
    for request in ("req_one", "req_two"):
        expect(card(page, request).get_by_role("link")).to_have_attribute("href", f"{pdw}/mutation-review/requests/{request}")
        expect(card(page, request).get_by_role("button")).to_have_text(SIGN_IN)
    sign_in(page)
    page.wait_for_url(base + "/bots/chief")
    expect(says(page, "req_one")).to_have_text("pending_review")
    expect(says(page, "req_two")).to_have_text("pending_review")
    page.go_back()
    page.wait_for_url(base + "/account")
    page.go_forward()
    page.wait_for_url(base + "/bots/chief")
    print("signed in, and back again")

    # Both decisions, each for its own request.
    decide(page, "req_one", "Approve")
    expect(says(page, "req_one")).to_have_text("approved")
    decide(page, "req_two", "Reject")
    expect(says(page, "req_two")).to_have_text("rejected")
    assert control()["status"] == {"req_one": "approved", "req_two": "rejected"}
    kept = page.content() + page.evaluate("JSON.stringify([Object.entries(localStorage), Object.entries(sessionStorage)])")
    assert "example-frame" not in kept and "example-code" not in kept, "the page kept what is only for the frame"
    frame = card(page, "req_one").locator("iframe.mcp-app-frame").element_handle().content_frame()
    assert frame.evaluate("self.origin") == "null"
    assert frame.evaluate("(() => { try { return localStorage.length } catch (e) { return e.name } })()") == "SecurityError"
    print("approved one, rejected the other")

    # Two windows that need a renewal at the same time share one, and both go on.
    other = ctx.new_page()
    other.goto(base + "/bots/second")
    expect(says(other, "req_three")).to_have_text("pending_review")
    before = control("set=expire")
    eventually(lambda: control()["statuses"] > before["statuses"] + 6, "both windows ask on", 20)
    assert control()["renewals"] == before["renewals"] + 1, control()
    print("two windows, one renewal")

    # PDW busy: the card goes on by itself afterwards.
    control("set=busy")
    control("set=expire")
    expect(says(other, "req_three")).to_contain_text("failed:")
    control("set=busy&off=1")
    expect(says(other, "req_three")).to_have_text("pending_review")

    # PDW away when the chat opens: the link and one button; then it is back.
    control("set=down")
    other.reload()
    expect(card(other, "req_three").get_by_role("button")).to_have_text(SIGN_IN)
    expect(card(other, "req_three").get_by_role("link")).to_be_visible()
    control("set=down&off=1")
    other.evaluate("dispatchEvent(new Event('online'))")
    expect(says(other, "req_three")).to_have_text("pending_review")
    print("busy and away, then on")

    # Renewals that get no answer: every window ends with its button, and asks nothing more.
    before = control("set=lose")
    control("set=expire")
    for w, request in ((page, "req_one"), (other, "req_three")):
        expect(card(w, request).get_by_role("button")).to_have_text(SIGN_IN)
        expect(card(w, request).locator("iframe")).to_have_count(0)
    after = control()
    assert after["renewals"] == before["renewals"] + 2 and after["ended"], after
    other.wait_for_timeout(1500)  # three polls of the app that was there
    assert control() == after, "it went on asking"
    print("a lost answer ends in one button")

    # Another window's sign-in serves this one too.
    sign_in(other)
    other.wait_for_url(base + "/bots/second")
    expect(says(other, "req_three")).to_have_text("pending_review")
    expect(says(page, "req_one")).to_have_text("approved")

    # Dictation runs from its own file.
    page.evaluate("() => { window.WebSocket = class { constructor(url) { window.streamed = url; } send() {} close() {} }; }")
    page.get_by_role("button", name="Dictate").first.click()
    page.wait_for_function("window.streamed?.startsWith('wss://')")  # past the worklet, which comes first

    # The way back works signed out here, and an answer nobody here asked for signs nobody in.
    out = browser.new_context(ignore_https_errors=True)
    stranger = out.new_page()
    stranger.goto(base + "/app-signin/pdw?code=example-code&state=made-up")
    expect(stranger.get_by_role("status")).to_contain_text("did not finish")
    assert stranger.url == base + "/app-signin/pdw"
    assert stranger.evaluate("localStorage.length") == 0
    out.close()
    page.goto(base + "/login")
    assert page.evaluate(f"!!{TOKENS}"), "opening the sign-in page here ended the sign-in to PDW"

    # Signing out here while another window waits for PDW to renew the sign-in: what PDW answers then is not kept.
    held = []
    other.route(pdw + "/oauth/token", lambda route: held.append(route))
    control("set=expire")
    eventually(lambda: held, "the renewal that is held", 20, other)
    page.goto(base + "/account")
    page.locator("#sign-out").click()
    page.wait_for_url(base + "/login")
    before = control()["renewals"]
    held[0].continue_()
    eventually(lambda: control()["renewals"] == before + 1, "PDW renews it", 10, other)
    page.wait_for_timeout(1000)  # for nothing to come back
    assert page.evaluate(f"{TOKENS} ?? null") is None, "the sign-in came back after the sign-out"
    print("signed out while it was renewed")
    no_refusals()
    browser.close()
