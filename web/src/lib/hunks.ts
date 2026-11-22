import { useCallback, useEffect, useRef, useState } from "react";
import { api, type Line, type Range } from "./api";

// Lazily loads hunk bodies for the rows currently on screen, batching requests so
// scrolling through a 100k-line diff costs a handful of round trips.
export function useHunkLines(prId: number, range: Range, rangeKey: string) {
  return useLineLoader((ids) => api.hunks(prId, ids, range), rangeKey);
}

export function useLineLoader(load: (ids: string[]) => Promise<Record<string, Line[]>>, rangeKey: string) {
  const loader = useRef(load);
  loader.current = load;
  const [lines, setLines] = useState<Map<string, Line[]>>(() => new Map());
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
    requested.current = new Set();
    queue.current = new Set();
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
      } catch {
        if (gen !== generation.current) return;
        batch.forEach((id) => requested.current.delete(id));
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [rangeKey]);

  const request = useCallback(
    (ids: string[]) => {
      let added = false;
      for (const id of ids) {
        if (requested.current.has(id) || id.startsWith("file:")) continue;
        requested.current.add(id);
        queue.current.add(id);
        added = true;
      }
      if (added && timer.current == null) timer.current = window.setTimeout(flush, 30);
    },
    [flush],
  );

  return { lines, request };
}
