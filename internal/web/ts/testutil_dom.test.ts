import { expect, test } from "bun:test";
import { createElement, useEffect } from "react";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import { unstable_NormalPriority, unstable_scheduleCallback } from "scheduler";
import { installDom } from "./testutil/dom.ts";

// React's scheduler stops after 5 ms of work and goes on in a later macrotask, so with these ahead of
// it, what an unmount queues still waits when the page is cleaned up. React's part of it reads
// window.event: run after the page is gone, it throws "ReferenceError: window is not defined".
test("a page is there until React has done what the unmount of a root queued", async () => {
  const dom = installDom();
  const seen: string[] = [];
  const busy = (): void => {
    const end = performance.now() + 6;
    while (performance.now() < end) { /* at work */ }
  };
  const Shown = (): null => {
    useEffect(() => () => {});
    return null;
  };
  const root = createRoot(document.createElement("div"));
  for (let i = 0; i < 5; i++) unstable_scheduleCallback(unstable_NormalPriority, busy);
  flushSync(() => root.render(createElement(Shown)));
  flushSync(() => root.unmount());
  unstable_scheduleCallback(unstable_NormalPriority, () => { seen.push(typeof window); }); // after what the unmount queued
  await dom.cleanup();
  expect([seen, typeof window]).toEqual([["object"], "undefined"]);
});
