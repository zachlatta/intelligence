"""Headless Chromium E2E test of all 4 approval card types in Bot Chat at 412x915 and desktop.

Verifies:
- Pending card height <= 400 px at 412x915 and 1100x800 for agent token, proposal, schedule, and sign-off.
- Not now and Approve sit side by side, with Approve the only filled (.primary) button.
- No full UUID, Z time, or raw JSON outside Details.
- Details toggles cleanly.
- Sign-off wrong password shows one plain sentence error and leaves buttons usable; right password folds to one line.
- Schedule Not now defers locally with Review to reopen; Approve folds to one line.
- Proposal Approve folds to one line.
- Long requests are whole at once, keep their place when read, and say when they were edited.
- Agent token decided elsewhere folds within 5s and 1-tap Revoke works.
- /workflow-proposals page still loads cleanly.
Exit 77 skips when Playwright/Chromium is unavailable.
"""
import glob
import json
import re
import sys
import time
import urllib.request
from pathlib import Path

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

sys.dont_write_bytecode = True
from browser_help import drawn, eventually, frame_fits, pictured, still  # noqa: E402

base_url, username, password, tok_id, prop_id, sched_id, run_id, long_prop_id, dep_prop_id = sys.argv[1:10]
shot_dir = Path(sys.argv[10]) if len(sys.argv) > 10 and sys.argv[10] else None
section = sys.argv[11] if len(sys.argv) > 11 and sys.argv[11] else "all"
if shot_dir:
    shot_dir.mkdir(parents=True, exist_ok=True)

