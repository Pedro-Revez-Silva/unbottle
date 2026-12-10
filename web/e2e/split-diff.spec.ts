import { writeFileSync } from "node:fs";
import { resolve } from "node:path";
import type { Locator, Page } from "@playwright/test";
import { expect, test, type App } from "./fixtures";

const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;
const shot = async (page: Page, name: string) => {
  if (evidence) await page.screenshot({ path: resolve(evidence, `split-${name}.png`) });
};

const themes = ["dark", "light"] as const;
const long = "observer, retries, deadline, currency, region, customer, discount, rounding, ledger, audit";
const rate = (label: string, from: number, to: number) => Array.from({ length: to - from + 1 }, (_, i) => `\t_ = "${label} ${from + i}"`);
const file = (...lines: string[][]) => `package rates\n\nfunc table() {\n${lines.flat().join("\n")}\n}\n`;

async function splitPR(app: App, page: Page, title: string, before: Record<string, string>, after: Record<string, string>) {
  const source = app.git("rev-parse", "--show-toplevel");
  const commit = (files: Record<string, string>, message: string) => {
    for (const [name, text] of Object.entries(files)) writeFileSync(resolve(source, name), text);
    app.git("add", ".");
    app.git("-c", "commit.gpgsign=false", "commit", "-qm", message);
  };
  app.git("checkout", "-q", "main");
  commit(before, "Lay the ground");
  app.git("checkout", "-q", "-b", "feature/split");
  commit(after, title);
  app.git("checkout", "-q", "feature/greeting");
  await app.api(page, "POST", "/api/repos/project/fetch");
  const pr = (await app.api(page, "POST", "/api/prs", { repo: "project", title, body: "Old lines go, fresh ones arrive.", baseRef: "main", headRef: "feature/split", publish: false })) as { id: number };
  await page.goto(`${app.url}/prs/${pr.id}`);
  await ready(page);
  return pr.id;
}

const ratesPR = (app: App, page: Page) =>
  splitPR(
    app,
    page,
    "Change the rates",
    { "rates.go": file(rate("kept", 1, 4), rate("old", 1, 3), rate("middle", 1, 5), rate("dropped", 1, 2), rate("tail", 1, 30)) },
    { "rates.go": file(rate("kept", 1, 4), rate("fresh", 1, 2), rate("middle", 1, 5), rate("tail", 1, 4), [`\t_ = "${long}"`], rate("tail", 5, 30), rate("late", 1, 40)) },
  );

const diff = (page: Page) => page.locator(".diff-scroll");
const ready = (page: Page) => expect(diff(page).locator(".line:not(.placeholder)").first()).toBeVisible();
const pairs = (page: Page) => diff(page).locator(".split-row");
const pairWith = (page: Page, text: string) => pairs(page).filter({ hasText: `"${text}"` });
const line = (page: Page, kind: "add" | "del" | "ctx", text: string) => diff(page).locator(`.line.${kind}`).filter({ hasText: `"${text}"` });
const picker = (page: Page) => page.getByRole("dialog", { name: "View options" }).getByRole("group", { name: "Diff layout" });
const openView = (page: Page) => page.locator(".doc-dock").getByRole("button", { name: "View", exact: true }).click();
const stored = (page: Page) => page.evaluate(() => localStorage.getItem("unbottle.diffLayout"));
const cardWidth = (page: Page) => page.locator(".vlist .file-row").first().evaluate((e) => Math.round(e.getBoundingClientRect().width));

async function expectSplit(page: Page) {
  await expect(page.locator(".diff-pane")).toHaveClass(/\bsplit-active\b/);
  await expect(pairWith(page, "old 1")).toBeVisible();
}

async function expectUnified(page: Page) {
  await expect(page.locator(".diff-pane")).not.toHaveClass(/split-active/);
  await expect(pairs(page)).toHaveCount(0);
}

async function expectSettled(page: Page) {
  await expect.poll(() => page.locator(".canvas").evaluate((e) => e.getAnimations().length)).toBe(0);
}

