// The app's three views, one tap apart: the bots' chats, Channels, and what needs the reader.

import type { ReactNode } from "react";
import { needKey } from "./needs";
import { cx, Link, useApp, useEngine } from "./ui";

export function Views({ className }: { className?: string }): ReactNode {
  const engine = useEngine();
  const at = useApp((s) => (s.route.channels ? "channels" : s.route.needs ? "needs" : "bots"));
  const needs = useApp((s) => Math.max(0, s.needs.recent - s.needs.items.filter((n) => !n.older && s.settled[needKey(n)]).length));
  const topics = useApp((s) => s.needs.items.filter((n) => n.kind === "topic").length);
  const views = [
    { key: "bots", name: "Bots", to: {}, count: 0, what: "" },
    { key: "channels", name: "Channels", to: { channels: true }, count: topics, what: `${topics} ${topics === 1 ? "topic waits" : "topics wait"} on you` },
    { key: "needs", name: "Needs you", to: { needs: true }, count: needs, what: String(needs) },
  ];
  return (
    <div role="navigation" aria-label="Views" data-views className={cx("flex shrink-0 rounded-full bg-raised p-0.5", className)}>
      {views.map((v) => (
        <Link key={v.key} to={v.to} current={at === v.key} label={v.count ? `${v.name}, ${v.what}` : v.name} onGo={() => engine.haptics.play("tick")}
          className={cx("tap flex min-w-0 flex-auto items-center justify-center gap-1 whitespace-nowrap rounded-full px-2 py-1 text-[13px] font-medium no-underline", at === v.key ? "bg-panel text-fg shadow-sm hover:text-fg" : "text-muted hover:text-fg")}>
          {v.name}
          {v.count > 0 && <span data-view-count={v.key} className="text-[11.5px] font-bold tabular-nums text-orange">{v.count}</span>}
        </Link>
      ))}
    </div>
  );
}
