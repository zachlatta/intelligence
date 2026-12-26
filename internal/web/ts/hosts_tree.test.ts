import { afterEach, beforeEach, expect, test } from "bun:test";
import { installDom, tick, type DomEnv } from "./testutil/dom.ts";
import { mountTree, refreshTree } from "./hosts/tree.ts";

const closed = `<details class="ws" id="ws-1" data-lazy="agents" data-host="host-a" data-workspace="ws/1"><summary>One</summary></details>`;
const idle = `<details class="quiet" id="idle" data-lazy="idle" data-host="host-a"><summary>2 workspaces without agents</summary></details>`;
const opened = `<details class="ws" id="ws-2" open><summary>Two</summary><ul class="agents"><li>agent-002</li></ul></details>`;
const page = (tree: string) => `<body><div id="tree">${tree}</div></body>`;
const list = (name: string) => `<ul class="agents"><li>${name} <button data-archive="agent">Archive</button></li></ul>`;

let dom: DomEnv;
let asked: string[];
let answer: (url: string) => Response | Promise<Response>;

beforeEach(() => {
  dom = installDom({ url: "https://intelligence.test/hosts", html: page(closed + idle + opened) });
  asked = [];
  answer = () => new Response(list("agent-001"));
  globalThis.fetch = (async (url: string) => {
    asked.push(String(url));
    return answer(String(url));
  }) as typeof fetch;
  void mountTree(false);
});
afterEach(() => dom.cleanup());

const details = (id: string) => document.getElementById(id) as HTMLDetailsElement;
// The browser's own toggle event comes a moment after the change, whoever made it.
async function turn(id: string, open: boolean): Promise<void> {
  details(id).open = open;
  details(id).dispatchEvent(new Event("toggle"));
  await tick();
}

test("opening a closed workspace loads its agents once; one with its agents asks for nothing", async () => {
  await turn("ws-2", true);
  expect(asked).toEqual([]);
  await turn("ws-1", true);
  expect(asked).toEqual(["/hosts/host-a/workspaces/ws%2F1/agents"]);
  expect(details("ws-1").querySelector("li")?.textContent).toContain("agent-001");
  expect(details("ws-1").querySelector("[role=status]")).toBeNull();
  await turn("ws-1", false);
  await turn("ws-1", true);
  expect(asked).toHaveLength(1);
});

test("opening the workspaces without agents loads them", async () => {
  await turn("idle", true);
  expect(asked).toEqual(["/hosts/host-a/idle-workspaces"]);
  expect(details("idle").querySelectorAll("li")).toHaveLength(1);
});

test("it says that it loads, and a second toggle meanwhile asks for nothing more", async () => {
  let give: (r: Response) => void = () => {};
  answer = () => new Promise((ok) => (give = ok));
  await turn("ws-1", true);
  await turn("ws-1", false);
  await turn("ws-1", true);
  expect(details("ws-1").querySelector("[role=status]")?.textContent).toBe("Loading…");
  expect(details("ws-1").querySelector("[aria-busy=true]")).not.toBeNull();
  expect(asked).toHaveLength(1);
  give(new Response(list("agent-001")));
  await tick();
  expect(details("ws-1").querySelector("[aria-busy]")).toBeNull();
  expect(details("ws-1").textContent).toContain("agent-001");
});

test("a failed load says so, and Try again or opening it again loads it", async () => {
  const bad = () => new Response("no", { status: 502 });
  answer = bad;
  await turn("ws-1", true);
  expect(details("ws-1").querySelector("[role=alert]")?.textContent).toContain("Could not load");
  answer = () => {
    throw new TypeError("network");
  };
  details("ws-1").querySelector("button")!.click();
  await tick();
  expect(details("ws-1").querySelector("[role=alert]")).not.toBeNull();
  await turn("ws-1", false);
  answer = () => new Response(list("agent-001"));
  await turn("ws-1", true);
  expect(details("ws-1").querySelector("[role=alert]")).toBeNull();
  expect(details("ws-1").textContent).toContain("agent-001");

  answer = bad;
  await turn("idle", true);
  answer = () => new Response("<ul><li>ws-003</li></ul>");
  details("idle").querySelector("button")!.click();
  await tick();
  expect(details("idle").textContent).toContain("ws-003");
});

test("a signed-out reader goes to sign in", async () => {
  answer = () => new Response("", { status: 401 });
  await turn("ws-1", true);
  expect(location.href).toContain("/login?next=%2Fhosts");
});

