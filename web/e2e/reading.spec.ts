import { appendFileSync, readFileSync, writeFileSync } from "node:fs";
import { resolve } from "node:path";
import { test, expect, openInspector, refresh } from "./fixtures";
import { largePRTiming, type Opening } from "./large-pr-timing";

test("phone sync feedback stays within the viewport during an outage", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await app.setGitHubDown(true);
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: "Phone outage layout check." });
  const indicator = page.getByRole("button", { name: /Saved in Unbottle · GitHub unreachable/ });
  await expect(indicator).toBeVisible();
  await expect(page.locator(".sync-incoming")).toContainText("GitHub unreachable");
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(390);
  const status = await indicator.boundingBox();
  expect(status).not.toBeNull();
  expect(status!.x + status!.width).toBeLessThanOrEqual(390);
  await indicator.click();
  const panel = page.getByRole("dialog", { name: "GitHub sync" });
  await expect(panel).toBeVisible();
  const bounds = await panel.boundingBox();
  expect(bounds).not.toBeNull();
  expect(bounds!.x + bounds!.width).toBeLessThanOrEqual(390);
});
import type { Page } from "@playwright/test";

type App = { git: (...args: string[]) => string; api: (page: Page, method: string, path: string, data?: unknown) => Promise<unknown> };

const lines = (n: number, label: string) => Array.from({ length: n }, (_, j) => `\t_ = ${j} // ${label} ${j}`).join("\n");

async function manyFilePR(app: App, page: Page, bigChanges = [10, 180]) {
  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-q", "main");
  writeFileSync(resolve(source, "big.go"), `package many\n\nfunc Big() {\n${lines(200, "base")}\n}\n`);
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Big file");
  app.git("checkout", "-q", "-b", "feature/many");
  writeFileSync(resolve(source, "big.go"), `package many\n\nfunc Big() {\n${bigChanges.reduce((text, n) => text.replace(`base ${n}\n`, `changed ${n}\n`), lines(200, "base"))}\n}\n`);
  for (let i = 0; i < 12; i++) {
    const body = lines(30, "line");
    writeFileSync(resolve(source, `pkg${String(i).padStart(2, "0")}.go`), `package many\n\nfunc F${i}() {\n${body}\n}\n`);
  }
  writeFileSync(resolve(source, "pkg00.go"), `package many\n\n// ${"long ".repeat(80)}end\nfunc F0() {}\n`);
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Many files");
  app.git("checkout", "-q", "feature/greeting");
  await app.api(page, "POST", "/api/repos/project/fetch");
  return (await app.api(page, "POST", "/api/prs", {
    repo: "project", title: "Many files", body: "", baseRef: "main", headRef: "feature/many", publish: false,
  })) as { id: number };
}

test("keyboard navigation keeps the current file in view and the inspector stays closed until pinned", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await manyFilePR(app, page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".line:not(.placeholder)").first()).toBeVisible();

  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  await page.keyboard.press("n");
  await outline.getByRole("button", { name: "big.go", exact: true }).click();
  await page.keyboard.press("j");
  await expect(page.locator(".sticky-file .path")).toHaveText("big.go");
  await expect(outline.locator('.outline-files [aria-current="location"]')).toHaveText("big.go");
  await expect
    .poll(async () => {
      const sticky = await page.locator(".sticky-file").boundingBox();
      const tops = await page.locator(".diff-scroll .hunk-row").evaluateAll((els) => els.map((e) => e.getBoundingClientRect().top));
      return !!sticky && tops.some((t) => Math.abs(t - (sticky.y + sticky.height)) <= 2);
    })
    .toBe(true);
  await expect(page.locator(".diff-scroll .line").filter({ hasText: "changed 180" })).toBeVisible();

  await page.keyboard.press("]");
  await expect(page.locator(".sticky-file")).toHaveCount(0);
  await expect(outline.locator('.outline-files [aria-current="location"]')).not.toHaveText("big.go");

  await page.keyboard.press("?");
  const dialog = page.getByRole("dialog", { name: "Keyboard shortcuts" });
  await expect(dialog).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(dialog).toBeHidden();

  const inspector = page.locator("aside.side");
  await expect(inspector).toHaveCount(0);
  await page.keyboard.press("s");
  await expect(inspector).toBeVisible();
  await page.reload();
  await expect(page.locator(".line:not(.placeholder)").first()).toBeVisible();
  await expect(inspector).toHaveCount(0);

  await openInspector(page, "Details");
  await inspector.getByRole("button", { name: "Keep the inspector open" }).click();
  await page.reload();
  await expect(page.locator(".line:not(.placeholder)").first()).toBeVisible();
  await expect(inspector).toBeVisible();
});

type Diff = { files: { path: string; hunks: { id: string }[] }[] };
type Walk = { sections: { key: string; title: string; auto: boolean }[] };

async function twoSectionPR(app: App, page: Page) {
  const pr = await manyFilePR(app, page, [10, 18, 180]);
  const diff = (await app.api(page, "GET", `/api/prs/${pr.id}/diff`)) as Diff;
  const hunks = (path: string) => diff.files.find((f) => f.path === path)!.hunks.map((h) => h.id);
  const [bigStart, bigMiddle, bigEnd] = hunks("big.go");
  expect(bigEnd, "big.go changes in three separate hunks").toBeDefined();
  const walkthrough = (await app.api(page, "PUT", `/api/prs/${pr.id}/walkthrough`, {
    sections: [
      { title: "Where Big starts", body: "", hunks: [bigStart, ...hunks("pkg01.go"), ...hunks("pkg02.go")] },
      { title: "Where Big ends", body: "", hunks: [...["pkg03.go", "pkg04.go", "pkg05.go", "pkg06.go"].flatMap(hunks), bigMiddle, bigEnd] },
    ],
  })) as Walk;
  const key = (title: string) => walkthrough.sections.find((s) => s.title === title)!.key;
  return { ...pr, starts: key("Where Big starts"), ends: key("Where Big ends") };
}

const bigStart = (page: Page) => page.locator(".diff-scroll .line").filter({ hasText: "changed 10" });
const bigMiddle = (page: Page) => page.locator(".diff-scroll .line").filter({ hasText: /\bchanged 18\b/ });
const bigEnd = (page: Page) => page.locator(".diff-scroll .line").filter({ hasText: "changed 180" });

test("a file chosen inside a walkthrough section opens that section's part of it, by mouse on a desktop and by keyboard in the phone drawer", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await twoSectionPR(app, page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".line:not(.placeholder)").first()).toBeVisible();
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  const section = (title: string) => outline.locator("button.outline-section").filter({ hasText: title });

  await section("Where Big ends").click();
  await expect(section("Where Big ends")).toHaveAttribute("aria-current", "location");
  await outline.getByRole("button", { name: "big.go", exact: true }).click();
  await expect(bigMiddle(page)).toBeInViewport();
  await expect(bigStart(page)).not.toBeInViewport();
  await expect(section("Where Big ends")).toHaveAttribute("aria-current", "location");
  await expect(outline.locator('.outline-files [aria-current="location"]')).toHaveText("big.go");

  await section("Where Big starts").click();
  await outline.getByRole("button", { name: "big.go", exact: true }).click();
  await expect(bigStart(page)).toBeInViewport();
  await expect(bigMiddle(page)).not.toBeInViewport();
  await expect(section("Where Big starts")).toHaveAttribute("aria-current", "location");

  await section("Other changes").click();
  await outline.getByRole("button", { name: "pkg07.go", exact: true }).click();
  await expect(page.locator(".diff-scroll .file-row").filter({ hasText: "pkg07.go" })).toBeInViewport();
  await expect(section("Other changes")).toHaveAttribute("aria-current", "location");

  await page.setViewportSize({ width: 390, height: 844 });
  const drawer = page.getByRole("navigation", { name: "Panels" }).getByRole("button", { name: /^Walkthrough/ });
  const openDrawer = async () => {
    await drawer.focus();
    await page.keyboard.press("Enter");
    await expect.poll(() => outline.evaluate((e) => e.contains(document.activeElement))).toBe(true);
  };
  await openDrawer();
  await section("Where Big ends").focus();
  await page.keyboard.press("Enter");
  await expect(outline).toBeHidden();
  await openDrawer();
  await outline.getByRole("button", { name: "big.go", exact: true }).focus();
  await page.keyboard.press("Enter");
  await expect(outline).toBeHidden();
  await expect(bigMiddle(page)).toBeInViewport();
  await expect(bigStart(page)).not.toBeInViewport();
});

