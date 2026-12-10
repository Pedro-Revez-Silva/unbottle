import { writeFileSync } from "node:fs";
import { resolve } from "node:path";
import type { Page } from "@playwright/test";
import { expect, openInspector, test, type App } from "./fixtures";

const body = (n: number, label: string) => Array.from({ length: n }, (_, i) => `\t_ = ${i} // ${label} ${i}`).join("\n");

async function chapteredPR(app: App, page: Page) {
  const source = app.git("rev-parse", "--show-toplevel");
  app.git("checkout", "-q", "main");
  app.git("checkout", "-q", "-b", "feature/studio");
  for (let i = 0; i < 8; i++) writeFileSync(resolve(source, `card${i}.go`), `package studio\n\nfunc Card${i}() {\n${body(i < 4 ? 8 : 40, `card ${i}`)}\n}\n`);
  app.git("add", ".");
  app.git("-c", "commit.gpgsign=false", "commit", "-qm", "Add the studio cards");
  app.git("checkout", "-q", "feature/greeting");
  await app.api(page, "POST", "/api/repos/project/fetch");
  const pr = (await app.api(page, "POST", "/api/prs", {
    repo: "project",
    title: "Lay the review out as a document on a canvas, with one card for each file",
    body: "The page reads top to bottom: the title, the actions, the description, then the chapters.",
    baseRef: "main",
    headRef: "feature/studio",
    publish: true,
  })) as { id: number };
  await page.goto(`${app.url}/prs/${pr.id}`);
  await expect(page.locator(".diff-scroll .line:not(.placeholder)").first()).toBeVisible();
  return pr.id;
}

const scrollTo = (page: Page, top: number) => page.locator(".diff-scroll").evaluate((e, y) => e.scrollTo(0, y), top);

const geometry = (page: Page) =>
  page.evaluate(() => {
    const box = (selector: string) => {
      const r = document.querySelector(selector)!.getBoundingClientRect();
      return { left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height };
    };
    return { bar: box(".top-bar"), list: box(".vlist"), pane: box(".diff-pane"), dock: box(".doc-dock") };
  });

const offCentre = (g: Awaited<ReturnType<typeof geometry>>) => Math.abs((g.list.left + g.list.right) / 2 - (g.pane.left + g.pane.right) / 2);

test("a PR opens with one 48 px bar, a 240 px rail and a centred canvas, and no inspector", async ({ app, page }) => {
  await app.signIn(page);
  await chapteredPR(app, page);
  await expect(page.locator(".top-bar")).toHaveCount(1);
  await expect(page.locator("aside.side")).toHaveCount(0);
  const g = await geometry(page);
  expect(g.bar).toMatchObject({ top: 0, height: 48 });
  expect(g.pane.top).toBe(48);
  expect(g.dock.top).toBeGreaterThan(96);
  expect((await page.locator(".outline").boundingBox())!.width).toBe(240);
  expect(g.pane.left).toBe(240);
  expect(g.pane.right).toBe(1440);
  expect(g.list.width).toBeGreaterThanOrEqual(900);
  expect(g.list.width).toBeLessThanOrEqual(1200);
  expect(offCentre(g)).toBeLessThanOrEqual(2);
});

test("the document title is a full-size heading that scrolls away while the dock stays under the top bar", async ({ app, page }) => {
  await app.signIn(page);
  await chapteredPR(app, page);
  const title = page.getByRole("heading", { level: 1 });
  await expect(title).toHaveClass("doc-title");
  const type = await title.evaluate((e) => ({ size: parseFloat(getComputedStyle(e).fontSize), wide: e.scrollWidth > e.clientWidth, ellipsis: getComputedStyle(e).textOverflow }));
  expect(type.size).toBeGreaterThanOrEqual(28);
  expect(type).toMatchObject({ wide: false, ellipsis: "clip" });
  const resting = (await geometry(page)).dock;
  expect(resting.height).toBe(48);
  await scrollTo(page, 600);
  await expect(title).not.toBeInViewport();
  await expect(page.locator(".doc-dock.stuck")).toBeVisible();
  const { bar, dock } = await geometry(page);
  expect(dock.top).toBe(bar.bottom);
  expect(dock.height).toBe(48);
});

