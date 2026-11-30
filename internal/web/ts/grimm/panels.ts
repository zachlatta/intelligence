// The left column (a sheet on phones and tablets): plan headroom and standing directives.

import { $, PROVIDER, api, el, errMsg, esc, provClass, shortModelName, shortPlanReason, shortTime, sql } from "./dom";
import { S, isArchived, toast } from "./state";
import type { GrimmQuotaCandidate } from "./types";

// ---------- plans ----------
export function renderQuota(): void {
  const list = $("#g-quota");
  if (!list) return;
  const cands = S.quota || [];
  if (!cands.length) { list.innerHTML = '<p class="muted small">No plans on this host: add models to a model group on <a href="/usage">Plans</a>.</p>'; return; }
  list.innerHTML = "";
  let shown = false;
  for (const c of cands) {
    const next = !!(c.eligible && !shown); if (next) shown = true;
    const rem = c.remaining_pct == null ? null : +c.remaining_pct;
    const exp = c.expected_remaining_pct == null ? null : +c.expected_remaining_pct;
    const prov = PROVIDER[c.provider] || c.provider;
    const mod = shortModelName(c.model, "").replace(/-(medium|high|low|max|minimal)$/i, "");
    const acctShort = String(c.login || "").split("@")[0] ?? "";
    const scorePart = c.eligible
      ? `score ${c.score == null ? "n/a" : (c.score >= 0 ? "+" : "") + (+c.score).toFixed(1)}${c.spread_penalty ? ` (−${(+c.spread_penalty).toFixed(0)} spread)` : ""}${c.live_workers ? ` · ${c.live_workers} hired` : ""}`
      : (c.reason || "ineligible");
    const tip = `${prov} · ${c.model}${c.thinking ? " (" + c.thinking + ")" : ""} · ${c.login} · ${c.long_window}\nRemaining ${rem == null ? "n/a" : rem.toFixed(0) + "%"}${exp == null ? "" : " (pace " + exp.toFixed(0) + "%)"} · ${scorePart}`;
    const tail = c.eligible
      ? (acctShort ? ` <span class="g-q-sub">${esc(acctShort)}</span>` : "")
      : ` <span class="why">${esc(shortPlanReason(c.reason))}</span>`;
    const node = el("div", `g-q g-qrow ${provClass(c.provider)}${next ? " next" : ""}${c.eligible ? "" : " skip"}`,
      `<span class="g-dot"></span>` +
      `<span class="g-q-nm">${esc(prov)} · ${esc(mod)}${next ? '<span class="g-next">NEXT</span>' : ""}${tail}</span>` +
      `<span class="g-bar-meter"><i style="width:${Math.max(0, Math.min(100, rem ?? 0))}%"></i>${exp == null ? "" : `<b style="left:calc(${Math.max(0, Math.min(100, exp))}% - 1px)"></b>`}</span>` +
      `<span class="g-pct">${rem == null ? "n/a" : rem.toFixed(0) + "%"}</span>`);
    node.title = tip;
    list.append(node);
  }
  const topElig = cands.find((c) => c.eligible && c.remaining_pct != null);
  const moreQuotaVal = $("#g-more-quota-val");
  if (moreQuotaVal) moreQuotaVal.textContent = topElig ? `${Number(topElig.remaining_pct).toFixed(0)}% rem` : "";
  const quotaMeta = $("#g-quota-meta");
  if (quotaMeta) quotaMeta.textContent = `${S.session.host || "host"} · ${shortTime(new Date().toISOString())} · hover a row for score and account`;
}

// ---------- directives, bus ----------
export function renderDirectives(): void {
  const ol = $("#g-directives");
  if (!ol) return;
  ol.innerHTML = "";
  const moreDirVal = $("#g-more-directives-val");
  if (moreDirVal) moreDirVal.textContent = S.directives.length ? String(S.directives.length) : "";
  const archived = isArchived();
  for (const d of S.directives) {
    const li = el("li"); li.value = d.seq; li.textContent = d.text;
    if (!archived) {
      const b = el("button", "", "×"); b.type = "button"; b.title = `Remove directive ${d.seq}`; b.setAttribute("aria-label", `Remove directive ${d.seq}`);
      b.addEventListener("click", async () => {
        if (!confirm(`Remove directive ${d.seq}?\n\n${d.text}`)) return;
        try { await api("DELETE", `/api/grimm/sessions/${S.id}/directives/${d.seq}`); } catch (e) { toast(errMsg(e), true); }
      });
      li.append(b);
    }
    ol.append(li);
  }
}



// bindPanels wires Plans' refresh and the directive form.
export function bindPanels(): void {
  $("#g-quota-refresh")?.addEventListener("click", async () => {
    const meta = $("#g-quota-meta"); if (meta) meta.textContent = "Refreshing…";
    try {
      const rows = await sql(`SELECT to_jsonb(q) FROM grimm_quota q WHERE session_id = '${S.id}' ORDER BY eligible DESC, score DESC NULLS LAST, provider, model, login`);
      S.quota = rows.map((r) => r[0] as GrimmQuotaCandidate); renderQuota();
    } catch (e) { toast(errMsg(e), true); }
  });
  $("#g-directive-form")?.addEventListener("submit", async (e) => {
    e.preventDefault();
    const box = $<HTMLInputElement>("#g-directive-input");
    if (!box) return;
    const v = box.value.trim(); if (!v) return;
    try { await api("POST", `/api/grimm/sessions/${S.id}/directives`, { text: v }); box.value = ""; } catch (err) { toast(errMsg(err), true); }
  });
}
