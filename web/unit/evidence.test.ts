import { describe, expect, test } from "bun:test";
import type { Media, Section } from "../src/lib/api";
import { authoredSections, canFollow, chapterLink, placedCount, placedInOverview, placedInSections, sectionStatus, stepLink, withPlacement, withSectionPlacement } from "../src/lib/evidence";

const HEAD = "f".repeat(40);
const media = (m: Partial<Media>): Media => ({
  id: 1,
  kind: "compare",
  title: "Header",
  contentType: "image/png",
  size: 1,
  duration: 0,
  status: "ready",
  headSha: HEAD,
  url: "/media/1/file",
  beforeUrl: "/media/1/before",
  chapters: [],
  stale: false,
  createdAt: "",
  ...m,
});

describe("what the Overview shows as placed evidence", () => {
  test("only comparisons placed in the Overview, in their placed order", () => {
    const shown = placedInOverview([
      media({ id: 1, placement: { place: "overview", position: 2 } }),
      media({ id: 2 }),
      media({ id: 3, kind: "image", beforeUrl: undefined, placement: { place: "overview", position: 1 } }),
      media({ id: 4, placement: { place: "overview", position: 1 } }),
      media({ id: 5, url: undefined, placement: { place: "overview", position: 3 } }),
    ]);
    expect(shown.map((m) => m.id)).toEqual([4, 1]);
  });

  test("nothing when nothing is placed", () => {
    expect(placedInOverview([media({ id: 1 }), media({ id: 2, kind: "video" })])).toEqual([]);
  });
});

const section = (id: number, title: string): Section => ({ key: `s:${id}`, id, title, body: "", auto: false, hunks: [] });
const other: Section = { key: "auto:unassigned", title: "Other changes", body: "", auto: true, hunks: [] };

describe("what each walkthrough section shows as placed evidence", () => {
  test("comparisons and diagrams with steps placed in an authored section that is shown, keyed by that section and in placed order, whether or not they are also in the Overview", () => {
    const shown = placedInSections(
      [
        media({ id: 1, sectionPlacement: { position: 2, sectionId: 7 } }),
        media({ id: 2, placement: { place: "overview", position: 1 } }),
        media({ id: 3, placement: { place: "overview", position: 2 }, sectionPlacement: { position: 1, sectionId: 7 } }),
        media({ id: 4, sectionPlacement: { position: 1, sectionId: 8 } }),
        media({ id: 5, sectionPlacement: { position: 3 } }),
        media({ id: 6, sectionPlacement: { position: 1, sectionId: 99 } }),
        media({ id: 7, url: undefined, sectionPlacement: { position: 4, sectionId: 7 } }),
        media({ id: 8, kind: "diagram", sectionPlacement: { position: 5, sectionId: 7 } }),
        media({ id: 9, kind: "diagram", url: undefined, beforeUrl: undefined, diagram: { steps: [{ title: "Entry", source: "graph LR; A-->B" }] }, sectionPlacement: { position: 3, sectionId: 7 } }),
        media({ id: 10, kind: "video", beforeUrl: undefined, sectionPlacement: { position: 6, sectionId: 7 } }),
      ],
      [section(7, "Schema"), section(8, "Handlers"), other],
    );
    expect([...shown].map(([key, list]) => [key, list.map((m) => m.id)])).toEqual([
      ["s:7", [3, 1, 9]],
      ["s:8", [4]],
    ]);
  });

  test("nothing, and the same empty value every time, when no section has evidence", () => {
    const none = placedInSections([media({ id: 1, placement: { place: "overview", position: 1 } }), media({ id: 2, sectionPlacement: { position: 1 } })], [section(7, "Schema")]);
    expect(none.size).toBe(0);
    expect(placedInSections([], [])).toBe(none);
    expect(placedInSections([media({ id: 3, sectionPlacement: { position: 1, sectionId: 99 } })], [section(7, "Schema")])).toBe(none);
  });
});

