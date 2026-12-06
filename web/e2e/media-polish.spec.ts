import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { deflateSync } from "node:zlib";
import type { Page, Route, TestInfo } from "@playwright/test";
import { test, expect } from "./fixtures";

// Media panel, players and the walkthrough editor: uploads (including rejected and retried
// files), the before/after slider, video chapters, diagram steps and the editor's keyboard path.
//
// UNBOTTLE_MEDIA_DEMO=1 records each test and pauses after every captioned step so the
// recording is readable. The actions and assertions are the same either way.
const demo = !!process.env.UNBOTTLE_MEDIA_DEMO;
if (demo) test.use({ video: { mode: "on", size: { width: 1440, height: 900 } } });

function captions(info: TestInfo) {
  const start = Date.now();
  const steps: { at: number; text: string }[] = [];
  return {
    async step(page: Page, text: string) {
      steps.push({ at: (Date.now() - start) / 1000, text });
      if (demo) writeFileSync(info.outputPath("captions.json"), JSON.stringify(steps, null, 2));
      if (demo) await page.waitForTimeout(2500);
    },
    async hold(page: Page) {
      if (demo) await page.waitForTimeout(4500);
    },
  };
}

// A solid-colour PNG, so the comparison shows two clearly different pictures.
function png(width: number, height: number, [r, g, b]: [number, number, number]) {
  const table = Array.from({ length: 256 }, (_, n) => {
    let c = n;
    for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    return c >>> 0;
  });
  const crc = (buf: Buffer) => {
    let c = 0xffffffff;
    for (const x of buf) c = table[(c ^ x) & 0xff] ^ (c >>> 8);
    return (c ^ 0xffffffff) >>> 0;
  };
  const chunk = (type: string, data: Buffer) => {
    const len = Buffer.alloc(4);
    len.writeUInt32BE(data.length);
    const body = Buffer.concat([Buffer.from(type, "ascii"), data]);
    const sum = Buffer.alloc(4);
    sum.writeUInt32BE(crc(body));
    return Buffer.concat([len, body, sum]);
  };
  const header = Buffer.alloc(13);
  header.writeUInt32BE(width, 0);
  header.writeUInt32BE(height, 4);
  header.set([8, 2, 0, 0, 0], 8);
  const row = Buffer.concat([Buffer.from([0]), Buffer.from(Array.from({ length: width }, () => [r, g, b]).flat())]);
  const pixels = Buffer.concat(Array.from({ length: height }, () => row));
  return Buffer.concat([
    Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]),
    chunk("IHDR", header),
    chunk("IDAT", deflateSync(pixels)),
    chunk("IEND", Buffer.alloc(0)),
  ]);
}

const before = { name: "login-before.png", mimeType: "image/png", buffer: png(320, 180, [31, 42, 68]) };
const after = { name: "login-after.png", mimeType: "image/png", buffer: png(320, 180, [46, 125, 50]) };

async function openMedia(page: Page) {
  // The side panel may open on another tab; Media is always the first.
  await page.locator("aside.side .tabs").getByText(/^Media/).click();
  await expect(page.getByRole("button", { name: "New diagram", exact: true })).toBeVisible();
}

const fileInput = (page: Page) => page.locator('.media-add input[type="file"]');
const mermaidLeftovers = (page: Page) => page.locator("body > div[id^='dunbottle-']");

test("uploads several files at once and lets a rejected or failed upload be retried", async ({ app, page }, info) => {
  const c = captions(info);
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);

  await c.step(page, "Upload two images and a file whose contents aren't an image, all at once");
  await fileInput(page).setInputFiles([before, after, { name: "notes.png", mimeType: "image/png", buffer: Buffer.from("not really a png") }]);
  // Both images arrive; the rejected file says why instead of sitting at 0%.
  await expect(page.locator(".media-tab")).toHaveCount(2);
  const rejected = page.locator(".upload.failed");
  await expect(rejected).toHaveCount(1);
  await expect(rejected.getByRole("alert")).toContainText(`Upload failed: the contents of "notes.png" don't match its type image/png`);
  await expect(page.locator(".upload")).toHaveCount(1);
  await c.step(page, "The rejected file explains why; dismiss it");
  await rejected.getByRole("button", { name: "Dismiss", exact: true }).click();
  await expect(page.locator(".upload")).toHaveCount(0);

  await c.step(page, "Upload again while the connection drops once");
  let dropped = false;
  await page.route(`**/api/prs/${pr.id}/media`, (route) => {
    if (route.request().method() !== "POST" || dropped) return route.fallback();
    dropped = true;
    return route.abort("connectionreset");
  });
  await fileInput(page).setInputFiles({ name: "retry.png", mimeType: "image/png", buffer: png(64, 64, [200, 120, 40]) });
  const failed = page.locator(".upload.failed");
  await expect(failed.getByRole("alert")).toContainText("Upload failed: network error");
  await c.step(page, "Retry the same file");
  await failed.getByRole("button", { name: "Retry", exact: true }).click();
  await expect(page.locator(".upload")).toHaveCount(0);
  // The new upload is shown, not the first item in the list.
  await expect(page.locator(".media-tab.active")).toContainText("retry");
  await expect(page.getByRole("img", { name: "retry", exact: true })).toHaveJSProperty("naturalWidth", 64);
  await c.step(page, "The retried image is uploaded and selected");
  await page.reload();
  await openMedia(page);
  await expect(page.locator(".media-tab")).toHaveCount(3);
  await c.hold(page);
});

test("selects a new comparison and drives its slider by keyboard", async ({ app, page }, info) => {
  const c = captions(info);
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);
  await fileInput(page).setInputFiles([before, after]);
  await expect(page.locator(".media-tab")).toHaveCount(2);

  await c.step(page, "Build a before/after comparison from the two screenshots");
  await page.getByRole("button", { name: "Compare", exact: true }).click();
  const editor = page.locator(".compare-editor");
  await editor.getByRole("textbox", { name: "Comparison title" }).fill("Sign-in button");
  await editor.getByRole("combobox").first().selectOption({ label: "login-before" });
  await editor.getByRole("combobox").last().selectOption({ label: "login-before" });
  await expect(editor.getByText("Pick two different images.")).toBeVisible();
  await expect(editor.getByRole("button", { name: "Create comparison" })).toBeDisabled();
  await editor.getByRole("combobox").last().selectOption({ label: "login-after" });
  await editor.getByRole("button", { name: "Create comparison" }).click();
  // The comparison just created is shown, not the first image.
  await expect(page.locator(".media-tab.active")).toContainText("Sign-in button");

  await c.step(page, "Move the divider with the keyboard: Home, End, then arrows");
  const slider = page.getByRole("slider", { name: "Before / after position" });
  const afterImage = page.getByRole("img", { name: "Sign-in button (after)" });
  await slider.focus();
  await page.keyboard.press("Home");
  await expect(slider).toHaveAttribute("aria-valuenow", "0");
  await expect(slider).toHaveAttribute("aria-valuetext", "0% before, 100% after");
  await expect(afterImage).toHaveCSS("clip-path", "inset(0px 0px 0px 0%)");
  await c.step(page, "End shows the before image across the whole frame");
  await page.keyboard.press("End");
  await expect(slider).toHaveAttribute("aria-valuenow", "100");
  await page.keyboard.press("Shift+ArrowLeft");
  await page.keyboard.press("ArrowLeft");
  await expect(slider).toHaveAttribute("aria-valuenow", "88");
  await expect(afterImage).toHaveCSS("clip-path", "inset(0px 0px 0px 88%)");

  await c.step(page, "If an image can't load, the slider says so and can try again");
  const media = (await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as { title: string; beforeUrl?: string }[];
  const beforeUrl = media.find((m) => m.title === "Sign-in button")?.beforeUrl;
  expect(beforeUrl).toBeTruthy();
  await page.route(`**${beforeUrl}`, (route) => route.fulfill({ status: 503, body: "unavailable" }));
  await page.reload();
  await openMedia(page);
  await page.locator(".media-tab").filter({ hasText: "Sign-in button" }).click();
  await expect(page.locator(".media-panel").getByRole("alert")).toContainText("Couldn't load the images for this comparison.");
  await page.unroute(`**${beforeUrl}`);
  await page.locator(".media-panel").getByRole("button", { name: "Try again", exact: true }).click();
  await expect(page.getByRole("img", { name: "Sign-in button (before)" })).toHaveJSProperty("naturalWidth", 320);
  await expect(slider).toBeVisible();
  await c.hold(page);
});

test("keeps a diagram draft when saving fails, then plays and steps through it", async ({ app, page }, info) => {
  const c = captions(info);
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);

  await c.step(page, "Write a two-step diagram");
  await page.getByRole("button", { name: "New diagram", exact: true }).click();
  const editor = page.locator(".diagram-editor");
  await editor.getByRole("textbox", { name: "Diagram title" }).fill("Greeting flow");
  await editor.getByRole("textbox", { name: "Step caption" }).fill("Start with the caller.");
  await editor.getByRole("spinbutton", { name: "Seconds on this step when playing" }).fill("1");

  await c.step(page, "The first save fails: the error is shown and the draft stays");
  let failures = 0;
  await page.route(`**/api/prs/${pr.id}/diagrams`, (route) => {
    if (failures++ > 0) return route.fallback();
    return route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "diagram store unavailable" }) });
  });
  await editor.getByRole("button", { name: "Save diagram", exact: true }).click();
  await expect(editor.getByRole("alert")).toHaveText("Couldn't save the diagram: diagram store unavailable");
  await expect(editor.getByRole("textbox", { name: "Diagram title" })).toHaveValue("Greeting flow");

  await c.step(page, "Save again: the new diagram opens");
  await editor.getByRole("button", { name: "Save diagram", exact: true }).click();
  await expect(editor).toBeHidden();
  await expect(page.locator(".media-tab.active")).toContainText("Greeting flow");
  await expect(page.locator(".diagram-canvas svg")).toBeVisible();
  const saved = (await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as { kind: string }[];
  expect(saved.filter((m) => m.kind === "diagram")).toHaveLength(1);

  await c.step(page, "Play: step 1 lasts one second, then step 2 draws in");
  const caption = page.locator(".diagram-caption");
  await expect(caption).toContainText("Start with the caller.");
  await expect(page.getByRole("button", { name: "Step 1: Before" })).toHaveAttribute("aria-current", "step");
  await page.getByRole("button", { name: "Play", exact: true }).click();
  await expect(caption).toContainText("Reads now check the cache first");
  await expect(page.getByRole("button", { name: "Step 2: Add a cache" })).toHaveAttribute("aria-current", "step");
  await expect(page.getByRole("button", { name: "Replay from the start" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Next step" })).toBeDisabled();
  await c.step(page, "Step back with the keyboard");
  await page.getByRole("button", { name: "Previous step" }).focus();
  await page.keyboard.press("Enter");
  await expect(caption).toContainText("Start with the caller.");

  await c.step(page, "Break step 2's Mermaid source and preview it");
  await page.locator(".media-meta").getByRole("button", { name: "Edit", exact: true }).click();
  const edit = page.locator(".diagram-editor");
  await edit.getByRole("button", { name: "2. Add a cache" }).click();
  await edit.getByRole("textbox", { name: "Mermaid source for this step" }).fill("flowchart LR\n  Client --> API -->\n  ((( broken");
  await edit.getByRole("button", { name: "Preview", exact: true }).click();
  await expect(edit.locator(".diagram-canvas svg")).toBeVisible();
  await edit.getByRole("button", { name: "Next step" }).click();
  // The broken step reports the parse error instead of showing step 1's picture.
  await expect(edit.getByRole("alert")).toContainText("Step 2 can't be drawn.");
  await expect(edit.getByRole("alert")).toContainText("Parse error on line 3");
  await expect(edit.locator(".diagram-canvas")).toBeHidden();
  await expect(mermaidLeftovers(page)).toHaveCount(0);
  await c.step(page, "Go back a step: the valid diagram draws again");
  await edit.getByRole("button", { name: "Previous step" }).click();
  await expect(edit.locator(".diagram-canvas svg")).toBeVisible();
  await expect(edit.getByRole("alert")).toHaveCount(0);
  await edit.getByRole("button", { name: "Cancel", exact: true }).click();
  await c.hold(page);
});

test("edits video chapters, survives a failed save and seeks from the keyboard", async ({ app, page }, info) => {
  let ffmpeg = true;
  try {
    execFileSync("ffmpeg", ["-version"], { stdio: "ignore" });
  } catch {
    ffmpeg = false;
  }
  test.skip(!ffmpeg, "ffmpeg is needed to make and process the test video");
  const c = captions(info);
  const video = info.outputPath("walkthrough.mp4");
  execFileSync("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=s=640x360:d=8:r=24",
    "-c:v", "libx264", "-pix_fmt", "yuv420p", video]);
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);

  await c.step(page, "Upload a walkthrough video; it is processed on the server");
  await fileInput(page).setInputFiles(video);
  await expect(page.locator(".media-tab.active")).toContainText("walkthrough");
  await expect(page.locator(".video video")).toBeVisible({ timeout: 30_000 });

  await c.step(page, "Add two chapters and place the second at 4 seconds");
  await page.getByRole("button", { name: "Edit chapters", exact: true }).click();
  const editor = page.locator(".chapter-editor");
  await editor.getByRole("button", { name: "+ Add chapter here" }).click();
  await editor.getByRole("button", { name: "+ Add chapter here" }).click();
  await editor.getByRole("textbox", { name: "Chapter 1 title" }).fill("The greeting");
  await editor.getByRole("textbox", { name: "Chapter 2 title" }).fill("The test");
  await editor.getByRole("spinbutton", { name: "Chapter 2 start (seconds)" }).fill("4");

  await c.step(page, "The first save fails; the chapters stay in the editor");
  let failures = 0;
  await page.route("**/api/media/*/chapters", (route) => {
    if (failures++ > 0) return route.fallback();
    return route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "chapters store unavailable" }) });
  });
  await editor.getByRole("button", { name: "Save chapters" }).click();
  await expect(editor.getByRole("alert")).toHaveText("Couldn't save the chapters: chapters store unavailable");
  await expect(editor.getByRole("textbox", { name: "Chapter 2 title" })).toHaveValue("The test");
  await expect(editor.getByRole("button", { name: "Save chapters" })).toBeEnabled();

  await c.step(page, "Save again");
  await editor.getByRole("button", { name: "Save chapters" }).click();
  await expect(editor).toBeHidden();
  const chapters = page.getByRole("list", { name: "Chapters" });
  await expect(chapters.getByRole("button")).toHaveText([/0:00\s+The greeting/, /0:04\s+The test/]);

  await c.step(page, "Tab to the second chapter and press Enter to jump there");
  await chapters.getByRole("button").first().focus();
  await page.keyboard.press("Tab");
  await expect(chapters.getByRole("button").last()).toBeFocused();
  await page.keyboard.press("Enter");
  await expect.poll(() => page.locator(".video video").evaluate((v: HTMLVideoElement) => v.currentTime)).toBeGreaterThanOrEqual(4);
  await expect(chapters.getByRole("button").last()).toHaveAttribute("aria-current", "true");
  await page.locator(".video video").evaluate((v: HTMLVideoElement) => v.pause());
  await page.reload();
  await openMedia(page);
  await expect(page.getByRole("list", { name: "Chapters" }).getByRole("button")).toHaveCount(2);
  await c.hold(page);
});

