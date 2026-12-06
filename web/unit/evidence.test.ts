import { describe, expect, test } from "bun:test";
import type { Media } from "../src/lib/api";
import { placedCount, placedInOverview, stepLink, withPlacement } from "../src/lib/evidence";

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
    { title: "Outside", source: "graph LR; A-->B", filePath: "a.go", line: 40 },
    { title: "Elsewhere", source: "graph LR; A-->B", filePath: "b.go", line: 1 },
    { title: "Gone section", source: "graph LR; A-->B", sectionKey: "auto:gone" },
  ];
  const diagram = (m: Partial<Media> = {}) =>
    media({ id: 7, kind: "diagram", title: "Flow", url: undefined, beforeUrl: undefined, diagram: { steps }, pinnedSteps: [0, 4, 5], placement: { place: "overview", position: 1 }, ...m });
  const hunk = { id: "h1", oldStart: 1, oldLines: 2, newStart: 2, newLines: 4, header: "", adds: 2, dels: 0, count: 4 };
  const shown = {
    files: [{ path: "a.go", status: "modified" as const, adds: 2, dels: 0, hunks: [hunk, { ...hunk, id: "h2", newStart: 30, newLines: 0 }] }],
    sections: [{ key: "auto:core", title: "Core", body: "", auto: true, hunks: [{ file: "a.go", hunkId: "h1" }] }],
  };
  const open = { label: "Open a.go", target: { sectionKey: "auto:core", filePath: "a.go" } };

  test("are shown beside comparisons in placed order, and step-less ones are not", () => {
    const shownItems = placedInOverview([diagram({ id: 1, placement: { place: "overview", position: 2 } }), media({ id: 2, placement: { place: "overview", position: 1 } }), diagram({ id: 3, diagram: { steps: [] } })]);
    expect(shownItems.map((m) => m.id)).toEqual([2, 1]);
    expect(placedCount(shownItems)).toBe("1 comparison, 1 diagram");
    expect(placedCount([diagram({ id: 1 }), diagram({ id: 2 })])).toBe("2 diagrams");
    expect(placedCount([media({ id: 1 }), media({ id: 2 })])).toBe("2 comparisons");
  });

  test("link a pinned line inside the changes shown exactly", () => {
    expect(stepLink(diagram(), 0, "current", shown)).toEqual({ kind: "go", label: "Go to a.go:3", target: { sectionKey: "auto:core", filePath: "a.go", line: 3 } });
  });

  test("link sections and whole files that are on screen", () => {
    expect(stepLink(diagram(), 1, "current", shown)).toEqual({ kind: "go", label: "Go to section “Core”", target: { sectionKey: "auto:core" } });
    expect(stepLink(diagram(), 2, "current", shown)).toEqual({ kind: "go", ...open, target: { filePath: "a.go", sectionKey: undefined } });
    expect(stepLink(diagram(), 3, "current", shown)).toEqual({ kind: "none" });
    expect(stepLink(diagram(), 6, "current", shown)).toEqual({ kind: "unavailable", reason: "The section this step links to isn't in this walkthrough." });
  });

  test("say why a line isn't offered, and still offer its file when it is on screen", () => {
    expect(stepLink(diagram({ pinnedSteps: [4, 5] }), 0, "current", shown)).toEqual({
      kind: "unavailable",
      reason: "a.go differs between pushes, and Unbottle doesn't record which one line 3 was written against.",
      file: open,
    });
    expect(stepLink(diagram({ pinnedSteps: undefined }), 0, "current", shown)).toEqual({
      kind: "unavailable",
      reason: "Couldn't confirm which version of a.go line 3 was written against.",
      file: open,
    });
    for (const check of ["checking", "failed"] as const)
      expect(stepLink(diagram(), 0, check, shown)).toEqual({ kind: "unavailable", reason: "Line 3 of a.go can't be confirmed until the latest push is checked.", file: open });
    expect(stepLink(diagram(), 4, "current", shown)).toEqual({
      kind: "unavailable",
      reason: "Line 40 of a.go isn't in the changes shown.",
      file: { label: "Open a.go", target: { sectionKey: undefined, filePath: "a.go" } },
    });
    expect(stepLink(diagram(), 5, "current", shown)).toEqual({ kind: "unavailable", reason: "Line 1 of b.go isn't in the changes shown.", file: undefined });
    expect(stepLink(diagram({ pinnedSteps: undefined }), 4, "failed", shown)).toEqual({
      kind: "unavailable",
      reason: "Line 40 of a.go isn't in the changes shown.",
      file: { label: "Open a.go", target: { sectionKey: undefined, filePath: "a.go" } },
    });
    expect(stepLink(diagram(), 2, "current", { ...shown, files: [] })).toEqual({ kind: "unavailable", reason: "a.go isn't in the changes shown." });
  });

  test("never link a line on the edges of a hunk or in one that only deletes", () => {
    const at = (line: number) => stepLink(diagram({ diagram: { steps: [{ title: "x", source: "", filePath: "a.go", line }] }, pinnedSteps: [0] }), 0, "current", shown).kind;
    expect([1, 2, 5, 6, 30].map(at)).toEqual(["unavailable", "go", "go", "unavailable", "unavailable"]);
  });
});
