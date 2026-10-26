// The Continuous Lab workspace autosave queue (run with `bun test unit`). No browser or
// server: timers run on a manual clock and each save returns a promise the test settles, so
// slow, lost and refused saves happen exactly when the test says.
import { expect, test } from "bun:test";
import { ApiError } from "../src/lib/api";
import { Autosave, type SaveBody, type Scheduler } from "../src/lib/autosave";
import type { SaveResult } from "../src/lib/lab";

function clock(): Scheduler & { tick: (ms: number) => void } {
  let now = 0;
  let seq = 0;
  const timers = new Map<number, { at: number; fn: () => void }>();
  return {
    set: (fn, ms) => {
      timers.set(++seq, { at: now + ms, fn });
      return seq;
    },
    clear: (h) => void timers.delete(h as number),
    tick(ms) {
      now += ms;
      for (const [id, t] of [...timers].sort((a, b) => a[1].at - b[1].at)) {
        if (t.at <= now && timers.has(id)) {
          timers.delete(id);
          t.fn();
        }
      }
    },
  };
}

function server() {
  const calls: { body: SaveBody; resolve: (r: SaveResult) => void; reject: (e: unknown) => void }[] = [];
  let n = 0;
  const send = (body: SaveBody) => new Promise<SaveResult>((resolve, reject) => calls.push({ body, resolve, reject }));
  const ok = (i: number, replayed = false) => {
    const id = `lrev_${++n}`;
    calls[i].resolve({ revision: { id: { backend: "lab", id } }, change: {}, replayed } as unknown as SaveResult);
    return id;
  };
  return { calls, send, ok };
}

const settle = () => new Promise((r) => setTimeout(r, 0));
let keys = 0;
const setup = (alive = () => true) => {
  const c = clock();
  const s = server();
  const a = new Autosave({ head: "lrev_0", send: s.send, alive, newKey: () => `k${++keys}`, scheduler: c, delay: 750, retryDelays: [1000] });
  return { a, c, s };
};
const put = (content: string) => ({ op: "put" as const, mode: "file" as const, content });

test("edits wait for a quiet period, then save once against the head the page saw", async () => {
  const { a, c, s } = setup();
  a.edit("a.txt", put("h"));
  c.tick(500);
  a.edit("a.txt", put("hi"));
  c.tick(500);
  expect(s.calls).toHaveLength(0);
  expect(a.getSnapshot().state.kind).toBe("unsent");
  c.tick(300);
  expect(s.calls).toHaveLength(1);
  expect(s.calls[0].body).toMatchObject({ expectedHead: "lrev_0", operations: [{ op: "put", path: "a.txt", content: "hi", mode: "file" }] });
  expect(a.getSnapshot().state.kind).toBe("saving");
  s.ok(0);
  await settle();
  expect(a.getSnapshot()).toMatchObject({ head: "lrev_1", state: { kind: "saved" } });
});

test("saves are serialized: edits during a slow save follow it with a new key and the new head", async () => {
  const { a, c, s } = setup();
  a.edit("a.txt", put("one"));
  c.tick(750);
  a.edit("a.txt", put("one two"));
  c.tick(750);
  expect(s.calls).toHaveLength(1); // still waiting for the first answer
  expect(a.draftFor("a.txt")).toEqual(put("one two"));
  s.ok(0);
  await settle();
  expect(s.calls).toHaveLength(2);
  expect(s.calls[1].body.expectedHead).toBe("lrev_1");
  expect(s.calls[1].body.idempotencyKey).not.toBe(s.calls[0].body.idempotencyKey);
  expect(s.calls[1].body.operations).toEqual([{ op: "put", path: "a.txt", mode: "file", content: "one two" }]);
});

