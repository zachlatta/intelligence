// The hosts a Grimm session uses: a manager-host badge in the header (#g-mgr-host), one chip per
// host atop the Team column on wide screens (#g-hosts-strip) and atop Fleet on a phone
// (#g-fleet-hosts), and a sheet (#g-host-sheet) a chip or the badge
// opens. The stream's `event: hosts` carries the summary (internal/web/grimm_hosts.go), so nothing
// here polls; the sheet fetches GET /api/grimm/sessions/{id}/hosts/{host} when it opens and again
// when the stream changes that host's summary, and a local timer only re-renders ages.

import { $, esc } from "./dom";
import type {
  GrimmHostDetail,
  GrimmHostLimits,
  GrimmHostSummary,
  GrimmHostsPayload,
} from "./types";

export interface HostsOptions {
  sessionId: string;
}

export interface HostsController {
  /** Renders a payload from the stream's `event: hosts`. */
  update: (p: GrimmHostsPayload | null | undefined) => void;
  /** Re-renders relative ages; never fetches. */
  tick: () => void;
  open: (host: string, opener?: HTMLElement | null) => void;
  close: () => void;
}

const STATES = new Set(["ok", "near", "full", "unavailable"]);
const NO_LIMITS: GrimmHostLimits = { cpu_pct: 0, mem_pct: 0, mem_peak_pct: 0, load_per_cpu: 0 };

function num(v: unknown): number | null {
  return typeof v === "number" && Number.isFinite(v) ? v : null;
}
function pct(v: number | null): string {
  return v === null ? "–" : `${Math.round(v)}%`;
}
/** Bytes as the host pages show them: 64.0 GB, 512 MB. */
export function gb(bytes: number | null | undefined): string {
  const b = num(bytes);
  if (b === null || b < 0) return "–";
  if (b >= 1024 ** 4) return `${(b / 1024 ** 4).toFixed(2)} TB`;
  if (b >= 1024 ** 3) return `${(b / 1024 ** 3).toFixed(1)} GB`;
  if (b >= 1024 ** 2) return `${Math.round(b / 1024 ** 2)} MB`;
  return `${Math.round(b / 1024)} KB`;
}
function stateOf(h: GrimmHostSummary): string {
  return STATES.has(h.admission_state) ? h.admission_state : "ok";
}
function flagsOf(h: GrimmHostSummary): string[] {
  return Array.isArray(h.admission_flags) ? h.admission_flags : [];
}

