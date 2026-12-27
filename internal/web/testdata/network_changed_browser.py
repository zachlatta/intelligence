"""Drive the patched Playwright methods without a browser or a real network change."""
import io
import unittest
from contextlib import redirect_stdout
from unittest.mock import Mock

from playwright.sync_api import BrowserContext, Error, Page

CHANGED = "Page.goto: net::ERR_NETWORK_CHANGED at /example"


class NetworkChange(unittest.TestCase):
    def setUp(self):
        self.page = Mock()
        self.page._sync.return_value = None

    def check_load(self, errors, attempts, *, reload=False):
        call = self.page._impl_obj.reload if reload else self.page._impl_obj.goto
        call.reset_mock()
        call.side_effect = errors + [None]
        output = io.StringIO()
        with redirect_stdout(output):
            def load():
                if reload:
                    return Page.reload(self.page)
                return Page.goto(self.page, "/example")

            if len(errors) == attempts:
                with self.assertRaises(Error) as failure:
                    load()
                self.assertIs(failure.exception, errors[-1])
            else:
                load()
        self.assertEqual(call.call_count, attempts)
        self.assertEqual(output.getvalue().count("NETWORK CHANGED"), attempts - 1)
        if attempts == 2:
            self.assertEqual(*call.call_args_list)

    def test_one_retry(self):
        self.check_load([Error(CHANGED)], 2)

    def test_second_error_escapes_even_after_explicit_import(self):
        import browser_help  # noqa: F401
        self.check_load([Error(CHANGED), Error(CHANGED)], 2)

    def test_other_errors(self):
        self.check_load([Error("Page.goto: net::ERR_FAILED at /example")], 1)
        self.check_load([Error("Page.goto: net::ERR_NETWORK_CHANGED_OTHER")], 1)

    def test_offline_then_online(self):
        BrowserContext.set_offline(self.page.context, True)
        self.check_load([Error(CHANGED)], 1)
        BrowserContext.set_offline(self.page.context, False)
        self.check_load([Error(CHANGED)], 2, reload=True)


if __name__ == "__main__":
    unittest.main(verbosity=2)
