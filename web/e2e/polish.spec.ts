import type { Page } from "@playwright/test";
import { execFileSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdirSync, rmSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { test, expect, port, start, stop } from "./fixtures";

// Reading, panel and form polish: cut-off diff lines can be opened, suggestions wrap, the
// side panel opens on what the PR has and is a keyboard tablist, popovers return focus, the
// phone header keeps the title, and the Repositories panel and empty states only offer
// actions that can work on this server.

const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;
const shot = async (page: Page, name: string) => {
  if (evidence) await page.screenshot({ path: resolve(evidence, `polish-${name}.png`) });
};

const longTail = "policy RetryPolicy, observer func(attempt int, err error)) (string, error) {";
const longLine = `func Charge(ctx context.Context, client Client, amount int64, currency string, idempotencyKey string, ${longTail}`;

type App = { git: (...args: string[]) => string; api: (page: Page, method: string, path: string, data?: unknown) => Promise<unknown> };

async function longLinePR(app: App, page: Page) {
  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-q", "-b", "feature/long-line");
  writeFileSync(resolve(source, "charge.go"), `package greeting\n\nimport "context"\n\n${longLine}\n\treturn "", nil\n}\n`);
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Long signature");
  app.git("checkout", "-q", "feature/greeting");
  await app.api(page, "POST", "/api/repos/project/fetch");
  return (await app.api(page, "POST", "/api/prs", {
    repo: "project", title: "Retry transient payment failures with an idempotency key and capped exponential backoff", body: "",
    baseRef: "main", headRef: "feature/long-line", publish: false,
  })) as { id: number };
}

async function expectNoOverlap(page: Page) {
  await expect
    .poll(() =>
      page.locator(".diff-scroll").evaluate((scroller) =>
        [".vrow", ".line"].every((selector) => {
          const boxes = [...scroller.querySelectorAll(selector)].map((r) => r.getBoundingClientRect()).sort((a, b) => a.top - b.top);
          return boxes.every((b, i) => i === 0 || b.top >= boxes[i - 1].bottom - 0.5);
        }),
      ),
    )
    .toBe(true);
}

test("a cut-off diff line opens on its own and suggestions always wrap", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await longLinePR(app, page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  const line = page.locator(".diff-scroll .line.add").filter({ hasText: "func Charge(" });
  await expect(line).toBeVisible();
  await expect.poll(() => line.evaluate((e) => e.getBoundingClientRect().height)).toBe(20);
  // The text is cut off without wrapping, and the line says so.
  expect(await line.locator(".code").evaluate((e) => e.scrollWidth > e.clientWidth)).toBe(true);
  const more = line.locator(".line-more");
  await expect(more).toBeVisible();
  // Short lines carry no marker.
  await expect(page.locator(".diff-scroll .line").filter({ hasText: 'return "", nil' }).locator(".line-more")).toHaveCount(0);
  await shot(page, "01-diff-cut-line-marker");
  await more.click();
  await expect.poll(() => line.evaluate((e) => e.getBoundingClientRect().height)).toBeGreaterThan(20);
  expect(await line.locator(".code").evaluate((e) => e.scrollWidth <= e.clientWidth)).toBe(true);
  await expect(line.locator(".line-more")).toHaveCount(0);
  await expect(page.locator(".diff-scroll .line").filter({ hasText: 'return "", nil' })).toHaveCSS("height", "20px");
  await expectNoOverlap(page);
  await shot(page, "02-diff-line-opened");

  // Wrapping everything hides the markers; unwrapping brings them back on unopened lines.
  await page.keyboard.press("w");
  await expect(page.getByRole("checkbox", { name: "Wrap lines" })).toBeChecked();
  await expect(page.locator(".line-more")).toHaveCount(0);
  await page.keyboard.press("w");

  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, {
    body: `Pass the policy explicitly:\n\`\`\`suggestion\n${longLine.replace("observer", "onRetry")}\n\`\`\``, filePath: "charge.go", line: 5, side: "RIGHT",
  });
  await page.reload();
  // The PR has a comment and no media: the panel opens on the conversation.
  const conversationTab = page.getByRole("tab", { name: /^Conversation/ });
  await expect(conversationTab).toHaveAttribute("aria-selected", "true");
  const suggestion = page.locator(".conversation .suggestion .code").first();
  await expect(suggestion).toContainText("onRetry");
  expect(await suggestion.evaluate((e) => e.scrollWidth <= e.clientWidth)).toBe(true);
  await shot(page, "03-conversation-suggestion-wraps");
});

test("the side panel is a tablist that opens on what the PR has and counts drafts apart", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  // No media and no comments: the author lands on Media, where media is added...
  await expect(page.getByRole("tab", { name: /^Media/ })).toHaveAttribute("aria-selected", "true");
  await page.close();
  page = await (await browser.newContext()).newPage();
  await app.signIn(page, "reviewer");
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const tablist = page.getByRole("tablist", { name: "Side panel" });
  await expect(tablist.getByRole("tab")).toHaveText(["Media", "Details", "Conversation"]);
  const conversation = page.getByRole("tab", { name: /^Conversation/ });
  await expect(conversation).toHaveAttribute("aria-selected", "true");
  await expect(page.getByRole("tabpanel")).toContainText("No comments yet");

  const details = page.getByRole("tab", { name: "Details", exact: true });
  await details.click();
  await expect(page.getByRole("tabpanel").locator(".commits li")).toHaveText([/Change greeting and add a test/]);
  await expect(page.getByRole("tabpanel")).toContainText("Commits (1)");
  await expect(page.getByRole("tabpanel")).not.toContainText("Review the greeting and its test.");
  await expect(page.getByRole("tabpanel").getByRole("textbox")).toHaveCount(0);
  await expect(page.locator(".diff-pane").getByRole("region", { name: "Overview" })).toContainText("Review the greeting and its test.");

  // Arrow keys move between tabs and select them.
  await details.focus();
  await page.keyboard.press("ArrowRight");
  await expect(conversation).toBeFocused();
  await expect(conversation).toHaveAttribute("aria-selected", "true");
  await page.keyboard.press("Home");
  await expect(page.getByRole("tab", { name: /^Media/ })).toHaveAttribute("aria-selected", "true");
  await page.keyboard.press("End");
  await expect(conversation).toHaveAttribute("aria-selected", "true");
  await expect(page.getByRole("tabpanel")).toContainText("No comments yet");

  // One published comment and one of the viewer's own drafts.
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: "Published note on the whole PR." });
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: "Draft on the greeting.", filePath: "greeting.go", line: 4, side: "RIGHT", pending: true });
  await expect(conversation).toContainText("1");
  await expect(conversation.locator(".tab-draft")).toHaveText("+1 draft");
  await expect(page.locator(".conversation .draft-note")).toContainText("1 draft comment of yours is shown in the diff");
  await expect(page.locator(".review-bar .badge")).toHaveText("1");
  await expect(page.locator(".conversation .conv-item")).toHaveCount(1);
  await shot(page, "04-conversation-draft-count");

  await page.reload();
  await expect(conversation).toHaveAttribute("aria-selected", "true");
  await page.getByRole("tab", { name: /^Media/ }).click();
  await page.locator('input[type="file"]').setInputFiles({
    name: "greeting.png", mimeType: "image/png",
    buffer: Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a1VIAAAAASUVORK5CYII=", "base64"),
  });
  await expect(page.getByRole("img", { name: "greeting", exact: true })).toHaveJSProperty("naturalWidth", 1);
  await page.reload();
  await expect(page.getByRole("tab", { name: /^Media/ })).toHaveAttribute("aria-selected", "true");
});

test("review popover is a labelled dialog under its button and Escape returns focus", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  const trigger = page.locator(".review-bar").getByRole("button", { name: /^Comment/ });
  await trigger.click();
  const dialog = page.getByRole("dialog", { name: "Finish your review" });
  await expect(dialog).toBeVisible();
  await expect(dialog.getByRole("textbox", { name: "Review summary" })).toBeFocused();
  const t = (await trigger.boundingBox())!;
  const d = (await dialog.boundingBox())!;
  // Opens under its trigger, starting at its left edge.
  expect(Math.abs(d.x - t.x)).toBeLessThan(2);
  expect(d.y).toBeGreaterThanOrEqual(t.y + t.height);
  await shot(page, "05-review-popover-anchored");
  await page.keyboard.press("Escape");
  await expect(dialog).toBeHidden();
  await expect(trigger).toBeFocused();
});

