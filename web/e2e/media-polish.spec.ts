import { execFileSync } from "node:child_process";
import { writeFileSync } from "node:fs";
import { deflateSync } from "node:zlib";
import type { Page, TestInfo } from "@playwright/test";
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
  await page.getByRole("navigation").getByRole("button", { name: "Edit", exact: true }).click();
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
  await expect(page.getByRole("navigation")).toContainText("Read the test first");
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
  let ffmpeg = true;
  try {
    execFileSync("ffmpeg", ["-version"], { stdio: "ignore" });
  } catch {
    ffmpeg = false;
  }
  test.skip(!ffmpeg, "ffmpeg is needed to make and process the test video");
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
