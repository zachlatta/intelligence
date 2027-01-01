"""Headless Chromium test of Channels (/bots/channels), one part per run (TestChannelsBrowser).

Arguments and exit codes are bots_next_browser.py's, whose helpers it uses.
"""
import json
import sys

sys.dont_write_bytecode = True
import bots_next_browser as bots  # noqa: E402  (its base changes with each part a kept browser runs)
from bots_next_browser import OUT, PHONE, App, api, check, control, eventually, expect, main_thread, run, sql  # noqa: E402

CHANNELS = "/bots/channels"
SMALL = """() => [...document.querySelectorAll('#bots-next button, #bots-next a, #bots-next summary, #bots-next textarea, .topbar button')]
    .filter(e => e.checkVisibility({ visibilityProperty: true }) && !e.closest('.prose') && !e.closest('[inert]'))
    .map(e => [e.getAttribute('aria-label') || e.textContent.trim().slice(0, 40) || e.name, e.getBoundingClientRect()])
    .filter(([, r]) => r.width > 0 && (r.height < 43.5 || r.width < 36)).map(([n, r]) => `${n}: ${Math.round(r.width)}x${Math.round(r.height)}`)"""


def turn_of(slug):
    """A running chat turn of the bot, from which it may post."""
    api("POST", f"/api/bots/{slug}/messages", {"text": "You may restart the example feed."})
    return control("start", thread=main_thread(slug))


def seed():
    """Chief and Scout are let in and Helper is not, bots' wakes let go; one topic is open, one waits on the owner and one is resolved."""
    api("PUT", "/api/bots/helper", {"commsWakesEnabled": False})
    api("PUT", "/api/comms/settings", {"paused": False})
    late = api("POST", "/api/comms/topics", {"channel": "engineering", "topic": "The example feed is late", "text": "@chief why is it late? cc @_scout"})["topic"]["id"]
    chief = turn_of("chief")
    said = sql("SELECT max(id) FROM bot_messages WHERE body = 'You may restart the example feed.'")[0][0]
    control("comms", turn=chief, topic=late, text="The parser stopped at noon. @scout, can you **check** the source?",
            refs=json.dumps([{"kind": "owner_message", "id": str(said)}, {"kind": "owner_message", "id": "999999"}, {"kind": "page", "bot": "chief", "path": "pages/weekly-plan.md"}]))
    control("comms", turn=chief, channel="general", topic="Restart the feed", text="@owner may I restart it now?")
    done = api("POST", "/api/comms/topics", {"channel": "general", "topic": "Pick a lunch place", "text": "Somewhere near."})["topic"]["id"]
    api("POST", f"/api/comms/topics/{done}/resolve", {"decision": "The one by the park"})
    waits = sql("SELECT id::text FROM comms_topics WHERE status = 'waiting_owner'")[0][0]
    return {"late": late, "waits": waits, "done": done, "chief": chief}


def open_app(browser, path=CHANNELS, **ctx):
    app = App(browser, path, wait=False, calm=True, **ctx)
    expect(app.page.locator("[data-channels]")).to_be_attached()
    app.page.evaluate("window.samePage = true")
    return app


def shot(app, name):
    if OUT:
        app.still()
        app.page.screenshot(path=f"{OUT}/{name}.png")


def fits(app, where):
    wide = app.page.evaluate("document.documentElement.scrollWidth - innerWidth")
    check(wide <= 0, f"{where} is {wide}px too wide")


