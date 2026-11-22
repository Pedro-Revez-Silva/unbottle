import { readFileSync } from "node:fs";
import { createServer, type Server } from "node:net";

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

type Lock = { server?: Server; scope: string };

const locks = new Map<number, Lock>();

function take(port: number): Promise<Server | undefined> {
  return new Promise((resolve) => {
    const server = createServer();
    server.once("error", () => resolve(undefined));
    server.listen({ port, host: "127.0.0.1", exclusive: true }, () => resolve(server.unref()));
  });
}

export function lockPort(port: number, range: PortRange = DEFAULT_RANGE) {
  return port + Math.floor((range.to - range.from) / 2);
}

const inside = (port: number, r?: PortRange) => !!r && port >= r.from && port < r.to;

function fdOf(server: Server) {
  return (server as unknown as { _handle?: { fd?: number } })._handle?.fd;
}

function closeOtherScopes(scope: string) {
  for (const held of locks.values()) {
    if (held.scope !== scope && held.server) {
      held.server.close();
      held.server = undefined;
    }
  }
}

export function handOver(port: number) {
  const server = locks.get(port)?.server;
  const fd = server && fdOf(server);
  return fd === undefined || fd < 0 ? [] : [fd];
}

export function openLocks() {
  return [...locks.values()].filter((held) => held.server).length;
}

export async function allocatePort(opts: { range?: PortRange; attempts?: number; start?: number; ephemeral?: PortRange; scope?: string } = {}) {
  const range = opts.range ?? DEFAULT_RANGE;
  const ephemeral = "ephemeral" in opts ? opts.ephemeral : ephemeralRange();
  const scope = opts.scope ?? "";
  closeOtherScopes(scope);
  const size = Math.floor((range.to - range.from) / 2);
  const attempts = Math.min(opts.attempts ?? 200, size);
  const start = opts.start ?? Math.floor(Math.random() * size);
  const busy: number[] = [];
  let tried = 0;
  for (let i = 0; i < size && tried < attempts; i++) {
    const port = range.from + ((start + i) % size);
    const lock = lockPort(port, range);
    if (inside(port, ephemeral)) continue;
    tried++;
    if (locks.has(port)) continue;
    const server = await take(lock);
    if (!server) continue;
    if (await bindable(port)) {
      locks.set(port, { server, scope });
      return port;
    }
    server.close();
    busy.push(port);
  }
  if (tried === 0) throw new Error(`No test port block outside the OS ephemeral range ${ephemeral?.from}-${(ephemeral?.to ?? 0) - 1}; set a narrower ip_local_port_range`);
  throw new Error(
    `No free test port after ${tried} candidates in ${range.from}-${range.from + size - 1}, locked through ${range.from + size}-${range.from + 2 * size - 1}${busy.length ? `; occupied by other processes: ${busy.slice(0, 10).join(", ")}` : ""}`,
  );
}
