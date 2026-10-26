// The browser fixtures' port allocator (run with `bun test unit`). Real sockets and real
// child processes: five Bun processes lease ports from one small shared block at once, a port
// another listener holds (here one opened by this test process) is skipped, and running out
// fails promptly with a clear error.
import { afterAll, expect, test } from "bun:test";
import { existsSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer, type Server } from "node:net";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { allocatePort, bindable, ephemeralRange, safeRange, DEFAULT_RANGE } from "../e2e/ports";

const scratch = mkdtempSync(join(tmpdir(), "unbottle-ports-"));
afterAll(() => rmSync(scratch, { recursive: true, force: true }));
let n = 0;
const leases = () => join(scratch, `run-${++n}`);

// A free block of `size` ports inside the default block, found by probing.
async function freeBlock(size: number) {
  for (let from = DEFAULT_RANGE.from + 3000 + Math.floor(Math.random() * 5000); from < DEFAULT_RANGE.to - size; from += size) {
    const checks = await Promise.all(Array.from({ length: size }, (_, i) => bindable(from + i)));
    if (checks.every(Boolean)) return { from, to: from + size };
  }
  throw new Error("no free block for the test");
}

const listen = (port: number) =>
  new Promise<Server>((ok, fail) => {
    const s = createServer();
    s.once("error", fail);
    s.listen(port, "127.0.0.1", () => ok(s));
  });

test("the block avoids the OS ephemeral range", () => {
  expect(ephemeralRange("32768\t60999\n")).toEqual({ from: 32768, to: 61000 });
  expect(safeRange(DEFAULT_RANGE, { from: 32768, to: 61000 })).toEqual(DEFAULT_RANGE);
  expect(safeRange(DEFAULT_RANGE, { from: 49152, to: 65536 })).toEqual(DEFAULT_RANGE);
  // An ephemeral range starting inside the block: only the part below it is used.
  expect(safeRange(DEFAULT_RANGE, { from: 28000, to: 61000 })).toEqual({ from: 20000, to: 28000 });
  expect(() => safeRange(DEFAULT_RANGE, { from: 1024, to: 65536 })).toThrow("No test port block outside the OS ephemeral range");
  const local = ephemeralRange();
  const block = safeRange();
  if (local) expect(block.to <= local.from || block.from >= local.to).toBe(true);
});

test("processes allocating at the same time from one small block never get the same port", async () => {
  const dir = leases();
  const range = await freeBlock(60);
  const script = join(scratch, "allocate.ts");
  writeFileSync(
    script,
    `import { allocatePort } from ${JSON.stringify(resolve(import.meta.dir, "../e2e/ports.ts"))};\n` +
      `const [dir, from, to] = process.argv.slice(2);\n` +
      `const ports = await Promise.all(Array.from({ length: 10 }, () => allocatePort(dir, { range: { from: +from, to: +to } })));\n` +
      `console.log(JSON.stringify(ports));\n`,
  );
  const procs = Array.from({ length: 5 }, () => Bun.spawn(["bun", script, dir, String(range.from), String(range.to)], { stdout: "pipe", stderr: "pipe" }));
  const outputs = await Promise.all(procs.map(async (p) => ({ code: await p.exited, out: await new Response(p.stdout).text(), err: await new Response(p.stderr).text() })));
  for (const o of outputs) expect(o.code, o.err).toBe(0);
  const all = outputs.flatMap((o) => JSON.parse(o.out) as number[]);
  expect(all).toHaveLength(50);
  expect(new Set(all).size).toBe(50);
  for (const p of all) {
    expect(p).toBeGreaterThanOrEqual(range.from);
    expect(p).toBeLessThan(range.to);
    expect(existsSync(join(dir, `${p}.lease`))).toBe(true);
  }
});

test("a port another listener holds is skipped, and stays skipped for the run", async () => {
  const dir = leases();
  const range = await freeBlock(3);
  const held = await listen(range.from);
  try {
    const got = await allocatePort(dir, { range, start: 0 });
    expect(got).toBe(range.from + 1);
    expect(existsSync(join(dir, `${range.from}.lease`))).toBe(true);
    expect(await allocatePort(dir, { range, start: 0 })).toBe(range.from + 2);
  } finally {
    held.close();
  }
});

test("running out fails at once with a clear error instead of reusing a port", async () => {
  const dir = leases();
  const range = await freeBlock(2);
  await allocatePort(dir, { range });
  await allocatePort(dir, { range });
  const started = Date.now();
  await expect(allocatePort(dir, { range })).rejects.toThrow("No free test port after 2 candidates");
  expect(Date.now() - started).toBeLessThan(1000);
});