def desktop(browser):
    ids = seed()
    app = App(browser, "/bots", calm=True)
    page = app.page
    expect(page.locator("[data-view-count=channels]")).to_have_text("1")
    page.locator("[data-roster] [data-views]").get_by_role("link", name="Channels").click()
    rail, topics = page.locator("[data-rail]"), page.locator("[data-topics]")
    expect(rail).to_be_visible()
    expect(page.locator("[data-roster]")).to_be_hidden()
    expect(rail.get_by_role("link", name="Engineering, 1 open")).to_be_visible()
    expect(rail.get_by_role("link", name="General, 1 open, 1 waiting on you")).to_be_visible()
    # every channel's topics at first, the one that waits on the owner before the rest
    rows = topics.locator("li[data-topic]")
    expect(rows).to_have_count(2)
    expect(rows.first).to_contain_text("Restart the feed")
    expect(rows.first.locator("[data-status=waiting_owner]")).to_be_visible()
    late = topics.locator(f"[data-topic='{ids['late']}']")
    expect(late).to_contain_text("1/12")
    expect(late.locator("[data-topic-preview]")).to_contain_text("Chief: The parser stopped")
    check(late.locator("[data-faces]").get_attribute("data-faces") == "chief", "the bots that posted")
    shot(app, "desktop-topics")
    topics.locator("[data-filter=waiting_owner]").click()
    expect(rows).to_have_count(1)
    topics.locator("[data-filter=resolved]").click()
    expect(rows).to_have_count(1)
    expect(rows.first).to_contain_text("Pick a lunch place")
    topics.locator("[data-filter=open]").click()
    late.locator("a").click()
    thread = page.locator(f"[data-thread='{ids['late']}']")
    expect(thread.locator("[data-sender=chief]")).to_contain_text("The parser stopped at noon.")
    # all three panes, side by side
    boxes = [x.bounding_box() for x in [rail, topics, thread]]
    check(all(a["x"] + a["width"] <= b["x"] + 1 for a, b in zip(boxes, boxes[1:])) and boxes[2]["width"] > 500, f"the panes: {boxes}")
    expect(thread.locator("[data-sender=chief] .mention")).to_have_text("@scout")
    expect(thread.locator("[data-sender=owner] .mention-silent")).to_have_text("@_scout")
    # what the owner said is the message itself; what cannot be found says so
    expect(thread.locator("[data-ref-body]")).to_have_text("“You may restart the example feed.”")
    expect(thread.locator("[data-ref=unverified]")).to_contain_text("Not verified")
    fits(app, "a topic")
    shot(app, "desktop-topic")
    thread.locator("[data-ref=verified] a").filter(has_text="Page").click()
    expect(page.locator("[data-reader=weekly-plan]")).to_be_visible()
    expect(page.locator("[data-channels]")).to_have_count(0)
    page.go_back()
    expect(thread.locator("[data-sender=chief]")).to_be_visible()
    check(page.title().startswith("Channels"), page.title())
    app.done()
    # and its address opens it
    app = open_app(browser, f"{CHANNELS}/engineering/{ids['late']}")
    expect(app.page.locator("[data-thread] h2")).to_have_text("The example feed is late")
    app.done()


def middle(browser):
    """Between a phone and a wide screen the topic takes the list's place beside the channels."""
    ids = seed()
    app = open_app(browser, f"{CHANNELS}/engineering", viewport={"width": 820, "height": 1100})
    page = app.page
    page.locator(f"[data-topic='{ids['late']}'] a").click()
    expect(page.locator("[data-thread]")).to_be_visible()
    expect(page.locator("[data-rail]")).to_be_visible()
    expect(page.locator("[data-topics]")).to_be_hidden()
    fits(app, "a tablet's topic")
    shot(app, "tablet-topic")
    page.get_by_role("button", name="Back to topics").click()
    expect(page.locator("[data-topics]")).to_be_visible()
    app.done()


def phone(browser):
    """At 390 px: channels, then a channel's topics, then a topic, each the whole screen, and back."""
    ids = seed()
    app = App(browser, "/bots", viewport={"width": 390, "height": 844}, is_mobile=True, has_touch=True, device_scale_factor=2, calm=True)
    page = app.page
    page.locator("[data-roster] [data-views]").get_by_role("link", name="Channels").tap()
    rail, topics, thread = page.locator("[data-rail]"), page.locator("[data-topics]"), page.locator("[data-thread]")
    look = lambda what: (check(not page.evaluate(SMALL), f"small targets in {what}: {page.evaluate(SMALL)}"), fits(app, what))
    expect(rail.locator("[data-switch=pause]")).to_be_visible()
    expect(rail.get_by_role("link", name="Engineering, 1 open")).to_be_visible()
    expect(topics).to_be_hidden()
    look("the channels")
    shot(app, "phone-channels")
    rail.get_by_role("link", name="Engineering, 1 open").tap()
    expect(topics.locator("li[data-topic]")).to_have_count(1)
    expect(rail).to_be_hidden()
    look("the topics")
    shot(app, "phone-topics")
    topics.locator(f"[data-topic='{ids['late']}'] a").tap()
    expect(thread.locator("[data-sender=chief]")).to_be_visible()
    expect(topics).to_be_hidden()
    look("a topic")
    shot(app, "phone-topic")
    box = thread.locator("textarea")
    box.tap()
    box.type("Thanks @sc")
    page.locator("[data-mention=scout]").tap()
    check(box.input_value() == "Thanks @scout ", f"picked: {box.input_value()!r}")
    box.type("go on")
    page.keyboard.press("Enter")  # on a phone Enter is a new line, as in a chat
    check(box.input_value() == "Thanks @scout go on\n", f"Enter sent it: {box.input_value()!r}")
    thread.get_by_role("button", name="Send").tap()
    expect(thread.locator("[data-sender=owner]").last).to_contain_text("Thanks @scout go on")
    expect(box).to_have_value("")
    thread.get_by_role("button", name="Back to topics").tap()
    expect(topics).to_be_visible()
    topics.get_by_role("button", name="Back to Channels").tap()
    expect(rail).to_be_visible()
    page.go_back()
    expect(page.locator("[data-roster]")).to_be_visible()
    app.done()


