import { afterAll, expect, test } from "bun:test";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer, type Server } from "node:net";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { allocatePort, bindable, ephemeralRange, handOver, lockPort, safeRange, DEFAULT_RANGE } from "../e2e/ports";

const scratch = mkdtempSync(join(tmpdir(), "unbottle-ports-"));
afterAll(() => rmSync(scratch, { recursive: true, force: true }));
const portsModule = JSON.stringify(resolve(import.meta.dir, "../e2e/ports.ts"));
let n = 0;

const UNIT_SLOTS = 5;
const SLOT_SIZE = 2000;
const SLOT_LOCKS = 9990;
const allocate = (opts: Parameters<typeof allocatePort>[0]) => allocatePort({ ephemeral: undefined, ...opts });

const hold = (port: number) =>
  new Promise<Server | undefined>((ok) => {
    const s = createServer();
    s.once("error", () => ok(undefined));
    s.listen({ port, host: "127.0.0.1", exclusive: true }, () => ok(s.unref()));
  });

let slot: { lock: Server; from: number; to: number; next: number } | undefined;
afterAll(() => slot?.lock.close());

async function takeSlot() {
  const first = Math.floor(Math.random() * UNIT_SLOTS);
  for (let i = 0; i < UNIT_SLOTS; i++) {
    const index = (first + i) % UNIT_SLOTS;
    const lock = await hold(SLOT_LOCKS + index);
    if (lock) {
      const from = 10000 + index * SLOT_SIZE;
      return { lock, from, to: from + SLOT_SIZE, next: from };
    }
  }
  throw new Error("every unit-test port slot is taken by other runs");
}

async function freeBlock(size: number) {
  slot ??= await takeSlot();
  for (let from = slot.next; from + 2 * size <= slot.to; from++) {
    const checks = await Promise.all(Array.from({ length: 2 * size }, (_, i) => bindable(from + i)));
    if (!checks.every(Boolean)) continue;
    slot.next = from + 2 * size;
    return { from, to: from + 2 * size };
  }
  throw new Error("no free block for the test");
}

const listen = (port: number) =>
  new Promise<Server>((ok, fail) => {
    const s = createServer();
    s.once("error", fail);
    s.listen(port, "127.0.0.1", () => ok(s));
  });

function script(body: string) {
  const file = join(scratch, `child-${++n}.ts`);
  writeFileSync(file, `import { allocatePort, handOver, openLocks } from ${portsModule};\nconst allocate = (opts) => allocatePort({ ephemeral: undefined, ...opts });\nconst [from, to, start] = process.argv.slice(2).map(Number);\nconst range = { from, to };\n${body}\nprocess.exit(0);\n`);
  return file;
}

function spawnHolder(file: string, range: { from: number; to: number }, start: number) {
  const p = Bun.spawn(["bun", file, String(range.from), String(range.to), String(start)], { stdout: "pipe", stderr: "pipe" });
  const reader = p.stdout.getReader();
  const first = async () => Number(new TextDecoder().decode((await reader.read()).value).trim());
  return { p, first };
}

test("the block avoids the OS ephemeral range", () => {
  expect(ephemeralRange("32768\t60999\n")).toEqual({ from: 32768, to: 61000 });
  expect(safeRange(DEFAULT_RANGE, { from: 32768, to: 61000 })).toEqual(DEFAULT_RANGE);
  expect(safeRange(DEFAULT_RANGE, { from: 49152, to: 65536 })).toEqual(DEFAULT_RANGE);
  expect(safeRange(DEFAULT_RANGE, { from: 28000, to: 61000 })).toEqual({ from: 20000, to: 28000 });
  expect(() => safeRange(DEFAULT_RANGE, { from: 1024, to: 65536 })).toThrow("No test port block outside the OS ephemeral range");
  const local = ephemeralRange();
  const block = safeRange();
  if (local) expect(block.to <= local.from || block.from >= local.to).toBe(true);
  expect(lockPort(20000, { from: 20000, to: 20100 })).toBe(20050);
  expect(lockPort(20000)).toBe(26384);
});

