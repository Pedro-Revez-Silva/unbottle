import { writeFileSync } from "node:fs";
import type { Page, TestInfo } from "@playwright/test";
import { test, expect } from "./fixtures";

// Screen recording and HTML reports in the media panel.
//
// Recording uses the browser's real MediaRecorder on a synthetic capture: getDisplayMedia and
// getUserMedia are replaced by a canvas stream and an oscillator, so no real screen, camera or
// microphone is involved. Every track handed out is kept in window.__capture to check that it
// is stopped.
//
// UNBOTTLE_MEDIA_DEMO=1 records each test and pauses after every captioned step; the actions
// and assertions are the same either way.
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

type Capture = {
  mode: "share" | "cancel" | "system" | "busy";
  delay: number;
  displayCalls: number;
  tracks: MediaStreamTrack[];
};

// Runs in the page before the app loads.
function syntheticCapture() {
  const state: Capture = { mode: "share", delay: 0, displayCalls: 0, tracks: [] };
  (window as unknown as { __capture: Capture }).__capture = state;
  const devices = navigator.mediaDevices;
  devices.getDisplayMedia = async () => {
    state.displayCalls++;
    if (state.delay) await new Promise((resolve) => setTimeout(resolve, state.delay));
    // Chrome reports a closed picker as NotAllowedError "Permission denied"; an OS-level block
    // says "by system"; a capture the OS can't start is NotReadableError.
    if (state.mode === "cancel") throw new DOMException("Permission denied", "NotAllowedError");
    if (state.mode === "system") throw new DOMException("Permission denied by system", "NotAllowedError");
    if (state.mode === "busy") throw new DOMException("Could not start video source", "NotReadableError");
    const canvas = document.createElement("canvas");
    canvas.width = 640;
    canvas.height = 360;
    const ctx = canvas.getContext("2d")!;
    let frame = 0;
    const paint = () => {
      frame++;
      ctx.fillStyle = `hsl(${(frame * 6) % 360} 45% 30%)`;
      ctx.fillRect(0, 0, 640, 360);
      ctx.fillStyle = "#fff";
      ctx.font = "32px sans-serif";
      ctx.fillText(`Synthetic screen · frame ${frame}`, 40, 190);
    };
    paint();
    setInterval(paint, 66);
    const stream = canvas.captureStream(15);
    state.tracks.push(...stream.getTracks());
    return stream;
  };
  devices.getUserMedia = async () => {
    const audio = new AudioContext();
    const tone = audio.createOscillator();
    const out = audio.createMediaStreamDestination();
    tone.connect(out);
    tone.start();
    state.tracks.push(...out.stream.getTracks());
    return out.stream;
  };
}

const capture = (page: Page) =>
  page.evaluate(() => {
    const c = (window as unknown as { __capture: Capture }).__capture;
    return { displayCalls: c.displayCalls, tracks: c.tracks.length, live: c.tracks.filter((t) => t.readyState === "live").length };
  });
const setCapture = (page: Page, patch: Partial<Pick<Capture, "mode" | "delay">>) =>
  page.evaluate((p) => Object.assign((window as unknown as { __capture: Capture }).__capture, p), patch);

async function openMedia(page: Page) {
  await page.locator("aside.side .tabs").getByText(/^Media/).click();
  await expect(page.getByRole("button", { name: "New diagram", exact: true })).toBeVisible();
}

// Counts media uploads, so a discarded recording can be shown not to have been sent.
function watchUploads(page: Page, prId: number) {
  const sent: string[] = [];
  page.on("request", (r) => {
    if (r.method() === "POST" && new URL(r.url()).pathname === `/api/prs/${prId}/media`) sent.push(r.url());
  });
  return sent;
}

