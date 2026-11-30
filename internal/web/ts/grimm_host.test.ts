import { describe, expect, test } from "bun:test";
import { installDom, loadWebScript, tick } from "./testutil/dom.ts";

interface HostWidgetResult {
  hidden: boolean;
  cls: string;
  fetchCount: number;
  hasView: boolean;
  html: string;
}

async function runHostWidget(row: Record<string, unknown>): Promise<HostWidgetResult> {
  const dom = installDom({
    html: `<body>
      <div id="grimm" data-session="00000000-0000-4000-8000-000000000001"></div>
      <div id="g-host" hidden></div>
    </body>`,
  });

  try {
    Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
    Date.now = () => Date.parse("2026-11-27T23:15:00Z");

    let fetchCount = 0;
    let lastQuery = "";
    const g = globalThis as Record<string, unknown>;
    g.fetch = async (_url: string, opts: { body: string }) => {
      fetchCount++;
      const body = JSON.parse(opts.body) as { query: string };
      lastQuery = body.query;
      return { ok: true, status: 200, json: async () => ({ rows: [[row]] }) };
    };

    loadWebScript("grimm_host.js");
    await tick(10);

    // Trigger a live SSE refresh event and check that it re-queries /api/sql.
    dom.document.dispatchEvent(
      new dom.window.CustomEvent("grimm:host-resources", { detail: { host: "demo-box" } }),
    );
    await tick(10);

    const slot = dom.document.getElementById("g-host") as unknown as HTMLElement;
    return {
      hidden: Boolean(slot.hidden),
      cls: slot.className,
      fetchCount,
      hasView: lastQuery.includes("grimm_host_resources"),
      html: slot.innerHTML,
    };
  } finally {
    await dom.cleanup();
  }
}