describe("where a comparison is placed in the walkthrough", () => {
  const sections = [other, section(7, "Schema"), section(8, "Handlers")];
  const authored = authoredSections(sections);
  test("authored sections carry their place in the whole walkthrough", () => {
    expect(authored.map((a) => [a.section.id, a.ordinal])).toEqual([
      [7, 2],
      [8, 3],
    ]);
  });
  test("names the section it is in, or says it is in one not shown here", () => {
    expect(sectionStatus(media({ sectionPlacement: { position: 1, sectionId: 8 } }), authored)).toEqual({ kind: "placed", placed: { position: 1, sectionId: 8 }, in: authored[1] });
    expect(sectionStatus(media({ sectionPlacement: { position: 1, sectionId: 9 } }), authored)).toEqual({ kind: "placed", placed: { position: 1, sectionId: 9 }, in: undefined });
  });
  test("says its section was removed only when the server says the placement names no section", () => {
    expect(sectionStatus(media({ sectionPlacement: { position: 1 } }), authored)).toEqual({ kind: "removed", placed: { position: 1 } });
    expect(sectionStatus(media({ placement: { place: "overview", position: 1 } }), authored)).toEqual({ kind: "none" });
  });
});

describe("withSectionPlacement", () => {
  test("changes only the named item's section placement and keeps its Overview placement", () => {
    const list = { media: [media({ id: 1, placement: { place: "overview", position: 1 } }), media({ id: 2, sectionPlacement: { position: 1, sectionId: 7 } })], checkedHead: HEAD };
    expect(withSectionPlacement(list, 1, { position: 2, sectionId: 7 })).toEqual({
      media: [media({ id: 1, placement: { place: "overview", position: 1 }, sectionPlacement: { position: 2, sectionId: 7 } }), list.media[1]],
      checkedHead: HEAD,
    });
    expect(withSectionPlacement(list, 2, undefined)?.media[1].sectionPlacement).toBeUndefined();
    expect(withSectionPlacement(undefined, 1, undefined)).toBeUndefined();
  });
});

describe("withPlacement", () => {
  test("changes only the named item and keeps the head the list was checked at", () => {
    const list = { media: [media({ id: 1 }), media({ id: 2, placement: { place: "overview", position: 1 } })], checkedHead: HEAD };
    expect(withPlacement(list, 1, { place: "overview", position: 2 })).toEqual({
      media: [media({ id: 1, placement: { place: "overview", position: 2 } }), media({ id: 2, placement: { place: "overview", position: 1 } })],
      checkedHead: HEAD,
    });
    expect(withPlacement(list, 2, undefined)).toEqual({ media: [media({ id: 1 }), media({ id: 2, placement: undefined })], checkedHead: HEAD });
    expect(withPlacement(undefined, 1, undefined)).toBeUndefined();
  });
});