test("on a phone the PR title gets its own readable line", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await longLinePR(app, page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(`${app.url}/prs/${pr.id}`);
  const title = page.getByRole("heading", { level: 1 });
  await expect(title).toContainText("Retry transient payment failures");
  const box = (await title.boundingBox())!;
  expect(box.width).toBeGreaterThan(300);
  // Long titles wrap (up to three lines) instead of collapsing to a few letters.
  expect(box.height).toBeGreaterThan(30);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(390);
  await shot(page, "06-phone-title");
});

test("Repositories panel: labelled, aligned forms, readable validation and the GitHub picker", async ({ app, page }) => {
  await app.signIn(page);
  const panel = page.locator(".home-side .repos");
  await expect(panel).toContainText("project");
  const hosted = panel.getByLabel("New hosted repository name");
  const source = panel.getByRole("textbox", { name: "Repository to add" });
  // The two forms don't touch, and their inputs end at the same x.
  const a = (await source.boundingBox())!;
  const b = (await hosted.boundingBox())!;
  expect(b.y - (a.y + a.height)).toBeGreaterThanOrEqual(12);
  expect(Math.abs(a.x + a.width - (b.x + b.width))).toBeLessThan(1);

  await hosted.fill("Team Notes!");
  const error = panel.getByRole("alert");
  await expect(error).toHaveText("Use letters, numbers, dots, hyphens or underscores, without spaces.");
  await expect(hosted).toHaveAttribute("aria-invalid", "true");
  await expect(hosted).toHaveAttribute("aria-describedby", "hosted-name-error");
  await expect(panel.getByRole("button", { name: "Create", exact: true })).toBeDisabled();
  await shot(page, "07-repos-hosted-validation");
  await hosted.fill("team-notes");
  await expect(error).toHaveCount(0);
  await expect(panel.getByRole("button", { name: "Create", exact: true })).toBeEnabled();
  await hosted.fill("");

  // The picker lists the GitHub account's repositories; adding is per repository.
  await panel.getByRole("button", { name: "Choose from your GitHub repositories…" }).click();
  const list = panel.getByRole("list", { name: "Your GitHub repositories" });
  await expect(list).toContainText("fixture/project");
  await shot(page, "08-repos-github-picker");
  await panel.getByRole("button", { name: "Close", exact: true }).click();
  await expect(list).toHaveCount(0);

  // New PR preselects a repository passed in the URL.
  await page.goto(`${app.url}/new?repo=project`);
  await expect(page.getByLabel("Repository", { exact: true })).toHaveValue("project");
  await expect(page.locator(".new-pr")).toContainText("Push your branch to GitHub first.");
});

// WorkOS without GitHub linking, as on a server with no GitHub OAuth app: nothing may
// point at GitHub actions that can't work. Uses the WorkOS protocol fixture, not live WorkOS.
test("without GitHub linking the inbox, panel and new-PR page offer only working paths", async ({ browser }, info) => {
  const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
  const bin = process.env.UNBOTTLE_E2E_BIN;
  if (!bin) throw new Error("Run this suite with the Playwright global setup");
  const dir = info.outputPath("testdata");
  const source = resolve(dir, "source");
  mkdirSync(source, { recursive: true });
  const env: NodeJS.ProcessEnv = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(UNBOTTLE_|GITHUB_|GH_|GIT_CONFIG)/.test(key)));
  Object.assign(env, {
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_AUTHOR_NAME: "Browser fixture", GIT_AUTHOR_EMAIL: "fixture@example.invalid",
    GIT_COMMITTER_NAME: "Browser fixture", GIT_COMMITTER_EMAIL: "fixture@example.invalid",
  });
  const git = (...args: string[]) => execFileSync("git", ["-C", source, ...args], { env, encoding: "utf8" }).trim();
  git("init", "-q", "-b", "main");
  writeFileSync(resolve(source, "notes.go"), 'package notes\n\nconst Title = "Notes"\n');
  git("add", "."); git("-c", "commit.gpgsign=false", "commit", "-qm", "Initial notes");
  git("checkout", "-qb", "feature/subtitle");
  writeFileSync(resolve(source, "notes.go"), 'package notes\n\nconst Title = "Team notes"\n\nconst Subtitle = "Decisions"\n');
  git("add", "."); git("-c", "commit.gpgsign=false", "commit", "-qm", "Add a subtitle");
  const bundle = resolve(dir, "notes.bundle");
  git("bundle", "create", bundle, "main", "feature/subtitle");
  const workos = `http://127.0.0.1:${await port()}`;
  const url = `http://127.0.0.1:${await port()}`;
  Object.assign(env, {
    UNBOTTLE_ADDR: url.slice("http://".length), UNBOTTLE_PUBLIC_URL: url,
    UNBOTTLE_DATA_DIR: resolve(dir, "data"), UNBOTTLE_WEB_DIR: resolve(web, "dist"),
    UNBOTTLE_AUTH_MODE: "workos",
    UNBOTTLE_WORKOS_API_KEY: "sk_test_fixture", UNBOTTLE_WORKOS_CLIENT_ID: "client_e2e", UNBOTTLE_WORKOS_BASE_URL: workos,
    UNBOTTLE_WORKOS_TENANTS: "acme=org_acme01,beta=org_beta01",
    UNBOTTLE_SECRET: randomBytes(32).toString("hex"),
  });
  const children: ChildProcess[] = [];
  const launch = (name: string, args: string[], log: string) => {
    const server = start(resolve(bin, name), args, env, info.outputPath(log));
    children.push(server.child);
    return server;
  };
  let succeeded = false;
  try {
    await launch("unbottle-fakeworkos", ["-addr", workos.slice(7), "-client", "client_e2e",
      "-member", "user_pat=pat@acme.example:org_acme01:member:Pat Example",
      "-member", "user_pat=pat@acme.example:org_beta01:member:Pat Example"], "workos.log").ready(`${workos}/sso/jwks/client_e2e`);
    await launch("unbottle-server", [], "server.log").ready(`${url}/readyz`);
    const page = await (await browser.newContext()).newPage();
    const errors: string[] = [];
    page.on("pageerror", (e) => errors.push(e.message));
    await page.goto(url);
    await page.getByRole("link", { name: "Sign in to Unbottle" }).click();
    await page.getByRole("button", { name: "pat@acme.example" }).click();

    // The workspace chooser uses the app's dark theme.
    await expect(page.getByRole("heading", { name: "Choose a workspace" })).toBeVisible();
    await expect(page.locator("body")).toHaveCSS("background-color", "rgb(13, 17, 23)");
    await expect(page.locator(".brand")).toContainText("Unbottle");
    await shot(page, "09-workspace-chooser");
    await page.getByRole("button", { name: "acme" }).click();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();

    // Empty inbox: no sentence about a GitHub link that doesn't exist.
    const empty = page.locator(".empty-card");
    await expect(empty).toContainText("No repositories available yet");
    await expect(empty).toContainText("once an administrator grants you access");
    await expect(empty).not.toContainText("link at the top");
    await expect(empty.getByRole("button", { name: /Link GitHub/ })).toHaveCount(0);
    const panel = page.locator(".home-side .repos");
    await expect(panel).toContainText("GitHub repositories aren't available on this server.");
    await expect(panel.getByRole("textbox", { name: "Repository to add" })).toHaveCount(0);
    const banner = page.locator(".identity-banner");
    await expect(banner).toContainText("GitHub linking isn't available on this server.");
    await shot(page, "10-nogh-empty-inbox");

    // The note can be dismissed, and stays dismissed.
    await banner.getByRole("button", { name: "Dismiss the GitHub linking note" }).click();
    await expect(page.locator(".identity-banner")).toHaveCount(0);
    await page.reload();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
    await expect(page.locator(".identity-banner")).toHaveCount(0);

    // The empty state's action leads to the hosted-repository form.
    await empty.getByRole("button", { name: "Create a hosted repository" }).click();
    await expect(panel.getByLabel("New hosted repository name")).toBeFocused();

    // New PR without a repository explains where to get one.
    await page.goto(`${url}/new`);
    await expect(page.getByText("No repository to open it in yet")).toBeVisible();
    await expect(page.getByLabel("Repository", { exact: true })).toHaveCount(0);
    await shot(page, "11-nogh-new-pr-empty");
    await page.getByRole("link", { name: "Go to Repositories" }).click();

    await panel.getByLabel("New hosted repository name").fill("notes");
    await panel.getByRole("button", { name: "Create", exact: true }).click();
    await expect(page.getByRole("heading", { name: "notes · access" })).toBeVisible();
    // The only administrator's Remove is unavailable, with the reason attached.
    const me = page.getByRole("list", { name: "Grants" }).getByRole("listitem");
    await expect(me).toHaveCount(1);
    await expect(me).toContainText("only administrator");
    await expect(me.getByRole("button", { name: "Remove" })).toBeDisabled();
    await expect(me.getByRole("button", { name: "Remove" })).toHaveAttribute("aria-describedby", /grant-hint-/);
    // Linking notes don't follow the person to repository pages.
    await expect(page.locator(".identity-banner")).toHaveCount(0);

    await page.getByLabel("Git bundle").setInputFiles(bundle);
    await page.getByRole("button", { name: "Import", exact: true }).click();
    const imported = page.getByRole("status").filter({ hasText: "Imported" });
    await expect(imported).toContainText("feature/subtitle");
    await shot(page, "12-nogh-access-sole-admin-import");
    await imported.getByRole("link", { name: "Open a pull request" }).click();
    await expect(page.getByLabel("Repository", { exact: true })).toHaveValue("notes");
    await expect(page.getByLabel("Merge", { exact: true })).toHaveValue("feature/subtitle");
    await expect(page.locator(".new-pr")).toContainText("Import your branch on the repository's Access page first");
    await shot(page, "13-nogh-new-pr-hosted");

    // A writer without GitHub edits a hosted repository's PR: controls follow repository
    // permission, not a linked GitHub account.
    await page.getByLabel("Title", { exact: true }).fill("Add a subtitle");
    await page.getByRole("button", { name: "Create PR", exact: true }).click();
    await expect(page.getByRole("heading", { name: "Add a subtitle", exact: true })).toBeVisible();
    const prId = Number(new URL(page.url()).pathname.split("/").pop());
    expect(((await (await page.request.get(`${url}/api/prs/${prId}`)).json()) as { permission: string }).permission).toBe("admin");
    await expect(page.getByRole("navigation", { name: "Walkthrough" }).getByRole("button", { name: "Edit", exact: true })).toBeVisible();
    // Hosted PRs merge in Unbottle (phase 2), never through GitHub.
    await expect(page.getByRole("button", { name: "Open on GitHub" })).toHaveCount(0);
    await page.locator(".review-bar").getByRole("button", { name: /^Merge/ }).click();
    await expect(page.getByRole("dialog", { name: "Merge into main" })).toContainText("Merges exactly");
    await page.keyboard.press("Escape");
    // Native PRs expose Reviewers/Assignees/Labels/Draft metadata in the Details panel.
    await page.getByRole("tab", { name: "Details" }).click();
    await expect(page.locator(".meta-panel")).toContainText("Reviewers");
    await expect(page.locator(".meta-panel").getByRole("button", { name: "Convert to draft" })).toBeVisible();
    const overview = page.getByRole("region", { name: "Overview" });
    await overview.getByRole("button", { name: "Edit title and description" }).click();
    await overview.getByRole("textbox", { name: "Title" }).fill("Add a subtitle to the notes page");
    await overview.getByRole("button", { name: "Save", exact: true }).click();
    await expect(page.getByRole("heading", { name: "Add a subtitle to the notes page", exact: true })).toBeVisible();
    // Native PR shows accurate non-GitHub waiting reason in Inbox.
    await page.getByRole("link", { name: "Inbox", exact: true }).click();
    const mineRow = page.locator(".pr-list li").filter({ hasText: "Add a subtitle to the notes page" });
    await expect(mineRow).toContainText("No reviewers requested");
    await expect(mineRow).not.toContainText("Not opened on GitHub yet");
    expect(errors).toEqual([]);
    succeeded = true;
  } finally {
    for (const child of children.reverse()) await stop(child);
    if (succeeded) rmSync(dir, { recursive: true, force: true });
  }
});

