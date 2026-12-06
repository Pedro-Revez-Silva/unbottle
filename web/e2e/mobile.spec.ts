import { execFileSync } from "node:child_process";
import { writeFileSync } from "node:fs";
import { resolve } from "node:path";
import type { Browser, Page } from "@playwright/test";
import { test, expect } from "./fixtures";

// Phones, foldables and compact tablets: popovers stay on screen (mobile browsers zoom the
// whole page out when anything sticks out past the right edge), the PR header leaves room
// for the diff, a comment being written survives folding, rotating and the diff collapsing,
// and the narrow-screen drawers take and return focus.
//
// Sizes are CSS-pixel emulation in Chromium with touch and mobile viewport behaviour, not
// real devices: iPhone 17 and its landscape browser viewport (Playwright 1.64 descriptors),
// a Galaxy Z Fold cover and an inferred 8-inch inner screen, an inferred Apple foldable
// inner screen, and an iPad mini in landscape.

const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;
const shot = async (page: Page, name: string) => {
  if (evidence) await page.screenshot({ path: resolve(evidence, `mobile-${name}.png`) });
};

const longLine = "func Charge(ctx context.Context, client Client, amount int64, currency string, idempotencyKey string, policy RetryPolicy, observer func(attempt int, err error)) (string, error) {";

type App = { git: (...args: string[]) => string; api: (page: Page, method: string, path: string, data?: unknown) => Promise<unknown>; url: string; signIn: (page: Page, login?: string) => Promise<void> };

async function longTitlePR(app: App, page: Page) {
  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-q", "-b", "feature/long-line");
  writeFileSync(resolve(source, "charge.go"), `package greeting\n\nimport "context"\n\n${longLine}\n\treturn "", nil\n}\n`);
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Long signature");
  app.git("checkout", "-q", "feature/greeting");
  await app.api(page, "POST", "/api/repos/project/fetch");
  const pr = (await app.api(page, "POST", "/api/prs", {
    repo: "project", title: "Retry transient payment failures with an idempotency key and capped exponential backoff", body: "",
    baseRef: "main", headRef: "feature/long-line", publish: true,
  })) as { id: number };
  await expect.poll(async () => ((await app.api(page, "GET", `/api/prs/${pr.id}`)) as { githubNumber: number }).githubNumber).toBeGreaterThan(0);
  return pr.id;
}

const device = (width: number, height: number, deviceScaleFactor = 3) => ({
  viewport: { width, height }, screen: { width, height }, deviceScaleFactor, isMobile: true, hasTouch: true,
});

async function phone(browser: Browser, app: App, width: number, height: number) {
  const page = await (await browser.newContext(device(width, height))).newPage();
  await app.signIn(page);
  return page;
}

// The layout viewport did not grow past the device width, so the browser had no reason to zoom out.
async function expectNoZoomOut(page: Page, width: number) {
  expect(await page.evaluate(() => [innerWidth, document.documentElement.scrollWidth])).toEqual([width, width]);
}

async function expectOnScreen(locator: ReturnType<Page["locator"]>, width: number) {
  const box = (await locator.boundingBox())!;
  expect(box.x).toBeGreaterThanOrEqual(0);
  expect(box.x + box.width).toBeLessThanOrEqual(width);
}

test("review, merge and sync popovers stay on screen from phones to compact tablets", async ({ app, browser }) => {
  test.setTimeout(90_000);
  let id = 0;
  for (const [width, height, name] of [
    [402, 681, "iphone-17"],
    [756, 352, "iphone-17-landscape"],
    [752, 835, "fold-inner"],
    [669, 951, "apple-fold-inner"],
    [1133, 744, "ipad-mini-landscape"],
  ] as const) {
    const page = await phone(browser, app, width, height);
    if (!id) id = await longTitlePR(app, page);
    await page.goto(`${app.url}/prs/${id}`);
    await expect(page.locator(".diff-pane")).toContainText("func Charge");

    await page.locator(".review-bar").getByRole("button", { name: /^Comment/ }).click();
    const review = page.getByRole("dialog", { name: "Finish your review" });
    const summary = review.getByRole("textbox", { name: "Review summary" });
    await expect(summary).toBeFocused();
    await page.keyboard.type("Looks good from a phone.");
    await expectOnScreen(review, width);
    await expectOnScreen(review.getByRole("button", { name: "Submit review" }), width);
    // On a short landscape screen the popover scrolls; its summary keeps a usable height.
    expect((await summary.boundingBox())!.height).toBeGreaterThan(60);
    await expectNoZoomOut(page, width);
    await shot(page, `${name}-review`);
    await page.keyboard.press("Escape");

    await page.getByRole("button", { name: /^Merge/ }).click();
    const merge = page.getByRole("dialog", { name: "Merge" });
    await expectOnScreen(merge, width);
    await expectNoZoomOut(page, width);
    await page.keyboard.press("Escape");

    await page.getByRole("button", { name: "All changes copied to GitHub" }).click();
    const sync = page.getByRole("dialog", { name: "GitHub sync" });
    await expectOnScreen(sync, width);
    await expectNoZoomOut(page, width);
    await shot(page, `${name}-sync`);
    await page.close();
  }
});

