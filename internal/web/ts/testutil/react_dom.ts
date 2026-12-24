// Loads React DOM once with a page present, before any test file (bunfig.toml preloads this).
// React DOM looks for a page only when it is first loaded, and without one it handles events the way
// it does for old browsers for the rest of the run: a key pressed in a box that never had the focus
// is lost. Test files import it before they install their page, so without this the first of them to
// run decided how it worked for all.
import { installDom } from "./dom.ts";

const dom = installDom();
await import("react-dom/client");
await dom.cleanup();