type Manifest = { files: { path: string; hunks: { id: string }[] }[] };

test("walkthrough proposals preview, refuse with a message, and accept or open in the editor", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const reviewer = await (await browser.newContext()).newPage();
  await app.signIn(reviewer, "reviewer");
  const diff = (await app.api(reviewer, "GET", `/api/prs/${pr.id}/diff`)) as Manifest;
  const hunks = diff.files.flatMap((f) => f.hunks.map((h) => h.id));
  const propose = (title: string) =>
    app.api(reviewer, "POST", `/api/prs/${pr.id}/walkthrough/proposals`, { rationale: "Tests first reads better.", sections: [{ title, hunks: hunks.slice().reverse() }] });
  await propose("Start from the test");

  await page.goto(`${app.url}/prs/${pr.id}`);
  const outline = page.getByRole("navigation", { name: "Walkthrough" });
  const banner = outline.locator(".proposal-banner");
  await expect(banner).toContainText("@reviewer proposed a walkthrough");
  await banner.getByRole("button", { name: "Preview" }).click();
  await expect(outline.locator(".outline-section").nth(1)).toContainText("Start from the test");
  await expect(banner).toContainText("Previewing");
  await shot(page, "14-proposal-preview");
  await banner.getByRole("button", { name: "Exit preview" }).click();
  await expect(outline.locator(".outline-section").nth(1)).not.toContainText("Start from the test");

  // A refused dismissal says why and leaves the proposal in place.
  await page.route(`**/api/prs/${pr.id}/walkthrough/proposals/*`, (route) =>
    route.request().method() === "DELETE" ? route.fulfill({ status: 403, contentType: "application/json", body: '{"error":"needs write access"}' }) : route.fallback(),
  );
  await banner.getByRole("button", { name: "Dismiss" }).click();
  await expect(banner).toContainText("needs write access");
  await page.unroute(`**/api/prs/${pr.id}/walkthrough/proposals/*`);
  await banner.getByRole("button", { name: "Dismiss" }).click();
  await expect(outline.locator(".proposal-banner")).toHaveCount(0);

  // Edit opens the proposal in the editor without saving it; Accept replaces the walkthrough.
  await propose("Behaviour first");
  await expect(banner).toContainText("@reviewer proposed a walkthrough");
  await banner.getByRole("button", { name: "Edit" }).click();
  await expect(page.locator(".wt-editor .title-input").first()).toHaveValue("Behaviour first");
  await page.locator(".wt-editor").getByRole("button", { name: "Cancel" }).click();
  await banner.getByRole("button", { name: "Accept" }).click();
  await expect(outline.locator(".proposal-banner")).toHaveCount(0);
  await expect(outline.locator(".outline-section").nth(1)).toContainText("Behaviour first");

  // The author of a proposal withdraws it rather than dismissing it.
  await propose("Another order");
  await reviewer.goto(`${app.url}/prs/${pr.id}`);
  await expect(reviewer.locator(".proposal-banner").getByRole("button", { name: "Withdraw" })).toBeVisible();
  await reviewer.locator(".proposal-banner").getByRole("button", { name: "Withdraw" }).click();
  await expect(reviewer.locator(".proposal-banner")).toHaveCount(0);
});

