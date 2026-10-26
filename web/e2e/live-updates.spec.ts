import { test, expect } from "./fixtures";

type PR = { id: number; githubNumber: number; title: string };
type Recorded = { type: string; pr?: number };

// Hosted CI once caught this race: a PR's GitHub copy finished while the PR page was making
// its first read, so that read answered "not on GitHub yet", the server's "pr" event arrived
// while it was still running and was dropped, and the page kept offering "Open on GitHub".
//
// Here the page's first read of the PR is held: the test fetches the server's real answer at
// once (still unpublished) and delivers it only after publication has completed and its event
// has reached the page. That late delivery is the simulated part; publication, the events and
// every other request are the app's normal ones against the fake GitHub. No reload, no extra
// polling by the page.
test("a PR published while its page first loads shows its GitHub link without a reload (simulated slow first read)", async ({ app, page }) => {
  // Test aid: record the server events this page receives, in order.
  await page.addInitScript(() => {
    const w = window as unknown as { __events: Recorded[]; __sseOpen: boolean };
    w.__events = [];
    w.__sseOpen = false;
    const Native = window.EventSource;
    window.EventSource = class extends Native {
      constructor(url: string | URL, init?: EventSourceInit) {
        super(url, init);
        this.addEventListener("open", () => (w.__sseOpen = true));
        this.addEventListener("message", (e) => w.__events.push(JSON.parse((e as MessageEvent).data)));
      }
    } as typeof EventSource;
  });
  await app.signIn(page);
  const created = (await app.api(page, "POST", "/api/prs", {
    repo: "project", title: "Publish while loading", body: "", baseRef: "main", headRef: "feature/greeting", publish: false,
  })) as PR;
  expect(created.githubNumber).toBe(0);

  let release!: () => void;
  const released = new Promise<void>((resolve) => (release = resolve));
  let holding!: () => void;
  const held = new Promise<void>((resolve) => (holding = resolve));
  let first = true;
  await page.route(`${app.url}/api/prs/${created.id}`, async (route) => {
    if (!first || route.request().method() !== "GET") return route.continue();
    first = false;
    const snapshot = await route.fetch();
    holding();
    await released;
    await route.fulfill({ response: snapshot });
  });
  await page.goto(`${app.url}/prs/${created.id}`);
  await held;
  await expect.poll(() => page.evaluate(() => (window as unknown as { __sseOpen: boolean }).__sseOpen)).toBe(true);

  // Publish the normal way. The request itself sends one "pr" event; the GitHub copy
  // completing commits the number and then sends the second.
  await app.api(page, "POST", `/api/prs/${created.id}/publish`, { draft: false });
  await expect.poll(async () => ((await app.api(page, "GET", `/api/prs/${created.id}`)) as PR).githubNumber).toBe(1);
  const prEvents = () => page.evaluate((id) => (window as unknown as { __events: Recorded[] }).__events.filter((e) => e.type === "pr" && e.pr === id).length, created.id);
  await expect.poll(prEvents).toBeGreaterThanOrEqual(2);

  release(); // the stale "not on GitHub yet" answer arrives last
  await expect(page.getByRole("heading", { name: "Publish while loading", exact: true })).toBeVisible();
  await expect(page.getByRole("link", { name: "GitHub #1" })).toHaveAttribute("href", /\/pull\/1$/);
  await expect(page.getByRole("button", { name: "Open on GitHub" })).toHaveCount(0);

  // A later event refreshes the PR in place: an unsent review summary stays.
  await page.locator(".review-bar").getByRole("button", { name: /^Comment/ }).click();
  const summary = page.getByRole("textbox", { name: "Review summary" });
  await summary.fill("Draft written before the title changed");
  await app.api(page, "PATCH", `/api/prs/${created.id}`, { title: "Published while loading" });
  await expect(page.getByRole("heading", { name: "Published while loading", exact: true })).toBeVisible();
  await expect(summary).toHaveValue("Draft written before the title changed");
});
