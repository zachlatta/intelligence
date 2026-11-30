import { describe, expect, test } from "bun:test";
import { installDom, tick } from "./testutil/dom.ts";
import { mountHosts } from "./grimm/hosts.ts";
import type { GrimmHostsPayload, GrimmHostSummary } from "./grimm/types.ts";

// grimm/hosts.ts renders the stream's `event: hosts` payload: a manager-host badge in the header,
// per-host chips at the top of the Team tab, and a tap-to-expand sheet whose detail it fetches
// lazily from GET /api/grimm/sessions/{id}/hosts/{host}.

const SESSION = "00000000-0000-4000-8000-000000000001";
const NOW = Date.parse("2026-11-29T19:38:30Z");

const PAGE = `<body>
  <header class="g-bar"><div class="g-picker-wrap"><button id="g-picker-btn"></button></div>
    <button type="button" class="g-mgr-host" id="g-mgr-host" hidden></button></header>
  <div id="grimm" data-session="${SESSION}">
    <section id="g-fleet"><div class="g-fl-hosts" id="g-fleet-hosts" hidden></div></section>
    <aside id="g-right"><section class="g-hosts" id="g-hosts-strip" hidden></section><section class="g-team"></section></aside>
    <div class="g-host-sheet" id="g-host-sheet" hidden></div>
  </div>
</body>`;

function host(over: Partial<GrimmHostSummary>): GrimmHostSummary {
  return {
    host: "host-1", is_manager: false, online: true, available: true, availability: "available",
    intermittent: false, has_reading: true, fresh: true, minute: "2026-11-29T19:38:00Z", cpus: 16,
    cpu_avg_pct: 20, cpu_max_pct: 30, load1: 3.2, load5: 2.8, load15: 2.0, load1_per_cpu: 0.2,
    mem_total: 64 * 2 ** 30, mem_available_min: 40 * 2 ** 30, mem_used_pct: 37.5, disk_used_pct: 50,
    psi_cpu_some: 0.4, psi_mem_some: 0, psi_io_some: 0.1, oom_kills_minute: 0, running_agents: 3,
    running_runs: 1, waiting_runs: 0, queued_runs: 0, queue_head_reason: "", session_workers: 1,
    session_running_runs: 0, session_queued_runs: 0, session_pending_proposals: 0,
    admission_state: "ok", admission_flags: [],
    ...over,
  };
}

const PAYLOAD: GrimmHostsPayload = {
  manager_host: "host-1",
  limits: { cpu_pct: 85, mem_pct: 80, mem_peak_pct: 95, load_per_cpu: 1.5 },
  hosts: [
    host({
      host: "host-1", is_manager: true, cpu_avg_pct: 42.3, mem_used_pct: 81.2, load1_per_cpu: 1.4, load1: 22.4,
      running_runs: 2, waiting_runs: 1, queued_runs: 1, session_workers: 4, session_running_runs: 1, session_pending_proposals: 1,
      queue_head_reason: "host-1 is near capacity: memory 81% used now (queues at 80%)",
      admission_state: "full", admission_flags: ["queued", "mem", "load"],
    }),
    host({ host: "host-2", cpu_avg_pct: 18, mem_used_pct: 34, running_runs: 1 }),
    host({ host: "host-3", available: false, availability: "away", admission_state: "unavailable", admission_flags: ["away"], running_runs: 0 }),
  ],
};

const DETAIL = {
  ...PAYLOAD.hosts![0]!,
  limits: PAYLOAD.limits,
  filesystems: [{ mount: "/", device: "/dev/demo0", fs_type: "ext4", total: 500 * 2 ** 30, available: 120 * 2 ** 30, used_frac: 0.76 }],
  recent_ooms: [{ at: "2026-11-29T19:20:00Z", pid: 4242, comm: "demo-worker", agent_id: "agent-x", anon_rss: 2 * 2 ** 30 }],
  session_agents: [{ name: "Ada", role: "worker", agent_id: "agent-a", mem_max: 3 * 2 ** 30, cpu_seconds: 95, processes_max: 4, last_minute: "2026-11-29T19:37:00Z" }],
  queued_list: [{ run_id: "run-1", position: 1, title: "Demo queued run", queue_reason: "waiting for memory", is_session_run: true }],
};

interface Rig {
  dom: ReturnType<typeof installDom>;
  fetches: string[];
  ctl: ReturnType<typeof mountHosts>;
  $: (sel: string) => HTMLElement | null;
}