test("the dock names the chapter and file being read once it sticks, and its review and merge buttons work there", async ({ app, page }) => {
  const reviewer = await (await page.context().browser()!.newContext({ viewport: { width: 1440, height: 900 } })).newPage();
  await app.signIn(page);
  const id = await chapteredPR(app, page);
  const dock = page.locator(".doc-dock");
  await expect(dock).not.toHaveClass(/stuck/);
  await expect(dock.locator(".dock-chapter, .sticky-file")).toHaveCount(0);
  const cap = page.locator(".vlist .file-row").nth(1);
  const name = (await cap.locator(".path-base").textContent())!;
  const chapter = await page.locator(".vlist .section-title h2").first().textContent();
  await page.locator(".diff-scroll").evaluate((e, row) => e.scrollBy(0, row!.getBoundingClientRect().top - e.getBoundingClientRect().top), await cap.elementHandle());
  await expect(dock).toHaveClass(/stuck/);
  await expect(dock.locator(".dock-chapter-title")).toHaveText(chapter!);
  await expect(dock.locator(".sticky-file .path-base")).toHaveText(name);
  await dock.getByRole("button", { name: /^Merge/ }).click();
  await expect(page.getByRole("dialog", { name: /^Merge/ })).toBeInViewport();
  await page.keyboard.press("Escape");

  await app.signIn(reviewer, "reviewer");
  await reviewer.goto(`${app.url}/prs/${id}`);
  await expect(reviewer.locator(".diff-scroll .line:not(.placeholder)").first()).toBeVisible();
  await scrollTo(reviewer, 600);
  await expect(reviewer.locator(".doc-dock")).toHaveClass(/stuck/);
  await reviewer.locator(".doc-dock").getByRole("button", { name: /^Review/ }).click();
  await expect(reviewer.getByRole("dialog", { name: /review/i })).toBeInViewport();
  await reviewer.context().close();
});

test("every file is a card with its cap, lines and foot in one column, 14 px from the next", async ({ app, page }) => {
  await app.signIn(page);
  await chapteredPR(app, page);
  await page.setViewportSize({ width: 1440, height: 2400 });
  await expect
    .poll(() =>
      page.evaluate(() => {
        const kinds = [...document.querySelectorAll<HTMLElement>(".vlist > .vrow")].sort((x, y) => Number(x.dataset.index) - Number(y.dataset.index));
        let open = false;
        let whole = 0;
        let lines = 0;
        for (const row of kinds) {
          if (row.dataset.t === "file") [open, lines] = [true, 0];
          else if (row.dataset.t === "file-end" && open && lines) [open, whole] = [false, whole + 1];
          else lines += row.querySelectorAll(".line").length;
        }
        return whole;
      }),
    )
    .toBeGreaterThanOrEqual(4);
  const cards = await page.evaluate(() => {
    const rows = [...document.querySelectorAll<HTMLElement>(".vlist > .vrow")].sort((a, b) => Number(a.dataset.index) - Number(b.dataset.index));
    const starts = rows.flatMap((row, i) => (row.dataset.t === "file" ? [i] : []));
    const edges = (e: Element) => {
      const r = e.getBoundingClientRect();
      return { left: r.left, right: r.right, top: r.top, bottom: r.bottom };
    };
    return starts.slice(0, 4).map((start) => {
      const end = rows.findIndex((row, i) => i > start && row.dataset.t === "file-end");
      const cap = rows[start].querySelector(".file-row")!;
      const line = rows.slice(start, end).flatMap((row) => [...row.querySelectorAll(".line")])[0].closest(".vrow")!;
      const foot = rows[end].querySelector(".card-foot")!;
      const radius = (e: Element, side: string) => [`border-${side}-left-radius`, `border-${side}-right-radius`].map((p) => getComputedStyle(e).getPropertyValue(p));
      return { cap: edges(cap), line: edges(line), foot: edges(foot), capRadius: radius(cap, "top"), footRadius: radius(foot, "bottom"), next: rows[end + 1]?.dataset.t };
    });
  });
  expect(cards).toHaveLength(4);
  for (const [i, card] of cards.slice(0, 3).entries()) {
    for (const part of [card.line, card.foot]) {
      expect(Math.abs(part.left - card.cap.left)).toBeLessThanOrEqual(1);
      expect(Math.abs(part.right - card.cap.right)).toBeLessThanOrEqual(1);
    }
    expect(card.capRadius).toEqual(["12px", "12px"]);
    expect(card.footRadius).toEqual(["12px", "12px"]);
    if (card.next === "file") expect(cards[i + 1].cap.top - card.foot.bottom).toBeCloseTo(14, 0);
  }
  expect(cards.slice(0, 3).filter((card) => card.next === "file").length).toBeGreaterThan(0);
});