UUID_RE = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}", re.I)
Z_TIME_RE = re.compile(r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z")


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
        raise AssertionError(msg)


def login_cookie(origin):
    req = urllib.request.Request(
        origin + "/api/session",
        data=json.dumps({"username": username, "password": password}).encode(),
        method="POST",
        headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"},
    )
    with urllib.request.urlopen(req) as resp:
        raw = resp.headers.get("Set-Cookie", "")
    pair = raw.split(";", 1)[0]
    name, value = pair.split("=", 1)
    return name, value


def visible_text_outside_details(card_frame):
    return card_frame.locator("#app").evaluate("""el => {
        const clone = el.cloneNode(true);
        clone.querySelectorAll('details').forEach(d => d.remove());
        return clone.textContent || '';
    }""")


def wait_live(page):
    """Waits, after a chat is opened or reloaded, until its live cards are here. A chat this browser has
    opened before shows its saved copy first ([data-saved-card]), and the live chat's cards then replace
    the copy's, frames and all: a frame taken from the copy is gone a moment later."""
    page.wait_for_function("""() => !document.querySelector("[data-saved-card]")
        && document.querySelector("iframe.mcp-app-frame") !== null""", timeout=15000)


def check_pending_card(page, idx, label, viewport_name):
    frame = page.locator("iframe.mcp-app-frame").nth(idx)
    frame.wait_for(timeout=15000)
    frame.scroll_into_view_if_needed()
    card = page.frame_locator("iframe.mcp-app-frame").nth(idx)
    try:
        card.locator(".card-summary").first.wait_for(timeout=10000)
    except Exception:
        print(f"DIAG {viewport_name} {label} #app:", card.locator("#app").inner_text())
        raise
    inner = card.frame_locator("iframe.embed-frame")
    approve_btn = inner.get_by_role("button", name="Approve")
    not_now_btn = inner.get_by_role("button", name="Not now")
    approve_btn.wait_for(timeout=15000)
    not_now_btn.wait_for(timeout=15000)
    frame_fits(frame, card)

    box = frame.bounding_box()
    check(box is not None and box["height"] <= 400, f"{viewport_name} {label} height = {box} (> 400px)")

    # Side-by-side buttons: tops within 6px of each other, Approve is the only .primary button.
    b_not = not_now_btn.bounding_box()
    b_app = approve_btn.bounding_box()
    check(b_not and b_app and abs(b_not["y"] - b_app["y"]) <= 6, f"{viewport_name} {label} buttons not side by side: {b_not} vs {b_app}")
    primary_count = card.locator("button.primary").count() + inner.locator("button.primary").count()
    check(primary_count == 1, f"{viewport_name} {label} expected 1 filled primary button, got {primary_count}")

    vis = visible_text_outside_details(card)
    check(not UUID_RE.search(vis), f"{viewport_name} {label} leaked full UUID outside Details: {vis}")
    check(not Z_TIME_RE.search(vis), f"{viewport_name} {label} leaked Z time outside Details: {vis}")
    check('{"' not in vis, f"{viewport_name} {label} leaked raw JSON outside Details: {vis}")
    print(f"{viewport_name} {label}: height={int(box['height'])}px")
    return box["height"]


with sync_playwright() as p, pictured("approval cards") as browsers:
    exe = cached_chromium()
    try:
        browser = p.chromium.launch(executable_path=exe) if exe else p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    browsers.append(browser)

    cname, cval = login_cookie(base_url)

    ctx = browser.new_context(viewport={"width": 412, "height": 915}, is_mobile=True, has_touch=True)
    ctx.add_cookies([{"name": cname, "value": cval, "url": base_url}])
    page = ctx.new_page()

    if section in ("all", "cards"):
        # 1. Measure all 4 cards at Desktop (1100x800)
        ctx_desk = browser.new_context(viewport={"width": 1100, "height": 800})
        ctx_desk.add_cookies([{"name": cname, "value": cval, "url": base_url}])
        page_desk = ctx_desk.new_page()
        page_desk.goto(f"{base_url}/bots/cards-bot", wait_until="domcontentloaded")
        wait_live(page_desk)
        for idx, label in [(0, "proposal"), (1, "schedule"), (2, "signoff"), (3, "agent_token")]:
            check_pending_card(page_desk, idx, label, "desktop")
        ctx_desk.close()

        # 2. Measure and exercise all 4 cards at Phone (412x915)
        page.goto(f"{base_url}/bots/cards-bot", wait_until="domcontentloaded")
        wait_live(page)
        for idx, label in [(0, "proposal"), (1, "schedule"), (2, "signoff"), (3, "agent_token")]:
            check_pending_card(page, idx, label, "phone")

        if shot_dir:
            page.locator("iframe.mcp-app-frame").nth(0).scroll_into_view_if_needed()
            still(page)
            page.screenshot(path=str(shot_dir / "after-proposal-phone-pending.png"))
            page.locator("iframe.mcp-app-frame").nth(1).scroll_into_view_if_needed()
            still(page)
            page.screenshot(path=str(shot_dir / "after-schedule-phone-pending.png"))
            page.locator("iframe.mcp-app-frame").nth(2).scroll_into_view_if_needed()
            still(page)
            page.screenshot(path=str(shot_dir / "after-signoff-phone-pending.png"))

        # Details toggle on proposal
        prop_card = page.frame_locator("iframe.mcp-app-frame").nth(0)
        prop_card.locator("details.card-details > summary").click()
        prop_card.get_by_text(prop_id).first.wait_for(timeout=5000)
        prop_card.locator("details.card-details > summary").click()

        # Sign-off: wrong password shows plain error and leaves buttons usable; right password approves & folds
        signoff_frame = page.locator("iframe.mcp-app-frame").nth(2)
        signoff_card = page.frame_locator("iframe.mcp-app-frame").nth(2)
        signoff_inner = signoff_card.frame_locator("iframe.embed-frame")
        signoff_inner.locator("#approve-password").fill("wrong-password")
        signoff_inner.get_by_role("button", name="Approve").click()
        signoff_inner.locator("#err").get_by_text("password").wait_for(timeout=10000)
        check(not signoff_inner.get_by_role("button", name="Approve").is_disabled(), "signoff Approve disabled after error")
        signoff_inner.locator("#approve-password").fill(password)
        signoff_inner.get_by_role("button", name="Approve").click()
        signoff_card.locator(".decided-line").wait_for(timeout=10000)
        frame_fits(signoff_frame, signoff_card)
        check("Signed off: Deploy release" in signoff_card.locator(".decided-line").inner_text(), f"M2/M10 signoff decided text: {signoff_card.locator('.decided-line').inner_text()}")
        check(signoff_frame.bounding_box()["height"] <= 64, f"signoff decided height too tall: {signoff_frame.bounding_box()}")

        # Schedule: Not now defers locally, Review reopens, Approve folds to one line
        sched_frame = page.locator("iframe.mcp-app-frame").nth(1)
        sched_card = page.frame_locator("iframe.mcp-app-frame").nth(1)
        sched_card.frame_locator("iframe.embed-frame").get_by_role("button", name="Not now").click()
        sched_card.locator(".decided-line").get_by_text("Left for later").wait_for(timeout=5000)
        sched_card.get_by_role("button", name="Review").click()
        sched_card.frame_locator("iframe.embed-frame").get_by_role("button", name="Approve").wait_for(timeout=10000)
        sched_card.frame_locator("iframe.embed-frame").get_by_role("button", name="Approve").click()
        sched_card.locator(".decided-line").get_by_text("Approved").wait_for(timeout=10000)
        frame_fits(sched_frame, sched_card)
        check(sched_frame.bounding_box()["height"] <= 64, f"schedule decided height too tall: {sched_frame.bounding_box()}")

        # Proposal: Approve folds to one line
        prop_frame = page.locator("iframe.mcp-app-frame").nth(0)
        prop_card.frame_locator("iframe.embed-frame").get_by_role("button", name="Approve").click()
        try:
            prop_card.locator(".decided-line").get_by_text("Approved: Ship docs update").wait_for(timeout=10000)
        except Exception:
            print("DIAG prop card:", prop_card.locator("#app").inner_text())
            try:
                print("DIAG prop err:", prop_card.frame_locator("iframe.embed-frame").locator("#err").inner_text())
            except Exception as e:
                print("DIAG prop err read failed:", e)
            raise
        frame_fits(prop_frame, prop_card)
        check(prop_frame.bounding_box()["height"] <= 64, f"proposal decided height too tall: {prop_frame.bounding_box()}")

        # Agent token: decided elsewhere via API folds within 5s, and in-place Revoke? Yes/No works
        tok_frame = page.locator("iframe.mcp-app-frame").nth(3)
        tok_card = page.frame_locator("iframe.mcp-app-frame").nth(3)
        t0 = time.monotonic()
        req = urllib.request.Request(
            f"{base_url}/api/agent-tokens/{tok_id}/approve",
            data=b"{}",
            method="POST",
            headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin", "Cookie": f"{cname}={cval}"},
        )
        with urllib.request.urlopen(req) as resp:
            check(resp.status == 200, f"approve elsewhere = {resp.status}")
        tok_card.locator(".decided-line").get_by_text("Approved").wait_for(timeout=5000)
        fold_sec = time.monotonic() - t0
        check(fold_sec <= 5.0, f"live fold took {fold_sec:.2f}s (> 5s)")
        print(f"live fold elsewhere: {fold_sec:.2f}s")
        frame_fits(tok_frame, tok_card)
        check(tok_frame.bounding_box()["height"] <= 64, f"token decided height too tall: {tok_frame.bounding_box()}")
        tok_card.get_by_role("button", name="Revoke").click()
        tok_card.get_by_text("Revoke?").wait_for(timeout=5000)
        tok_card.get_by_role("button", name="No").click()
        tok_card.get_by_role("button", name="Revoke").wait_for(timeout=5000)
        tok_card.get_by_role("button", name="Revoke").click()
        tok_card.get_by_role("button", name="Yes").click()
        tok_card.locator(".decided-line").get_by_text("Revoked").wait_for(timeout=10000)

    if section in ("all", "whole"):
        # 3. Requests with more than a few facts, at phone size (412x915): whole, with Approve, before any tap.
        page.goto(f"{base_url}/bots/whole-request-bot", wait_until="domcontentloaded")
        wait_live(page)
        whole_cases = [
            (0, "long_prompt", "FINAL_PROMPT_LINE_99"),
            (1, "dep_prompt", "DEP_PROMPT_BODY"),
            (2, "bot_change", "UNMENTIONED_ROLE_CHANGE"),
            (3, "many_workflows", "Workflow Four Delta"),
            (4, "long_signoff", "FINAL_SIGNOFF_CLAUSE_88"),
        ]
        for idx, label, sentinel in whole_cases:
            fr = page.locator("iframe.mcp-app-frame").nth(idx)
            fr.wait_for(timeout=15000)
            fr.scroll_into_view_if_needed()
            cd = page.frame_locator("iframe.mcp-app-frame").nth(idx)
            cd.locator("[data-whole]").wait_for(timeout=15000)
            whole_text = cd.locator("[data-whole]").inner_text()
            check(sentinel in whole_text, f"phone {label} missing full content {sentinel!r}: {whole_text}")
            # M8: no full UUIDs in the whole request
            check(not UUID_RE.search(whole_text), f"M8: phone {label} leaked UUID: {whole_text}")
            cd.frame_locator("iframe.embed-frame").get_by_role("button", name="Approve").wait_for(timeout=15000)
            check(cd.get_by_role("button", name="Read", exact=True).count() == 0, f"phone {label} still has Read")
            frame_fits(fr, cd)
            if label == "long_prompt":
                # M4: the text's box is a third of the 915px screen (~302px)
                wt_box = cd.locator("[data-whole-text]").bounding_box()
                check(wt_box is not None and 290 <= wt_box["height"] <= 315, f"M4: text box height = {wt_box} (want ~302px on 915px phone)")
                if shot_dir:
                    page.screenshot(path=str(shot_dir / "after-long-prompt-phone.png"))
                # M3: each poll ends with the proposal's prefill query. Count it once, after the status query.
                polls = []
                page.on("requestfinished", lambda r: polls.append(r.url) if long_prop_id in (r.post_data or "") and "mcp-app:proposal-prefill" in r.post_data else None)
                cd.locator("[data-whole-text]").evaluate("el => { el.scrollTop = 80; }")
                polls.clear()
                eventually(lambda: len(polls) >= 2, "the card asked twice more how its request stands", page=page)
                drawn(page)
                st = cd.locator("[data-whole-text]").evaluate("el => el.scrollTop")
                check(st >= 70, f"M3: scrollTop jumped back during polling: got {st}")
                # ... and a redraw of the card, which opening Details makes
                cd.locator("details.card-details > summary").click()
                polls.clear()
                eventually(lambda: len(polls) >= 1, "the card checked its request again after opening Details", page=page)
                frame_fits(fr, cd)
                st = cd.locator("[data-whole-text]").evaluate("el => el.scrollTop")
                check(st >= 70, f"M3: scrollTop jumped back when the card was drawn again: got {st}")
                cd.locator("details.card-details > summary").click()
                # M1: edit the run prompt via /api/workflow-proposals/{id}/edit -> the card shows the new one, says Edited, and frames its panel again
                old_panel = cd.locator("iframe.embed-frame").element_handle()
                edit_req = urllib.request.Request(
                    f"{base_url}/api/workflow-proposals/{long_prop_id}/edit",
                    data=json.dumps({"input": "EDITED_PROMPT_CONTENT_V2 " + ("More details here. " * 25)}).encode(),
                    method="POST",
                    headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin", "Cookie": f"{cname}={cval}"},
                )
                with urllib.request.urlopen(edit_req) as resp:
                    check(resp.status == 204, f"edit proposal = {resp.status}")
                cd.locator("[data-whole]").get_by_text("EDITED_PROMPT_CONTENT_V2").wait_for(timeout=6000)
                check("Edited" in visible_text_outside_details(cd), "M1: missing Edited warning after edit")
                check(not old_panel.evaluate("el => el.isConnected"), "M1: the panel of the request before the edit stayed")
                cd.frame_locator("iframe.embed-frame").locator('#embed[data-revision="2"]').get_by_role("button", name="Approve").wait_for(timeout=10000)
                print("M1: a live edit showed the V2 prompt, said Edited and framed its panel again")
            print(f"phone {label}: {int(fr.bounding_box()['height'])}px, whole with Approve and no tap ok")

        # M6: when /embed/** is blocked/failing, card offers Open in Intelligence fallback
        page_blocked = ctx.new_page()
        page_blocked.route("**/embed/**", lambda route: route.abort())
        page_blocked.goto(f"{base_url}/bots/whole-request-bot", wait_until="domcontentloaded")
        wait_live(page_blocked)
        fr_b = page_blocked.locator("iframe.mcp-app-frame").nth(0)
        fr_b.wait_for(timeout=15000)
        fr_b.scroll_into_view_if_needed()
        cd_b = page_blocked.frame_locator("iframe.mcp-app-frame").nth(0)
        cd_b.locator(".embed-slot").get_by_role("button", name="Open in Intelligence").wait_for(timeout=10000)
        cd_b.get_by_role("button", name="Try again").wait_for(timeout=1000)
        print("M6: blocked embed fell back to Try again and Open in Intelligence")
        page_blocked.close()

        # M4 (decided while the panel is still loading): delay /embed/** so it never loads before we reject
        # dep_prop_id elsewhere, then verify the iframe still shrinks to ~50px (not stuck) and grows when Details opens.
        page_slow = ctx.new_page()
        held_routes = []
        page_slow.route("**/embed/**", lambda route: held_routes.append(route))
        page_slow.goto(f"{base_url}/bots/whole-request-bot", wait_until="domcontentloaded")
        wait_live(page_slow)
        fr_slow = page_slow.locator("iframe.mcp-app-frame").nth(1)
        fr_slow.wait_for(timeout=15000)
        fr_slow.scroll_into_view_if_needed()
        cd_slow = page_slow.frame_locator("iframe.mcp-app-frame").nth(1)
        cd_slow.locator(".embed-wait").wait_for(timeout=15000)
        # Reject dep_prop_id elsewhere while /embed/** is still hanging
        rej_req = urllib.request.Request(
            f"{base_url}/api/workflow-proposals/{dep_prop_id}/reject",
            data=b'{"reason":"decided elsewhere while loading"}',
            method="POST",
            headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin", "Cookie": f"{cname}={cval}"},
        )
        with urllib.request.urlopen(rej_req) as resp:
            check(resp.status == 200, f"reject dep proposal = {resp.status}")
        cd_slow.locator(".decided-line").get_by_text("Declined: Dependent run").wait_for(timeout=6000)
        frame_fits(fr_slow, cd_slow)
        shrunk_h = fr_slow.bounding_box()["height"]
        check(shrunk_h <= 64, f"M4: frame stuck after decided while loading: height={shrunk_h}px")
        cd_slow.get_by_role("button", name="Details").click()
        frame_fits(fr_slow, cd_slow)
        grown_h = fr_slow.bounding_box()["height"]
        check(grown_h > 120, f"M4: frame failed to grow when Details opened after decided-while-loading: height={grown_h}px")
        print(f"M4 decided-while-loading: shrunk={int(shrunk_h)}px, details={int(grown_h)}px ok")
        page_slow.close()

        # M2: real browser tests for sign-off decided states (approved+succeeded, approved+failed, approved+canceled, replied, canceled)
        page.goto(f"{base_url}/bots/signoff-states-bot", wait_until="domcontentloaded")
        wait_live(page)
        expected_signoffs = [
            (0, "Signed off: Approved then succeeded"),
            (1, "Signed off: Approved then failed"),
            (2, "Signed off: Approved then canceled"),
            (3, "Replied: Replied without approving"),
            (4, "Canceled: Canceled without approving"),
        ]
        for idx, want_text in expected_signoffs:
            fr_s = page.locator("iframe.mcp-app-frame").nth(idx)
            fr_s.wait_for(timeout=15000)
            fr_s.scroll_into_view_if_needed()
            cd_s = page.frame_locator("iframe.mcp-app-frame").nth(idx)
            cd_s.locator(".decided-line").wait_for(timeout=15000)
            line_text = cd_s.locator(".decided-line").inner_text()
            at_text = cd_s.locator(".decided-at").inner_text().strip()
            check(want_text in line_text, f"M2 case {idx}: expected {want_text!r} in {line_text!r}")
            check(len(at_text) > 0, f"M2 case {idx}: missing local timestamp in {line_text!r}")
            print(f"M2 case {idx}: {want_text} ({at_text}) ok")

        # Check /workflow-proposals still loads cleanly
        page.goto(f"{base_url}/workflow-proposals", wait_until="domcontentloaded")
        check("Workflow proposals" in page.content() or "Proposals" in page.content(), "/workflow-proposals did not render")

    ctx.close()
    browser.close()

print("ok")
