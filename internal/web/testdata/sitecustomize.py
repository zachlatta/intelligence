"""Python imports this at startup in the two web test packages."""
import sys

# Only browser drivers need the Playwright hooks. Drivers that also import
# browser_help get the same module, so each load is wrapped exactly once.
if sys.argv[0].endswith(("_browser.py", "whatsnew_shot.py")):
    sys.dont_write_bytecode = True
    import browser_help  # noqa: F401