describe("placed diagrams", () => {
  const steps = [
    { title: "Entry", source: "graph LR; A-->B", filePath: "a.go", line: 3, sectionKey: "auto:core" },
    { title: "Section", source: "graph LR; A-->B", sectionKey: "auto:core" },
    { title: "File", source: "graph LR; A-->B", filePath: "a.go" },
    { title: "Unlinked", source: "graph LR; A-->B" },
    { title: "Elsewhere", source: "graph LR; A-->B", filePath: "b.go", line: 1 },
    { title: "Gone section", source: "graph LR; A-->B", sectionKey: "auto:gone" },
    { title: "Gone file", source: "graph LR; A-->B", filePath: "b.go", sectionKey: "auto:core" },
    { title: "File in a section", source: "graph LR; A-->B", filePath: "a.go", sectionKey: "auto:other" },
  ];
  const diagram = (m: Partial<Media> = {}) =>
    media({ id: 7, kind: "diagram", title: "Flow", url: undefined, beforeUrl: undefined, diagram: { steps }, placement: { place: "overview", position: 1 }, ...m });
  const hunk = { id: "h1", oldStart: 1, oldLines: 2, newStart: 2, newLines: 4, header: "", adds: 2, dels: 0, count: 4 };
  const shown = {
    files: [{ path: "a.go", status: "modified" as const, adds: 2, dels: 0, hunks: [hunk] }],
    sections: [{ key: "auto:core", title: "Core", body: "", auto: true, hunks: [{ file: "a.go", hunkId: "h1" }] }],
  };

  test("are shown beside comparisons in placed order, and step-less ones are not", () => {
    const shownItems = placedInOverview([diagram({ id: 1, placement: { place: "overview", position: 2 } }), media({ id: 2, placement: { place: "overview", position: 1 } }), diagram({ id: 3, diagram: { steps: [] } })]);
    expect(shownItems.map((m) => m.id)).toEqual([2, 1]);
    expect(placedCount(shownItems)).toBe("1 comparison, 1 diagram");
    expect(placedCount([diagram({ id: 1 }), diagram({ id: 2 })])).toBe("2 diagrams");
    expect(placedCount([media({ id: 1 }), media({ id: 2 })])).toBe("2 comparisons");
  });

  test("never offer a jump to a line, say why, and open its file when it is shown", () => {
    expect(stepLink(diagram(), 0, shown)).toEqual({
      kind: "unavailable",
      reason: "Line 3 isn't linked here: Unbottle doesn't record which version of a.go it was written against.",
      file: { label: "Open a.go", target: { filePath: "a.go" } },
    });
    expect(stepLink(diagram(), 4, shown)).toEqual({
      kind: "unavailable",
      reason: "Line 1 isn't linked here: Unbottle doesn't record which version of b.go it was written against.",
      file: undefined,
    });
  });

  const sectionReason = "Section links aren't followed here: Unbottle can't confirm the section is still the one this step was written for.";

  test("never offer a jump to a section, whether or not it is on screen", () => {
    expect(stepLink(diagram(), 1, shown)).toEqual({ kind: "unavailable", reason: sectionReason });
    expect(stepLink(diagram(), 5, shown)).toEqual({ kind: "unavailable", reason: sectionReason });
    expect(stepLink(diagram(), 1, { files: [], sections: [] })).toEqual({ kind: "unavailable", reason: sectionReason });
  });

  test("open whole files that are on screen, without their section, and say when they aren't", () => {
    expect(stepLink(diagram(), 2, shown)).toEqual({ kind: "go", label: "Open a.go", target: { filePath: "a.go" } });
    expect(stepLink(diagram(), 7, shown)).toEqual({ kind: "go", label: "Open a.go", target: { filePath: "a.go" } });
    expect(stepLink(diagram(), 3, shown)).toEqual({ kind: "none" });
    expect(stepLink(diagram(), 6, shown)).toEqual({ kind: "unavailable", reason: "b.go isn't in the changes shown." });
    expect(stepLink(diagram(), 9, shown)).toEqual({ kind: "none" });
    const unlisted = { ...shown, sections: [{ ...shown.sections[0], hunks: [] }] };
    expect(stepLink(diagram(), 2, unlisted)).toEqual({ kind: "unavailable", reason: "a.go isn't in the changes shown." });
    expect(stepLink(diagram(), 2, { ...shown, files: [] })).toEqual({ kind: "unavailable", reason: "a.go isn't in the changes shown." });
    expect(stepLink(diagram(), 0, unlisted)).toEqual({
      kind: "unavailable",
      reason: "Line 3 isn't linked here: Unbottle doesn't record which version of a.go it was written against.",
      file: undefined,
    });
  });
});

