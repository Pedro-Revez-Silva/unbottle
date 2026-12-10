import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { resolve } from "node:path";
import type { Locator, Page, TestInfo } from "@playwright/test";
import { expect, openInspector, test, type App } from "./fixtures";

const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;
const shot = async (page: Page, name: string) => {
  if (evidence) await page.screenshot({ path: resolve(evidence, `follow-${name}.png`) });
};

const CTA = "Follow along in split view";
const PIXEL = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==", "base64");

type Section = { key: string; id?: number; title: string; hunks: { file: string; hunkId: string }[] };
type Placed = { id: number; status: string };
type Step = { title: string; caption?: string; source: string; filePath?: string; line?: number; sectionKey?: string };

const hasFfmpeg = () => {
  try {
    execFileSync("ffmpeg", ["-version"], { stdio: "ignore" });
    return true;
  } catch {
    return false;
  }
};

async function storyPR(app: App, page: Page) {
  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-q", "main");
  app.git("checkout", "-q", "-b", "feature/follow");
  for (const name of ["tiers", "rounding"])
    writeFileSync(resolve(source, `${name}.go`), `package pricing\n\nfunc ${name}() {\n${Array.from({ length: 120 }, (_, i) => `\t_ = ${i} // ${name} ${i + 4}`).join("\n")}\n}\n`);
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Price by tier");
  app.git("checkout", "-q", "feature/greeting");
  await app.api(page, "POST", "/api/repos/project/fetch");
  const pr = (await app.api(page, "POST", "/api/prs", {
    repo: "project",
    title: "Price by tier",
    body: "Orders are priced by tier, then rounded.",
    baseRef: "main",
    headRef: "feature/follow",
    publish: false,
  })) as { id: number };
  const auto = (await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`)) as { sections: Section[] };
  const hunks = (file: string) => auto.sections.flatMap((s) => s.hunks).filter((h) => h.file === file).map((h) => h.hunkId);
  const { sections } = (await app.api(page, "PUT", `/api/prs/${pr.id}/walkthrough`, {
    sections: [
      { title: "Tiers", body: "Pick the tier first.", hunks: hunks("tiers.go") },
      { title: "Rounding", body: "Then round the total.", hunks: hunks("rounding.go") },
    ],
  })) as { sections: Section[] };
  return { id: pr.id, tiers: sections[0], rounding: sections[1] };
}

const steps = (rounding: Section): Step[] => [
  { title: "Pick a tier", caption: "The order total decides it", source: "flowchart LR\n  Order --> Tier", filePath: "tiers.go", line: 70 },
  { title: "Round it", caption: "To whole cents", source: "flowchart LR\n  Order --> Tier\n  Tier --> Rounding", filePath: "rounding.go", line: 90 },
  { title: "The rounding chapter", source: "flowchart LR\n  Tier --> Rounding", sectionKey: rounding.key },
  { title: "Done", source: "flowchart LR\n  Rounding --> Price" },
];

async function addDiagram(app: App, page: Page, pr: number, title: string, of: Step[]) {
  return (await app.api(page, "POST", `/api/prs/${pr}/diagrams`, { title, steps: of })) as Placed;
}

const inOverview = (app: App, page: Page, id: number) => app.api(page, "PUT", `/api/media/${id}/placement`, { place: "overview" });

async function addVideo(app: App, page: Page, pr: number, info: TestInfo, name: string) {
  const file = info.outputPath(`${name}.mp4`);
  execFileSync("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=s=640x360:d=10:r=24", "-c:v", "libx264", "-pix_fmt", "yuv420p", file]);
  const me = (await (await page.request.get(`${app.url}/api/me`)).json()) as { csrf: string };
  const sent = await page.request.post(`${app.url}/api/prs/${pr}/media`, { headers: { "X-CSRF-Token": me.csrf }, multipart: { title: name, file: { name: `${name}.mp4`, mimeType: "video/mp4", buffer: readFileSync(file) } } });
  expect(sent.ok()).toBe(true);
  const [{ id }] = (await sent.json()) as Placed[];
  await expect.poll(async () => ((await app.api(page, "GET", `/api/prs/${pr}/media`)) as Placed[]).find((m) => m.id === id)?.status, { timeout: 30_000 }).toBe("ready");
  return id;
}

async function addComparison(app: App, page: Page, pr: number, title: string) {
  const me = (await (await page.request.get(`${app.url}/api/me`)).json()) as { csrf: string };
  const image = (name: string) => ({ name, mimeType: "image/png", buffer: PIXEL });
  const made = await page.request.post(`${app.url}/api/prs/${pr}/compare`, { headers: { "X-CSRF-Token": me.csrf }, multipart: { before: image("before.png"), after: image("after.png"), title } });
  expect(made.ok()).toBe(true);
  return ((await made.json()) as Placed).id;
}

const overviewOf = (page: Page) => page.getByRole("region", { name: "Overview" });
const stageOf = (page: Page) => page.getByRole("region", { name: /^Follow along:/ });
const scroller = (page: Page) => page.locator(".diff-scroll");
const scrollTop = (page: Page) => scroller(page).evaluate((e) => Math.round(e.scrollTop));
const codeLine = (page: Page, file: "tiers" | "rounding", n: number) => scroller(page).locator(".line").filter({ hasText: new RegExp(`// ${file} ${n}$`) });

async function expectLanded(page: Page, line: Locator) {
  await expect(line).toHaveClass(/\blinked\b/);
  await expect
    .poll(async () => {
      const at = await line.boundingBox();
      const dock = await page.locator(".doc-dock").boundingBox();
      const pane = await scroller(page).boundingBox();
      return !!at && !!dock && !!pane && at.y >= dock.y + dock.height - 0.5 && at.y + at.height <= pane.y + pane.height;
    })
    .toBe(true);
}

async function open(app: App, page: Page, id: number) {
  await page.goto(`${app.url}/prs/${id}`);
  await expect(page.locator(".diff-scroll .file-row").first()).toBeVisible();
}

test("following along is offered on a chaptered, processed video and on a diagram whose steps name code, and on nothing else", async ({ app, page }, info) => {
  test.skip(!hasFfmpeg(), "ffmpeg is needed to make and process the test video");
  await app.signIn(page);
  const pr = await storyPR(app, page);
  const linked = await addDiagram(app, page, pr.id, "Linked flow", steps(pr.rounding));
  const plain = await addDiagram(app, page, pr.id, "Plain flow", [{ title: "Only", source: "flowchart LR\n  A --> B" }]);
  const chaptered = await addVideo(app, page, pr.id, info, "chaptered");
  const bare = await addVideo(app, page, pr.id, info, "bare");
  const comparison = await addComparison(app, page, pr.id, "Price tag");
  await app.api(page, "PUT", `/api/media/${chaptered}/chapters`, [{ startSec: 0, title: "Tiers", filePath: "tiers.go", line: 70 }]);
  for (const id of [linked.id, plain.id, chaptered, bare, comparison]) await inOverview(app, page, id);
  await open(app, page, pr.id);

  const figure = (title: string) => overviewOf(page).getByRole("figure", { name: title });
  await expect(overviewOf(page).getByRole("figure")).toHaveCount(5);
  for (const title of ["Linked flow", "Plain flow", "chaptered", "bare", "Price tag"]) await figure(title).scrollIntoViewIfNeeded();
  await expect(figure("Linked flow").getByRole("button", { name: CTA })).toBeVisible();
  await expect(figure("chaptered").getByRole("button", { name: CTA })).toBeVisible();
  await expect(figure("Plain flow").locator(".diagram-canvas svg")).toBeVisible();
  await expect(figure("bare").locator("video")).toBeVisible();
  for (const title of ["Plain flow", "bare", "Price tag"]) await expect(figure(title).getByRole("button", { name: CTA })).toHaveCount(0);

  await openInspector(page, "Media");
  const panel = page.locator(".media-panel");
  for (const [title, offered] of [["Linked flow", 1], ["Plain flow", 0], ["chaptered", 1], ["bare", 0], ["Price tag", 0]] as const) {
    await panel.locator(".media-tab").filter({ hasText: title }).click();
    await expect(panel.locator(".media-tab.active")).toContainText(title);
    await expect(panel.getByRole("button", { name: "Split view", exact: true })).toHaveCount(offered);
  }

  await page.route(`**/api/prs/${pr.id}/media`, async (route) => {
    const response = await route.fetch();
    const list = (await response.json()) as Placed[];
    await route.fulfill({ response, json: list.map((m) => (m.id === chaptered ? { ...m, status: "processing" } : m)) });
  });
  await page.reload();
  await expect(figure("Linked flow").getByRole("button", { name: CTA })).toBeVisible();
  await figure("chaptered").scrollIntoViewIfNeeded();
  await expect(figure("chaptered").locator("video")).toBeVisible();
  await expect(figure("chaptered").getByRole("button", { name: CTA })).toHaveCount(0);
  await page.unrouteAll({ behavior: "wait" });
});

test("starting from the Overview puts the player beside the diff, 42 to 58, on the step it was showing, without the rail or the inspector", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await storyPR(app, page);
  await inOverview(app, page, (await addDiagram(app, page, pr.id, "Pricing flow", steps(pr.rounding))).id);
  await open(app, page, pr.id);
  await openInspector(page, "Details");
  const figure = overviewOf(page).getByRole("figure", { name: "Pricing flow" });
  await figure.getByRole("button", { name: "Next step" }).click();
  await expect(figure.locator(".diagram-caption")).toHaveText("Round it — To whole cents");
  await figure.getByRole("button", { name: CTA }).click();

  const stage = stageOf(page);
  await expect(stage.getByRole("heading", { name: "Pricing flow" })).toBeFocused();
  await expect(stage.locator(".stage-pos")).toHaveText("Step 2 of 4");
  await expect(stage.getByRole("button", { name: "Step 2: Round it" })).toHaveAttribute("aria-current", "step");
  await expect(stage.locator(".diagram-canvas svg")).toBeVisible();
  await expect(page.getByRole("navigation", { name: "Walkthrough" })).toBeHidden();
  await expect(page.locator("aside.side")).toHaveCount(0);
  await expect(figure.locator(".diagram-canvas")).toHaveCount(0);
  await expect(figure).toContainText("Playing in follow-along");
  await expect(page.locator(".diff-live")).toHaveText("Follow-along on");

  const left = (await stage.boundingBox())!;
  const right = (await page.locator(".diff-pane").boundingBox())!;
  const margin = await stage.evaluate((e) => parseFloat(getComputedStyle(e).marginLeft) + parseFloat(getComputedStyle(e).marginRight));
  expect(Math.abs((left.width + margin) / 1440 - 0.42)).toBeLessThanOrEqual(0.02);
  expect(Math.abs(right.width / 1440 - 0.58)).toBeLessThanOrEqual(0.02);
  expect(left.x + left.width).toBeLessThanOrEqual(right.x);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(1440);
  await shot(page, "desktop-diagram");
});

test("choosing a step, by click or by arrow key, lands on the line it names below the dock and marks it", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await storyPR(app, page);
  await inOverview(app, page, (await addDiagram(app, page, pr.id, "Pricing flow", steps(pr.rounding))).id);
  await open(app, page, pr.id);
  await overviewOf(page).getByRole("button", { name: CTA }).click();
  const stage = stageOf(page);
  await expectLanded(page, codeLine(page, "tiers", 70));
  await expect(stage.getByRole("status")).toHaveText("Following tiers.go:70");

  const list = stage.getByRole("list", { name: "Steps" });
  await list.getByRole("button", { name: "Step 2: Round it" }).click();
  await expectLanded(page, codeLine(page, "rounding", 90));
  await expect(page.locator(".line.linked")).toHaveCount(1);
  const dockFile = page.locator(".doc-dock .sticky-file .path-base");
  await expect(dockFile).toHaveText("rounding.go");
  expect((await dockFile.boundingBox())!.width).toBeGreaterThan(60);

  await page.keyboard.press("ArrowUp");
  await expect(list.getByRole("button", { name: "Step 1: Pick a tier" })).toBeFocused();
  await expectLanded(page, codeLine(page, "tiers", 70));
  await page.keyboard.press("ArrowDown");
  await expectLanded(page, codeLine(page, "rounding", 90));

  await page.keyboard.press("ArrowDown");
  await expect(stage.getByRole("status")).toHaveText("Following “Rounding”");
  const title = page.locator(`[id="section-${pr.rounding.key}"]`);
  await expect(title).toBeInViewport();
  await page.keyboard.press("ArrowDown");
  await expect(stage.getByRole("status")).toHaveText("This step has no linked code.");
  await expect(title).toBeInViewport();
});

test("seeking the video into another chapter moves the diff to that chapter's code, from the time it was showing", async ({ app, page }, info) => {
  test.skip(!hasFfmpeg(), "ffmpeg is needed to make and process the test video");
  await app.signIn(page);
  const pr = await storyPR(app, page);
  const id = await addVideo(app, page, pr.id, info, "tour");
  await app.api(page, "PUT", `/api/media/${id}/chapters`, [
    { startSec: 0, title: "Tiers", filePath: "tiers.go", line: 70 },
    { startSec: 4, title: "Rounding", filePath: "rounding.go", line: 90 },
    { startSec: 8, title: "Wrap up" },
  ]);
  await inOverview(app, page, id);
  await open(app, page, pr.id);
  const figure = overviewOf(page).getByRole("figure", { name: "tour" });
  await figure.getByRole("list", { name: "Chapters" }).getByRole("button", { name: /Rounding/ }).click();
  const inline = figure.locator("video");
  await expect.poll(() => inline.evaluate((v: HTMLVideoElement) => v.currentTime)).toBeGreaterThan(4);
  await inline.evaluate((v: HTMLVideoElement) => v.pause());
  await expect(page.locator(".line.linked")).toHaveCount(0);
  await figure.getByRole("button", { name: CTA }).click();

  const stage = stageOf(page);
  const video = stage.locator("video");
  await expect(inline).toHaveCount(0);
  await expect.poll(() => video.evaluate((v: HTMLVideoElement) => v.currentTime)).toBeGreaterThan(4);
  await expectLanded(page, codeLine(page, "rounding", 90));
  await expect(stage.locator(".stage-pos")).toContainText("Chapter 2 of 3");
  await shot(page, "desktop-video");

  await video.evaluate((v: HTMLVideoElement) => {
    v.pause();
    v.currentTime = 1;
  });
  await expectLanded(page, codeLine(page, "tiers", 70));
  await expect(stage.getByRole("status")).toHaveText("Following tiers.go:70");
  await stage.getByRole("list", { name: "Chapters" }).getByRole("button", { name: /Rounding/ }).click();
  await expectLanded(page, codeLine(page, "rounding", 90));
  await stage.getByRole("list", { name: "Chapters" }).getByRole("button", { name: /Wrap up/ }).click();
  await expect(stage.getByRole("status")).toHaveText("This chapter has no linked code.");
});

test("Escape and the Exit button bring back the rail, the scroll position and focus on the button that started it", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await storyPR(app, page);
  await inOverview(app, page, (await addDiagram(app, page, pr.id, "Pricing flow", steps(pr.rounding))).id);
  await open(app, page, pr.id);
  const rail = page.getByRole("navigation", { name: "Walkthrough" });
  const start = overviewOf(page).getByRole("button", { name: CTA });
  await start.scrollIntoViewIfNeeded();
  await scroller(page).evaluate((e) => e.scrollBy(0, 40));
  const top = await scrollTop(page);
  expect(top).toBeGreaterThan(0);
  const back = async () => {
    await expect(stageOf(page)).toHaveCount(0);
    await expect(rail).toBeVisible();
    await expect(start).toBeFocused();
    await expect.poll(() => scrollTop(page)).toBe(top);
    expect((await rail.boundingBox())!.width).toBe(240);
  };

  await start.focus();
  await page.keyboard.press("Enter");
  await expectLanded(page, codeLine(page, "tiers", 70));
  await expect(rail).toBeHidden();
  await page.keyboard.press("Escape");
  await back();

  await page.keyboard.press("Enter");
  await stageOf(page).getByRole("button", { name: "Step 2: Round it" }).click();
  await expectLanded(page, codeLine(page, "rounding", 90));
  await stageOf(page).getByRole("button", { name: "Exit follow-along" }).click();
  await back();
  await expect(page.locator(".diff-live")).toHaveText("Follow-along off");

  await page.keyboard.press("Enter");
  await expectLanded(page, codeLine(page, "tiers", 70));
  await page.getByRole("button", { name: "Keyboard shortcuts" }).click();
  await expect(page.getByRole("dialog")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(stageOf(page)).toBeVisible();
  await openInspector(page, "Details");
  await page.keyboard.press("Escape");
  await expect(page.locator("aside.side")).toHaveCount(0);
  await expect(stageOf(page)).toBeVisible();
  await page.locator(".doc-dock").getByRole("button", { name: "Comment", exact: true }).click();
  await expect(page.locator("#review-popover")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(stageOf(page)).toBeVisible();
  await page.keyboard.press("Escape");
  await back();
});

test("a section's diagram and the Media tab start it too, and each gets focus back", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await storyPR(app, page);
  await addDiagram(app, page, pr.id, "First flow", [{ title: "One", source: "flowchart LR\n  A --> B" }]);
  const flow = await addDiagram(app, page, pr.id, "Pricing flow", steps(pr.rounding));
  await app.api(page, "PUT", `/api/media/${flow.id}/section-placement`, { sectionId: pr.rounding.id });
  await open(app, page, pr.id);
  await page.keyboard.press("n");
  await page.keyboard.press("n");
  const card = page.locator(".section-evidence");
  await card.locator("summary").focus();
  await page.keyboard.press("Enter");
  await card.getByRole("button", { name: "Next step" }).click();
  const fromSection = card.getByRole("button", { name: CTA });
  await fromSection.focus();
  await page.keyboard.press("Enter");
  await expect(stageOf(page).locator(".stage-pos")).toHaveText("Step 2 of 4");
  await expectLanded(page, codeLine(page, "rounding", 90));
  await page.keyboard.press("Escape");
  await expect(fromSection).toBeFocused();
  await expect(fromSection).toBeInViewport();

  await openInspector(page, "Media");
  const panel = page.locator(".media-panel");
  await expect(panel.locator(".media-tab.active")).toContainText("Pricing flow");
  await panel.getByRole("button", { name: "Step 2: Round it" }).click();
  await panel.getByRole("button", { name: "Split view", exact: true }).focus();
  await page.keyboard.press("Enter");
  await expect(panel).toHaveCount(0);
  await expect(stageOf(page).locator(".stage-pos")).toHaveText("Step 2 of 4");
  await expectLanded(page, codeLine(page, "rounding", 90));
  await page.keyboard.press("Escape");
  await expect(panel.locator(".media-tab.active")).toContainText("Pricing flow");
  await expect(panel.getByRole("button", { name: "Split view", exact: true })).toBeFocused();
});

test("the stage closes when what it shows is removed", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await storyPR(app, page);
  const flow = await addDiagram(app, page, pr.id, "Pricing flow", steps(pr.rounding));
  await inOverview(app, page, flow.id);
  await open(app, page, pr.id);
  await overviewOf(page).getByRole("button", { name: CTA }).click();
  await expect(stageOf(page)).toBeVisible();
  await app.api(page, "DELETE", `/api/media/${flow.id}`);
  await expect(stageOf(page)).toHaveCount(0);
  await expect(page.getByRole("navigation", { name: "Walkthrough" })).toBeVisible();
  await expect(overviewOf(page).getByRole("heading", { name: "Overview" })).toBeFocused();
});