test("phone and landscape PR headers leave the diff most of the screen, with details a tap away", async ({ app, browser }) => {
  const page = await phone(browser, app, 402, 681);
  const id = await longTitlePR(app, page);
  await page.goto(`${app.url}/prs/${id}`);
  await expect(page.locator(".diff-pane")).toContainText("func Charge");
  const diffShare = () => page.locator(".diff-scroll").evaluate((e) => e.getBoundingClientRect().height / innerHeight);
  expect(await diffShare()).toBeGreaterThan(0.55);
  // The title stays readable on its own lines; branches and range actions wait under Details.
  expect((await page.getByRole("heading", { level: 1 }).boundingBox())!.height).toBeGreaterThan(30);
  await expect(page.getByRole("button", { name: "Refresh" })).toBeHidden();
  const details = page.getByRole("button", { name: "Details" });
  await expect(details).toHaveAttribute("aria-expanded", "false");
  await details.click();
  await expect(page.getByRole("button", { name: "Fewer details" })).toHaveAttribute("aria-expanded", "true");
  await expect(page.locator(".pr-meta")).toContainText("wants to merge feature/long-line into main");
  await expect(page.getByRole("button", { name: "Refresh" })).toBeVisible();
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(page.getByRole("button", { name: "Refresh" })).toBeEnabled();
  await shot(page, "header-details");
  await page.getByRole("button", { name: "Fewer details" }).click();

  // The same phone turned sideways: the title shares a row and the diff keeps over half the height.
  await page.setViewportSize({ width: 756, height: 352 });
  await expect.poll(diffShare).toBeGreaterThan(0.5);
  expect((await page.getByRole("heading", { level: 1 }).boundingBox())!.height).toBeLessThan(26);
  await expectNoZoomOut(page, 756);
  await shot(page, "header-landscape");

  // The smallest supported phone keeps the account menu and Panel within reach.
  await page.setViewportSize({ width: 320, height: 568 });
  await expectOnScreen(page.getByRole("button", { name: /^Account/ }), 320);
  await expectOnScreen(page.getByRole("button", { name: /^Panel/ }), 320);
  const inbox = page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Inbox" });
  const repo = page.getByRole("navigation", { name: "Breadcrumbs" }).getByRole("link", { name: "project" });
  await expectOnScreen(inbox, 320);
  await expectOnScreen(repo, 320);
  await expectNoZoomOut(page, 320);
  await repo.tap();
  await expect(page.getByRole("heading", { name: "project", level: 1 })).toBeVisible();
  await page.goBack();
  await expect(page.locator(".diff-pane")).toContainText("func Charge");
  await page.goto(app.url);
  await expectOnScreen(page.getByRole("button", { name: /^Account/ }), 320);
  await expect(page.getByRole("link", { name: "Unbottle" })).toBeVisible();
  await expectNoZoomOut(page, 320);
});

