"""Drive the patched Playwright methods without changing the machine's network. Exit 77 skips."""
import glob
import io
import sys
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest.mock import Mock, patch

from playwright.sync_api import BrowserContext, Error, Page, TimeoutError, sync_playwright

CHANGED = "Page.goto: net::ERR_NETWORK_CHANGED at /example"
ERROR_PAGE = "chrome-error://chromewebdata/"


def cached_chromium():
    for pat in [
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]:
        found = sorted(glob.glob(str(pat)))
        if found:
            return found[-1]
    return None


class NetworkChange(unittest.TestCase):
    def setUp(self):
        self.page = Mock()
        self.page._sync.return_value = None

    def check_load(self, errors, attempts, *, reload=False):
        call = self.page._impl_obj.reload if reload else self.page._impl_obj.goto
        call.reset_mock()
        self.page.wait_for_url.reset_mock()
        call.side_effect = errors + [None]
        output = io.StringIO()
        with redirect_stdout(output):
            def load():
                if reload:
                    return Page.reload(self.page, wait_until="domcontentloaded", timeout=8000)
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
            self.page.wait_for_url.assert_called_once_with(ERROR_PAGE, timeout=5000)
        else:
            self.page.wait_for_url.assert_not_called()

    def test_one_retry(self):
        self.check_load([Error(CHANGED)], 2)

    def test_wait_failure_still_retries(self):
        for error in (TimeoutError("no error page"), Error("wait interrupted")):
            self.page.wait_for_url.side_effect = error
            self.check_load([Error(CHANGED)], 2)

    def test_reload_returns_to_requested_page(self):
        with sync_playwright() as p:
            try:
                browser = p.chromium.launch(executable_path=cached_chromium())
            except Error as err:
                self.skipTest(f"chromium unavailable: {err}")
            page = browser.new_page()
            page.goto(url)
            page.evaluate("document.body.textContent = 'old page'")
            # Playwright can abort a request, but cannot select ERR_NETWORK_CHANGED.
            # Substitute only that error code, leaving Chromium's real error page and reload.
            page.route(url, lambda route: route.abort("failed"), times=1)
            reload_page = page._impl_obj.reload

            async def interrupted(**kwargs):
                try:
                    return await reload_page(**kwargs)
                except Error as err:
                    if "net::ERR_FAILED" not in str(err):
                        raise
                    raise Error("Page.reload: net::ERR_NETWORK_CHANGED") from err

            with patch.object(page._impl_obj, "reload", side_effect=interrupted) as reload:
                response = page.reload(wait_until="domcontentloaded", timeout=8000)
            self.assertEqual(reload.call_count, 2)
            self.assertEqual(*reload.call_args_list)
            self.assertEqual(page.url, url)
            self.assertEqual(response.url, url)
            self.assertEqual(page.inner_text("body"), "loaded")
            browser.close()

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
    url = sys.argv.pop(1)
    result = unittest.main(verbosity=2, exit=False).result
    if not result.wasSuccessful():
        sys.exit(1)
    if result.skipped:
        sys.exit(77)