test("the backslash key hides the rail, the choice survives a reload and the canvas stays centred", async ({ app, page }) => {
  await app.signIn(page);
  await chapteredPR(app, page);
  const rail = page.getByRole("navigation", { name: "Walkthrough", exact: true });
  const toggle = page.getByRole("button", { name: "Walkthrough", exact: true });
  await expect(rail).toBeVisible();
  expect(offCentre(await geometry(page))).toBeLessThanOrEqual(2);
  await page.keyboard.press("\\");
  await expect(rail).toBeHidden();
  await expect(toggle).toHaveAttribute("aria-expanded", "false");
  const hidden = await geometry(page);
  expect(hidden.pane.left).toBe(0);
  expect(offCentre(hidden)).toBeLessThanOrEqual(2);
  await page.reload();
  await expect(page.locator(".diff-scroll .line:not(.placeholder)").first()).toBeVisible();
  await expect(rail).toBeHidden();
  await page.keyboard.press("\\");
  await expect(rail).toBeVisible();
  await page.reload();
  await expect(page.locator(".diff-scroll .line:not(.placeholder)").first()).toBeVisible();
  await expect(rail).toBeVisible();
  expect(offCentre(await geometry(page))).toBeLessThanOrEqual(2);
});

test("the inspector opens from its triggers, closes on Escape, and stays open across a reload only when pinned on a wide screen", async ({ app, page }) => {
  await app.signIn(page);
  await chapteredPR(app, page);
  const inspector = page.locator("aside.side");
  const triggers = page.getByRole("group", { name: "Inspector" });
  const ready = () => expect(page.locator(".diff-scroll .line:not(.placeholder)").first()).toBeVisible();
  for (const name of ["Media", "Details", "Conversation"] as const) {
    const trigger = triggers.getByRole("button", { name: new RegExp(`^${name}`) });
    await openInspector(page, name);
    await expect(trigger).toHaveAttribute("aria-expanded", "true");
    await page.keyboard.press("Escape");
    await expect(inspector).toHaveCount(0);
    await expect(trigger).toHaveAttribute("aria-expanded", "false");
    await expect(trigger).toBeFocused();
  }
  await page.keyboard.press("s");
  await expect(inspector).toBeVisible();
  await page.keyboard.press("s");
  await expect(inspector).toHaveCount(0);

  await openInspector(page, "Details");
  await page.reload();
  await ready();
  await expect(inspector).toHaveCount(0);

  const alone = await geometry(page);
  await openInspector(page, "Details");
  await inspector.getByRole("button", { name: "Keep the inspector open" }).click();
  await page.reload();
  await ready();
  await expect(inspector).toBeVisible();
  const beside = await geometry(page);
  expect(beside.pane.right).toBeLessThan(alone.pane.right);
  expect(beside.pane.right).toBeLessThanOrEqual((await inspector.boundingBox())!.x + 1);
  expect(beside.list.width).toBeLessThan(alone.list.width);
  expect(offCentre(beside)).toBeLessThanOrEqual(2);

  await page.setViewportSize({ width: 1280, height: 900 });
  await page.reload();
  await ready();
  await expect(inspector).toHaveCount(0);
});