test("a lost answer is retried with the same key and body; newer text waits for its own request", async () => {
  const { a, c, s } = setup();
  a.edit("a.txt", put("draft 1"));
  c.tick(750);
  s.calls[0].reject(new ApiError(0, "network error"));
  await settle();
  expect(a.getSnapshot().state).toMatchObject({ kind: "retrying", auto: true });
  a.edit("a.txt", put("draft 2"));
  c.tick(750); // the quiet period for draft 2 doesn't resend or replace the failed request
  expect(s.calls).toHaveLength(1);
  c.tick(250); // automatic retry after 1 s
  expect(s.calls).toHaveLength(2);
  expect(s.calls[1].body).toEqual(s.calls[0].body);
  s.calls[1].reject(new ApiError(503, "unavailable", { reason: "unavailable" }));
  await settle();
  expect(a.getSnapshot().state).toMatchObject({ kind: "retrying", auto: false });
  a.flush(); // Save now retries the same request
  expect(s.calls[2].body).toEqual(s.calls[0].body);
  s.ok(2, true);
  await settle();
  expect(a.getSnapshot().lastSaved?.replayed).toBe(true);
  expect(s.calls).toHaveLength(4);
  expect(s.calls[3].body.operations).toEqual([{ op: "put", path: "a.txt", mode: "file", content: "draft 2" }]);
  expect(s.calls[3].body.idempotencyKey).not.toBe(s.calls[0].body.idempotencyKey);
  expect(s.calls[3].body.expectedHead).toBe("lrev_1");
});

test("a stale head stops autosave, keeps every edit, and resends only after a deliberate choice", async () => {
  const { a, c, s } = setup();
  a.edit("a.txt", put("mine"));
  c.tick(750);
  a.edit("b.txt", put("also mine"));
  s.calls[0].reject(new ApiError(409, "workspace moved", { reason: "stale_head", currentHead: { backend: "lab", id: "lrev_9" } }));
  await settle();
  const snap = a.getSnapshot();
  expect(snap.state).toMatchObject({ kind: "blocked", reason: "stale_head", status: 409 });
  expect([...snap.pending.keys()].sort()).toEqual(["a.txt", "b.txt"]);
  a.edit("a.txt", put("mine, edited more"));
  c.tick(5000);
  a.flush();
  expect(s.calls).toHaveLength(1);
  a.saveOnto("lrev_9");
  expect(s.calls).toHaveLength(2);
  expect(s.calls[1].body.expectedHead).toBe("lrev_9");
  expect(s.calls[1].body.idempotencyKey).not.toBe(s.calls[0].body.idempotencyKey);
  expect(s.calls[1].body.operations).toEqual([
    { op: "put", path: "a.txt", mode: "file", content: "mine, edited more" },
    { op: "put", path: "b.txt", mode: "file", content: "also mine" },
  ]);
});

test("a refused path is kept until the person removes it, then autosave resumes", async () => {
  const { a, c, s } = setup();
  a.edit(".git/config", put("x"));
  a.edit("ok.txt", put("fine"));
  c.tick(750);
  s.calls[0].reject(new ApiError(400, "invalid path", { reason: "invalid_path", path: ".git/config" }));
  await settle();
  expect(a.getSnapshot().state).toMatchObject({ kind: "blocked", reason: "invalid_path" });
  a.discard(".git/config");
  a.resume();
  expect(s.calls[1].body).toMatchObject({ expectedHead: "lrev_0", operations: [{ path: "ok.txt" }] });
});

test("nothing is sent once the page no longer belongs to the identity that opened it", async () => {
  let alive = true;
  const { a, c, s } = setup(() => alive);
  a.edit("a.txt", put("private"));
  alive = false;
  c.tick(750);
  expect(s.calls).toHaveLength(0);
  expect(a.getSnapshot().state).toMatchObject({ kind: "blocked", reason: "identity_changed" });
});

test("disposing cancels the quiet-period timer and ignores late answers", async () => {
  const { a, c, s } = setup();
  a.edit("a.txt", put("x"));
  a.dispose();
  c.tick(2000);
  expect(s.calls).toHaveLength(0);
});