test("loading, diff failure, a failed comment and a failed overview save keep the reader's work", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  // Loading: a skeleton while the PR is on its way.
  let release!: () => void;
  const held = new Promise<void>((r) => (release = r));
  await page.route(`**/api/prs/${pr.id}`, async (route) => {
    await held;
    await route.fallback();
  });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.getByLabel("Loading pull request")).toBeVisible();
  release();
  await page.unroute(`**/api/prs/${pr.id}`);

  // The diff fails, then loads on Try again.
  await page.route(`**/api/prs/${pr.id}/diff*`, (route) => route.fulfill({ status: 500, contentType: "application/json", body: '{"error":"git is busy"}' }));
  await page.reload();
  await expect(page.getByRole("alert").filter({ hasText: "Couldn't compute the diff" })).toContainText("git is busy");
  await page.unroute(`**/api/prs/${pr.id}/diff*`);
  await page.getByRole("button", { name: "Try again" }).click();
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");

  // A line comment that fails to save stays in the box, with the reason.
  await page.route(`**/api/prs/${pr.id}/comments`, (route) =>
    route.request().method() === "POST" ? route.fulfill({ status: 503, contentType: "application/json", body: '{"error":"database is locked"}' }) : route.fallback(),
  );
  await page.locator(".line.add").filter({ hasText: "Hello from Unbottle" }).locator(".ln").last().click();
  const box = page.getByRole("textbox", { name: "Comment", exact: true });
  await box.fill("Keep this text.");
  await page.getByRole("button", { name: "Comment now" }).click();
  await expect(page.locator(".composer").getByRole("alert")).toContainText("database is locked");
  await expect(box).toHaveValue("Keep this text.");
  await shot(page, "15-comment-save-failed");
  await page.unroute(`**/api/prs/${pr.id}/comments`);
  await page.getByRole("button", { name: "Comment now" }).click();
  await expect(page.locator(".thread")).toContainText("Keep this text.");

  const overview = page.getByRole("region", { name: "Overview" });
  await overview.getByRole("button", { name: "Edit title and description" }).click();
  const title = overview.getByRole("textbox", { name: "Title" });
  await title.fill("");
  await expect(overview.getByRole("button", { name: "Save" })).toBeDisabled();
  await title.fill("A clearer greeting, edited");
  await page.route(`**/api/prs/${pr.id}`, (route) =>
    route.request().method() === "PATCH" ? route.fulfill({ status: 409, contentType: "application/json", body: '{"error":"changed on GitHub meanwhile"}' }) : route.fallback(),
  );
  await overview.getByRole("button", { name: "Save" }).click();
  await expect(overview.getByRole("alert")).toHaveText("Couldn't save: changed on GitHub meanwhile");
  await expect(title).toHaveValue("A clearer greeting, edited");
  await expect(page.getByRole("heading", { level: 1 })).toHaveText("A clearer greeting");
});

test("popovers and pickers in the PR header close on Escape and return focus", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");

  for (const [name, dialog] of [
    [/checks/, "Checks"],
    [/^Merge/, "Merge"],
  ] as const) {
    const trigger = page.locator(".review-bar").getByRole("button", { name });
    await trigger.click();
    await expect(page.getByRole("dialog", { name: dialog })).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(page.getByRole("dialog", { name: dialog })).toBeHidden();
    await expect(trigger).toBeFocused();
  }

  const sync = page.getByRole("button", { name: "All changes copied to GitHub" });
  await sync.click();
  await expect(page.getByRole("dialog", { name: "GitHub sync" })).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("dialog", { name: "GitHub sync" })).toBeHidden();
  await expect(sync).toBeFocused();
  // A click elsewhere closes it too.
  await sync.click();
  await page.locator(".diff-pane").click({ position: { x: 5, y: 5 } });
  await expect(page.getByRole("dialog", { name: "GitHub sync" })).toBeHidden();

  await page.getByRole("tab", { name: "Details" }).click();
  const add = page.getByRole("button", { name: "Add reviewers" });
  await add.click();
  await expect(page.getByRole("textbox", { name: "Find reviewers" })).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("textbox", { name: "Find reviewers" })).toHaveCount(0);
  await expect(add).toBeFocused();
});

test("comparing against an earlier push shows a banner and a way back", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-q", "feature/greeting");
  writeFileSync(resolve(source, "greeting.go"), 'package greeting\n\nfunc Message() string {\n\treturn "Hello again from Unbottle"\n}\n');
  app.git("-c", "commit.gpgsign=false", "commit", "-qam", "Second push");
  await page.goto(`${app.url}/prs/${pr.id}`);
  await page.getByRole("button", { name: "Refresh" }).click();
  const compare = page.getByRole("combobox", { name: "Compare against an earlier push" });
  await expect(compare.locator("option")).toHaveCount(2);
  await compare.selectOption({ index: 1 });
  await expect(page).toHaveURL(/since=/);
  await expect(page.locator(".since-banner")).toContainText("Showing changes since");
  await expect(page.locator(".diff-pane")).toContainText("Hello again from Unbottle");
  await shot(page, "16-compare-since");
  await page.locator(".since-banner").getByRole("link", { name: "Show all changes" }).click();
  await expect(page.locator(".since-banner")).toHaveCount(0);
  await expect(compare).toHaveValue("");
});

// A linked account whose GitHub authorization stopped working (revoked, or an organization
// approved later) is reconnected from Settings without disconnecting first. WorkOS and
// GitHub protocol fixtures only.
test("Settings reconnects a linked GitHub account through the same link flow", async ({ browser }, info) => {
  const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
  const bin = process.env.UNBOTTLE_E2E_BIN;
  if (!bin) throw new Error("Run this suite with the Playwright global setup");
  const dir = info.outputPath("testdata");
  mkdirSync(dir, { recursive: true });
  const env: NodeJS.ProcessEnv = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(UNBOTTLE_|GITHUB_|GH_|GIT_CONFIG)/.test(key)));
  const github = `http://127.0.0.1:${await port()}`;
  const workos = `http://127.0.0.1:${await port()}`;
  const url = `http://127.0.0.1:${await port()}`;
  Object.assign(env, {
    GIT_CONFIG_GLOBAL: "/dev/null",
    UNBOTTLE_ADDR: url.slice("http://".length), UNBOTTLE_PUBLIC_URL: url,
    UNBOTTLE_DATA_DIR: resolve(dir, "data"), UNBOTTLE_WEB_DIR: resolve(web, "dist"),
    UNBOTTLE_AUTH_MODE: "workos",
    UNBOTTLE_WORKOS_API_KEY: "sk_test_fixture", UNBOTTLE_WORKOS_CLIENT_ID: "client_e2e", UNBOTTLE_WORKOS_BASE_URL: workos,
    UNBOTTLE_WORKOS_TENANTS: "acme=org_acme01",
    UNBOTTLE_SECRET: randomBytes(32).toString("hex"),
    UNBOTTLE_GITHUB_API_URL: `${github}/api/v3`, UNBOTTLE_GITHUB_WEB_URL: github,
    UNBOTTLE_GITHUB_CLIENT_ID: "browser-fixture", UNBOTTLE_GITHUB_CLIENT_SECRET: "browser-fixture",
  });
  const children: ChildProcess[] = [];
  const launch = (name: string, args: string[], log: string) => {
    const server = start(resolve(bin, name), args, env, info.outputPath(log));
    children.push(server.child);
    return server;
  };
  let succeeded = false;
  try {
    await launch("unbottle-fakegh", ["-addr", github.slice(7), "-head", "0".repeat(40)], "github.log").ready(`${github}/api/v3/user`);
    await launch("unbottle-fakeworkos", ["-addr", workos.slice(7), "-client", "client_e2e", "-member", "user_alice=alice@acme.example:org_acme01:member"], "workos.log").ready(
      `${workos}/sso/jwks/client_e2e`,
    );
    await launch("unbottle-server", [], "server.log").ready(`${url}/readyz`);
    const page = await (await browser.newContext()).newPage();
    const errors: string[] = [];
    page.on("pageerror", (e) => errors.push(e.message));
    await page.goto(url);
    await page.getByRole("link", { name: "Sign in to Unbottle" }).click();
    await page.getByRole("button", { name: "alice@acme.example" }).click();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
    expect((await fetch(`${github}/_fake/login?as=alice`, { method: "POST" })).ok).toBe(true);
    // Linking is offered as a button in the inbox banner.
    await page.locator(".identity-banner").getByRole("button", { name: "Link GitHub account" }).click();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
    await expect(page.locator(".home-side")).toContainText("Signed in as @alice");

    await page.goto(`${url}/settings`);
    await expect(page.getByText("Linked as @alice")).toBeVisible();
    await expect(page.getByText("stay saved in Unbottle")).toBeVisible();
    await expect(page.getByRole("button", { name: "Disconnect" })).toBeVisible();
    await shot(page, "17-settings-reconnect");
    await page.getByRole("button", { name: "Reconnect GitHub" }).click();
    await expect(page).toHaveURL(`${url}/settings`);
    await expect(page.getByText("Linked as @alice")).toBeVisible();
    await expect(page.getByRole("heading", { name: "GitHub account" })).toBeVisible();
    expect(errors).toEqual([]);
    succeeded = true;
  } finally {
    for (const child of children.reverse()) await stop(child);
    if (succeeded) rmSync(dir, { recursive: true, force: true });
  }
});