test("the theme button flips the theme, and a reload paints the stored one before the app runs", async ({ app, page }) => {
  await app.signIn(page);
  await chapteredPR(app, page);
  const html = page.locator("html");
  await expect(html).not.toHaveAttribute("data-theme");
  const background = () => page.evaluate(() => getComputedStyle(document.body).backgroundColor);
  const dark = await background();
  await page.getByRole("button", { name: "Switch to light theme" }).click();
  await expect(html).toHaveAttribute("data-theme", "light");
  expect(await page.evaluate(() => localStorage.getItem("unbottle.theme"))).toBe("light");
  await expect.poll(background).not.toBe(dark);

  await page.addInitScript(() => {
    document.addEventListener("readystatechange", () => {
      const seen = window as { firstTheme?: string };
      if (document.readyState === "interactive") seen.firstTheme = document.documentElement.dataset.theme ?? "dark";
    });
  });
  const first = () => page.evaluate(() => (window as { firstTheme?: string }).firstTheme);
  await page.reload();
  await expect(page.getByRole("button", { name: "Switch to dark theme" })).toBeVisible();
  expect(await first()).toBe("light");
  await page.getByRole("button", { name: "Switch to dark theme" }).click();
  await expect(html).not.toHaveAttribute("data-theme");
  await page.reload();
  await expect(page.getByRole("button", { name: "Switch to light theme" })).toBeVisible();
  expect(await first()).toBe("dark");
  await page.evaluate(() => localStorage.clear());
  await page.reload();
  await expect(html).not.toHaveAttribute("data-theme");
  expect(await background()).toBe(dark);
});

test("nothing on the PR page scrolls sideways, in either theme, on a desktop or a phone", async ({ app, page }) => {
  await app.signIn(page);
  await chapteredPR(app, page);
  for (const theme of ["dark", "light"]) {
    await page.evaluate((t) => localStorage.setItem("unbottle.theme", t), theme);
    for (const [width, height] of [[1440, 900], [390, 844]]) {
      await page.setViewportSize({ width, height });
      await page.reload();
      await expect(page.locator(".diff-scroll .line:not(.placeholder)").first()).toBeVisible();
      for (const top of [0, 600]) {
        await scrollTo(page, top);
        const sideways = await page.evaluate(() => {
          const pane = document.querySelector(".diff-scroll")!;
          return { page: document.documentElement.scrollWidth - document.documentElement.clientWidth, diff: pane.scrollWidth - pane.clientWidth, left: pane.scrollLeft };
        });
        expect(sideways, `${theme} at ${width}x${height}, scrolled ${top}`).toEqual({ page: 0, diff: 0, left: 0 });
      }
    }
  }
});

const themes = ["dark", "light"] as const;
const useTheme = (page: Page, theme: (typeof themes)[number]) => page.evaluate((t) => localStorage.setItem("unbottle.theme", t), theme);
const sideways = (page: Page) => page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);