async function expectNoSideways(page: Page, label: string) {
  for (const top of [0, 300]) {
    await diff(page).evaluate((e, y) => e.scrollTo(0, y), top);
    const over = await page.evaluate(() => {
      const pane = document.querySelector(".diff-scroll")!;
      return { page: document.documentElement.scrollWidth - document.documentElement.clientWidth, diff: pane.scrollWidth - pane.clientWidth, left: pane.scrollLeft };
    });
    expect(over, `${label}, scrolled ${top}`).toEqual({ page: 0, diff: 0, left: 0 });
  }
}

async function expectNoOverlap(page: Page) {
  await expect
    .poll(() =>
      diff(page).evaluate((scroller) => {
        const boxes = [...scroller.querySelectorAll(".vrow")].map((r) => r.getBoundingClientRect()).sort((a, b) => a.top - b.top);
        return boxes.every((b, i) => i === 0 || b.top >= boxes[i - 1].bottom - 0.5);
      }),
    )
    .toBe(true);
}

async function addComment(page: Page, on: Locator, name: RegExp, text: string) {
  await on.hover();
  await on.getByRole("button", { name }).click();
  await page.locator(".diff-scroll .composer").getByRole("textbox", { name: "Comment" }).fill(text);
  await page.getByRole("button", { name: "Comment now" }).click();
  await expect(page.locator(".thread").filter({ hasText: text })).toBeVisible();
  await expect(page.locator(".diff-scroll .composer")).toHaveCount(0);
}

for (const theme of themes) {
  test(`Split widens the card, pairs old and new lines in one row and survives a reload, in the ${theme} theme`, async ({ app, page }) => {
    await page.setViewportSize({ width: 1920, height: 1000 });
    await app.signIn(page);
    await page.evaluate((t) => localStorage.setItem("unbottle.theme", t), theme);
    await ratesPR(app, page);
    await expectUnified(page);
    const unified = await cardWidth(page);

    await openView(page);
    await expect(picker(page).getByRole("button", { name: "Unified" })).toHaveAttribute("aria-pressed", "true");
    await picker(page).getByRole("button", { name: "Split" }).click();
    await expect(picker(page).getByRole("button", { name: "Split" })).toHaveAttribute("aria-pressed", "true");
    await shot(page, `options-${theme}`);
    await page.keyboard.press("x");
    await expectSplit(page);
    await page.keyboard.press("Escape");
    await expectSettled(page);
    expect(await cardWidth(page)).toBeGreaterThan(unified + 250);
    expect(await stored(page)).toBe("split");

    const changed = pairWith(page, "old 1");
    await expect(changed.locator("> .line.del .code")).toHaveText('\t_ = "old 1"');
    await expect(changed.locator("> .line.add .code")).toHaveText('\t_ = "fresh 1"');
    const [left, right] = await Promise.all([changed.locator("> .line.del").boundingBox(), changed.locator("> .line.add").boundingBox()]);
    expect(left!.y).toBe(right!.y);
    expect(left!.height).toBe(22);
    expect(right!.height).toBe(22);
    expect(Math.abs(left!.width - right!.width)).toBeLessThanOrEqual(1);
    expect(left!.x + left!.width).toBeCloseTo(right!.x, 0);

    await expect(pairWith(page, "old 3").locator("> *").nth(1)).toHaveClass("split-empty");
    await expect(pairWith(page, "dropped 1").locator("> *").nth(1)).toHaveClass("split-empty");
    const added = diff(page).locator(".split-row").filter({ hasText: long });
    await expect(added.locator("> *").first()).toHaveClass("split-empty");
    await expect(pairWith(page, "middle 1").locator("> .line.ctx")).toHaveText(['11 \t_ = "middle 1"', '10 \t_ = "middle 1"']);
    for (const [cell, background] of [[pairWith(page, "old 3").locator(".split-empty"), "--card-quiet"], [changed.locator(".line.add"), "--add-bg"], [changed.locator(".line.del"), "--del-bg"]] as const) {
      const drawn = await cell.evaluate((e, token) => {
        const probe = document.body.appendChild(document.createElement("i"));
        probe.style.background = `var(${token})`;
        const want = getComputedStyle(probe).backgroundColor;
        probe.remove();
        return getComputedStyle(e).backgroundColor === want;
      }, background);
      expect(drawn, background).toBe(true);
    }
    for (const side of ["del", "add"]) await expect.poll(() => changed.locator(`.line.${side} .code span[style*="color"]`).count(), `${side} is highlighted`).toBeGreaterThan(0);
    await shot(page, `wide-${theme}`);
    await expectNoSideways(page, `${theme} at 1920`);

    await page.setViewportSize({ width: 1440, height: 900 });
    await page.reload();
    await expectSplit(page);
    await expect(page.locator(".doc-dock")).toHaveCSS("height", "48px");
    await expectNoSideways(page, `${theme} at 1440`);
    await diff(page).evaluate((e) => e.scrollTo(0, 0));
    await shot(page, `desktop-${theme}`);

    await page.keyboard.press("x");
    await expectUnified(page);
    expect(await stored(page)).toBe("unified");
    await page.keyboard.press("x");
    await expectSplit(page);
    await page.locator(".doc-dock").getByRole("button", { name: "Split diff" }).click();
    await expectUnified(page);
  });
}