test("a diagram step naming a section and file opens that section's part, while a link without a section and an exact line keep their own target", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await twoSectionPR(app, page);
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: "Is 180 right?", filePath: "big.go", line: 184, side: "RIGHT" });
  await app.api(page, "POST", `/api/prs/${pr.id}/diagrams`, {
    title: "Big, end to start",
    steps: [
      { title: "The end", source: "graph LR\n  A --> B", sectionKey: pr.ends, filePath: "big.go" },
      { title: "The start, named by line", source: "graph LR\n  A --> C", sectionKey: pr.ends, filePath: "big.go", line: 14 },
    ],
  });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".line:not(.placeholder)").first()).toBeVisible();
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  const section = (title: string) => outline.locator("button.outline-section").filter({ hasText: title });

  await openInspector(page, "Conversation");
  await page.locator("aside.side").getByRole("button", { name: "big.go:184", exact: true }).click();
  await expect(bigEnd(page)).toBeInViewport();
  await expect(bigStart(page)).not.toBeInViewport();

  await section("Where Big starts").click();
  await expect(bigStart(page)).toBeInViewport();
  await expect(bigMiddle(page)).not.toBeInViewport();
  await openInspector(page, "Media");
  await expect(page.getByRole("button", { name: "Step 1: The end" })).toHaveAttribute("aria-current", "step");
  await expect(bigMiddle(page)).toBeInViewport();
  await expect(bigStart(page)).not.toBeInViewport();
  await expect(section("Where Big ends")).toHaveAttribute("aria-current", "location");
  await page.getByRole("button", { name: "Next step" }).click();
  await expect(page.getByRole("button", { name: "Step 2: The start, named by line" })).toHaveAttribute("aria-current", "step");
  await expect(bigStart(page)).toBeInViewport();
  await expect(bigStart(page)).toHaveClass(/\bfocus\b/);
});

test("a diagram placed in the Overview opens the files its steps name, and offers neither a section nor a line as a jump", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await twoSectionPR(app, page);
  await app.api(page, "POST", `/api/prs/${pr.id}/diagrams`, { title: "Notes", steps: [{ title: "Unlinked", source: "graph LR\n  A --> B" }] });
  const placed = (await app.api(page, "POST", `/api/prs/${pr.id}/diagrams`, {
    title: "Big, end to start",
    steps: [
      { title: "The end", source: "graph LR\n  A --> B", sectionKey: pr.ends },
      { title: "Package seven", source: "graph LR\n  A --> C", filePath: "pkg07.go" },
      { title: "The start, named by line", source: "graph LR\n  A --> D", sectionKey: pr.starts, filePath: "big.go", line: 14 },
    ],
  })) as { id: number };
  await app.api(page, "PUT", `/api/media/${placed.id}/placement`, { place: "overview" });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".line:not(.placeholder)").first()).toBeVisible();
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  const section = (title: string) => outline.locator("button.outline-section").filter({ hasText: title });
  const figure = page.getByRole("region", { name: "Overview" }).getByRole("figure", { name: "Big, end to start" });

  await expect(figure.locator(".diagram-link")).toHaveText("Section links aren't followed here: Unbottle can't confirm the section is still the one this step was written for.");
  await expect(figure.locator(".diagram-link").getByRole("button")).toHaveCount(0);
  await expect(page.locator(`[id="section-${pr.ends}"]`)).not.toBeInViewport();

  await figure.getByRole("button", { name: "Step 2: Package seven" }).click();
  await figure.getByRole("button", { name: "Open pkg07.go", exact: true }).click();
  await expect(page.locator(".diff-scroll .file-row").filter({ hasText: "pkg07.go" })).toBeInViewport();
  await expect(bigStart(page)).not.toBeInViewport();

  await page.locator(".diff-scroll").evaluate((el) => el.scrollTo(0, 0));
  await figure.getByRole("button", { name: "Step 3: The start, named by line" }).click();
  await expect(figure.locator(".diagram-caption")).toHaveText("The start, named by line");
  await page.waitForTimeout(300);
  expect(await page.locator(".diff-scroll").evaluate((el) => el.scrollTop)).toBe(0);
  await expect(figure.locator(".diagram-link")).toHaveText("Line 14 isn't linked here: Unbottle doesn't record which version of big.go it was written against. Open big.go");
  await figure.getByRole("button", { name: "Open big.go", exact: true }).focus();
  await page.keyboard.press("Enter");
  await expect(page.locator(".diff-scroll .file-row").filter({ hasText: "big.go" }).first()).toBeInViewport();
  await expect(section("Where Big starts")).toHaveAttribute("aria-current", "location");
  await expect(page.locator(".diff-scroll .line.focus")).toHaveCount(0);

  const head = ((await app.api(page, "GET", `/api/prs/${pr.id}`)) as { headSha: string }).headSha;
  await page.goto(`${app.url}/prs/${pr.id}?since=${head}`);
  await expect(page.getByText("No changes in this range.")).toBeVisible();
  await expect(figure.locator(".diagram-caption")).toHaveText("The end");
  await expect(figure.locator(".diagram-link")).toHaveText("Section links aren't followed here: Unbottle can't confirm the section is still the one this step was written for.");
  await figure.getByRole("button", { name: "Step 2: Package seven" }).click();
  await expect(figure.locator(".diagram-link")).toHaveText("pkg07.go isn't in the changes shown.");
  await expect(figure.locator(".diagram-link").getByRole("button")).toHaveCount(0);
});

