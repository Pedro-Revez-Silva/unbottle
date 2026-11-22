import { test, expect, type Page } from "@playwright/test";
import { writeFileSync } from "node:fs";
import { resolve } from "node:path";
import { CH, create, put, save, server, world, type Change } from "./changes-world";

type PR = { id: number; state: string; headSha: string };
type Verdict = { state: string; commitSha: string };

const s7 = (sha: string) => sha.slice(0, 7);
const busy = { status: 500, contentType: "application/json", body: '{"error":"git is busy"}' };

async function failWhile(page: Page, pattern: string, failing: () => boolean, refused = { count: 0 }) {
  await page.route(pattern, (route) => (failing() ? (refused.count++, route.fulfill(busy)) : route.continue()));
  return refused;
}

const problem = (page: Page) => page.locator(".review-bar").getByRole("alert");

test("an ordinary PR: a failed line batch holds back the verdict and the merge until a retry loads it", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const alice = w.alice;
    const bob = w.bob;
    w.push({ "docs/scale.md": "1:1000\nkm per cm\n" }, "Add the scale", "feature/scale");
    const pr = await S.session(alice, "POST", "/api/prs", { repo: "atlas", title: "Add the scale", body: "", baseRef: "main", headRef: "feature/scale" }) as PR;
    const approvals = async () => ((await S.session(alice, "GET", `/api/prs/${pr.id}/reviews`)) as Verdict[]).filter((r) => r.state === "APPROVED").map((r) => r.commitSha);
    const failing = new Set([alice, bob]);
    for (const p of [alice, bob]) await failWhile(p, `**/api/prs/${pr.id}/hunks*`, () => failing.has(p));

    await bob.goto(`${S.url}/prs/${pr.id}`);
    await bob.locator(".review-bar").getByRole("button", { name: "Review", exact: true }).click();
    const verdict = bob.getByRole("dialog", { name: "Finish your review" });
    await verdict.getByLabel("Review summary").fill("Scale checked.");
    await verdict.getByRole("radio", { name: /Approve/ }).check();
    await expect(verdict.getByRole("button", { name: "Submit review" }), "no verdict on lines that never loaded").toBeDisabled();
    await expect(problem(bob)).toContainText(`Some changed lines of ${s7(pr.headSha)} couldn't load`);
    expect(await approvals()).toEqual([]);

    await alice.goto(`${S.url}/prs/${pr.id}`);
    await alice.locator(".review-bar").getByRole("button", { name: "Merge…" }).click();
    const merge = alice.getByRole("dialog", { name: "Merge into main" });
    await expect(merge.getByRole("button", { name: "Merge", exact: true }), "no merge of lines that never loaded").toBeDisabled();
    await expect(problem(alice)).toContainText("couldn't load");
    expect((await S.session(alice, "GET", `/api/prs/${pr.id}`) as PR).state).toBe("open");

    failing.delete(bob);
    await problem(bob).getByRole("button", { name: "Retry" }).click();
    await expect(problem(bob)).toHaveCount(0);
    await expect(bob.getByText("km per cm").first()).toBeVisible();
    await expect(verdict.getByLabel("Review summary"), "the draft survives the failure and the retry").toHaveValue("Scale checked.");
    await expect(verdict.getByRole("radio", { name: /Approve/ })).toBeChecked();
    await expect(verdict).toContainText(`Applies to ${s7(pr.headSha)}, the revision on screen.`);
    await verdict.getByRole("button", { name: "Submit review" }).click();
    await expect(verdict).toHaveCount(0);
    expect(await approvals()).toEqual([pr.headSha]);

    await expect(problem(alice)).toContainText("couldn't load");
    await expect(merge.getByRole("button", { name: "Merge", exact: true })).toBeDisabled();
    expect((await S.session(alice, "GET", `/api/prs/${pr.id}`) as PR).state).toBe("open");
    failing.delete(alice);
    await problem(alice).getByRole("button", { name: "Retry" }).click();
    await expect(problem(alice)).toHaveCount(0);
    await expect(merge.getByRole("button", { name: "Merge", exact: true })).toBeEnabled();
    await merge.getByRole("button", { name: "Merge", exact: true }).click();
    await expect(alice.locator(".review-bar .state-merged")).toBeVisible();
    expect((await S.session(alice, "GET", `/api/prs/${pr.id}`) as PR).state).toBe("merged");
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a change's review: a failed line batch holds back land and verdict through a failed retry, and a working retry keeps the draft", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const alice = w.alice;
    const bob = w.bob;
    const c = await save(w.a, await create(w.a, "Label the rivers"), [put("docs/rivers.md", "Tagus\nDouro\n")]);
    const prId = (await S.session(alice, "POST", `${CH}/${c.id}/review`, { expectedHead: c.head }) as { pr: number }).pr;
    const head = (await S.session(alice, "GET", `/api/prs/${prId}`) as PR).headSha;
    const approvals = async () => ((await S.session(alice, "GET", `/api/prs/${prId}/reviews`)) as Verdict[]).filter((r) => r.state === "APPROVED").map((r) => r.commitSha);
    const failing = new Set([alice, bob]);
    await failWhile(alice, `**/api/prs/${prId}/hunks*`, () => failing.has(alice));
    const bobRefused = await failWhile(bob, `**/api/prs/${prId}/hunks*`, () => failing.has(bob));

    await bob.goto(`${S.url}/prs/${prId}`);
    await bob.locator(".review-bar").getByRole("button", { name: "Review", exact: true }).click();
    const verdict = bob.getByRole("dialog", { name: "Finish your review" });
    const submit = verdict.getByRole("button", { name: "Submit review" });
    await verdict.getByLabel("Review summary").fill("Both rivers are labelled.");
    await verdict.getByRole("radio", { name: /Approve/ }).check();
    await expect(verdict.getByRole("alert")).toContainText(`Some changed lines of ${s7(head)} couldn't load.`);
    await expect(submit).toBeDisabled();
    const refusedBefore = bobRefused.count;
    await verdict.getByRole("alert").getByRole("button", { name: "Retry" }).click();
    await expect.poll(() => bobRefused.count, { message: "Retry asks for the lines again" }).toBeGreaterThan(refusedBefore);
    await expect(verdict.getByRole("alert"), "a retry that fails again says so again").toContainText("couldn't load");
    await expect(submit).toBeDisabled();
    expect(await approvals()).toEqual([]);

    await alice.goto(`${S.url}/prs/${prId}`);
    await alice.locator(".review-bar").getByRole("button", { name: "Land…" }).click();
    const landing = alice.getByRole("dialog", { name: "Land on main" });
    await expect(landing.getByRole("alert")).toContainText(`Some changed lines of ${s7(head)} couldn't load.`);
    await expect(landing.getByRole("button", { name: "Land on main" })).toBeDisabled();
    expect((await w.a.call<Change>("GET", `${CH}/${c.id}`)).state, "nothing lands while its lines are missing").toBe("open");

    failing.delete(bob);
    await verdict.getByRole("alert").getByRole("button", { name: "Retry" }).click();
    await expect(verdict.getByRole("alert")).toHaveCount(0);
    await expect(bob.getByText("Douro").first()).toBeVisible();
    await expect(verdict.getByLabel("Review summary")).toHaveValue("Both rivers are labelled.");
    await expect(verdict.getByRole("radio", { name: /Approve/ })).toBeChecked();
    await expect(verdict).toContainText(`Applies to ${s7(head)}, the revision on screen.`);
    await submit.click();
    await expect(verdict).toHaveCount(0);
    expect(await approvals()).toEqual([head]);

    failing.delete(alice);
    await landing.getByRole("alert").getByRole("button", { name: "Retry" }).click();
    await expect(landing.getByRole("alert")).toHaveCount(0);
    await expect(landing).toContainText(`Lands ${s7(head)}, the revision shown`);
    await landing.getByRole("button", { name: "Land on main" }).click();
    await expect(alice.getByLabel("Reviewed change")).toContainText(", landed as");
    expect((await w.a.call<Change>("GET", `${CH}/${c.id}`)).state).toBe("landed");
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a walkthrough that fails on first load says so, holds back the verdict, and a retry brings the lines and the verdict back", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const alice = w.alice;
    const bob = w.bob;
    w.push({ "docs/legend.md": "city\npeak\n" }, "Add the legend", "feature/legend");
    const pr = await S.session(alice, "POST", "/api/prs", { repo: "atlas", title: "Add the legend", body: "", baseRef: "main", headRef: "feature/legend" }) as PR;
    const approvals = async () => ((await S.session(alice, "GET", `/api/prs/${pr.id}/reviews`)) as Verdict[]).filter((r) => r.state === "APPROVED").map((r) => r.commitSha);
    const reporter = await S.agent(alice);
    expect((await reporter.raw("POST", "/api/repos/atlas/checks", { commit: pr.headSha, name: "tests", status: "passed", summary: "The suite passed", agent: "qa-bot" })).status).toBe(201);
    let failing = true;
    await failWhile(bob, `**/api/prs/${pr.id}/walkthrough*`, () => failing);

    await bob.goto(`${S.url}/prs/${pr.id}`);
    await expect(problem(bob)).toContainText(`The walkthrough of ${s7(pr.headSha)} couldn't load`);
    await expect(bob.locator(".checks-pill"), "a revision that isn't on screen shows no checks").toHaveCount(0);
    await bob.locator(".review-bar").getByRole("button", { name: "Review", exact: true }).click();
    const verdict = bob.getByRole("dialog", { name: "Finish your review" });
    const submit = verdict.getByRole("button", { name: "Submit review" });
    await verdict.getByLabel("Review summary").fill("Legend is complete.");
    await verdict.getByRole("radio", { name: /Approve/ }).check();
    await expect(verdict.getByRole("alert")).toContainText("couldn't load");
    await expect(submit).toBeDisabled();
    expect(await approvals()).toEqual([]);

    failing = false;
    await verdict.getByRole("alert").getByRole("button", { name: "Retry" }).click();
    await expect(verdict.getByRole("alert")).toHaveCount(0);
    await expect(bob.getByText("peak").first()).toBeVisible();
    await expect(bob.locator(".checks-pill")).toContainText("1/1 checks");
    await expect(verdict.getByLabel("Review summary")).toHaveValue("Legend is complete.");
    await expect(verdict).toContainText(`Applies to ${s7(pr.headSha)}, the revision on screen.`);
    await submit.click();
    await expect(verdict).toHaveCount(0);
    expect(await approvals()).toEqual([pr.headSha]);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a line batch that comes back without some of its hunks holds the verdict and offers a retry", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const alice = w.alice;
    const bob = w.bob;
    w.push({ "docs/alpha.md": "alpha\n", "docs/beta.md": "beta\n" }, "Add two notes", "feature/notes");
    const pr = await S.session(alice, "POST", "/api/prs", { repo: "atlas", title: "Add two notes", body: "", baseRef: "main", headRef: "feature/notes" }) as PR;
    const approvals = async () => ((await S.session(alice, "GET", `/api/prs/${pr.id}/reviews`)) as Verdict[]).filter((r) => r.state === "APPROVED").map((r) => r.commitSha);
    let omitting = true;
    let omitted = 0;
    await bob.route(`**/api/prs/${pr.id}/hunks*`, async (route) => {
      if (!omitting) return route.continue();
      const answer = await route.fetch();
      const bodies = (await answer.json()) as Record<string, unknown>;
      const ids = Object.keys(bodies);
      delete bodies[ids[ids.length - 1]];
      omitted++;
      await route.fulfill({ response: answer, json: bodies });
    });

    await bob.goto(`${S.url}/prs/${pr.id}`);
    await bob.locator(".review-bar").getByRole("button", { name: "Review", exact: true }).click();
    const verdict = bob.getByRole("dialog", { name: "Finish your review" });
    const submit = verdict.getByRole("button", { name: "Submit review" });
    await verdict.getByLabel("Review summary").fill("Both notes read well.");
    await verdict.getByRole("radio", { name: /Approve/ }).check();
    await expect.poll(() => omitted).toBeGreaterThan(0);
    await expect(verdict.getByRole("alert")).toContainText(`Some changed lines of ${s7(pr.headSha)} couldn't load.`);
    await expect(submit).toBeDisabled();
    expect(await approvals()).toEqual([]);

    omitting = false;
    await verdict.getByRole("alert").getByRole("button", { name: "Retry" }).click();
    await expect(verdict.getByRole("alert")).toHaveCount(0);
    await expect(verdict.getByLabel("Review summary")).toHaveValue("Both notes read well.");
    await expect(verdict).toContainText(`Applies to ${s7(pr.headSha)}, the revision on screen.`);
    await submit.click();
    await expect(verdict).toHaveCount(0);
    expect(await approvals()).toEqual([pr.headSha]);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("the Changes page doesn't send a failed lazy line request again and again", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const alice = w.alice;
    const gazetteer = Array.from({ length: 20_050 }, (_, i) => `place ${i}`).join("\n") + "\n";
    const c = await save(w.a, await create(w.a, "Import the gazetteer"), [put("docs/gazetteer.txt", gazetteer)]);
    const sent: number[] = [];
    await alice.route((u) => u.pathname === `${CH}/${c.id}/hunks`, (route) => {
      sent.push(Date.now());
      return route.fulfill(busy);
    });
    await alice.goto(`${S.url}/repos/atlas/changes/${c.id}`);
    await expect(alice.getByRole("heading", { name: "Import the gazetteer" })).toBeVisible();
    await expect.poll(() => sent.length, { message: "the diff asks for its lines lazily" }).toBeGreaterThan(0);
    const first = sent.length;
    await alice.waitForTimeout(3_000);
    expect(sent.length - first, "a failed lazy request isn't sent again on every render").toBeLessThanOrEqual(1);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a walkthrough that falls behind a recomputed diff holds the verdict until a retry brings a walkthrough that places every hunk", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const alice = w.alice;
    const bob = w.bob;
    w.push({ "docs/ridge.md": "ridge\nvalley\n" }, "Add the ridge", "feature/ridge");
    const pr = await S.session(alice, "POST", "/api/prs", { repo: "atlas", title: "Add the ridge", body: "", baseRef: "main", headRef: "feature/ridge" }) as PR;
    const approvals = async () => ((await S.session(alice, "GET", `/api/prs/${pr.id}/reviews`)) as Verdict[]).filter((r) => r.state === "APPROVED").map((r) => r.commitSha);
    const manifest = await S.session(alice, "GET", `/api/prs/${pr.id}/diff`) as { files: { hunks: { id: string }[] }[] };
    const hunkA = manifest.files[0].hunks[0].id;
    const hunkB = `${hunkA}recomputed`;
    const renamed = (text: string) => text.split(hunkA).join(hunkB);
    const json = (body: string) => ({ status: 200, contentType: "application/json", body });
    let mode: "omit" | "recomputed" | "repaired" = "omit";
    let recomputedServed = false;

    await bob.route((u) => u.pathname === `/api/prs/${pr.id}/hunks`, async (route) => {
      const url = new URL(route.request().url());
      if (mode === "omit" || !(url.searchParams.get("ids") ?? "").split(",").includes(hunkB)) return route.fulfill(json("{}"));
      url.searchParams.set("ids", hunkA);
      const answer = await route.fetch({ url: url.toString() });
      await route.fulfill({ response: answer, body: renamed(await answer.text()) });
    });
    await bob.route((u) => u.pathname === `/api/prs/${pr.id}/diff`, async (route) => {
      if (mode === "omit") return route.continue();
      const answer = await route.fetch();
      recomputedServed = true;
      await route.fulfill({ response: answer, body: renamed(await answer.text()) });
    });
    await bob.route((u) => u.pathname === `/api/prs/${pr.id}/walkthrough`, async (route) => {
      if (mode === "omit") return route.continue();
      if (mode === "recomputed") return route.fulfill(busy);
      const answer = await route.fetch();
      await route.fulfill({ response: answer, body: renamed(await answer.text()) });
    });

    await bob.goto(`${S.url}/prs/${pr.id}`);
    await bob.locator(".review-bar").getByRole("button", { name: "Review", exact: true }).click();
    const verdict = bob.getByRole("dialog", { name: "Finish your review" });
    const submit = verdict.getByRole("button", { name: "Submit review" });
    await verdict.getByLabel("Review summary").fill("The ridge is drawn.");
    await verdict.getByRole("radio", { name: /Approve/ }).check();
    await expect(verdict.getByRole("alert")).toContainText(`Some changed lines of ${s7(pr.headSha)} couldn't load.`);
    await expect(submit).toBeDisabled();

    mode = "recomputed";
    await verdict.getByRole("alert").getByRole("button", { name: "Retry" }).click();
    await expect.poll(() => recomputedServed, { message: "the retry refetched the recomputed diff" }).toBe(true);
    await expect(verdict.getByRole("alert")).toContainText(`The walkthrough of ${s7(pr.headSha)} couldn't load`);
    await expect(submit, "the old walkthrough can't show the recomputed hunk").toBeDisabled();
    expect(await approvals()).toEqual([]);

    mode = "repaired";
    await verdict.getByRole("alert").getByRole("button", { name: "Retry" }).click();
    await expect(verdict.getByRole("alert")).toHaveCount(0);
    await expect(bob.getByText("valley").first()).toBeVisible();
    await expect(verdict.getByLabel("Review summary")).toHaveValue("The ridge is drawn.");
    await expect(verdict).toContainText(`Applies to ${s7(pr.headSha)}, the revision on screen.`);
    await submit.click();
    await expect(verdict).toHaveCount(0);
    expect(await approvals()).toEqual([pr.headSha]);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a PR closed while its review dialog is open keeps a line failure and its Retry in the bar", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const alice = w.alice;
    const bob = w.bob;
    w.push({ "docs/coast.md": "coast\n" }, "Add the coast", "feature/coast");
    const pr = await S.session(alice, "POST", "/api/prs", { repo: "atlas", title: "Add the coast", body: "", baseRef: "main", headRef: "feature/coast" }) as PR;
    let failing = true;
    await failWhile(bob, `**/api/prs/${pr.id}/hunks*`, () => failing);
    await bob.goto(`${S.url}/prs/${pr.id}`);
    await bob.locator(".review-bar").getByRole("button", { name: "Review", exact: true }).click();
    const verdict = bob.getByRole("dialog", { name: "Finish your review" });
    await expect(verdict.getByRole("alert")).toContainText("couldn't load");

    await S.session(alice, "PATCH", `/api/prs/${pr.id}`, { state: "closed" });
    await expect(verdict, "the closed PR offers no verdict").toHaveCount(0);
    await expect(problem(bob), "the failure stays visible once no dialog shows it").toContainText("couldn't load");
    failing = false;
    await problem(bob).getByRole("button", { name: "Retry" }).click();
    await expect(problem(bob)).toHaveCount(0);
    await expect(bob.getByText("coast").first()).toBeVisible();
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

const fileOnly = [
  {
    kind: "binary",
    row: "Binary file",
    change: (work: string, git: (...args: string[]) => string) => {
      writeFileSync(resolve(work, "docs/legend.png"), Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 1, 0, 2, 0, 3]));
      git("add", "-A");
    },
  },
  { kind: "pure rename", row: "Renamed without changes", change: (_: string, git: (...args: string[]) => string) => void git("mv", "src/old.ts", "src/legacy.ts") },
  { kind: "mode-only", row: "No textual changes", change: (_: string, git: (...args: string[]) => string) => void git("update-index", "--chmod=+x", "src/app.ts") },
];