test("a refresh keeps an opened list in place, then brings it up to date", async () => {
  await turn("ws-1", true);
  let give: (r: Response) => void = () => {};
  answer = (url) => (url.includes("workspaces") ? new Promise((ok) => (give = ok)) : new Response(page(closed + idle + opened)));
  const old = details("ws-1");
  await refreshTree();
  expect(details("ws-1")).not.toBe(old);
  expect(details("ws-1").open).toBe(true);
  expect(details("ws-1").textContent).toContain("agent-001"); // no flash of nothing
  expect(details("ws-1").querySelector("[role=status]")).toBeNull();
  expect(details("idle").open).toBe(false);
  expect(asked.slice(1)).toEqual(["https://intelligence.test/hosts", "/hosts/host-a/workspaces/ws%2F1/agents"]);
  give(new Response(list("agent-009")));
  await tick();
  expect(details("ws-1").textContent).toContain("agent-009");

  answer = (url) => (url.includes("workspaces") ? new Response("no", { status: 502 }) : new Response(page(closed)));
  await refreshTree();
  await tick();
  expect(details("ws-1").textContent).toContain("agent-009"); // a refresh that fails changes nothing
});

test("a workspace that was open and goes quiet keeps its agents", async () => {
  const quiet = `<details class="ws" id="ws-2" data-lazy="agents" data-host="host-a" data-workspace="ws-2"><summary>Two</summary></details>`;
  answer = (url) => (url.includes("workspaces") ? new Response("no", { status: 502 }) : new Response(page(quiet)));
  await refreshTree();
  await tick();
  expect(details("ws-2").open).toBe(true);
  expect(details("ws-2").textContent).toContain("agent-002");
});

test("a refreshed list does not replace one with an archive in hand", async () => {
  await turn("ws-1", true);
  answer = (url) => (url.includes("workspaces") ? new Response(list("agent-009")) : new Response(page(closed)));
  const refreshed = refreshTree();
  details("ws-1").querySelector<HTMLButtonElement>("[data-archive]")!.dataset.armed = "1";
  await refreshed;
  await tick();
  expect(details("ws-1").textContent).toContain("agent-001");
  const before = asked.length;
  await refreshTree();
  expect(asked).toHaveLength(before);
});

test("an answer for a tree that is gone does not touch the new one", async () => {
  const gives: ((r: Response) => void)[] = [];
  answer = (url) => (url.includes("workspaces") ? new Promise((ok) => gives.push(ok)) : new Response(page(closed)));
  await turn("ws-1", true);
  await refreshTree();
  gives[1]!(new Response(list("agent-001")));
  await tick();
  gives[0]!(new Response("no", { status: 502 }));
  await tick();
  expect(details("ws-1").textContent).toContain("agent-001");
  expect(details("ws-1").querySelector("[role=alert]")).toBeNull();
});

// The older closed workspaces: a folded row whose list holds folded workspaces.
const older = `<details class="older" id="older-host-a" data-lazy="older" data-host="host-a"><summary>101 older closed workspaces</summary></details>`;
const row = (id: string) =>
  `<details class="ws" id="ws-host-a-${id}" data-lazy="agents" data-host="host-a" data-workspace="${id}"><summary>${id}</summary></details>`;
const more = `<p class="lazy-note"><button type="button" data-more>Show 1 more</button></p>`;
const hostCard = (inner: string) => `<details class="host" id="host-host-a" open><summary>host-a</summary>${inner}</details>`;
const fleet = (url: string): Response => {
  if (url.includes("/agents")) return new Response(list("agent of " + url.split("/")[4]));
  if (url.includes("idle-workspaces")) return new Response("<ul><li>ws-003</li></ul>");
  if (!url.includes("older-workspaces")) return new Response(page(hostCard(row("ws-1") + older + idle)));
  const first = row("ws-7") + row("ws-8") + Array.from({ length: 98 }, (_, i) => row("ws-x" + i)).join("");
  const q = new URL(url, "https://intelligence.test").searchParams;
  if (q.get("offset") === "100") return new Response(row("ws-9"));
  if (q.get("through") === "ws-9" || Number(q.get("limit")) > 100) return new Response(first + row("ws-9"));
  return new Response(first + more);
};
const showTree = (html: string) => (document.getElementById("tree")!.innerHTML = html);
const scrolled: string[] = [];
function watchScrolls(): void {
  scrolled.length = 0;
  Element.prototype.scrollIntoView = function (this: Element) {
    scrolled.push(this.id);
  };
}

test("opening the older workspaces loads them, and one of them loads its agents only when opened", async () => {
  answer = fleet;
  showTree(hostCard(older));
  await turn("older-host-a", true);
  expect(asked).toEqual(["/hosts/host-a/older-workspaces"]);
  expect(details("older-host-a").querySelectorAll("details.ws")).toHaveLength(100);
  await turn("ws-host-a-ws-8", true);
  expect(asked.slice(1)).toEqual(["/hosts/host-a/workspaces/ws-8/agents"]);
  expect(details("ws-host-a-ws-8").textContent).toContain("agent of ws-8");
});