test("labels never squeeze out the repository link or the title, and the account menu opens on screen", async ({ app, browser }) => {
  const page = await phone(browser, app, 320, 568);
  const pr = await app.createPR(page);
  await app.api(page, "PATCH", `/api/prs/${pr.id}/meta`, { labels: ["dependencies: infrastructure", "requires migration approval"] });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const repo = page.getByRole("navigation", { name: "Breadcrumbs" }).getByRole("link", { name: "project" });
  const title = page.getByRole("heading", { name: pr.title, level: 1 });
  const readable = (e: Element) => e.clientWidth > 0 && e.scrollWidth <= e.clientWidth;
  const account = page.getByRole("button", { name: /^Account/ });
  const crumbStyle = () => repo.evaluate((e) => [e, e.closest("nav")!, e.closest("li")!].map((n) => { const c = getComputedStyle(n); return [c.display, c.flexWrap, c.fontFamily, c.maxWidth].join(" "); }));
  const reviewCrumbStyle = await crumbStyle();
  await repo.tap();
  await expect(page.getByRole("heading", { name: "project", level: 1 })).toBeVisible();
  await page.goBack();
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  expect(await crumbStyle()).toEqual(reviewCrumbStyle);
  for (const [width, height] of [[320, 568], [360, 640], [402, 681], [756, 352], [861, 900], [1024, 900], [1180, 820], [1440, 900]] as const) {
    await page.setViewportSize({ width, height });
    expect(await repo.evaluate(readable), `repository link at ${width}x${height}`).toBe(true);
    await repo.click({ trial: true, timeout: 2000 });
    expect(await title.evaluate(readable), `title at ${width}x${height}`).toBe(true);
    await account.click();
    await expect(page.getByRole("link", { name: "Settings & API tokens" })).toBeVisible();
    await expectOnScreen(page.locator("#account-menu"), width);
    await page.keyboard.press("Escape");
    await expect(account).toBeFocused();
    await expectNoZoomOut(page, width);
  }
  for (const [width, height] of [[561, 350], [600, 350]] as const) {
    await page.setViewportSize({ width, height });
    await repo.click({ trial: true, timeout: 2000 });
  }

  await page.setViewportSize({ width: 402, height: 681 });
  const label = page.locator(".pr-header").getByText("dependencies: infrastructure", { exact: true });
  await expect(label).toBeHidden();
  await page.getByRole("button", { name: "Details" }).click();
  await expect(label).toBeVisible();
  await expectOnScreen(label, 402);

  const many = Array.from({ length: 24 }, (_, i) => `requires infrastructure migration ${i + 1}`);
  await app.api(page, "PATCH", `/api/prs/${pr.id}/meta`, { labels: many });
  await app.api(page, "PATCH", `/api/prs/${pr.id}`, { title: "Retry transient payment failures with an idempotency key and capped exponential backoff" });
  for (const [width, height, minDiff] of [[320, 568, 40], [360, 640, 100], [600, 350, 20], [756, 352, 80], [900, 400, 100]] as const) {
    await page.setViewportSize({ width, height });
    await page.reload();
    await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
    await page.getByRole("button", { name: "Details" }).click();
    await expect(page.locator(".pr-header").getByText(many[0], { exact: true })).toBeVisible({ visible: height > 560 });
    for (const target of [repo, page.getByRole("button", { name: "Refresh" }), page.getByRole("button", { name: "Fewer details" })]) await target.click({ trial: true, timeout: 2000 });
    expect(await page.locator(".diff-scroll").evaluate((e) => e.getBoundingClientRect().height), `diff at ${width}x${height}`).toBeGreaterThan(minDiff);
  }

  await app.api(page, "PATCH", `/api/prs/${pr.id}`, { state: "closed" });
  const mouse = await (await browser.newContext({ viewport: { width: 320, height: 568 } })).newPage();
  await app.signIn(mouse);
  await mouse.goto(`${app.url}/prs/${pr.id}`);
  await expect(mouse.locator(".diff-pane")).toContainText("Hello from Unbottle");
  for (const width of [320, 341, 380]) {
    await mouse.setViewportSize({ width, height: 640 });
    for (const toggle of ["Details", "Fewer details"]) {
      await expectOnScreen(mouse.getByRole("button", { name: /^Account/ }), width);
      await expectNoZoomOut(mouse, width);
      await mouse.getByRole("button", { name: toggle, exact: true }).click();
    }
  }
});

