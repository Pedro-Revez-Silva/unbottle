// Autosave for one Continuous Lab workspace, held in page memory only (never localStorage).
//
// Edits wait for a short quiet period, then go to the server as one atomic save against the
// head this page last saw. Saves are serialized: at most one request is in flight, and edits
// made meanwhile queue for the next one. Each request body gets its own retry key; a request
// whose answer was lost is retried with exactly the same key and body, so the server either
// saves it once or replays the first answer. Newer text never rides on an old key.
//
// When the server refuses a save (the workspace moved elsewhere, a path is invalid, access
// ended), autosave stops for this draft and keeps every unsent edit. Nothing is resent until
// the person deliberately chooses how to recover, for example saving on top of the new head.
import type { FileMode, Operation, SaveResult } from "./lab";
import { ApiError } from "./api";

export type Draft = { op: "put"; mode: FileMode; content?: string; contentBase64?: string } | { op: "delete" };

export type SaveBody = { expectedHead: string; idempotencyKey: string; message: string; operations: Operation[] };

export type SaveState =
  | { kind: "saved" }
  | { kind: "unsent" }
  | { kind: "saving"; attempt: number }
  | { kind: "retrying"; attempt: number; message: string; auto: boolean }
  | { kind: "blocked"; reason: string; message: string; status: number; data: Record<string, unknown> };

export type Snapshot = {
  state: SaveState;
  head: string;
  // Paths with edits not yet sent, and paths in the request being sent.
  pending: ReadonlyMap<string, Draft>;
  inflight: ReadonlyMap<string, Draft>;
  inflightKey?: string;
  lastSaved?: { revision: string; at: number; replayed: boolean };
  saves: number;
};

export type Scheduler = { set: (fn: () => void, ms: number) => unknown; clear: (h: unknown) => void };

export type AutosaveOptions = {
  head: string;
  send: (body: SaveBody) => Promise<SaveResult>;
  // Whether this page still belongs to the identity that opened the workspace. Checked
  // before every request: a draft is never sent under another account's session.
  alive: () => boolean;
  onSaved?: (result: SaveResult, sent: ReadonlyMap<string, Draft>, previousHead: string) => void;
  newKey: () => string;
  delay?: number;
  retryDelays?: number[];
  scheduler?: Scheduler;
};

const realScheduler: Scheduler = { set: (fn, ms) => setTimeout(fn, ms), clear: (h) => clearTimeout(h as ReturnType<typeof setTimeout>) };

// Refusals that a retry of the same request can't fix.
function blocking(e: unknown) {
  if (!(e instanceof ApiError)) return false;
  if (e.status === 0 || e.status === 408 || e.status === 429 || e.status >= 500) return false;
  return true;
}

export function toOperation(path: string, d: Draft): Operation {
  if (d.op === "delete") return { op: "delete", path };
  if (d.contentBase64 !== undefined) return { op: "put", path, mode: d.mode, contentBase64: d.contentBase64 };
  return { op: "put", path, mode: d.mode, content: d.content ?? "" };
}

export class Autosave {
  private head: string;
  private pending = new Map<string, Draft>();
  private inflight: { key: string; body: SaveBody; drafts: Map<string, Draft>; attempt: number } | null = null;
  private state: SaveState = { kind: "saved" };
  private lastSaved?: Snapshot["lastSaved"];
  private saves = 0;
  private timer: unknown;
  private retryTimer: unknown;
  private disposed = false;
  private listeners = new Set<() => void>();
  private snap: Snapshot;
  private readonly delay: number;
  private readonly retryDelays: number[];
  private readonly sched: Scheduler;

  constructor(private opts: AutosaveOptions) {
    this.head = opts.head;
    this.delay = opts.delay ?? 750;
    this.retryDelays = opts.retryDelays ?? [1000, 2000, 4000];
    this.sched = opts.scheduler ?? realScheduler;
    this.snap = this.build();
  }

  subscribe = (fn: () => void) => {
    this.listeners.add(fn);
    return () => void this.listeners.delete(fn);
  };
  getSnapshot = () => this.snap;

  // The text the editor shows for path: the newest unsent edit, else the one being sent.
  draftFor(path: string): Draft | undefined {
    return this.pending.get(path) ?? this.inflight?.drafts.get(path);
  }

  edit(path: string, d: Draft) {
    if (this.disposed) return;
    this.pending.set(path, d);
    if (this.state.kind === "blocked") return this.emit();
    if (!this.inflight) this.state = { kind: "unsent" };
    this.restartTimer();
    this.emit();
  }

  // Drops an unsent edit (for example a file the server refused). The request already being
  // sent can't be recalled.
  discard(path: string) {
    if (!this.pending.delete(path)) return;
    if (this.state.kind === "unsent" && this.pending.size === 0) this.state = { kind: "saved" };
    this.emit();
  }

