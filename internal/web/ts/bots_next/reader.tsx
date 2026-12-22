// A living page on its own, over the chat. Its HTML is the server's: it comes in a <template> in
// the page's own address, which this fetches when the app moves here without loading it.

import { useEffect, useState, type ReactNode } from "react";
import type { BotRosterRow } from "../api/types.gen";
import { Engine } from "./engine";
import { Html } from "./message";
import { routeURL } from "./router";
import { IconButton, Link, Time, useApp, useEngine } from "./ui";
import { opening } from "./workspace_data";

interface Page {
  html: string;
  path: string;
  revision: string;
  updatedAt: string;
  updatedBy: string;
  origin: string;
  untrusted: boolean; // an external agent wrote it last
}

const seen = new Map<string, Page>(); // shown at once when opened again, then brought up to date

export function pageFrom(doc: Document): Page | null {
  const t = doc.querySelector<HTMLTemplateElement>("template#bots-next-page");
  if (!t) return null;
  const d = t.dataset;
  return { html: t.innerHTML, path: d.path ?? "", revision: d.revision ?? "", updatedAt: d.updatedAt ?? "", updatedBy: d.updatedBy ?? "", origin: d.origin ?? "", untrusted: d.untrusted === "true" };
}

export function Reader({ bot, name }: { bot: BotRosterRow; name: string }): ReactNode {
  const engine = useEngine();
  const url = routeURL({ bot: bot.id, page: name });
  const [page, setPage] = useState<Page | null>(() => {
    const own = document.querySelector<HTMLTemplateElement>("template#bots-next-page");
    return seen.get(url) ?? (own?.dataset.name === name && own.dataset.bot === bot.id ? pageFrom(document) : null);
  });
  const [problem, setProblem] = useState("");
  // a turn that ends, or a message, may mean the bot rewrote it
  const stamp = useApp((s) => {
    const b = s.roster.find((x) => x.id === bot.id);
    return b ? `${b.label} ${b.lastMessageAt}` : "";
  });
  useEffect(() => {
    let live = true;
    void (async () => {
      try {
        const r = await fetch(url, { credentials: "same-origin" });
        if (r.status === 404) throw new Error("This page is not here any more.");
        const got = r.ok ? pageFrom(new DOMParser().parseFromString(await r.text(), "text/html")) : null;
        if (!got) throw new Error("Could not load the page.");
        seen.set(url, got);
        if (live) {
          setPage(got);
          setProblem("");
        }
      } catch (err) {
        if (live) setProblem(err instanceof Error ? err.message : String(err));
      }
    })();
    return () => {
      live = false;
    };
  }, [url, stamp]);
  const ref = Engine.refOf(bot);
  return (
    <section aria-label={`Page ${name}`} data-reader={name} className="absolute inset-0 flex flex-col bg-bg">
      <header className="flex min-h-[52px] shrink-0 items-center gap-1.5 border-0 border-b border-solid border-line px-1.5 pt-[env(safe-area-inset-top,0px)] md:px-3">
        <IconButton icon="back" label={`Back to ${bot.name}`} onClick={() => engine.router.back({ bot: ref })} />
        <div className="min-w-0 flex-1"><h1 className="truncate text-[17px] font-semibold leading-tight">{name}</h1>
          <p className="meta truncate">{page && <>updated <Time at={page.updatedAt} /> · rev {page.revision} · <span className={page.untrusted ? "font-medium text-orange" : ""} title={`who wrote it last: ${page.updatedBy}`}>by {page.origin}</span></>}</p></div>
        {page && !bot.archived && <button type="button" className="btn sm" onClick={() => {
          opening.path = page.path;
          engine.router.go({ bot: ref, tab: "pages" });
        }}>Edit</button>}
        <Link to={{ bot: ref, tab: "pages" }} className="btn sm">All pages</Link>
      </header>
      <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain">
        <article className="mx-auto max-w-[46rem] px-4 py-6 pb-[calc(1.5rem+env(safe-area-inset-bottom,0px))] md:px-6">
          {problem && <p role="alert" className="text-red">{problem}</p>}
          {page ? <Html html={page.html} className="text-base" /> : !problem && <p className="text-muted">Loading…</p>}
        </article>
      </div>
    </section>
  );
}