test("comments on either side of a split diff open under their pair, and stay when the diff goes back to unified", async ({ app, page }) => {
  await app.signIn(page);
  const id = await ratesPR(app, page);
  await page.keyboard.press("x");
  await expectSplit(page);

  await addComment(page, line(page, "del", "old 2"), /^Comment on deleted line 9$/, "Why does this rate go?");
  await addComment(page, line(page, "add", "fresh 2"), /^Comment on line 9$/, "This one reads better.");
  await addComment(page, pairWith(page, "middle 2").locator("> .line").first(), /^Comment on line 12$/, "Was this the old rule?");
  const comments = (await app.api(page, "GET", `/api/prs/${id}/comments`)) as { body: string; line: number; side: string }[];
  expect(comments.map((c) => [c.body, c.side, c.line])).toEqual([
    ["Why does this rate go?", "LEFT", 9],
    ["This one reads better.", "RIGHT", 9],
    ["Was this the old rule?", "LEFT", 12],
  ]);

  const thread = (text: string) => page.locator(".diff-scroll .thread").filter({ hasText: text });
  const inCard = async (text: string) => {
    const [at, card] = await Promise.all([thread(text).boundingBox(), page.locator(".vlist .file-row").first().boundingBox()]);
    return { from: (at!.x - card!.x) / card!.width, to: (at!.x + at!.width - card!.x) / card!.width };
  };
  expect((await inCard("Why does this rate go?")).to).toBeLessThan(0.5);
  expect((await inCard("This one reads better.")).from).toBeGreaterThan(0.5);
  await expect(line(page, "del", "old 2")).toHaveClass(/has-thread thread-open/);
  await expect(line(page, "add", "fresh 2")).toHaveClass(/has-thread thread-open/);
  await expect(line(page, "add", "fresh 1")).not.toHaveClass(/has-thread/);
  await thread("This one reads better.").hover();
  await expect(line(page, "add", "fresh 2")).toHaveClass(/\blinked\b/);
  await expect(line(page, "del", "old 2")).not.toHaveClass(/\blinked\b/);
  await expectNoOverlap(page);
  await shot(page, "threads");

  await page.keyboard.press("x");
  await expectUnified(page);
  for (const text of ["Why does this rate go?", "This one reads better.", "Was this the old rule?"]) await expect(thread(text)).toBeVisible();
  await expect(line(page, "ctx", "middle 2")).toHaveClass(/has-thread/);
  await expectNoOverlap(page);
  await page.reload();
  await ready(page);
  await page.keyboard.press("x");
  await expectSplit(page);
  await expect(page.locator(".diff-scroll .thread")).toHaveCount(3);

  await diff(page).evaluate((e) => e.scrollTo(0, 0));
  await page.keyboard.press("c");
  await expect(page.locator(".diff-scroll .composer").getByRole("textbox", { name: "Comment" })).toBeFocused();
  await page.keyboard.type("xx");
  await expectSplit(page);
});