// A reviewer with read access (GitHub "pull" on the fixture repository) reviews and
// comments, resolves their own thread, and sees no controls for changes the server refuses
// them; the server still refuses those changes when called directly.
test("a read-only reviewer gets review controls only, and the server still refuses writes", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const base = `/api/prs/${pr.id}`;
  const authorComment = (await app.api(page, "POST", `${base}/comments`, {
    body: 'Use a constant:\n```suggestion\n\treturn greetingText\n```', filePath: "greeting.go", line: 4, side: "RIGHT",
  })) as { id: number };
  expect((await fetch(`${app.github}/_fake/permission?repo=fixture/project&login=reviewer&perm=pull`, { method: "POST" })).ok).toBe(true);

  const reader = await (await browser.newContext()).newPage();
  await app.signIn(reader, "reviewer");
  expect(((await app.api(reader, "GET", base)) as { permission: string }).permission).toBe("read");
  const own = (await app.api(reader, "POST", `${base}/comments`, { body: "Reader's own question.", filePath: "greeting.go", line: 4, side: "RIGHT" })) as { id: number };
  await app.api(reader, "POST", `${base}/walkthrough/proposals`, {
    sections: [{ title: "Reader's order", hunks: ((await app.api(reader, "GET", `${base}/diff`)) as { files: { hunks: { id: string }[] }[] }).files.flatMap((f) => f.hunks.map((h) => h.id)) }],
  });
  await reader.goto(`${app.url}/prs/${pr.id}`);
  await expect(reader.locator(".diff-pane")).toContainText("Hello from Unbottle");

  // Review and comment stay available; merge, walkthrough editing and accepting don't.
  await expect(reader.locator(".review-bar").getByRole("button", { name: "Review", exact: true })).toBeVisible();
  await expect(reader.locator(".review-bar").getByRole("button", { name: /^Merge/ })).toHaveCount(0);
  const outline = reader.getByRole("navigation", { name: "Walkthrough" });
  await expect(outline.getByRole("button", { name: "Edit", exact: true })).toHaveCount(0);
  const banner = outline.locator(".proposal-banner");
  await expect(banner.getByRole("button", { name: "Preview" })).toBeVisible();
  await expect(banner.getByRole("button", { name: "Withdraw" })).toBeVisible();
  await expect(banner.getByRole("button", { name: "Accept" })).toHaveCount(0);
  await expect(banner.getByRole("button", { name: "Edit" })).toHaveCount(0);

  // Threads: Resolve on the reader's own thread only; the suggestion says why it can't be committed.
  const conversation = reader.locator(".conversation");
  await reader.getByRole("tab", { name: /^Conversation/ }).click();
  const theirs = conversation.locator(".conv-item").filter({ hasText: "Use a constant" });
  const mine = conversation.locator(".conv-item").filter({ hasText: "Reader's own question." });
  await expect(theirs.getByRole("button", { name: "Resolve" })).toHaveCount(0);
  await expect(theirs.getByRole("button", { name: /Commit suggestion/ })).toHaveCount(0);
  await expect(theirs).toContainText("Committing suggestions needs write access to the repository.");
  await expect(mine.getByRole("button", { name: "Resolve" })).toBeVisible();
  await mine.getByRole("button", { name: "Resolve" }).click();
  await expect.poll(async () => ((await app.api(reader, "GET", `${base}/comments`)) as { id: number; resolved: boolean }[]).find((c) => c.id === own.id)?.resolved).toBe(true);

  await expect(reader.getByRole("region", { name: "Overview" })).toContainText("Review the greeting and its test.");
  await expect(reader.getByRole("region", { name: "Overview" }).getByRole("button")).toHaveCount(0);
  await reader.getByRole("tab", { name: "Details" }).click();
  await expect(reader.locator(".meta-panel").getByRole("button", { name: /^Add / })).toHaveCount(0);
  await expect(reader.locator(".meta-panel").getByRole("button", { name: /draft|Ready for review/ })).toHaveCount(0);
  await shot(reader, "18-read-only-reviewer-overview");

  // The server's answers are unchanged: the hidden controls' requests are refused.
  const me = await (await reader.request.get(`${app.url}/api/me`)).json();
  const call = (method: string, path: string, data: unknown) => reader.request.fetch(`${app.url}${path}`, { method, data, headers: { "X-CSRF-Token": me.csrf } });
  expect((await call("PATCH", base, { title: "Reader rename" })).status()).toBe(403);
  expect((await call("PATCH", `/api/comments/${authorComment.id}`, { resolved: true })).status()).toBe(403);
  expect((await call("PATCH", `${base}/meta`, { addAssignees: ["reviewer"] })).status()).toBe(403);
  expect((await call("POST", `${base}/merge`, { method: "squash" })).status()).toBe(403);

  // The author, with write access, still has every control.
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".review-bar").getByRole("button", { name: /^Merge/ })).toBeVisible();
  await page.getByRole("tab", { name: /^Conversation/ }).click();
  const authorView = page.locator(".conversation .conv-item").filter({ hasText: "Reader's own question." });
  await expect(authorView.getByRole("button", { name: "Unresolve" })).toBeVisible();
  await expect(page.locator(".conversation").getByRole("button", { name: "Commit suggestion", exact: true })).toBeVisible();
});

test("an unsaved description survives a failed reload of the PR, and a comparison closes the open comment box", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const card = page.getByRole("region", { name: "Overview" });
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await card.getByRole("textbox", { name: "Description (Markdown)" }).fill("A draft that must survive.");
  await page.route(`**/api/prs/${pr.id}`, (route) =>
    route.request().method() === "GET" ? route.fulfill({ status: 503, contentType: "application/json", body: '{"error":"database is busy"}' }) : route.fallback(),
  );
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(page.getByRole("heading", { name: "Couldn't load this pull request" })).toBeVisible({ timeout: 15_000 });
  await page.unroute(`**/api/prs/${pr.id}`);
  await page.getByRole("button", { name: "Try again" }).click();
  await expect(card.getByRole("textbox", { name: "Description (Markdown)" })).toHaveValue("A draft that must survive.");
  await card.getByRole("button", { name: "Cancel" }).click();

  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-q", "feature/greeting");
  writeFileSync(resolve(source, "notes.txt"), "a second push\n");
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Second push");
  await page.getByRole("button", { name: "Refresh" }).click();
  const compare = page.getByRole("combobox", { name: "Compare against an earlier push" });
  await expect(compare.locator("option")).toHaveCount(2);
  await page.locator(".line.add").filter({ hasText: "Hello from Unbottle" }).locator(".ln").last().click();
  await page.getByRole("textbox", { name: "Comment", exact: true }).fill("Unsent thought on the greeting.");
  await page.locator(".diff-scroll").evaluate((e) => e.scrollTo(0, e.scrollHeight));
  await expect(card.getByRole("heading", { name: "Overview" })).not.toBeInViewport();
  await compare.selectOption({ index: 1 });
  await expect(page.locator(".since-banner")).toBeVisible();
  await expect(page.locator(".diff-pane")).toContainText("a second push");
  await expect(page.locator(".diff-scroll .composer")).toHaveCount(0);
  await expect(card.getByRole("heading", { name: "Overview" })).toBeInViewport();
  await expect(page.locator(".diff-scroll")).toHaveJSProperty("scrollTop", 0);
  await page.locator(".since-banner").getByRole("link", { name: "Show all changes" }).click();
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  await expect(page.locator(".diff-scroll .composer")).toHaveCount(0);
  await page.locator(".line.add").filter({ hasText: "Hello from Unbottle" }).locator(".ln").last().click();
  await expect(page.getByRole("textbox", { name: "Comment", exact: true })).toHaveValue("Unsent thought on the greeting.");
  expect(((await app.api(page, "GET", `/api/prs/${pr.id}/comments`)) as unknown[]).length).toBe(0);
});

