import { test, expect } from "./fixtures";

test("GitHub sign-in creates a persistent session and sign-out revokes it", async ({ app, page }) => {
  await app.signIn(page);
  await page.reload();
  await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
  await page.getByTitle("author", { exact: true }).click();
  await page.getByRole("button", { name: "Sign out", exact: true }).click();
  await expect(page.getByRole("link", { name: "Sign in with GitHub" })).toBeVisible();
  expect((await page.request.get(`${app.url}/api/me`)).status()).toBe(401);
});

test("creates and publishes a PR with a reviewer from the browser", async ({ app, page }) => {
  await app.signIn(page);
  await page.getByRole("link", { name: "New PR", exact: true }).click();
  await page.getByLabel("Repository", { exact: true }).selectOption("project");
  await page.getByLabel("Merge", { exact: true }).selectOption("feature/greeting");
  await page.getByLabel("Base branch", { exact: true }).selectOption("main");
  await page.getByLabel("Title", { exact: true }).fill("Explain the greeting change");
  await page.getByLabel("Description", { exact: true }).fill("The test describes the expected greeting.");
  await page.getByLabel("Reviewers", { exact: true }).fill("reviewer");
  await page.getByRole("button", { name: "Create PR", exact: true }).click();
  await expect(page).toHaveURL(/\/prs\/\d+$/);
  await expect(page.getByRole("heading", { name: "Explain the greeting change", exact: true })).toBeVisible();
  await expect(page.getByRole("link", { name: "GitHub #1" })).toHaveAttribute("href", /\/pull\/1$/);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  // The reviewer request follows the PR to GitHub through the sync queue.
  const remote = async () => (await fetch(`${app.github}/api/v3/repos/fixture/project/pulls/1`)).json();
  await expect.poll(async () => (await remote()).requested_reviewers).toEqual([{ login: "reviewer" }]);
  expect((await remote()).user.login).toBe("author");
  expect((await remote()).body).toContain("The test describes the expected greeting.");
  await expect(page.getByRole("button", { name: "All changes copied to GitHub" })).toBeVisible();
  await page.reload();
  await expect(page.getByRole("heading", { name: "Explain the greeting change", exact: true })).toBeVisible();
});

test("imports a PR opened on GitHub into the inbox", async ({ app, page }) => {
  const response = await fetch(`${app.github}/api/v3/repos/fixture/project/pulls`, {
    method: "POST", headers: { "Content-Type": "application/json", Authorization: "Bearer tok-reviewer" },
    body: JSON.stringify({ title: "A PR opened on GitHub", body: "Import this review.", head: "feature/greeting", base: "main", draft: false }),
  });
  expect(response.status).toBe(201);
  // GitHub exposes PR heads as refs/pull/N/head, including fork PRs.
  app.git("update-ref", "refs/pull/1/head", app.head);
  await app.signIn(page);
  await page.getByRole("button", { name: "Import PRs", exact: true }).click();
  await expect(page.getByText("Imported 1 of 1 open PRs.", { exact: true })).toBeVisible();
  await page.getByRole("link").filter({ hasText: "A PR opened on GitHub" }).click();
  await expect(page.getByRole("heading", { name: "A PR opened on GitHub", exact: true })).toBeVisible();
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
});