test("a line comment draft survives unfolding, rotating, folding and the diff collapsing", async ({ app, browser }) => {
  const page = await phone(browser, app, 360, 764);
  const id = await longTitlePR(app, page);
  await page.goto(`${app.url}/prs/${id}`);
  await expect(page.locator(".diff-pane")).toContainText("func Charge");
  const lineNumber = page.locator(".diff-scroll .line.add").filter({ hasText: 'return "", nil' }).locator(".ln").last();
  await lineNumber.click();
  const box = page.locator(".diff-scroll .composer").getByRole("textbox", { name: "Comment" });
  await expect(box).toBeFocused();
  await page.keyboard.type("Should this retry on 409 as well?");

  const inView = () =>
    box.evaluate((e) => {
      const r = e.getBoundingClientRect();
      const view = e.closest(".diff-scroll")!.getBoundingClientRect();
      return r.top >= view.top && r.top + 20 <= view.bottom && r.right <= innerWidth;
    });
  // Unfold (inferred 8-inch inner screen), rotate it, fold to the cover screen in landscape.
  for (const [width, height] of [[752, 835], [835, 752], [788, 308], [360, 764]] as const) {
    await page.setViewportSize({ width, height });
    await expect(box).toHaveValue("Should this retry on 409 as well?");
    await expect(box).toBeFocused();
    await expect.poll(inView, `comment box in view at ${width}x${height}`).toBe(true);
  }
  await shot(page, "draft-after-fold");

  // A sliver of a window (a keyboard over a landscape screen): the diff has no room, its rows
  // unmount, and the text comes back with them.
  await page.setViewportSize({ width: 756, height: 120 });
  await page.setViewportSize({ width: 402, height: 681 });
  await expect(box).toHaveValue("Should this retry on 409 as well?");
  await expect.poll(inView).toBe(true);

  // Cancel discards it for good.
  await box.press("Escape");
  await expect(box).toHaveCount(0);
  await lineNumber.click();
  await expect(box).toHaveValue("");
});

test("narrow-screen drawers take focus when opened and give it back on Escape", async ({ app, browser }) => {
  const page = await phone(browser, app, 744, 1133);
  const id = await longTitlePR(app, page);
  await page.goto(`${app.url}/prs/${id}`);
  await expect(page.locator(".diff-pane")).toContainText("func Charge");

  const outlineButton = page.getByRole("button", { name: /^☰ Walkthrough/ });
  await outlineButton.click();
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  await expect(outline).toBeVisible();
  await expect.poll(() => outline.evaluate((e) => e.contains(document.activeElement))).toBe(true);
  await page.keyboard.press("Escape");
  await expect(outline).toBeHidden();
  await expect(outlineButton).toBeFocused();

  const panelButton = page.getByRole("button", { name: /^Panel/ });
  await panelButton.click();
  await expect(page.getByRole("tab", { selected: true })).toBeFocused();
  // Keyboard users move between tabs right away.
  await page.keyboard.press("ArrowRight");
  await expect(page.getByRole("tab", { selected: true })).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(page.locator("aside.side")).toBeHidden();
  await expect(panelButton).toBeFocused();

  // Rotating the tablet turns the drawer into a column; the panel stays open with its tab.
  await panelButton.click();
  await page.getByRole("tab", { name: /^Conversation/ }).click();
  await page.setViewportSize({ width: 1133, height: 744 });
  await expect(page.locator("aside.side")).toBeVisible();
  await expect(page.getByRole("tab", { name: /^Conversation/ })).toHaveAttribute("aria-selected", "true");
});

