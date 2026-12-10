import type { Comment, DiffManifest, FileDiff } from "./api";
import { short } from "./util";

export type EarlierReason = "changed" | "file_gone" | "left_side" | "not_placed" | "unavailable" | "outside";

export type Whereabouts =
  | { kind: "as-written" }
  | { kind: "followed"; hunkId: string; path: string; line: number }
  | { kind: "earlier"; reason: EarlierReason };

const reasonText: Record<EarlierReason, string> = {
  changed: "its line has changed or been removed since",
  file_gone: "its file is no longer there",
  left_side: "it is on the old side of that version",
  not_placed: "it hasn't been placed yet",
  unavailable: "that version couldn't be read",
  outside: "its line is outside the diff on screen",
};

export const writtenOn = (c: Comment) => `Written on ${short(c.commitSha)}`;

export const earlierNote = (c: Comment, reason: EarlierReason) => `${writtenOn(c)}, an earlier version: ${reasonText[reason]}.`;

export function whereabouts(root: Comment, manifest: DiffManifest | undefined): Whereabouts {
  if (manifest && root.commitSha === manifest.to) return { kind: "as-written" };
  const p = root.placement;
  if (!p) return readBeforeAPush(root, manifest) ? { kind: "earlier", reason: "not_placed" } : { kind: "as-written" };
  if (p.reason !== undefined) return { kind: "earlier", reason: p.reason };
  if (!manifest || p.revision !== manifest.to || p.line === undefined || !p.path) return { kind: "earlier", reason: "not_placed" };
  const line = p.line;
  const hunk = manifest.files.find((f) => f.path === p.path)?.hunks.find((h) => h.newLines > 0 && line >= h.newStart && line < h.newStart + h.newLines);
  return hunk ? { kind: "followed", hunkId: hunk.id, path: p.path, line } : { kind: "earlier", reason: "outside" };
}

export function readBeforeAPush(root: Comment, manifest: DiffManifest | undefined) {
  return !!manifest && !root.parentId && !!root.filePath && !!root.line && !!root.commitSha && root.commitSha !== manifest.to;
}

export type Anchor = { hunkId: string; side: "LEFT" | "RIGHT"; line: number };

export function anchorOf(c: Comment, where: Whereabouts, files: ReadonlyMap<string, FileDiff>, hunks: { has: (id: string) => boolean }): Anchor | undefined {
  if (!c.filePath || !c.line || where.kind === "earlier") return undefined;
  if (where.kind === "followed") return { hunkId: where.hunkId, side: "RIGHT", line: where.line };
  const line = c.line;
  const side = c.side ?? "RIGHT";
  if (c.hunkId && hunks.has(c.hunkId)) return { hunkId: c.hunkId, side, line };
  const hunk = files.get(c.filePath)?.hunks.find((h) => {
    const [start, count] = side === "LEFT" ? [h.oldStart, h.oldLines] : [h.newStart, h.newLines];
    return line >= start && line < start + Math.max(count, 1);
  });
  return hunk && { hunkId: hunk.id, side, line };
}

export function rootOf(c: Comment, byId: Map<number, Comment>) {
  return c.parentId ? (byId.get(c.parentId) ?? c) : c;
}

export function earlierByFile(comments: Comment[], manifest: DiffManifest | undefined) {
  const out = new Map<string, number>();
  for (const c of comments) {
    if (c.parentId || !c.filePath || whereabouts(c, manifest).kind !== "earlier") continue;
    const path = c.placement?.path ?? c.filePath;
    out.set(path, (out.get(path) ?? 0) + 1);
  }
  return out;
}
