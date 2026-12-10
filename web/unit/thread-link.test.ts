import { describe, expect, test } from "bun:test";
import { createThreadLink, linkedTo } from "../src/lib/threadLink";

function watched() {
  const store = createThreadLink();
  let calls = 0;
  const stop = store.subscribe(() => calls++);
  return { store, stop, calls: () => calls };
}

describe("createThreadLink", () => {
  test("starts with nothing hovered or active", () => {
    expect(createThreadLink().get()).toEqual({ hover: null, active: null, from: null });
  });

  test("hover is transient and leaves the active thread alone", () => {
    const { store, calls } = watched();
    store.activate(7, "diff");
    store.hover(3);
    expect(store.get()).toEqual({ hover: 3, active: 7, from: "diff" });
    store.hover(null);
    expect(store.get()).toEqual({ hover: null, active: 7, from: "diff" });
    expect(calls()).toBe(3);
  });

  test("activating remembers which side it came from", () => {
    const { store, calls } = watched();
    store.activate(7, "panel");
    expect(store.get()).toEqual({ hover: null, active: 7, from: "panel" });
    store.activate(7, "diff");
    expect(store.get()).toEqual({ hover: null, active: 7, from: "diff" });
    store.activate(null, "panel");
    expect(store.get()).toEqual({ hover: null, active: null, from: "panel" });
    expect(calls()).toBe(3);
  });

  test("the same state again notifies nobody and keeps the same snapshot", () => {
    const { store, calls } = watched();
    store.hover(3);
    store.activate(7, "diff");
    const snapshot = store.get();
    store.hover(3);
    store.activate(7, "diff");
    expect(store.get()).toBe(snapshot);
    expect(calls()).toBe(2);
  });

  test("a listener that left is not called again", () => {
    const { store, stop, calls } = watched();
    store.hover(3);
    stop();
    store.hover(4);
    expect(calls()).toBe(1);
  });
});

describe("revealFor", () => {
  test("advances on panel-to-diff and consecutive diff activations of the same thread", () => {
    const store = createThreadLink();
    let ticks = 0;
    const stop = store.subscribeReveal(() => ticks++);
    store.activate(7, "panel");
    expect(store.revealFor(7)).toBe(0);
    store.activate(7, "diff");
    const first = store.revealFor(7);
    expect(first).toBeGreaterThan(0);
    expect(store.revealFor(8)).toBe(0);
    store.activate(7, "diff");
    expect(store.revealFor(7)).toBeGreaterThan(first);
    expect(ticks).toBe(3);
    stop();
  });
});

describe("linkedTo", () => {
  test("active wins over hover, and any thread on a line counts", () => {
    expect(linkedTo({ hover: 3, active: 7, from: "diff" }, [7])).toBe("active");
    expect(linkedTo({ hover: 3, active: 7, from: "diff" }, [3, 7])).toBe("active");
    expect(linkedTo({ hover: 3, active: 7, from: "diff" }, [3])).toBe("hover");
    expect(linkedTo({ hover: 3, active: 7, from: "diff" }, [4])).toBeUndefined();
    expect(linkedTo({ hover: null, active: null, from: null }, [])).toBeUndefined();
  });
});