describe("diagrams placed in a walkthrough section", () => {
  const steps = [
    { title: "Repeated file", source: "graph LR; A-->B", filePath: "a.go" },
    { title: "Other section's file", source: "graph LR; A-->B", filePath: "b.go" },
    { title: "Line", source: "graph LR; A-->B", filePath: "a.go", line: 3 },
    { title: "Line elsewhere", source: "graph LR; A-->B", filePath: "b.go", line: 1 },
    { title: "Section", source: "graph LR; A-->B", sectionKey: "s:7" },
    { title: "Gone file", source: "graph LR; A-->B", filePath: "c.go" },
  ];
  const diagram = media({ id: 7, kind: "diagram", title: "Flow", url: undefined, beforeUrl: undefined, diagram: { steps }, sectionPlacement: { position: 1, sectionId: 8 } });
  const hunk = (id: string) => ({ id, oldStart: 1, oldLines: 2, newStart: 2, newLines: 4, header: "", adds: 2, dels: 0, count: 4 });
  const schema: Section = { ...section(7, "Schema"), hunks: [{ file: "a.go", hunkId: "a1" }, { file: "b.go", hunkId: "b1" }] };
  const handlers: Section = { ...section(8, "Handlers"), hunks: [{ file: "a.go", hunkId: "a2" }] };
  const shown = {
    files: [
      { path: "a.go", status: "modified" as const, adds: 4, dels: 0, hunks: [hunk("a1"), hunk("a2")] },
      { path: "b.go", status: "modified" as const, adds: 2, dels: 0, hunks: [hunk("b1")] },
    ],
    sections: [schema, handlers],
  };

  test("open a file the section shows in that section, even when other sections show it too", () => {
    expect(stepLink(diagram, 0, shown, handlers)).toEqual({ kind: "go", label: "Open a.go", target: { filePath: "a.go", sectionKey: "s:8" } });
    expect(stepLink(diagram, 0, shown, schema)).toEqual({ kind: "go", label: "Open a.go", target: { filePath: "a.go", sectionKey: "s:7" } });
  });

  test("offer no jump to a file only other sections show, and say so", () => {
    expect(stepLink(diagram, 1, shown, handlers)).toEqual({ kind: "unavailable", reason: "b.go isn't in this section's changes." });
    expect(stepLink(diagram, 5, shown, handlers)).toEqual({ kind: "unavailable", reason: "c.go isn't in the changes shown." });
  });

  test("never jump to a line or a section, and open a line's file only in this section", () => {
    const lineReason = (n: number, file: string) => `Line ${n} isn't linked here: Unbottle doesn't record which version of ${file} it was written against.`;
    expect(stepLink(diagram, 2, shown, handlers)).toEqual({ kind: "unavailable", reason: lineReason(3, "a.go"), file: { label: "Open a.go", target: { filePath: "a.go", sectionKey: "s:8" } } });
    expect(stepLink(diagram, 3, shown, handlers)).toEqual({ kind: "unavailable", reason: lineReason(1, "b.go"), file: undefined });
    expect(stepLink(diagram, 4, shown, handlers)).toEqual({
      kind: "unavailable",
      reason: "Section links aren't followed here: Unbottle can't confirm the section is still the one this step was written for.",
    });
  });
});