test("a long line in half a card is cut, opens on its own row and wraps on both sides together", async ({ app, page }) => {
  await app.signIn(page);
  await ratesPR(app, page);
  await page.keyboard.press("x");
  await expectSplit(page);
  const cut = diff(page).locator(".line.add").filter({ hasText: long });
  const height = (on: Locator) => on.evaluate((e) => e.getBoundingClientRect().height);
  await cut.scrollIntoViewIfNeeded();
  expect(await height(cut)).toBe(22);
  await cut.locator(".line-more").click();
  await expect(cut).toHaveClass(/\bopen\b/);
  await expect(cut.locator(".line-more")).toHaveCount(0);
  await expect.poll(() => height(cut)).toBeGreaterThan(22);
  expect(await height(diff(page).locator(".split-row.open > .split-empty"))).toBe(await height(cut));
  await expectNoOverlap(page);
  await diff(page).evaluate((e) => {
    e.addEventListener("scroll", () => e.ownerDocument.body.dispatchEvent(new KeyboardEvent("keydown", { key: "w", bubbles: true })), { once: true });
    e.scrollBy(0, 5);
  });
  await expect(diff(page)).toHaveClass(/wrap-lines/);
  await expect(page.locator(".line-more")).toHaveCount(0);
  await expectNoOverlap(page);
  await shot(page, "wrapped");
});

test("switching layout keeps the reader's place", async ({ app, page }) => {
  await app.signIn(page);
  await ratesPR(app, page);
  const below = async (text: string) => {
    const [at, pane] = await Promise.all([diff(page).locator(".line").filter({ hasText: `"${text}"` }).first().boundingBox(), diff(page).boundingBox()]);
    return Math.round(at!.y - pane!.y);
  };
  await diff(page).evaluate((e) => e.scrollTo(0, 500));
  await expect(line(page, "add", "late 12")).toBeVisible();
  await diff(page).evaluate((e) => {
    const target = [...e.querySelectorAll(".line")].find((l) => l.textContent?.includes('"late 12"'))!;
    e.scrollBy(0, target.getBoundingClientRect().top - e.getBoundingClientRect().top - 120);
  });
  const before = await below("late 12");
  for (const layout of ["split", "unified"]) {
    await page.keyboard.press("x");
    await expect(page.locator(".diff-pane.split-active")).toHaveCount(layout === "split" ? 1 : 0);
    await expectSettled(page);
    expect(Math.abs((await below("late 12")) - before), layout).toBeLessThanOrEqual(2);
  }
});

test("moved code keeps its rail and links on each side, and a link lands on the other half", async ({ app, page }) => {
  await app.signIn(page);
  const price = "func Price(a int) int {\n\ttotal := a * 3\n\tif total > 100 {\n\t\treturn total - 7\n\t}\n\tfor i := 0; i < 4; i++ {\n\t\ttotal += i * a\n\t}\n\treturn total\n}\n";
  const head = "package shop\n\n";
  await splitPR(app, page, "Move the price", { "cart.go": `${head}${price}\nfunc Keep() {}\n`, "price.go": `${head}func Other() {}\n` }, { "cart.go": `${head}func Keep() {}\n`, "price.go": `${head}func Other() {}\n\n${price}` });
  await page.keyboard.press("x");
  const gone = diff(page).locator(".split-row > .line.del.moved:first-child");
  const landed = diff(page).locator(".split-row > .line.add.moved:nth-child(2)");
  await expect(gone.first().locator(".sign")).toHaveText("»");
  await expect(landed.first().locator(".sign")).toHaveText("«");
  await expect(landed.filter({ hasText: "total := a * 3" }).locator(".code")).toHaveCSS("opacity", "0.5");
  await gone.first().getByRole("button", { name: /^Moved to price\.go:5/ }).click();
  await expect(diff(page).locator(".line.focus")).toHaveCount(1);
  await expect(landed.filter({ hasText: "func Price" })).toHaveClass(/\bfocus\b/);
  await expect(landed.filter({ hasText: "func Price" })).toBeInViewport();
});