function rig(): Rig {
  const dom = installDom({ html: PAGE });
  Date.now = () => NOW;
  const fetches: string[] = [];
  const g = globalThis as Record<string, unknown>;
  g.fetch = async (url: string) => {
    fetches.push(url);
    return { ok: true, status: 200, text: async () => JSON.stringify(DETAIL) };
  };
  const ctl = mountHosts({ sessionId: SESSION });
  return { dom, fetches, ctl, $: (sel) => dom.document.querySelector(sel) as unknown as HTMLElement | null };
}

describe("grimm hosts", () => {
  test("renders the manager badge and one chip per host coloured by admission state", async () => {
    const r = rig();
    try {
      r.ctl.update(PAYLOAD);
      const badge = r.$("#g-mgr-host")!;
      expect(badge.hidden).toBe(false);
      expect(badge.dataset.state).toBe("full");
      expect(badge.textContent).toContain("host-1");
      expect(badge.querySelector(".g-mh-q")?.textContent).toBe("Q1");

      const strip = r.$("#g-hosts-strip")!;
      expect(strip.hidden).toBe(false);
      const chips = Array.from(strip.querySelectorAll(".g-hchip")) as unknown as HTMLElement[];
      expect(chips.map((c) => c.dataset.host)).toEqual(["host-1", "host-2", "host-3"]);
      expect(chips.map((c) => c.dataset.state)).toEqual(["full", "ok", "unavailable"]);

      const mgr = chips[0]!;
      expect(mgr.querySelector(".g-hchip-mgr")).not.toBe(null);
      expect(mgr.textContent).toContain("CPU 42%");
      expect(mgr.textContent).toContain("MEM 81%");
      expect(mgr.textContent).toContain("2▶");
      expect(mgr.textContent).toContain("LD 1.4");
      expect(mgr.querySelector(".g-hchip-q")?.textContent).toBe("Q1");
      expect(mgr.querySelector('[data-metric="mem"]')?.classList.contains("is-flag")).toBe(true);
      expect(mgr.querySelector('[data-metric="cpu"]')?.classList.contains("is-flag")).toBe(false);

      const calm = chips[1]!;
      expect(calm.querySelector(".g-hchip-mgr")).toBe(null);
      expect(calm.querySelector(".g-hchip-q")).toBe(null);
      expect(calm.textContent).not.toContain("LD");

      expect(chips[2]!.textContent).toContain("away");
      expect(chips[2]!.textContent).not.toContain("CPU");
      // A phone's Fleet tab shows the same chips, without the desktop strip's heading.
      const fleet = r.$("#g-fleet-hosts")!;
      expect(fleet.hidden).toBe(false);
      expect(fleet.querySelector("h2")).toBe(null);
      expect(Array.from(fleet.querySelectorAll(".g-hchip")).map((c) => (c as unknown as HTMLElement).dataset.host)).toEqual(["host-1", "host-2", "host-3"]);
      (fleet.querySelector('.g-hchip[data-host="host-2"]') as unknown as HTMLButtonElement).click();
      expect(r.$("#g-host-sheet")!.dataset.host).toBe("host-2");
      r.ctl.close();
      expect(r.fetches).toEqual([`/api/grimm/sessions/${SESSION}/hosts/host-2`]); // only the sheet fetches
    } finally {
      await r.dom.cleanup();
    }
  });

  test("escapes host names and hides everything when the session has no hosts", async () => {
    const r = rig();
    try {
      r.ctl.update({ ...PAYLOAD, manager_host: "<b>x</b>", hosts: [host({ host: "<b>x</b>", is_manager: true })] });
      expect(r.$("#g-hosts-strip")!.querySelector("b")).toBe(null);
      expect(r.$("#g-hosts-strip .g-hchip-name")!.textContent).toBe("<b>x</b>");
      expect(r.$("#g-mgr-host")!.querySelector("b")).toBe(null);
      r.ctl.update({ ...PAYLOAD, manager_host: "", hosts: null });
      expect(r.$("#g-hosts-strip")!.hidden).toBe(true);
      expect(r.$("#g-fleet-hosts")!.hidden).toBe(true);
      expect(r.$("#g-mgr-host")!.hidden).toBe(true);
    } finally {
      await r.dom.cleanup();
    }
  });

  test("tapping a chip opens the sheet with the queue reason, limit bars and lazy detail", async () => {
    const r = rig();
    try {
      r.ctl.update(PAYLOAD);
      (r.$('.g-hchip[data-host="host-1"]') as HTMLButtonElement).click();
      const sheet = r.$("#g-host-sheet")!;
      expect(sheet.hidden).toBe(false);
      expect(sheet.querySelector(".g-hs-banner")?.textContent).toContain("near capacity: memory 81% used now");
      expect(sheet.textContent).toContain("Manager host");
      expect(sheet.textContent).toContain("30s ago");
      expect((sheet.querySelector('a[href="/resources#host-1"]'))).not.toBe(null);

      const memTick = sheet.querySelector('[data-tile="mem"] .g-hs-tick') as HTMLElement;
      expect(memTick.style.left).toBe("80%");
      const cpuTick = sheet.querySelector('[data-tile="cpu"] .g-hs-tick') as HTMLElement;
      expect(cpuTick.style.left).toBe("85%");
      expect(sheet.querySelector('[data-tile="mem"]')?.getAttribute("data-level")).toBe("full");
      expect(sheet.querySelector('[data-tile="load"]')?.getAttribute("data-level")).toBe("near");
      expect(sheet.querySelector('[data-tile="cpu"]')?.getAttribute("data-level")).toBe("ok");
      expect(sheet.querySelector('[data-tile="mem"]')?.textContent).toContain("24.0 GB / 64.0 GB");
      expect(sheet.querySelector('[data-tile="runs"]')?.textContent).toContain("2 running · 1 waiting · 1 queued");
      expect(sheet.querySelector('[data-tile="runs"]')?.textContent).toContain("this session: 4 workers, 1 run, 1 pending");

      await tick(10);
      expect(r.fetches).toEqual([`/api/grimm/sessions/${SESSION}/hosts/host-1`]);
      const detail = sheet.querySelector(".g-hs-detail")!;
      expect(detail.textContent).toContain("Demo queued run");
      expect(detail.querySelector(".g-hs-queued .is-session")).not.toBe(null);
      expect(detail.textContent).toContain("ext4");
      expect(detail.textContent).toContain("76%");
      expect(detail.textContent).toContain("120.0 GB free / 500.0 GB");
      expect(detail.textContent).toContain("demo-worker");
      expect(detail.textContent).toContain("Ada");

      // A stream update re-renders the summary but keeps the detail already fetched.
      r.ctl.update(PAYLOAD);
      expect(sheet.querySelector(".g-hs-detail")?.textContent).toContain("Demo queued run");

      // Escape closes it; the close button and the backdrop do too.
      r.dom.document.dispatchEvent(new r.dom.window.KeyboardEvent("keydown", { key: "Escape" }));
      expect(sheet.hidden).toBe(true);
      (r.$('.g-hchip[data-host="host-2"]') as HTMLButtonElement).click();
      expect(sheet.hidden).toBe(false);
      expect(sheet.querySelector(".g-hs-banner")).toBe(null); // ok hosts have no banner
      (sheet.querySelector(".g-hs-close") as HTMLButtonElement).click();
      expect(sheet.hidden).toBe(true);
    } finally {
      await r.dom.cleanup();
    }
  });

  test("the header badge opens the manager host's sheet in one tap", async () => {
    const r = rig();
    try {
      r.ctl.update(PAYLOAD);
      r.$("#g-mgr-host")!.click();
      const sheet = r.$("#g-host-sheet")!;
      expect(sheet.hidden).toBe(false);
      expect(sheet.dataset.host).toBe("host-1");
      expect(r.$("#g-mgr-host")!.getAttribute("aria-expanded")).toBe("true");
    } finally {
      await r.dom.cleanup();
    }
  });

  test("an unavailable host's sheet explains why instead of a queue reason", async () => {
    const r = rig();
    try {
      r.ctl.update(PAYLOAD);
      (r.$('.g-hchip[data-host="host-3"]') as HTMLButtonElement).click();
      const banner = r.$("#g-host-sheet .g-hs-banner")!;
      expect(banner.textContent).toContain("away");
    } finally {
      await r.dom.cleanup();
    }
  });

  test("ages tick locally without a request", async () => {
    const r = rig();
    try {
      r.ctl.update(PAYLOAD);
      (r.$('.g-hchip[data-host="host-2"]') as HTMLButtonElement).click();
      await tick(10);
      const before = r.fetches.length;
      Date.now = () => NOW + 120_000;
      r.ctl.tick();
      expect(r.$("#g-host-sheet")!.textContent).toContain("2m ago");
      expect(r.fetches.length).toBe(before);
    } finally {
      await r.dom.cleanup();
    }
  });

  test("mounting on a page without the slots is a no-op", async () => {
    const dom = installDom({ html: "<body></body>" });
    try {
      const ctl = mountHosts({ sessionId: SESSION });
      ctl.update(PAYLOAD);
      ctl.tick();
    } finally {
      await dom.cleanup();
    }
  });
});