test("a save that finishes after the editor was reopened keeps the newer draft, and losing write access closes the editor", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const card = page.getByRole("region", { name: "Overview" });
  const body = card.getByRole("textbox", { name: "Description (Markdown)" });
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await body.fill("The first draft, submitted.");
  let releaseSave!: () => void;
  const saveHeld = new Promise<void>((r) => (releaseSave = r));
  await page.route(`**/api/prs/${pr.id}`, async (route) => {
    if (route.request().method() !== "PATCH") return route.fallback();
    await saveHeld;
    await route.fallback();
  });
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect(card.getByRole("button", { name: "Saving…" })).toBeDisabled();
  await card.getByRole("button", { name: "Cancel" }).click();
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await body.fill("A second draft, still being written.");
  releaseSave();
  await expect.poll(async () => ((await app.api(page, "GET", `/api/prs/${pr.id}`)) as { body: string }).body).toBe("The first draft, submitted.");
  await expect(card.locator(".md")).toHaveCount(0);
  await expect(body).toHaveValue("A second draft, still being written.");
  await page.unroute(`**/api/prs/${pr.id}`);

  await page.route(`**/api/prs/${pr.id}`, (route) =>
    route.request().method() === "GET" ? route.fulfill({ status: 403, contentType: "application/json", body: '{"error":"no access to this repository"}' }) : route.fallback(),
  );
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(page.getByRole("heading", { name: "Couldn't load this pull request" })).toBeVisible({ timeout: 15_000 });
  await page.unroute(`**/api/prs/${pr.id}`);
  await page.route(`**/api/prs/${pr.id}`, async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...(await response.json()), permission: "read" } });
  });
  await page.getByRole("button", { name: "Try again" }).click();
  await expect(card.locator(".md")).toHaveText("The first draft, submitted.");
  await expect(card.getByRole("textbox")).toHaveCount(0);
  await expect(card.getByRole("button")).toHaveCount(0);
});

test("a double-click on Save sends one save and reports one outcome", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const card = page.getByRole("region", { name: "Overview" });
  const saves: string[] = [];
  page.on("request", (r) => {
    if (r.method() === "PATCH" && r.url().endsWith(`/api/prs/${pr.id}`)) saves.push(r.postData() ?? "");
  });
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await card.getByRole("textbox", { name: "Description (Markdown)" }).fill("Saved with a double-click.");
  await card.getByRole("button", { name: "Save", exact: true }).dblclick();
  await expect(card.locator(".md")).toHaveText("Saved with a double-click.");
  await expect(card.getByRole("button", { name: "Edit title and description" })).toBeVisible();
  await expect(card.getByRole("alert")).toHaveCount(0);
  expect(saves).toHaveLength(1);
  expect(await app.api(page, "GET", `/api/prs/${pr.id}`)).toMatchObject({ body: "Saved with a double-click.", textRevision: 2 });
});

test("when someone else changed the description meanwhile, the editor keeps the person's text and shows exactly what it would replace", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const other = await (await browser.newContext()).newPage();
  await app.signIn(other, "reviewer");
  await page.goto(`${app.url}/prs/${pr.id}`);
  const card = page.getByRole("region", { name: "Overview" });
  const body = card.getByRole("textbox", { name: "Description (Markdown)" });
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await body.fill("The author's own wording.");
  let holdReads = true;
  await page.route(`**/api/prs/${pr.id}`, (route) => (route.request().method() === "GET" && holdReads ? new Promise<void>(() => {}) : route.fallback()));
  const stored = async () => (await app.api(other, "GET", `/api/prs/${pr.id}`)) as { body: string; textRevision: number };

  await app.api(other, "PATCH", `/api/prs/${pr.id}`, { body: "The reviewer's rewrite." });
  await card.getByRole("button", { name: "Save", exact: true }).click();
  const conflict = card.locator(".overview-conflict");
  await expect(conflict).toContainText("The title or description changed while you were editing. Your text is still in the editor.");
  await expect(conflict.locator(".overview-current .md")).toHaveText("The reviewer's rewrite.");
  await expect(body).toHaveValue("The author's own wording.");
  expect(await stored()).toMatchObject({ body: "The reviewer's rewrite.", textRevision: 2 });

  await app.api(other, "PATCH", `/api/prs/${pr.id}`, { body: "The reviewer's second rewrite, not yet shown." });
  await conflict.getByRole("button", { name: "Replace it with mine" }).click();
  await expect(conflict.locator(".overview-current .md")).toHaveText("The reviewer's second rewrite, not yet shown.");
  expect(await stored()).toMatchObject({ body: "The reviewer's second rewrite, not yet shown.", textRevision: 3 });

  holdReads = false;
  await conflict.getByRole("button", { name: "Replace it with mine" }).click();
  await expect(card.locator(".md")).toHaveText("The author's own wording.");
  await expect(conflict).toHaveCount(0);
  expect(await stored()).toMatchObject({ body: "The author's own wording.", textRevision: 4 });
});

test("a save that succeeds after the reader lost access leaves the page showing that the PR can't be read", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const card = page.getByRole("region", { name: "Overview" });
  let releaseSave!: () => void;
  const saveHeld = new Promise<void>((r) => (releaseSave = r));
  let releaseRead!: () => void;
  const readHeld = new Promise<void>((r) => (releaseRead = r));
  let refuseReads = false;
  let holdReads = false;
  let readAsked!: () => void;
  const readWasAsked = new Promise<void>((r) => (readAsked = r));
  await page.route(`**/api/prs/${pr.id}`, async (route) => {
    if (route.request().method() === "PATCH") {
      const response = await route.fetch();
      await saveHeld;
      return route.fulfill({ response });
    }
    if (route.request().method() !== "GET") return route.fallback();
    if (holdReads) {
      readAsked();
      await readHeld;
    }
    if (refuseReads) return route.fulfill({ status: 404, contentType: "application/json", body: '{"error":"not found"}' }).catch(() => {});
    return route.fallback().catch(() => {});
  });
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await card.getByRole("textbox", { name: "Description (Markdown)" }).fill("Saved just before access ended.");
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(async () => ((await app.api(page, "GET", `/api/prs/${pr.id}`)) as { body: string }).body).toBe("Saved just before access ended.");
  refuseReads = true;
  await page.getByRole("button", { name: "Refresh" }).click();
  const notFound = page.getByRole("heading", { name: "Pull request not found" });
  await expect(notFound).toBeVisible({ timeout: 15_000 });
  holdReads = true;
  releaseSave();
  await readWasAsked;
  await expect(notFound).toBeVisible();
  await expect(page.getByRole("region", { name: "Overview" })).toHaveCount(0);
  releaseRead();
  await expect(notFound).toBeVisible();
  await expect(page.getByRole("region", { name: "Overview" })).toHaveCount(0);
});

test("after a save that never answers and a reload, the server keeps the save it accepted and refuses the other", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const card = page.getByRole("region", { name: "Overview" });
  const body = card.getByRole("textbox", { name: "Description (Markdown)" });
  const stuck: Record<string, unknown>[] = [];
  let holdSaves = true;
  await page.route(`**/api/prs/${pr.id}`, (route) => {
    if (route.request().method() !== "PATCH" || !holdSaves) return route.fallback();
    stuck.push(route.request().postDataJSON());
    return new Promise<void>(() => {});
  });
  const stored = async () => ((await app.api(page, "GET", `/api/prs/${pr.id}`)) as { body: string }).body;

  await card.getByRole("button", { name: "Edit title and description" }).click();
  await body.fill("Sent first, arrives last.");
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => stuck.length).toBe(1);
  holdSaves = false;
  await page.reload();
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await body.fill("Saved after the reload.");
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect(card.locator(".md")).toHaveText("Saved after the reload.");
  const late = await page.request.fetch(`${app.url}/api/prs/${pr.id}`, {
    method: "PATCH", data: stuck[0], headers: { "X-CSRF-Token": (await (await page.request.get(`${app.url}/api/me`)).json()).csrf },
  });
  expect(late.status()).toBe(409);
  expect(await stored()).toBe("Saved after the reload.");

  holdSaves = true;
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await body.fill("Sent before a reload, arrives first.");
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => stuck.length).toBe(2);
  holdSaves = false;
  await page.reload();
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await body.fill("Written after the reload, based on what it showed.");
  await app.api(page, "PATCH", `/api/prs/${pr.id}`, stuck[1]);
  await card.getByRole("button", { name: "Save", exact: true }).click();
  const conflict = card.locator(".overview-conflict");
  await expect(conflict).toContainText("The title or description changed while you were editing. Your text is still in the editor.");
  await expect(conflict.locator(".overview-current .md")).toHaveText("Sent before a reload, arrives first.");
  await expect(body).toHaveValue("Written after the reload, based on what it showed.");
  expect(await stored()).toBe("Sent before a reload, arrives first.");
});

