// The start-a-session form (/ with no session).

import { createGrimmSession } from "../api/grimm";
import { $, PROVIDER, errMsg } from "./dom";
import type { GrimmModelOption } from "./types";

export function bindNew(): void {
  const form = $<HTMLFormElement>("#g-new"); if (!form) return;
  const host = $<HTMLSelectElement>("#g-new-host");
  const list = $("#g-new-repos");
  const repo = $<HTMLInputElement>("#g-new-repo");
  if (!host || !list || !repo) return;
  const modelSel = $<HTMLSelectElement>("#g-new-model");
  const thinkWrap = $("#g-new-thinking-wrap");
  const thinkSel = $<HTMLSelectElement>("#g-new-thinking");
  // Speed: a Codex manager's service tier (Default, Fast = priority, Ultrafast), as in the
  // workflow editor; other providers take none.
  const speedWrap = $("#g-new-speed-wrap");
  const speedSel = $<HTMLSelectElement>("#g-new-speed");
  const syncSpeed = (): void => {
    if (!speedWrap || !speedSel) return;
    const codex = !!modelSel && modelSel.value.startsWith("codex/");
    if (!codex) speedSel.value = "";
    speedWrap.hidden = !codex;
  };
  const sbxCheck = $<HTMLInputElement>("#g-new-sandbox");
  const sbxHint = $("#g-new-sandbox-hint");
  const sbxImgWrap = $("#g-new-sandbox-image-wrap");
  const sbxImg = $<HTMLInputElement>("#g-new-sandbox-image");
  const syncSandbox = (): void => {
    if (!sbxCheck) return;
    const opt = host.selectedOptions[0];
    const avail = opt?.dataset.sandbox === "1";
    const defImg = opt?.dataset.sandboxImage || "intelligence-sandbox:latest";
    const sbxErr = opt?.dataset.sandboxError || "";
    sbxCheck.disabled = !avail;
    if (!avail) sbxCheck.checked = false;
    if (sbxImg) sbxImg.placeholder = defImg;
    if (sbxImgWrap) sbxImgWrap.hidden = !sbxCheck.checked;
    if (sbxHint) {
      if (avail) {
        sbxHint.hidden = true;
        sbxHint.textContent = "";
      } else {
        sbxHint.hidden = false;
        sbxHint.textContent = sbxErr ? `Docker sandbox unavailable on this host (${sbxErr}).` : "Docker sandbox unavailable on this host.";
      }
    }
  };
  if (sbxCheck) sbxCheck.addEventListener("change", () => { if (sbxImgWrap) sbxImgWrap.hidden = !sbxCheck.checked; });
  // The repository is the host's desk checkout unless the user typed another; a host without desk
  // leaves it blank to fill in.
  let auto = "";
  let currentModels: GrimmModelOption[] = [];
  const DEFAULT_THINKING = ["low", "medium", "high", "xhigh", "max"];
  const fillThinking = (): void => {
    if (!modelSel || !thinkWrap || !thinkSel) return;
    const val = modelSel.value;
    const prev = thinkSel.value;
    const picked = val
      ? currentModels.find((m) => `${m.provider}/${m.model}` === val)
      : currentModels.find((m) => m.provider === "claude" && m.model === "claude-opus-5-5");
    let levels: string[] = [];
    let defThinking = "";
    if (!val) {
      levels = picked && Array.isArray(picked.thinking) && picked.thinking.length ? picked.thinking : DEFAULT_THINKING;
      defThinking = picked?.defaultThinking || "";
    } else if (picked && picked.provider !== "antigravity" && Array.isArray(picked.thinking) && picked.thinking.length) {
      levels = picked.thinking;
      defThinking = picked.defaultThinking || "";
    }
    thinkSel.innerHTML = "";
    if (!levels.length) { thinkWrap.hidden = true; return; }
    const defOpt = document.createElement("option");
    defOpt.value = "";
    defOpt.textContent = defThinking ? `Default (${defThinking})` : "Default";
    thinkSel.append(defOpt);
    for (const lv of levels) {
      const o = document.createElement("option");
      o.value = lv; o.textContent = lv;
      thinkSel.append(o);
    }
    thinkSel.value = levels.includes(prev) ? prev : "";
    thinkWrap.hidden = false;
  };
  const fill = (): void => {
    const opt = host.selectedOptions[0];
    list.innerHTML = "";
    for (const r of (opt?.dataset.repos || "").split("\n").filter(Boolean)) { const o = document.createElement("option"); o.value = r; list.append(o); }
    const desk = opt?.dataset.desk || "";
    if (repo.value === auto) { repo.value = desk; auto = desk; }
    repo.placeholder = desk ? desk : "/path/to/repo";
    if (modelSel) {
      try { currentModels = JSON.parse(opt?.dataset.models || "[]") as GrimmModelOption[]; } catch (_) { currentModels = []; }
      modelSel.innerHTML = "";
      const def = document.createElement("option");
      def.value = "";
      def.textContent = "Default (Claude Opus 5.5)";
      modelSel.append(def);
      for (const m of currentModels) {
        const o = document.createElement("option");
        o.value = `${m.provider}/${m.model}`;
        o.textContent = `${PROVIDER[m.provider] || m.provider} · ${m.label || m.model}`;
        modelSel.append(o);
      }
      fillThinking();
    }
    syncSpeed();
    syncSandbox();
  };
  host.addEventListener("change", fill);
  if (modelSel) modelSel.addEventListener("change", () => { fillThinking(); syncSpeed(); });
  fill();
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const errEl = $("#g-new-error");
    const startBtn = $<HTMLButtonElement>("#g-new-start");
    if (errEl) errEl.textContent = "";
    if (startBtn) startBtn.disabled = true;
    try {
      let managerProvider = "", managerModel = "", managerThinking = "";
      if (modelSel && modelSel.value) {
        const slash = modelSel.value.indexOf("/");
        if (slash > 0) {
          managerProvider = modelSel.value.slice(0, slash);
          managerModel = modelSel.value.slice(slash + 1);
        }
      }
      if (thinkWrap && !thinkWrap.hidden && thinkSel) managerThinking = thinkSel.value;
      const managerServiceTier = speedWrap && !speedWrap.hidden && speedSel ? speedSel.value : "";
      const sandbox = !!(sbxCheck && sbxCheck.checked);
      const sandboxImage = sandbox && sbxImg ? sbxImg.value.trim() : "";
      const titleInput = $<HTMLInputElement>("#g-new-title");
      const baseInput = $<HTMLInputElement>("#g-new-base");
      const capInput = $<HTMLInputElement>("#g-new-cap");
      const r = await createGrimmSession({
        host: host.value, repo: repo.value.trim(), title: titleInput ? titleInput.value.trim() : "",
        base: baseInput ? baseInput.value.trim() : "", maxWorkers: capInput ? (parseInt(capInput.value, 10) || 0) : 0,
        managerProvider, managerModel, managerThinking, managerServiceTier, sandbox, sandboxImage,
      });
      if (r.url) location.href = r.url;
    } catch (err) {
      if (errEl) errEl.textContent = errMsg(err);
      if (startBtn) startBtn.disabled = false;
    }
  });
}
