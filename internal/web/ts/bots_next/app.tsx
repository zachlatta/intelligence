// The app's layout: the roster beside (on a phone, instead of) the chat, and what opens over them.

import { useEffect, useRef, type ReactNode } from "react";
import { AboutYou } from "./about";
import { Channels } from "./channels";
import { ChatPane } from "./chat";
import { Engine } from "./engine";
import { NeedsYou } from "./needsyou";
import { Reader } from "./reader";
import { Roster, Welcome } from "./roster";
import { NewBot } from "./studio";
import { cx, EngineContext, Link, useApp, useEngine } from "./ui";
import { Views } from "./views";
import { Workspace } from "./workspace";

// The bundle's names are short ones: these are what an error report (guard.tsx) says it failed in.
for (const [name, part] of Object.entries({ Layout, Roster, Views, NeedsYou, Channels, ChatPane, Reader, Workspace, NewBot, AboutYou })) {
  Object.defineProperty(part, "name", { value: name });
}

export function App({ engine }: { engine: Engine }): ReactNode {
  return <EngineContext value={engine}><Layout /></EngineContext>;
}

function Layout(): ReactNode {
  const engine = useEngine();
  const route = useApp((s) => s.route);
  const panes = useApp((s) => s.panes);
  const bot = useApp((s) => engine.botOf(s.route.bot, s.roster));
  const threadId = bot ? route.thread || bot.defaultThreadId : "";
  const inChat = route.bot !== "";
  const covered = inChat || route.about; // on a phone, by what is open
  useEffect(() => {
    // logins.js and hostalerts.js put what needs attention first: it stays there
    const alert = /^⚠ [^·]+ · /.exec(document.title)?.[0] ?? "";
    document.title = `${alert}${route.page || bot?.name || (route.channels ? "Channels" : route.about ? "About you" : "Bots")} · Intelligence`;
    document.body.dataset.view = covered || route.channel ? "chat" : "roster";
  }, [route.page, bot?.name, route.about, covered, route.channels, route.channel]);
  // the panes keep one order on the page: moving a pane would load its MCP Apps again
  const ordered = [...panes].sort((a, b) => (a.threadId < b.threadId ? -1 : 1));
  return (
    <div className="flex h-full">
      {route.channels && <Channels />}
      <Roster shown={!covered && !route.channels} hidden={route.channels} />
      <main hidden={route.channels} className={cx("absolute inset-0 min-w-0 flex-1 md:relative", !covered && "max-md:invisible")}>
        {ordered.map((p) => <ChatPane key={p.threadId} botId={p.botId} threadId={p.threadId} shown={p.threadId === threadId && !route.page} />)}
        {!covered && <Welcome />}
        {route.about && <AboutYou />}
        {inChat && !bot && <NotFound />}
        {bot && route.page && <Reader key={`${bot.id}/${route.page}`} bot={bot} name={route.page} />}
      </main>
      {bot && route.tab && !route.page && <Workspace key={bot.id} bot={bot} threadId={threadId} tab={route.tab} />}
      {route.creating && <NewBot onClose={() => engine.router.back({})} />}
      <Toast />
    </div>
  );
}

function NotFound(): ReactNode {
  return <div className="absolute inset-0 flex flex-col items-center justify-center gap-3 bg-bg"><p className="text-muted">There is no such bot.</p><Link to={{}} className="btn">Back to Bots</Link></div>;
}

function Toast(): ReactNode {
  const engine = useEngine();
  const toast = useApp((s) => s.toast);
  const button = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    // what was used is gone: the keyboard and a screen reader go on at the button
    if (!toast?.action) return;
    const t = setTimeout(() => {
      const at = document.activeElement;
      if (!at || at === document.body || at.closest("[inert], [hidden]")) button.current?.focus({ preventScroll: true });
    }, 50);
    return () => clearTimeout(t);
  }, [toast]);
  if (!toast) return null;
  const { action } = toast;
  return (
    <div popover="manual" ref={(el) => el?.showPopover?.()} role={toast.warn ? "alert" : "status"} data-toast onClick={() => engine.say("")}
      onMouseEnter={() => engine.holdToast(true)} onMouseLeave={() => engine.holdToast(false)} onKeyDown={() => engine.holdToast(true)} onBlur={() => engine.holdToast(false)}
      className={cx("fixed inset-x-0 bottom-auto top-[calc(4rem+env(safe-area-inset-top,0px))] m-auto w-fit max-w-[min(30rem,90vw)] rounded-xl border border-solid border-line-strong bg-panel px-4 py-2.5 text-[13.5px] shadow-md", toast.warn ? "text-red" : "text-fg")}>
      {!action ? toast.text : (
        <span className="flex items-center gap-3">
          <span id="toast-text" className="min-w-0">{toast.text}</span>
          <button ref={button} type="button" className="btn sm shrink-0" aria-describedby="toast-text" onClick={(e) => {
            e.stopPropagation();
            engine.say("");
            action.run();
          }}>{action.label}</button>
        </span>
      )}
    </div>
  );
}