describe("placed videos", () => {
  const chapters = [
    { startSec: 0, title: "Line", filePath: "a.go", line: 3, sectionKey: "auto:core" },
    { startSec: 5, title: "Section", sectionKey: "auto:core" },
    { startSec: 9, title: "File", filePath: "a.go" },
    { startSec: 12, title: "Unlinked" },
    { startSec: 20, title: "Gone file", filePath: "b.go" },
  ];
  const video = (m: Partial<Media> = {}) =>
    media({ id: 9, kind: "video", title: "Tour", contentType: "video/mp4", duration: 42, beforeUrl: undefined, chapters, placement: { place: "overview", position: 1 }, ...m });
  const hunk = { id: "h1", oldStart: 1, oldLines: 2, newStart: 2, newLines: 4, header: "", adds: 2, dels: 0, count: 4 };
  const shown = {
    files: [{ path: "a.go", status: "modified" as const, adds: 2, dels: 0, hunks: [hunk] }],
    sections: [{ key: "auto:core", title: "Core", body: "", auto: true, hunks: [{ file: "a.go", hunkId: "h1" }] }],
  };

  test("are shown only once processed, beside other placed kinds in placed order", () => {
    const steps = [{ title: "Entry", source: "graph LR; A-->B" }];
    const placed = placedInOverview([
      video({ id: 1, placement: { place: "overview", position: 3 } }),
      media({ id: 2, placement: { place: "overview", position: 1 } }),
      media({ id: 3, kind: "diagram", url: undefined, beforeUrl: undefined, diagram: { steps }, placement: { place: "overview", position: 2 } }),
      video({ id: 4, status: "processing", url: undefined, placement: { place: "overview", position: 4 } }),
      video({ id: 5, status: "failed", url: undefined, placement: { place: "overview", position: 5 } }),
      video({ id: 6, placement: undefined }),
    ]);
    expect(placed.map((m) => m.id)).toEqual([2, 3, 1]);
    expect(placedCount(placed)).toBe("1 comparison, 1 diagram, 1 video");
    expect(placedCount([video({ id: 1 }), video({ id: 2 })])).toBe("2 videos");
  });

  test("chapters follow the same rules as diagram steps, in a chapter's words", () => {
    expect(chapterLink(video(), 0, shown)).toEqual({
      kind: "unavailable",
      reason: "Line 3 isn't linked here: Unbottle doesn't record which version of a.go it was written against.",
      file: { label: "Open a.go", target: { filePath: "a.go" } },
    });
    expect(chapterLink(video(), 1, shown)).toEqual({
      kind: "unavailable",
      reason: "Section links aren't followed here: Unbottle can't confirm the section is still the one this chapter was written for.",
    });
    expect(chapterLink(video(), 2, shown)).toEqual({ kind: "go", label: "Open a.go", target: { filePath: "a.go" } });
    expect(chapterLink(video(), 3, shown)).toEqual({ kind: "none" });
    expect(chapterLink(video(), 4, shown)).toEqual({ kind: "unavailable", reason: "b.go isn't in the changes shown." });
    expect(chapterLink(video(), -1, shown)).toEqual({ kind: "none" });
    expect(chapterLink(video({ chapters: [] }), 0, shown)).toEqual({ kind: "none" });
  });
});

describe("what can be followed along in split view", () => {
  const chapter = { id: 1, startSec: 0, title: "Start" };
  const diagram = (steps: NonNullable<Media["diagram"]>["steps"]) => media({ kind: "diagram", contentType: "", url: undefined, diagram: { steps } });

  test("a processed video with chapters, and nothing short of that", () => {
    expect(canFollow(media({ kind: "video", chapters: [chapter] }))).toBe(true);
    expect(canFollow(media({ kind: "video" }))).toBe(false);
    expect(canFollow(media({ kind: "video", chapters: [chapter], status: "processing" }))).toBe(false);
    expect(canFollow(media({ kind: "video", chapters: [chapter], url: undefined }))).toBe(false);
  });

  test("a diagram with a step that names a file or a section", () => {
    expect(canFollow(diagram([{ title: "A", source: "" }, { title: "B", source: "", filePath: "a.go" }]))).toBe(true);
    expect(canFollow(diagram([{ title: "A", source: "", sectionKey: "s:1" }]))).toBe(true);
    expect(canFollow(diagram([{ title: "A", source: "" }]))).toBe(false);
    expect(canFollow(diagram([]))).toBe(false);
  });

  test("never a comparison or an image, even one whose chapters name code", () => {
    expect(canFollow(media({ kind: "compare", chapters: [{ ...chapter, filePath: "a.go" }] }))).toBe(false);
    expect(canFollow(media({ kind: "image", chapters: [chapter] }))).toBe(false);
  });
});
