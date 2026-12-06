import { mkdirSync, writeFileSync } from "node:fs";
import { resolve } from "node:path";
import type { Browser, Page } from "@playwright/test";
import { test, expect } from "./fixtures";

// The code browser on a GitHub mirror (fake GitHub fixture): reachable from the app bar's
// Repositories directory, keyboard navigation through folders, and read-only branch and
// settings pages that say GitHub manages them. Then the same pages from 320 px phones to
// foldables: the page never scrolls sideways (mobile browsers would zoom out), long code
// lines scroll inside their box, and the app bar keeps the account menu on screen.
// Sizes are CSS-pixel emulation in Chromium with touch, not real devices.

const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;
const shot = async (page: Page, name: string) => {
  if (evidence) await page.screenshot({ path: resolve(evidence, `mirror-${name}.png`) });
};

const longLine = "func Charge(ctx context.Context, client Client, amount int64, currency string, idempotencyKey string, policy RetryPolicy) (string, error) {";

type App = { github: string; git: (...args: string[]) => string; api: (page: Page, method: string, path: string, data?: unknown) => Promise<unknown>; url: string; signIn: (page: Page, login?: string) => Promise<void> };

async function seed(app: App, page: Page) {
  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-q", "main");
  mkdirSync(resolve(source, "cmd/tool"), { recursive: true });
  writeFileSync(resolve(source, "cmd/tool/main.go"), `package main\n\nimport "context"\n\n${longLine}\n\treturn "", nil\n}\n`);
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Add a tool");
  app.git("checkout", "-q", "feature/greeting");
  await app.api(page, "POST", "/api/repos/project/fetch");
}

async function noPageOverflow(page: Page, width: number) {
  expect(await page.evaluate(() => [innerWidth, document.documentElement.scrollWidth])).toEqual([width, width]);
}

async function onScreen(page: Page, name: RegExp, width: number) {
  const box = (await page.getByRole("button", { name }).boundingBox())!;
  expect(box.x).toBeGreaterThanOrEqual(0);
  expect(box.x + box.width).toBeLessThanOrEqual(width);
}

test("GitHub mirror: directory, keyboard folder navigation, read-only branches and settings", async ({ app, page }) => {
  await app.signIn(page);
  await seed(app, page);
  await page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Repositories" }).click();
  await page.getByRole("list", { name: "Repositories" }).getByRole("link", { name: /project/ }).click();
  await expect(page.getByRole("heading", { name: "project", exact: true })).toBeVisible();
  await expect(page.getByText("mirror of fixture/project")).toBeVisible();
  // Git over HTTPS serves hosted repositories only: no clone panel for a mirror.
  await expect(page.getByRole("button", { name: "Clone" })).toHaveCount(0);

  // Keyboard: Enter on a folder opens it and moves focus to the new location.
  const files = page.getByRole("list", { name: "Files" });
  await files.getByRole("link", { name: /^cmd\// }).focus();
  await page.keyboard.press("Enter");
  await expect(page.getByRole("heading", { name: "Folder cmd" })).toBeFocused();
  await page.getByRole("list", { name: "Contents of cmd" }).getByRole("link", { name: /^tool\// }).click();
  await page.getByRole("link", { name: /^main\.go/ }).click();
  await expect(page.getByRole("region", { name: "Contents of cmd/tool/main.go" })).toContainText("idempotencyKey");
  const crumbs = page.getByRole("navigation", { name: "Location" });
  await expect(crumbs.locator("[aria-current]")).toHaveText("main.go");
  expect(await crumbs.locator("li").evaluateAll((items) => items.map((li) => getComputedStyle(li, "::after").content))).toEqual(["none", "none", "none", "none"]);
  await crumbs.getByRole("link", { name: "cmd" }).click();
  await expect(page.getByRole("list", { name: "Contents of cmd" })).toBeVisible();
  await shot(page, "desktop-folder");

  const external = page.getByRole("link", { name: "Open on GitHub ↗" });
  if (await external.count()) {
    await expect(external).toHaveAttribute("rel", "noopener noreferrer");
    await expect(external).toHaveAttribute("target", "_blank");
    await expect(external).toHaveAttribute("href", `${app.github}/fixture/project`);
  }

  await page.getByRole("navigation", { name: "Repository" }).getByRole("link", { name: "Branches" }).click();
  await expect(page.getByRole("list", { name: "Branches" })).toContainText("feature/greeting");
  await expect(page.getByText("This mirror's branches are managed on GitHub")).toBeVisible();
  await expect(page.getByRole("button", { name: "New branch…" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: /^Delete/ })).toHaveCount(0);
  await expect(page.getByRole("heading", { name: "Branch protection" })).toHaveCount(0);

  await page.getByRole("navigation", { name: "Repository" }).getByRole("link", { name: "Settings" }).click();
  await expect(page.getByText("Its default branch, branches and their protection are managed on GitHub")).toBeVisible();
  await expect(page.getByLabel("Default branch")).toHaveAttribute("readonly", "");
  await shot(page, "desktop-settings");
});

const sizes = [
  [320, 568, "phone-320"],
  [390, 844, "phone-390"],
  [402, 874, "iphone-17"],
  [669, 951, "fold-669x951"],
  [752, 835, "fold-752"],
  [951, 669, "fold-951-landscape"],
] as const;

async function device(browser: Browser, width: number, height: number) {
  return (await browser.newContext({ viewport: { width, height }, screen: { width, height }, deviceScaleFactor: 3, isMobile: true, hasTouch: true })).newPage();
}

test("repository pages fit phones and foldables: code scrolls inside its box, never the page", async ({ app, browser }) => {
  test.setTimeout(120_000);
  let seeded = false;
  for (const [width, height, name] of sizes) {
    const page = await device(browser, width, height);
    await app.signIn(page);
    if (!seeded) {
      await seed(app, page);
      seeded = true;
    }
    await page.goto(`${app.url}/repos/project?file=cmd%2Ftool%2Fmain.go#L5`);
    const code = page.getByRole("region", { name: "Contents of cmd/tool/main.go" });
    await expect(code).toContainText("idempotencyKey");
    await expect(page.locator("tr#L5")).toHaveClass(/selected/);
    expect(await code.evaluate((el) => el.scrollWidth > el.clientWidth), "the long line scrolls inside the code box").toBe(true);
    // Line numbers stay visible while the code scrolls sideways.
    await code.evaluate((el) => (el.scrollLeft = 400));
    const ln = (await page.locator("tr#L5 td.ln").boundingBox())!;
    const box = (await code.boundingBox())!;
    expect(Math.round(ln.x)).toBeLessThanOrEqual(Math.round(box.x) + 1);
    await noPageOverflow(page, width);
    await onScreen(page, /^Account/, width);
    await shot(page, `${name}-file`);

    await page.goto(`${app.url}/repos/project/history`);
    await expect(page.getByRole("list", { name: "Commits" }).getByRole("listitem").first()).toContainText("Add a tool");
    await noPageOverflow(page, width);
    await page.goto(`${app.url}/repos/project/branches`);
    await expect(page.getByRole("list", { name: "Branches" })).toContainText("feature/greeting");
    await noPageOverflow(page, width);
    await page.goto(`${app.url}/repos`);
    await expect(page.getByRole("list", { name: "Repositories" })).toContainText("project");
    await noPageOverflow(page, width);
    await onScreen(page, /^Account/, width);
    if (width <= 402) await shot(page, `${name}-directory`);
    await page.context().close();
  }
});