def live(browser):
    """What bots do in a topic shows as it happens, without a page load, also after the connection was gone."""
    ids = seed()
    app = open_app(browser, f"{CHANNELS}/engineering/{ids['late']}")
    page = app.page
    thread = page.locator("[data-thread]")
    expect(thread.locator("[data-sender=chief]")).to_have_count(1)
    expect(thread.locator("[data-at-work]")).to_contain_text("will answer once free")
    hidden = sql(f"SELECT th.id::text FROM bot_threads th JOIN bots b ON b.id = th.bot_id WHERE b.slug = 'scout' AND th.topic_id = '{ids['late']}'")[0][0]
    work = control("start", thread=hidden)
    expect(thread.locator("[data-at-work]")).to_contain_text("Scout is working on it")
    app.mark(thread.locator("[data-sender=chief]"))
    control("comms", turn=work, topic=ids["late"], text="The source is **fine**. " + "It answers in time. " * 60)
    said = thread.locator("article[data-sender=scout]")
    expect(said).to_contain_text("The source is fine.")
    check(app.marked(thread.locator("[data-sender=chief]")), "an older message was drawn again")
    end = "() => { const e = document.querySelector('[data-thread-scroll]'); return Math.abs(e.scrollHeight - e.scrollTop - e.clientHeight) < 4; }"
    eventually(lambda: page.evaluate(end), "the newest message in view")
    # read once it is on the screen
    eventually(lambda: sql(f"SELECT unread_count FROM comms_topic_status WHERE id = '{ids['late']}'")[0][0] in (0, "0"), "read")
    control("finish", turn=work, status="succeeded")
    expect(thread.locator("[data-at-work]")).to_have_text("Chief will answer once free")  # the owner asked it
    # a topic elsewhere moves the list too
    control("comms", turn=ids["chief"], channel="engineering", topic="Another thing", text="News.")
    expect(page.locator("[data-topics] li[data-topic]").filter(has_text="Another thing")).to_be_visible()
    # nothing of it reached the bots' chats
    check(sql("SELECT count(*) FROM bot_messages WHERE body LIKE 'The source is%'")[0][0] in (0, "0"), "a topic's words are in a chat")
    control("down")
    api_down = page.evaluate("fetch('/api/health').then(() => false, () => true)")
    check(api_down, "the connection is not down")
    control("up")
    control("comms", turn=ids["chief"], topic=ids["late"], text="Back again.")
    expect(thread.locator("article").last).to_contain_text("Back again.", timeout=20000)
    app.done()


