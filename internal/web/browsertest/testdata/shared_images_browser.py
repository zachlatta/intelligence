"""The pictures of both file shares on a run's page, in Chromium (TestSharedImagesBrowser). Exit 77 skips.

Arguments: base URL, cookie name, cookie value, the run's path, and where to save a picture of its note ("" for nowhere).
Every request that leaves the test's own server is answered here, so no file share is ever asked.
"""
import sys

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

from browser_help import no_refusals, refused_on_purpose

base, cookie_name, cookie_value, path, shot = sys.argv[1:6]
HACK_CLUB = "https://files.hackclub.com/example/requests.png"
PERSONAL = "https://files.zachlatta.com/example/garden.png"
# Each address is in the note and in the report of the step, and everywhere that it is, its picture has come. The page draws its
# parts again as they change, so this looks for them anew each time; scrolled to, a lazy picture loads.
SHOWN = """urls => {
    document.querySelectorAll("details").forEach(d => { d.open = true });
    return urls.every(url => {
        const all = [...document.querySelectorAll("img.shared-image")].filter(img => img.src === url);
        all.forEach(img => { if (!img.complete || !img.naturalWidth) img.scrollIntoView() });
        return all.length >= 2 && all.every(img => img.complete && img.naturalWidth === 640 && img.checkVisibility() && img.referrerPolicy === "no-referrer");
    });
}"""


def chart(title, color, heights):
    bars = "".join(f'<rect x="{40 + i * 72}" y="{200 - h}" width="48" height="{h}" rx="4" fill="{color}"/>' for i, h in enumerate(heights))
    return (f'<svg xmlns="http://www.w3.org/2000/svg" width="640" height="220"><rect width="640" height="220" fill="#f6f7f9"/>'
            f'<text x="40" y="32" font-family="sans-serif" font-size="18" fill="#333">{title}</text>{bars}</svg>')


PICTURES = {
    HACK_CLUB: chart("Requests each minute", "#ec3750", [60, 84, 72, 110, 132, 120, 148, 140]),
    PERSONAL: chart("Garden visits each week", "#338eda", [90, 70, 96, 124, 100, 140, 118, 150]),
}

with sync_playwright() as p:
    try:
        browser = p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    ctx = browser.new_context(viewport={"width": 1000, "height": 760}, service_workers="block")
    ctx.add_cookies([{"name": cookie_name, "value": cookie_value, "url": base}])
    asked = []

    def outside(route):
        request = route.request
        asked.append((request.url, request.headers.get("referer")))
        if request.url in PICTURES:
            route.fulfill(body=PICTURES[request.url], content_type="image/svg+xml")
        else:
            route.abort()

    ctx.route(lambda url: not url.startswith(base + "/"), outside)
    page = ctx.new_page()
    for load in ["open", "reload"]:
        asked.clear()
        if load == "open":
            answer = page.goto(base + path)
        else:
            answer = page.reload()
        policy = answer.headers["content-security-policy"]
        assert "img-src 'self' data: blob: https://files.hackclub.com https://files.zachlatta.com;" in policy, policy
        page.wait_for_function(SHOWN, arg=list(PICTURES))
        assert set(page.locator("img.shared-image").evaluate_all("all => all.map(i => i.src)")) == set(PICTURES)
        # the ten lookalikes, each as a placeholder, wherever the report is
        assert page.locator("span.img", has_text="not shown").count() >= 10
        assert set(asked) == {(url, None) for url in PICTURES}, f"{load}: asked {asked}"
        no_refusals()

    if shot:
        page.reload()
        page.wait_for_function("() => [...document.querySelectorAll('img.shared-image')].slice(0, 2).every(img => { img.scrollIntoView(); return img.naturalWidth })")
        page.get_by_text("Two charts for the sign-off.").first.evaluate("p => scrollTo(0, p.getBoundingClientRect().top + scrollY - 150)")
        page.screenshot(path=shot)

    # the policy by itself: markup that some hole let in gets no picture from a neighbour of either file share
    asked.clear()
    for url in ["https://sub.files.hackclub.com/x.png", "https://files.hackclub.com.example.com/x.png", "http://files.hackclub.com:8080/x.png",
                "https://sub.files.zachlatta.com/x.png", "https://files.zachlatta.com.example.com/x.png", "http://files.zachlatta.com:8080/x.png"]:
        how = page.evaluate("""url => new Promise(done => {
            const img = new Image();
            img.onload = () => done("loaded");
            img.onerror = () => done("stopped");
            img.src = url;
        })""", url)
        assert how == "stopped", f"{url} {how}"
        refused_on_purpose(url)
    assert set(asked) <= {(url, None) for url in PICTURES}, f"the policy let through {asked}"  # the page may draw its own two again
    browser.close()
print("both file shares' pictures show, and no other site's")
