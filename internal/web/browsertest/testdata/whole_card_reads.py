"""Recovery for a dropped review iframe in the whole-request browser test."""
from playwright.sync_api import TimeoutError

from browser_help import ERROR_PAGE, NETWORK_CHANGED, offline


class WholeCardReads:
    def __init__(self, context, origin):
        self.context = context
        self.review = origin + "/api/bots/mcp/resource?server=intelligence&uri=ui%3A%2F%2Fintelligence%2Freview"
        self.dropped = set()
        self.retried = False
        if context is not None:
            context.on("requestfailed", self.failed)

    def failed(self, request):
        if not request.is_navigation_request() or request.resource_type != "document":
            return
        self.dropped.discard(request.frame)
        if (request.method == "GET" and request.url == self.review and request.failure == NETWORK_CHANGED
                and self.context not in offline):
            self.dropped.add(request.frame)

    def wait(self, iframe, ready, timeout):
        try:
            ready.wait_for(timeout=timeout)
        except TimeoutError as err:
            if self.retried or not self.dropped or self.context in offline:
                raise
            elements = iframe.element_handles()
            if not elements:
                raise
            frame = elements[0].content_frame()
            if frame not in self.dropped or frame.is_detached() or frame.url != ERROR_PAGE:
                raise
            # One interruption can leave several sibling cards on Chromium's error page.
            # Retry only those document reads together. Frame.goto has no Page.goto retry.
            self.retried = True
            print(f"Retrying dropped review GET {self.review} {NETWORK_CHANGED}: {err}", flush=True)
            for card in list(self.dropped):
                if card.parent_frame == iframe.page.main_frame and not card.is_detached() and card.url == ERROR_PAGE:
                    card.goto(self.review, wait_until="domcontentloaded")
            ready.wait_for(timeout=timeout)