def acts(browser):
    """What the owner does: replies, reacts, resolves and reopens, starts a topic and a channel."""
    ids = seed()
    app = open_app(browser, f"{CHANNELS}/engineering/{ids['late']}")
    page = app.page
    thread = page.locator("[data-thread]")
    chief = thread.locator("article[data-sender=chief]")
    before = sql("SELECT count(*) FROM bot_turns")[0][0]
    chief.locator("[data-add-reaction]").click()
    chief.locator("[data-react='✅']").click()
    expect(chief.locator("[data-reaction='✅']")).to_have_text("✅ 1")
    expect(chief.locator("[data-reaction='✅']")).to_have_attribute("aria-pressed", "true")
    control("sql", q="INSERT INTO comms_reactions (account_id, message_id, actor_type, actor_bot_id, emoji) SELECT m.account_id, m.id, 'bot', b.id, '✅' FROM comms_messages m, bots b WHERE b.slug = 'scout' AND m.body LIKE 'The parser%'")
    control("wake", thread=main_thread("scout"))
    expect(chief.locator("[data-reaction='✅']")).to_have_text("✅ 2")
    chief.locator("[data-reaction='✅']").click()
    expect(chief.locator("[data-reaction='✅']")).to_have_text("✅ 1")
    check(sql("SELECT count(*) FROM bot_turns")[0][0] == before, "a reaction woke a bot")

    # a reply wakes the bot it names; one that is not let in is said not to have been woken
    box = thread.locator("textarea")
    box.fill("@helper and @nobody, look too")
    box.press("Enter")
    expect(thread.locator("article[data-sender=owner]").last).to_contain_text("look too")
    expect(page.locator("[data-toast]")).to_contain_text("@helper was not woken")
    expect(thread.locator("[data-sender=system]").last).to_contain_text("@helper")
    box.fill("Unsent words")
    # and its words stay when they could not be sent
    control("down")
    box.press("Enter")
    expect(page.locator("[data-toast]")).to_contain_text("No connection")
    expect(box).to_have_value("Unsent words")
    control("up")
    box.press("Enter")
    expect(thread.locator("article[data-sender=owner]").last).to_contain_text("Unsent words", timeout=20000)
    expect(box).to_have_value("")

    thread.locator("[data-resolve]").click()
    expect(thread.locator("[data-decision]")).to_contain_text("Resolved.")
    expect(thread.locator("[data-resolve]")).to_have_text("Reopen")
    expect(page.locator(f"[data-topics] [data-topic='{ids['late']}']")).to_have_count(0)
    check(sql(f"SELECT status FROM comms_topics WHERE id = '{ids['late']}'")[0][0] == "resolved", "it is not resolved")
    thread.locator("[data-resolve]").click()
    expect(thread.locator("[data-resolve]")).to_contain_text("Resolve")
    expect(page.locator(f"[data-topics] [data-topic='{ids['late']}']")).to_have_count(1)

    page.locator("[data-add-channel]").click()
    page.get_by_role("dialog").get_by_label("Name").fill("Garden Plans")
    page.get_by_role("dialog").get_by_role("button", name="Create channel").click()
    expect(page.locator("[data-rail]").get_by_role("link", name="Garden Plans, 0 open")).to_have_attribute("aria-current", "page")
    page.locator("[data-new-topic]").click()
    form = page.get_by_role("dialog")
    check(form.locator("select").input_value() == "garden-plans", "the channel one is in is picked")
    form.get_by_label("Title").fill("Beans")
    form.locator("textarea").type("@sco")
    expect(form.locator("[data-mention=scout]")).to_be_visible()
    shot(app, "desktop-new-topic")
    page.keyboard.press("Tab")
    form.locator("textarea").type("when do they go in?")
    form.get_by_role("button", name="Post").click()
    expect(page.locator("[data-thread] h2")).to_have_text("Beans")
    expect(page.locator("[data-thread] article")).to_contain_text("@scout when do they go in?")
    expect(page.locator("[data-thread] [data-at-work]")).to_contain_text("Scout")
    app.done()


def switches(browser):
    """Pause, each bot's own switch, here and in its settings: the server keeps them, and other pages follow."""
    app = open_app(browser)
    other = open_app(browser)
    page = app.page
    pause = page.locator("[data-switch=pause]")
    on = lambda name: sql(f"SELECT comms_wakes_enabled FROM bots WHERE slug = '{name}'")[0][0] in (True, "true", "t")
    # it lands paused, with every bot let in
    expect(pause).to_have_attribute("aria-checked", "true")
    expect(page.locator("[data-let-in] summary")).to_contain_text("Bots let in (3 of 3)")
    pause.click()
    expect(pause).to_have_attribute("aria-checked", "false")
    expect(other.page.locator("[data-switch=pause]")).to_have_attribute("aria-checked", "false")
    pause.click()
    expect(other.page.locator("[data-switch=pause]")).to_have_attribute("aria-checked", "true")
    page.locator("[data-let-in] summary").click()
    page.locator("[data-switch=scout]").click()
    expect(page.locator("[data-switch=scout]")).to_have_attribute("aria-checked", "false")
    expect(page.locator("[data-let-in] summary")).to_contain_text("Bots let in (2 of 3)")
    check(not on("scout") and on("chief"), "the server kept another switch")
    shot(app, "desktop-switches")
    other.done()
    app.done()
    app = App(browser, "/bots/scout#settings", calm=True)
    form = app.page.get_by_role("form", name="Bot settings")
    box = form.locator("input[name=commsWakes]")
    expect(box).not_to_be_checked()
    box.check()
    form.get_by_role("button", name="Save settings").click()
    eventually(lambda: on("scout"), "its settings turned it on")
    app.done()