for (const { kind, row, change } of fileOnly) {
  test(`a ${kind} comparison with a failing walkthrough holds the verdict and the merge until a retry shows its row`, async ({ browser }, info) => {
    test.setTimeout(120_000);
    const S = await server(info);
    try {
      const w = await world(S, browser);
      const alice = w.alice;
      const bob = w.bob;
      const git = (...args: string[]) => S.git(w.a.token, ...args);
      git("checkout", "-q", "-B", "feature/file-only", w.base);
      change(S.work, git);
      git("-c", "commit.gpgsign=false", "commit", "-qm", `A ${kind} change`);
      git("push", "-q", "unbottle", "HEAD:feature/file-only");
      const pr = await S.session(alice, "POST", "/api/prs", { repo: "atlas", title: `A ${kind} change`, body: "", baseRef: "main", headRef: "feature/file-only" }) as PR;
      const diff = await S.session(alice, "GET", `/api/prs/${pr.id}/diff`) as { files: { hunks: unknown[] }[] };
      expect(diff.files.map((f) => f.hunks.length), `the ${kind} file has no text hunks`).toEqual([0]);
      const approvals = async () => ((await S.session(alice, "GET", `/api/prs/${pr.id}/reviews`)) as Verdict[]).filter((r) => r.state === "APPROVED").map((r) => r.commitSha);
      const failing = new Set([alice, bob]);
      for (const p of [alice, bob]) await failWhile(p, `**/api/prs/${pr.id}/walkthrough*`, () => failing.has(p));

      await bob.goto(`${S.url}/prs/${pr.id}`);
      await bob.locator(".review-bar").getByRole("button", { name: "Review", exact: true }).click();
      const verdict = bob.getByRole("dialog", { name: "Finish your review" });
      const submit = verdict.getByRole("button", { name: "Submit review" });
      await verdict.getByRole("radio", { name: /Approve/ }).check();
      await expect(verdict.getByRole("alert")).toContainText(`The walkthrough of ${s7(pr.headSha)} couldn't load`);
      await expect(submit).toBeDisabled();
      await expect(bob.locator(".binary"), "no row of the change is on screen").toHaveCount(0);
      expect(await approvals()).toEqual([]);

      await alice.goto(`${S.url}/prs/${pr.id}`);
      await alice.locator(".review-bar").getByRole("button", { name: "Merge…" }).click();
      const merge = alice.getByRole("dialog", { name: "Merge into main" });
      await expect(merge.getByRole("alert")).toContainText("couldn't load");
      await expect(merge.getByRole("button", { name: "Merge", exact: true })).toBeDisabled();
      expect((await S.session(alice, "GET", `/api/prs/${pr.id}`) as PR).state).toBe("open");

      failing.delete(bob);
      await verdict.getByRole("alert").getByRole("button", { name: "Retry" }).click();
      await expect(bob.locator(".binary")).toHaveText(row);
      await expect(verdict.getByRole("alert")).toHaveCount(0);
      await submit.click();
      await expect(verdict).toHaveCount(0);
      expect(await approvals()).toEqual([pr.headSha]);

      failing.delete(alice);
      await merge.getByRole("alert").getByRole("button", { name: "Retry" }).click();
      await expect(alice.locator(".binary")).toHaveText(row);
      await merge.getByRole("button", { name: "Merge", exact: true }).click();
      await expect(alice.locator(".review-bar .state-merged")).toBeVisible();
      expect((await S.session(alice, "GET", `/api/prs/${pr.id}`) as PR).state).toBe("merged");
      expect(S.errors).toEqual([]);
    } finally {
      await S.close();
    }
  });
}