test("a save that answers after access was lost and restored leaves the draft opened since then open with its text", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const card = page.getByRole("region", { name: "Overview" });
  const body = card.getByRole("textbox", { name: "Description (Markdown)" });
  const save = card.getByRole("button", { name: "Save", exact: true });
  let releaseSave!: () => void;
  const saveHeld = new Promise<void>((r) => (releaseSave = r));
  let refuseReads = false;
  await page.route(`**/api/prs/${pr.id}`, async (route) => {
    if (route.request().method() === "PATCH") {
      await saveHeld;
      return route.fallback().catch(() => {});
    }
    if (refuseReads) return route.fulfill({ status: 403, contentType: "application/json", body: '{"error":"no access to this repository"}' }).catch(() => {});
    return route.fallback().catch(() => {});
  });
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await body.fill("Saved before access was lost.");
  await save.click();
  refuseReads = true;
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(page.getByRole("heading", { name: "Couldn't load this pull request" })).toBeVisible({ timeout: 15_000 });
  refuseReads = false;
  await page.getByRole("button", { name: "Try again" }).click();
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await body.fill("Written after access came back.");
  const saved = page.waitForResponse((r) => r.url().endsWith(`/api/prs/${pr.id}`) && r.request().method() === "PATCH");
  releaseSave();
  expect((await saved).status()).toBe(200);
  await page.waitForResponse((r) => r.url().endsWith(`/api/prs/${pr.id}`) && r.request().method() === "GET");
  await expect(save).toBeEnabled();
  await expect(body).toHaveValue("Written after access came back.");

  await save.click();
  const conflict = card.locator(".overview-conflict");
  await expect(conflict.locator(".overview-current .md")).toHaveText("Saved before access was lost.");
  await expect(body).toHaveValue("Written after access came back.");
  await conflict.getByRole("button", { name: "Replace it with mine" }).click();
  await expect(card.locator(".md")).toHaveText("Written after access came back.");
  expect(await app.api(page, "GET", `/api/prs/${pr.id}`)).toMatchObject({ body: "Written after access came back.", textRevision: 3 });
});

test("a save that never answers does not hold back a draft opened after access was lost and restored", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const other = await (await browser.newContext()).newPage();
  await app.signIn(other, "reviewer");
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const card = page.getByRole("region", { name: "Overview" });
  const edit = card.getByRole("button", { name: "Edit title and description" });
  const body = card.getByRole("textbox", { name: "Description (Markdown)" });
  let saves = 0;
  let refuseReads = false;
  await page.route(`**/api/prs/${pr.id}`, (route) => {
    if (route.request().method() === "PATCH" && ++saves === 1) return new Promise<void>(() => {});
    if (route.request().method() === "GET" && refuseReads) return route.fulfill({ status: 404, contentType: "application/json", body: '{"error":"not found"}' });
    return route.fallback();
  });
  await edit.click();
  await body.fill("Sent before access was lost, never answered.");
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => saves).toBe(1);
  refuseReads = true;
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(page.getByRole("heading", { name: "Pull request not found" })).toBeVisible({ timeout: 15_000 });
  refuseReads = false;
  await app.api(other, "PATCH", `/api/prs/${pr.id}`, { title: pr.title });
  await edit.click();
  await card.getByRole("button", { name: "Cancel" }).click();
  await edit.click();
  await body.fill("Written after access came back.");
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect(card.locator(".md")).toHaveText("Written after access came back.");
  expect(saves).toBe(2);
});

test("a save whose answer was lost is saved once, and saving again closes the editor", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const card = page.getByRole("region", { name: "Overview" });
  const body = card.getByRole("textbox", { name: "Description (Markdown)" });
  let saves = 0;
  await page.route(`**/api/prs/${pr.id}`, async (route) => {
    if (route.request().method() !== "PATCH") return route.fallback();
    if (++saves > 1) return route.fallback();
    await route.fetch();
    return route.abort("connectionreset");
  });
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await body.fill("Saved, but its answer was lost.");
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect(card.getByRole("alert")).toContainText("Couldn't save");
  expect(await app.api(page, "GET", `/api/prs/${pr.id}`)).toMatchObject({ body: "Saved, but its answer was lost.", textRevision: 2 });
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect(card.locator(".md")).toHaveText("Saved, but its answer was lost.");
  await expect(card.getByRole("textbox")).toHaveCount(0);
  await expect(card.locator(".overview-conflict")).toHaveCount(0);
  expect(saves).toBe(2);
  expect(await app.api(page, "GET", `/api/prs/${pr.id}`)).toMatchObject({ body: "Saved, but its answer was lost.", textRevision: 2 });
});

test("Edit is not offered while the PR is being read again, so an editor can't open on text about to be replaced", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const card = page.getByRole("region", { name: "Overview" });
  const edit = card.getByRole("button", { name: "Edit title and description" });
  let releaseReads!: () => void;
  let readsHeld = new Promise<void>((r) => (releaseReads = r));
  let holdReads = false;
  let readAsked!: () => void;
  let readWasAsked = new Promise<void>((r) => (readAsked = r));
  await page.route(`**/api/prs/${pr.id}`, async (route) => {
    if (route.request().method() === "GET" && holdReads) {
      readAsked();
      await readsHeld;
    }
    return route.fallback().catch(() => {});
  });
  holdReads = true;
  await page.getByRole("button", { name: "Refresh" }).click();
  await readWasAsked;
  await expect(edit).toHaveCount(0);
  holdReads = false;
  releaseReads();
  await expect(edit).toBeVisible();

  await edit.click();
  await card.getByRole("textbox", { name: "Description (Markdown)" }).fill("Saved while the next read is held.");
  readsHeld = new Promise<void>((r) => (releaseReads = r));
  readWasAsked = new Promise<void>((r) => (readAsked = r));
  holdReads = true;
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await readWasAsked;
  await expect(card.getByRole("textbox")).toHaveCount(0);
  await expect(edit).toHaveCount(0);
  holdReads = false;
  releaseReads();
  await expect(card.locator(".md")).toHaveText("Saved while the next read is held.");
  await expect(edit).toBeVisible();
  await edit.click();
  await expect(card.getByRole("textbox", { name: "Description (Markdown)" })).toHaveValue("Saved while the next read is held.");
  await card.getByRole("textbox", { name: "Description (Markdown)" }).fill("Saved again without a conflict.");
  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect(card.locator(".md")).toHaveText("Saved again without a conflict.");
  await expect(card.locator(".overview-conflict")).toHaveCount(0);
});

test("a conflict that answers after access was lost and restored stays with its own editor, not the one opened since", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const path = `/api/prs/${pr.id}`;
  const other = await (await browser.newContext()).newPage();
  await app.signIn(other, "reviewer");
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const card = page.getByRole("region", { name: "Overview" });
  const body = card.getByRole("textbox", { name: "Description (Markdown)" });
  const edit = card.getByRole("button", { name: "Edit title and description" });
  const conflict = card.locator(".overview-conflict");
  await edit.click();
  await body.fill("Draft from before access was lost.");
  let refuseReads = false;
  let releaseOldConflict!: () => void;
  const oldConflictHeld = new Promise<void>((r) => (releaseOldConflict = r));
  let oldConflictReady!: (status: number) => void;
  const oldConflictStatus = new Promise<number>((r) => (oldConflictReady = r));
  const saves: unknown[] = [];
  await page.route(`**${path}`, async (route) => {
    if (route.request().method() === "PATCH") {
      saves.push(route.request().postDataJSON());
      if (saves.length > 1) return route.fallback();
      const response = await route.fetch();
      oldConflictReady(response.status());
      await oldConflictHeld;
      return route.fulfill({ response });
    }
    if (route.request().method() === "GET" && refuseReads) return route.fulfill({ status: 403, contentType: "application/json", body: '{"error":"no access to this repository"}' });
    return route.fallback();
  });

  await app.api(other, "PATCH", path, { body: "Collaborator's revision 2." });
  await card.getByRole("button", { name: "Save", exact: true }).click();
  expect(await oldConflictStatus).toBe(409);
  refuseReads = true;
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(page.getByRole("heading", { name: "Couldn't load this pull request" })).toBeVisible({ timeout: 15_000 });
  refuseReads = false;
  await page.getByRole("button", { name: "Try again" }).click();
  await expect(card.locator(".md")).toHaveText("Collaborator's revision 2.");
  await edit.click();
  await expect(body).toHaveValue("Collaborator's revision 2.");
  await body.fill("Draft from after access returned.");
  await expect(card.getByRole("button", { name: "Save", exact: true })).toBeEnabled();

  const oldAnswer = page.waitForResponse((r) => r.url().endsWith(path) && r.request().method() === "PATCH");
  releaseOldConflict();
  expect((await oldAnswer).status()).toBe(409);
  await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => setTimeout(r, 0)))));
  expect(await conflict.count()).toBe(0);
  expect(await card.getByRole("alert").count()).toBe(0);
  await expect(body).toHaveValue("Draft from after access returned.");

  await card.getByRole("button", { name: "Save", exact: true }).click();
  await expect(card.locator(".md")).toHaveText("Draft from after access returned.");
  expect(saves).toMatchObject([
    { expectedTextRevision: 1, body: "Draft from before access was lost." },
    { expectedTextRevision: 2, body: "Draft from after access returned." },
  ]);
});

