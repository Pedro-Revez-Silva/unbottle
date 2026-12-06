import type { FileDiff, Media, MediaList, MediaPlacement, Section } from "./api";

export type CodeTarget = { sectionKey?: string; filePath?: string };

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

export function stepLink(media: Media, index: number, shown: CodeShown): StepLink {
  const step = media.diagram?.steps[index];
  if (!step || (!step.filePath && !step.sectionKey)) return { kind: "none" };
  const { sectionKey, filePath, line } = step;
  if (!filePath) {
    const section = shown.sections.find((s) => s.key === sectionKey);
    return section
      ? { kind: "go", label: `Go to section “${section.title}”`, target: { sectionKey } }
      : { kind: "unavailable", reason: "The section this step links to isn't in the changes shown." };
  }
  const rendered = shown.files.some((f) => f.path === filePath) && shown.sections.some((s) => s.hunks.some((h) => h.file === filePath));
  const file = rendered ? { label: `Open ${filePath}`, target: { sectionKey, filePath } } : undefined;
  if (line) return { kind: "unavailable", reason: `Line ${line} isn't linked here: Unbottle doesn't record which version of ${filePath} it was written against.`, file };
  return file ? { kind: "go", ...file } : { kind: "unavailable", reason: `${filePath} isn't in the changes shown.` };
}
