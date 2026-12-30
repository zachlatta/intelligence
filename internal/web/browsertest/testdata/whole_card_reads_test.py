"""Exercise the whole-card readiness wait without a browser or network."""
import io
import sys
import unittest
from contextlib import redirect_stdout
from unittest.mock import Mock

from playwright.sync_api import Error, TimeoutError

sys.dont_write_bytecode = True
from browser_help import ERROR_PAGE, NETWORK_CHANGED, offline
from whole_card_reads import WholeCardReads

ORIGIN = "https://example.test"
REVIEW = ORIGIN + "/api/bots/mcp/resource?server=intelligence&uri=ui%3A%2F%2Fintelligence%2Freview"


class WholeCardReadsTest(unittest.TestCase):
    def setUp(self):
        self.ctx = Mock()
        self.events = {}
        self.ctx.on.side_effect = self.events.__setitem__
        self.reads = WholeCardReads(self.ctx, ORIGIN)
        self.frame = Mock(url=ERROR_PAGE)
        self.frame.parent_frame = self.frame.page.main_frame
        self.frame.is_detached.return_value = False
        self.iframe = Mock(page=self.frame.page)
        element = Mock()
        element.content_frame.return_value = self.frame
        self.iframe.element_handles.return_value = [element]
        self.ready = Mock()
        self.output = io.StringIO()

    def drop(self, url=REVIEW, method="GET", failure=NETWORK_CHANGED, frame=None, kind="document", navigation=True):
        request = Mock(method=method, url=url, failure=failure, frame=frame or self.frame, resource_type=kind)
        request.is_navigation_request.return_value = navigation
        self.events["requestfailed"](request)

    def wait(self):
        with redirect_stdout(self.output):
            self.reads.wait(self.iframe, self.ready, timeout=15000)

    def check_attempts(self, expected):
        # The page started the first read. Only additional reads go through Frame.goto.
        attempts = 1 + self.frame.goto.call_count
        self.assertEqual(attempts, expected)
        if expected == 2:
            self.frame.goto.assert_called_once_with(REVIEW, wait_until="domcontentloaded")
            self.assertIn(f"GET {REVIEW} {NETWORK_CHANGED}", self.output.getvalue())
            self.assertIn("first wait", self.output.getvalue())
        else:
            self.assertEqual(self.output.getvalue(), "")
        print(f"{self._testMethodName}: attempts={attempts}", self.output.getvalue().strip())

    def test_recovery_once_for_siblings(self):
        self.drop()
        sibling = Mock(url=ERROR_PAGE, page=self.frame.page, parent_frame=self.frame.parent_frame)
        sibling.is_detached.return_value = False
        self.drop(frame=sibling)
        nested = Mock(url=ERROR_PAGE, page=self.frame.page, parent_frame=self.frame)
        nested.is_detached.return_value = False
        self.drop(frame=nested)
        self.ready.wait_for.side_effect = [TimeoutError("first wait"), None, TimeoutError("another wait")]
        self.wait()
        self.assertEqual(self.ready.wait_for.call_count, 2)
        self.check_attempts(2)
        sibling.goto.assert_called_once_with(REVIEW, wait_until="domcontentloaded")
        nested.goto.assert_not_called()
        self.drop()
        with self.assertRaisesRegex(TimeoutError, "another wait"):
            self.wait()
        self.assertEqual(self.frame.goto.call_count, 1)

    def test_repeated_drop_stays_red(self):
        self.drop()
        self.ready.wait_for.side_effect = TimeoutError("first wait")
        second = Error(f"Frame.goto: {NETWORK_CHANGED}")
        self.frame.goto.side_effect = second
        with self.assertRaises(Error) as raised:
            self.wait()
        self.assertIs(raised.exception, second)
        self.check_attempts(2)

    def no_retry(self, error):
        self.ready.wait_for.side_effect = error
        with self.assertRaises(type(error)) as raised:
            self.wait()
        self.assertIs(raised.exception, error)
        self.ready.wait_for.assert_called_once_with(timeout=15000)
        self.check_attempts(1)

    def test_assertion(self):
        self.no_retry(AssertionError("wrong prompt"))

    def test_assertion_with_incidental_request_failure(self):
        self.drop()
        self.no_retry(AssertionError(f"wrong text\nrequestfailed GET {REVIEW} {NETWORK_CHANGED}"))

    def test_unrelated_error(self):
        self.drop()
        self.no_retry(Error("page closed"))

    def test_timeout(self):
        self.no_retry(TimeoutError("slow card"))

    def test_another_frame(self):
        self.drop(frame=Mock(url=ERROR_PAGE))
        self.no_retry(TimeoutError("slow card"))

    def test_loaded_document(self):
        self.drop()
        self.frame.url = REVIEW
        self.no_retry(TimeoutError("missing content"))

    def test_new_failure_replaces_drop(self):
        self.drop()
        self.drop(failure="net::ERR_FAILED")
        self.no_retry(TimeoutError("other failure"))

    def test_offline(self):
        offline.add(self.ctx)
        try:
            self.drop()
        finally:
            offline.discard(self.ctx)
        self.no_retry(TimeoutError("offline"))

    def test_other_requests(self):
        for change in [
            dict(navigation=False), dict(kind="fetch"),
            dict(method="POST"), dict(failure="net::ERR_FAILED"), dict(failure=NETWORK_CHANGED + "_OTHER"),
            dict(url=REVIEW.replace("resource?", "resources?")), dict(url=REVIEW + "-other"),
            dict(url=REVIEW.replace("server=intelligence", "server=intelligence2")),
            dict(url=REVIEW.replace("example.test", "other.test")),
        ]:
            with self.subTest(change=change):
                self.ready.reset_mock()
                self.drop(**change)
                self.no_retry(TimeoutError("slow card"))


if __name__ == "__main__":
    unittest.main(verbosity=2)
