import { afterEach, expect, test } from "bun:test";
import { LiveRefetch, onChangesEvent, refreshGap, standingLabel, standingOf, type LiveClock } from "../src/lib/changes";
import { applyLiveEvent } from "../src/lib/live";
import { QueryClient } from "@tanstack/query-core";

function manual() {
  let now = 0;
  let hidden = false;
  let seq = 0;
  const timers = new Map<number, { at: number; fn: () => void }>();
  const clock: LiveClock = {
    now: () => now,
    hidden: () => hidden,
    later: (fn, ms) => (timers.set(++seq, { at: now + ms, fn }), seq),
    cancel: (h) => void timers.delete(h as number),
  };
  return {
    clock,
    hide: (v: boolean) => void (hidden = v),
    async advance(ms: number) {
      now += ms;
      for (const [id, t] of [...timers].sort((a, b) => a[1].at - b[1].at)) {
        if (t.at <= now && timers.has(id)) {
          timers.delete(id);
          t.fn();
        }
      }
      await new Promise((r) => setTimeout(r, 0));
    },
  };
}

function counting() {
  const calls: (() => void)[] = [];
  return { calls, fn: () => new Promise<void>((resolve) => calls.push(resolve)) };
}

const flush = () => new Promise((r) => setTimeout(r, 0));

test("a burst of events becomes one refetch now and one after the gap, never one per event", async () => {
  const m = manual();
  const r = counting();
  const live = new LiveRefetch(r.fn, { poll: 5000, gap: 1500 }, m.clock);
  await m.advance(2000);
  for (let i = 0; i < 100; i++) live.event();
  expect(r.calls).toHaveLength(1);
  r.calls[0]();
  await flush();
  for (let i = 0; i < 100; i++) live.event();
  await m.advance(1000);
  expect(r.calls).toHaveLength(1);
  await m.advance(600);
  expect(r.calls).toHaveLength(2);
  r.calls[1]();
  await flush();
  expect(r.calls).toHaveLength(2);
});

test("an event while a refetch is running is answered by one more refetch after it", async () => {
  const m = manual();
  const r = counting();
  const live = new LiveRefetch(r.fn, { poll: 5000, gap: 0 }, m.clock);
  live.event();
  live.event();
  live.event();
  expect(r.calls).toHaveLength(1);
  r.calls[0]();
  await flush();
  expect(r.calls).toHaveLength(2);
});

test("nothing is fetched while hidden, by events or the poll; becoming visible catches up once", async () => {
  const m = manual();
  const r = counting();
  const live = new LiveRefetch(r.fn, { poll: 5000, gap: 1500 }, m.clock);
  m.hide(true);
  for (let t = 0; t < 30; t++) {
    await m.advance(1000);
    live.tick();
    live.event();
  }
  expect(r.calls).toHaveLength(0);
  m.hide(false);
  live.visible();
  expect(r.calls).toHaveLength(1);
});

test("the poll refetches once per interval while visible, and stop ends it", async () => {
  const m = manual();
  const r = counting();
  const live = new LiveRefetch(async () => void r.calls.push(() => {}), { poll: 5000, gap: 1500 }, m.clock);
  for (let t = 0; t < 12; t++) {
    await m.advance(1000);
    live.tick();
  }
  expect(r.calls).toHaveLength(2);
  live.stop();
  for (let t = 0; t < 12; t++) {
    await m.advance(1000);
    live.tick();
    live.event();
  }
  expect(r.calls).toHaveLength(2);
});

test("a changes event reaches the subscribed views without invalidating any query", async () => {
  const qc = new QueryClient();
  qc.setQueryData(["changes", "atlas", "index", "main"], { changes: [] });
  let heard = 0;
  const unsubscribe = onChangesEvent(() => heard++);
  await applyLiveEvent(qc, { type: "changes" });
  expect(heard).toBe(1);
  expect(qc.getQueryState(["changes", "atlas", "index", "main"])?.isInvalidated).toBe(false);
  unsubscribe();
  await applyLiveEvent(qc, { type: "changes" });
  expect(heard).toBe(1);
});

test("a checks event refreshes change views too, so a required check's report reaches the change page", async () => {
  const qc = new QueryClient();
  qc.setQueryData(["status", 7], { blockers: [] });
  let heard = 0;
  const unsubscribe = onChangesEvent(() => heard++);
  await applyLiveEvent(qc, { type: "checks" });
  unsubscribe();
  expect(heard).toBe(1);
  expect(qc.getQueryState(["status", 7])?.isInvalidated).toBe(true);
});

test("a protection event refreshes PR status, so a rule edited meanwhile reaches an open merge or land dialog; other repository events leave it", async () => {
  const qc = new QueryClient();
  qc.setQueryData(["status", 7], { blockers: [] });
  await applyLiveEvent(qc, { type: "repos" });
  expect(qc.getQueryState(["status", 7])?.isInvalidated).toBe(false);
  let heard = 0;
  const unsubscribe = onChangesEvent(() => heard++);
  await applyLiveEvent(qc, { type: "protection" });
  unsubscribe();
  expect(qc.getQueryState(["status", 7])?.isInvalidated).toBe(true);
  expect(heard).toBe(1);
});