test("records the screen, uploads the recording and stops every captured track", async ({ app, page }, info) => {
  const c = captions(info);
  await page.addInitScript(syntheticCapture);
  await app.signIn(page);
  const pr = await app.createPR(page);
  const uploads = watchUploads(page, pr.id);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);

  await c.step(page, "Record: the synthetic screen and microphone are shared");
  await page.getByRole("button", { name: "Record", exact: true }).click();
  const stop = page.getByRole("button", { name: /^Stop recording/ });
  await expect(stop).toBeVisible();
  await expect.poll(() => capture(page)).toEqual({ displayCalls: 1, tracks: 2, live: 2 });
  await expect(stop).toContainText("0:02", { timeout: 5_000 });

  await c.step(page, "Stop: every track is released and the recording uploads");
  await stop.click();
  await expect.poll(async () => (await capture(page)).live).toBe(0);
  await expect(page.locator(".media-tab.active")).toContainText("recording-");
  await expect(page.locator(".video video")).toBeVisible({ timeout: 30_000 });
  expect(uploads).toHaveLength(1);
  const duration = await page.locator(".video video").evaluate(
    (v: HTMLVideoElement) => new Promise<number>((resolve) => (v.readyState >= 1 ? resolve(v.duration) : v.addEventListener("loadedmetadata", () => resolve(v.duration)))),
  );
  expect(duration).toBeGreaterThan(1);

  await c.step(page, "The recording is saved with the PR");
  await page.reload();
  await openMedia(page);
  await expect(page.locator(".media-tab")).toHaveCount(1);
  await expect(page.locator(".media-tab")).toContainText("recording-");
  const saved = (await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as { kind: string; status: string }[];
  expect(saved).toEqual([expect.objectContaining({ kind: "video", status: "ready" })]);

  await c.step(page, "Ending the share from the browser also stops and uploads");
  await page.getByRole("button", { name: "Record", exact: true }).click();
  await expect(stop).toBeVisible();
  await page.waitForTimeout(1500);
  await page.evaluate(() => {
    const video = (window as unknown as { __capture: Capture }).__capture.tracks.find((t) => t.kind === "video" && t.readyState === "live")!;
    video.stop();
    video.dispatchEvent(new Event("ended"));
  });
  await expect.poll(async () => (await capture(page)).live).toBe(0);
  await expect(page.locator(".media-tab")).toHaveCount(2);
  expect(uploads).toHaveLength(2);
  await c.hold(page);
});

test("leaving the media tab mid-recording stops the capture and uploads nothing", async ({ app, page }, info) => {
  const c = captions(info);
  await page.addInitScript(syntheticCapture);
  await app.signIn(page);
  const pr = await app.createPR(page);
  const uploads = watchUploads(page, pr.id);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);

  await c.step(page, "Start recording");
  await page.getByRole("button", { name: "Record", exact: true }).click();
  await expect(page.getByRole("button", { name: /^Stop recording/ })).toBeVisible();
  await expect.poll(async () => (await capture(page)).live).toBe(2);
  await page.waitForTimeout(1500);

  await c.step(page, "Switch to the Overview tab while recording");
  await page.locator("aside.side .tabs").getByText(/^Overview/).click();
  // Nothing keeps sharing the screen or microphone once the recorder is gone.
  await expect.poll(async () => (await capture(page)).live).toBe(0);
  await page.waitForTimeout(2000);
  expect(uploads).toEqual([]);
  expect(await app.api(page, "GET", `/api/prs/${pr.id}/media`)).toEqual([]);

  await c.step(page, "Back on Media: no recording was published and Record is ready again");
  await openMedia(page);
  await expect(page.getByRole("button", { name: "Record", exact: true })).toBeEnabled();
  await expect(page.locator(".media-tab")).toHaveCount(0);

  await c.step(page, "The same holds when the picker is still open as the tab is left");
  await setCapture(page, { delay: 1500 });
  await page.getByRole("button", { name: "Record", exact: true }).click();
  await page.locator("aside.side .tabs").getByText(/^Overview/).click();
  // The share granted after the panel closed is stopped at once, before anything else is asked for.
  await expect.poll(async () => (await capture(page)).tracks, { timeout: 5_000 }).toBe(3);
  await expect.poll(async () => (await capture(page)).live).toBe(0);
  await page.waitForTimeout(1000);
  expect(uploads).toEqual([]);
  await c.hold(page);
});

test("record starts once, and cancellation, refusal and unsupported browsers are handled", async ({ app, page }, info) => {
  const c = captions(info);
  await page.addInitScript(syntheticCapture);
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);
  const record = page.getByRole("button", { name: "Record", exact: true });
  const panel = page.locator(".media-panel");

  await c.step(page, "Closing the screen picker is a choice, not an error");
  await setCapture(page, { mode: "cancel" });
  await record.click();
  await expect.poll(async () => (await capture(page)).displayCalls).toBe(1);
  await expect(record).toBeEnabled();
  await expect(panel.getByRole("alert")).toHaveCount(0);

  await c.step(page, "A capture blocked by the system says how to fix it");
  await setCapture(page, { mode: "system" });
  await record.click();
  await expect(panel.getByRole("alert")).toHaveText("Screen recording is blocked by your system's privacy settings. Allow the browser to record the screen, then try again.");

  await c.step(page, "Other failures report the browser's reason");
  await setCapture(page, { mode: "busy" });
  await record.click();
  await expect(panel.getByRole("alert")).toHaveText("Couldn't start recording: Could not start video source");

  await c.step(page, "A double click while the picker is open asks only once");
  await setCapture(page, { mode: "share", delay: 800 });
  await record.evaluate((b: HTMLButtonElement) => {
    b.click();
    b.click();
  });
  await expect(page.getByRole("button", { name: "Choose what to share…" })).toBeDisabled();
  const stop = page.getByRole("button", { name: /^Stop recording/ });
  await expect(stop).toBeVisible();
  await expect(panel.getByRole("alert")).toHaveCount(0);
  expect(await capture(page)).toEqual({ displayCalls: 4, tracks: 2, live: 2 });
  await expect(stop).toContainText("0:01", { timeout: 5_000 });
  await stop.click();
  await expect.poll(async () => (await capture(page)).live).toBe(0);
  await expect(page.locator(".media-tab")).toHaveCount(1);
  await c.hold(page);
});