test("unsent comments stay with their own PR and end with cancel, send or lost access", async ({ app, browser }) => {
  const page = await phone(browser, app, 402, 681);
  // Two PRs of the same branch: their hunks, and so the composers' lines, are identical.
  const open = async (title: string) =>
    ((await app.api(page, "POST", "/api/prs", { repo: "project", title, body: "", baseRef: "main", headRef: "feature/greeting", publish: false })) as { id: number }).id;
  const first = await open("Draft scope one");
  const second = await open("Draft scope two");
  const line = page.locator(".diff-scroll .line.add").filter({ hasText: "Hello from Unbottle" }).locator(".ln").last();
  const box = page.locator(".diff-scroll .composer").getByRole("textbox", { name: "Comment" });
  // In-app navigation, so nothing is reloaded between the two PRs.
  const visit = async (title: string) => {
    await page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Inbox" }).click();
    await page.getByRole("link").filter({ hasText: title }).click();
    await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  };
  const collapse = async () => {
    await page.setViewportSize({ width: 756, height: 120 });
    await page.setViewportSize({ width: 402, height: 681 });
  };

  await page.goto(`${app.url}/prs/${first}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await line.click();
  await box.fill("Only for the first PR.");
  await visit("Draft scope two");
  expect(new URL(page.url()).pathname).toBe(`/prs/${second}`);
  await line.click();
  await expect(box).toHaveValue("");
  await box.fill("Only for the second PR.");
  await collapse();
  await expect(box).toHaveValue("Only for the second PR.");

  // Leaving a PR leaves its unsent text behind; it doesn't follow to the next visit.
  await visit("Draft scope one");
  await line.click();
  await expect(box).toHaveValue("");

  // A failed send keeps the text, also across the row unmounting; a successful one ends it.
  await box.fill("Sent on the second try.");
  await page.route(`**/api/prs/${first}/comments`, (r) => (r.request().method() === "POST" ? r.fulfill({ status: 503, json: { error: "comments store unavailable" } }) : r.fallback()));
  await page.locator(".diff-scroll .composer").getByRole("button", { name: "Comment now" }).click();
  await expect(page.locator(".diff-scroll .composer").getByRole("alert")).toContainText("comments store unavailable");
  await collapse();
  await expect(box).toHaveValue("Sent on the second try.");
  await page.unroute(`**/api/prs/${first}/comments`);
  await page.locator(".diff-scroll .composer").getByRole("button", { name: "Comment now" }).click();
  await expect(box).toHaveCount(0);
  await expect(page.locator(".diff-scroll .thread")).toContainText("Sent on the second try.");
  await line.click();
  await expect(box).toHaveValue("");

  // Cancel discards.
  await box.fill("Never mind.");
  await page.locator(".diff-scroll .composer").getByRole("button", { name: "Cancel" }).click();
  await line.click();
  await expect(box).toHaveValue("");

  // Losing access to the PR (simulated: the PR now answers 404) drops what was typed, so it
  // isn't there if the PR comes back.
  await box.fill("Typed before access ended.");
  await page.route(`**/api/prs/${first}`, (r) => r.fulfill({ status: 404, json: { error: "not found" } }));
  await page.getByRole("button", { name: "Details" }).click();
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(page.getByRole("heading", { name: "Pull request not found" })).toBeVisible();
  await page.unroute(`**/api/prs/${first}`);
  // A change to the PR arrives as a live event and the same page reads the PR again.
  await app.api(page, "PATCH", `/api/prs/${first}`, { title: "Draft scope one, again" });
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await line.click();
  await expect(box).toHaveValue("");
});

test("touch screens get 24 px code lines with a visible comment button, and the long diff still lines up", async ({ app, browser, page: desktop }) => {
  const page = await phone(browser, app, 402, 681);
  // A 300-line file, so the virtualized diff has to place rows far below the first screen.
  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-q", "-b", "feature/long-file");
  writeFileSync(resolve(source, "long.go"), `package greeting\n\n${Array.from({ length: 300 }, (_, i) => `var line${i} = ${i}`).join("\n")}\n`);
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Long file");
  app.git("checkout", "-q", "feature/greeting");
  await app.api(page, "POST", "/api/repos/project/fetch");
  const { id } = (await app.api(page, "POST", "/api/prs", { repo: "project", title: "Long file", body: "", baseRef: "main", headRef: "feature/long-file", publish: false })) as { id: number };
  await page.goto(`${app.url}/prs/${id}`);
  await expect(page.locator(".diff-pane")).toContainText("var line0 = 0");

  const first = page.locator(".diff-scroll .line.add").filter({ hasText: "var line0 = 0" });
  await expect(first).toHaveCSS("height", "24px");
  const plus = first.getByRole("button", { name: /^Comment on line \d+$/ });
  await expect(plus).toHaveCSS("opacity", "1");
  const box = (await plus.boundingBox())!;
  expect(box.width).toBeGreaterThanOrEqual(24);
  expect(box.height).toBeGreaterThanOrEqual(24);
  // The button sits inside its own row, so neighbouring rows' buttons can't overlap it.
  const row = (await first.boundingBox())!;
  expect(box.y).toBeGreaterThanOrEqual(row.y - 0.5);
  expect(box.y + box.height).toBeLessThanOrEqual(row.y + row.height + 0.5);
  await plus.tap();
  await expect(page.locator(".diff-scroll .composer").getByRole("textbox", { name: "Comment" })).toBeFocused();
  await page.keyboard.press("Escape");

  // Controls around the diff are at least 24 px, toolbar buttons 32.
  for (const control of [
    page.getByRole("button", { name: /^☰ Walkthrough/ }),
    page.getByRole("button", { name: /^Panel/ }),
    page.getByRole("button", { name: "Details" }),
    page.locator(".diff-toggles .check").first(),
    page.locator(".file-row .chev").first(),
    page.locator(".file-row .check").first(),
  ]) {
    const b = (await control.boundingBox())!;
    expect(Math.min(b.width, b.height), await control.evaluate((e) => e.outerHTML.slice(0, 80))).toBeGreaterThanOrEqual(24);
  }
  expect((await page.getByRole("button", { name: /^Panel/ }).boundingBox())!.height).toBeGreaterThanOrEqual(32);

  // Rows are placed at the 24 px estimate all the way down: none overlap, and the last line is reachable.
  const scroller = page.locator(".diff-scroll");
  const noOverlap = () =>
    page.locator(".diff-scroll").evaluate((scroller) =>
      [".vrow", ".line"].every((selector) => {
        const boxes = [...scroller.querySelectorAll(selector)].map((r) => r.getBoundingClientRect()).sort((a, b) => a.top - b.top);
        return boxes.every((b, i) => i === 0 || b.top >= boxes[i - 1].bottom - 0.5);
      }),
    );
  for (const top of [1500, 4000]) {
    await scroller.evaluate((e, top) => e.scrollTo(0, top), top);
    await expect.poll(noOverlap).toBe(true);
  }
  await scroller.evaluate((e) => e.scrollTo(0, e.scrollHeight));
  const lastSection = page.locator(".diff-scroll .section-row").last();
  await expect(lastSection).toBeInViewport();
  await scroller.evaluate((e, section) => e.scrollBy(0, section!.getBoundingClientRect().top - e.getBoundingClientRect().bottom + 10), await lastSection.elementHandle());
  await expect(page.locator(".diff-scroll .line").filter({ hasText: "var line299 = 299" })).toBeInViewport();
  await expect.poll(noOverlap).toBe(true);
  await shot(page, "touch-lines");

  // A mouse keeps the dense desktop diff: 20 px lines and a comment button that appears on hover.
  await app.signIn(desktop);
  await desktop.goto(`${app.url}/prs/${id}`);
  const deskLine = desktop.locator(".diff-scroll .line.add").filter({ hasText: "var line0 = 0" });
  await expect(deskLine).toHaveCSS("height", "20px");
  await expect(deskLine.getByRole("button", { name: /^Comment on line/ })).toHaveCSS("opacity", "0");
});

test("in a GitHub outage the phone diff stays readable, and the batch bar leaves the composer reachable", async ({ app, browser }) => {
  const page = await phone(browser, app, 756, 352);
  const pr = await app.createPR(page);
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: '```suggestion\n\treturn "Batch greeting"\n```', filePath: "greeting.go", line: 4, side: "RIGHT" });
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: '```suggestion\n\tif Message() == "" { t.Fatal("batch empty greeting") }\n```', filePath: "greeting_test.go", line: 6, side: "RIGHT" });
  await app.setGitHubDown(true);
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: "Written during a GitHub outage." });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  // The notice says which state the page shows; its explanation waits under Details.
  const notice = page.locator(".pr-header .gh-notice");
  await expect(notice).toContainText("Working from last known GitHub state.");
  await expect(notice.getByText(/GitHub isn't answering/)).toBeHidden();
  expect(await page.locator(".diff-scroll").evaluate((e) => e.getBoundingClientRect().height / innerHeight)).toBeGreaterThan(0.4);
  await page.getByRole("button", { name: "Details" }).click();
  await expect(notice.getByText(/GitHub isn't answering/)).toBeVisible();
  await shot(page, "outage-details");
  await page.getByRole("button", { name: "Fewer details" }).click();
  await app.setGitHubDown(false);

  // Two suggestions in the batch: the bar spans the screen instead of a narrow column, and
  // the conversation's own Comment button can still be scrolled clear of it and tapped.
  await page.getByRole("button", { name: /^Panel/ }).click();
  await page.getByRole("tab", { name: /^Conversation/ }).click();
  const boxes = page.locator(".conversation").getByRole("checkbox", { name: "Add to batch" });
  await boxes.nth(0).check();
  await boxes.nth(1).check();
  const bar = page.getByRole("region", { name: "Suggestions to commit" });
  await expect(bar).toContainText("2 suggestions selected");
  expect((await bar.boundingBox())!.height).toBeLessThan(60);
  const comment = page.locator(".conversation").getByRole("button", { name: "Comment", exact: true });
  await page.locator(".conversation textarea").last().fill("Reachable above the batch bar.");
  await comment.scrollIntoViewIfNeeded();
  await page.locator("aside.side").evaluate((e) => e.scrollTo(0, e.scrollHeight));
  const b = (await comment.boundingBox())!;
  expect(await page.evaluate(([x, y]) => document.elementFromPoint(x, y)?.textContent, [b.x + b.width / 2, b.y + b.height / 2])).toBe("Comment");
  await shot(page, "batch-bar");
  await comment.tap();
  await expect(page.locator(".conversation")).toContainText("Reachable above the batch bar.");
});

test("the chapter editor and media details fit a phone drawer", async ({ app, browser }, info) => {
  let ffmpeg = true;
  try {
    execFileSync("ffmpeg", ["-version"], { stdio: "ignore" });
  } catch {
    ffmpeg = false;
  }
  test.skip(!ffmpeg, "ffmpeg is needed to make and process the test video");
  const video = info.outputPath("walkthrough.mp4");
  execFileSync("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=s=640x360:d=6:r=24", "-c:v", "libx264", "-pix_fmt", "yuv420p", video]);
  const page = await phone(browser, app, 402, 681);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await page.getByRole("button", { name: /^Panel/ }).click();
  await page.getByRole("tab", { name: /^Media/ }).click();
  await page.locator('.media-add input[type="file"]').setInputFiles(video);
  await expect(page.locator(".video video")).toBeVisible({ timeout: 30_000 });
  // "Follow along in code" stays on one line instead of one word per line.
  expect((await page.locator(".media-meta .check").boundingBox())!.height).toBeLessThan(40);
  await page.getByRole("button", { name: "Edit chapters" }).click();
  const editor = page.locator(".chapter-editor");
  await editor.getByRole("button", { name: "+ Add chapter here" }).click();
  const title = editor.getByRole("textbox", { name: "Chapter 1 title" });
  await title.fill("The greeting and why it changed");
  // The title has room to read what was typed; the row's other controls stay in the drawer.
  expect((await title.boundingBox())!.width).toBeGreaterThan(200);
  const drawer = (await page.locator("aside.side").boundingBox())!;
  for (const control of [editor.getByRole("combobox", { name: "Chapter 1 section" }), editor.getByRole("button", { name: "Remove chapter 1" })]) {
    const c = (await control.boundingBox())!;
    expect(c.x + c.width).toBeLessThanOrEqual(drawer.x + drawer.width);
  }
  await shot(page, "chapter-editor");
  await editor.getByRole("button", { name: "Save chapters" }).click();
  await expect(page.getByRole("list", { name: "Chapters" }).getByRole("button")).toHaveText([/0:00\s+The greeting and why it changed/]);
});

test("a long PR title shows two lines on a phone and all of it under Details", async ({ app, browser }) => {
  const page = await phone(browser, app, 402, 681);
  const full = "Retry transient payment failures with an idempotency key, capped exponential backoff and jitter, and record every attempt for the reconciliation report";
  const { id } = (await app.api(page, "POST", "/api/prs", { repo: "project", title: full, body: "", baseRef: "main", headRef: "feature/greeting", publish: false })) as { id: number };
  await page.goto(`${app.url}/prs/${id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  // Assistive technology gets the whole title whether or not it's cut short on screen.
  const title = page.getByRole("heading", { level: 1, name: full, exact: true });
  await expect(title).toBeVisible();
  const cutShort = () => title.evaluate((e) => e.scrollHeight > e.clientHeight + 1 || e.scrollWidth > e.clientWidth + 1);
  const whole = page.locator(".pr-details-heading p");
  const shownInFull = async () => {
    const box = await whole.boundingBox();
    if (!box || (await whole.textContent()) !== full) return false;
    const cut = await whole.evaluate((e) => e.scrollHeight > e.clientHeight + 1 || e.scrollWidth > e.clientWidth + 1);
    return !cut && box.y >= 0 && box.y + box.height <= page.viewportSize()!.height;
  };

  const repo = page.getByRole("navigation", { name: "Breadcrumbs" }).getByRole("link", { name: "project" });
  for (const [width, height] of [[1440, 900], [861, 561], [600, 350]] as const) {
    await page.setViewportSize({ width, height });
    expect((await repo.boundingBox())!.width, `repository link at ${width}x${height}`).toBeGreaterThan(30);
    await repo.click({ trial: true, timeout: 2000 });
  }
  for (const [width, height] of [[402, 681], [320, 568], [756, 352]] as const) {
    await page.setViewportSize({ width, height });
    // This title is too long for the compact header, which shows only its start...
    expect(await cutShort(), `cut short at ${width}x${height}`).toBe(true);
    // ...and Details, reached from the keyboard, shows all of it.
    const details = page.getByRole("button", { name: "Details" });
    await details.focus();
    await page.keyboard.press("Enter");
    await expect(page.getByRole("button", { name: "Fewer details" })).toHaveAttribute("aria-expanded", "true");
    await expect.poll(shownInFull, `whole title shown at ${width}x${height}`).toBe(true);
    await repo.click({ trial: true, timeout: 2000 });
    await expectNoZoomOut(page, width);
    await shot(page, `long-title-details-${width}x${height}`);
    await page.getByRole("button", { name: "Fewer details" }).tap();
    await expect(page.getByRole("button", { name: "Details" })).toHaveAttribute("aria-expanded", "false");
  }
});

test("on a phone the description comes first, and its wide table and long code line scroll inside their own boxes", async ({ app, browser }) => {
  const author = await phone(browser, app, 390, 844);
  const pr = (await app.api(author, "POST", "/api/prs", {
    repo: "project", title: "A clearer greeting", baseRef: "main", headRef: "feature/greeting", publish: false,
    body: [
      "Callers saw an empty greeting.",
      "",
      "| Caller | Before | After | Retries | Timeout | Owner | Notes |",
      "| --- | --- | --- | --- | --- | --- | --- |",
      "| checkout-service | empty-greeting | hello-from-unbottle | three-attempts | thirty-seconds | payments-team | verified-in-staging |",
      "",
      "```go",
      longLine,
      "```",
    ].join("\n"),
  })) as { id: number };
  await author.goto(`${app.url}/prs/${pr.id}`);
  const card = author.getByRole("region", { name: "Overview" });
  await expect(card).toContainText("Callers saw an empty greeting.");
  await expect(card.getByRole("heading", { name: "Overview" })).toBeInViewport();
  await expect(author.getByRole("navigation", { name: "Walkthrough" })).toBeHidden();
  await expect(author.locator("aside.side")).toBeHidden();
  const table = card.locator("table");
  const code = card.locator("pre");
  await expect(table).toBeVisible();
  for (const box of [table, code]) {
    expect(await box.evaluate((e) => e.scrollWidth > e.clientWidth)).toBe(true);
    const bounds = (await box.boundingBox())!;
    expect(bounds.x + bounds.width).toBeLessThanOrEqual(390);
    await box.scrollIntoViewIfNeeded();
    await author.mouse.move(bounds.x + bounds.width / 2, (await box.boundingBox())!.y + 10);
    await author.mouse.wheel(160, 0);
    await expect.poll(() => box.evaluate((e) => e.scrollLeft)).toBeGreaterThan(0);
  }
  expect(await card.evaluate((e) => e.scrollWidth <= e.clientWidth)).toBe(true);
  expect(await author.locator(".diff-scroll").evaluate((e) => e.scrollWidth <= e.clientWidth)).toBe(true);
  await expectNoZoomOut(author, 390);
  await shot(author, "description-first");
});
