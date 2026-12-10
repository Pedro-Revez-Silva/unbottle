import { describe, expect, test } from "bun:test";
import { disambiguatePaths, sectionLabel } from "../src/lib/util";

describe("disambiguatePaths", () => {
  test("keeps unique basenames bare", () => {
    const labels = disambiguatePaths(["src/a/alpha.ts", "src/b/beta.ts"]);
    expect(labels.get("src/a/alpha.ts")).toBe("alpha.ts");
    expect(labels.get("src/b/beta.ts")).toBe("beta.ts");
  });

  test("adds the shortest parent segments needed when basenames collide", () => {
    const labels = disambiguatePaths(["src/auth/index.ts", "src/api/index.ts", "src/util.ts"]);
    expect(labels.get("src/auth/index.ts")).toBe("auth/index.ts");
    expect(labels.get("src/api/index.ts")).toBe("api/index.ts");
    expect(labels.get("src/util.ts")).toBe("util.ts");
  });

  test("keeps expanding nested collisions until distinct", () => {
    const labels = disambiguatePaths(["apps/web/src/index.ts", "apps/cli/src/index.ts"]);
    expect(labels.get("apps/web/src/index.ts")).toBe("web/src/index.ts");
    expect(labels.get("apps/cli/src/index.ts")).toBe("cli/src/index.ts");
  });
});

describe("sectionLabel", () => {
  test("drops a leading ordinal that repeats the section's own position", () => {
    expect(sectionLabel("1. Data model", 1)).toBe("Data model");
    expect(sectionLabel("Step 3: API", 3)).toBe("API");
    expect(sectionLabel("2) Storage", 2)).toBe("Storage");
    expect(sectionLabel("4 — Rollout", 4)).toBe("Rollout");
  });

  test("keeps a number that means something else", () => {
    expect(sectionLabel("2. Data model", 1)).toBe("2. Data model");
    expect(sectionLabel("3D rendering", 3)).toBe("3D rendering");
    expect(sectionLabel("10 things", 10)).toBe("10 things");
    expect(sectionLabel("1.2 Migration", 1)).toBe("1.2 Migration");
  });

  test("never leaves a section without a title", () => {
    expect(sectionLabel("1. ", 1)).toBe("1. ");
  });
});
