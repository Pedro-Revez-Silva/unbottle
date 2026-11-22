import { writeFileSync } from "node:fs";
import { resolve } from "node:path";
import { test, expect } from "./fixtures";

test("Settings creates a usable API token and revokes it", async ({ app, page }) => {
  await app.signIn(page);
  await page.getByRole("link", { name: "Settings", exact: true }).click();
  await page.getByLabel("Token name", { exact: true }).fill("Functional test agent");
  await page.getByRole("button", { name: "Create token", exact: true }).click();
  const token = await page.locator("code.token").textContent();
  if (!token) throw new Error("No API token was displayed");
  const request = () => fetch(`${app.url}/api/me`, { headers: { Authorization: `Bearer ${token}` } });
  expect((await request()).status).toBe(200);
  await page.getByRole("button", { name: "Done", exact: true }).click();
  await expect(page.locator("code.token")).toHaveCount(0);
  await page.reload();
  await expect(page.getByRole("list", { name: "API tokens" })).toContainText("Functional test agent");
  page.once("dialog", (dialog) => dialog.accept());
  await page.getByRole("button", { name: "Revoke Functional test agent", exact: true }).click();
  await expect(page.getByRole("list", { name: "API tokens" })).not.toContainText("Functional test agent");
  expect((await request()).status).toBe(401);
  await page.screenshot({ path: test.info().outputPath("settings-after-revoke.png"), fullPage: true });
});

test("title, description and review metadata persist locally and reach GitHub", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  const overview = page.getByRole("region", { name: "Overview" });
  await overview.getByRole("button", { name: "Edit title and description" }).click();
  await expect(overview.getByLabel("Title", { exact: true })).toHaveValue("A clearer greeting");
  await expect(overview.getByLabel("Description (Markdown)", { exact: true })).toHaveValue("Review the greeting and its test.");
  await overview.getByLabel("Title", { exact: true }).fill("A verified review workflow");
  await overview.getByLabel("Description (Markdown)", { exact: true }).fill("Updated **description** from the browser.");
  await overview.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByRole("heading", { name: "A verified review workflow", exact: true })).toBeVisible();
  await expect(overview.locator(".md")).toHaveText("Updated description from the browser.");
  await expect(overview.locator(".md strong")).toHaveText("description");
  await expect(overview.getByRole("button", { name: "Edit title and description" })).toBeFocused();
  await page.getByRole("tab", { name: "Details", exact: true }).click();
  await page.getByRole("button", { name: "Add labels", exact: true }).click();
  await page.getByRole("button", { name: "bug", exact: true }).click();
  await page.getByRole("button", { name: "Add assignees", exact: true }).click();
  await page.getByRole("button", { name: "reviewer", exact: true }).click();
  await page.getByRole("button", { name: "Convert to draft", exact: true }).click();
  await expect(page.getByRole("button", { name: "Ready for review", exact: true })).toBeVisible();
  const local = await app.api(page, "GET", `/api/prs/${pr.id}`) as { title: string; body: string; meta: { draft: boolean; assignees: string[]; labels: { name: string }[] } };
  expect(local).toMatchObject({ title: "A verified review workflow", body: "Updated **description** from the browser.", meta: { draft: true, assignees: ["reviewer"], labels: [{ name: "bug" }] } });
  const remote = async () => (await fetch(`${app.github}/api/v3/repos/fixture/project/pulls/1`)).json();
  await expect.poll(async () => {
    const p = await remote();
    return { title: p.title, draft: p.draft, labels: p.labels, assignees: p.assignees };
  }).toMatchObject({ title: "A verified review workflow", draft: true, labels: [{ name: "bug" }], assignees: [{ login: "reviewer" }] });
  await page.reload();
  await expect(page.getByRole("heading", { name: "A verified review workflow", exact: true })).toBeVisible();
  await expect(overview.locator(".md strong")).toHaveText("description");
  await page.getByRole("tab", { name: "Details", exact: true }).click();
  await expect(page.getByRole("button", { name: "Ready for review", exact: true })).toBeVisible();
  await expect(page.locator(".meta-panel")).toContainText("bug");
  await page.screenshot({ path: test.info().outputPath("overview-and-metadata.png"), fullPage: true });
});

