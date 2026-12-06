import { renameSync, writeFileSync } from "node:fs";
import { resolve } from "node:path";
import type { Page } from "@playwright/test";
import { test, expect } from "./fixtures";

type Fixture = { git: (...args: string[]) => string; api: (page: Page, method: string, path: string, data?: unknown) => Promise<unknown> };

async function push(app: Fixture, page: Page, prId: number, files: Record<string, string>) {
  const source = app.git("rev-parse", "--show-toplevel");
  for (const [path, text] of Object.entries(files)) writeFileSync(resolve(source, path), text);
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "A newer revision");
  const head = app.git("rev-parse", "HEAD");
  await app.api(page, "POST", `/api/prs/${prId}/refresh`);
  return head;
}

async function comment(app: Fixture, page: Page, prId: number, path: string, line: number, body: string, head: string) {
  await app.api(page, "POST", `/api/prs/${prId}/comments`, { body, filePath: path, line, side: "RIGHT", expectedHeadSha: head });
}

const short = (sha: string) => sha.slice(0, 7);

async function lineAbove(page: Page, thread: ReturnType<Page["locator"]>) {
  const top = (await thread.boundingBox())!.y;
  let best = { y: -Infinity, text: "" };
  for (const line of await page.locator(".diff-pane .line").all()) {
    const box = await line.boundingBox();
    if (box && box.y < top && box.y > best.y) best = { y: box.y, text: (await line.textContent()) ?? "" };
  }
  return best.text;
}

test("a comment written before lines were inserted above it stays on its own line and names its revision", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await comment(app, page, pr.id, "greeting.go", 4, "Should this greeting be translated?", app.head);
  await push(app, page, pr.id, { "greeting.go": 'package greeting\n\nimport "fmt"\n\nfunc Message() string {\n\treturn "Hello from Unbottle"\n}\n' });

  await page.goto(`${app.url}/prs/${pr.id}`);
  const thread = page.locator(".diff-pane .thread").filter({ hasText: "Should this greeting be translated?" });
  await expect(thread).toBeVisible();
  await expect(thread).toContainText(`Written on ${short(app.head)}`);
  await expect.poll(() => lineAbove(page, thread)).toContain('return "Hello from Unbottle"');
  await expect(page.locator(".diff-pane .file-row").filter({ hasText: "greeting.go" }).first()).not.toContainText("earlier versions");
});

test("a comment whose line changed is not drawn on other code: Conversation shows it with the line it was written on", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await comment(app, page, pr.id, "greeting.go", 4, "Is this the right wording?", app.head);
  await push(app, page, pr.id, { "greeting.go": 'package greeting\n\nfunc Message() string {\n\treturn "Hello from a reviewed Unbottle"\n}\n' });

  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane .line").filter({ hasText: "Hello from a reviewed Unbottle" })).toBeVisible();
  await expect(page.locator(".diff-pane .thread")).toHaveCount(0);
  await expect(page.locator(".diff-pane .file-row").filter({ hasText: "greeting.go" }).first()).toContainText("1 comment on earlier versions, in Conversation");
  await page.getByRole("tab", { name: /^Conversation/ }).click();
  const item = page.locator(".conv-item").filter({ hasText: "Is this the right wording?" });
  await expect(item).toContainText(`Written on ${short(app.head)}, an earlier version: its line has changed or been removed since.`);
  await expect(item.getByLabel("The line it was written on")).toHaveText('\treturn "Hello from Unbottle"');

  // Earlier-version threads are not rendered in the diff, so Conversation must let people reply inline.
  await item.getByRole("button", { name: "Reply…", exact: true }).click();
  await item.getByLabel("Reply").fill("Updated the wording on the new push.");
  await item.getByRole("button", { name: "Reply", exact: true }).click();
  await expect(item).toContainText("Updated the wording on the new push.");
  await page.reload();
  await page.getByRole("tab", { name: /^Conversation/ }).click();
  await expect(page.locator(".conv-item").filter({ hasText: "Is this the right wording?" })).toContainText("Updated the wording on the new push.");

  // Resolving and filtering by Unresolved hides resolved threads while keeping All complete.
  await page.locator(".conv-item").filter({ hasText: "Is this the right wording?" }).getByRole("button", { name: "Resolve", exact: true }).click();
  await page.locator(".conversation").getByRole("button", { name: /^Unresolved/ }).click();
  await expect(page.locator(".conversation")).toContainText("No unresolved threads.");
  await page.locator(".conversation").getByRole("button", { name: /^All/ }).click();
  await expect(page.locator(".conv-item").filter({ hasText: "Is this the right wording?" })).toBeVisible();
});

test("a comment whose line is unchanged but outside the range on screen waits in Conversation, and is drawn in the full diff", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const long = (second: string) => ["package greeting", second, ...Array.from({ length: 38 }, (_, i) => `// line ${i + 3}`)].join("\n") + "\n";
  const first = await push(app, page, pr.id, { "long.go": long("// the second line") });
  await comment(app, page, pr.id, "long.go", 30, "Why is line thirty here?", first);
  const second = await push(app, page, pr.id, { "long.go": long("// a different second line") });

  await page.goto(`${app.url}/prs/${pr.id}?since=${first}`);
  await expect(page.locator(".diff-pane .line").filter({ hasText: "a different second line" })).toBeVisible();
  await expect(page.locator(".diff-pane .thread")).toHaveCount(0);
  await page.getByRole("tab", { name: /^Conversation/ }).click();
  const item = page.locator(".conv-item").filter({ hasText: "Why is line thirty here?" });
  await expect(item).toContainText(`Written on ${short(first)}, an earlier version: its line is outside the diff on screen.`);
  await expect(item.getByLabel("The line it was written on")).toHaveText("// line 30");

  await page.goto(`${app.url}/prs/${pr.id}`);
  const thread = page.locator(".diff-pane .thread").filter({ hasText: "Why is line thirty here?" });
  await page.locator(".diff-pane .line").filter({ hasText: "// line 29" }).scrollIntoViewIfNeeded();
  await expect(thread).toContainText(`Written on ${short(first)}`);
  await expect.poll(() => lineAbove(page, thread)).toContain("// line 30");
  expect(second).not.toBe(first);
});

test("a comment whose file was renamed onto a path that isn't UTF-8 is not drawn in another file", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  const source = app.git("rev-parse", "--show-toplevel");
  const raw = (byte: number) => Buffer.concat([Buffer.from(`${source}/raw`), Buffer.from([byte]), Buffer.from(".txt")]);
  writeFileSync(raw(0xfe), "an unrelated line in a different file\n");
  const first = await push(app, page, pr.id, { "source.txt": "the original reviewed line\n" });
  await comment(app, page, pr.id, "source.txt", 1, "Keep this anchor on the source line.", first);
  renameSync(resolve(source, "source.txt"), raw(0xff));
  await push(app, page, pr.id, {});

  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-pane .line").filter({ hasText: "an unrelated line in a different file" })).toBeVisible();
  await expect(page.locator(".diff-pane .thread")).toHaveCount(0);
  await page.getByRole("tab", { name: /^Conversation/ }).click();
  await expect(page.locator(".conv-item").filter({ hasText: "Keep this anchor on the source line." })).toContainText(`Written on ${short(first)}, an earlier version: that version couldn't be read.`);
});
