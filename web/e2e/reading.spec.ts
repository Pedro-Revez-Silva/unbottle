import { writeFileSync } from "node:fs";
import { resolve } from "node:path";
import { test, expect } from "./fixtures";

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

// A branch with enough files to scroll: a long file changed in two distant places,
// twelve new Go files, and one very long line.
async function manyFilePR(app: App, page: Page) {
  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-q", "main");
  writeFileSync(resolve(source, "big.go"), `package many\n\nfunc Big() {\n${lines(200, "base")}\n}\n`);
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Big file");
  app.git("checkout", "-q", "-b", "feature/many");
  writeFileSync(resolve(source, "big.go"), `package many\n\nfunc Big() {\n${lines(200, "base").replace("base 10\n", "changed 10\n").replace("base 180\n", "changed 180\n")}\n}\n`);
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

test("keyboard navigation keeps the current file in view and the panel choice persists", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await manyFilePR(app, page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".line:not(.placeholder)").first()).toBeVisible();

  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  await outline.getByRole("button", { name: "big.go", exact: true }).click();
  // j from a file's first hunk goes to its second one; the file header stays pinned above it
  // instead of covering it, and the outline marks the file being read.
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

  // ] moves to the next file's own header, so no pinned copy is needed.
  await page.keyboard.press("]");
  await expect(page.locator(".sticky-file")).toHaveCount(0);
  await expect(outline.locator('.outline-files [aria-current="location"]')).not.toHaveText("big.go");

  await page.keyboard.press("?");
  const dialog = page.getByRole("dialog", { name: "Keyboard shortcuts" });
  await expect(dialog).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(dialog).toBeHidden();

  const toggle = page.getByRole("button", { name: "Hide panel" });
  await expect(toggle).toHaveAttribute("aria-pressed", "true");
  await page.keyboard.press("s");
  await expect(page.locator("aside.side")).toBeHidden();
  await page.reload();
  await expect(page.locator(".line:not(.placeholder)").first()).toBeVisible();
  await expect(page.locator("aside.side")).toBeHidden();
  await page.getByRole("button", { name: /^Panel/ }).click();
  await expect(page.locator("aside.side")).toBeVisible();
});

test("wrapping long lines measures rows and unwrapping restores fixed heights", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await manyFilePR(app, page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  const long = page.locator(".line").filter({ hasText: "long long" }).first();
  await expect(long).toBeVisible();
  await expect.poll(() => long.evaluate((e) => e.getBoundingClientRect().height)).toBe(20);

  await page.keyboard.press("w");
  await expect(page.getByRole("checkbox", { name: "Wrap lines" })).toBeChecked();
  await expect.poll(() => long.evaluate((e) => e.getBoundingClientRect().height)).toBeGreaterThan(40);
  await expectNoOverlap(page);

  await page.keyboard.press("w");
  await expect.poll(() => long.evaluate((e) => e.getBoundingClientRect().height)).toBe(20);
  await expectNoOverlap(page);
});

async function expectNoOverlap(page: Page) {
  await expect
    .poll(() =>
      page.locator(".diff-scroll .vrow").evaluateAll((rows) => {
        const boxes = rows.map((r) => r.getBoundingClientRect()).sort((a, b) => a.top - b.top);
        return boxes.every((b, i) => i === 0 || b.top >= boxes[i - 1].bottom - 0.5);
      }),
    )
    .toBe(true);
}

test("narrow screens put the walkthrough and side panel in drawers", async ({ app, page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  await expect(outline).toBeHidden();
  await expect(page.locator("aside.side")).toBeHidden();

  await page.getByRole("button", { name: /^☰ Walkthrough/ }).click();
  await expect(outline).toBeVisible();
  await outline.locator(".outline-section").first().click();
  await expect(outline).toBeHidden();

  await page.getByRole("button", { name: /^Panel/ }).click();
  await expect(page.locator("aside.side")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.locator("aside.side")).toBeHidden();
  const width = await page.evaluate(() => document.documentElement.scrollWidth);
  expect(width).toBeLessThanOrEqual(390);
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
  // A fast failed response can roll back before check() probes the clicked state.
  // Wait for the attempted save, then assert the error and final rollback below.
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
  await page.getByRole("link", { name: "Back to inbox" }).click();
  await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
});