test("a diagram placed in a walkthrough section opens a file that several sections show in that section's part, and offers no jump to another section's file, a section or a line", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await twoSectionPR(app, page);
  const ids = ((await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`)) as { sections: { key: string; id: number }[] }).sections;
  const idOf = (key: string) => ids.find((s) => s.key === key)!.id;
  const diagram = async (title: string, steps: object[], sectionKey: string) => {
    const made = (await app.api(page, "POST", `/api/prs/${pr.id}/diagrams`, { title, steps })) as { id: number };
    await app.api(page, "PUT", `/api/media/${made.id}/section-placement`, { sectionId: idOf(sectionKey) });
  };
  await diagram(
    "Big, at its end",
    [
      { title: "Big", source: "graph LR\n  A --> B", filePath: "big.go" },
      { title: "Package one", source: "graph LR\n  A --> C", filePath: "pkg01.go" },
      { title: "The start, named by line", source: "graph LR\n  A --> D", filePath: "big.go", line: 14 },
      { title: "The end", source: "graph LR\n  A --> E", sectionKey: pr.ends },
    ],
    pr.ends,
  );
  await diagram("Big, at its start", [{ title: "Big", source: "graph LR\n  A --> B", filePath: "big.go" }], pr.starts);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".line:not(.placeholder)").first()).toBeVisible();
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  const section = (title: string) => outline.locator("button.outline-section").filter({ hasText: title });
  const scroller = page.locator(".diff-scroll");
  const disclosure = (title: string) => page.locator(".section-evidence").filter({ has: page.locator("summary", { hasText: `Diagram: ${title}` }) });

  await section("Where Big ends").click();
  const ends = disclosure("Big, at its end");
  await ends.locator("summary").click();
  const figure = ends.getByRole("figure", { name: "Big, at its end" });
  await expect(figure.locator(".diagram-canvas svg")).toBeVisible();
  await expect(figure.locator(".diagram-link")).toHaveText("Open big.go");
  const top = await scroller.evaluate((el) => el.scrollTop);
  await figure.getByRole("button", { name: "Step 2: Package one" }).click();
  await expect(figure.locator(".diagram-link")).toHaveText("pkg01.go isn't in this section's changes.");
  await expect(figure.locator(".diagram-link").getByRole("button")).toHaveCount(0);
  await figure.getByRole("button", { name: "Step 4: The end" }).click();
  await expect(figure.locator(".diagram-link")).toHaveText("Section links aren't followed here: Unbottle can't confirm the section is still the one this step was written for.");
  await figure.getByRole("button", { name: "Step 3: The start, named by line" }).click();
  await expect(figure.locator(".diagram-link")).toHaveText("Line 14 isn't linked here: Unbottle doesn't record which version of big.go it was written against. Open big.go");
  await page.waitForTimeout(300);
  expect(await scroller.evaluate((el) => el.scrollTop)).toBe(top);

  await figure.getByRole("button", { name: "Open big.go", exact: true }).focus();
  await page.keyboard.press("Enter");
  await expect(bigMiddle(page)).toBeInViewport();
  await expect(bigStart(page)).not.toBeInViewport();
  await expect(section("Where Big ends")).toHaveAttribute("aria-current", "location");
  await expect(page.locator(".diff-scroll .line.focus")).toHaveCount(0);

  await scroller.evaluate((el) => el.scrollTo(0, 0));
  const starts = disclosure("Big, at its start");
  await starts.locator("summary").click();
  await starts.getByRole("figure", { name: "Big, at its start" }).getByRole("button", { name: "Open big.go", exact: true }).click();
  await expect(bigStart(page)).toBeInViewport();
  await expect(section("Where Big starts")).toHaveAttribute("aria-current", "location");

  await section("Where Big ends").click();
  await expect(ends).toHaveAttribute("open");
  await ends.getByRole("figure", { name: "Big, at its end" }).getByRole("button", { name: "Step 1: Big" }).click();
  await ends.getByRole("button", { name: "Open big.go", exact: true }).click();
  await expect(bigMiddle(page)).toBeInViewport();
  await expect(bigStart(page)).not.toBeInViewport();
  await expect(section("Where Big ends")).toHaveAttribute("aria-current", "location");
});

test("a line link naming another section lands on the hunk that holds the line while hunk bodies are still loading, and stays there once they arrive", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await twoSectionPR(app, page);
  await app.api(page, "POST", `/api/prs/${pr.id}/diagrams`, {
    title: "Just after the start",
    steps: [{ title: "Line 17", source: "graph LR\n  A --> B", sectionKey: pr.ends, filePath: "big.go", line: 17 }],
  });
  let release!: () => void;
  const released = new Promise<void>((resolve) => (release = resolve));
  await page.route(`**/api/prs/${pr.id}/hunks*`, async (route) => {
    await released;
    await route.fallback();
  });
  await page.goto(`${app.url}/prs/${pr.id}`);
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  const section = (title: string) => outline.locator("button.outline-section").filter({ hasText: title });
  await expect(section("Other changes")).toBeVisible();
  await openInspector(page, "Conversation");
  await section("Other changes").click();
  await expect(section("Other changes")).toHaveAttribute("aria-current", "location");

  await openInspector(page, "Media");
  await expect(page.getByRole("button", { name: "Step 1: Line 17" })).toHaveAttribute("aria-current", "step");
  const hunk = (header: string) => page.locator(".diff-scroll .hunk-row").filter({ hasText: header });
  await expect(hunk("+11,7 @@")).toBeInViewport();
  await expect(hunk("+19,7 @@")).not.toBeInViewport();
  release();
  const line17 = page.locator(".diff-scroll .line").filter({ hasText: /\bbase 13\b/ });
  await expect(line17).toBeInViewport();
  await expect(line17).toHaveClass(/\bfocus\b/);
  await expect(hunk("+19,7 @@")).not.toBeInViewport();
});

test("wrapping long lines measures rows and unwrapping restores fixed heights", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await manyFilePR(app, page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  const long = page.locator(".line").filter({ hasText: "long long" }).first();
  await expect(long).toBeVisible();
  await expect.poll(() => long.evaluate((e) => e.getBoundingClientRect().height)).toBe(22);

  await page.keyboard.press("w");
  await expect(page.locator(".diff-scroll")).toHaveClass(/wrap-lines/);
  await expect.poll(() => long.evaluate((e) => e.getBoundingClientRect().height)).toBeGreaterThan(40);
  await expectNoOverlap(page);

  await page.keyboard.press("w");
  await expect.poll(() => long.evaluate((e) => e.getBoundingClientRect().height)).toBe(22);
  await expectNoOverlap(page);
});

async function expectNoOverlap(page: Page) {
  await expect
    .poll(() =>
      page.locator(".diff-scroll").evaluate((scroller) =>
        [".vrow", ".line"].every((selector) => {
          const boxes = [...scroller.querySelectorAll(selector)].map((r) => r.getBoundingClientRect()).sort((a, b) => a.top - b.top);
          return boxes.every((b, i) => i === 0 || b.top >= boxes[i - 1].bottom - 0.5);
        }),
      ),
    )
    .toBe(true);
}

test("phones put the walkthrough and inspector in drawers, and a tablet keeps the rail and floats the inspector", async ({ app, page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  await expect(outline).toBeHidden();
  await expect(page.locator("aside.side")).toBeHidden();

  await page.getByRole("navigation", { name: "Panels" }).getByRole("button", { name: /^Walkthrough/ }).click();
  await expect(outline).toBeVisible();
  await outline.locator(".outline-section").nth(1).click();
  await expect(outline).toBeHidden();

  await page.getByRole("navigation", { name: "Panels" }).getByRole("button", { name: /^Walkthrough/ }).click();
  await expect(outline.locator(":focus")).toHaveCount(1);
  await outline.getByRole("button", { name: "Overview", exact: true }).focus();
  await page.keyboard.press("Enter");
  await expect(outline).toBeHidden();
  await expect(page.getByRole("region", { name: "Overview" })).toBeFocused();
  await expect(page.getByRole("region", { name: "Overview" })).toBeInViewport();

  const main = page.locator("#main-content");
  const details = page.getByRole("navigation", { name: "Panels" }).getByRole("button", { name: "Details" });
  await details.click();
  await expect(page.locator("aside.side")).toBeVisible();
  await expect(main).toHaveAttribute("inert", "");
  await page.keyboard.press("Escape");
  await expect(page.locator("aside.side")).toBeHidden();
  await expect(main).not.toHaveAttribute("inert", "");
  await expect(details).toBeFocused();
  const width = await page.evaluate(() => document.documentElement.scrollWidth);
  expect(width).toBeLessThanOrEqual(390);

  await page.setViewportSize({ width: 1024, height: 768 });
  await expect(page.getByRole("navigation", { name: "Panels" })).toHaveCount(0);
  await expect(outline).toBeVisible();
  const rail = page.getByRole("button", { name: "Walkthrough", exact: true });
  await expect(rail).toHaveAttribute("aria-expanded", "true");
  await rail.click();
  await expect(outline).toBeHidden();
  await rail.click();
  await expect(outline).toBeVisible();
  const trigger = page.getByRole("group", { name: "Inspector" }).getByRole("button", { name: "Details" });
  await trigger.click();
  await expect(page.locator("aside.side")).toBeVisible();
  await expect(main).toHaveAttribute("inert", "");
  await page.keyboard.press("Escape");
  await expect(page.locator("aside.side")).toBeHidden();
  await expect(trigger).toBeFocused();
});

test("a failed viewed save rolls the checkbox back and says so", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await page.route(`**/api/prs/${pr.id}/viewed`, (route) =>
    route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "disk full" }) }),
  );
  const box = page.getByRole("checkbox", { name: "Viewed", exact: true }).first();
  await expect(box).not.toBeChecked();
  const [failedSave] = await Promise.all([
    page.waitForResponse((response) =>
      response.url() === `${app.url}/api/prs/${pr.id}/viewed`
      && response.request().method() === "PUT" && response.status() === 500),
    box.click(),
  ]);
  expect(failedSave.request().postDataJSON()).toMatchObject({ viewed: true });
  await expect(page.getByRole("alert")).toContainText("Couldn't save viewed state: disk full");
  await expect(box).not.toBeChecked();
});

test("an unknown PR shows a way back instead of a bare error", async ({ app, page }) => {
  await app.signIn(page);
  await page.goto(`${app.url}/prs/999`);
  await expect(page.getByRole("heading", { name: "Pull request not found" })).toBeVisible();
  await expect(page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Repositories" })).toBeVisible();
  await page.getByRole("link", { name: "Go to the Inbox" }).click();
  await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
});

test("an unknown address shows the app's navigation and ways back, by mouse and by keyboard", async ({ app, page }) => {
  await app.signIn(page);
  await page.goto(`${app.url}/no/such/page`);
  await expect(page.getByRole("heading", { name: "Page not found", level: 1 })).toBeVisible();
  const nav = page.getByRole("navigation", { name: "Main" });
  for (const name of ["Inbox", "Repositories", "Settings"]) await expect(nav.getByRole("link", { name })).toBeVisible();
  await expect(page.getByRole("button", { name: /^Account/ })).toBeVisible();
  await expect(page).toHaveTitle("Page not found · Unbottle");
  await page.getByRole("link", { name: "Browse repositories" }).click();
  await expect(page.getByRole("heading", { name: "Repositories", level: 1 })).toBeVisible();
  await expect(page).toHaveTitle("Repositories · Unbottle");

  await page.goto(`${app.url}/prs/999/files`);
  await expect(page.getByRole("heading", { name: "Page not found", level: 1 })).toBeVisible();
  const inbox = page.getByRole("link", { name: "Go to the Inbox" });
  for (let i = 0; i < 20 && !(await inbox.evaluate((e) => e === document.activeElement)); i += 1) await page.keyboard.press("Tab");
  await expect(inbox).toBeFocused();
  await page.keyboard.press("Enter");
  await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
});

test("the review page keeps the app's navigation and leads back to its repository and the Inbox", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(app.url);
  await page.getByRole("link").filter({ hasText: pr.title }).first().click();
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const nav = page.getByRole("navigation", { name: "Main" });
  for (const name of ["Inbox", "Repositories", "Settings"]) await expect(nav.getByRole("link", { name })).toBeVisible();
  await expect(page.getByRole("link", { name: "New PR" })).toHaveCount(0);
  await expect(page.getByRole("banner")).toHaveCount(1);
  for (const name of ["Refresh", "Mark reviewed", "Keyboard shortcuts"]) await expect(page.getByRole("button", { name })).toBeVisible();
  const repo = page.getByRole("navigation", { name: "Breadcrumbs" }).getByRole("link", { name: "project" });
  await expect(repo).toBeVisible();

  await repo.click();
  await expect(page.getByRole("heading", { name: "project", level: 1 })).toBeVisible();
  await expect(page.getByRole("navigation", { name: "Repository" }).getByRole("link", { name: "Code" })).toHaveAttribute("aria-current", "page");
  await page.goBack();
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");

  await nav.getByRole("link", { name: "Settings" }).focus();
  await page.keyboard.press("Tab");
  await expect(repo).toBeFocused();
  await page.keyboard.press("Enter");
  await expect(page.getByRole("heading", { name: "project", level: 1 })).toBeVisible();
  await page.goBack();
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await nav.getByRole("link", { name: "Inbox" }).click();
  await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
});

const why = "Readers took the old greeting for an error, so it now names the product. See [the report](https://example.invalid/report).";

async function describe(app: { api: App["api"] }, page: Page, id: number, body: string) {
  await app.api(page, "PATCH", `/api/prs/${id}`, { body });
}

async function readOnly(github: string, login: string) {
  expect((await fetch(`${github}/_fake/permission?repo=fixture/project&login=${login}&perm=pull`, { method: "POST" })).ok).toBe(true);
}

async function accessibleNames(page: Page) {
  const cdp = await page.context().newCDPSession(page);
  const { nodes } = (await cdp.send("Accessibility.getFullAXTree")) as { nodes: { ignored: boolean; name?: { value?: string } }[] };
  await cdp.detach();
  return nodes.filter((n) => !n.ignored).map((n) => n.name?.value ?? "");
}

const scrollTop = (page: Page) => page.locator(".diff-scroll").evaluate((e) => e.scrollTop);
const sectionOffset = (page: Page) =>
  page.locator(".diff-scroll").evaluate((scroller) => {
    const first = scroller.querySelector(".section-row");
    const dock = scroller.querySelector(".doc-dock")!.getBoundingClientRect();
    return first ? Math.round(first.getBoundingClientRect().top - dock.bottom) + 0 : null;
  });

test("a reviewer opens a PR on its description, above the first section, on a desktop and on a phone", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await describe(app, page, pr.id, why);
  for (const viewport of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
    const reader = await (await browser.newContext({ viewport })).newPage();
    await app.signIn(reader, "reviewer");
    await reader.getByRole("link", { name: /A clearer greeting/ }).first().click();
    const card = reader.getByRole("region", { name: "Overview" });
    await expect(card.locator(".md")).toHaveText("Readers took the old greeting for an error, so it now names the product. See the report.");
    await expect(card).toBeInViewport({ ratio: 1 });
    await expect(reader.getByRole("navigation", { name: "Walkthrough" })).toBeVisible({ visible: viewport.width > 860 });
    await expect(reader.locator("aside.side")).toHaveCount(0);
    const title = (await reader.getByRole("heading", { name: "A clearer greeting", level: 1 }).boundingBox())!;
    const dock = (await reader.locator(".doc-dock").boundingBox())!;
    const cardBox = (await card.boundingBox())!;
    const first = (await reader.locator(".section-row").first().boundingBox())!;
    expect(cardBox.y + cardBox.height).toBeLessThanOrEqual(first.y + 0.5);
    expect(title.y + title.height).toBeLessThanOrEqual(dock.y);
    expect(dock.y + dock.height).toBeLessThanOrEqual(cardBox.y + 0.5);
    await expect(card.getByRole("heading", { name: "Overview" })).toBeInViewport();
    await reader.context().close();
  }
});

test("the outline's Overview entry and the section keys reach the description", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await manyFilePR(app, page);
  await describe(app, page, pr.id, why);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".line:not(.placeholder)").first()).toBeVisible();
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  const entry = outline.getByRole("button", { name: "Overview", exact: true });
  const current = outline.locator('.outline-section[aria-current="location"]');
  await expect(outline.locator(".outline-section").first()).toHaveText("Overview");
  await expect(entry).toHaveAttribute("aria-current", "location");
  await expect(current).toHaveCount(1);
  expect(await scrollTop(page)).toBe(0);

  await page.keyboard.press("n");
  await expect.poll(() => sectionOffset(page)).toBe(0);
  await expect(entry).not.toHaveAttribute("aria-current");
  await expect(current).toHaveCount(1);
  const firstTitle = await page.locator(".section-row h2").first().textContent();
  await expect(current).toContainText(firstTitle!);

  await page.keyboard.press("p");
  await expect.poll(() => scrollTop(page)).toBe(0);
  await expect(entry).toHaveAttribute("aria-current", "location");
  await expect(page.getByRole("region", { name: "Overview" })).toBeInViewport({ ratio: 1 });

  await page.keyboard.press("n");
  await page.keyboard.press("j");
  await page.keyboard.press("j");
  await expect.poll(() => sectionOffset(page)).toBeLessThan(0);
  await page.keyboard.press("p");
  await expect.poll(() => sectionOffset(page)).toBe(0);
  await page.keyboard.press("p");
  await expect.poll(() => scrollTop(page)).toBe(0);

  await page.keyboard.press("n");
  await page.keyboard.press("n");
  await expect.poll(() => scrollTop(page)).toBeGreaterThan(0);
  await entry.click();
  await expect.poll(() => scrollTop(page)).toBe(0);
  await expect(entry).toHaveAttribute("aria-current", "location");
});

test("a long description is clamped until expanded, and its hidden part takes no focus", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const paragraphs = Array.from({ length: 40 }, (_, i) => `Paragraph ${i + 1} of the reasons this change exists.`);
  const wideCode = ["```go", `func Greeting() string { return "${"hello ".repeat(40)}" }`, "```"].join("\n");
  const tallBlock = `<pre>${Array.from({ length: 40 }, (_, i) => `line ${i + 1} of a tall block`).join("\n")}\n<a href="https://example.invalid/inside-pre">the link inside the block</a></pre>`;
  await describe(app, page, pr.id, ["Start with [the visible link](https://example.invalid/visible).", wideCode, tallBlock, ...paragraphs, "End with [the hidden link](https://example.invalid/hidden)."].join("\n\n"));
  await page.goto(`${app.url}/prs/${pr.id}`);
  const card = page.getByRole("region", { name: "Overview" });
  const text = card.locator(".overview-text");
  const visibleLink = card.getByRole("link", { name: "the visible link" });
  const hiddenLink = card.locator('a[href="https://example.invalid/hidden"]');
  const code = card.locator("pre").first();
  const linkInBlock = card.locator('a[href="https://example.invalid/inside-pre"]');
  const toggle = card.getByRole("button", { name: "Show full description" });
  await expect(toggle).toHaveAttribute("aria-expanded", "false");
  const height = (await text.boundingBox())!.height;
  expect(height).toBeGreaterThan(200);
  expect(height).toBeLessThanOrEqual(900 * 0.6 + 1);
  const below = async () => (await hiddenLink.boundingBox())!.y > (await text.boundingBox())!.y + (await text.boundingBox())!.height;
  expect(await below()).toBe(true);
  await expect(toggle).toBeInViewport();

  expect(await accessibleNames(page)).toContain("the visible link");
  expect(await accessibleNames(page)).not.toContain("the hidden link");
  expect(await accessibleNames(page)).not.toContain("the link inside the block");
  await hiddenLink.focus();
  await expect(hiddenLink).not.toBeFocused();
  await linkInBlock.focus();
  await expect(linkInBlock).not.toBeFocused();

  await visibleLink.focus();
  await page.keyboard.press("Tab");
  await expect(code).toBeFocused();
  await page.keyboard.press("ArrowRight");
  await expect.poll(() => code.evaluate((e) => e.scrollLeft)).toBeGreaterThan(0);
  await page.keyboard.press("Tab");
  await expect(toggle).toBeFocused();
  await page.keyboard.press("Shift+Tab");
  await expect(code).toBeFocused();

  await toggle.focus();
  await page.keyboard.press("Enter");
  const collapse = card.getByRole("button", { name: "Collapse description" });
  await expect(collapse).toHaveAttribute("aria-expanded", "true");
  await expect(collapse).toBeFocused();
  expect(await below()).toBe(false);
  await page.keyboard.press("Shift+Tab");
  await expect(hiddenLink).toBeFocused();
  expect(await accessibleNames(page)).toContain("the hidden link");

  await card.getByRole("button", { name: "Edit title and description" }).click();
  await card.getByRole("button", { name: "Cancel" }).click();
  await expect(collapse).toHaveAttribute("aria-expanded", "true");
  expect(await below()).toBe(false);

  await collapse.click();
  await expect(toggle).toHaveAttribute("aria-expanded", "false");
  await expect(toggle).toBeInViewport();
  expect(await below()).toBe(true);
  expect(await accessibleNames(page)).not.toContain("the hidden link");
  await hiddenLink.focus();
  await expect(hiddenLink).not.toBeFocused();
});

test("on a diff shorter than the screen, the section keys and the outline still move past the description", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  const current = outline.locator('.outline-section[aria-current="location"]');
  await expect(current).toHaveText("Overview");
  await expect(outline.locator(".outline-files")).toHaveCount(0);

  await page.keyboard.press("n");
  await expect.poll(() => sectionOffset(page)).toBe(0);
  await expect(current).toHaveText(/^Core logic/);
  await expect(outline.getByRole("button", { name: "greeting.go", exact: true })).toBeVisible();

  await outline.getByRole("button", { name: /^Tests/ }).click();
  await expect(current).toHaveText(/^Tests/);
  await expect(outline.getByRole("button", { name: "greeting_test.go", exact: true })).toBeVisible();

  await page.keyboard.press("p");
  await page.keyboard.press("p");
  await expect.poll(() => scrollTop(page)).toBe(0);
  await expect(current).toHaveText("Overview");
});

test("an empty description prompts an editor to write one and tells a reader there is none", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await describe(app, page, pr.id, "");
  await page.goto(`${app.url}/prs/${pr.id}`);
  const card = page.getByRole("region", { name: "Overview" });
  await expect(card.getByRole("button", { name: "Add a description: why does this change exist?" })).toBeVisible();
  expect((await card.boundingBox())!.height).toBeLessThan(110);
  await card.getByRole("button", { name: "Add a description: why does this change exist?" }).click();
  await expect(card.getByRole("textbox", { name: "Title" })).toBeFocused();
  await expect(card.getByRole("textbox", { name: "Description (Markdown)" })).toHaveValue("");
  await card.getByRole("button", { name: "Cancel" }).click();
  await expect(card.getByRole("button", { name: "Edit title and description" })).toBeFocused();

  await readOnly(app.github, "reviewer");
  const reader = await (await browser.newContext()).newPage();
  await app.signIn(reader, "reviewer");
  await reader.goto(`${app.url}/prs/${pr.id}`);
  const readerCard = reader.getByRole("region", { name: "Overview" });
  await expect(readerCard.locator(".overview-empty")).toHaveText("No description.");
  await expect(readerCard.getByRole("button")).toHaveCount(0);
  expect((await readerCard.boundingBox())!.height).toBeLessThan(110);
});

test("on a phone, the Overview entry keeps focus on the card while the diff is still loading", async ({ app, page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await app.signIn(page);
  const pr = await app.createPR(page);
  let release!: () => void;
  const held = new Promise<void>((r) => (release = r));
  await page.route(`**/api/prs/${pr.id}/diff*`, async (route) => {
    await held;
    await route.fallback();
  });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.getByRole("status")).toContainText("Computing diff");
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  await page.getByRole("navigation", { name: "Panels" }).getByRole("button", { name: /^Walkthrough/ }).click();
  await expect(outline.locator(":focus")).toHaveCount(1);
  await outline.getByRole("button", { name: "Overview", exact: true }).focus();
  await page.keyboard.press("Enter");
  const card = page.getByRole("region", { name: "Overview" });
  await expect(card).toBeFocused();
  release();
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await expect(card).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(card.getByRole("button", { name: "Edit title and description" })).toBeFocused();
});

test("the diff arriving while someone types in the description leaves their focus, caret and text where they are", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  let release!: () => void;
  const held = new Promise<void>((r) => (release = r));
  await page.route(`**/api/prs/${pr.id}/diff*`, async (route) => {
    await held;
    await route.fallback();
  });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.getByRole("status")).toContainText("Computing diff");
  const card = page.getByRole("region", { name: "Overview" });
  await card.getByRole("button", { name: "Edit title and description" }).click();
  const body = card.getByRole("textbox", { name: "Description (Markdown)" });
  await body.fill("");
  await body.pressSequentially("This is my unfinished description");
  release();
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await expect(body).toBeFocused();
  expect(await body.evaluate((e: HTMLTextAreaElement) => [e.selectionStart, e.selectionEnd])).toEqual([33, 33]);
  await page.keyboard.type(" with more text");
  await expect(body).toHaveValue("This is my unfinished description with more text");
  await expect(card.getByRole("textbox", { name: "Title" })).toHaveValue("A clearer greeting");
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect(card.locator(".md")).toHaveText("This is my unfinished description with more text");
  expect(await app.api(page, "GET", `/api/prs/${pr.id}`)).toMatchObject({ title: "A clearer greeting", body: "This is my unfinished description with more text" });
});

test("when a taller window makes the collapse control unnecessary, focus moves to the card's heading", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await describe(app, page, pr.id, Array.from({ length: 18 }, (_, i) => `Paragraph ${i + 1} of the reasons.`).join("\n\n"));
  await page.goto(`${app.url}/prs/${pr.id}`);
  const card = page.getByRole("region", { name: "Overview" });
  await card.getByRole("button", { name: "Show full description" }).focus();
  await page.keyboard.press("Enter");
  await expect(card.getByRole("button", { name: "Collapse description" })).toBeFocused();
  await page.setViewportSize({ width: 1440, height: 1600 });
  await expect(card.getByRole("button", { name: /^(Collapse|Show full) description$/ })).toHaveCount(0);
  await expect(card.getByRole("heading", { name: "Overview" })).toBeFocused();
});

test("refreshing to a new head drops context expanded for the old one", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await manyFilePR(app, page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".line:not(.placeholder)").first()).toBeVisible();
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  await page.keyboard.press("n");
  await outline.getByRole("button", { name: "big.go", exact: true }).click();
  const hunk = page.locator(".hunk-row").filter({ hasText: "+181" }).first();
  await hunk.scrollIntoViewIfNeeded();
  await hunk.getByRole("button", { name: "Show 20 more lines above" }).click();
  await expect(page.locator(".line.extra").filter({ hasText: "base 165" })).toBeVisible();

  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-q", "feature/many");
  writeFileSync(resolve(source, "big.go"), readFileSync(resolve(source, "big.go"), "utf8").replace("base 165\n", "pushed 165\n"));
  app.git("-c", "commit.gpgsign=false", "commit", "-qam", "Change the context");
  app.git("checkout", "-q", "feature/greeting");
  await refresh(page);
  await expect(page.locator(".doc-eyebrow")).toContainText(`head ${app.git("rev-parse", "--short=7", "feature/many")}`);
  await expect(page.locator(".diff-scroll")).toHaveJSProperty("scrollTop", 0);
  await outline.getByRole("button", { name: /^Core logic|^Logic|^1/ }).first().click();
  await outline.getByRole("button", { name: "big.go", exact: true }).click();
  await expect(page.locator(".line").filter({ hasText: "pushed 165" }).first()).toBeVisible();
  await expect(page.locator(".line.extra")).toHaveCount(0);
});

async function longFilesPR(app: App & { url: string; signIn: (page: Page) => Promise<void>; createPR: (page: Page) => Promise<{ id: number }> }, page: Page, { wideLine = -1, length = 240 } = {}) {
  await app.signIn(page);
  const source = app.git("rev-parse", "--show-toplevel");
  for (let file = 0; file < 25; file++) {
    const body = Array.from({ length }, (_, row) => `export const x${row} = "longfile-${file}-${row}-end${file === 0 && row === wideLine ? " wide".repeat(3500) : ""}";`).join("\n") + "\n";
    writeFileSync(resolve(source, `mod-${String(file).padStart(3, "0")}.ts`), body);
  }
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Many long files");
  await app.api(page, "POST", "/api/repos/project/fetch");
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(longLine(page, 0, 0)).toBeVisible();
  return pr;
}

const longLine = (page: Page, file: number, row: number) => page.locator(".diff-scroll .line.add").filter({ hasText: `longfile-${file}-${row}-end` });
const uncovered = (line: ReturnType<typeof longLine>) =>
  line.evaluate((el) => {
    const r = el.getBoundingClientRect();
    return document.elementFromPoint(r.left + 160, r.top + r.height / 2)?.closest(".line") === el;
  });

test("v on a file's only hunk shows the next file's first line, even in a diff pane a few lines tall", async ({ app, page }) => {
  await longFilesPR(app, page);
  const paneHeight = () => page.locator(".diff-scroll").evaluate((el) => el.clientHeight);
  await page.setViewportSize({ width: 1440, height: 300 });
  await expect.poll(paneHeight).toBeLessThan(300);
  await page.setViewportSize({ width: 1440, height: 300 - (await paneHeight()) + 103 });
  await expect.poll(paneHeight).toBe(103);
  await longLine(page, 0, 0).evaluate((row) => {
    const scroller = row.closest(".diff-scroll")!;
    scroller.scrollTop += row.getBoundingClientRect().top - scroller.getBoundingClientRect().top - 48;
  });
  await page.keyboard.press("v");
  await expect(page.locator(".outline-viewed")).toContainText(/^1\/\d+ viewed/);
  await expect(longLine(page, 1, 0)).toBeInViewport();
  await expect.poll(() => uncovered(longLine(page, 1, 0))).toBe(true);
  await page.waitForTimeout(300);
  expect(await uncovered(longLine(page, 1, 0))).toBe(true);
});

test("w keeps keyboard focus on the line control that had it", async ({ app, page }) => {
  await longFilesPR(app, page);
  const comment = () => longLine(page, 0, 2).getByRole("button", { name: "Comment on line 3" });
  await comment().focus();
  await page.keyboard.press("w");
  await expect(page.locator(".diff-scroll")).toHaveClass(/wrap-lines/);
  await expect(comment()).toBeFocused();
  await page.keyboard.press("w");
  await expect(page.locator(".diff-scroll")).not.toHaveClass(/wrap-lines/);
  await expect(comment()).toBeFocused();
});

test("scrolling back towards an open draft stays where the reader scrolled until the draft is within 30 lines, and then the draft comes back", async ({ app, page }) => {
  await longFilesPR(app, page);
  const scroller = page.locator(".diff-scroll");
  const start = await longLine(page, 0, 0).evaluate((row) => {
    const el = row.closest(".diff-scroll")!;
    return el.scrollTop + row.getBoundingClientRect().top - el.getBoundingClientRect().top;
  });
  const fileHeight = 240 * 22 + 94;
  const scrollTo = async (y: number) => {
    await scroller.evaluate((el, top) => el.scrollTo(0, top), Math.round(y));
    await page.waitForTimeout(300);
  };
  await scrollTo(start + 4000);
  await longLine(page, 0, 209).getByRole("button", { name: "Comment on line 210" }).focus();
  await page.keyboard.press("Enter");
  const draft = page.getByRole("textbox", { name: "Comment", exact: true });
  await expect(draft).toBeFocused();
  await draft.fill("Draft near the end of the hunk");
  for (const back of [start + 4 * fileHeight, start + 100]) {
    await scrollTo(start + 20 * fileHeight);
    await expect(draft).toHaveCount(0);
    await scrollTo(back);
    expect(Math.abs((await scroller.evaluate((el) => el.scrollTop)) - Math.round(back))).toBeLessThan(2);
    await expect(draft).toHaveCount(0);
  }
  await scrollTo(start + 20 * fileHeight);
  await scrollTo(start + 1400);
  await expect(draft).toHaveCount(0);
  await scrollTo(start + 210 * 22 - (await scroller.evaluate((el) => el.clientHeight)) - 220);
  await expect(draft).toHaveValue("Draft near the end of the hunk");
});

for (const wrapped of [true, false]) {
  test(`${wrapped ? "with" : "without"} wrapping, a focused line control keeps focus while the reader scrolls past a tall thread below it and back`, async ({ app, page }) => {
    const pr = await longFilesPR(app, page);
    const tall = Array.from({ length: 60 }, (_, i) => `Paragraph ${i + 1} of the tall discussion.`).join("\n\n");
    await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: tall, filePath: "mod-000.ts", line: 120, side: "RIGHT" });
    await page.reload();
    await expect(longLine(page, 0, 0)).toBeInViewport();
    if (wrapped) await page.keyboard.press("w");
    await expect(page.locator(".diff-scroll.wrap-lines")).toHaveCount(wrapped ? 1 : 0);
    const scroller = page.locator(".diff-scroll");
    await longLine(page, 0, 0).evaluate((row) => {
      const el = row.closest(".diff-scroll")!;
      el.scrollTop += row.getBoundingClientRect().top - el.getBoundingClientRect().top + 110 * 22;
    });
    const thread = scroller.locator(".thread").filter({ hasText: "tall discussion" });
    await expect(thread).toBeVisible();
    const control = longLine(page, 0, 119).getByRole("button", { name: "Comment on line 120" });
    await control.focus();
    await page.waitForTimeout(300);
    const { reading, past } = await thread.evaluate((el) => {
      const s = el.closest(".diff-scroll")!;
      return { reading: s.scrollTop, past: s.scrollTop + el.getBoundingClientRect().bottom - s.getBoundingClientRect().top + 85 };
    });
    await scroller.evaluate((el, y) => el.scrollTo(0, y), past);
    await page.waitForTimeout(300);
    await scroller.evaluate((el, y) => el.scrollTo(0, y), past);
    await expect(longLine(page, 0, 126)).toBeInViewport();
    await expect(control).toBeFocused();
    await scroller.evaluate((el, y) => el.scrollTo(0, y), reading);
    await expect(control).toBeInViewport();
    await expect(control).toBeFocused();
  });
}

test("with wrapping, a focused line control keeps focus while the reader scrolls inside a very tall wrapped line below it and back", async ({ app, page }) => {
  await longFilesPR(app, page, { wideLine: 119 });
  await page.keyboard.press("w");
  await expect(page.locator(".diff-scroll")).toHaveClass(/wrap-lines/);
  const scroller = page.locator(".diff-scroll");
  await longLine(page, 0, 0).evaluate((row) => {
    const el = row.closest(".diff-scroll")!;
    el.scrollTop += row.getBoundingClientRect().top - el.getBoundingClientRect().top + 112 * 22;
  });
  const wide = longLine(page, 0, 119);
  await expect.poll(() => wide.evaluate((el) => el.getBoundingClientRect().height)).toBeGreaterThan(2400);
  const control = longLine(page, 0, 118).getByRole("button", { name: "Comment on line 119" });
  await control.focus();
  await page.waitForTimeout(300);
  const { reading, inside } = await wide.evaluate((row) => {
    const el = row.closest(".diff-scroll")!;
    return { reading: el.scrollTop, inside: el.scrollTop + row.getBoundingClientRect().top - el.getBoundingClientRect().top + 900 };
  });
  await scroller.evaluate((el, y) => el.scrollTo(0, y), inside);
  await page.waitForTimeout(300);
  await expect(control).toBeFocused();
  await scroller.evaluate((el, y) => el.scrollTo(0, y), reading);
  await expect(control).toBeInViewport();
  await expect(control).toBeFocused();
});

test("large wheel steps inside one run of lines leave visible code text on top at nine points below the dock in every animation frame that scrolled", async ({ app, page }) => {
  await longFilesPR(app, page, { length: 800 });
  const scroller = page.locator(".diff-scroll");
  await scroller.evaluate((el) => el.scrollTo(0, 1000));
  await expect(longLine(page, 0, 20)).toBeInViewport();
  const box = (await scroller.boundingBox())!;
  await page.mouse.move(box.x + 150, box.y + 250);
  const sampled = scroller.evaluate((el) => new Promise<{ offset: number; blank: number }[]>((done) => {
    const samples: { offset: number; blank: number }[] = [];
    const view = el.getBoundingClientRect();
    let last = el.scrollTop;
    let still = 0;
    const frame = () => {
      still++;
      if (el.scrollTop !== last) {
        still = 0;
        last = el.scrollTop;
        const dock = el.querySelector(".doc-dock")!.getBoundingClientRect().bottom;
        const card = el.querySelector(".vrow.in-card")!.getBoundingClientRect();
        const points = [dock + 2, view.top + view.height / 2, view.bottom - 20].flatMap((y) => [card.left + 130, card.left + card.width / 2, card.right - 80].map((x) => [x, y]));
        const blank = points.filter(([x, y]) => {
          const code = document.elementFromPoint(x, y)?.closest(".line .code");
          return !code?.textContent?.trim() || !code.checkVisibility({ opacityProperty: true, visibilityProperty: true });
        }).length;
        samples.push({ offset: last, blank });
      }
      if (el.dataset.wheelDone && still >= 10) done(samples);
      else requestAnimationFrame(frame);
    };
    requestAnimationFrame(frame);
  }));
  const deltas = [1500, 1500, 1500, 1500, -1800, -1800, 1800, 1800, 1800, -1800, -1800, -1800];
  for (const delta of deltas) await page.mouse.wheel(0, delta);
  await expect.poll(() => scroller.evaluate((el) => el.scrollTop)).toBe(1000 + deltas.reduce((a, b) => a + b, 0));
  await scroller.evaluate((el) => (el.dataset.wheelDone = "1"));
  const samples = await sampled;
  expect(samples.length).toBeGreaterThanOrEqual(8);
  expect(samples.filter((s) => s.blank > 0)).toEqual([]);
});

test("a thread above the screen that changes height when the window widens leaves no blank lines below it", async ({ app, page }) => {
  await page.setViewportSize({ width: 390, height: 900 });
  const pr = await longFilesPR(app, page, { length: 800 });
  const discussion = Array.from({ length: 60 }, (_, i) => `Paragraph ${i + 1} of the discussion: a reviewer reads the changed line and writes an observation in a very ordinary sentence.`).join("\n\n");
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: discussion, filePath: "mod-000.ts", line: 120, side: "RIGHT" });
  await page.reload();
  await expect(longLine(page, 0, 0)).toBeVisible();
  const scroller = page.locator(".diff-scroll");
  const thread = scroller.locator(".thread").filter({ hasText: "of the discussion" });
  await scroller.evaluate((el) => el.scrollTo(0, 2750));
  await expect(thread).toBeVisible();
  await page.waitForTimeout(300);
  const below = await thread.evaluate((el) => {
    const s = el.closest(".diff-scroll")!;
    return Math.round(s.scrollTop + el.getBoundingClientRect().bottom - s.getBoundingClientRect().top + 145);
  });
  await scroller.evaluate((el, y) => el.scrollTo(0, y + 100), below);
  await page.waitForTimeout(300);
  await scroller.evaluate((el, y) => el.scrollTo(0, y), below);
  await page.evaluate(() => new Promise(requestAnimationFrame));
  const total = () => scroller.evaluate((el) => el.scrollHeight);
  const totalBefore = await total();
  await page.setViewportSize({ width: 1440, height: 900 });
  await expect.poll(total).toBeLessThan(totalBefore - 1000);
  await page.waitForTimeout(400);
  const blank = await scroller.evaluate((el) => {
    const view = el.getBoundingClientRect();
    return [el.clientHeight / 2, el.clientHeight - 10].filter((y) => !document.elementFromPoint(view.left + 200, view.top + y)?.closest(".line .code")).length;
  });
  expect(blank).toBe(0);
});

test("a Conversation link to a line just below a long, unmeasured thread brings that line into view", async ({ app, page }) => {
  const pr = await longFilesPR(app, page);
  const long = Array.from({ length: 60 }, (_, i) => `Paragraph ${i + 1} of the preceding discussion.`).join("\n\n");
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: long, filePath: "mod-018.ts", line: 120, side: "RIGHT" });
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: "Jump target on line 123", filePath: "mod-018.ts", line: 123, side: "RIGHT" });
  await page.reload();
  await openInspector(page, "Conversation");
  await expect(page.locator(".diff-scroll .thread").filter({ hasText: "preceding discussion" })).toHaveCount(0);
  await page.getByRole("button", { name: "mod-018.ts:123", exact: true }).click();
  const target = page.locator(".diff-scroll .line.focus").filter({ hasText: "longfile-18-122-end" });
  await expect(target).toBeInViewport();
  await page.waitForTimeout(500);
  await expect(target).toBeInViewport();
  expect(await uncovered(target)).toBe(true);
});

test.describe("a 300,000-line PR", () => {
  test.use({ serverEnv: { UNBOTTLE_LARGE_REVIEW: "1" } });

  test("opens to its walkthrough and first changed line, and its last files stay a jump away", async ({ app, page }, info) => {
    test.setTimeout(150_000);
    expect(app.git("diff", "--shortstat", "main...HEAD")).toMatch(/^\s*500 files changed, 300000 insertions\(\+\)$/m);
    await app.signIn(page);
    const pr = await app.createPR(page);
    await page.reload();
    const link = page.locator(`a[href="/prs/${pr.id}"]`).first();
    const walkthrough = page.getByRole("navigation", { name: "Walkthrough" });
    const changed = (file: number, line: number) => page.locator(".diff-scroll .line.add").filter({ hasText: `"fixture-${file}-${line}"` });
    const openings: Opening[] = [];
    for (let open = 0; open < 3; open += 1) {
      const { longestFrame, openedMs } = await link.evaluate((element) => new Promise<Opening>((resolve, reject) => {
        if (!PerformanceObserver.supportedEntryTypes.includes("long-animation-frame")) {
          throw new Error("Long animation frame measurements are unavailable");
        }
        const frames: number[] = [];
        const observer = new PerformanceObserver((list) => list.getEntries().forEach((entry) => frames.push(entry.duration)));
        observer.observe({ type: "long-animation-frame" });
        const clicked = performance.now();
        (element as HTMLAnchorElement).click();
        const exposed = (el: Element | null | undefined, target: string) => {
          if (!el) return false;
          const box = el.getBoundingClientRect();
          const x = box.left + Math.min(box.width / 2, 20);
          const y = box.top + box.height / 2;
          const inked = (color: string) => color !== "transparent" && !/^rgba\(.*,\s*0\)$/.test(color);
          const readable = (part: Element) => {
            const style = getComputedStyle(part);
            return part.checkVisibility({ opacityProperty: true, visibilityProperty: true }) && inked(style.color) && inked(style.webkitTextFillColor);
          };
          const texts = [el, ...el.querySelectorAll("*")].filter((part) => [...part.childNodes].some((n) => n.nodeType === Node.TEXT_NODE && n.textContent?.trim()));
          return box.width > 0 && box.height > 0 && texts.length > 0 && texts.every(readable) && document.elementFromPoint(x, y)?.closest(target) === el;
        };
        const opened = () => exposed(document.querySelector('nav[aria-label="Walkthrough"] .outline-list li:not(.outline-overview) .outline-section'), ".outline-section") &&
          [...document.querySelectorAll(".diff-scroll .line.add .code")].some((code) => code.textContent?.includes('"fixture-0-0"') && exposed(code, ".code"));
        const frame = () => {
          if (!opened()) {
            if (performance.now() - clicked < 2_000) return requestAnimationFrame(frame);
            observer.disconnect();
            return reject(new Error("Walkthrough title and first changed line did not become visible and hit-testable"));
          }
          const openedMs = performance.now() - clicked;
          setTimeout(() => {
            observer.disconnect();
            resolve({ longestFrame: Math.max(0, ...frames), openedMs });
          }, 200);
        };
        requestAnimationFrame(frame);
      }));
      openings.push({ longestFrame, openedMs });
      await expect(changed(0, 0)).toBeInViewport();
      if (open < 2) await page.goBack();
    }
    const { summary, misses } = largePRTiming(openings);
    await info.attach("Large PR timings", { body: summary, contentType: "text/markdown" });
    if (process.env.GITHUB_STEP_SUMMARY) appendFileSync(process.env.GITHUB_STEP_SUMMARY, summary);
    if (process.env.UNBOTTLE_LARGE_PR_TIMING === "report") {
      for (const miss of misses) console.warn(`::warning title=300k-line PR timing::${miss}`);
    } else {
      expect.soft(misses, summary).toEqual([]);
    }

    await expect(changed(0, 0)).toBeInViewport();
    const hunkRequests: number[] = [];
    page.on("request", (req) => {
      const u = new URL(req.url());
      if (u.pathname === `/api/prs/${pr.id}/hunks`) hunkRequests.push((u.searchParams.get("ids") ?? "").split(",").filter(Boolean).length);
    });
    await page.locator(".review-bar").getByRole("button", { name: "Comment", exact: true }).click();
    const verdict = page.getByRole("dialog", { name: "Finish your review" });
    await expect(verdict.getByRole("button", { name: "Submit review" })).toBeEnabled();
    expect(hunkRequests.reduce((a, b) => a + b, 0), "opening Review on a 300k-line PR does not fetch all 500 hunks").toBeLessThan(20);
    await page.keyboard.press("Escape");
    await expect(verdict).toHaveCount(0);

    const bottomLineShown = () => page.locator(".diff-scroll").evaluate((scroller) => {
      const box = scroller.getBoundingClientRect();
      return !!document.elementFromPoint(box.left + box.width / 2, box.bottom - 10)?.closest(".line:not(.placeholder)");
    });
    await page.setViewportSize({ width: 1440, height: 2400 });
    await expect.poll(bottomLineShown).toBe(true);
    await page.setViewportSize({ width: 1440, height: 900 });

    await walkthrough.locator("li:not(.outline-overview) > button.outline-section").first().click();
    await walkthrough.getByRole("button", { name: "module-450.ts", exact: true }).click();
    await expect(changed(450, 0)).toBeInViewport();
    await page.keyboard.press("]");
    await expect(changed(451, 0)).toBeInViewport();
    await page.keyboard.press("[");
    await expect(changed(450, 0)).toBeInViewport();
    await page.locator(".diff-scroll").evaluate((scroller) => scroller.scrollTo(0, scroller.scrollHeight));
    await expect(changed(499, 599)).toBeInViewport();
    await page.keyboard.press("v");
    await expect(walkthrough.locator(".outline-progress")).toContainText("1/500 viewed");
  });
});
