import type { FileDiff, Media, MediaList, MediaPlacement, Section } from "./api";

export type EvidenceCheck = "current" | "confirming" | "checking" | "failed";

export type CodeTarget = { sectionKey?: string; filePath?: string; line?: number };

export type StepLink =
  | { kind: "none" }
  | { kind: "go"; label: string; target: CodeTarget }
  | { kind: "unavailable"; reason: string; file?: { label: string; target: CodeTarget } };

export type CodeShown = { files: FileDiff[]; sections: Section[] };

const compareShown = (m: Media) => m.kind === "compare" && !!m.url && !!m.beforeUrl;
const diagramShown = (m: Media) => m.kind === "diagram" && !!m.diagram?.steps.length;
const inOverview = (m: Media) => m.placement?.place === "overview" && (compareShown(m) || diagramShown(m));

export function withPlacement(list: MediaList | undefined, id: number, placement: MediaPlacement | undefined): MediaList | undefined {
  return list && { ...list, media: list.media.map((m) => (m.id === id ? { ...m, placement } : m)) };
}

export function placedInOverview(media: Media[]) {
  return media.filter(inOverview).sort((a, b) => a.placement!.position - b.placement!.position || a.id - b.id);
}

export function placedCount(placed: Media[]) {
  const count = (n: number, one: string) => (n ? [`${n} ${one}${n === 1 ? "" : "s"}`] : []);
  const comparisons = placed.filter((m) => m.kind === "compare").length;
  return [...count(comparisons, "comparison"), ...count(placed.length - comparisons, "diagram")].join(", ");
}

const inChangesShown = (file: FileDiff, line: number) => file.hunks.some((h) => h.newLines > 0 && line >= h.newStart && line < h.newStart + h.newLines);

export function stepLink(media: Media, index: number, check: EvidenceCheck, shown: CodeShown): StepLink {
  const step = media.diagram?.steps[index];
  if (!step || (!step.filePath && !step.sectionKey)) return { kind: "none" };
  const { sectionKey, filePath, line } = step;
  if (!filePath) {
    const section = shown.sections.find((s) => s.key === sectionKey);
    return section
      ? { kind: "go", label: `Go to section “${section.title}”`, target: { sectionKey } }
      : { kind: "unavailable", reason: "The section this step links to isn't in this walkthrough." };
  }
  const diff = shown.files.find((f) => f.path === filePath);
  const file = diff && { label: `Open ${filePath}`, target: { sectionKey, filePath } };
  if (!line) return file ? { kind: "go", ...file } : { kind: "unavailable", reason: `${filePath} isn't in the changes shown.` };
  const unavailable = (reason: string): StepLink => ({ kind: "unavailable", reason, file });
  if (!diff || !inChangesShown(diff, line)) return unavailable(`Line ${line} of ${filePath} isn't in the changes shown.`);
  if (check !== "current") return unavailable(`Line ${line} of ${filePath} can't be confirmed until the latest push is checked.`);
  if (!media.pinnedSteps) return unavailable(`Couldn't confirm which version of ${filePath} line ${line} was written against.`);
  if (!media.pinnedSteps.includes(index)) return unavailable(`${filePath} differs between pushes, and Unbottle doesn't record which one line ${line} was written against.`);
  return { kind: "go", label: `Go to ${filePath}:${line}`, target: { sectionKey, filePath, line } };
}