test("on a conflict, a blank title can't be sent with Replace it with mine any more than with Save", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const other = await (await browser.newContext()).newPage();
  await app.signIn(other, "reviewer");
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane")).toContainText("Hello from Unbottle");
  const card = page.getByRole("region", { name: "Overview" });
  const saves: unknown[] = [];
  page.on("request", (r) => {
    if (r.method() === "PATCH" && r.url().endsWith(`/api/prs/${pr.id}`)) saves.push(r.postDataJSON());
  });
  await card.getByRole("button", { name: "Edit title and description" }).click();
  await card.getByRole("textbox", { name: "Description (Markdown)" }).fill("The author's draft.");
  await app.api(other, "PATCH", `/api/prs/${pr.id}`, { body: "The reviewer's rewrite." });
  await card.getByRole("button", { name: "Save", exact: true }).click();
  const conflict = card.locator(".overview-conflict");
  await expect(conflict.locator(".overview-current .md")).toHaveText("The reviewer's rewrite.");
  await card.getByRole("textbox", { name: "Title" }).fill("   ");
  await expect(card.getByRole("button", { name: "Save", exact: true })).toBeDisabled();
  await expect(conflict.getByRole("button", { name: "Replace it with mine" })).toBeDisabled();
  await card.getByRole("textbox", { name: "Title" }).fill("A clearer greeting");
  await conflict.getByRole("button", { name: "Replace it with mine" }).click();
  await expect(card.locator(".md")).toHaveText("The author's draft.");
  expect(saves).toHaveLength(2);
  expect(await app.api(page, "GET", `/api/prs/${pr.id}`)).toMatchObject({ title: "A clearer greeting", body: "The author's draft.", textRevision: 3 });
});

test("inbox filters sync to the URL and updated PRs link straight to changes since last review", async ({ app, page, browser }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const reviewer = await (await browser.newContext()).newPage();
  await app.signIn(reviewer, "reviewer");
  const headBefore = ((await app.api(reviewer, "GET", `/api/prs/${pr.id}`)) as { headSha: string }).headSha;
  await app.api(reviewer, "POST", `/api/prs/${pr.id}/reviews`, { event: "APPROVE", expectedHeadSha: headBefore });

  // Push a new commit to the branch and refresh so the PR enters "Updated since your review".
  const source = app.git("rev-parse", "--show-toplevel");
  writeFileSync(resolve(source, "followup.txt"), "follow-up change\n");
  app.git("add", "followup.txt");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Follow-up");
  await app.api(reviewer, "POST", `/api/prs/${pr.id}/refresh`);

  await reviewer.goto(app.url);
  const updatedSection = reviewer.locator(".inbox-group").filter({ hasText: "Updated since your review" });
  await expect(updatedSection).toContainText("A clearer greeting");
  const sinceLink = updatedSection.getByRole("link", { name: "Review new changes" });
  await expect(sinceLink).toBeVisible();

  // Text filter syncs to URL and filters Inbox rows.
  const search = reviewer.getByRole("searchbox", { name: "Filter pull requests" });
  await search.fill("nomatch-xyz");
  await expect(reviewer).toHaveURL(/q=nomatch-xyz/);
  await expect(reviewer.getByText("No matching pull requests")).toBeVisible();
  await search.fill("clearer");
  await expect(updatedSection).toContainText("A clearer greeting");

  // Clicking "Review new changes" opens the PR directly in ?since=<headBefore> compare mode.
  await sinceLink.click();
  await expect(reviewer).toHaveURL(new RegExp(`/prs/${pr.id}\\?since=${headBefore}`));
  await expect(reviewer.locator(".since-banner")).toContainText(`Showing changes since ${headBefore.slice(0, 7)}`);
});

test("accessible navigation: skip link, route titles, radio groups, dialog focus, narrow drawer inert, and live announcements", async ({ app, page, browser }) => {
  await app.signIn(page);
  await expect(page).toHaveTitle("Inbox · Unbottle");

  // Skip link is first in header and moves focus to #main-content.
  const skip = page.getByRole("link", { name: "Skip to main content" });
  await expect(skip).toHaveAttribute("href", "#main-content");
  await skip.focus();
  await page.keyboard.press("Enter");
  await expect(page.locator("#main-content")).toBeFocused();

  await page.goto(`${app.url}/settings`);
  await expect(page).toHaveTitle("Settings · Unbottle");

  const pr = await app.createPR(page);
  const reviewer = await (await browser.newContext()).newPage();
  await app.signIn(reviewer, "reviewer");
  await reviewer.goto(`${app.url}/prs/${pr.id}`);
  await expect(reviewer).toHaveTitle("A clearer greeting · project · Unbottle");
  await expect(reviewer.locator(".diff-pane")).toContainText("Hello from Unbottle");

  // ReviewPopover radio group supports arrow-key navigation via shared name inside fieldset.
  const reviewBtn = reviewer.locator(".review-bar").getByRole("button", { name: /^Review/ });
  await reviewBtn.click();
  const commentRadio = reviewer.getByRole("radio", { name: /^Comment/ });
  const approveRadio = reviewer.getByRole("radio", { name: /^Approve/ });
  await expect(commentRadio).toHaveAttribute("name", "review-verdict");
  await expect(approveRadio).toHaveAttribute("name", "review-verdict");
  await commentRadio.focus();
  await reviewer.keyboard.press("ArrowDown");
  await expect(approveRadio).toBeChecked();
  await reviewer.keyboard.press("Escape");
  await expect(reviewBtn).toBeFocused();

  // MergePopover moves focus into the dialog and groups merge-method radios.
  const mergeBtn = reviewer.locator(".review-bar").getByRole("button", { name: /^Merge/ });
  await mergeBtn.click();
  const mergeDialog = reviewer.getByRole("dialog", { name: "Merge" });
  await expect(mergeDialog).toBeVisible();
  await expect.poll(() => reviewer.evaluate(() => document.getElementById("merge-popover")?.contains(document.activeElement) ?? false)).toBe(true);
  const squashRadio = mergeDialog.getByRole("radio", { name: "squash" });
  const mergeRadio = mergeDialog.getByRole("radio", { name: "merge" });
  await expect(squashRadio).toHaveAttribute("name", "merge-method");
  await squashRadio.focus();
  await reviewer.keyboard.press("ArrowRight");
  await expect(mergeRadio).toBeChecked();
  await reviewer.keyboard.press("Escape");
  await expect(mergeBtn).toBeFocused();

  // Sync popover moves focus into the dialog on open and returns focus on Escape.
  const syncBtn = reviewer.locator(".sync-indicator");
  await syncBtn.click();
  await expect.poll(() => reviewer.evaluate(() => document.getElementById("sync-popover")?.contains(document.activeElement) ?? false)).toBe(true);
  await reviewer.keyboard.press("Escape");
  await expect(syncBtn).toBeFocused();

  // Keyboard jumps announce in the polite live region.
  const live = reviewer.locator(".diff-live");
  await reviewer.locator("#main-content").focus();
  await reviewer.keyboard.press("j");
  await expect(live).toContainText("Hunk in");
  await reviewer.keyboard.press("v");
  await expect(live).toContainText("Marked hunk in");
  await reviewer.keyboard.press("u");
  await expect(live).toContainText("No unresolved threads in diff");

  // On narrow viewports, opening the Walkthrough drawer marks main inert and selecting a section focuses main.
  await reviewer.setViewportSize({ width: 760, height: 700 });
  const outlineBtn = reviewer.locator(".outline-toggle");
  await outlineBtn.click();
  await expect(reviewer.locator("#main-content")).toHaveAttribute("inert", "");
  await reviewer.getByRole("navigation", { name: "Walkthrough" }).locator(".outline-section").nth(1).click();
  await expect(reviewer.locator("#main-content")).not.toHaveAttribute("inert", "");
  await expect(reviewer.locator("#main-content")).toBeFocused();
});