test("Show more adds the next page once, keeps what is open, and can be pressed again after it fails", async () => {
  answer = fleet;
  showTree(hostCard(older));
  await turn("older-host-a", true);
  await turn("ws-host-a-ws-7", true);
  answer = () => new Response("no", { status: 502 });
  const button = () => details("older-host-a").querySelector<HTMLButtonElement>("[data-more]");
  button()!.click();
  await tick();
  expect(details("older-host-a").querySelector("[role=alert]")?.textContent).toContain("Could not load");
  expect(details("older-host-a").querySelectorAll("details.ws")).toHaveLength(100);
  expect(button()!.disabled).toBe(false);
  answer = fleet;
  button()!.click();
  button()?.click();
  await tick();
  expect(asked.filter((u) => u.includes("offset=100"))).toHaveLength(2);
  expect(details("older-host-a").querySelectorAll("details.ws")).toHaveLength(101);
  expect(details("older-host-a").querySelector("[role=alert]")).toBeNull();
  expect(button()).toBeNull();
  expect(details("ws-host-a-ws-7").open).toBe(true);
  expect(details("ws-host-a-ws-7").textContent).toContain("agent of ws-7");
  expect(document.activeElement?.textContent).toBe("ws-9");
});

test("a refresh keeps the older workspaces, how many are shown, and the ones open among them", async () => {
  answer = fleet;
  showTree(hostCard(row("ws-1") + older));
  await turn("older-host-a", true);
  details("older-host-a").querySelector<HTMLButtonElement>("[data-more]")!.click();
  await tick();
  await turn("ws-host-a-ws-9", true);
  asked.length = 0;
  await refreshTree();
  expect(details("ws-host-a-ws-9").textContent).toContain("agent of ws-9"); // before anything has loaded
  await tick(30);
  expect(details("older-host-a").querySelectorAll("details.ws")).toHaveLength(101);
  expect(details("ws-host-a-ws-9").open).toBe(true);
  expect(details("ws-host-a-ws-9").textContent).toContain("agent of ws-9");
  expect(details("ws-host-a-ws-8").open).toBe(false);
  expect(asked.filter((u) => u.endsWith("/agents"))).toEqual(["/hosts/host-a/workspaces/ws-9/agents"]);
});

test("a workspace that grows old while it is open stays open among the older ones", async () => {
  answer = fleet;
  showTree(hostCard(row("ws-8") + older));
  await turn("ws-host-a-ws-8", true);
  await turn("older-host-a", true);
  await refreshTree();
  await tick(30);
  const moved = document.querySelectorAll("#ws-host-a-ws-8");
  expect(moved).toHaveLength(1);
  expect(details("older-host-a").contains(moved[0] as unknown as Node)).toBe(true);
  expect(details("ws-host-a-ws-8").open).toBe(true);
});

test("an archive armed while the refresh is under way is not lost", async () => {
  answer = fleet;
  showTree(hostCard(row("ws-1")));
  await turn("ws-host-a-ws-1", true);
  const kept = details("ws-host-a-ws-1");
  let give: (r: Response) => void = () => {};
  answer = () => new Promise((ok) => (give = ok));
  const refreshed = refreshTree();
  kept.querySelector<HTMLButtonElement>("[data-archive]")!.dataset.armed = "1";
  give(fleet("/hosts"));
  await refreshed;
  expect(details("ws-host-a-ws-1")).toBe(kept);
});

test("a link to a workspace among the older ones opens their row as far as it, and goes to it", async () => {
  watchScrolls();
  answer = fleet;
  showTree(hostCard(older));
  details("host-host-a").open = false;
  location.hash = "#ws-host-a-ws-9";
  await tick(30);
  expect(asked).toEqual(["/hosts/host-a/older-workspaces?through=ws-9"]);
  expect(details("host-host-a").open).toBe(true);
  expect(details("older-host-a").open).toBe(true);
  expect(scrolled.at(-1)).toBe("ws-host-a-ws-9");
  // one that is nowhere, and one that is on the page, load nothing
  location.hash = "#host-host-a";
  await tick();
  expect(asked).toHaveLength(1);
});

test("a reload opens what was open, the older ones as far as they were shown, and one among them", async () => {
  answer = fleet;
  showTree(hostCard(row("ws-1") + older + idle) + opened);
  await turn("older-host-a", true);
  details("older-host-a").querySelector<HTMLButtonElement>("[data-more]")!.click();
  await tick();
  await turn("ws-host-a-ws-9", true);
  await turn("idle", true);
  await turn("ws-2", false);
  window.dispatchEvent(new Event("pagehide"));

  showTree(hostCard(row("ws-1") + older + idle) + opened);
  asked.length = 0;
  await mountTree(true);
  expect(details("idle").querySelector("li")).not.toBeNull();
  expect(details("ws-host-a-ws-9").textContent).toContain("agent of ws-9");
  expect(details("ws-host-a-ws-1").open).toBe(false);
  expect(details("ws-2").open).toBe(false);

  showTree(hostCard(row("ws-1") + older + idle) + opened);
  await mountTree(false); // a visit, not a reload
  expect(details("older-host-a").open).toBe(false);
  expect(details("ws-2").open).toBe(true);
});