export function ageText(iso: string | null | undefined, now = Date.now()): string {
  if (!iso) return "no reading";
  const t = Date.parse(iso);
  if (!Number.isFinite(t)) return "no reading";
  const s = Math.max(0, Math.floor((now - t) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}

/** Why a host takes no new work, when it is not because of its queue. */
function unavailableWhy(h: GrimmHostSummary): string {
  const flags = flagsOf(h);
  if (!h.available) {
    const a = h.availability && h.availability !== "available" ? h.availability : "offline";
    if (a === "away") return `${h.host} is away: it is not reporting and runs wait for it to return`;
    if (a === "returning") return `${h.host} is returning: it reports again but is not yet taking new work`;
    return `${h.host} is offline`;
  }
  if (flags.includes("stale")) return `${h.host} has not reported resources since ${ageText(h.minute)}`;
  return "";
}

/** The short word a chip shows instead of metrics for an unavailable host. */
function unavailableWord(h: GrimmHostSummary): string {
  if (!h.available) return h.availability && h.availability !== "available" ? h.availability : "offline";
  if (flagsOf(h).includes("stale")) return "stale";
  return "unavailable";
}

function metric(name: string, label: string, flags: string[]): string {
  return `<span class="g-hchip-m${flags.includes(name) ? " is-flag" : ""}" data-metric="${name}">${esc(label)}</span>`;
}

export function chipHTML(h: GrimmHostSummary): string {
  const state = stateOf(h);
  const flags = flagsOf(h);
  const mgr = h.is_manager ? `<span class="g-hchip-mgr" title="Grimm's manager runs here">mgr</span>` : "";
  let line2: string;
  if (state === "unavailable") {
    line2 = `<span class="g-hchip-m is-flag">${esc(unavailableWord(h))}</span>`;
  } else if (!h.has_reading) {
    line2 = `<span class="g-hchip-m">no reading</span>`;
  } else {
    const parts = [
      metric("cpu", `CPU ${pct(num(h.cpu_avg_pct))}`, flags),
      metric("mem", `MEM ${pct(num(h.mem_used_pct))}`, flags),
    ];
    const ld = num(h.load1_per_cpu);
    if (ld !== null && ld >= 1) parts.push(metric("load", `LD ${ld.toFixed(1)}`, flags));
    parts.push(`<span class="g-hchip-m" title="Workflow runs running on ${esc(h.host)}">${h.running_runs || 0}▶</span>`);
    line2 = parts.join(`<span class="g-hchip-sep" aria-hidden="true">·</span>`);
  }
  const q = h.queued_runs > 0 ? `<span class="g-hchip-q" title="${h.queued_runs} queued">Q${h.queued_runs}</span>` : "";
  return `<button type="button" class="g-hchip" data-host="${esc(h.host)}" data-state="${state}" aria-haspopup="dialog" aria-controls="g-host-sheet" aria-expanded="false" title="${esc(h.host)}: tap for details">` +
    `<span class="g-hchip-l1"><span class="g-hdot" data-state="${state}" aria-hidden="true"></span><span class="g-hchip-name">${esc(h.host)}</span>${mgr}</span>` +
    `<span class="g-hchip-l2">${line2}${q}</span></button>`;
}

/** A tile's colour: full at or over its limit, near when the server flags it below the limit. */
function tileLevel(name: string, value: number | null, limit: number, flags: string[]): string {
  if (!flags.includes(name)) return "ok";
  return limit > 0 && value !== null && value >= limit ? "full" : "near";
}

function bar(fillPct: number | null, tickPct: number | null, tickTitle: string): string {
  const w = Math.max(0, Math.min(100, fillPct ?? 0));
  const tick = tickPct !== null && tickPct > 0
    ? `<b class="g-hs-tick" style="left:${Math.round(Math.min(100, tickPct))}%" title="${esc(tickTitle)}"></b>`
    : "";
  return `<span class="g-hs-bar"><i style="width:${w.toFixed(0)}%"></i>${tick}</span>`;
}

function plural(n: number, one: string, many = one + "s"): string {
  return `${n} ${n === 1 ? one : many}`;
}

function agePillText(h: GrimmHostSummary, now: number): string {
  const age = h.has_reading ? ageText(h.minute, now) : "no reading";
  return stateOf(h) === "unavailable" ? `${unavailableWord(h)} · ${age}` : age;
}

function summaryHTML(h: GrimmHostSummary, limits: GrimmHostLimits, now: number): string {
  const state = stateOf(h);
  const flags = flagsOf(h);
  const href = `/resources#${encodeURIComponent(h.host)}`;
  const agePill = `<span class="g-hs-pill g-hs-age" data-state="${state === "unavailable" ? "unavailable" : "ok"}">${esc(agePillText(h, now))}</span>`;
  const head = `<div class="g-hs-head">` +
    `<div class="g-hs-title"><span class="g-hdot" data-state="${state}" aria-hidden="true"></span><strong id="g-hs-name">${esc(h.host)}</strong>` +
    `${h.is_manager ? `<span class="g-hs-pill g-hs-mgr">Manager host</span>` : ""}${agePill}</div>` +
    `<div class="g-hs-actions"><a class="g-hs-link" href="${href}">Full charts →</a>` +
    `<button type="button" class="g-icon g-hs-close" aria-label="Close host details" title="Close (Esc)">×</button></div></div>`;

  let banner = "";
  if (state === "unavailable") {
    banner = unavailableWhy(h) || h.queue_head_reason;
  } else if (state === "full") {
    banner = h.queue_head_reason || "At its admission limits: new runs queue until it frees up.";
  }
  const bannerHTML = banner ? `<p class="g-hs-banner" data-state="${state}" role="status">${esc(banner)}</p>` : "";

  const cpu = num(h.cpu_avg_pct);
  const cpuMax = num(h.cpu_max_pct);
  const mem = num(h.mem_used_pct);
  const ld = num(h.load1_per_cpu);
  const memUsed = Math.max(0, (h.mem_total || 0) - (h.mem_available_min || 0));
  const loadScale = limits.load_per_cpu > 0 ? limits.load_per_cpu * 2 : 2;
  const loads = [num(h.load1), num(h.load5), num(h.load15)].map((v) => (v === null ? "–" : v.toFixed(1))).join(" / ");

  const tiles = `<div class="g-hs-tiles">` +
    `<div class="g-hs-tile" data-tile="cpu" data-level="${tileLevel("cpu", cpu, limits.cpu_pct, flags)}">` +
      `<div class="g-hs-k">CPU${h.cpus ? ` <span>${h.cpus} cores</span>` : ""}</div>` +
      `<div class="g-hs-v">${pct(cpu)} <span>avg · ${pct(cpuMax)} peak</span></div>` +
      bar(cpu, limits.cpu_pct || null, `queues at ${limits.cpu_pct}%`) + `</div>` +
    `<div class="g-hs-tile" data-tile="mem" data-level="${tileLevel("mem", mem, limits.mem_pct, flags)}">` +
      `<div class="g-hs-k">Memory</div>` +
      `<div class="g-hs-v">${pct(mem)} <span>${esc(gb(memUsed))} / ${esc(gb(h.mem_total || 0))}</span></div>` +
      bar(mem, limits.mem_pct || null, `queues at ${limits.mem_pct}%`) + `</div>` +
    `<div class="g-hs-tile" data-tile="load" data-level="${tileLevel("load", ld, limits.load_per_cpu, flags)}">` +
      `<div class="g-hs-k">Load <span>1 / 5 / 15m</span></div>` +
      `<div class="g-hs-v">${ld === null ? "–" : ld.toFixed(2)}<span>/CPU · ${esc(loads)}</span></div>` +
      bar(ld === null ? null : (ld / loadScale) * 100, limits.load_per_cpu > 0 ? 50 : null, `queues at ${limits.load_per_cpu}/CPU`) + `</div>` +
    `<div class="g-hs-tile" data-tile="runs" data-level="${h.queued_runs > 0 ? "full" : "ok"}">` +
      `<div class="g-hs-k">Runs &amp; queue</div>` +
      `<div class="g-hs-v g-hs-runs">${h.running_runs || 0} running · ${h.waiting_runs || 0} waiting · ${h.queued_runs || 0} queued</div>` +
      `<div class="g-hs-sub">this session: ${plural(h.session_workers || 0, "worker")}, ${plural(h.session_running_runs || 0, "run")}, ${h.session_pending_proposals || 0} pending</div></div>` +
    `</div>`;
  return head + bannerHTML + tiles;
}

function detailHTML(d: GrimmHostDetail, now: number): string {
  const queued = Array.isArray(d.queued_list) ? d.queued_list : [];
  const fses = Array.isArray(d.filesystems) ? d.filesystems : [];
  const ooms = Array.isArray(d.recent_ooms) ? d.recent_ooms : [];
  const agents = Array.isArray(d.session_agents) ? d.session_agents : [];
  const out: string[] = [];
  if (queued.length) {
    out.push(`<section class="g-hs-sec g-hs-queued"><h3>Queued here</h3>` + queued.map((q) =>
      `<div class="g-hs-row${q.is_session_run ? " is-session" : ""}"><span class="g-hs-pos">#${q.position}</span>` +
      `<span class="g-hs-qt"><b>${esc(q.title || q.run_id)}</b>${q.is_session_run ? ` <span class="g-hs-pill">this session</span>` : ""}` +
      `${q.queue_reason ? `<span class="g-hs-sub">${esc(q.queue_reason)}</span>` : ""}</span></div>`).join("") + `</section>`);
  }
  const psi = [["CPU", d.psi_cpu_some], ["Mem", d.psi_mem_some], ["I/O", d.psi_io_some]] as const;
  const psiText = psi.map(([k, v]) => `${k} ${num(v) === null ? "–" : (v as number).toFixed(1) + "%"}`).join(" · ");
  out.push(`<section class="g-hs-sec"><h3>Disk &amp; pressure</h3>` +
    (fses.length ? fses.map((f) => {
      const used = num(f.used_frac) !== null ? (f.used_frac as number) * 100 : (f.total > 0 ? ((f.total - f.available) / f.total) * 100 : null);
      return `<div class="g-hs-row g-hs-fs"><span class="g-hs-mount" title="${esc(f.device || f.mount)}">${esc(f.mount)}${f.fs_type ? ` <i>${esc(f.fs_type)}</i>` : ""}</span>` +
        `<span class="g-hs-sub">${esc(gb(f.available))} free / ${esc(gb(f.total))}</span><b>${pct(used)}</b></div>`;
    }).join("") : `<div class="g-hs-sub">No filesystem data.</div>`) +
    `<div class="g-hs-row"><span>PSI</span><span class="g-hs-sub">${esc(psiText)}</span></div></section>`);
  out.push(ooms.length
    ? `<section class="g-hs-sec g-hs-oom"><h3>OOM kills (24h)</h3>` + ooms.map((o) =>
      `<div class="g-hs-row"><span class="mono">${esc(o.comm || "process")} (${esc(o.pid)})</span><span class="g-hs-sub">${esc(gb(o.anon_rss))} · ${esc(ageText(o.at, now))}</span></div>`).join("") + `</section>`
    : `<section class="g-hs-sec g-hs-oom-ok"><span class="g-hs-sub">0 OOM kills in 24h</span></section>`);
  out.push(`<section class="g-hs-sec"><h3>This session's agents here <span>(15m)</span></h3>` +
    (agents.length ? agents.map((a) =>
      `<div class="g-hs-row"><span><b>${esc(a.name)}</b> <span class="g-hs-pill">${esc(a.role)}</span></span>` +
      `<span class="g-hs-sub">${esc(gb(a.mem_max))} · ${Math.round(a.cpu_seconds || 0)} CPU-s${a.processes_max ? ` · ${a.processes_max}p` : ""}</span></div>`).join("")
      : `<div class="g-hs-sub">No agent readings in the last 15 minutes.</div>`) + `</section>`);
  return out.join("");
}

let mounted: HostsController | null = null;

/** Mounts the page's hosts UI once; the stream feeds it through hostsUpdate. */
export function bindHosts(sessionId: string): void {
  mounted = mountHosts({ sessionId });
}
export function hostsUpdate(p: GrimmHostsPayload | null | undefined): void {
  if (mounted) mounted.update(p);
}
export function hostsTick(): void {
  if (mounted) mounted.tick();
}

export function mountHosts(opts: HostsOptions): HostsController {
  const badge = $("#g-mgr-host");
  // Two strips show the same chips: atop the Team column on wide screens, atop Fleet on a phone.
  const strips = [$("#g-hosts-strip"), $("#g-fleet-hosts")].filter((x): x is HTMLElement => x !== null);
  const sheet = $("#g-host-sheet");
  let payload: GrimmHostsPayload | null = null;
  let openHost = "";
  let opener: HTMLElement | null = null;
  let detail: GrimmHostDetail | null = null;
  let detailFor = "";
  let detailErr = "";
  let loading = "";

  const hosts = (): GrimmHostSummary[] => (payload && Array.isArray(payload.hosts) ? payload.hosts : []);
  const find = (name: string): GrimmHostSummary | undefined => hosts().find((h) => h.host === name);

  function renderBadge(): void {
    if (!badge) return;
    const mgr = payload ? find(payload.manager_host) ?? hosts().find((h) => h.is_manager) : undefined;
    if (!mgr) {
      badge.hidden = true;
      badge.innerHTML = "";
      return;
    }
    const state = stateOf(mgr);
    badge.hidden = false;
    badge.dataset.state = state;
    badge.dataset.host = mgr.host;
    badge.setAttribute("aria-haspopup", "dialog");
    badge.setAttribute("aria-controls", "g-host-sheet");
    badge.setAttribute("aria-expanded", openHost === mgr.host ? "true" : "false");
    const metrics = state === "unavailable" ? unavailableWord(mgr)
      : mgr.has_reading ? `CPU ${pct(num(mgr.cpu_avg_pct))}, memory ${pct(num(mgr.mem_used_pct))}` : "no reading";
    badge.title = `Manager host ${mgr.host}: ${metrics}${mgr.queued_runs > 0 ? `, ${mgr.queued_runs} queued` : ""}. Tap for details.`;
    badge.setAttribute("aria-label", badge.title);
    badge.innerHTML = `<span class="g-hdot" data-state="${state}" aria-hidden="true"></span><span class="g-mh-name">${esc(mgr.host)}</span>` +
      (mgr.queued_runs > 0 ? `<sup class="g-mh-q">Q${mgr.queued_runs}</sup>` : "");
  }

  function renderStrip(strip: HTMLElement): void {
    const list = hosts();
    if (!list.length) {
      strip.hidden = true;
      strip.innerHTML = "";
      return;
    }
    const active = document.activeElement as HTMLElement | null;
    const focused = active && strip.contains(active) ? active.dataset.host || "" : "";
    const head = strip.id === "g-hosts-strip"
      ? `<div class="g-panel-head"><h2>Hosts</h2><span class="muted small">${list.length}</span></div>` : "";
    strip.hidden = false;
    strip.innerHTML = head + `<div class="g-hosts-list">${list.map(chipHTML).join("")}</div>`;
    for (const c of Array.from(strip.querySelectorAll<HTMLElement>(".g-hchip"))) {
      c.setAttribute("aria-expanded", c.dataset.host === openHost ? "true" : "false");
      if (focused && c.dataset.host === focused) c.focus();
    }
  }

  function renderSheet(): void {
    if (!sheet) return;
    const h = openHost ? find(openHost) : undefined;
    if (!h) {
      sheet.hidden = true;
      return;
    }
    const now = Date.now();
    const limits = (payload && payload.limits) || NO_LIMITS;
    let det: string;
    if (detail && detailFor === h.host) det = detailHTML(detail, now);
    else if (detailErr) det = `<p class="g-hs-sub">Could not load details: ${esc(detailErr)}</p>`;
    else det = `<p class="g-hs-sub">Loading details…</p>`;
    sheet.hidden = false;
    sheet.dataset.host = h.host;
    sheet.innerHTML = `<div class="g-hs-panel" role="dialog" aria-modal="false" aria-labelledby="g-hs-name">` +
      summaryHTML(h, limits, now) + `<div class="g-hs-detail">${det}</div></div>`;
  }

  function render(): void {
    renderBadge();
    strips.forEach(renderStrip);
    renderSheet();
  }

  async function loadDetail(name: string): Promise<void> {
    if (loading === name) return;
    loading = name;
    try {
      const r = await fetch(`/api/grimm/sessions/${encodeURIComponent(opts.sessionId)}/hosts/${encodeURIComponent(name)}`);
      const text = await r.text();
      const body = text ? JSON.parse(text) as GrimmHostDetail & { error?: string } : null;
      if (!r.ok || !body) throw new Error((body && body.error) || `HTTP ${r.status}`);
      if (openHost !== name) return;
      detail = body;
      detailFor = name;
      detailErr = "";
    } catch (e) {
      if (openHost !== name) return;
      detailErr = e instanceof Error ? e.message : String(e);
    } finally {
      if (loading === name) loading = "";
    }
    renderSheet();
  }

  function open(name: string, from?: HTMLElement | null): void {
    if (!find(name)) return;
    if (openHost !== name) {
      detail = null;
      detailFor = "";
      detailErr = "";
    }
    openHost = name;
    opener = from ?? null;
    render();
    const closeBtn = sheet ? sheet.querySelector<HTMLElement>(".g-hs-close") : null;
    if (closeBtn) closeBtn.focus();
    void loadDetail(name);
  }

  function close(): void {
    if (!openHost) return;
    openHost = "";
    detail = null;
    detailFor = "";
    detailErr = "";
    render();
    if (opener && typeof opener.focus === "function") opener.focus();
    opener = null;
  }

  if (!badge && !strips.length && !sheet) {
    return { update: () => {}, tick: () => {}, open: () => {}, close: () => {} };
  }

  if (badge) {
    badge.addEventListener("click", (e) => {
      e.stopPropagation();
      const name = badge.dataset.host || "";
      if (openHost === name) close();
      else open(name, badge);
    });
  }
  for (const strip of strips) {
    strip.addEventListener("click", (e) => {
      const t = e.target as Element | null;
      const chip = t && typeof t.closest === "function" ? t.closest<HTMLElement>(".g-hchip") : null;
      if (!chip || !chip.dataset.host) return;
      e.stopPropagation();
      if (openHost === chip.dataset.host) close();
      else open(chip.dataset.host, chip);
    });
  }
  if (sheet) {
    sheet.addEventListener("click", (e) => {
      const t = e.target as Element | null;
      if (t === sheet) { close(); return; } // the backdrop
      if (t && typeof t.closest === "function" && t.closest(".g-hs-close")) close();
    });
  }
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && openHost) {
      e.preventDefault();
      close();
    }
  });

  return {
    update(p) {
      const prev = openHost ? JSON.stringify(find(openHost) ?? null) : "";
      payload = p ?? null;
      if (openHost && !find(openHost)) {
        close();
        return;
      }
      render();
      // The open host changed: its lazy detail (queue, OOMs, agents) may have too.
      if (openHost && prev !== JSON.stringify(find(openHost) ?? null)) void loadDetail(openHost);
    },
    tick() {
      const h = openHost ? find(openHost) : undefined;
      const pill = h && sheet ? sheet.querySelector<HTMLElement>(".g-hs-age") : null;
      if (h && pill) pill.textContent = agePillText(h, Date.now());
    },
    open,
    close,
  };
}