test("edits walkthrough assignments and keeps viewed state after reload", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await page.getByRole("navigation", { name: "Walkthrough" }).getByRole("button", { name: "Edit", exact: true }).click();
  const editor = page.locator(".wt-editor");
  await editor.locator(".title-input").first().fill("Read the behavior first");
  await editor.getByRole("button", { name: "+ Section", exact: true }).click();
  await editor.locator(".title-input").last().fill("Implementation details");
  await page.getByTitle("Move this hunk to a section", { exact: true }).last().selectOption({ label: "Implementation details" });
  await editor.getByRole("button", { name: "Save walkthrough", exact: true }).click();
  await expect(editor).not.toBeVisible();
  await expect(page.getByRole("navigation", { name: "Walkthrough" })).toContainText("Implementation details");
  const saved = await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`) as {
    sections: { title: string; hunks: { hunkId: string }[] }[];
  };
  expect(saved.sections.find((s) => s.title === "Implementation details")?.hunks).toHaveLength(1);
  const assigned = saved.sections.flatMap((s) => s.hunks.map((h) => h.hunkId));
  expect(assigned).toHaveLength(2);
  expect(new Set(assigned).size).toBe(2);
  await page.getByRole("checkbox", { name: "Viewed", exact: true }).first().check();
  await expect.poll(async () => {
    const wt = await app.api(page, "GET", `/api/prs/${pr.id}/walkthrough`) as { viewed: string[] };
    return wt.viewed.length;
  }).toBe(1);
  await page.reload();
  await expect(page.getByRole("navigation", { name: "Walkthrough" })).toContainText("Read the behavior first");
  await expect(page.getByRole("navigation", { name: "Walkthrough" })).toContainText("Implementation details");
  await expect(page.getByRole("checkbox", { name: "Viewed", exact: true }).first()).toBeChecked();
});

test("keeps a pending comment private until the reviewer submits an approval", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const context = await browser.newContext();
  try {
    const reviewer = await context.newPage();
    await app.signIn(reviewer, "reviewer");
    await reviewer.goto(`${app.url}/prs/${pr.id}`);
    const added = reviewer.locator(".line.add").filter({ hasText: "Hello from Unbottle" });
    await added.locator(".ln").last().click();
    await reviewer.getByPlaceholder(/^Comment \(Markdown\)/).fill("The new greeting is clear.");
    await reviewer.getByRole("button", { name: "Add to review", exact: true }).click();
    await expect(reviewer.locator(".pending-tag")).toHaveText("Pending");
    expect(await app.api(page, "GET", `/api/prs/${pr.id}/comments`)).toEqual([]);
    await reviewer.locator(".review-bar").getByRole("button", { name: /^Review/ }).click();
    await reviewer.getByPlaceholder("Summary (Markdown)").fill("Ready to merge after CI.");
    await reviewer.getByRole("radio", { name: /^Approve/ }).check();
    await reviewer.getByRole("button", { name: "Submit review", exact: true }).click();
    await expect(reviewer.locator(".reviewer.rv-approved")).toContainText("reviewer");
    const comments = await app.api(page, "GET", `/api/prs/${pr.id}/comments`) as { body: string; pending: boolean; githubId: number }[];
    expect(comments).toEqual([expect.objectContaining({ body: "The new greeting is clear." })]);
    expect(comments[0]!.pending).not.toBeTruthy();
    // Saved at once; the GitHub copy (and its ID) arrives from the sync queue.
    await expect.poll(async () => {
      const synced = await app.api(page, "GET", `/api/prs/${pr.id}/comments`) as { githubId?: number }[];
      return synced[0]?.githubId ?? 0;
    }).toBeGreaterThan(0);
    await page.goto(`${app.url}/prs/${pr.id}`);
    await page.getByRole("tab", { name: /^Conversation/ }).click();
    await expect(page.locator(".conversation")).toContainText("The new greeting is clear.");
    await expect(page.locator(".conversation")).toContainText("Ready to merge after CI.");
  } finally {
    await context.close();
  }
});

test("commits a review suggestion and refreshes the displayed head", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const context = await browser.newContext();
  try {
    const reviewer = await context.newPage();
    await app.signIn(reviewer, "reviewer");
    await app.api(reviewer, "POST", `/api/prs/${pr.id}/comments`, {
      body: '```suggestion\n\treturn "Hello, reviewer!"\n```', filePath: "greeting.go", line: 4, side: "RIGHT",
    });
  } finally {
    await context.close();
  }
  await page.goto(`${app.url}/prs/${pr.id}`);
  await page.getByRole("tab", { name: /^Conversation/ }).click();
  // The suggestion also renders in the diff thread once its hunk loads; use the conversation copy.
  await page.locator(".conversation").getByRole("button", { name: "Commit suggestion", exact: true }).click();
  await expect.poll(() => app.git("show", "feature/greeting:greeting.go")).toContain('return "Hello, reviewer!"');
  await expect.poll(async () => {
    const current = await app.api(page, "GET", `/api/prs/${pr.id}`) as { headSha: string };
    return current.headSha;
  }).not.toBe(app.head);
  await expect(page.locator(".diff-pane")).toContainText("Hello, reviewer!");
});

test("uploads an image and displays it after reload", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await page.locator('input[type="file"]').setInputFiles({
    name: "greeting.png", mimeType: "image/png",
    buffer: Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a1VIAAAAASUVORK5CYII=", "base64"),
  });
  await expect(page.getByRole("img", { name: "greeting", exact: true })).toHaveJSProperty("naturalWidth", 1);
  await page.reload();
  await expect(page.getByRole("img", { name: "greeting", exact: true })).toHaveJSProperty("naturalWidth", 1);
});

test("creates a diagram and renders its saved steps", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await page.getByRole("button", { name: "New diagram", exact: true }).click();
  const editor = page.locator(".diagram-editor");
  await editor.locator(".title-input").fill("Greeting flow");
  await editor.getByPlaceholder("Caption (optional)").fill("Start with the caller.");
  await editor.getByRole("button", { name: "Save diagram", exact: true }).click();
  await expect(page.locator(".diagram-canvas svg")).toBeVisible();
  await expect(page.locator(".diagram-caption")).toContainText("Start with the caller.");
  await page.reload();
  await expect(page.getByRole("button", { name: /Greeting flow/ })).toBeVisible();
  await expect(page.locator(".diagram-canvas svg")).toBeVisible();
  await page.getByRole("button", { name: "Next step", exact: true }).click();
  await expect(page.locator(".diagram-caption")).toContainText("Reads now check the cache first");
});

test("saves a comment while GitHub is down and syncs it when GitHub is back", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await app.setGitHubDown(true);
  await page.getByRole("tab", { name: /^Conversation/ }).click();
  const conversation = page.locator(".conversation");
  await conversation.getByPlaceholder("Comment on the whole PR…").fill("Written during a GitHub outage.");
  await conversation.getByRole("button", { name: "Comment", exact: true }).click();
  await expect(conversation).toContainText("Written during a GitHub outage.");
  await expect(conversation.getByRole("status")).toContainText("waiting to sync to GitHub");
  await page.reload();
  await page.getByRole("tab", { name: /^Conversation/ }).click();
  await expect(page.locator(".conversation")).toContainText("Written during a GitHub outage.");
  const indicator = page.getByRole("button", { name: /Saved in Unbottle · .*waiting to sync|Saved in Unbottle · .*syncing/ });
  await expect(indicator).toBeVisible();
  // The page says it is working from the last known GitHub state, not presenting it as current.
  const notice = page.locator(".gh-notice");
  await expect(notice).toContainText("GitHub isn't answering");
  await expect(notice).toHaveAttribute("role", "status");
  await page.goto(app.url);
  await expect(page.locator(".gh-notice")).toContainText("Your work is saved in Unbottle");
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(indicator).toBeVisible();

  await app.setGitHubDown(false);
  const waiting = await app.api(page, "GET", `/api/prs/${pr.id}/sync`) as { jobs: { id: number }[] };
  const me = await (await page.request.get(`${app.url}/api/me`)).json();
  for (const job of waiting.jobs) {
    const retried = await page.request.post(`${app.url}/api/sync/jobs/${job.id}/retry`, { headers: { "X-CSRF-Token": me.csrf } });
    expect([204, 409], `retrying sync job ${job.id}: ${await retried.text()}`).toContain(retried.status());
  }
  await expect(page.getByRole("button", { name: "All changes copied to GitHub" })).toBeVisible();
  await expect(page.locator(".gh-notice")).toHaveCount(0);
  await expect(page.locator(".conversation").getByRole("status")).toHaveCount(0);
  const remote = await (await fetch(`${app.github}/api/v3/repos/fixture/project/issues/1/comments`)).json() as { body: string }[];
  expect(remote.map((c) => c.body.replace(/\s*<!-- unbottle:ref=[\w-]+ -->/, ""))).toEqual(["Written during a GitHub outage."]);
});

test("review work on a PR not yet on GitHub is held and copied when it's opened there", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.api(page, "POST", "/api/prs", {
    repo: "project", title: "Review before publishing", body: "", baseRef: "main", headRef: "feature/greeting",
  }) as { id: number };
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: "Noted before publishing." });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.getByRole("button", { name: "Saved in Unbottle · 1 review change copied when the PR is opened on GitHub" })).toBeVisible();
  const remote = async () => ((await (await fetch(`${app.github}/api/v3/repos/fixture/project/issues/1/comments`)).json()) ?? []) as { body: string }[];
  expect(await remote()).toEqual([]);
  await page.getByRole("button", { name: "Open on GitHub", exact: true }).click();
  await expect(page.getByRole("link", { name: "GitHub #1" })).toBeVisible();
  await expect.poll(async () => (await remote()).map((c) => c.body.replace(/\s*<!-- unbottle:ref=[\w-]+ -->/, ""))).toEqual(["Noted before publishing."]);
  await expect(page.getByRole("button", { name: "All changes copied to GitHub" })).toBeVisible();
});