test("a native merge whose status refresh fails after a push says the status is for the old head, and Check again enables it", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const alice = w.alice;
    w.push({ "docs/compass.md": "north\n" }, "Add the compass", "feature/compass");
    const pr = await S.session(alice, "POST", "/api/prs", { repo: "atlas", title: "Add the compass", body: "", baseRef: "main", headRef: "feature/compass" }) as PR;
    const statusPath = `/api/prs/${pr.id}/status`;
    const loaded = alice.waitForResponse((r) => new URL(r.url()).pathname === statusPath && r.ok());
    await alice.goto(`${S.url}/prs/${pr.id}`);
    await loaded;
    let failing = true;
    const refused = await failWhile(alice, `**${statusPath}`, () => failing);

    const moved = w.push({ "docs/compass.md": "north\nsouth\n" }, "Add south", "feature/compass");
    await expect.poll(async () => ((await S.session(alice, "GET", `/api/prs/${pr.id}`)) as PR).headSha, { timeout: 15_000 }).toBe(moved);
    await expect(alice.getByText("south").first()).toBeVisible();
    await expect.poll(() => refused.count, { message: "the status refresh after the push failed" }).toBeGreaterThan(0);

    await alice.locator(".review-bar").getByRole("button", { name: "Merge…" }).click();
    const merge = alice.getByRole("dialog", { name: "Merge into main" });
    const button = merge.getByRole("button", { name: "Merge", exact: true });
    const behind = merge.locator(".status-behind");
    await expect(behind).toContainText(`The status is for ${s7(pr.headSha)}, an earlier revision than the one shown (${s7(moved)}). It couldn't be refreshed: git is busy.`);
    await expect(button, "no merge on a status for another head").toBeDisabled();
    expect(((await S.session(alice, "GET", `/api/prs/${pr.id}`)) as PR).state).toBe("open");

    failing = false;
    await behind.getByRole("button", { name: "Check again" }).click();
    await expect(behind).toHaveCount(0);
    await expect(merge).toContainText(`Merges exactly ${s7(moved)} into main`);
    await expect(button).toBeEnabled();
    const sent = alice.waitForRequest((r) => r.method() === "POST" && new URL(r.url()).pathname.startsWith(`/api/prs/${pr.id}/merge`));
    await button.click();
    expect((await sent).postDataJSON()).toMatchObject({ expectedHeadSha: moved });
    await expect(alice.locator(".review-bar .state-merged")).toBeVisible();
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a hosted PR whose first status read fails says why Merge isn't offered, and Check again brings it", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const alice = w.alice;
    w.push({ "docs/tides.md": "high\nlow\n" }, "Add the tides", "feature/tides");
    const pr = await S.session(alice, "POST", "/api/prs", { repo: "atlas", title: "Add the tides", body: "", baseRef: "main", headRef: "feature/tides" }) as PR;
    let failing = true;
    await failWhile(alice, `**/api/prs/${pr.id}/status`, () => failing);

    await alice.goto(`${S.url}/prs/${pr.id}`);
    await expect(alice.getByText("low").first()).toBeVisible();
    const note = alice.locator(".review-bar .status-failed");
    await expect(note).toContainText("Couldn't load the merge status: git is busy. Merging waits for it.");
    await expect(alice.locator(".review-bar").getByRole("button", { name: "Merge…" }), "no merge without a status").toHaveCount(0);
    await alice.locator(".review-bar").getByRole("button", { name: "Comment", exact: true }).click();
    const verdict = alice.getByRole("dialog", { name: "Finish your review" });
    await verdict.getByLabel("Review summary").fill("Tides look right.");

    failing = false;
    let detailsFailing = true;
    const details = await failWhile(alice, `**/api/prs/${pr.id}`, () => detailsFailing);
    await note.getByRole("button", { name: "Check again" }).click();
    await expect(note).toHaveCount(0);
    expect(details.count, "Check again reads the status only").toBe(0);
    detailsFailing = false;
    await expect(verdict.getByLabel("Review summary"), "the draft is intact").toHaveValue("Tides look right.");
    await alice.locator(".review-bar").getByRole("button", { name: "Merge…" }).click();
    await expect(alice.getByRole("dialog", { name: "Merge into main" }).getByRole("button", { name: "Merge", exact: true })).toBeEnabled();
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a merge dialog whose status is for a newer head than the page shows points at Refresh instead of checking again", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const alice = w.alice;
    w.push({ "docs/delta.md": "river\n" }, "Add the delta", "feature/delta");
    const pr = await S.session(alice, "POST", "/api/prs", { repo: "atlas", title: "Add the delta", body: "", baseRef: "main", headRef: "feature/delta" }) as PR;
    await alice.goto(`${S.url}/prs/${pr.id}`);
    await expect(alice.getByText("river").first()).toBeVisible();

    const held: import("@playwright/test").Route[] = [];
    const details = (u: URL) => u.pathname === `/api/prs/${pr.id}`;
    await alice.route(details, (route) => (route.request().method() === "GET" ? void held.push(route) : route.fallback()));
    const statusPath = `/api/prs/${pr.id}/status`;
    const moved = w.push({ "docs/delta.md": "river\nsea\n" }, "Reach the sea", "feature/delta");
    await alice.waitForResponse(async (r) => new URL(r.url()).pathname === statusPath && r.ok() && (await r.json()).headSha === moved);
    await expect.poll(() => held.length, { message: "the page's read of the moved PR is still on its way" }).toBeGreaterThan(0);

    await alice.locator(".review-bar").getByRole("button", { name: "Merge…" }).click();
    const merge = alice.getByRole("dialog", { name: "Merge into main" });
    const behind = merge.locator(".status-behind");
    await expect(behind).toContainText(`The status is for ${s7(moved)}, a newer revision than this page shows (${s7(pr.headSha)}). Press Refresh at the top of the page to load it.`);
    await expect(behind.getByRole("button"), "no Check again where the page itself is behind").toHaveCount(0);
    await expect(merge.getByRole("button", { name: "Merge", exact: true })).toBeDisabled();

    await alice.unroute(details);
    await alice.getByRole("button", { name: "Refresh", exact: true }).click();
    await expect(alice.getByText("sea").first()).toBeVisible();
    await alice.locator(".review-bar").getByRole("button", { name: "Merge…" }).click();
    await expect(merge.locator(".status-behind")).toHaveCount(0);
    await expect(merge).toContainText(`Merges exactly ${s7(moved)} into main`);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});
