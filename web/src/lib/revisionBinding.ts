import { useEffect, useState } from "react";

export type ContentProblem = { message: string; retry: () => void; retrying: boolean };
export type ShownContent = { revision: string | null; head: string | null; problem: ContentProblem | null; wantLines: (want: boolean) => void };

type Binding = { openedAt: string; bound: string | null };

const begin = (latest: string, shown: string | null): Binding => ({ openedAt: latest, bound: shown === latest ? shown : null });

export function useRevisionBinding(latest: string, shown: string | null, startOpen: boolean) {
  const [binding, setBinding] = useState<Binding | null>(() => (startOpen ? begin(latest, shown) : null));
  useEffect(() => {
    if (binding && binding.bound === null && binding.openedAt === latest && shown === latest) setBinding({ openedAt: latest, bound: shown });
  }, [binding, latest, shown]);
  const target = binding ? (binding.bound ?? binding.openedAt) : null;
  const moved = target !== null && target !== latest;
  const newerShown = moved && shown === latest;
  const ready = !!binding && binding.bound === latest && shown === latest;
  return {
    started: !!binding,
    bound: binding?.bound ?? null,
    target,
    latest,
    shown,
    moved,
    newerShown,
    ready,
    waiting: !!binding && !moved && !ready,
    start: () => setBinding((current) => current ?? begin(latest, shown)),
    rebind: () => newerShown && setBinding({ openedAt: latest, bound: shown }),
    clear: () => setBinding(null),
  };
}

export type RevisionBinding = ReturnType<typeof useRevisionBinding>;
