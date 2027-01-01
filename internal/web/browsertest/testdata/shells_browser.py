"""The Shells page (TestShellsPageBrowser).

Arguments: base URL, cookie name, cookie value, viewport width, and the approvals of the first shell's PDW,
its proxy secret and the second shell's PDW.
"""
import os
import sys

from playwright.sync_api import expect, sync_playwright

base, name, value, width, pdw, secret, other = sys.argv[1:8]

with sync_playwright() as pw:
    browser = pw.chromium.launch()
    context = browser.new_context(viewport={"width": int(width), "height": 844})
    context.add_cookies([dict(name=name, value=value, url=base)])
    page = context.new_page()
    page.set_default_timeout(15000)
    page.goto(base + "/settings")
    page.get_by_role("link", name="Shells", exact=True).click()
    asks = page.locator("#shells-waiting > li[data-approval]")
    expect(asks).to_have_count(3)
    ask = page.locator(f'[data-approval="{secret}"]')
    expect(ask).to_contain_text("acme/BILLING_API")
    expect(ask).to_contain_text("Shell 11111111 on host-1, in github.com/acme/app")
    expect(ask).to_contain_text("GET requests to https://api.billing.example.com/v1/invoices")
    over = page.evaluate("document.documentElement.scrollWidth - window.innerWidth")
    assert over <= 1, f"the page is {over}px too wide"
    if shot := os.environ.get("SHELLS_BROWSER_SHOT"):
        page.screenshot(path=f"{shot}-{width}.png")

    page.locator(f'[data-approve="{pdw}"]').click()
    expect(page.locator("#shells-note")).to_have_text("Approved Read-only PDW for shell 11111111.")
    expect(asks).to_have_count(2)
    expect(page.locator('[data-shell^="11111111"]')).to_contain_text("Read-only PDW: approved")
    page.locator(f'[data-deny="{secret}"]').click()
    expect(page.locator("#shells-note")).to_have_text("Denied acme/BILLING_API for shell 11111111.")
    expect(asks).to_have_count(1)
    # The other shell still waits: a yes to the first was none for it.
    expect(page.locator(f'[data-approval="{other}"]')).to_contain_text("Shell 22222222")
    browser.close()
