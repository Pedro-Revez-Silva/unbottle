import { describe, expect, test } from "bun:test";
import type { Media } from "../src/lib/api";
import { placedInOverview, withPlacement } from "../src/lib/evidence";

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