describe("grimm_host.js", () => {
  test("renders fresh meters, details, stale state, old OOM tint, and probe status", async () => {
    const fresh = await runHostWidget({
      session_id: "00000000-0000-4000-8000-000000000001",
      host: "demo-box",
      host_online: true,
      has_reading: true,
      minute: "2026-11-27T23:14:30Z",
      fresh: true,
      cpus: 16,
      cpu_avg_pct: 84.5,
      cpu_max_pct: 96.0,
      load1: 12.8,
      load5: 10.4,
      load15: 8.0,
      load1_per_cpu: 0.8,
      mem_total: 68719476736,
      mem_available_min: 6871947673,
      mem_used_frac: 0.9,
      swap_total: 8589934592,
      swap_used_max: 2147483648,
      disk_total: 536870912000,
      disk_available_min: 107374182400,
      disk_used_frac: 0.8,
      disk_read_bps: 52428800,
      disk_write_bps: 26214400,
      disk_iops: 412,
      disk_busy_avg_pct: 62.0,
      disk_busy_max_pct: 88.0,
      psi_cpu_some: 5.4,
      psi_mem_some: 3.2,
      psi_mem_full: 0.8,
      psi_io_some: 7.1,
      psi_io_full: 1.5,
      oom_kills: 2,
      paseo_mem_max: 17179869184,
      paseo_mem_peak: 19327352832,
      paseo_oom_kills: 1,
      probe_running: true,
      probe_error: "",
      filesystems: [
        { mount: "/", fs_type: "ext4", total: 536870912000, available: 107374182400, used_frac: 0.8 },
        { mount: "/data", fs_type: "xfs", total: 1073741824000, available: 536870912000, used_frac: 0.5 },
      ],
      recent_ooms: [
        { at: "2026-11-27T23:10:00Z", pid: 991, comm: "node", agent_id: "wk-1", anon_rss: 4294967296 },
      ],
      session_agents: [
        { name: "nova", role: "worker", agent_id: "wk-1", mem_max: 6442450944, cpu_seconds: 124.5, processes_max: 14 },
      ],
    });

    expect(fresh.hidden).toBe(false);
    expect(fresh.fetchCount).toBe(2);
    expect(fresh.hasView).toBe(true);
    for (const want of [
      "demo-box",
      "85%",
      "96%",
      "90%",
      "80%",
      "12.8",
      "0.80/cpu",
      "6.0 GB",
      "/data",
      "50.0 MB/s",
      "62%",
      "16.0 GB",
      "nova",
      "node",
      "/resources#demo-box",
      "lv-crit",
    ]) {
      expect(fresh.html).toContain(want);
    }

    const stale = await runHostWidget({
      session_id: "00000000-0000-4000-8000-000000000001",
      host: "old-box",
      host_online: false,
      has_reading: true,
      minute: "2026-11-27T23:00:00Z",
      fresh: false,
      cpus: 4,
      cpu_avg_pct: 12.0,
      cpu_max_pct: 20.0,
      load1: 0.4,
      load5: 0.3,
      load15: 0.2,
      load1_per_cpu: 0.1,
      mem_total: 17179869184,
      mem_available_min: 12884901888,
      mem_used_frac: 0.25,
      swap_total: 0,
      swap_used_max: 0,
      disk_total: 107374182400,
      disk_available_min: 85899345920,
      disk_used_frac: 0.2,
      filesystems: [],
      recent_ooms: [],
      session_agents: [],
    });
    for (const want of ["old-box", "stale", "15m ago"]) {
      expect(stale.html).toContain(want);
    }

    // An OOM kill from hours ago with green meters tints the pill amber (lv-warn), not red (lv-crit).
    const oldOom = await runHostWidget({
      session_id: "00000000-0000-4000-8000-000000000001",
      host: "calm-box",
      host_online: true,
      has_reading: true,
      minute: "2026-11-27T23:14:40Z",
      fresh: true,
      cpus: 8,
      cpu_avg_pct: 15.0,
      cpu_max_pct: 25.0,
      load1: 1.0,
      load5: 1.0,
      load15: 1.0,
      load1_per_cpu: 0.125,
      mem_total: 34359738368,
      mem_available_min: 25769803776,
      mem_used_frac: 0.25,
      disk_total: 107374182400,
      disk_available_min: 85899345920,
      disk_used_frac: 0.2,
      oom_kills: 0,
      filesystems: [],
      recent_ooms: [{ at: "2026-11-27T18:00:00Z", pid: 400, comm: "python3", agent_id: "", anon_rss: 2147483648 }],
      session_agents: [],
    });
    expect(oldOom.html).toContain("g-host-btn lv-warn");
    expect(oldOom.html).not.toContain("g-host-btn lv-crit");

    // macOS hosts (probe_running: null) must not show "eBPF probe off"; broken Linux probes still do.
    const noProbe = {
      session_id: "00000000-0000-4000-8000-000000000001",
      host: "mac-box",
      host_online: true,
      has_reading: true,
      minute: "2026-11-27T23:14:40Z",
      fresh: true,
      cpus: 10,
      cpu_avg_pct: 15.0,
      cpu_max_pct: 25.0,
      load1: 1.0,
      mem_total: 34359738368,
      mem_available_min: 25769803776,
      mem_used_frac: 0.25,
      disk_total: 107374182400,
      disk_available_min: 85899345920,
      disk_used_frac: 0.2,
      probe_running: null as boolean | null,
      probe_error: "",
      filesystems: [],
      recent_ooms: [],
      session_agents: [],
    };
    expect((await runHostWidget(noProbe)).html).not.toContain("eBPF probe off");
    expect(
      (await runHostWidget({ ...noProbe, probe_running: false, probe_error: "dial unix: no such file" })).html,
    ).toContain("eBPF probe off");
  });

  test("trigger button shows metric text only at warn or crit", async () => {
    const calmRow = {
      session_id: "00000000-0000-4000-8000-000000000001",
      host: "calm-box",
      host_online: true,
      has_reading: true,
      minute: "2026-11-27T23:14:40Z",
      fresh: true,
      cpus: 8,
      cpu_avg_pct: 12.0,
      mem_used_frac: 0.42,
      disk_used_frac: 0.35,
      load1_per_cpu: 0.2,
      filesystems: [],
      recent_ooms: [],
      session_agents: [],
    };

    const extractBtn = (html: string) => {
      const end = html.indexOf("</button>");
      expect(end).toBeGreaterThan(0);
      return html.slice(0, end);
    };

    const calmBtn = extractBtn((await runHostWidget(calmRow)).html);
    for (const bad of ["CPU", "MEM", "DSK", "12%", "42%", "35%"]) {
      expect(calmBtn).not.toContain(`>${bad}<`);
    }

    const warnBtn = extractBtn((await runHostWidget({ ...calmRow, disk_used_frac: 0.76 })).html);
    expect(warnBtn).toContain("DSK");
    expect(warnBtn).toContain("76%");
    expect(warnBtn).not.toContain(">12%<");
    expect(warnBtn).not.toContain(">42%<");
  });
});
