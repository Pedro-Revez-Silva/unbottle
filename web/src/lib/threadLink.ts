import { createContext, useContext, useSyncExternalStore } from "react";

type Side = "diff" | "panel";
type State = { hover: number | null; active: number | null; from: Side | null };
export type Linked = "active" | "hover" | undefined;

export function createThreadLink() {
  let state: State = { hover: null, active: null, from: null };
  const listeners = new Set<() => void>();
  const set = (next: State) => {
    state = next;
    listeners.forEach((l) => l());
  };
  return {
    get: () => state,
    subscribe: (l: () => void) => {
      listeners.add(l);
      return () => {
        listeners.delete(l);
      };
    },
    hover: (id: number | null) => {
      if (state.hover !== id) set({ ...state, hover: id });
    },
    activate: (id: number | null, from: Side) => {
      if (state.active !== id || state.from !== from) set({ ...state, active: id, from });
    },
  };
}

export type ThreadLink = ReturnType<typeof createThreadLink>;
export const ThreadLinkContext = createContext<ThreadLink | null>(null);
export const useThreadLink = () => useContext(ThreadLinkContext);

const never = () => () => {};

export function linkedTo(state: State, ids: readonly number[]): Linked {
  if (state.active !== null && ids.includes(state.active)) return "active";
  return state.hover !== null && ids.includes(state.hover) ? "hover" : undefined;
}

export function useThreadLinked(id: number | readonly number[] | undefined): Linked {
  const store = useThreadLink();
  const ids = id === undefined ? [] : typeof id === "number" ? [id] : id;
  return useSyncExternalStore(store && ids.length ? store.subscribe : never, () => (store ? linkedTo(store.get(), ids) : undefined));
}

export function activeFromDiff(state: State, id: number): boolean {
  return state.active === id && state.from === "diff";
}

export function useActiveFromDiff(id: number): boolean {
  const store = useThreadLink();
  return useSyncExternalStore(store?.subscribe ?? never, () => (store ? activeFromDiff(store.get(), id) : false));
}