  discardAll() {
    this.pending.clear();
    this.sched.clear(this.timer);
    this.timer = undefined;
    if (!this.inflight) this.state = { kind: "saved" };
    this.emit();
  }

  // Save now: skip the quiet period, or retry a failed request immediately (same key/body).
  flush() {
    if (this.disposed || this.state.kind === "blocked") return;
    if (this.inflight && this.state.kind === "retrying") {
      this.sched.clear(this.retryTimer);
      void this.attempt();
      return;
    }
    this.send();
  }

  // Sends the queued edits as a new request, unless one is already in flight (they follow it).
  private send() {
    if (this.disposed || this.state.kind === "blocked") return;
    this.sched.clear(this.timer);
    this.timer = undefined;
    if (this.inflight) return;
    if (this.pending.size === 0) return;
    const drafts = this.pending;
    this.pending = new Map();
    const key = this.opts.newKey();
    const body: SaveBody = {
      expectedHead: this.head,
      idempotencyKey: key,
      message: "Saved from the browser",
      operations: [...drafts].map(([p, d]) => toOperation(p, d)),
    };
    this.inflight = { key, body, drafts, attempt: 0 };
    void this.attempt();
  }

  // Deliberate recovery after the workspace moved: keep the unsent edits and save them as a
  // new request on top of the head the person has now reviewed.
  saveOnto(head: string) {
    if (this.disposed) return;
    this.head = head;
    this.state = this.pending.size ? { kind: "unsent" } : { kind: "saved" };
    this.emit();
    this.send();
  }

  // Unblocks autosave on the same head after the person fixed the refused edit.
  resume() {
    if (this.disposed || this.state.kind !== "blocked") return;
    this.state = this.pending.size ? { kind: "unsent" } : { kind: "saved" };
    this.emit();
    this.flush();
  }

  // The head moved because of an action on this page itself (an adoption): continue there.
  moveTo(head: string) {
    this.head = head;
    this.emit();
  }

  dispose() {
    this.disposed = true;
    this.sched.clear(this.timer);
    this.sched.clear(this.retryTimer);
    this.listeners.clear();
  }

  private restartTimer() {
    this.sched.clear(this.timer);
    this.timer = this.sched.set(() => {
      this.timer = undefined;
      this.send();
    }, this.delay);
  }

  private async attempt() {
    const f = this.inflight;
    if (!f || this.disposed) return;
    if (!this.opts.alive()) {
      this.block(f, { reason: "identity_changed", message: "You signed out or switched accounts in another tab, so nothing more is sent from this page.", status: 0, data: {} });
      return;
    }
    f.attempt++;
    this.state = { kind: "saving", attempt: f.attempt };
    this.emit();
    let result: SaveResult;
    try {
      result = await this.opts.send(f.body);
    } catch (e) {
      if (this.disposed || this.inflight !== f) return;
      if (blocking(e)) {
        const err = e as ApiError;
        this.block(f, { reason: (err.data.reason as string) || `http_${err.status}`, message: err.message, status: err.status, data: err.data });
        return;
      }
      const auto = f.attempt <= this.retryDelays.length;
      this.state = { kind: "retrying", attempt: f.attempt, message: e instanceof Error ? e.message : String(e), auto };
      if (auto) this.retryTimer = this.sched.set(() => void this.attempt(), this.retryDelays[f.attempt - 1]);
      this.emit();
      return;
    }
    if (this.disposed || this.inflight !== f) return;
    const previous = this.head;
    this.head = result.revision.id.id;
    this.inflight = null;
    this.saves++;
    this.lastSaved = { revision: result.revision.id.id, at: Date.now(), replayed: result.replayed };
    this.opts.onSaved?.(result, f.drafts, previous);
    if (this.pending.size === 0) this.state = { kind: "saved" };
    else {
      this.state = { kind: "unsent" };
      // The quiet period for the newer edits may already have passed while this was sent.
      if (this.timer === undefined) queueMicrotask(() => this.send());
    }
    this.emit();
  }

  private block(f: NonNullable<Autosave["inflight"]>, s: Omit<Extract<SaveState, { kind: "blocked" }>, "kind">) {
    // Keep everything: the refused request's edits, overridden by anything typed since.
    this.pending = new Map([...f.drafts, ...this.pending]);
    this.inflight = null;
    this.sched.clear(this.timer);
    this.timer = undefined;
    this.state = { kind: "blocked", ...s };
    this.emit();
  }

  private build(): Snapshot {
    return {
      state: this.state,
      head: this.head,
      pending: new Map(this.pending),
      inflight: new Map(this.inflight?.drafts ?? []),
      inflightKey: this.inflight?.key,
      lastSaved: this.lastSaved,
      saves: this.saves,
    };
  }

  private emit() {
    this.snap = this.build();
    for (const l of this.listeners) l();
  }
}