test("moves files between walkthrough sections by menu and by dragging", async ({ app, page }, info) => {
  const c = captions(info);
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");

  await c.step(page, "Edit the walkthrough and add a section");
  await page.getByRole("navigation", { name: "Walkthrough" }).getByRole("button", { name: "Edit", exact: true }).click();
  const editor = page.locator(".wt-editor");
  const sections = editor.locator(".wt-section:not(.unassigned)");
  const count = await sections.count();
  await editor.getByRole("button", { name: "+ Section", exact: true }).click();
  // The new section's title is ready for typing.
  const title = editor.getByRole("textbox", { name: `Section ${count + 1} title` });
  await expect(title).toBeFocused();
  await title.fill("Read the test first");
  await expect(editor.getByRole("button", { name: "Move section 1 up" })).toBeDisabled();
  await expect(editor.getByRole("button", { name: `Move section ${count + 1} down` })).toBeDisabled();

  await c.step(page, "Move the test file with its menu (no dragging needed)");
  await editor.getByRole("combobox", { name: /^Move greeting_test\.go / }).selectOption({ label: `${count + 1}. Read the test first` });
  const added = editor.getByRole("group", { name: `Section ${count + 1}: Read the test first` });
  await expect(added.locator(".wt-file")).toHaveCount(1);
  await expect(added).toContainText("greeting_test.go");

  await c.step(page, "Move it to the top of the walkthrough with the keyboard");
  for (let i = count + 1; i > 1; i--) {
    await editor.getByRole("button", { name: `Move section ${i} up` }).focus();
    await page.keyboard.press("Enter");
  }
  await expect(editor.getByRole("textbox", { name: "Section 1 title" })).toHaveValue("Read the test first");

  await c.step(page, "Drag the other file into the same section");
  const other = editor.locator(".wt-file").filter({ hasText: "greeting.go" }).filter({ hasNotText: "greeting_test.go" });
  await other.dragTo(editor.getByRole("group", { name: "Section 1: Read the test first" }));
  await expect(editor.getByRole("group", { name: "Section 1: Read the test first" }).locator(".wt-file")).toHaveCount(2);

  await c.step(page, "The first save fails and the draft stays open; save again");
  let failures = 0;
  await page.route(`**/api/prs/${pr.id}/walkthrough`, (route) => {
    if (route.request().method() !== "PUT" || failures++ > 0) return route.fallback();
    return route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "walkthrough store unavailable" }) });
  });
  await editor.getByRole("button", { name: "Save walkthrough", exact: true }).click();
  await expect.poll(() => failures).toBe(1);
  await expect(editor.getByRole("button", { name: "Save walkthrough", exact: true })).toBeEnabled();
  await expect(editor.getByRole("textbox", { name: "Section 1 title" })).toHaveValue("Read the test first");
  await editor.getByRole("button", { name: "Save walkthrough", exact: true }).click();
  await expect(editor).toBeHidden();

  const saved = (await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`)) as { sections: { title: string; hunks: { file: string }[] }[] };
  expect(saved.sections[0].title).toBe("Read the test first");
  expect(saved.sections[0].hunks.map((h) => h.file).sort()).toEqual(["greeting.go", "greeting_test.go"]);
  await expect(page.getByRole("navigation", { name: "Walkthrough" })).toContainText("Read the test first");
  await c.hold(page);
});

test("media panel works in the phone drawer", async ({ app, page }, info) => {
  const c = captions(info);
  await page.setViewportSize({ width: 390, height: 844 });
  await app.signIn(page);
  const pr = await app.createPR(page);
  await app.api(page, "POST", `/api/prs/${pr.id}/diagrams`, {
    title: "Greeting flow",
    steps: [
      { title: "Before", source: "flowchart LR\n  Client --> API" },
      { title: "After", caption: "The API now greets by name", source: "flowchart LR\n  Client --> API\n  API --> Greeter" },
    ],
  });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");

  await c.step(page, "Open the side panel on a phone-sized screen");
  await page.keyboard.press("s");
  await openMedia(page);
  const panel = page.locator(".media-panel");
  await expect(page.locator(".diagram-canvas svg")).toBeVisible();
  // Nothing in the panel is wider than the drawer.
  expect(await panel.evaluate((el) => el.scrollWidth <= el.clientWidth + 1)).toBe(true);
  const box = await page.getByRole("button", { name: "Next step" }).boundingBox();
  expect(box && box.x + box.width).toBeLessThanOrEqual(390);

  await c.step(page, "Step forward by tapping Next step");
  await page.getByRole("button", { name: "Next step" }).click();
  await expect(page.locator(".diagram-caption")).toContainText("The API now greets by name");
  await expect(mermaidLeftovers(page)).toHaveCount(0);
  await c.hold(page);
});

test("a diagram step links only to code drawn on screen at the click, and says what to do when there is none", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await app.api(page, "PATCH", `/api/prs/${pr.id}`, { body: Array.from({ length: 60 }, (_, i) => `Reason ${i + 1} for the change.`).join("\n\n") });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);
  await page.getByRole("button", { name: "New diagram", exact: true }).click();
  const editor = page.locator(".diagram-editor");
  await editor.getByRole("textbox", { name: "Diagram title" }).fill("Greeting flow");
  const link = editor.getByRole("button", { name: "Link to code on screen" });
  const section = editor.getByRole("combobox", { name: "Section for this step" });
  const hint = editor.getByText("No code on screen: scroll the diff to the code you want to link.");
  await expect(page.locator(".diff-scroll .file-row").first()).toBeInViewport();
  await expect(link).toBeEnabled();
  await expect(hint).toHaveCount(0);

  const atClick = await page.evaluate(async () => {
    const button = (name: string) => [...document.querySelectorAll("button")].find((b) => b.textContent?.trim() === name)!;
    button("Show full description").click();
    await new Promise((r) => setTimeout(r, 0));
    const expanded = !!button("Collapse description");
    const linkEnabled = !button("Link to code on screen").disabled;
    button("Link to code on screen").click();
    return { expanded, linkEnabled };
  });
  expect(atClick).toEqual({ expanded: true, linkEnabled: true });
  await expect(page.locator(".diff-scroll .file-row").first()).not.toBeInViewport();
  await expect(section).toHaveValue("");
  await expect(hint).toBeVisible();
  await expect(link).toBeDisabled();
  await expect(link).toHaveAccessibleDescription("No code on screen: scroll the diff to the code you want to link.");

  const firstSection = page.locator(".section-row").first();
  const scroller = page.locator(".diff-scroll");
  await firstSection.scrollIntoViewIfNeeded();
  await scroller.evaluate((e, row) => e.scrollBy(0, row!.getBoundingClientRect().top - e.getBoundingClientRect().bottom + 20), await firstSection.elementHandle());
  await expect(firstSection).toBeInViewport();
  await expect(page.locator(".diff-scroll .file-row").first()).not.toBeInViewport();
  await expect(link).toBeDisabled();

  await scroller.evaluate((e, row) => e.scrollBy(0, row!.getBoundingClientRect().top - e.getBoundingClientRect().top), await firstSection.elementHandle());
  await expect(link).toBeEnabled();
  await expect(hint).toHaveCount(0);
  await link.click();
  await expect(section).toHaveValue("auto:core");
  await expect(editor.getByText("greeting.go", { exact: true })).toBeVisible();
  await editor.getByRole("button", { name: "Save diagram", exact: true }).click();
  await expect(editor).toBeHidden();
  const media = (await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as { title: string; diagram?: { steps: { sectionKey?: string; filePath?: string }[] } }[];
  expect(media.find((m) => m.title === "Greeting flow")?.diagram?.steps[0]).toMatchObject({ sectionKey: "auto:core", filePath: "greeting.go" });

  app.git("checkout", "-q", "feature/greeting");
  app.git("-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "Empty push");
  await page.getByRole("button", { name: "Refresh" }).click();
  const compare = page.getByRole("combobox", { name: "Compare against an earlier push" });
  await expect(compare.locator("option")).toHaveCount(2);
  await compare.selectOption({ index: 1 });
  await expect(page.locator(".diff-pane")).toContainText("No changes in this range.");
  await openMedia(page);
  await page.getByRole("button", { name: "New diagram", exact: true }).click();
  await expect(editor.getByRole("button", { name: "Link to code on screen" })).toBeDisabled();
  await expect(editor.getByText("No code on screen: scroll the diff to the code you want to link.")).toBeVisible();
});

test("Link to code on screen ignores comment threads and code that only grazes the edge of the diff", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const longComment = Array.from({ length: 80 }, (_, i) => `Line ${i + 1} of a long review comment.`).join("\n\n");
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: longComment, filePath: "greeting.go", line: 4, side: "RIGHT" });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-scroll .thread")).toContainText("Line 80 of a long review comment.");
  await openMedia(page);
  await page.getByRole("button", { name: "New diagram", exact: true }).click();
  const editor = page.locator(".diagram-editor");
  const link = editor.getByRole("button", { name: "Link to code on screen" });
  const scroller = page.locator(".diff-scroll");
  const thread = page.locator(".diff-scroll .vrow").filter({ has: page.locator(".thread") });

  await scroller.evaluate((e, row) => e.scrollBy(0, row!.getBoundingClientRect().top - e.getBoundingClientRect().top + 200), await thread.elementHandle());
  const codeInView = await scroller.evaluate((e) => {
    const view = e.getBoundingClientRect();
    return [...e.querySelectorAll(".vrow")].some((r) => {
      const b = r.getBoundingClientRect();
      return !r.querySelector(".thread") && b.bottom > view.top + 34 && b.top < view.bottom;
    });
  });
  expect(codeInView).toBe(false);
  await expect(link).toBeDisabled();
  await expect(editor.getByText("No code on screen: scroll the diff to the code you want to link.")).toBeVisible();

  const tests = page.locator(".section-row").filter({ hasText: "Tests" });
  await tests.scrollIntoViewIfNeeded();
  const testsRow = await tests.elementHandle();
  await scroller.evaluate((e, row) => e.scrollBy(0, row!.getBoundingClientRect().top - e.getBoundingClientRect().top - 1), testsRow);
  await expect.poll(() => scroller.evaluate((e, row) => Math.round(row!.getBoundingClientRect().top - e.getBoundingClientRect().top), testsRow)).toBe(1);
  await expect(link).toBeEnabled();
  await link.click();
  await expect(editor.getByRole("combobox", { name: "Section for this step" })).toHaveValue("auto:tests");
  await expect(editor.getByText("greeting_test.go", { exact: true })).toBeVisible();
});

type Anchor = { sectionKey?: string; filePath?: string; line?: number };
const anchorOf = ({ sectionKey, filePath, line }: Anchor) => ({ sectionKey, filePath, line });

test("relinking a diagram step or a chapter, or choosing its section, replaces the whole code link", async ({ app, page }, info) => {
  const video = info.outputPath("walkthrough.mp4");
  execFileSync("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=s=640x360:d=4:r=24", "-c:v", "libx264", "-pix_fmt", "yuv420p", video]);
  await app.signIn(page);
  const pr = await app.createPR(page);
  const oldLink = { sectionKey: "auto:tests", filePath: "greeting_test.go", line: 7 };
  await app.api(page, "POST", `/api/prs/${pr.id}/diagrams`, { title: "Greeting flow", steps: [{ title: "The test", source: "graph TD\n  A-->B", ...oldLink }] });
  type MediaItem = { id: number; title: string; diagram?: { steps: Anchor[] }; chapters: Anchor[] };
  const media = async () => (await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as MediaItem[];
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-scroll .file-row").first()).toBeInViewport();
  await openMedia(page);

  await page.locator(".media-tab").filter({ hasText: "Greeting flow" }).click();
  await page.locator("aside.side").getByRole("button", { name: "Edit", exact: true }).click();
  const diagram = page.locator(".diagram-editor");
  await diagram.getByRole("button", { name: "Link to code on screen" }).click();
  await diagram.getByRole("button", { name: "Save diagram", exact: true }).click();
  await expect(diagram).toBeHidden();
  expect(anchorOf((await media()).find((m) => m.title === "Greeting flow")!.diagram!.steps[0])).toEqual({ sectionKey: "auto:core", filePath: "greeting.go", line: undefined });

  await page.locator("aside.side").getByRole("button", { name: "Edit", exact: true }).click();
  await diagram.getByRole("combobox", { name: "Section for this step" }).selectOption("auto:tests");
  await diagram.getByRole("button", { name: "Save diagram", exact: true }).click();
  await expect(diagram).toBeHidden();
  expect(anchorOf((await media()).find((m) => m.title === "Greeting flow")!.diagram!.steps[0])).toEqual({ sectionKey: "auto:tests", filePath: undefined, line: undefined });

  await fileInput(page).setInputFiles(video);
  await expect(page.locator(".video video")).toBeVisible({ timeout: 30_000 });
  const clip = (await media()).find((m) => m.title === "walkthrough")!;
  await app.api(page, "PUT", `/api/media/${clip.id}/chapters`, [
    { startSec: 0, title: "Relinked", ...oldLink },
    { startSec: 2, title: "Moved to a section", ...oldLink },
  ]);
  await page.reload();
  await expect(page.locator(".diff-scroll .file-row").first()).toBeInViewport();
  await openMedia(page);
  await page.locator(".media-tab").filter({ hasText: "walkthrough" }).click();
  await page.getByRole("button", { name: "Edit chapters", exact: true }).click();
  const chapters = page.locator(".chapter-editor");
  await chapters.getByRole("button", { name: "Link chapter 1 to the code on screen" }).click();
  await chapters.getByRole("combobox", { name: "Chapter 2 section" }).selectOption("auto:core");
  await chapters.getByRole("button", { name: "Save chapters" }).click();
  await expect(chapters).toBeHidden();
  const saved = (await media()).find((m) => m.id === clip.id)!.chapters.map(anchorOf);
  expect(saved).toEqual([
    { sectionKey: "auto:core", filePath: "greeting.go", line: undefined },
    { sectionKey: "auto:core", filePath: undefined, line: undefined },
  ]);
});

test("an author places a comparison in the Overview, reviewers use it inline on desktop and phone, and it never loads where nothing is placed", async ({ app, page, browser }, info) => {
  const c = captions(info);
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);
  await fileInput(page).setInputFiles([before, after]);
  await expect(page.locator(".media-tab")).toHaveCount(2);
  await page.getByRole("button", { name: "Compare", exact: true }).click();
  const editor = page.locator(".compare-editor");
  await editor.getByRole("textbox", { name: "Comparison title" }).fill("Sign-in button");
  await editor.getByRole("combobox").first().selectOption({ label: "login-before" });
  await editor.getByRole("combobox").last().selectOption({ label: "login-after" });
  await editor.getByRole("button", { name: "Create comparison" }).click();
  await expect(page.locator(".media-tab.active")).toContainText("Sign-in button");
  const comparison = ((await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as { id: number; title: string }[]).find((m) => m.title === "Sign-in button")!;
  await app.api(page, "PUT", `/api/media/${comparison.id}/chapters`, [{ startSec: 0, title: "The test", filePath: "greeting_test.go", line: 6 }]);

  const overview = page.getByRole("region", { name: "Overview" });
  const figure = overview.getByRole("figure", { name: "Sign-in button" });
  await expect(overview).toContainText("Review the greeting and its test.");
  await expect(figure).toHaveCount(0);

  await c.step(page, "Nothing is placed yet: opening the PR fetches none of the comparison's images");
  await page.getByRole("button", { name: "Hide panel" }).click();
  const mediaFiles: string[] = [];
  page.on("request", (r) => {
    if (new URL(r.url()).pathname.startsWith("/media/")) mediaFiles.push(new URL(r.url()).pathname);
  });
  await page.reload();
  await expect(page.locator(".diff-pane .line.add").first()).toBeInViewport();
  await expect(overview.locator(".overview-evidence")).toHaveCount(0);
  expect(mediaFiles.filter((p) => p.startsWith(`/media/${comparison.id}/`))).toEqual([]);

  await c.step(page, "The author places the comparison in the Overview from the media panel, even when the list can't be read again");
  await page.getByRole("button", { name: /^Panel/ }).click();
  await openMedia(page);
  await page.locator(".media-tab").filter({ hasText: "Sign-in button" }).click();
  const placeToggle = page.locator(".media-panel").getByRole("button", { name: "Show in Overview", exact: true });
  await page.route(`**/api/prs/${pr.id}/media`, (route) => route.fulfill({ status: 500, contentType: "application/json", body: '{"error":"database busy"}' }));
  await placeToggle.click();
  await expect(page.locator(".media-panel").getByRole("button", { name: "Remove from Overview", exact: true })).toBeFocused();
  await expect(figure).toBeVisible();
  await page.unroute(`**/api/prs/${pr.id}/media`);
  await expect(overview.getByRole("button", { name: "Remove from Overview", exact: true })).toHaveAccessibleDescription("Sign-in button");

  await c.step(page, "Placed evidence leaves the first changed line on screen and loads its two images");
  await page.getByRole("button", { name: "Hide panel" }).click();
  mediaFiles.length = 0;
  await page.reload();
  await expect(figure.getByRole("img", { name: "Sign-in button (before)" })).toHaveJSProperty("naturalWidth", 320);
  await expect(page.locator(".diff-pane .line.add").first()).toBeInViewport();
  expect(mediaFiles.filter((p) => p.startsWith(`/media/${comparison.id}/`)).sort()).toEqual([`/media/${comparison.id}/before`, `/media/${comparison.id}/file`]);

  await c.step(page, "A long description stays clamped above it, and Enlarge widens the comparison to the column");
  await app.api(page, "PATCH", `/api/prs/${pr.id}`, { body: Array.from({ length: 60 }, (_, i) => `Reason ${i + 1} for the change.`).join("\n\n") });
  await expect(overview.getByRole("button", { name: "Show full description" })).toBeVisible();
  await expect(figure).toBeInViewport();
  const compact = (await figure.getByRole("img", { name: "Sign-in button (before)" }).boundingBox())!;
  await figure.getByRole("button", { name: "Enlarge", exact: true }).click();
  await expect(figure.getByRole("button", { name: "Reduce", exact: true })).toBeFocused();
  const enlarged = (await figure.getByRole("img", { name: "Sign-in button (before)" }).boundingBox())!;
  expect(enlarged.width).toBeGreaterThan(compact.width * 1.5);
  await figure.getByRole("button", { name: "Reduce", exact: true }).click();

  await c.step(page, "A reviewer drives the slider inline, without code links or removal");
  expect((await fetch(`${app.github}/_fake/permission?repo=fixture/project&login=reviewer&perm=pull`, { method: "POST" })).ok).toBe(true);
  const reviewerContext = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const reviewer = await reviewerContext.newPage();
  await app.signIn(reviewer, "reviewer");
  await reviewer.goto(`${app.url}/prs/${pr.id}`);
  const seen = reviewer.getByRole("region", { name: "Overview" }).getByRole("figure", { name: "Sign-in button" });
  const slider = seen.getByRole("slider", { name: "Before / after position" });
  await slider.focus();
  await reviewer.keyboard.press("Home");
  await expect(slider).toHaveAttribute("aria-valuenow", "0");
  await expect(seen.getByRole("img", { name: "Sign-in button (after)" })).toHaveCSS("clip-path", "inset(0px 0px 0px 0%)");
  await expect(seen.getByRole("button")).toHaveText(["Enlarge"]);
  await reviewer.locator("aside.side .tabs").getByText(/^Media/).click();
  await reviewer.locator(".media-tab").filter({ hasText: "Sign-in button" }).click();
  await expect(reviewer.locator(".media-panel").getByRole("button", { name: /Overview/ })).toHaveCount(0);
  expect(await app.api(reviewer, "PUT", `/api/media/${comparison.id}/placement`, { place: "overview" }).catch((e: Error) => e.message)).toContain("403");
  await reviewerContext.close();

  await c.step(page, "After a push changes the code it points at, Refresh rechecks it, says when it couldn't, and shows the warning inline");
  const pushTestChange = (log: string) => {
    app.git("checkout", "-q", "feature/greeting");
    writeFileSync(`${app.git("rev-parse", "--show-toplevel")}/greeting_test.go`, `package greeting\n\nimport "testing"\n\nfunc TestMessage(t *testing.T) {\n\tt.Log("${log}")\n\tif Message() == "" { t.Fatal("empty greeting") }\n}\n`);
    app.git("-c", "commit.gpgsign=false", "commit", "-qam", `Log ${log} in the test`);
  };
  const evidenceCheck = overview.locator(".overview-evidence").getByRole("status");
  const hold = () => {
    let release = () => {};
    const held = new Promise<void>((resolve) => (release = resolve));
    return { held, release };
  };
  const prRead = hold();
  const firstList = hold();
  const recheck = hold();
  const listRead = [hold(), hold()];
  let listReads = 0;
  await page.route(
    `**/api/prs/${pr.id}`,
    async (route) => {
      await prRead.held;
      await route.continue();
    },
    { times: 1 },
  );
  await page.route(
    `**/api/prs/${pr.id}/media`,
    async (route) => {
      const n = listReads++;
      const response = await route.fetch();
      listRead[n].release();
      await (n === 0 ? firstList : recheck).held;
      await route.fulfill({ response });
    },
    { times: 2 },
  );
  await page.reload();
  await listRead[0].held;
  pushTestChange("on load");
  await app.api(page, "POST", `/api/prs/${pr.id}/refresh`);
  prRead.release();
  await expect(page.locator(".diff-pane .line.add").first()).toBeVisible();
  firstList.release();
  await listRead[1].held;
  await expect(overview.locator(".overview-evidence")).toHaveCount(0);
  recheck.release();
  await expect(figure).toContainText("Changed since attached: greeting_test.go");
  await expect(evidenceCheck).toHaveCount(0);
  await app.api(page, "PATCH", `/api/media/${comparison.id}`, { rebase: true });
  await page.reload();
  await expect(figure).toBeVisible();
  await expect(figure).not.toContainText("Changed since attached");

  const headShown = (sha: string) => expect(page.getByText(`head ${sha.slice(0, 7)}`)).toBeVisible();
  const replacedRead = hold();
  const replacedFetched = hold();
  await page.route(
    `**/api/prs/${pr.id}/media`,
    async (route) => {
      const response = await route.fetch();
      replacedFetched.release();
      await replacedRead.held;
      await route.fulfill({ response }).catch(() => {});
    },
    { times: 1 },
  );
  pushTestChange("moving");
  const moving = app.git("rev-parse", "HEAD");
  await page.getByRole("button", { name: "Refresh" }).click();
  await headShown(moving);
  await replacedFetched.held;
  const prReads = hold();
  const holdPRReads = async (route: Route) => {
    await prReads.held;
    await route.continue().catch(() => {});
  };
  await page.route(`**/api/prs/${pr.id}`, holdPRReads);
  pushTestChange("on load");
  const back = app.git("rev-parse", "HEAD");
  await app.api(page, "POST", `/api/prs/${pr.id}/refresh`);
  const anImage = ((await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as { id: number; kind: string }[]).find((m) => m.kind === "image")!;
  await app.api(page, "PATCH", `/api/media/${anImage.id}`, { title: "login-before, renamed" });
  await expect(evidenceCheck).toHaveText("Couldn't check for code changes since the latest push. Refresh to try again.", { timeout: 15_000 });
  replacedRead.release();
  await page.getByRole("button", { name: /^Panel/ }).click();
  await page.getByRole("button", { name: "Hide panel" }).click();
  await expect(evidenceCheck).toHaveText("Couldn't check for code changes since the latest push. Refresh to try again.");
  await headShown(moving);
  prReads.release();
  await page.unroute(`**/api/prs/${pr.id}`, holdPRReads);
  await headShown(back);
  await expect(evidenceCheck).toHaveCount(0);
  await expect(figure).not.toContainText("Changed since attached");

  let releaseList = () => {};
  const listHeld = new Promise<void>((resolve) => (releaseList = resolve));
  await page.route(
    `**/api/prs/${pr.id}/media`,
    async (route) => {
      const response = await route.fetch();
      await listHeld;
      await route.fulfill({ response });
    },
    { times: 1 },
  );
  await page.reload();
  await expect(page.locator(".diff-pane .line.add").first()).toBeVisible();
  pushTestChange("checking");
  const refreshed = page.waitForResponse((r) => new URL(r.url()).pathname === `/api/prs/${pr.id}` && r.request().method() === "GET");
  await page.getByRole("button", { name: "Refresh" }).click();
  await refreshed;
  releaseList();
  await expect(figure).toContainText("Changed since attached: greeting_test.go");
  await expect(evidenceCheck).toHaveCount(0);
  pushTestChange("again");
  await page.route(`**/api/prs/${pr.id}/media`, (route) => route.fulfill({ status: 500, contentType: "application/json", body: '{"error":"database busy"}' }));
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(evidenceCheck).toHaveText("Couldn't check for code changes since the latest push. Refresh to try again.", { timeout: 15_000 });
  await page.unroute(`**/api/prs/${pr.id}/media`);
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(evidenceCheck).toHaveCount(0);

  await c.step(page, "Placed comparisons share one row on desktop, and the first changed line stays on screen");
  const images = ((await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as { id: number; kind: string }[]).filter((m) => m.kind === "image");
  const more: { id: number }[] = [];
  for (const title of ["Header contrast", "Footer spacing"]) {
    const added = (await app.api(page, "POST", `/api/prs/${pr.id}/compare`, { before: images[0].id, after: images[1].id, title })) as { id: number };
    await app.api(page, "PUT", `/api/media/${added.id}/chapters`, [{ startSec: 0, title: "The test", filePath: "greeting_test.go", line: 6 }]);
    await app.api(page, "PUT", `/api/media/${added.id}/placement`, { place: "overview" });
    more.push(added);
  }
  await app.api(page, "PATCH", `/api/prs/${pr.id}`, {
    body: "The sign-in button said Continue in a low-contrast grey, so people missed it.\n\nThis renames it to **Sign in**, uses the accent colour and says how long the session lasts.\n\nThe test now checks the label, so a later rename can't bring the grey button back unnoticed.",
  });
  pushTestChange("once more");
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(overview.locator(".evidence-warning")).toHaveCount(3);
  await expect(evidenceCheck).toHaveCount(0);
  await page.reload();
  await expect(overview.getByRole("figure", { name: "Footer spacing" }).getByRole("img", { name: "Footer spacing (after)" })).toHaveJSProperty("complete", true);
  await expect(page.locator(".diff-pane .line.add").first()).toBeInViewport({ ratio: 1 });
  const showEvidence = (count: string) => overview.getByRole("button", { name: `${count}, changed since attached` });
  await expect(showEvidence("3 comparisons")).toBeHidden();

  await c.step(page, "Narrowed to a phone, the comparisons fold behind one control and the first changed line stays on screen");
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(showEvidence("3 comparisons")).toHaveAttribute("aria-expanded", "false");
  await expect(overview.getByRole("figure")).toHaveCount(0);
  await expect(page.locator(".diff-pane .line.add").first()).toBeInViewport({ ratio: 1 });
  await page.setViewportSize({ width: 1440, height: 900 });
  await expect(overview.getByRole("figure")).toHaveCount(3);
  await expect(showEvidence("3 comparisons")).toBeHidden();

  await c.step(page, "On a phone the comparisons start folded and load nothing until a reviewer opens them by touch or keyboard");
  const phoneContext = await browser.newContext({ viewport: { width: 390, height: 844 }, screen: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
  const phone = await phoneContext.newPage();
  const placedFiles = [comparison, ...more].flatMap((m) => [`/media/${m.id}/before`, `/media/${m.id}/file`]);
  const phoneFiles: string[] = [];
  phone.on("request", (r) => {
    const path = new URL(r.url()).pathname;
    if (placedFiles.includes(path)) phoneFiles.push(path);
  });
  await app.signIn(phone);
  await phone.goto(`${app.url}/prs/${pr.id}`);
  const phoneOverview = phone.getByRole("region", { name: "Overview" });
  const phoneToggle = (count: string) => phoneOverview.getByRole("button", { name: `${count}, changed since attached` });
  const firstLine = phone.locator(".diff-pane .line.add").first();
  await expect(phoneToggle("3 comparisons")).toHaveAttribute("aria-expanded", "false");
  await expect(firstLine).toBeInViewport({ ratio: 1 });
  await expect(phoneOverview.getByRole("figure")).toHaveCount(0);
  const foldedTop = { tall: (await firstLine.boundingBox())!.y, short: 0 };
  await phone.setViewportSize({ width: 375, height: 667 });
  await expect(phoneToggle("3 comparisons")).toBeVisible();
  foldedTop.short = (await firstLine.boundingBox())!.y;
  expect(phoneFiles).toEqual([]);
  await phone.setViewportSize({ width: 390, height: 844 });

  await phoneToggle("3 comparisons").tap();
  await expect(phoneToggle("3 comparisons")).toHaveAttribute("aria-expanded", "true");
  const onPhone = phoneOverview.getByRole("figure", { name: "Sign-in button" });
  await expect(onPhone.getByRole("img", { name: "Sign-in button (after)" })).toHaveJSProperty("complete", true);
  await expect(phoneOverview.locator(".evidence-warning")).toHaveCount(3);
  expect(phoneFiles).toContain(`/media/${comparison.id}/before`);
  expect(phoneFiles).toContain(`/media/${comparison.id}/file`);
  const phoneSlider = onPhone.getByRole("slider", { name: "Before / after position" });
  const sliderBox = (await onPhone.locator(".compare-box").boundingBox())!;
  await phone.touchscreen.tap(sliderBox.x + sliderBox.width / 4, sliderBox.y + sliderBox.height / 2);
  expect(Math.abs(Number(await phoneSlider.getAttribute("aria-valuenow")) - 25)).toBeLessThanOrEqual(2);
  await expect(onPhone.getByRole("button", { name: "Remove from Overview" })).toBeInViewport({ ratio: 1 });
  await expect(phoneOverview.getByRole("figure", { name: "Header contrast" })).toBeInViewport();
  expect(await phoneOverview.locator(".evidence-row").evaluate((row) => row.scrollWidth > row.clientWidth)).toBe(true);
  expect(await phone.evaluate(() => document.documentElement.scrollWidth)).toBe(390);

  await phoneToggle("3 comparisons").focus();
  await phone.keyboard.press("Enter");
  await expect(phoneToggle("3 comparisons")).toHaveAttribute("aria-expanded", "false");
  await expect(phoneToggle("3 comparisons")).toBeFocused();
  await expect(phoneOverview.getByRole("figure")).toHaveCount(0);
  await phone.keyboard.press("Enter");
  for (let tabs = 0; tabs < 8 && !(await phoneSlider.evaluate((el) => el === document.activeElement)); tabs++) await phone.keyboard.press("Tab");
  await expect(phoneSlider).toBeFocused();
  await phone.keyboard.press("End");
  await expect(phoneSlider).toHaveAttribute("aria-valuenow", "100");
  await phoneToggle("3 comparisons").focus();
  await phone.keyboard.press("Enter");
  await phone.setViewportSize({ width: 844, height: 390 });
  await expect(phoneOverview.getByRole("figure")).toHaveCount(3);
  await expect(phoneToggle("3 comparisons")).toBeHidden();
  await phone.setViewportSize({ width: 390, height: 844 });
  await expect(phoneOverview.getByRole("figure")).toHaveCount(0);
  await phoneToggle("3 comparisons").tap();

  await c.step(page, "Removing one comparison on the phone returns focus to the control, which counts what is left, scrolled back into view");
  const removeFooter = phoneOverview.getByRole("figure", { name: "Footer spacing" }).getByRole("button", { name: "Remove from Overview", exact: true });
  await removeFooter.evaluate((el) => el.scrollIntoView({ block: "start" }));
  await expect(phoneToggle("3 comparisons")).not.toBeInViewport();
  await removeFooter.tap();
  await expect(phoneToggle("2 comparisons")).toBeFocused();
  await expect(phoneToggle("2 comparisons")).toBeInViewport({ ratio: 1, timeout: 2000 });
  await expect(phoneToggle("2 comparisons")).toHaveAttribute("aria-expanded", "true");
  await expect(phoneOverview.getByRole("figure")).toHaveCount(2);
  for (const added of more) await app.api(page, "DELETE", `/api/media/${added.id}/placement`);
  await page.reload();
  await expect(overview.getByRole("figure")).toHaveCount(1);

  await c.step(page, "A failed removal keeps the evidence and keyboard focus on the control to retry");
  await page.route(`**/api/media/${comparison.id}/placement`, async (route) => {
    await new Promise((resolve) => setTimeout(resolve, 400));
    await route.fulfill({ status: 500, contentType: "application/json", body: '{"error":"storage unavailable"}' });
  });
  const removeButton = figure.getByRole("button", { name: /^(Remove from Overview|Removing…)$/ });
  await removeButton.focus();
  await page.keyboard.press("Enter");
  await expect(overview.getByRole("alert")).toContainText("Couldn't remove it from the Overview");
  await expect(figure).toBeVisible();
  await expect(removeButton).toBeFocused();
  await page.unroute(`**/api/media/${comparison.id}/placement`);

  await c.step(page, "The author removes it from the Overview, even when the list can't be read again, and the media library keeps it");
  await page.route(`**/api/prs/${pr.id}/media`, (route) => route.fulfill({ status: 500, contentType: "application/json", body: '{"error":"database busy"}' }));
  await figure.getByRole("button", { name: "Remove from Overview", exact: true }).click();
  await expect(figure).toHaveCount(0);
  await expect(overview.getByRole("heading", { name: "Overview" })).toBeFocused();
  await page.unroute(`**/api/prs/${pr.id}/media`);

  await c.step(page, "A comparison placed again while the phone is open starts folded, and with nothing placed the first changed line sits exactly where it did behind the folded control");
  await expect(phoneOverview.getByRole("button", { name: /comparison/ })).toHaveCount(0);
  await app.api(page, "PUT", `/api/media/${comparison.id}/placement`, { place: "overview" });
  await expect(phoneOverview.getByRole("button", { name: /^1 comparison/ })).toHaveAttribute("aria-expanded", "false");
  await app.api(page, "DELETE", `/api/media/${comparison.id}/placement`);
  await expect(phoneOverview.getByRole("button", { name: /comparison/ })).toHaveCount(0);
  await phone.reload();
  await expect(firstLine).toBeInViewport({ ratio: 1 });
  await expect(phoneOverview.getByRole("button", { name: /comparison/ })).toHaveCount(0);
  expect((await firstLine.boundingBox())!.y).toBe(foldedTop.tall);
  await phone.setViewportSize({ width: 375, height: 667 });
  await expect.poll(async () => (await firstLine.boundingBox())!.y).toBe(foldedTop.short);
  await phoneContext.close();
  await page.getByRole("button", { name: /^Panel/ }).click();
  await openMedia(page);
  await expect(page.locator(".media-tab").filter({ hasText: "Sign-in button" })).toHaveCount(1);
  await c.hold(page);
});

test("an author places a diagram beside a comparison in the Overview, reviewers step through it inline, and a step's line is never offered as an exact jump", async ({ app, page, browser }, info) => {
  const c = captions(info);
  await app.signIn(page);
  const pr = await app.createPR(page);
  const outside: string[] = [];
  const mermaidChunks: string[] = [];
  const watch = (p: Page) =>
    p.on("request", (r) => {
      const url = new URL(r.url());
      if (![new URL(app.url).origin, new URL(app.github).origin].includes(url.origin) && !url.protocol.startsWith("data")) outside.push(r.url());
      if (/^\/assets\/mermaid/.test(url.pathname)) mermaidChunks.push(url.pathname);
    });
  watch(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);
  await fileInput(page).setInputFiles([before, after]);
  await expect(page.locator(".media-tab")).toHaveCount(2);
  const shots = ((await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as { id: number; kind: string }[]).filter((m) => m.kind === "image");
  const comparison = (await app.api(page, "POST", `/api/prs/${pr.id}/compare`, { before: shots[0].id, after: shots[1].id, title: "Sign-in button" })) as { id: number };
  await app.api(page, "PUT", `/api/media/${comparison.id}/placement`, { place: "overview" });
  const flow = (await app.api(page, "POST", `/api/prs/${pr.id}/diagrams`, {
    title: "Greeting flow",
    steps: [
      { title: "Message", caption: "The greeting text", source: "flowchart LR\n  Caller --> Message", filePath: "greeting.go", line: 4 },
      { title: "Test", caption: "Checks it is not empty", source: "flowchart LR\n  Caller --> Message\n  Test --> Message", filePath: "greeting_test.go" },
      { title: "Outside", source: "flowchart LR\n  Caller --> Message\n  Message --> Log", filePath: "README.md" },
    ],
  })) as { id: number };

  const overview = page.getByRole("region", { name: "Overview" });
  const figure = overview.getByRole("figure", { name: "Greeting flow" });
  const caption = figure.locator(".diagram-caption");
  const link = figure.locator(".diagram-link");

  await c.step(page, "With only a comparison placed, the review loads no diagram code");
  await page.getByRole("button", { name: "Hide panel" }).click();
  mermaidChunks.length = 0;
  await page.reload();
  await expect(overview.getByRole("figure", { name: "Sign-in button" })).toBeVisible();
  await expect(page.locator(".diff-pane .line.add").first()).toBeInViewport();
  await expect(figure).toHaveCount(0);
  expect(mermaidChunks).toEqual([]);

  await c.step(page, "The author shows the diagram in the Overview from the media panel, beside the comparison");
  await page.getByRole("button", { name: /^Panel/ }).click();
  await openMedia(page);
  await page.locator(".media-tab").filter({ hasText: "Greeting flow" }).click();
  await page.locator(".media-panel").getByRole("button", { name: "Show in Overview", exact: true }).click();
  await expect(page.locator(".media-panel").getByRole("button", { name: "Remove from Overview", exact: true })).toBeFocused();
  await page.getByRole("button", { name: "Hide panel" }).click();
  await page.reload();
  await expect(overview.getByRole("figure")).toHaveCount(2);
  await expect(overview.getByRole("figure").nth(1)).toHaveAccessibleName("Greeting flow");
  await expect(figure.locator(".diagram-canvas svg")).toBeVisible();
  await expect(caption).toHaveText("Message — The greeting text");
  await expect(page.locator(".diff-pane .line.add").first()).toBeInViewport();

  await c.step(page, "A step's line is not offered as a jump: it says why, and opens the file instead");
  await expect(link).toHaveText("Line 4 isn't linked here: Unbottle doesn't record which version of greeting.go it was written against. Open greeting.go");
  await expect(figure.getByRole("button", { name: /^Go to/ })).toHaveCount(0);
  await expect(page.locator(".diff-pane .line.focus")).toHaveCount(0);

  await c.step(page, "Keyboard: step forward to a whole-file link, then to one outside the changes");
  const next = figure.getByRole("button", { name: "Next step" });
  await next.focus();
  await page.keyboard.press("Enter");
  await expect(caption).toHaveText("Test — Checks it is not empty");
  await expect(figure.getByRole("button", { name: "Open greeting_test.go", exact: true })).toBeVisible();
  await page.keyboard.press("Enter");
  await expect(caption).toHaveText("Outside");
  await expect(link).toHaveText("README.md isn't in the changes shown.");
  await expect(link.getByRole("button")).toHaveCount(0);
  await expect(figure.locator(".diagram-error")).toHaveCount(0);
  expect(outside).toEqual([]);

  await c.step(page, "A reader steps through it without removal, and can't place or remove it");
  expect((await fetch(`${app.github}/_fake/permission?repo=fixture/project&login=reviewer&perm=pull`, { method: "POST" })).ok).toBe(true);
  const reviewerContext = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const reviewer = await reviewerContext.newPage();
  await app.signIn(reviewer, "reviewer");
  await reviewer.goto(`${app.url}/prs/${pr.id}`);
  const seen = reviewer.getByRole("region", { name: "Overview" }).getByRole("figure", { name: "Greeting flow" });
  await seen.getByRole("button", { name: "Step 2: Test" }).click();
  await expect(seen.locator(".diagram-caption")).toHaveText("Test — Checks it is not empty");
  await expect(seen.getByRole("button")).toContainText(["Open greeting_test.go", "Enlarge"]);
  await expect(seen.getByRole("button", { name: "Remove from Overview" })).toHaveCount(0);
  expect(await app.api(reviewer, "DELETE", `/api/media/${flow.id}/placement`).catch((e: Error) => e.message)).toContain("403");
  expect(await app.api(reviewer, "PUT", `/api/media/${flow.id}/placement`, { place: "overview" }).catch((e: Error) => e.message)).toContain("403");
  await reviewerContext.close();

  await c.step(page, "After a push changes a file a step names, the diagram warns inline");
  app.git("checkout", "-q", "feature/greeting");
  writeFileSync(`${app.git("rev-parse", "--show-toplevel")}/greeting.go`, 'package greeting\n\nfunc Message() string {\n\treturn "Hello from Unbottle!"\n}\n');
  app.git("-c", "commit.gpgsign=false", "commit", "-qam", "Exclaim");
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(figure).toContainText("Changed since attached: greeting.go");

  await c.step(page, "When the diagram loses steps while a reader is on a later one, the player moves to its last step");
  await expect(caption).toHaveText("Outside");
  await app.api(page, "PATCH", `/api/media/${flow.id}`, { steps: [{ title: "Only", source: "flowchart LR\n  Caller --> Message" }] });
  await expect(caption).toHaveText("Only");
  await expect(figure.locator(".diagram-controls")).toContainText("1/1");
  await app.api(page, "PATCH", `/api/media/${flow.id}`, {
    steps: [
      { title: "Message", caption: "The greeting text", source: "flowchart LR\n  Caller --> Message", filePath: "greeting.go", line: 4 },
      { title: "Test", caption: "Checks it is not empty", source: "flowchart LR\n  Caller --> Message\n  Test --> Message", filePath: "greeting_test.go" },
    ],
  });
  await expect(figure.locator(".diagram-controls")).toContainText("1/2");

  await c.step(page, "On a phone the evidence folds behind one control and loads no diagram code until it is opened");
  const phoneContext = await browser.newContext({ viewport: { width: 390, height: 844 }, screen: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
  const phone = await phoneContext.newPage();
  watch(phone);
  await app.signIn(phone);
  mermaidChunks.length = 0;
  await phone.goto(`${app.url}/prs/${pr.id}`);
  const phoneOverview = phone.getByRole("region", { name: "Overview" });
  const toggle = phoneOverview.getByRole("button", { name: "1 comparison, 1 diagram, changed since attached" });
  await expect(toggle).toHaveAttribute("aria-expanded", "false");
  await expect(phone.locator(".diff-pane .line.add").first()).toBeInViewport({ ratio: 1 });
  await phone.waitForTimeout(500);
  expect(mermaidChunks).toEqual([]);
  await toggle.tap();
  const onPhone = phoneOverview.getByRole("figure", { name: "Greeting flow" });
  await onPhone.scrollIntoViewIfNeeded();
  await expect(onPhone.locator(".diagram-canvas svg")).toBeVisible();
  expect(mermaidChunks.length).toBeGreaterThan(0);
  await onPhone.getByRole("button", { name: "Next step" }).tap();
  await expect(onPhone.locator(".diagram-caption")).toHaveText("Test — Checks it is not empty");
  await onPhone.getByRole("button", { name: "Previous step" }).focus();
  await phone.keyboard.press("Enter");
  await expect(onPhone.locator(".diagram-caption")).toHaveText("Message — The greeting text");
  expect(await phone.evaluate(() => document.documentElement.scrollWidth)).toBe(390);

  await c.step(page, "Removing it on the phone keeps the comparison and returns focus to the control");
  await onPhone.getByRole("button", { name: "Remove from Overview", exact: true }).tap();
  await expect(phoneOverview.getByRole("button", { name: "1 comparison, changed since attached" })).toBeFocused();
  await expect(phoneOverview.getByRole("figure")).toHaveCount(1);
  await phoneContext.close();
  await page.reload();
  await expect(overview.getByRole("figure")).toHaveCount(1);
  await page.getByRole("button", { name: /^Panel/ }).click();
  await openMedia(page);
  await expect(page.locator(".media-tab").filter({ hasText: "Greeting flow" })).toHaveCount(1);
  expect(outside).toEqual([]);
  await c.hold(page);
});

test("placing the diagram another writer is editing keeps their editor and unsaved draft", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const first = (await app.api(page, "POST", `/api/prs/${pr.id}/diagrams`, { title: "First flow", steps: [{ title: "One", source: "flowchart LR\n  A --> B" }] })) as { id: number };
  await app.api(page, "POST", `/api/prs/${pr.id}/diagrams`, { title: "Second flow", steps: [{ title: "Two", source: "flowchart LR\n  C --> D" }] });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);
  const panel = page.locator(".media-panel");
  await panel.getByRole("button", { name: "Edit", exact: true }).click();
  const title = panel.getByRole("textbox", { name: "Diagram title" });
  await expect(title).toHaveValue("First flow");
  await title.fill("First flow, renamed but not saved");
  await app.api(page, "PUT", `/api/media/${first.id}/placement`, { place: "overview" });
  await expect(page.getByRole("region", { name: "Overview" }).getByRole("figure", { name: "First flow" })).toBeVisible();
  await expect(title).toHaveValue("First flow, renamed but not saved");
  await expect(panel.locator(".steps-list")).toContainText("One");
  await expect(panel.locator(".steps-list")).not.toContainText("Two");
});

test("an author places a processed video in the Overview, reviewers play it inline and seek by chapter, and its line and section links are never offered as jumps", async ({ app, page, browser }, info) => {
  let ffmpeg = true;
  try {
    execFileSync("ffmpeg", ["-version"], { stdio: "ignore" });
  } catch {
    ffmpeg = false;
  }
  test.skip(!ffmpeg, "ffmpeg is needed to make and process the test video");
  const c = captions(info);
  const file = info.outputPath("tour.mp4");
  execFileSync("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=s=640x360:d=10:r=24", "-c:v", "libx264", "-pix_fmt", "yuv420p", file]);
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);
  await fileInput(page).setInputFiles(file);
  await expect(page.locator(".media-panel .video video")).toBeVisible({ timeout: 30_000 });
  const [tour] = (await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as { id: number }[];
  await app.api(page, "PUT", `/api/media/${tour.id}/chapters`, [
    { startSec: 0, title: "The greeting", filePath: "greeting.go", line: 4 },
    { startSec: 3, title: "The test", filePath: "greeting_test.go" },
    { startSec: 5, title: "The walkthrough", sectionKey: "auto:greeting" },
    { startSec: 7, title: "The readme", filePath: "README.md" },
  ]);
  const outside: string[] = [];
  const watch = (p: Page) =>
    p.on("request", (r) => {
      const url = new URL(r.url());
      if (![new URL(app.url).origin, new URL(app.github).origin].includes(url.origin) && !url.protocol.startsWith("data") && !url.protocol.startsWith("blob")) outside.push(r.url());
    });
  watch(page);

  const overview = page.getByRole("region", { name: "Overview" });
  const figure = overview.getByRole("figure", { name: "tour" });
  const inline = figure.locator("video");
  const chapters = figure.getByRole("list", { name: "Chapters" });
  const link = figure.locator(".diagram-link");
  const time = (v: typeof inline) => v.evaluate((el: HTMLVideoElement) => el.currentTime);
  const paused = (v: typeof inline) => v.evaluate((el: HTMLVideoElement) => el.paused);
  const nothingLoaded = (v: typeof inline) => v.evaluate((el: HTMLVideoElement) => el.readyState === HTMLMediaElement.HAVE_NOTHING && el.buffered.length === 0);

  await expect(overview.locator("video")).toHaveCount(0);

  await c.step(page, "The author shows the video in the Overview from the media panel");
  await expect(page.locator(".media-panel").getByRole("button", { name: "Edit chapters", exact: true })).toBeVisible();
  await page.locator(".media-panel").getByRole("button", { name: "Show in Overview", exact: true }).click();
  await expect(page.locator(".media-panel").getByRole("button", { name: "Remove from Overview", exact: true })).toBeFocused();
  await page.locator(".media-panel").getByRole("button", { name: "Edit chapters", exact: true }).click();
  await expect(page.locator(".media-panel").getByRole("button", { name: /Overview$/ })).toHaveCount(0);
  await page.locator(".chapter-editor").getByRole("button", { name: "Cancel" }).click();

  await c.step(page, "A reload shows it inline, paused, with no video data or captions fetched before play");
  const withCaptions = async (p: Page) => {
    await p.route(`**/media/${tour.id}/captions.vtt`, (route) => route.fulfill({ contentType: "text/vtt", body: "WEBVTT\n\n00:00.000 --> 01:00.000\nHello from the captions\n" }));
    await p.route(`**/api/prs/${pr.id}/media`, async (route) => {
      const response = await route.fetch();
      const media = (await response.json()) as { id: number }[];
      await route.fulfill({ response, json: media.map((m) => (m.id === tour.id ? { ...m, transcript: "ready", captionsUrl: `/media/${tour.id}/captions.vtt` } : m)) });
    });
  };
  const captionTrack = (v: typeof inline) =>
    v.locator("track").evaluate((el: HTMLTrackElement) => ({ mode: el.track.mode, loaded: el.readyState === HTMLTrackElement.LOADED, cue: (el.track.activeCues?.[0] as VTTCue | undefined)?.text ?? "" }));
  const captionsShown = { mode: "showing", loaded: true, cue: "Hello from the captions" };
  await withCaptions(page);
  await page.getByRole("button", { name: "Hide panel" }).click();
  const prePlayRequests: string[] = [];
  const watchPrePlay = (req: import("@playwright/test").Request) => {
    const p = new URL(req.url()).pathname;
    if (p === `/media/${tour.id}/file` || p === `/media/${tour.id}/captions.vtt`) prePlayRequests.push(p);
  };
  page.on("request", watchPrePlay);
  await page.reload();
  await expect(inline).toBeVisible();
  await expect(inline).toHaveAttribute("preload", "none");
  await expect(inline).not.toHaveAttribute("autoplay");
  await expect(inline).toHaveAttribute("playsinline", "");
  await expect(page.locator(".diff-pane .line.add").first()).toBeInViewport();
  await page.waitForTimeout(500);
  expect(prePlayRequests, "neither video bytes nor captions are requested before play while the panel is hidden").toEqual([]);
  page.off("request", watchPrePlay);
  expect(await paused(inline)).toBe(true);
  expect(await nothingLoaded(inline)).toBe(true);
  await expect(figure.locator("track")).toHaveCount(0);
  await expect(chapters.getByRole("button")).toHaveText([/0:00\s+The greeting/, /0:03\s+The test/, /0:05\s+The walkthrough/, /0:07\s+The readme/]);
  await expect(link).toHaveText("Line 4 isn't linked here: Unbottle doesn't record which version of greeting.go it was written against. Open greeting.go");

  await c.step(page, "A chapter seeks and plays its video, and never moves the code");
  const scrollBefore = await page.locator(".diff-scroll").evaluate((e) => e.scrollTop);
  const focusedLines = () => page.locator(".diff-scroll .line.focus").allTextContents();
  const focusBefore = await focusedLines();
  await chapters.getByRole("button", { name: /The test/ }).click();
  await expect.poll(() => time(inline)).toBeGreaterThanOrEqual(3);
  expect(await paused(inline)).toBe(false);
  await expect(chapters.getByRole("button", { name: /The test/ })).toHaveAttribute("aria-current", "true");
  await expect(link).toHaveText("Open greeting_test.go");
  await inline.evaluate((el: HTMLVideoElement) => el.pause());
  await expect.poll(() => captionTrack(inline)).toEqual(captionsShown);
  await page.unrouteAll({ behavior: "wait" });
  await page.waitForTimeout(300);
  expect(await page.locator(".diff-scroll").evaluate((e) => e.scrollTop)).toBe(scrollBefore);
  expect(await focusedLines()).toEqual(focusBefore);

  await c.step(page, "Keyboard: a section chapter says why it isn't followed, and a file outside the changes says so");
  await inline.evaluate((el: HTMLVideoElement) => el.pause());
  await chapters.getByRole("button", { name: /The walkthrough/ }).focus();
  await page.keyboard.press("Enter");
  await expect.poll(() => time(inline)).toBeGreaterThanOrEqual(5);
  await expect(link).toHaveText("Section links aren't followed here: Unbottle can't confirm the section is still the one this chapter was written for.");
  await page.keyboard.press("Tab");
  await page.keyboard.press("Enter");
  await expect.poll(() => time(inline)).toBeGreaterThanOrEqual(7);
  await expect(link).toHaveText("README.md isn't in the changes shown.");
  await expect(link.getByRole("button")).toHaveCount(0);

  await c.step(page, "Playing it in the media panel pauses it in the Overview, and the other way round");
  await page.getByRole("button", { name: /^Panel/ }).click();
  await openMedia(page);
  const panelVideo = page.locator(".media-panel .video video");
  await page.locator(".media-panel").getByRole("list", { name: "Chapters" }).getByRole("button", { name: /The greeting/ }).click();
  await expect.poll(() => paused(panelVideo)).toBe(false);
  expect(await paused(inline)).toBe(true);
  await chapters.getByRole("button", { name: /The test/ }).click();
  await expect.poll(() => paused(inline)).toBe(false);
  expect(await paused(panelVideo)).toBe(true);
  await inline.evaluate((el: HTMLVideoElement) => el.pause());

  await c.step(page, "Opening the whole file a chapter names lands on it");
  const testFile = page.locator(".diff-scroll .file-row").filter({ hasText: "greeting_test.go" }).first();
  await page.locator(".diff-scroll").evaluate((e) => e.scrollTo(0, 0));
  const fileTop = () => testFile.evaluate((row) => Math.round(row.getBoundingClientRect().top - row.closest(".diff-scroll")!.getBoundingClientRect().top));
  const unscrolledTop = await fileTop();
  await figure.getByRole("button", { name: "Open greeting_test.go", exact: true }).click();
  await expect.poll(fileTop).toBeLessThan(unscrolledTop);
  await expect(testFile).toBeInViewport();
  expect(outside).toEqual([]);

  await c.step(page, "A reader plays it and seeks without removal, and can't place or remove it");
  expect((await fetch(`${app.github}/_fake/permission?repo=fixture/project&login=reviewer&perm=pull`, { method: "POST" })).ok).toBe(true);
  const reviewerContext = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const reviewer = await reviewerContext.newPage();
  await app.signIn(reviewer, "reviewer");
  await reviewer.goto(`${app.url}/prs/${pr.id}`);
  const seen = reviewer.getByRole("region", { name: "Overview" }).getByRole("figure", { name: "tour" });
  await seen.getByRole("list", { name: "Chapters" }).getByRole("button", { name: /The readme/ }).click();
  await expect.poll(() => time(seen.locator("video"))).toBeGreaterThanOrEqual(7);
  await expect(seen.locator("track")).toHaveCount(0);
  await withCaptions(reviewer);
  await app.api(page, "PUT", `/api/media/${tour.id}/chapters`, [
    { startSec: 0, title: "The greeting", filePath: "greeting.go", line: 4 },
    { startSec: 3, title: "The test", filePath: "greeting_test.go" },
    { startSec: 5, title: "The walkthrough", sectionKey: "auto:greeting" },
    { startSec: 7, title: "The readme", filePath: "README.md" },
  ]);
  await expect.poll(() => captionTrack(seen.locator("video"))).toEqual(captionsShown);
  await reviewer.unrouteAll({ behavior: "wait" });
  await expect(seen.getByRole("button", { name: "Remove from Overview" })).toHaveCount(0);
  expect(await app.api(reviewer, "DELETE", `/api/media/${tour.id}/placement`).catch((e: Error) => e.message)).toContain("403");
  expect(await app.api(reviewer, "PUT", `/api/media/${tour.id}/placement`, { place: "overview" }).catch((e: Error) => e.message)).toContain("403");
  await reviewerContext.close();

  await c.step(page, "After a push changes a file a chapter names, the video warns inline");
  app.git("checkout", "-q", "feature/greeting");
  writeFileSync(`${app.git("rev-parse", "--show-toplevel")}/greeting.go`, 'package greeting\n\nfunc Message() string {\n\treturn "Hello from Unbottle!"\n}\n');
  app.git("-c", "commit.gpgsign=false", "commit", "-qam", "Exclaim");
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(figure).toContainText("Changed since attached: greeting.go");

  await c.step(page, "On a phone it folds behind one control and draws no player until opened; chapters seek by touch");
  const phoneContext = await browser.newContext({ viewport: { width: 390, height: 844 }, screen: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
  const phone = await phoneContext.newPage();
  watch(phone);
  await app.signIn(phone);
  await phone.goto(`${app.url}/prs/${pr.id}`);
  const phoneOverview = phone.getByRole("region", { name: "Overview" });
  const toggle = phoneOverview.getByRole("button", { name: "1 video, changed since attached" });
  await expect(toggle).toHaveAttribute("aria-expanded", "false");
  await expect(phone.locator(".diff-pane .line.add").first()).toBeInViewport({ ratio: 1 });
  await phone.waitForTimeout(500);
  await expect(phoneOverview.locator("video")).toHaveCount(0);
  await toggle.tap();
  const onPhone = phoneOverview.getByRole("figure", { name: "tour" });
  await onPhone.scrollIntoViewIfNeeded();
  await expect(onPhone.locator("video")).toBeVisible();
  expect(await nothingLoaded(onPhone.locator("video"))).toBe(true);
  await onPhone.getByRole("list", { name: "Chapters" }).getByRole("button", { name: /The test/ }).tap();
  await expect.poll(() => time(onPhone.locator("video"))).toBeGreaterThanOrEqual(3);
  await onPhone.locator("video").evaluate((el: HTMLVideoElement) => el.pause());
  expect(await phone.evaluate(() => document.documentElement.scrollWidth)).toBe(390);

  await c.step(page, "Removing it on the phone returns focus to the Overview's heading");
  await onPhone.getByRole("button", { name: "Remove from Overview", exact: true }).tap();
  await expect(phoneOverview.getByRole("figure")).toHaveCount(0);
  await expect(phone.locator("#overview-title")).toBeFocused();
  await phoneContext.close();
  await page.reload();
  await expect(overview.getByRole("figure")).toHaveCount(0);
  expect(outside).toEqual([]);
  await c.hold(page);
});

type WalkthroughSections = { sections: { key: string; id?: number; title: string; auto: boolean; hunks: { file: string; hunkId: string }[] }[] };

test("an author places a comparison in a walkthrough section, reviewers open it between that section's explanation and its code, and it stays only with that section", async ({ app, page, browser }, info) => {
  const c = captions(info);
  await app.signIn(page);
  const pr = await app.createPR(page);
  const auto = (await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`)) as WalkthroughSections;
  const hunksOf = (file: string) => auto.sections.flatMap((s) => s.hunks).filter((h) => h.file === file).map((h) => h.hunkId);
  const written = (await app.api(page, "PUT", `/api/prs/${pr.id}/walkthrough`, {
    sections: [
      { title: "The greeting", body: "Why the greeting changed.", hunks: hunksOf("greeting.go") },
      { title: "Its test", body: "The test pins a non-empty greeting.", hunks: hunksOf("greeting_test.go") },
    ],
  })) as WalkthroughSections;
  const [greetingSection, testSection] = written.sections;
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);
  await fileInput(page).setInputFiles([before, after]);
  await expect(page.locator(".media-tab")).toHaveCount(2);
  await page.getByRole("button", { name: "Compare", exact: true }).click();
  const editor = page.locator(".compare-editor");
  await editor.getByRole("textbox", { name: "Comparison title" }).fill("Sign-in button");
  await editor.getByRole("combobox").first().selectOption({ label: "login-before" });
  await editor.getByRole("combobox").last().selectOption({ label: "login-after" });
  await editor.getByRole("button", { name: "Create comparison" }).click();
  await expect(page.locator(".media-tab.active")).toContainText("Sign-in button");
  const comparison = ((await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as { id: number; title: string }[]).find((m) => m.title === "Sign-in button")!;
  const mediaFiles: string[] = [];
  const watchMedia = (p: Page) =>
    p.on("request", (r) => {
      const path = new URL(r.url()).pathname;
      if (path.startsWith(`/media/${comparison.id}/`)) mediaFiles.push(path);
    });
  const panel = page.locator(".media-panel");
  const sectionRow = (id: number) => page.locator(`[id="section-s:${id}"]`);
  const disclosure = page.locator(".section-evidence");
  const summary = disclosure.locator("summary");
  const fileRow = (p: Page, file: string) => p.locator(".diff-scroll .file-row").filter({ hasText: file });
  const between = async (p: Page, sectionId: number, file: string) => {
    const explanation = (await p.locator(`[id="section-s:${sectionId}"] .section-body`).boundingBox())!;
    const shown = (await p.locator(".section-evidence").boundingBox())!;
    const code = (await fileRow(p, file).boundingBox())!;
    return explanation.y + explanation.height <= shown.y && shown.y + shown.height <= code.y;
  };

  await c.step(page, "Nothing is placed: no section shows evidence");
  await expect(sectionRow(testSection.id!)).toContainText("The test pins a non-empty greeting.");
  await expect(disclosure).toHaveCount(0);

  await c.step(page, "The author places the comparison in section 2 from the media panel");
  await expect(panel.getByRole("combobox", { name: "Walkthrough section" }).locator("option")).toHaveText(["1. The greeting", "2. Its test"]);
  await panel.getByRole("combobox", { name: "Walkthrough section" }).selectOption({ label: "2. Its test" });
  await panel.getByRole("button", { name: "Place in section", exact: true }).click();
  await expect(panel.getByRole("button", { name: "Remove from section", exact: true })).toBeFocused();
  await expect(panel).toContainText("In section 2, “Its test”");
  await expect(panel.getByRole("button", { name: "Show in Overview", exact: true })).toBeVisible();
  await expect(page.getByRole("region", { name: "Overview" }).getByRole("figure")).toHaveCount(0);
  await expect(summary).toHaveText("Before/after: Sign-in button");

  await c.step(page, "Reopened, it is a closed disclosure after the section's explanation and before its code, and its images are not fetched");
  await page.getByRole("button", { name: "Hide panel" }).click();
  watchMedia(page);
  await page.reload();
  await expect(summary).toBeVisible();
  expect(await between(page, testSection.id!, "greeting_test.go")).toBe(true);
  await expect(disclosure).not.toHaveAttribute("open");
  await expect(disclosure.locator("img")).toHaveCount(0);
  await page.waitForTimeout(300);
  expect(mediaFiles).toEqual([]);

  await c.step(page, "A reviewer opens it with the keyboard, drives the slider and closes it again");
  expect((await fetch(`${app.github}/_fake/permission?repo=fixture/project&login=reviewer&perm=pull`, { method: "POST" })).ok).toBe(true);
  const reviewerContext = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const reviewer = await reviewerContext.newPage();
  watchMedia(reviewer);
  await app.signIn(reviewer, "reviewer");
  await reviewer.goto(`${app.url}/prs/${pr.id}`);
  const seenSummary = reviewer.locator(".section-evidence summary");
  await seenSummary.focus();
  await reviewer.keyboard.press("Enter");
  const seen = reviewer.locator(".section-evidence").getByRole("figure", { name: "Sign-in button" });
  await expect(seen.getByRole("img", { name: "Sign-in button (before)" })).toHaveJSProperty("naturalWidth", 320);
  expect(await between(reviewer, testSection.id!, "greeting_test.go")).toBe(true);
  await reviewer.keyboard.press("Tab");
  const slider = seen.getByRole("slider", { name: "Before / after position" });
  await expect(slider).toBeFocused();
  await reviewer.keyboard.press("End");
  await expect(slider).toHaveAttribute("aria-valuenow", "100");
  await expect(seen.getByRole("button")).toHaveText(["Enlarge"]);
  await reviewer.keyboard.press("Shift+Tab");
  await expect(seenSummary).toBeFocused();
  await reviewer.keyboard.press("Space");
  await expect(reviewer.locator(".section-evidence img")).toHaveCount(0);
  await expect(reviewer.locator(".section-evidence")).not.toHaveAttribute("open");

  await c.step(page, "The reviewer's section keys and file links still land on the code");
  await reviewer.locator("body").click({ position: { x: 5, y: 5 } });
  await reviewer.getByRole("navigation", { name: "Walkthrough" }).getByRole("button", { name: /^Its test/ }).click();
  await reviewer.getByRole("navigation", { name: "Walkthrough" }).getByRole("button", { name: "greeting_test.go", exact: true }).click();
  await expect(reviewer.locator(".diff-pane .line.add").filter({ hasText: 'if Message() == ""' })).toBeInViewport();
  await reviewer.keyboard.press("p");
  await expect(reviewer.locator(`[id="section-s:${greetingSection.id}"]`)).toBeInViewport();
  await reviewer.keyboard.press("n");
  await expect(reviewer.locator(`[id="section-s:${testSection.id}"] h2`)).toBeInViewport();
  expect(await app.api(reviewer, "PUT", `/api/media/${comparison.id}/section-placement`, { sectionId: testSection.id }).catch((e: Error) => e.message)).toContain("403");
  await reviewerContext.close();

  await c.step(page, "On a phone it fits the screen and opens by touch");
  const phoneContext = await browser.newContext({ viewport: { width: 390, height: 844 }, screen: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
  const phone = await phoneContext.newPage();
  await app.signIn(phone);
  await phone.goto(`${app.url}/prs/${pr.id}`);
  const phoneSummary = phone.locator(".section-evidence summary");
  await phoneSummary.scrollIntoViewIfNeeded();
  expect((await phoneSummary.boundingBox())!.height).toBeGreaterThanOrEqual(32);
  await phoneSummary.tap();
  const onPhone = phone.locator(".section-evidence").getByRole("figure", { name: "Sign-in button" });
  await expect(onPhone.getByRole("img", { name: "Sign-in button (after)" })).toHaveJSProperty("naturalWidth", 320);
  const phoneBox = (await onPhone.boundingBox())!;
  expect(phoneBox.x).toBeGreaterThanOrEqual(0);
  expect(phoneBox.x + phoneBox.width).toBeLessThanOrEqual(390);
  expect(await phone.evaluate(() => document.documentElement.scrollWidth)).toBe(390);
  await phoneContext.close();

  await c.step(page, "Renaming and reordering the sections in the walkthrough editor keeps it with its section");
  const walkthrough = page.getByRole("navigation", { name: "Walkthrough" });
  await walkthrough.getByRole("button", { name: "Edit", exact: true }).click();
  const wtEditor = page.locator(".wt-editor");
  await wtEditor.getByRole("textbox", { name: "Section 2 title" }).fill("Its test, renamed");
  await wtEditor.getByRole("button", { name: "Move section 2 up" }).click();
  await wtEditor.getByRole("button", { name: "Save walkthrough", exact: true }).click();
  await expect(wtEditor).toBeHidden();
  await expect(sectionRow(testSection.id!).locator("h2")).toHaveText("Its test, renamed");
  await expect(sectionRow(testSection.id!).locator(".section-num")).toHaveText("1");
  expect(await between(page, testSection.id!, "greeting_test.go")).toBe(true);
  await page.getByRole("button", { name: /^Panel/ }).click();
  await openMedia(page);
  await page.locator(".media-tab").filter({ hasText: "Sign-in button" }).click();
  await expect(panel).toContainText("In section 1, “Its test, renamed”");

  await c.step(page, "Deleting its section unplaces it and says so, and a new section with the same title does not take it");
  await walkthrough.getByRole("button", { name: "Edit", exact: true }).click();
  await wtEditor.getByRole("button", { name: "Delete section 1 (its hunks become unassigned)" }).click();
  await wtEditor.getByRole("button", { name: "+ Section", exact: true }).click();
  await wtEditor.getByRole("textbox", { name: "Section 2 title" }).fill("Its test, renamed");
  await wtEditor.getByRole("combobox", { name: /^Move greeting_test\.go / }).selectOption({ label: "2. Its test, renamed" });
  await wtEditor.getByRole("button", { name: "Save walkthrough", exact: true }).click();
  await expect(wtEditor).toBeHidden();
  const recreated = ((await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`)) as WalkthroughSections).sections.find((s) => s.title === "Its test, renamed")!;
  expect(recreated.id).not.toBe(testSection.id);
  await expect(sectionRow(recreated.id!)).toBeVisible();
  await expect(disclosure).toHaveCount(0);
  await expect(panel).toContainText("Its walkthrough section was removed.");
  await expect(panel.getByRole("button", { name: "Remove from section", exact: true })).toHaveCount(0);

  await c.step(page, "The author places it again, in section 1");
  await panel.getByRole("combobox", { name: "Walkthrough section" }).selectOption({ label: "1. The greeting" });
  await panel.getByRole("button", { name: "Place in section", exact: true }).click();
  await expect(panel).toContainText("In section 1, “The greeting”");
  await expect(summary).toBeVisible();
  expect(await between(page, greetingSection.id!, "greeting.go")).toBe(true);

  await c.step(page, "Shown in the Overview as well, it stays in its section, and removing it from the Overview leaves it there");
  await panel.getByRole("button", { name: "Show in Overview", exact: true }).click();
  const overviewRegion = page.getByRole("region", { name: "Overview" });
  await expect(overviewRegion.getByRole("figure", { name: "Sign-in button" })).toBeVisible();
  await expect(summary).toBeVisible();
  await overviewRegion.getByRole("figure", { name: "Sign-in button" }).getByRole("button", { name: "Remove from Overview", exact: true }).click();
  await expect(overviewRegion.getByRole("figure")).toHaveCount(0);
  await expect(summary).toBeVisible();
  await expect(panel).toContainText("In section 1, “The greeting”");

  await c.step(page, "Removing it from the section in place leaves focus on that section's heading and keeps it in the media library");
  await summary.click();
  const placed = disclosure.getByRole("figure", { name: "Sign-in button" });
  await placed.getByRole("button", { name: "Remove from section", exact: true }).click();
  await expect(disclosure).toHaveCount(0);
  await expect(sectionRow(greetingSection.id!).locator("h2")).toBeFocused();
  await expect(page.locator(".media-tab").filter({ hasText: "Sign-in button" })).toHaveCount(1);
  await expect(panel.getByRole("button", { name: "Place in section", exact: true })).toBeVisible();

  await c.step(page, "Placed in that section again, it comes back closed, with no images fetched");
  await panel.getByRole("combobox", { name: "Walkthrough section" }).selectOption({ label: "1. The greeting" });
  await panel.getByRole("button", { name: "Place in section", exact: true }).click();
  await expect(summary).toBeVisible();
  await expect(disclosure).not.toHaveAttribute("open");
  await expect(disclosure.locator("img")).toHaveCount(0);
  await c.hold(page);
});

test("an author places a diagram in a walkthrough section, reviewers open and step through it between that section's explanation and its code, and it stays only with that section", async ({ app, page, browser }, info) => {
  const c = captions(info);
  await app.signIn(page);
  const pr = await app.createPR(page);
  const auto = (await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`)) as WalkthroughSections;
  const hunksOf = (file: string) => auto.sections.flatMap((s) => s.hunks).filter((h) => h.file === file).map((h) => h.hunkId);
  const written = (await app.api(page, "PUT", `/api/prs/${pr.id}/walkthrough`, {
    sections: [
      { title: "The greeting", body: "Why the greeting changed.", hunks: hunksOf("greeting.go") },
      { title: "Its test", body: "The test pins a non-empty greeting.", hunks: hunksOf("greeting_test.go") },
    ],
  })) as WalkthroughSections;
  const [greetingSection, testSection] = written.sections;
  const me = (await (await page.request.get(`${app.url}/api/me`)).json()) as { csrf: string };
  expect((await page.request.post(`${app.url}/api/prs/${pr.id}/compare`, { headers: { "X-CSRF-Token": me.csrf }, multipart: { before, after, title: "Sign-in button" } })).ok()).toBe(true);
  const flow = (await app.api(page, "POST", `/api/prs/${pr.id}/diagrams`, {
    title: "Greeting flow",
    steps: [
      { title: "Test", caption: "Checks it is not empty", source: "flowchart LR\n  Test --> Message", filePath: "greeting_test.go" },
      { title: "Message", caption: "The greeting text", source: "flowchart LR\n  Test --> Message\n  Caller --> Message", filePath: "greeting.go", line: 4 },
      { title: "Outside", source: "flowchart LR\n  Test --> Message\n  Message --> Log", filePath: "README.md" },
    ],
  })) as { id: number };
  const mermaidChunks: string[] = [];
  const outside: string[] = [];
  const watch = (p: Page) =>
    p.on("request", (r) => {
      const url = new URL(r.url());
      if (![new URL(app.url).origin, new URL(app.github).origin].includes(url.origin) && !url.protocol.startsWith("data")) outside.push(r.url());
      if (/^\/assets\/mermaid/.test(url.pathname)) mermaidChunks.push(url.pathname);
    });
  watch(page);
  const panel = page.locator(".media-panel");
  const sectionRow = (id: number) => page.locator(`[id="section-s:${id}"]`);
  const disclosure = page.locator(".section-evidence");
  const summary = disclosure.locator("summary");
  const fileRow = (p: Page, file: string) => p.locator(".diff-scroll .file-row").filter({ hasText: file });
  const between = async (p: Page, sectionId: number, file: string) => {
    const explanation = (await p.locator(`[id="section-s:${sectionId}"] .section-body`).boundingBox())!;
    const shown = (await p.locator(".section-evidence").boundingBox())!;
    const code = (await fileRow(p, file).boundingBox())!;
    return explanation.y + explanation.height <= shown.y && shown.y + shown.height <= code.y + 1;
  };
  await page.goto(`${app.url}/prs/${pr.id}`);

  await c.step(page, "The author places the diagram in section 2 from the media panel");
  await openMedia(page);
  await page.locator(".media-tab").filter({ hasText: "Greeting flow" }).click();
  await panel.getByRole("combobox", { name: "Walkthrough section" }).selectOption({ label: "2. Its test" });
  await panel.getByRole("button", { name: "Place in section", exact: true }).click();
  await expect(panel.getByRole("button", { name: "Remove from section", exact: true })).toBeFocused();
  await expect(panel).toContainText("In section 2, “Its test”");
  await expect(page.getByRole("region", { name: "Overview" }).getByRole("figure")).toHaveCount(0);
  await expect(summary).toHaveText("Diagram: Greeting flow");

  await c.step(page, "Reopened, it is a closed disclosure after the section's explanation and before its code, and no diagram code is loaded");
  await page.getByRole("button", { name: "Hide panel" }).click();
  mermaidChunks.length = 0;
  await page.reload();
  await expect(summary).toBeVisible();
  expect(await between(page, testSection.id!, "greeting_test.go")).toBe(true);
  await expect(disclosure).not.toHaveAttribute("open");
  await page.waitForTimeout(300);
  expect(mermaidChunks).toEqual([]);
  await expect(disclosure.locator(".diagram")).toHaveCount(0);

  await c.step(page, "A reviewer opens it with the keyboard and steps through it while the diff stays put");
  expect((await fetch(`${app.github}/_fake/permission?repo=fixture/project&login=reviewer&perm=pull`, { method: "POST" })).ok).toBe(true);
  const reviewerContext = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const reviewer = await reviewerContext.newPage();
  watch(reviewer);
  await app.signIn(reviewer, "reviewer");
  await reviewer.goto(`${app.url}/prs/${pr.id}`);
  const seenSummary = reviewer.locator(".section-evidence summary");
  await seenSummary.focus();
  await reviewer.keyboard.press("Enter");
  const seen = reviewer.locator(".section-evidence").getByRole("figure", { name: "Greeting flow" });
  await expect(seen.locator(".diagram-canvas svg")).toBeVisible();
  expect(mermaidChunks.length).toBeGreaterThan(0);
  await expect.poll(() => between(reviewer, testSection.id!, "greeting_test.go")).toBe(true);
  await reviewer.waitForTimeout(300);
  expect(await between(reviewer, testSection.id!, "greeting_test.go")).toBe(true);
  await expect(seen.locator(".diagram-caption")).toHaveText("Test — Checks it is not empty");
  await expect(seen.locator(".diagram-link")).toHaveText("Open greeting_test.go");
  const scroller = reviewer.locator(".diff-scroll");
  const top = await scroller.evaluate((el) => el.scrollTop);
  await seen.getByRole("button", { name: "Next step" }).focus();
  await reviewer.keyboard.press("Enter");
  await expect(seen.locator(".diagram-caption")).toHaveText("Message — The greeting text");
  await expect(seen.locator(".diagram-link")).toHaveText("Line 4 isn't linked here: Unbottle doesn't record which version of greeting.go it was written against.");
  await expect(seen.locator(".diagram-link").getByRole("button")).toHaveCount(0);
  await reviewer.keyboard.press("Enter");
  await expect(seen.locator(".diagram-caption")).toHaveText("Outside");
  await expect(seen.locator(".diagram-link")).toHaveText("README.md isn't in the changes shown.");
  await reviewer.waitForTimeout(300);
  expect(await scroller.evaluate((el) => el.scrollTop)).toBe(top);
  await expect(reviewer.locator(".diff-pane .line.focus")).toHaveCount(0);
  await expect(seen.getByRole("button", { name: "Remove from section" })).toHaveCount(0);
  await seen.getByRole("button", { name: "Step 1: Test" }).click();
  await seen.getByRole("button", { name: "Open greeting_test.go", exact: true }).click();
  await expect(fileRow(reviewer, "greeting_test.go")).toBeInViewport();
  await expect(reviewer.getByRole("navigation", { name: "Walkthrough" }).locator("button.outline-section").filter({ hasText: "Its test" })).toHaveAttribute("aria-current", "location");
  expect(await app.api(reviewer, "PUT", `/api/media/${flow.id}/section-placement`, { sectionId: testSection.id }).catch((e: Error) => e.message)).toContain("403");
  expect(await app.api(reviewer, "DELETE", `/api/media/${flow.id}/section-placement?sectionId=${testSection.id}`).catch((e: Error) => e.message)).toContain("403");
  await reviewerContext.close();

  await c.step(page, "On a phone it fits the screen, opens by touch and steps by touch");
  const phoneContext = await browser.newContext({ viewport: { width: 390, height: 844 }, screen: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
  const phone = await phoneContext.newPage();
  await app.signIn(phone);
  await phone.goto(`${app.url}/prs/${pr.id}`);
  const phoneSummary = phone.locator(".section-evidence summary");
  await phoneSummary.scrollIntoViewIfNeeded();
  expect((await phoneSummary.boundingBox())!.height).toBeGreaterThanOrEqual(32);
  await phoneSummary.tap();
  const onPhone = phone.locator(".section-evidence").getByRole("figure", { name: "Greeting flow" });
  await expect(onPhone.locator(".diagram-canvas svg")).toBeVisible();
  await onPhone.getByRole("button", { name: "Next step" }).tap();
  await expect(onPhone.locator(".diagram-caption")).toHaveText("Message — The greeting text");
  const phoneBox = (await onPhone.boundingBox())!;
  expect(phoneBox.x).toBeGreaterThanOrEqual(0);
  expect(phoneBox.x + phoneBox.width).toBeLessThanOrEqual(390);
  expect(await phone.evaluate(() => document.documentElement.scrollWidth)).toBe(390);
  await phoneContext.close();

  await c.step(page, "After a push changes a file a step names, the closed disclosure warns");
  app.git("checkout", "-q", "feature/greeting");
  const source = app.git("rev-parse", "--show-toplevel");
  writeFileSync(`${source}/greeting_test.go`, readFileSync(`${source}/greeting_test.go`, "utf8") + "\n// still pinned\n");
  app.git("-c", "commit.gpgsign=false", "commit", "-qam", "Touch the test");
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(summary).toHaveText("Diagram: Greeting flow · changed since attached");
  await expect(disclosure).not.toHaveAttribute("open");

  await c.step(page, "Renaming and reordering the sections keeps it with its section");
  const walkthrough = page.getByRole("navigation", { name: "Walkthrough" });
  await walkthrough.getByRole("button", { name: "Edit", exact: true }).click();
  const wtEditor = page.locator(".wt-editor");
  await wtEditor.getByRole("textbox", { name: "Section 2 title" }).fill("Its test, renamed");
  await wtEditor.getByRole("button", { name: "Move section 2 up" }).click();
  await wtEditor.getByRole("button", { name: "Save walkthrough", exact: true }).click();
  await expect(wtEditor).toBeHidden();
  await expect(sectionRow(testSection.id!).locator(".section-num")).toHaveText("1");
  expect(await between(page, testSection.id!, "greeting_test.go")).toBe(true);
  await page.getByRole("button", { name: /^Panel/ }).click();
  await openMedia(page);
  await page.locator(".media-tab").filter({ hasText: "Greeting flow" }).click();
  await expect(panel).toContainText("In section 1, “Its test, renamed”");

  await c.step(page, "Deleting its section unplaces it and says so, and a new section with the same title does not take it");
  await walkthrough.getByRole("button", { name: "Edit", exact: true }).click();
  await wtEditor.getByRole("button", { name: "Delete section 1 (its hunks become unassigned)" }).click();
  await wtEditor.getByRole("button", { name: "+ Section", exact: true }).click();
  await wtEditor.getByRole("textbox", { name: "Section 2 title" }).fill("Its test, renamed");
  await wtEditor.getByRole("combobox", { name: /^Move greeting_test\.go / }).selectOption({ label: "2. Its test, renamed" });
  await wtEditor.getByRole("button", { name: "Save walkthrough", exact: true }).click();
  await expect(wtEditor).toBeHidden();
  const recreated = ((await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`)) as WalkthroughSections).sections.find((s) => s.title === "Its test, renamed")!;
  expect(recreated.id).not.toBe(testSection.id);
  await expect(sectionRow(recreated.id!)).toBeVisible();
  await expect(disclosure).toHaveCount(0);
  await expect(panel).toContainText("Its walkthrough section was removed.");

  await c.step(page, "Placed again in section 1 and shown in the Overview too, it is in both, and leaving the Overview keeps it in its section");
  await panel.getByRole("combobox", { name: "Walkthrough section" }).selectOption({ label: "1. The greeting" });
  await panel.getByRole("button", { name: "Place in section", exact: true }).click();
  await expect(panel).toContainText("In section 1, “The greeting”");
  await panel.getByRole("button", { name: "Show in Overview", exact: true }).click();
  const overviewRegion = page.getByRole("region", { name: "Overview" });
  await expect(overviewRegion.getByRole("figure", { name: "Greeting flow" })).toBeVisible();
  await expect(summary).toBeVisible();
  expect(await between(page, greetingSection.id!, "greeting.go")).toBe(true);
  await overviewRegion.getByRole("figure", { name: "Greeting flow" }).getByRole("button", { name: "Remove from Overview", exact: true }).click();
  await expect(overviewRegion.getByRole("figure")).toHaveCount(0);
  await expect(summary).toBeVisible();

  await c.step(page, "In section 1 its whole-file step for the test says that file is not in this section");
  await summary.click();
  const placed = disclosure.getByRole("figure", { name: "Greeting flow" });
  await expect(placed.locator(".diagram-caption")).toHaveText("Test — Checks it is not empty");
  await expect(placed.locator(".diagram-link")).toHaveText("greeting_test.go isn't in this section's changes.");
  await placed.getByRole("button", { name: "Next step" }).click();
  await expect(placed.locator(".diagram-link")).toHaveText("Line 4 isn't linked here: Unbottle doesn't record which version of greeting.go it was written against. Open greeting.go");

  await c.step(page, "Removing it from the section in place leaves focus on that section's heading and keeps it in the media library");
  await placed.getByRole("button", { name: "Remove from section", exact: true }).click();
  await expect(disclosure).toHaveCount(0);
  await expect(sectionRow(greetingSection.id!).locator("h2")).toBeFocused();
  await expect(page.locator(".media-tab").filter({ hasText: "Greeting flow" })).toHaveCount(1);
  await expect(panel.getByRole("button", { name: "Place in section", exact: true })).toBeVisible();
  expect(outside).toEqual([]);
  await c.hold(page);
});

test("v on the last hunk of a section lands the next section's first line below its file header when that section has evidence", async ({ app, page }) => {
  await app.signIn(page);
  const source = app.git("rev-parse", "--show-toplevel");
  writeFileSync(`${source}/a-short.ts`, ["export const a = 1;", "export const b = 2;", "export const c = 3;"].join("\n") + "\n");
  writeFileSync(`${source}/b-long.ts`, Array.from({ length: 240 }, (_, row) => `export const y${row} = "long-${row}-end";`).join("\n") + "\n");
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "A short file and a long one");
  await app.api(page, "POST", "/api/repos/project/fetch");
  const pr = await app.createPR(page);
  const auto = (await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`)) as WalkthroughSections;
  const hunksOf = (file: string) => auto.sections.flatMap((s) => s.hunks).filter((h) => h.file === file).map((h) => h.hunkId);
  const written = (await app.api(page, "PUT", `/api/prs/${pr.id}/walkthrough`, {
    sections: [
      { title: "Short", body: "Three lines.", hunks: hunksOf("a-short.ts") },
      { title: "Long", body: "Many lines.", hunks: hunksOf("b-long.ts") },
    ],
  })) as WalkthroughSections;
  const me = (await (await page.request.get(`${app.url}/api/me`)).json()) as { csrf: string };
  const created = await page.request.post(`${app.url}/api/prs/${pr.id}/compare`, {
    headers: { "X-CSRF-Token": me.csrf },
    multipart: { before, after, title: "Long screen" },
  });
  expect(created.ok()).toBe(true);
  const comparison = (await created.json()) as { id: number };
  await app.api(page, "PUT", `/api/media/${comparison.id}/section-placement`, { sectionId: written.sections[1].id });

  await page.setViewportSize({ width: 1440, height: 700 });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".section-evidence summary")).toHaveText("Before/after: Long screen");
  const line = (text: string) => page.locator(".diff-scroll .line.add").filter({ hasText: text });
  await line("export const a = 1;").evaluate((row) => {
    const scroller = row.closest(".diff-scroll")!;
    scroller.scrollTop += row.getBoundingClientRect().top - scroller.getBoundingClientRect().top;
  });
  await page.keyboard.press("v");
  await expect(page.getByRole("navigation", { name: "Walkthrough" }).locator(".outline-progress")).toContainText(/^1\/\d+ viewed/);
  const first = line('"long-0-end"');
  await expect(first).toBeInViewport();
  const uncovered = () =>
    first.evaluate((el) => {
      const r = el.getBoundingClientRect();
      return document.elementFromPoint(r.left + 160, r.top + r.height / 2)?.closest(".line") === el;
    });
  await expect.poll(uncovered).toBe(true);
  await page.waitForTimeout(300);
  expect(await uncovered()).toBe(true);
});