test("on a phone the stage is stacked above the diff, at most 42% of the screen, and the bottom bar is hidden", async ({ app, browser, page }) => {
  await app.signIn(page);
  const pr = await storyPR(app, page);
  await inOverview(app, page, (await addDiagram(app, page, pr.id, "Pricing flow", steps(pr.rounding))).id);
  const context = await browser.newContext({ viewport: { width: 390, height: 844 }, screen: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
  const phone = await context.newPage();
  await app.signIn(phone);
  await open(app, phone, pr.id);
  await expect(phone.locator(".bottom-bar")).toBeVisible();
  await overviewOf(phone).getByRole("button", { name: CTA }).tap();
  const stage = stageOf(phone);
  await expect(stage.locator(".diagram-canvas svg")).toBeVisible();
  await expect(phone.locator(".bottom-bar")).toHaveCount(0);
  await expectLanded(phone, codeLine(phone, "tiers", 70));
  const box = (await stage.boundingBox())!;
  const diff = (await phone.locator(".diff-pane").boundingBox())!;
  expect(box.height).toBeLessThanOrEqual(844 * 0.42);
  expect(box.width).toBeCloseTo(390, 1);
  expect(box.y + box.height).toBeLessThanOrEqual(diff.y + 0.5);
  expect(diff.height).toBeGreaterThan(400);
  await shot(phone, "phone-diagram");
  await stage.getByRole("button", { name: "Step 2: Round it" }).tap();
  await expectLanded(phone, codeLine(phone, "rounding", 90));
  expect(await phone.evaluate(() => document.documentElement.scrollWidth)).toBe(390);
  await stage.getByRole("button", { name: "Exit follow-along" }).tap();
  await expect(phone.locator(".bottom-bar")).toBeVisible();
  await expect(overviewOf(phone).getByRole("button", { name: CTA })).toBeFocused();
  await context.close();
});

test("the inline Overview player on the same PR still offers only file links", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await storyPR(app, page);
  await inOverview(app, page, (await addDiagram(app, page, pr.id, "Pricing flow", steps(pr.rounding))).id);
  await open(app, page, pr.id);
  const figure = overviewOf(page).getByRole("figure", { name: "Pricing flow" });
  const link = figure.locator(".diagram-link");
  await expect(link).toHaveText("Line 70 isn't linked here: Unbottle doesn't record which version of tiers.go it was written against. Open tiers.go");
  const top = await scrollTop(page);
  await figure.getByRole("button", { name: "Step 3: The rounding chapter" }).click();
  await expect(link).toHaveText("Section links aren't followed here: Unbottle can't confirm the section is still the one this step was written for.");
  await expect(link.getByRole("button")).toHaveCount(0);
  await expect(page.locator(".line.linked, .line.focus")).toHaveCount(0);

  await figure.getByRole("button", { name: CTA }).click();
  await expect(stageOf(page).locator(".stage-pos")).toHaveText("Step 3 of 4");
  await expect(stageOf(page).locator(".diagram-link")).toHaveCount(0);
  await page.keyboard.press("Escape");
  await expect(figure.getByRole("button", { name: "Step 3: The rounding chapter" })).toHaveAttribute("aria-current", "step");
  await expect(figure.getByRole("button", { name: CTA })).toBeFocused();
  await figure.getByRole("button", { name: "Step 1: Pick a tier" }).click();
  await expect(link.getByRole("button")).toHaveText("Open tiers.go");
  await expect.poll(() => scrollTop(page)).toBeLessThanOrEqual(top + 400);
  await expect(page.locator(".line.linked")).toHaveCount(0);
});