test("record is unavailable where the browser can't capture the screen", async ({ app, page }) => {
  await page.addInitScript(() => {
    Object.defineProperty(navigator.mediaDevices, "getDisplayMedia", { value: undefined });
  });
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);
  const record = page.getByRole("button", { name: "Record", exact: true });
  await expect(record).toBeDisabled();
  await expect(record).toHaveAttribute("title", "This browser can't record the screen. Upload a recording instead.");
  await expect(page.getByRole("button", { name: "Upload", exact: true })).toBeEnabled();
});

const report = `<!doctype html>
<html><head><meta charset="utf-8"><title>Coverage report</title>
<style>body{font:15px system-ui;margin:24px;color:#222;background:#f6f8fa}button{font:inherit;padding:6px 12px}</style></head>
<body>
<h1>Coverage report</h1>
<p>greeting.go: <strong>100%</strong> of statements covered.</p>
<button id="details" type="button">Show details</button>
<p id="out">Details hidden.</p>
<p id="origin"></p>
<p id="parent"></p>
<script>
  var clicks = 0;
  document.getElementById("details").addEventListener("click", function () {
    clicks++;
    document.getElementById("out").textContent = "Message() returns the new greeting (" + clicks + " click" + (clicks > 1 ? "s" : "") + ").";
  });
  document.getElementById("origin").textContent = "origin: " + self.origin;
  var parentAccess;
  try { parentAccess = "parent: readable (" + typeof window.parent.document + ")"; } catch (e) { parentAccess = "parent: blocked (" + e.name + ")"; }
  document.getElementById("parent").textContent = parentAccess;
</script>
</body></html>`;

test("an HTML report runs its own script inside an opaque sandbox", async ({ app, page }, info) => {
  const c = captions(info);
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await openMedia(page);

  await c.step(page, "Upload an HTML coverage report with a small interactive script");
  await page.locator('.media-add input[type="file"]').setInputFiles({ name: "coverage.html", mimeType: "text/html", buffer: Buffer.from(report) });
  await expect(page.locator(".media-tab.active")).toContainText("coverage");
  const frame = page.locator("iframe.media-html");
  await expect(frame).toHaveAttribute("sandbox", "allow-scripts");
  await expect(frame).toHaveAttribute("title", "coverage");
  const doc = page.frameLocator("iframe.media-html");
  await expect(doc.getByRole("heading", { name: "Coverage report" })).toBeVisible();

  await c.step(page, "The report's own button works");
  await doc.getByRole("button", { name: "Show details" }).click();
  await expect(doc.locator("#out")).toHaveText("Message() returns the new greeting (1 click).");

  await c.step(page, "The report has an opaque origin and cannot reach the Unbottle page");
  await expect(doc.locator("#origin")).toHaveText("origin: null");
  await expect(doc.locator("#parent")).toHaveText("parent: blocked (SecurityError)");

  // The server's response carries the sandbox too, so opening the file directly is just as confined.
  const media = (await app.api(page, "GET", `/api/prs/${pr.id}/media`)) as { kind: string; url: string }[];
  expect(media).toEqual([expect.objectContaining({ kind: "html" })]);
  const response = await page.request.get(`${app.url}${media[0].url}`);
  expect(response.status()).toBe(200);
  const headers = response.headers();
  expect(headers["content-type"]).toMatch(/^text\/html/);
  expect(headers["content-security-policy"]).toMatch(/^sandbox allow-scripts;/);
  expect(headers["content-security-policy"]).toContain("connect-src 'none'");
  expect(headers["content-security-policy"]).toContain("frame-ancestors 'self'");
  expect(headers["x-content-type-options"]).toBe("nosniff");
  expect(headers["cache-control"]).toBe("private, no-store");

  await c.step(page, "The report is kept with the PR");
  await page.reload();
  await openMedia(page);
  await expect(page.frameLocator("iframe.media-html").getByRole("heading", { name: "Coverage report" })).toBeVisible();
  await c.hold(page);
});
