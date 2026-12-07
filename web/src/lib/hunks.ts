import { useCallback, useEffect, useRef, useState } from "react";
import { api, type Line, type Range } from "./api";

// Lazily loads hunk bodies for the rows currently on screen, batching requests so
// scrolling through a 100k-line diff costs a handful of round trips.
export function useHunkLines(prId: number, range: Range, rangeKey: string) {
  return useLineLoader((ids) => api.hunks(prId, ids, range), rangeKey, { holdFailed: true });
}

export function useLineLoader(load: (ids: string[]) => Promise<Record<string, Line[]>>, rangeKey: string, { holdFailed = false } = {}) {
  const loader = useRef(load);
  loader.current = load;
  const [lines, setLines] = useState<Map<string, Line[]>>(() => new Map());
  const [failed, setFailedState] = useState<ReadonlySet<string>>(() => new Set());
  const [absent, setAbsent] = useState<ReadonlySet<string>>(() => new Set());
  const failedNow = useRef<ReadonlySet<string>>(failed);
  const setFailed = useCallback((next: (prev: ReadonlySet<string>) => ReadonlySet<string>) => {
    failedNow.current = next(failedNow.current);
    setFailedState(failedNow.current);
  }, []);
  const requested = useRef(new Set<string>());
  const queue = useRef(new Set<string>());
  const timer = useRef<number | null>(null);
  // Bumped when the range changes: a flush scheduled or in flight for the previous range
  // must neither send the new range's hunk IDs with the old range nor store its answer.
  const generation = useRef(0);

  useEffect(() => {
    generation.current++;
    if (timer.current != null) window.clearTimeout(timer.current);
    timer.current = null;
    setLines(new Map());
    setFailed(() => new Set());
    setAbsent(new Set());
    requested.current = new Set();
    queue.current = new Set();
    return () => {
      generation.current++;
      if (timer.current != null) window.clearTimeout(timer.current);
      timer.current = null;
    };
  }, [rangeKey]);

  const flush = useCallback(async () => {
    timer.current = null;
    const gen = generation.current;
    const ids = [...queue.current];
    queue.current.clear();
    for (let i = 0; i < ids.length; i += 200) {
      const batch = ids.slice(i, i + 200);
      try {
        const res = await loader.current(batch);
        if (gen !== generation.current) return;
        setLines((prev) => {
          const next = new Map(prev);
          for (const [id, l] of Object.entries(res)) next.set(id, l);
          return next;
        });
        if (!holdFailed) continue;
        const missing = batch.filter((id) => !Object.hasOwn(res, id));
        missing.forEach((id) => requested.current.delete(id));
        setFailed((prev) => settle(prev, batch, missing));
        setAbsent((prev) => settle(prev, batch, missing));
      } catch {
        if (gen !== generation.current) return;
        batch.forEach((id) => requested.current.delete(id));
        if (holdFailed) setFailed((prev) => new Set([...prev, ...batch]));
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [rangeKey, holdFailed]);

  const request = useCallback(
    (ids: string[]) => {
      let added = false;
      for (const id of ids) {
        if (requested.current.has(id) || (holdFailed && failedNow.current.has(id)) || id.startsWith("file:")) continue;
        requested.current.add(id);
        queue.current.add(id);
        added = true;
      }
      if (added && timer.current == null) timer.current = window.setTimeout(flush, 0);
    },
    [flush, holdFailed],
  );

  const retry = useCallback(() => {
    const ids = [...failedNow.current];
    setFailed(() => new Set());
    setAbsent(new Set());
    request(ids);
  }, [setFailed, request]);

  return { lines, request, failed, absent, retry };
}

function settle(prev: ReadonlySet<string>, answered: string[], missing: string[]): ReadonlySet<string> {
  if (!missing.length && !answered.some((id) => prev.has(id))) return prev;
  const next = new Set([...prev].filter((id) => !answered.includes(id)));
  for (const id of missing) next.add(id);
  return next;
}