def needs(browser):
    """A topic that waits is one row of Needs you, which opens it; the owner's answer takes it away."""
    ids = seed()
    app = App(browser, "/bots", calm=True)
    page = app.page
    row = page.locator("[data-need=topic]")
    expect(row).to_have_count(1)
    expect(row).to_contain_text("Restart the feed")
    control("comms", turn=ids["chief"], topic=ids["waits"], text="@owner still waiting.")
    expect(row).to_contain_text("still waiting")
    expect(row).to_contain_text("may I restart it now?")  # both questions, each whole
    expect(row).to_have_count(1)
    page.locator("[data-roster] [data-views]").get_by_role("link", name="Needs you").click()
    expect(page.locator("li[data-bot]")).to_have_count(0)
    expect(row).to_be_visible()
    check(page.url.endswith("/bots?needs=1"), page.url)
    shot(app, "desktop-needs")
    app.rested()
    row.get_by_role("link", name="Open: ").click()
    thread = page.locator("[data-thread]")
    expect(thread.locator("h2")).to_have_text("Restart the feed")
    thread.locator("textarea").fill("Yes, go on.")
    thread.locator("textarea").press("Enter")
    expect(thread.locator("[data-status=open]")).to_be_visible()
    expect(page.locator("[data-view-count=channels]")).to_have_count(0)
    app.done()


def posts(browser):
    """What a topic's turn brings to the main chat links to the topic, and the owner's reply goes there; what it asks them to decide there is one row of Needs you."""
    ids = seed()
    api("PUT", "/api/bots/scout", {"ownerMain": True})
    hidden = sql(f"SELECT th.id::text FROM bot_threads th JOIN bots b ON b.id = th.bot_id WHERE b.slug = 'scout' AND th.topic_id = '{ids['late']}'")
    if not hidden:
        api("POST", f"/api/comms/topics/{ids['late']}/messages", {"text": "@scout look too"})
        hidden = sql(f"SELECT th.id::text FROM bot_threads th JOIN bots b ON b.id = th.bot_id WHERE b.slug = 'scout' AND th.topic_id = '{ids['late']}'")
    notify = lambda turn, **n: control("host", turn=turn, path="notify", body=json.dumps(n))
    turn = control("start", thread=hidden[0][0])
    notify(turn, title="The source goes away tonight", body="It moves to example.com at 20:00.", reason="urgent")
    control("finish", turn=turn, status="succeeded")
    app = App(browser, "/bots/scout", calm=True)
    page = app.page
    post = app.chat.locator("[data-post=urgent]")
    expect(post).to_contain_text("The source goes away tonight")
    app.card_settled()
    shot(app, "desktop-topic-post")
    post.get_by_role("button", name="Reply").click()
    box = app.chat.locator("textarea").first
    box.fill("Move it now, please")
    box.press("Enter")
    eventually(lambda: sql(f"SELECT count(*) FROM comms_messages WHERE topic_id = '{ids['late']}' AND sender_type = 'owner' AND body = 'Move it now, please'")[0][0] in (1, "1"), "the reply is in the topic")
    post.get_by_role("link", name="See the topic").click()
    thread = page.locator(f"[data-thread='{ids['late']}']")
    expect(thread.locator("[data-sender=owner]").last).to_contain_text("Move it now, please")
    expect(thread.locator("[data-at-work]")).to_contain_text("Chief, Scout will answer once free")
    turn = control("start", thread=hidden[0][0])
    notify(turn, title="Keep the old copy?", body="It costs $2 a month. I would not.", reason="decision", new=True, kind="money")
    control("finish", turn=turn, status="succeeded")
    expect(thread.locator("[data-status=waiting_owner]")).to_be_visible()
    expect(thread.locator("[data-sender=scout]").last).to_contain_text("Keep the old copy?")
    app.done()
    app = App(browser, "/bots?needs=1", wait=False, calm=True)
    expect(app.page.locator("[data-need]").filter(has_text="Keep the old copy?")).to_have_count(1)
    expect(app.page.locator("[data-need=decision]").filter(has_text="Keep the old copy?")).to_have_count(1)  # its record's row, not the topic's too
    app.done()


