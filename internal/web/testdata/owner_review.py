"""Mount the shared resource in a cookie-free, opaque MCP Apps sandbox."""
import json
import sys
import urllib.request
from playwright.sync_api import sync_playwright

base, key = sys.argv[1:3]


def rpc(method, params):
    payload = json.dumps(dict(jsonrpc="2.0", id=1, method=method, params=params)).encode()
    headers = {"Content-Type": "application/json", "Authorization": "Bearer " + key,
               "Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-06-18"}
    with urllib.request.urlopen(urllib.request.Request(base + "/mcp", payload, headers)) as response:
        return json.load(response)["result"]


mount = """
([doc, result]) => {
  const app = document.createElement('iframe');
  app.sandbox = 'allow-scripts allow-forms';
  app.style = 'width:100%;border:none';
  window.onmessage = async ({source, data: {id, method, params}}) => {
    if (source !== app.contentWindow) return;
    const send = data => source.postMessage({jsonrpc:'2.0', ...data}, '*');
    if (method === 'ui/initialize') send({id, result:{protocolVersion:'2026-01-26', hostContext:{theme:'light'}}});
    if (method === 'ui/notifications/initialized') send({method:'ui/notifications/tool-result', params:result});
    if (method === 'tools/call') send({id, result:await window.query(params)});
    if (method === 'ui/notifications/size-changed') app.style.height = params.height+'px';
  };
  app.srcdoc = doc;
  document.body.append(app);
}
"""


def check_rental_notice(panel):
    notice = panel.get_by_text("If the provider will not sell it now, it is ordered again by itself for 3 hours, within the same limits.", exact=True)
    notice.wait_for(state="visible")
    assert notice.evaluate("""el => {
        const approve = document.querySelector('[data-action="approve"]');
        return el.getBoundingClientRect().bottom <= approve.getBoundingClientRect().top;
    }""")


def check(browser, doc, kind, request_id, action, width):
    page = browser.new_page(viewport=dict(width=width, height=950))
    page.set_default_timeout(9000)
    page.expose_function("query", lambda params: rpc("tools/call", params))
    result = rpc("tools/call", {"name": "show_" + kind, "arguments": {"id": request_id}})
    assert "embedURL" not in result["structuredContent"]
    page.evaluate(mount, [doc, result])
    app = page.frame_locator("iframe")
    panel = app.frame_locator("iframe")
    button = panel.locator('[data-action="' + action + '"]')
    button.wait_for()
    assert panel.locator("body").evaluate("el => el.scrollWidth <= el.clientWidth")
    assert panel.locator('[type=password]').count() == 0
    if kind == "devbox":
        check_rental_notice(panel)
    if kind == "devbox" and action == "approve":
        cap = panel.locator("[name=cap]")
        cap.fill("6")
        assert not cap.evaluate("el => el.checkValidity()")
        cap.fill("1.25")
    with page.expect_response(lambda r: r.request.method == "POST" and "/embed/form/" in r.url) as response:
        button.click()
    assert response.value.status == 303
    button.wait_for(state="hidden")
    page.close()


with sync_playwright() as pw:
    browser = pw.chromium.launch()
    doc = rpc("resources/read", {"uri": "ui://intelligence/review"})["contents"][0]["text"]
    for kind, yes, no in zip(*[iter(sys.argv[3:])] * 3):
        for request_id, action, width in [(yes, "approve", 360), (no, "deny", 960)]:
            try:
                check(browser, doc, kind, request_id, action, width)
            except Exception as exc:
                # Driver errors can contain private frame URLs.
                sys.exit(f"{kind} {action} failed at line {exc.__traceback__.tb_next.tb_lineno} ({type(exc).__name__})")
    browser.close()
