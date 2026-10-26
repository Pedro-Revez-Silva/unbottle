// Server events against a real React Query cache (run with `bun test unit`). No browser,
// server or network: each query function returns a promise the test settles by hand, so a
// "stale snapshot" is simulated by holding a read open while the event arrives, as in hosted
// CI where a PR's GitHub copy finished during the PR page's first load.
import { expect, test } from "bun:test";
import { QueryClient, QueryObserver } from "@tanstack/query-core";
import { applyLiveEvent } from "../src/lib/live";

type PR = { id: number; githubNumber: number };

// Same defaults as the app (main.tsx).
const client = () => new QueryClient({ defaultOptions: { queries: { staleTime: 10_000, refetchOnWindowFocus: false, retry: 1 } } });

// A query function whose answers the test releases one at a time.
function held() {
  const calls: { resolve: (v: PR) => void }[] = [];
  const fn = () => new Promise<PR>((resolve) => calls.push({ resolve }));
  return { fn, calls };
}

const settle = () => new Promise((r) => setTimeout(r, 0));

test("a PR event during the page's first load isn't lost to the read already running", async () => {
  const qc = client();
  const pr = held();
  const observer = new QueryObserver(qc, { queryKey: ["pr", 1], queryFn: pr.fn });
  const unsubscribe = observer.subscribe(() => {});
  expect(pr.calls).toHaveLength(1);
  // Publication finishes on the server while that first read is still on its way.
  void applyLiveEvent(qc, { type: "pr", pr: 1 });
  await settle();
  pr.calls[0].resolve({ id: 1, githubNumber: 0 }); // the stale snapshot arrives late
  await settle();
  expect(pr.calls).toHaveLength(2);
  pr.calls[1].resolve({ id: 1, githubNumber: 1 });
  await settle();
  expect(observer.getCurrentResult().data).toEqual({ id: 1, githubNumber: 1 });
  unsubscribe();
});

test("an event during a route loader's prefetch, before anything watches the PR", async () => {
  const qc = client();
  const pr = held();
  // main.tsx starts the PR read before the page component mounts.
  void qc.ensureQueryData({ queryKey: ["pr", 1], queryFn: pr.fn }).catch(() => {});
  void applyLiveEvent(qc, { type: "pr", pr: 1 });
  await settle();
  pr.calls[0].resolve({ id: 1, githubNumber: 0 });
  await settle();
  // The page mounts within the 10 s stale time; it must not trust the old answer.
  const observer = new QueryObserver(qc, { queryKey: ["pr", 1], queryFn: pr.fn });
  const unsubscribe = observer.subscribe(() => {});
  expect(pr.calls).toHaveLength(2);
  pr.calls[1].resolve({ id: 1, githubNumber: 1 });
  await settle();
  expect(observer.getCurrentResult().data).toEqual({ id: 1, githubNumber: 1 });
  unsubscribe();
});

test("shown data stays on screen while an older refetch is replaced", async () => {
  const qc = client();
  const pr = held();
  qc.setQueryData(["pr", 1], { id: 1, githubNumber: 0 });
  const observer = new QueryObserver(qc, { queryKey: ["pr", 1], queryFn: pr.fn, staleTime: 0 });
  const seen: (PR | undefined)[] = [];
  const unsubscribe = observer.subscribe((r) => seen.push(r.data));
  expect(pr.calls).toHaveLength(1); // mounting a stale query refetches
  void applyLiveEvent(qc, { type: "pr", pr: 1 });
  await settle();
  pr.calls[0].resolve({ id: 1, githubNumber: 0 });
  pr.calls[1].resolve({ id: 1, githubNumber: 1 });
  await settle();
  // Never undefined: the page (and any draft in it) stays mounted throughout.
  expect(seen.every((d) => d !== undefined)).toBe(true);
  expect(observer.getCurrentResult().data).toEqual({ id: 1, githubNumber: 1 });
  unsubscribe();
});

test("an event cancels only the reads it names", async () => {
  const qc = client();
  const other = held();
  const status = held();
  const a = new QueryObserver(qc, { queryKey: ["pr", 2], queryFn: other.fn }).subscribe(() => {});
  const b = new QueryObserver(qc, { queryKey: ["walkthrough", 1], queryFn: status.fn }).subscribe(() => {});
  void applyLiveEvent(qc, { type: "pr", pr: 1 });
  await settle();
  // PR 2 and PR 1's walkthrough keep their single running read.
  expect(other.calls).toHaveLength(1);
  expect(status.calls).toHaveLength(1);
  expect(qc.getQueryState(["pr", 2])?.fetchStatus).toBe("fetching");
  expect(qc.getQueryState(["walkthrough", 1])?.fetchStatus).toBe("fetching");
  a();
  b();
});
