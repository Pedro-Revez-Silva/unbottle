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
  await merge.getByRole("button", { name: "Enable auto-merge", exact: true }).click();
  await expect(merge).toContainText("enabled by @author");
  await merge.getByRole("button", { name: "Disable", exact: true }).click();
  await expect(merge.getByRole("button", { name: "Enable auto-merge", exact: true })).toBeVisible();
  const request = page.waitForRequest((r) => r.method() === "POST" && r.url() === `${app.url}/api/prs/${pr.id}/merge`);
  // The synthetic provider deliberately reports failed checks; this is the explicit
  // override path. Real protected-branch policy remains GitHub's decision.
  await merge.getByRole("button", { name: "Merge anyway", exact: true }).click();
  expect((await request).postDataJSON()).toMatchObject({ method: "squash" });
  await expect.poll(async () => (await app.api(page, "GET", `/api/prs/${pr.id}`) as { state: string }).state).toBe("merged");
  await page.reload();
  await expect(page.getByText("Merged", { exact: true })).toBeVisible();
});
