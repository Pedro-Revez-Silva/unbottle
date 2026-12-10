import { createContext, useContext, useSyncExternalStore } from "react";

type Side = "diff" | "panel";
type State = { hover: number | null; active: number | null; from: Side | null };
export type Linked = "active" | "hover" | undefined;

export function createThreadLink() {
  let state: State = { hover: null, active: null, from: null };
  let reveal = 0;
  const listeners = new Set<() => void>();
  const revealListeners = new Set<() => void>();
  const set = (next: State) => {
    state = next;
    listeners.forEach((l) => l());
  };
  return {
    get: () => state,
    revealFor: (id: number) => (state.active === id && state.from === "diff" ? reveal : 0),
    subscribe: (l: () => void) => {
      listeners.add(l);
      return () => {
        listeners.delete(l);
      };
    },
    subscribeReveal: (l: () => void) => {
      revealListeners.add(l);
      return () => {
        revealListeners.delete(l);
      };
    },
    hover: (id: number | null) => {
      if (state.hover !== id) set({ ...state, hover: id });
    },
    activate: (id: number | null, from: Side) => {
      const changed = state.active !== id || state.from !== from;
      if (changed) set({ ...state, active: id, from });
      if (id !== null && from === "diff") {
        reveal++;
        revealListeners.forEach((l) => l());
      } else if (changed) {
        revealListeners.forEach((l) => l());
      }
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

export function useDiffReveal(id: number): number {
  const store = useThreadLink();
  return useSyncExternalStore(store?.subscribeReveal ?? never, () => (store ? store.revealFor(id) : 0));
}