test("the state a newcomer reads first", () => {
  expect(standingOf({ landable: true, blockers: [] })).toBe("ready");
  expect(standingOf({ landable: false, blockers: ["protected_branch", "conflict"] })).toBe("conflict");
  expect(standingOf({ landable: false, blockers: ["protected_branch", "nothing_to_land"] })).toBe("nothing_to_land");
  expect(standingLabel("conflict", "main")).toBe("Conflicts with main");
  expect(standingLabel("protected_branch", "main")).toBe("Blocked by branch protection");
  expect(standingLabel("nothing_to_land", "main")).toBe("Nothing to land yet");
  expect(standingLabel("ready", "main")).toBe("Ready to land");
  expect(standingOf({ landable: false, blockers: ["review_not_ready", "review_outdated"] })).toBe("review_outdated");
  expect(standingOf({ landable: false, blockers: ["review_not_ready", "conflict"] })).toBe("conflict");
  expect(standingLabel("review_outdated", "main")).toBe("Review is behind the change");
  expect(standingLabel("review_not_ready", "main")).toBe("Review not ready to land");
  expect(standingOf({ landable: false, blockers: ["checks_required"] })).toBe("checks_required");
  expect(standingOf({ landable: false, blockers: ["checks_required", "protected_branch"] })).toBe("protected_branch");
  expect(standingOf({ landable: false, blockers: ["checks_required", "conflict"] })).toBe("conflict");
  expect(standingLabel("checks_required", "main")).toBe("Waiting for required checks");
});

const realFetch = globalThis.fetch;
afterEach(() => {
  globalThis.fetch = realFetch;
});

function serve(pages: ((url: URL) => unknown)[]) {
  const urls: URL[] = [];
  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = new URL(String(input), "http://unbottle.test");
    urls.push(url);
    const body = pages[Math.min(urls.length - 1, pages.length - 1)](url);
    return new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });
  }) as typeof fetch;
  return urls;
}

const status = (landable: boolean) => ({ upToDate: true, mergeable: landable, conflictCount: landable ? 0 : 1, overlapCount: 0, landable, blockers: landable ? [] : ["conflict"] });
const row = (id: string, title: string, landable = true) => ({
  id, title, target: "main", owner: { id: 1, name: "Ada" }, isOwner: false, state: "open", head: `h-${id}`, saves: 1,
  createdAt: "2026-11-22T10:00:00.000Z", updatedAt: "2026-11-22T10:00:00.000Z", touched: 1, paths: [`${id}.md`], pathsTruncated: false, status: status(landable),
});
const summary = { target: "main", open: 2, landedLastHour: 0, targets: [], files: [], filesNext: null, landed: [] };

test("a refresh asks for the whole index again, page by page", async () => {
  const urls = serve([
    (u) => (u.searchParams.get("before") ? { changes: [row("b", "Beta")], nextBefore: null, summary } : { changes: [row("a", "Alpha")], nextBefore: "a", summary }),
  ]);
  const { changesApi } = await import("../src/lib/changes");
  const first = await changesApi.index("atlas", "main");
  const again = await changesApi.index("atlas", "main");
  expect(first.changes.map((c) => c.id)).toEqual(["a", "b"]);
  expect(again.changes.map((c) => c.id)).toEqual(["a", "b"]);
  expect(urls.map((u) => [u.searchParams.get("view"), u.searchParams.get("before"), u.searchParams.has("since")])).toEqual([
    ["index", null, false],
    ["index", "a", false],
    ["index", null, false],
    ["index", "a", false],
  ]);
});

test("refreshes are spaced by the size of the index", () => {
  expect([0, 1, 1000, 1001, 2000, 2001, 5000, 6000, 6001, 100_000].map(refreshGap)).toEqual([
    5000, 5000, 5000, 10_000, 10_000, 15_000, 25_000, 30_000, 30_000, 30_000,
  ]);
});

test("no read leaves while the tab is hidden; it goes when the tab is shown", async () => {
  const urls = serve([() => ({ changes: [], nextBefore: null, summary, touching: ["a"] })]);
  const listeners = new Set<() => void>();
  const fake = {
    visibilityState: "hidden",
    addEventListener: (_: string, fn: () => void) => void listeners.add(fn),
    removeEventListener: (_: string, fn: () => void) => void listeners.delete(fn),
  };
  (globalThis as { document?: unknown }).document = fake;
  try {
    const { changesApi } = await import("../src/lib/changes");
    const pending = changesApi.lookup("atlas", "main", { touching: "a" });
    await new Promise((r) => setTimeout(r, 20));
    expect(urls).toHaveLength(0);
    fake.visibilityState = "visible";
    for (const fn of [...listeners]) fn();
    expect((await pending).touching).toEqual(["a"]);
    expect(urls).toHaveLength(1);
    expect(listeners.size).toBe(0);
  } finally {
    delete (globalThis as { document?: unknown }).document;
  }
});