test("separate processes allocating at the same time, from the same starting point, never get the same port", async () => {
  const range = await freeBlock(30);
  const file = script(`const ports = await Promise.all(Array.from({ length: 5 }, () => allocate({ range, start })));\nconsole.log(JSON.stringify(ports));\nawait Bun.sleep(1500);`);
  const procs = Array.from({ length: 5 }, () => Bun.spawn(["bun", file, String(range.from), String(range.to), "0"], { stdout: "pipe", stderr: "pipe" }));
  const outputs = await Promise.all(procs.map(async (p) => ({ code: await p.exited, out: await new Response(p.stdout).text(), err: await new Response(p.stderr).text() })));
  for (const o of outputs) expect(o.code, o.err).toBe(0);
  const all = outputs.flatMap((o) => JSON.parse(o.out) as number[]);
  expect(all).toHaveLength(25);
  expect(new Set(all).size).toBe(25);
  for (const p of all) {
    expect(p).toBeGreaterThanOrEqual(range.from);
    expect(p).toBeLessThan(range.from + 30);
  }
}, 30_000);

test("a killed holder frees its port at once, a live one keeps it, and a normal exit frees it", async () => {
  const range = await freeBlock(4);
  const hang = script(`console.log(await allocate({ range, start }));\nawait Bun.sleep(60_000);`);
  const killed = spawnHolder(hang, range, 0);
  expect(await killed.first()).toBe(range.from);
  const alive = spawnHolder(hang, range, 1);
  expect(await alive.first()).toBe(range.from + 1);
  try {
    expect(await allocate({ range, start: 1 })).toBe(range.from + 2);
    killed.p.kill("SIGKILL");
    await killed.p.exited;
    expect(await allocate({ range, start: 0 })).toBe(range.from);
  } finally {
    alive.p.kill("SIGKILL");
    await alive.p.exited;
  }
  const exits = script(`console.log(await allocate({ range, start }));`);
  const r = Bun.spawn(["bun", exits, String(range.from), String(range.to), "3"], { stdout: "pipe" });
  expect(Number((await new Response(r.stdout).text()).trim())).toBe(range.from + 3);
  await r.exited;
  expect(await bindable(lockPort(range.from + 3, range))).toBe(true);
}, 30_000);

test("a server started with a port keeps it reserved after the worker that reserved it is killed", async () => {
  const range = await freeBlock(2);
  const worker = script(
    `const port = await allocate({ range, start });\n` +
      `const { spawn } = await import("node:child_process");\n` +
      `spawn("sleep", ["2"], { stdio: ["ignore", "ignore", "ignore", ...handOver(port)], detached: true }).unref();\n` +
      `console.log(port);\nawait Bun.sleep(60_000);`,
  );
  const w = spawnHolder(worker, range, 0);
  expect(await w.first()).toBe(range.from);
  w.p.kill("SIGKILL");
  await w.p.exited;
  expect(await allocate({ range, start: 0 })).toBe(range.from + 1);
  await Bun.sleep(2500);
  expect(await bindable(lockPort(range.from, range))).toBe(true);
}, 30_000);

test("a port another listener holds is skipped", async () => {
  const range = await freeBlock(3);
  const held = await listen(range.from);
  try {
    expect(await allocate({ range, start: 0 })).toBe(range.from + 1);
    expect(await allocate({ range, start: 0 })).toBe(range.from + 2);
  } finally {
    held.close();
  }
});

test("running out fails at once with a clear error instead of reusing a port", async () => {
  const range = await freeBlock(2);
  await allocate({ range });
  await allocate({ range });
  const started = Date.now();
  await expect(allocate({ range })).rejects.toThrow("No free test port after 2 candidates");
  expect(Date.now() - started).toBeLessThan(1000);
});

