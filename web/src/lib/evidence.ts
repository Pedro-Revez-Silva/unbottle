import type { FileDiff, Media, MediaList, MediaPlacement, Section, SectionPlacement } from "./api";

export type CodeTarget = { filePath: string; sectionKey?: string };

export type StepLink =
  | { kind: "none" }
  | { kind: "go"; label: string; target: CodeTarget }
  | { kind: "unavailable"; reason: string; file?: { label: string; target: CodeTarget } };

export type CodeShown = { files: FileDiff[]; sections: Section[] };

const compareShown = (m: Media) => m.kind === "compare" && !!m.url && !!m.beforeUrl;
const diagramShown = (m: Media) => m.kind === "diagram" && !!m.diagram?.steps.length;
const videoShown = (m: Media) => m.kind === "video" && !!m.url;
const inOverview = (m: Media) => m.placement?.place === "overview" && (compareShown(m) || diagramShown(m) || videoShown(m));

export type FollowAt = { sec?: number; step?: number };
export type FollowAlong = { staged?: number; start: (media: Media, at: FollowAt, from: string) => void; exit: () => void };

export function canFollow(m: Media) {
  if (m.kind === "video") return videoShown(m) && m.status === "ready" && m.chapters.length > 0;
  return m.kind === "diagram" && !!m.diagram?.steps.some((s) => s.filePath || s.sectionKey);
}

export const followKey = (m: Media, from: string) => `${from}:${m.id}`;

export function withPlacement(list: MediaList | undefined, id: number, placement: MediaPlacement | undefined): MediaList | undefined {
  return list && { ...list, media: list.media.map((m) => (m.id === id ? { ...m, placement } : m)) };
}

export function withSectionPlacement(list: MediaList | undefined, id: number, sectionPlacement: SectionPlacement | undefined): MediaList | undefined {
  return list && { ...list, media: list.media.map((m) => (m.id === id ? { ...m, sectionPlacement } : m)) };
}

export function placedInOverview(media: Media[]) {
  return media.filter(inOverview).sort((a, b) => a.placement!.position - b.placement!.position || a.id - b.id);
}

const NO_SECTION_EVIDENCE: ReadonlyMap<string, Media[]> = new Map();

export function placedInSections(media: Media[], sections: Section[]): ReadonlyMap<string, Media[]> {
  const live = media.filter((m) => m.sectionPlacement?.sectionId && (compareShown(m) || diagramShown(m)));
  if (!live.length) return NO_SECTION_EVIDENCE;
  const keyOf = new Map(sections.flatMap((s) => (!s.auto && s.id ? [[s.id, s.key] as const] : [])));
  const out = new Map<string, Media[]>();
  for (const m of live) {
    const key = keyOf.get(m.sectionPlacement!.sectionId!);
    if (!key) continue;
    const list = out.get(key);
    if (list) list.push(m);
    else out.set(key, [m]);
  }
  if (!out.size) return NO_SECTION_EVIDENCE;
  for (const list of out.values()) list.sort((a, b) => a.sectionPlacement!.position - b.sectionPlacement!.position || a.id - b.id);
  return out;
}

export type AuthoredSection = { section: Section & { id: number }; ordinal: number };

export function authoredSections(sections: Section[]): AuthoredSection[] {
  return sections.flatMap((section, i) => (!section.auto && section.id ? [{ section: section as Section & { id: number }, ordinal: i + 1 }] : []));
}

export type SectionStatus = { kind: "none" } | { kind: "placed"; placed: SectionPlacement; in?: AuthoredSection } | { kind: "removed"; placed: SectionPlacement };

export function sectionStatus(media: Media, authored: AuthoredSection[]): SectionStatus {
  const placed = media.sectionPlacement;
  if (!placed) return { kind: "none" };
  if (!placed.sectionId) return { kind: "removed", placed };
  return { kind: "placed", placed, in: authored.find((a) => a.section.id === placed.sectionId) };
}

const PLACED_KINDS = [
  ["compare", "comparison"],
  ["diagram", "diagram"],
  ["video", "video"],
] as const;

export function placedCount(placed: Media[]) {
  return PLACED_KINDS.flatMap(([kind, noun]) => {
    const n = placed.filter((m) => m.kind === kind).length;
    return n ? [`${n} ${noun}${n === 1 ? "" : "s"}`] : [];
  }).join(", ");
}

type CodeAnchor = { sectionKey?: string; filePath?: string; line?: number };

const showsFile = (section: Section, filePath: string) => section.hunks.some((h) => h.file === filePath);

function anchorLink(anchor: CodeAnchor | undefined, noun: "step" | "chapter", shown: CodeShown, within?: Section): StepLink {
  if (!anchor || (!anchor.filePath && !anchor.sectionKey)) return { kind: "none" };
  const { filePath, line } = anchor;
  if (!filePath) return { kind: "unavailable", reason: `Section links aren't followed here: Unbottle can't confirm the section is still the one this ${noun} was written for.` };
  const listed = shown.files.some((f) => f.path === filePath);
  const rendered = listed && (within ? showsFile(within, filePath) : shown.sections.some((s) => showsFile(s, filePath)));
  const file = rendered ? { label: `Open ${filePath}`, target: within ? { filePath, sectionKey: within.key } : { filePath } } : undefined;
  if (line) return { kind: "unavailable", reason: `Line ${line} isn't linked here: Unbottle doesn't record which version of ${filePath} it was written against.`, file };
  if (file) return { kind: "go", ...file };
  return { kind: "unavailable", reason: within && listed ? `${filePath} isn't in this section's changes.` : `${filePath} isn't in the changes shown.` };
}

export function stepLink(media: Media, index: number, shown: CodeShown, within?: Section): StepLink {
  return anchorLink(media.diagram?.steps[index], "step", shown, within);
}

export function chapterLink(media: Media, index: number, shown: CodeShown): StepLink {
  return anchorLink(media.chapters[index], "chapter", shown);
}
