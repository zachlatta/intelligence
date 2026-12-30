"""Decide each single-schedule request in Bots and on its review page."""
import json
import sys
from playwright.sync_api import sync_playwright

base, username, password, plan = sys.argv[1:]
with sync_playwright() as playwright:
    browser = playwright.chromium.launch()
    context = browser.new_context(viewport={"width": 420, "height": 840})
    login = context.request.post(base + "/api/session", data={"username": username, "password": password},
                                 headers={"Sec-Fetch-Site": "same-origin"})
    assert login.ok
    page = context.new_page()
    page.set_default_timeout(15000)
    page.goto(base + "/bots/orchard", wait_until="domcontentloaded")
    frames = "[data-chat] iframe.mcp-app-frame"
    for i, case in enumerate(json.loads(plan)):
        chat = case["size"] == "chat"
        if chat:
            page.locator(frames).nth(i).scroll_into_view_if_needed()
            card = page.frame_locator(frames).nth(i)
            buttons = card.frame_locator("iframe.embed-frame")
            card.locator(".embed-slot:not(.settling)").wait_for()
        else:
            page.goto(base + "/workflow-proposals/" + case["id"], wait_until="domcontentloaded")
            card = buttons = page
        for text in case["says"]:
            card.get_by_text(text).first.wait_for()
        decision = case["decide"]
        if decision == "overlap":
            buttons.locator('[data-action="approve"]').click()
            buttons.get_by_text("overlap skip").first.wait_for()
            continue
        buttons.locator(f'[data-action="{decision}"]').click()
        if chat:
            card.locator(".decided-line").get_by_text("Approved" if decision == "approve" else "Declined").wait_for()
        else:
            page.locator(".s-applied" if decision == "approve" else ".s-rejected").first.wait_for()
            undo = decision == "approve" and case["kind"] in ("pause", "resume")
            assert page.locator('[data-action="undo"]').count() == int(undo)
    browser.close()