test("inline comments support edits, replies, resolution and deletion after reload", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const base = `/api/prs/${pr.id}`;
  const c = await app.api(page, "POST", `${base}/comments`, { body: "Please explain this greeting.", filePath: "greeting.go", line: 4, side: "RIGHT" }) as { id: number };
  await page.goto(`${app.url}/prs/${pr.id}`);
  const thread = page.locator(".diff-pane .thread").first();
  await expect(thread).toContainText("Please explain this greeting.");
  await thread.getByRole("button", { name: "Edit", exact: true }).click();
  await thread.getByLabel("Edit comment", { exact: true }).fill("Please explain the new greeting.");
  await thread.getByRole("button", { name: "Save", exact: true }).click();
  const editedThread = page.locator(".diff-pane .thread").filter({ hasText: "Please explain the new greeting." });
  await editedThread.getByRole("button", { name: "Reply…", exact: true }).click();
  await editedThread.getByRole("textbox", { name: "Reply", exact: true }).fill("It makes the product name explicit.");
  await editedThread.getByRole("button", { name: "Reply", exact: true }).click();
  await expect(editedThread.locator(".reply")).toContainText("It makes the product name explicit.");
  await editedThread.getByRole("button", { name: "Resolve", exact: true }).click();
  await expect.poll(async () => (await app.api(page, "GET", `${base}/comments`) as { id: number; resolved: boolean }[]).find((x) => x.id === c.id)?.resolved).toBe(true);
  await page.reload();
  await page.getByRole("tab", { name: /^Conversation/ }).click();
  const root = page.locator(".conversation .conv-item").filter({ hasText: "Please explain the new greeting." });
  await expect(root).toContainText("It makes the product name explicit.");
  await root.getByRole("button", { name: "Unresolve", exact: true }).click();
  await expect.poll(async () => (await app.api(page, "GET", `${base}/comments`) as { id: number; resolved: boolean }[]).find((x) => x.id === c.id)?.resolved).toBe(false);
  page.once("dialog", (dialog) => dialog.accept());
  await root.getByRole("button", { name: "Delete", exact: true }).first().click();
  await expect(page.locator(".conversation")).not.toContainText("Please explain the new greeting.");
  // A deleted root remains as a tombstone so its replies keep their context.
  expect((await app.api(page, "GET", `${base}/comments`) as { id: number; deleted?: boolean }[]).find((x) => x.id === c.id)?.deleted).toBe(true);
});

test("stack navigation opens the selected layer and shows the current one", async ({ app, page }) => {
  await app.signIn(page);
  const lower = await app.createPR(page);
  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-qb", "feature/upper");
  writeFileSync(resolve(source, "upper.go"), "package greeting\n\nvar Upper = true\n");
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Upper layer");
  await app.api(page, "POST", "/api/repos/project/fetch");
  const upper = await app.api(page, "POST", "/api/prs", { repo: "project", title: "The upper layer", baseRef: "feature/greeting", headRef: "feature/upper" }) as { id: number };
  await page.goto(`${app.url}/prs/${upper.id}`);
  const stack = page.getByRole("list", { name: "Stack layers, bottom first" });
  await expect(stack.locator('a[aria-current="page"]')).toContainText("The upper layer");
  await stack.getByRole("link").filter({ hasText: "A clearer greeting" }).click();
  await expect(page).toHaveURL(new RegExp(`/prs/${lower.id}$`));
  await expect(page.getByRole("heading", { name: "A clearer greeting", exact: true })).toBeVisible();
  await expect(stack.locator('a[aria-current="page"]')).toContainText("A clearer greeting");
  await page.screenshot({ path: test.info().outputPath("stack-navigation.png"), fullPage: true });
});

