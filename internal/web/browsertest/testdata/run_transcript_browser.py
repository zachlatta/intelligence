"""Headless browser check of a V2 run's agents on its page (TestRunTranscriptBrowser).

Arguments: base URL, cookie name, cookie value, desktop or phone, the directory whose files tell the test
what to do next, the screenshots' directory, the live run, the run that ended before its host sent
transcripts, and the live run's orchestrator, builder and reviewer. Exit 77 skips. All data is synthetic.
"""
import os
import sys
from urllib.parse import urlparse

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, cookie_name, cookie_val, view, asks, shots, live, before, orch, builder, reviewer = sys.argv[1:12]
os.makedirs(shots, exist_ok=True)
phone = view == "phone"


def check(ok, msg):
    if not ok:
        print("FAIL:", msg)
        sys.exit(1)


def ask(what):
    open(os.path.join(asks, what), "w").close()


with sync_playwright() as p:
    try:
        browser = p.chromium.launch(headless=True)
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    ctx = browser.new_context(viewport={"width": 390, "height": 844} if phone else {"width": 1280, "height": 900},
                              device_scale_factor=2, has_touch=phone, is_mobile=phone, color_scheme="light")
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": urlparse(base).hostname, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    agent = lambda id: f"/hosts/host-1/agents/{id}"
    log = page.locator("#chat-log")
    tab = lambda id: page.locator(f'.agent-tab[data-agent="{id}"]')
    transcript = page.locator("#open-transcript")

    def words(text):
        log.get_by_text(text).first.wait_for(state="attached", timeout=10000)

    page.goto(f"{base}/workflow-runs/{live}")
    words("Now the retry loop.")
    words("go test ./internal/payments/")
    check(page.locator("#transcript-note").is_hidden(), "a note where nothing is missing")

    # New words and tool calls arrive without a reload.
    page.evaluate("window.sameLoad = true")
    ask("speak")
    words("Every payment test passes.")
    words("go test ./internal/payments/ -count=1")
    check(page.evaluate("window.sameLoad === true"), "the page was loaded again")

    # A tab shows its agent alone, and the link follows it.
    check(transcript.get_attribute("href") == agent(orch), "the link is not the orchestrator's")
    tab(reviewer).click()
    check(log.locator(f'.ci-block[data-agent="{builder}"]:visible').count() == 0, "the builder shows in the reviewer's tab")
    log.locator(".ci-block:visible").get_by_text("No blocking findings.").first.wait_for()
    check(transcript.get_attribute("href") == agent(reviewer), "the link does not follow the tab")
    tab("").click()
    page.evaluate("window.scrollTo(0, 0)")
    page.screenshot(path=os.path.join(shots, f"demo-{view}.png"))

    # The Agents card and the gate's reviewer lead to the agents' own pages.
    check(page.locator(f'#run-agents a[href="{agent(builder)}"]').count() == 1, "the Agents card lacks the builder")
    check(page.locator(f'#gate-verdicts a[href="{agent(reviewer)}"]').count() == 1, "the gate has no link to its reviewer")
    check(page.evaluate("document.documentElement.scrollWidth <= document.documentElement.clientWidth"), "the page is wider than the screen")
    transcript.click()
    page.wait_for_url(f"**{agent(orch)}")
    page.get_by_text("A builder makes the change.").first.wait_for()
    check("own container" in page.locator("body").inner_text(), "the agent's page does not say where it works")
    check(page.locator("#chat").count() == 0, "the agent's page offers to write to it")

    # The run ends while the page is open, and its words stay, also after a reload.
    page.goto(f"{base}/workflow-runs/{live}")
    words("Every payment test passes.")
    ask("end")
    words("These are my last words.")
    page.wait_for_function("document.querySelector('#stream-status')?.textContent === 'Run finished'", timeout=20000)
    page.reload()
    words("These are my last words.")
    words("Every payment test passes.")
    check(transcript.get_attribute("href") == agent(orch), "the ended run has no link to its transcript")

    # A run with nothing saved says so, and links to no agent.
    page.goto(f"{base}/workflow-runs/{before}")
    note = page.locator("#transcript-note")
    note.wait_for(state="visible")
    page.wait_for_function("document.querySelector('#stream-status')?.textContent === 'Run finished'", timeout=20000)
    check("this run ended before host-1 sent Intelligence the messages of agents in containers" in note.inner_text(), note.inner_text())
    check(page.get_by_text("first words").is_hidden(), "it still waits for the agents' first words")
    check(transcript.is_hidden() and page.locator('a[href*="/agents/"]').count() == 0, "a link to an agent the server does not know")
    page.evaluate("window.scrollTo(0, 0)")
    page.screenshot(path=os.path.join(shots, f"demo-{view}-nothing-saved.png"))
    check(not errors, f"page errors: {errors}")
    browser.close()
print(f"{view}: ok")