test("the Inbox lists pull requests as cards under a row of view pills that drives the address", async ({ app, page }) => {
  await app.signIn(page);
  await app.createPR(page);
  await page.route("**/api/inbox", async (route) => {
    const response = await route.fetch();
    const inbox = await response.json();
    Object.assign(inbox.mine[0], { approvals: 2, changesRequested: 0, openThreads: 3, waitingOn: "me", reason: "Unresolved threads" });
    Object.assign(inbox.mine[0].stats, { adds: 144, dels: 1, media: 4 });
    await route.fulfill({ response, json: inbox });
  });
  await page.goto(app.url);
  const card = page.locator(".pr-list li").filter({ hasText: "A clearer greeting" });
  await expect(card).toHaveCSS("border-radius", "12px");
  await expect(card).toContainText(/project #\d+ · @author · .* · Unresolved threads/);
  for (const label of ["144 additions, 1 deletion", "2 approvals", "3 unresolved threads", "4 media attachments"]) await expect(card.getByLabel(label, { exact: true })).toBeVisible();
  await expect(card.getByLabel("2 approvals")).toHaveText("Approved 2");
  await expect(page.locator(".home-load")).toHaveText("1 waiting on you");
  expect(parseFloat(await page.getByRole("heading", { level: 1 }).evaluate((e) => getComputedStyle(e).fontSize))).toBe(30);

  const views = page.getByRole("group", { name: "Show" });
  await expect(views.getByRole("button")).toHaveText(["Inbox", "Open", "Merged", "Closed", "All"]);
  await expect(views.getByRole("button", { pressed: true })).toHaveText("Inbox");
  await views.getByRole("button", { name: "Open" }).click();
  await expect(page).toHaveURL(`${app.url}/?view=open`);
  await expect(views.getByRole("button", { pressed: true })).toHaveText("Open");
  await expect(page.locator(".home-load")).toHaveText("1 open pull request");
  await views.getByRole("button", { name: "Merged" }).click();
  await expect(page).toHaveURL(`${app.url}/?view=merged`);
  await expect(page.locator(".empty-card")).toContainText("No merged pull requests");
  await views.getByRole("button", { name: "Inbox" }).click();
  await expect(page).toHaveURL(`${app.url}/`);
  await expect(card).toBeVisible();

  await page.setViewportSize({ width: 390, height: 400 });
  await page.evaluate(() => window.scrollTo(0, document.documentElement.scrollHeight));
  await expect.poll(() => page.evaluate(() => window.scrollY)).toBeGreaterThan(400);
  expect((await page.locator(".top-bar").boundingBox())!.y, "the top bar stays on a page taller than the window").toBe(0);
});

test("no page outside a review scrolls sideways on a phone, in either theme", async ({ app, page }) => {
  await app.signIn(page);
  await app.createPR(page);
  await page.setViewportSize({ width: 390, height: 844 });
  for (const theme of themes) {
    await useTheme(page, theme);
    for (const path of ["/", "/?view=all", "/new", "/repos", "/repos/project", "/repos/project/history", "/repos/project/branches", "/repos/project/settings", "/repos/project/access", "/settings", "/nowhere"]) {
      await page.goto(app.url + path);
      await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
      await expect(page.locator('.spinner, [aria-busy="true"]')).toHaveCount(0);
      if (path.startsWith("/?") || path === "/") await expect(page.locator(".pr-list li").first()).toBeVisible();
      expect(await sideways(page), `${path} in ${theme}`).toBe(0);
    }
  }
});

test("the landing page shows each screenshot in the visitor's theme, and switching moves nothing", async ({ app, page }) => {
  await page.goto(app.url);
  const shot = page.locator(".landing-frame img");
  const source = () => shot.evaluate((e: HTMLImageElement) => e.currentSrc);
  const place = () =>
    shot.evaluate((e) => {
      const r = e.getBoundingClientRect();
      return { left: r.left, top: r.top + window.scrollY, width: r.width, height: r.height, page: document.documentElement.scrollHeight };
    });
  await expect(page.locator(".landing-header").getByRole("button", { name: "Switch to light theme", exact: true })).toBeVisible();
  for (const [scene, file] of [["Overview", "overview"], ["Moved code", "walkthrough"], ["Video chapters", "video"]]) {
    await page.getByRole("tab", { name: scene }).click();
    await expect.poll(source).toMatch(new RegExp(`showcase-${file}-dark`));
    await expect.poll(() => shot.evaluate((e: HTMLImageElement) => e.complete && e.naturalWidth)).toBe(1440);
    const before = await place();
    await page.getByRole("button", { name: "Switch to light theme", exact: true }).click();
    await expect.poll(source).toMatch(new RegExp(`showcase-${file}-light`));
    await expect(page.locator("html")).toHaveAttribute("data-theme", "light");
    expect(await place()).toEqual(before);
    await page.getByRole("button", { name: /^Dark · Light/ }).click();
    await expect.poll(source).toMatch(new RegExp(`showcase-${file}-dark`));
    expect(await place()).toEqual(before);
  }
  await page.setViewportSize({ width: 390, height: 844 });
  for (const theme of themes) {
    await useTheme(page, theme);
    await page.reload();
    await expect.poll(source).toMatch(new RegExp(`showcase-overview-${theme}`));
    expect(await sideways(page), theme).toBe(0);
  }
});