test("processes reading different ephemeral ranges still map a port to the same lock", async () => {
  const range = await freeBlock(8);
  const ephemeral = { from: range.from + 4, to: range.from + 100 };
  const file = script(`const reading = process.argv[5] === "none" ? undefined : JSON.parse(process.argv[5]);\nconsole.log(await allocatePort({ range, start, ephemeral: reading }));\nawait Bun.sleep(1500);`);
  const runs = await Promise.all(
    ["none", JSON.stringify(ephemeral)].map(async (reading) => {
      const p = Bun.spawn(["bun", file, String(range.from), String(range.to), "0", reading], { stdout: "pipe", stderr: "pipe" });
      const [code, out, err] = await Promise.all([p.exited, new Response(p.stdout).text(), new Response(p.stderr).text()]);
      return { code, out: Number(out.trim()), err };
    }),
  );
  for (const r of runs) expect(r.code, r.err).toBe(0);
  expect(runs[0].out).not.toBe(runs[1].out);
  for (const r of runs) expect(lockPort(r.out, range)).toBe(r.out + 8);
  expect(await allocatePort({ range, start: 4, ephemeral })).toBeLessThan(range.from + 4);
}, 30_000);

test("many allocations under a low descriptor limit keep only the current test's locks open", async () => {
  const range = await freeBlock(400);
  const file = script(
    `const { spawn } = await import("node:child_process");\n` +
      `for (let i = 0; i < 150; i++) {\n` +
      `  const port = await allocate({ range, start: i, scope: "test-" + i });\n` +
      `  const child = spawn("true", [], { stdio: ["ignore", "ignore", "ignore", ...handOver(port)] });\n` +
      `  await new Promise((done) => child.once("exit", done));\n` +
      `  await allocate({ range, start: i + 150, scope: "test-" + i });\n` +
      `}\n` +
      `console.log(openLocks());`,
  );
  const p = Bun.spawn(["bash", "-c", `ulimit -n 64 && exec bun ${file} ${range.from} ${range.to} 0`], { stdout: "pipe", stderr: "pipe" });
  const [code, out, err] = await Promise.all([p.exited, new Response(p.stdout).text(), new Response(p.stderr).text()]);
  expect(code, err).toBe(0);
  expect(Number(out.trim())).toBe(2);
}, 60_000);

test("a port stays reserved between its server's exit and a restart in the same test", async () => {
  const range = await freeBlock(2);
  const port = await allocate({ range, start: 0, scope: "restart" });
  const { start: startServer, stop } = await import("../e2e/fixtures");
  const first = startServer("bash", ["-c", "sleep 0.3", "-addr", `127.0.0.1:${port}`], process.env, join(scratch, `server-${++n}.log`));
  expect(await bindable(lockPort(port, range))).toBe(false);
  await stop(first.child);
  const other = script(`console.log(await allocate({ range, start }));`);
  const r = Bun.spawn(["bun", other, String(range.from), String(range.to), "0"], { stdout: "pipe", stderr: "pipe" });
  const [code, out, err] = await Promise.all([r.exited, new Response(r.stdout).text(), new Response(r.stderr).text()]);
  expect(code, err).toBe(0);
  expect(Number(out.trim())).toBe(range.from + 1);
  expect(handOver(port)).toHaveLength(1);
  await allocate({ range, start: 1, scope: "next test" });
  expect(handOver(port)).toHaveLength(0);
  expect(await bindable(lockPort(port, range))).toBe(true);
}, 30_000);

test("an ephemeral range covering every lock port still leaves the test ports usable", async () => {
  const wide = await allocatePort({ range: DEFAULT_RANGE, ephemeral: { from: 26000, to: 61000 }, scope: "wide" });
  expect(wide).toBeLessThan(26000);
  const range = await freeBlock(8);
  expect(await allocatePort({ range, start: 0, ephemeral: { from: range.from + 8, to: range.from + 200 } })).toBe(range.from);
  await expect(allocatePort({ range, ephemeral: { from: range.from, to: range.from + 200 } })).rejects.toThrow("No test port block outside the OS ephemeral range");
});