test("scrolling up into hunks that have not loaded never moves the lines being read", async ({ app, page }) => {
  await app.signIn(page);
  const names = Array.from({ length: 16 }, (_, i) => `part${String(i).padStart(2, "0")}.txt`);
  const all = (label: string) => Object.fromEntries(names.map((name) => [name, `${Array.from({ length: 120 }, (_, i) => `${label} ${name} ${i}`).join("\n")}\n`]));
  await splitPR(app, page, "Rewrite every part", all("before"), all("after"));
  await page.keyboard.press("x");
  await expect(pairs(page).first()).toBeVisible();
  await diff(page).evaluate((e) => e.scrollTo(0, e.scrollHeight));
  await expect(diff(page).locator(".line.add").filter({ hasText: "after part15.txt 119" })).toBeInViewport();
  const shown = () => diff(page).evaluate((e) => [...e.querySelectorAll(".split-row")].map((r) => [r.textContent!, Math.round(r.getBoundingClientRect().top)] as const));
  for (let step = 0; step < 20; step++) {
    await expect(diff(page).locator(".line.placeholder")).toHaveCount(0);
    const was = new Map(await shown());
    await diff(page).evaluate((e) => e.scrollBy(0, -400));
    await expect(diff(page).locator(".line.placeholder")).toHaveCount(0);
    const moved = (await shown()).flatMap(([text, top]) => (was.has(text) ? [top - was.get(text)!] : []));
    expect(moved.length, `step ${step}`).toBeGreaterThan(0);
    expect(moved.every((by) => Math.abs(by - 400) <= 1), `step ${step} moved ${moved[0]}`).toBe(true);
  }
});

test("Split waits while there is no room for it, and comes back on its own", async ({ app, page }) => {
  await app.signIn(page);
  const id = await ratesPR(app, page);
  const { id: media } = (await app.api(page, "POST", `/api/prs/${id}/diagrams`, {
    title: "Rates flow",
    steps: [{ title: "Read the rates", source: "flowchart LR\n  Old --> Fresh", filePath: "rates.go", line: 8 }],
  })) as { id: number };
  await app.api(page, "PUT", `/api/media/${media}/placement`, { place: "overview" });
  await page.keyboard.press("x");
  await expectSplit(page);

  await page.setViewportSize({ width: 390, height: 844 });
  await expectUnified(page);
  expect(await stored(page)).toBe("split");
  await page.keyboard.press("x");
  await expect(page.locator(".diff-live")).toHaveText("Split diff needs a wider diff");
  await page.reload();
  await ready(page);
  await expectUnified(page);
  await expectNoSideways(page, "phone");
  await diff(page).evaluate((e) => e.scrollTo(0, 0));
  await page.getByRole("button", { name: "More actions" }).click();
  await page.getByRole("button", { name: "View", exact: true }).click();
  await expect(picker(page).getByRole("button", { name: "Split" })).toBeDisabled();
  await expect(page.getByRole("dialog", { name: "View options" })).toContainText("Split needs a wider diff");
  await shot(page, "phone-options");
  await page.keyboard.press("Escape");
  await page.keyboard.press("Escape");
  expect(await stored(page)).toBe("split");
  await page.setViewportSize({ width: 1440, height: 900 });
  await expectSplit(page);

  await page.getByRole("region", { name: "Overview" }).getByRole("button", { name: "Follow along in split view" }).click();
  const stage = page.getByRole("region", { name: /^Follow along:/ });
  await expect(stage).toBeVisible();
  await expectUnified(page);
  await expect(diff(page).locator(".line.add.linked")).toContainText('"fresh 1"');
  await page.keyboard.press("x");
  await expectUnified(page);
  expect(await stored(page)).toBe("split");
  await page.keyboard.press("Escape");
  await expect(stage).toHaveCount(0);
  await expect(page.locator(".diff-pane")).toHaveClass(/\bsplit-active\b/);
  await expect(pairs(page).first()).toBeVisible();
});
