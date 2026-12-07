// Unit checks for the identity boundary of an open document (run with `bun test unit`).
// React, React Query and EventSource are stubbed; no browser or server is involved.
// The first case is the independent review's regression (F7), kept as written.
import { expect, mock, test } from "bun:test";

const actions: string[] = [];
const qc = { clear: () => actions.push("clear"), cancelQueries: () => actions.push("cancel"), invalidateQueries: () => actions.push("invalidate") };
mock.module("@tanstack/react-query", () => ({ useQueryClient: () => qc }));
mock.module("react", () => ({ useEffect: (f: () => unknown) => f(), useLayoutEffect: (f: () => unknown) => f(), useCallback: (f: unknown) => f, useRef: () => ({ current: null }), useState: () => [] }));

class FakeEventSource {
  static last: FakeEventSource;
  handlers = new Map<string, (e: unknown) => void>();
  onmessage?: (e: unknown) => void;
  onerror?: (e: unknown) => void;
  constructor(_: string) {
    FakeEventSource.last = this;
  }
  addEventListener(name: string, f: (e: unknown) => void) {
    this.handlers.set(name, f);
  }
  close() {
    actions.push("close");
  }
  emit(name: string) {
    this.handlers.get(name)?.({ data: "{}" });
    if (name === "message") this.onmessage?.({ data: "{}" });
  }
}
(globalThis as any).EventSource = FakeEventSource;
(globalThis as any).location = { reload: () => actions.push("reload"), href: "" };

test("a server signed-out event removes cached company data", async () => {
  const { useLiveUpdates } = await import("../src/lib/util");
  useLiveUpdates();
  FakeEventSource.last.emit("signed-out");
  expect(actions.some((x) => x === "clear" || x === "reload")).toBe(true);
  // In-flight work is cancelled before the cache is cleared, and the stream is closed.
  expect(actions.indexOf("cancel")).toBeLessThan(actions.indexOf("clear"));
  expect(actions).toContain("close");
  expect(actions.at(-1)).toBe("reload");
});

test("a different identity reported by the server ends the view", async () => {
  // A fresh module instance: the previous test ended its view.
  const m = await import(`../src/lib/identity?fresh=${Date.now()}`);
  actions.length = 0;
  let me: object = { userId: 1, tenant: { slug: "acme" } };
  (globalThis as any).fetch = async () => new Response(JSON.stringify(me), { status: 200 });
  m.watchIdentity(qc, m.identityKey(me));
  await m.recheck();
  expect(actions).not.toContain("reload"); // same identity: nothing happens
  me = { userId: 1, tenant: { slug: "beta" } }; // another tab switched workspace
  await m.recheck();
  expect(actions).toEqual(["cancel", "clear", "reload"]);
});

test("losing the session ends the view; a network failure doesn't", async () => {
  const m = await import(`../src/lib/identity?fresh=${Date.now() + 1}`);
  actions.length = 0;
  m.watchIdentity(qc, "1:acme");
  (globalThis as any).fetch = async () => {
    throw new Error("offline");
  };
  await m.recheck();
  expect(actions).toEqual([]);
  (globalThis as any).fetch = async () => new Response("bad gateway", { status: 502 });
  await m.recheck();
  expect(actions).toEqual([]);
  (globalThis as any).fetch = async () => new Response('{"error":"sign in required","reason":"not_member"}', { status: 401 });
  await m.recheck();
  expect(actions).toEqual(["cancel", "clear", "reload"]);
});
