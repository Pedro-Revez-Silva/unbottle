import { describe, expect, test } from "bun:test";
import { disambiguatePaths } from "../src/lib/util";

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
