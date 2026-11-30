// providerPickers turns a form's model and mode fields into choices from the host's provider
// catalog (#provider-catalog), each with "other…" for a name the catalog does not list, and offers
// the chosen model's thinking levels. A provider whose catalog has no models (or modes) keeps free
// text. The text inputs stay the fields' values: a choice writes its id into them. blank names the
// empty choice ("default" adds which one it is).

interface CatalogItem {
  id: string;
  label?: string;
  description?: string;
  default?: boolean;
  thinking?: string[];
  defaultThinking?: string;
}

interface ProviderEntry {
  models?: CatalogItem[];
  modes?: CatalogItem[];
  defaultMode?: string;
}

type ProviderCatalog = Record<string, ProviderEntry>;

export function providerPickers(form: HTMLFormElement, blank: string): void {
  const catalogEl = document.getElementById("provider-catalog");
  const catalog: ProviderCatalog = (JSON.parse(catalogEl?.textContent || "null") as ProviderCatalog | null) || {};
  const OTHER = "\u0000other";
  const { defaultProvider, defaultModel, defaultMode } = form.dataset;
  const named = blank === "default";

  const providerSelect = form.elements.namedItem("provider") as HTMLSelectElement;
  const thinkingSelect = form.elements.namedItem("thinking") as HTMLSelectElement;
  const modelInput = form.elements.namedItem("model") as HTMLInputElement;
  const modeInput = form.elements.namedItem("mode") as HTMLInputElement;

  const genericThinking = [...thinkingSelect.options].map((o) => o.value).filter(Boolean);
  const pickers: Record<"model" | "mode", { input: HTMLInputElement; select: HTMLSelectElement; label: HTMLLabelElement | null }> =
    {} as Record<"model" | "mode", { input: HTMLInputElement; select: HTMLSelectElement; label: HTMLLabelElement | null }>;

  const option = (select: HTMLSelectElement, value: string, text: string, title?: string): void => {
    const o = document.createElement("option");
    o.value = value;
    o.textContent = text;
    if (title) o.title = title;
    select.append(o);
  };

  for (const [name, input] of [
    ["model", modelInput],
    ["mode", modeInput],
  ] as const) {
    const select = document.createElement("select");
    select.id = input.id + "-pick";
    select.setAttribute("aria-label", name);
    input.before(select);
    select.addEventListener("change", () => {
      const other = select.value === OTHER;
      input.hidden = !other;
      input.value = other ? "" : select.value;
      if (other) input.focus();
      if (name === "model") thinking();
    });
    pickers[name] = { input, select, label: input.labels?.[0] ?? null };
  }
  modelInput.addEventListener("input", () => thinking());

  // fill offers items (each {id, label, description}) for one field, with current chosen: an id
  // not among them is "other…" with its text shown.
  function fill(name: "model" | "mode", items: CatalogItem[] | undefined, def: string | undefined, current: string): void {
    const { input, select, label } = pickers[name];
    if (!items || !items.length) {
      select.hidden = true;
      input.hidden = false;
      input.value = current;
      input.style.marginTop = "";
      if (label) label.htmlFor = input.id;
      return;
    }
    if (label) label.htmlFor = select.id;
    select.replaceChildren();
    const d = items.find((i) => i.id === def);
    option(select, "", named && d ? blank + " · " + (d.label || d.id) : blank);
    for (const i of items) {
      option(select, i.id, i.label || i.id, [i.id, i.description].filter(Boolean).join(" · "));
    }
    option(select, OTHER, "other…");
    const known = current === "" || items.some((i) => i.id === current);
    select.value = known ? current : OTHER;
    select.hidden = false;
    input.hidden = known;
    input.value = current;
    input.style.marginTop = ".4rem"; // under its picker
  }

  // thinking offers the levels of the chosen model (the provider's default model when none is
  // chosen), keeping the chosen level while the model has it.
  function thinking(): void {
    const p = catalog[providerSelect.value] || {};
    const models = p.models || [];
    const id = modelInput.value.trim();
    const m = id ? models.find((x) => x.id === id) : models.find((x) => x.default);
    const levels = m && m.thinking && m.thinking.length ? m.thinking : genericThinking;
    const current = thinkingSelect.value;
    thinkingSelect.replaceChildren();
    option(thinkingSelect, "", named && m && m.defaultThinking ? blank + " · " + m.defaultThinking : blank);
    for (const l of levels) option(thinkingSelect, l, l);
    thinkingSelect.value = levels.includes(current) ? current : "";
  }

  // provider fills the pickers for the chosen provider: the form's own values at first, then (model
  // and mode names belong to a provider) the fleet's defaults for the default provider, else none.
  function provider(initial: boolean): void {
    const p = catalog[providerSelect.value] || {};
    const def = providerSelect.value === defaultProvider;
    const model = initial ? modelInput.value : def ? defaultModel || "" : "";
    const mode = initial ? modeInput.value : def ? defaultMode || "" : "";
    fill("model", p.models, ((p.models || []).find((m) => m.default) || {}).id, model);
    fill("mode", p.modes, p.defaultMode, mode);
    thinking();
  }

  providerSelect.addEventListener("change", () => provider(false));
  provider(true);
}
