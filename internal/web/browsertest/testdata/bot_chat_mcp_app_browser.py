"""Headless Chromium E2E test of inline MCP App approval inside Bot Chat (/bots/{slug}).

Verifies both:
1. Same-origin /bots/chief (127.0.0.1 -> 127.0.0.1): inline MCP App review card for a pending
   agent token request mounts via /api/bots/mcp/resource, renders the nested /embed/agent-tokens
   panel, and clicking Approve succeeds (303/200, zero 403 cross-site request refused).
2. Cross-origin host /bots/chief (localhost -> 127.0.0.1 PUBLIC_URL): reproduces the exact
   production header combination (Sec-Fetch-Site: cross-site + Origin: null) when
   clicking Approve inside the nested /embed/agent-tokens panel on /bots/chief, verifying it
   succeeds with zero 403 responses.
Exit 77 skips when Playwright/Chromium is unavailable.
"""
import glob, time
from urllib.parse import urlsplit
import json
import sys
import urllib.request
from pathlib import Path

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base_ip, base_host, username, password = sys.argv[1:5]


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
        print("FAIL:", msg)
        sys.exit(1)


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


def run_approval_on_bots_page(browser, page_origin, bot_slug):
    ctx = browser.new_context(viewport={"width": 1100, "height": 900})
    name, value = login_cookie(page_origin)
    ctx.add_cookies([{"name": name, "value": value, "url": page_origin}])
    page = ctx.new_page()

    if bot_slug.endswith("cross"):
        # Hold the panel back, then finish laying out advice during the press.
        def delayed(route):
            time.sleep(0.35)
            route.continue_()
        page.route("**/embed/agent-tokens/**", delayed)
        page.add_init_script("""
          addEventListener("message", e => {
            if (e.data?.type?.startsWith("intelligence:embed-")) console.log("probe panel",e.data.type,e.origin,window.origin,e.source===document.querySelector(".embed-frame")?.contentWindow);
          });
          addEventListener("pointerdown", e => {
            if(e.target.closest("button[data-action=approve]")) parent.postMessage("test-advice-ready", "*")
          }, true)
          addEventListener("message", e => {
            if(e.data!=="test-advice-ready" || e.source!==document.querySelector(".embed-frame")?.contentWindow)return;
            const panel = document.querySelector(".embed-frame");
            const before = panel.getBoundingClientRect();
            setTimeout(()=>{
              const advice=document.querySelector(".card-advice");
              if (!advice) return;
              advice.textContent="Advice: read the access requested before you decide. ".repeat(5);
              const after = panel.getBoundingClientRect();
              console.log("probe redraw",before.top,after.top,
                before.top === after.top && before.left === after.left ? "steady" : "moved");
            }, 25);
          })
        """)
    page.on("request",lambda r: print("request",r.method,urlsplit(r.url).path) if "/embed/" in r.url else None)
    page_errors = []
    console_msgs = []
    forbidden = []
    form_statuses = []
    page.on("pageerror", lambda e: page_errors.append(str(e)))
    page.on("console", lambda m: console_msgs.append(f"{m.type}: {m.text}"))

    def on_response(resp):
        if "/embed/" in resp.url:
            form_statuses.append((resp.status, resp.request.method, urlsplit(resp.url).path))
            if resp.status == 403:
                forbidden.append((resp.status, urlsplit(resp.url).path))

    page.on("response", on_response)

    page.goto(f"{page_origin}/bots/{bot_slug}", wait_until="domcontentloaded")
    card = page.frame_locator("[data-chat] iframe.mcp-app-frame").first
    card.locator(".card-summary").first.wait_for(timeout=15000)

    inner = card.frame_locator("iframe.embed-frame")
    approve_btn = inner.get_by_role("button", name="Approve")
    try:
        approve_btn.wait_for(timeout=15000)
    except Exception:
        print("panel load", form_statuses, page_errors, console_msgs[-10:])
        print("panel visibility", card.locator("iframe.embed-frame").evaluate("f=>[f.className,f.clientHeight,getComputedStyle(f).visibility]"))
        raise
    page.on("console", lambda m: print(m.text) if m.text.startswith("probe ") else None)
    approve_btn.evaluate("""b=>{
      for(const type of ["pointerdown","pointerup","click","submit"]){
        document.addEventListener(type,e=>console.log("probe "+type+" "+e.target.tagName+" disabled="+b.disabled+" y="+b.getBoundingClientRect().y),true)
      }
      new MutationObserver(()=>console.log("probe disabled="+b.disabled)).observe(b,{attributes:true,attributeFilter:["disabled"]})
    }""")
    print("before", approve_btn.bounding_box(), "disabled", approve_btn.is_disabled())
    approve_btn.click(delay=180)
    if approve_btn.count():
        try:
            print("after",approve_btn.bounding_box(timeout=300),"disabled",approve_btn.is_disabled(timeout=300))
        except Exception:
            print("after: panel navigated")
    else:
        print("after: panel closed")

    try:
        card.locator(".decided-line").get_by_text("Approved").first.wait_for(timeout=10000)
    except Exception:
        print("DIAG form_statuses:", form_statuses)
        print("DIAG console count:", len(console_msgs))
        print("DIAG page_errors:", page_errors)
        print("DIAG card text:", card.locator("#app").inner_text())
        try:
            print("DIAG inner text:", inner.locator("body").inner_text())
        except Exception as e:
            print("DIAG inner text err:", e)
        raise
    print("answers",form_statuses)
    if bot_slug.endswith("cross"):
        check(any("probe redraw" in m and m.endswith("steady") for m in console_msgs), "the forced redraw must leave the panel in place")
    check(len(forbidden) == 0, f"got 403 on /embed/form/: {forbidden}")
    submits = [s for s, method, path in form_statuses if method == "POST" and "/embed/form/" in path]
    check(submits == [303], f"expected a single redirect from the decision, got {form_statuses}")
    check(len(page_errors) == 0, f"page errors: {page_errors}")
    ctx.close()


with sync_playwright() as p:
    exe = cached_chromium()
    try:
        browser = p.chromium.launch(executable_path=exe) if exe else p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    run_approval_on_bots_page(browser, base_ip, "chief-same")
    run_approval_on_bots_page(browser, base_host, "chief-cross")
    browser.close()

print("ok")
