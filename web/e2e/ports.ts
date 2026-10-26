// Loopback ports for the test servers each fixture starts (the Unbottle server and its fake
// GitHub and WorkOS), chosen so two fixtures can never be handed the same port.
//
// Asking the OS for port 0 and closing it returns a released port from the ephemeral range:
// until the server binds it, any outgoing connection (HTTP, Git, the browser) or another
// worker asking the same way can receive that same port, and the server then fails with
// "address already in use". Instead, ports come from a block outside the OS's ephemeral range,
// and each one is leased with an exclusive file (O_EXCL) in a directory shared by every worker
// of the run; a lease is never handed out twice in that run (the directory is removed with the
// run's binaries). A leased port is also checked to be bindable now, so one held by another
// listener is skipped rather than returned.
//
// Limits: the check is a probe, not a handoff, so an unrelated process could still bind the
// port between the check and the server's own bind (unlikely outside the ephemeral range,
// where nothing is assigned automatically). Leases are per run directory: two separate
// Playwright runs on one machine don't see each other's leases.
//
// Nothing here retries a server start: a server that fails to bind still fails at once.
import { closeSync, mkdirSync, openSync, readFileSync, writeSync } from "node:fs";
import { createServer } from "node:net";
import { join } from "node:path";

export type PortRange = { from: number; to: number }; // inclusive from, exclusive to

// The block test ports are chosen from: below the usual Linux ephemeral range (32768–60999)
// and macOS/IANA's (49152–65535), above common development services. When the local
// ephemeral range overlaps it, only the part below that range is used.
export const DEFAULT_RANGE: PortRange = { from: 20000, to: 32768 };

export function ephemeralRange(text?: string): PortRange | undefined {
  try {
    const [lo, hi] = (text ?? readFileSync("/proc/sys/net/ipv4/ip_local_port_range", "utf8")).trim().split(/\s+/).map(Number);
    if (Number.isInteger(lo) && Number.isInteger(hi) && lo > 0 && hi >= lo) return { from: lo, to: hi + 1 };
  } catch {
    // Not Linux, or not readable: keep the default block.
  }
  return undefined;
}

export function safeRange(range: PortRange = DEFAULT_RANGE, ephemeral = ephemeralRange()): PortRange {
  if (!ephemeral || ephemeral.from >= range.to || ephemeral.to <= range.from) return range;
  const below = { from: range.from, to: Math.min(range.to, ephemeral.from) };
  if (below.to - below.from >= 1000) return below;
  throw new Error(`No test port block outside the OS ephemeral range ${ephemeral.from}-${ephemeral.to - 1}; set a narrower ip_local_port_range`);
}

// Whether a server can listen on 127.0.0.1:port right now.
export function bindable(port: number): Promise<boolean> {
  return new Promise((resolve) => {
    const server = createServer();
    server.once("error", () => resolve(false));
    server.listen(port, "127.0.0.1", () => server.close(() => resolve(true)));
  });
}

// Takes the lease for port in dir; false if anyone in this run already has it.
function lease(dir: string, port: number) {
  let fd: number;
  try {
    fd = openSync(join(dir, `${port}.lease`), "wx");
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code === "EEXIST") return false;
    throw err;
  }
  try {
    writeSync(fd, `${process.pid}\n`);
  } finally {
    closeSync(fd);
  }
  return true;
}

// A port leased in dir for the rest of the run and free to bind now. Bounded: gives up with
// a clear error after `attempts` candidates (all leased or all occupied).
export async function allocatePort(dir: string, opts: { range?: PortRange; attempts?: number; start?: number } = {}) {
  const range = opts.range ?? safeRange();
  const size = range.to - range.from;
  const attempts = Math.min(opts.attempts ?? 200, size);
  mkdirSync(dir, { recursive: true });
  // Start somewhere random so concurrent workers rarely contend for the same leases.
  const start = opts.start ?? Math.floor(Math.random() * size);
  const busy: number[] = [];
  for (let i = 0; i < attempts; i++) {
    const port = range.from + ((start + i) % size);
    if (!lease(dir, port)) continue;
    // The lease is kept even when the port is occupied, so nobody in this run tries it again.
    if (await bindable(port)) return port;
    busy.push(port);
  }
  throw new Error(
    `No free test port after ${attempts} candidates in ${range.from}-${range.to - 1} (leases in ${dir}${busy.length ? `; occupied by other processes: ${busy.slice(0, 10).join(", ")}` : ""})`,
  );
}