test("auto-merge toggles and an explicit merge sends the displayed head", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await page.getByRole("button", { name: "Merge…", exact: true }).click();
  const merge = page.getByRole("dialog", { name: "Merge", exact: true });
  await expect(merge).toContainText("Merges exactly");
  await expect(merge).toContainText(app.head.slice(0, 7));
  const enabling = page.waitForRequest((r) => r.method() === "PUT" && r.url() === `${app.url}/api/prs/${pr.id}/auto-merge`);
  await merge.getByRole("button", { name: "Enable auto-merge", exact: true }).click();
  expect((await enabling).postDataJSON()).toMatchObject({ enabled: true, expectedHeadSha: app.head });
  await expect(merge).toContainText("enabled by @author");
  await merge.getByRole("button", { name: "Disable", exact: true }).click();
  await expect(merge.getByRole("button", { name: "Enable auto-merge", exact: true })).toBeVisible();
  const request = page.waitForRequest((r) => r.method() === "POST" && r.url() === `${app.url}/api/prs/${pr.id}/merge`);
  // The synthetic provider deliberately reports failed checks; this is the explicit
  // override path. Real protected-branch policy remains GitHub's decision.
  await merge.getByRole("button", { name: "Merge anyway", exact: true }).click();
  expect((await request).postDataJSON()).toMatchObject({ method: "squash", expectedHeadSha: app.head });
  await expect.poll(async () => (await app.api(page, "GET", `/api/prs/${pr.id}`) as { state: string }).state).toBe("merged");
  await page.reload();
  await expect(page.getByText("Merged", { exact: true })).toBeVisible();
});

const busy = { status: 500, contentType: "application/json", body: '{"error":"git is busy"}' };

async function failDetails(page: import("@playwright/test").Page, id: number) {
  const matches = (u: URL) => u.pathname === `/api/prs/${id}`;
  const reads = { count: 0, stop: () => page.unroute(matches) };
  await page.route(matches, (route) => (route.request().method() === "GET" ? (reads.count++, route.fulfill(busy)) : route.fallback()));
  return reads;
}

test("a GitHub merge refuses a head that moved after the page read it, and asks to confirm the new one", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await page.getByRole("button", { name: "Merge…", exact: true }).click();
  const merge = page.getByRole("dialog", { name: "Merge", exact: true });
  const button = merge.getByRole("button", { name: "Merge anyway", exact: true });
  await expect(button).toBeEnabled();
  const source = app.git("rev-parse", "--show-toplevel");
  let moved = "";
  await page.route(`**/api/prs/${pr.id}/merge`, async (route) => {
    writeFileSync(resolve(source, "greeting.go"), 'package greeting\n\nfunc Message() string {\n\treturn "Hello again from Unbottle"\n}\n');
    app.git("add", ".");
    app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Greet again");
    moved = app.git("rev-parse", "HEAD");
    expect((await fetch(`${app.github}/_fake/head?sha=${moved}`, { method: "POST" })).ok).toBe(true);
    await app.api(page, "POST", "/api/repos/project/fetch");
    await app.api(page, "POST", `/api/prs/${pr.id}/refresh`);
    await route.continue();
  });
  const first = page.waitForRequest((r) => r.method() === "POST" && r.url() === `${app.url}/api/prs/${pr.id}/merge`);
  await button.click();
  expect((await first).postDataJSON(), "the merge names the head that was on screen").toMatchObject({ expectedHeadSha: app.head });
  await expect(merge.getByRole("alert")).toContainText(`Nothing was merged: the pull request moved to ${moved.slice(0, 7)}`);
  await page.unroute(`**/api/prs/${pr.id}/merge`);
  expect((await app.api(page, "GET", `/api/prs/${pr.id}`) as { state: string }).state).toBe("open");
  await expect(merge.getByRole("status")).toContainText(`This merge is for ${app.head.slice(0, 7)}; the review has moved to ${moved.slice(0, 7)}.`);
  await expect(button).toBeDisabled();
  await merge.getByRole("button", { name: `Continue with ${moved.slice(0, 7)}` }).click();
  await expect(merge.getByRole("status")).toHaveCount(0);
  await expect(merge).toContainText(`Merges exactly ${moved.slice(0, 7)}, the head you reviewed.`);
  await expect(button, "the confirmed head can be merged").toBeEnabled();
  const second = page.waitForRequest((r) => r.method() === "POST" && r.url() === `${app.url}/api/prs/${pr.id}/merge`);
  await button.click();
  expect((await second).postDataJSON()).toMatchObject({ expectedHeadSha: moved });
  await expect.poll(async () => (await app.api(page, "GET", `/api/prs/${pr.id}`) as { state: string }).state).toBe("merged");
});