def cards(browser):
    """An approval card that a topic's turn opened shows in the topic, and is loaded once."""
    ids = seed()
    run = sql("SELECT id FROM workflow_runs WHERE title='Deploy release'")[0][0]
    control("sql", q=f"UPDATE workflow_runs SET orchestrator_id='example-agent' WHERE id='{run}'")
    control("sql", q=f"""WITH t AS (UPDATE bot_turns SET status = 'running', host = 'host-1', agent_id = 'bot-agent-9', started_at = now() WHERE topic_id = '{ids['late']}' AND status = 'queued'
            AND bot_id = (SELECT id FROM bots WHERE slug = 'scout') RETURNING *),
        m AS (INSERT INTO comms_messages (account_id, topic_id, sender_type, sender_bot_id, turn_id, body) SELECT account_id, topic_id, 'bot', bot_id, id, 'Please review this.' FROM t)
        INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, turn_id, server, resource_uri, tool_name, tool_result)
        SELECT t.account_id, t.bot_id, t.thread_id, t.id, i.server, i.resource_uri, i.tool_name, i.tool_result FROM t, bot_mcp_app_invocations i
        UNION ALL SELECT account_id, bot_id, thread_id, id, 'intelligence', 'ui://intelligence/review', 'show_signoff',
            jsonb_build_object('id','{run}','signoffURL','/workflow-runs/{run}') FROM t""")
    app = open_app(browser, f"{CHANNELS}/engineering/{ids['late']}")
    frame = app.page.locator("article[data-sender=scout] iframe").first
    expect(frame).to_be_visible()
    # its panel is where a chat's is: in a card in this page, and nothing between
    panel = frame.content_frame.locator("iframe.embed-frame").content_frame
    expect(panel.locator("button[type=submit]:enabled").first).to_be_visible()
    check(panel.locator("#embed").evaluate("() => [...location.ancestorOrigins]") == ["null", bots.base], "a topic's panel is somewhere else")
    app.mark(frame)
    control("comms", turn=ids["chief"], topic=ids["late"], text="More news.")
    expect(app.page.locator("[data-thread]")).to_contain_text("More news.")
    check(app.marked(app.page.locator("article[data-sender=scout] iframe").first), "the card was loaded again")
    # The panel loads when its buttons are near the visible part of the topic.
    signoff = app.page.locator('article[data-sender=scout] iframe[title="show_signoff"]')
    signoff.scroll_into_view_if_needed()
    review = signoff.content_frame
    panel = review.frame_locator("iframe.embed-frame")
    approve = panel.locator("[data-action=approve]")
    expect(approve).to_be_enabled()
    expect(panel.locator('[name="password"]')).to_have_count(0)
    expect(review.locator(".embed-slot.settling")).to_have_count(0)
    check(sql(f"SELECT count(*)::int FROM audit WHERE action='request.password_try' AND run_id='{run}'")[0][0] == 0, "pending sign-off")
    approve.click()
    expect(review.locator(".decided-line")).to_contain_text("Signed off")
    check(sql(f"SELECT kind FROM workflow_run_events WHERE run_id='{run}' AND caller->>'via'='bots_chat' ORDER BY id")
          == [["reply"], ["signoff_approved"]], "channel sign-off recorded")
    app.done()


def contrast(browser):
    """Every text and border of Channels is as plain to see as TestBotsContrast wants of the rest."""
    ids = seed()
    for scheme in ["dark", "light"]:
        for screen in [{}, PHONE]:
            for path in ["", f"/engineering/{ids['late']}", f"/general/{ids['waits']}", f"/general/{ids['done']}"]:
                app = open_app(browser, CHANNELS + path, color_scheme=scheme, **screen)
                expect(app.page.locator("[data-thread] article" if path else "[data-rail] ul a:visible").first).to_be_visible()
                got = app.measure()
                low = [t for t in got["text"] if t[0] < (15 if t[4] and "@" not in t[3] else 4.5)] + [["border", *b] for b in got["borders"] if b[0] < 3]
                check(len(got["text"]) > 5 and not low, f"{scheme} {screen and 'phone'} {path}: too little contrast: {low[:12]} of {len(got['text'])}")
                app.done()


if __name__ == "__main__":
    run(globals())
