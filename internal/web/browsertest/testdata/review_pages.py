"""Exercise signed-in owner decisions through each page's real controls."""
import sys
from playwright.sync_api import sync_playwright

base, name, value = sys.argv[1:4]
with sync_playwright() as pw:
    browser = pw.chromium.launch()
    context = browser.new_context()
    context.add_cookies([dict(name=name, value=value, url=base)])
    context.set_default_timeout(10000)
    for page_path, selector, route in zip(*[iter(sys.argv[4:])] * 3):
        # A decision can reload its page after the response arrives.
        page = context.new_page()
        page.on("dialog", lambda dialog: dialog.accept())
        page.goto(base + page_path)
        with page.expect_response(base + route) as response:
            page.locator(selector).click()
        assert response.value.ok, response.value.status
        page.close()
    browser.close()