test("auto-merge can't be enabled while the changed lines on screen haven't loaded, but it can still be disabled", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await app.api(page, "PUT", `/api/prs/${pr.id}/auto-merge`, { enabled: true, method: "squash" });
  let failing = true;
  await page.route(`**/api/prs/${pr.id}/hunks*`, (route) => (failing ? route.fulfill(busy) : route.continue()));
  const puts: unknown[] = [];
  page.on("request", (r) => {
    if (r.method() === "PUT" && r.url() === `${app.url}/api/prs/${pr.id}/auto-merge`) puts.push(r.postDataJSON());
  });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await page.locator(".review-bar").getByRole("button", { name: /Auto-merge on/ }).click();
  const merge = page.getByRole("dialog", { name: "Merge", exact: true });
  await expect(merge.getByRole("alert")).toContainText("couldn't load");
  await merge.getByRole("button", { name: "Disable", exact: true }).click();
  const enable = merge.getByRole("button", { name: "Enable auto-merge", exact: true });
  await expect(enable).toBeVisible();
  await expect(enable, "auto-merge isn't authorised for lines that never loaded").toBeDisabled();
  await expect(merge.getByRole("button", { name: "Merge anyway", exact: true })).toBeDisabled();
  expect(puts).toEqual([expect.objectContaining({ enabled: false })]);

  failing = false;
  await merge.getByRole("alert").getByRole("button", { name: "Retry" }).click();
  await expect(enable).toBeEnabled();
  const enabling = page.waitForRequest((r) => r.method() === "PUT" && r.url() === `${app.url}/api/prs/${pr.id}/auto-merge`);
  await enable.click();
  expect((await enabling).postDataJSON()).toMatchObject({ enabled: true, expectedHeadSha: app.head });
  await expect(merge).toContainText("enabled by @author");
});

test("opening Merge before the status has loaded keeps a line failure and its Retry in the bar", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  let failing = true;
  let statusFailing = true;
  await page.route(`**/api/prs/${pr.id}/hunks*`, (route) => (failing ? route.fulfill(busy) : route.continue()));
  await page.route(`**/api/prs/${pr.id}/status`, (route) => (statusFailing ? route.fulfill(busy) : route.continue()));
  await page.goto(`${app.url}/prs/${pr.id}`);
  const bar = page.locator(".review-bar");
  const lines = bar.locator(".content-problem");
  const status = bar.locator(".status-failed");
  await bar.getByRole("button", { name: "Comment", exact: true }).click();
  await page.getByRole("dialog", { name: "Finish your review" }).getByLabel("Review summary").fill("Waiting on the status.");
  await expect(lines).toContainText("couldn't load");
  await expect(status).toContainText("Couldn't load the merge status: git is busy. Merging waits for it.");
  await bar.getByRole("button", { name: "Merge…", exact: true }).click();
  await expect(page.getByRole("dialog", { name: "Merge", exact: true })).toHaveCount(0);
  await expect(lines, "the failure stays visible while no dialog shows it").toContainText("couldn't load");
  failing = false;
  await lines.getByRole("button", { name: "Retry" }).click();
  await expect(lines).toHaveCount(0);
  await expect(page.getByText("Hello from Unbottle").first()).toBeVisible();
  await expect(status, "the status failure stays until its own retry").toBeVisible();
  statusFailing = false;
  const detailsReads = await failDetails(page, pr.id);
  await status.getByRole("button", { name: "Check again" }).click();
  await expect(status).toHaveCount(0);
  expect(detailsReads.count, "Check again reads the status only").toBe(0);
  await detailsReads.stop();
  await expect(page.getByRole("dialog", { name: "Merge", exact: true }).getByRole("button", { name: /^Merge( anyway)?$/ }), "the Merge asked for earlier opens once its status loads").toBeEnabled();
  await bar.getByRole("button", { name: "Comment", exact: true }).click();
  await expect(page.getByRole("dialog", { name: "Finish your review" }).getByLabel("Review summary"), "the draft is intact").toHaveValue("Waiting on the status.");
});

