import { test, expect } from "./fixtures";

test("a failed unview restores the last successfully saved viewed state", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await page.getByRole("button", { name: "View", exact: true }).click();
  await page.getByRole("dialog", { name: "View options" }).getByRole("checkbox", { name: "Show viewed", exact: true }).check();
  await page.keyboard.press("Escape");
  const box = page.getByRole("checkbox", { name: "Viewed", exact: true }).first();
  const save = page.waitForResponse((r) => r.url().endsWith(`/api/prs/${pr.id}/viewed`) && r.request().method() === "PUT");
  await box.check();
  expect((await save).ok()).toBe(true);
  const saved = await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`) as { viewed: string[] };
  expect(saved.viewed).toHaveLength(1);
  await page.route(`**/api/prs/${pr.id}/viewed`, (route) => route.fulfill({
    status: 500, contentType: "application/json", body: JSON.stringify({ error: "disk full" }),
  }));
  const [failedSave] = await Promise.all([
    page.waitForResponse((response) =>
      response.url() === `${app.url}/api/prs/${pr.id}/viewed`
      && response.request().method() === "PUT" && response.status() === 500),
    box.click(),
  ]);
  expect(failedSave.request().postDataJSON()).toMatchObject({ viewed: false });
  await expect(page.getByRole("alert")).toContainText("Couldn't save viewed state: disk full");
  await expect(box).toBeChecked({ timeout: 2000 });
});

test("a failed review-code download shows a reload action", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.route("**/assets/PRPage-*.js", (route) => route.fulfill({
    status: 503, contentType: "text/javascript", body: "// Temporarily unavailable",
  }));
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.getByRole("alert")).toContainText(/load|download/i, { timeout: 2000 });
  await expect(page.getByRole("button", { name: /reload|refresh/i })).toBeVisible();
});

test("the shortcuts modal keeps keyboard focus inside until Escape", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const opener = page.getByRole("button", { name: "Keyboard shortcuts", exact: true });
  await opener.click();
  const dialog = page.getByRole("dialog", { name: "Keyboard shortcuts" });
  await expect(dialog).toBeVisible();
  await page.keyboard.press("Tab");
  await page.keyboard.press("Tab");
  await expect(dialog.locator(":focus")).toHaveCount(1, { timeout: 2000 });
  await page.keyboard.press("Shift+Tab");
  await expect(dialog.locator(":focus")).toHaveCount(1);
  await page.keyboard.press("Escape");
  await expect(dialog).not.toBeVisible();
  await expect(opener).toBeFocused();
});

test("overlapping viewed toggles reach the server in click order", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await page.getByRole("button", { name: "View", exact: true }).click();
  await page.getByRole("dialog", { name: "View options" }).getByRole("checkbox", { name: "Show viewed", exact: true }).check();
  await page.keyboard.press("Escape");
  const box = page.getByRole("checkbox", { name: "Viewed", exact: true }).first();
  let release!: () => void;
  const held = new Promise<void>((r) => (release = r));
  const sent: boolean[] = [];
  let inFlight = 0;
  let overlapped = false;
  await page.route(`**/api/prs/${pr.id}/viewed`, async (route) => {
    sent.push((route.request().postDataJSON() as { viewed: boolean }).viewed);
    overlapped ||= inFlight > 0;
    inFlight++;
    if (sent.length === 1) await held;
    await route.continue();
    inFlight--;
  });
  await box.check();
  await expect.poll(() => sent.length).toBe(1);
  await box.uncheck();
  await expect(box).not.toBeChecked();
  release();
  await expect.poll(() => sent).toEqual([true, false]);
  expect(overlapped).toBe(false);
  await expect.poll(async () => ((await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`)) as { viewed: string[] }).viewed).toEqual([]);
  await expect(box).not.toBeChecked();
});