test("a GitHub merge whose status refresh fails after a push says the status is for the old head, and Check again enables merge and auto-merge", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const statusPath = `/api/prs/${pr.id}/status`;
  const loaded = page.waitForResponse((r) => new URL(r.url()).pathname === statusPath && r.ok());
  await page.goto(`${app.url}/prs/${pr.id}`);
  await loaded;
  let failing = true;
  let refused = 0;
  await page.route(`**${statusPath}`, (route) => (failing ? (refused++, route.fulfill(busy)) : route.continue()));
  await page.locator(".review-bar").getByRole("button", { name: "Comment", exact: true }).click();
  await page.getByRole("dialog", { name: "Finish your review" }).getByLabel("Review summary").fill("Greeting checked.");

  const source = app.git("rev-parse", "--show-toplevel");
  writeFileSync(resolve(source, "greeting.go"), 'package greeting\n\nfunc Message() string {\n\treturn "Hello once more from Unbottle"\n}\n');
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Greet once more");
  const moved = app.git("rev-parse", "HEAD");
  expect((await fetch(`${app.github}/_fake/head?sha=${moved}`, { method: "POST" })).ok).toBe(true);
  await app.api(page, "POST", "/api/repos/project/fetch");
  await app.api(page, "POST", `/api/prs/${pr.id}/refresh`);
  await expect(page.getByText("Hello once more from Unbottle").first()).toBeVisible();
  await expect.poll(() => refused, { message: "the status refresh after the push failed" }).toBeGreaterThan(0);

  await page.locator(".review-bar").getByRole("button", { name: "Merge…", exact: true }).click();
  const merge = page.getByRole("dialog", { name: "Merge", exact: true });
  const button = merge.getByRole("button", { name: /^Merge( anyway)?$/ });
  const enable = merge.getByRole("button", { name: "Enable auto-merge", exact: true });
  const behind = merge.locator(".status-behind");
  await expect(behind).toContainText(`The status is for ${app.head.slice(0, 7)}, an earlier revision than the one shown (${moved.slice(0, 7)}). It couldn't be refreshed: git is busy.`);
  await expect(button, "no merge on a status for another head").toBeDisabled();
  await expect(enable, "no auto-merge on a status for another head").toBeDisabled();

  failing = false;
  const detailsReads = await failDetails(page, pr.id);
  await behind.getByRole("button", { name: "Check again" }).click();
  await expect(behind).toHaveCount(0);
  await expect(merge).toContainText(`Merges exactly ${moved.slice(0, 7)}, the head you reviewed.`);
  expect(detailsReads.count, "Check again reads the status only").toBe(0);
  await detailsReads.stop();
  await expect(enable).toBeEnabled();
  await expect(button).toBeEnabled();
  const enabling = page.waitForRequest((r) => r.method() === "PUT" && r.url() === `${app.url}/api/prs/${pr.id}/auto-merge`);
  await enable.click();
  expect((await enabling).postDataJSON()).toMatchObject({ enabled: true, expectedHeadSha: moved });
  await expect(merge).toContainText("enabled by @author");
  await page.locator(".review-bar").getByRole("button", { name: "Comment", exact: true }).click();
  await expect(page.getByRole("dialog", { name: "Finish your review" }).getByLabel("Review summary"), "the draft is intact").toHaveValue("Greeting checked.");
});
