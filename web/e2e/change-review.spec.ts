import { test, expect, type Page } from "@playwright/test";
import { CH, create, land, put, save, server, world, type Change } from "./changes-world";

type Review = { pr: number; state: string; revision: { id: string }; changeHead: string; moved: boolean; newerSaves: number };
type Reviewed = Change & { review: Review | null };
type Manifest = { files: { path: string; status: string; adds: number; dels: number }[] };
type PR = { id: number; state: string; headSha: string; revisions?: { headSha: string }[]; change?: { id: string; state: string; moved: boolean; newerSaves: number } };

const shape = (m: Manifest) => m.files.map((f) => `${f.status} ${f.path} +${f.adds} -${f.dels}`);
const reviewOf = (page: Page) => page.getByLabel("Review", { exact: true });
const reviewedChange = (page: Page) => page.getByLabel("Reviewed change");

test("change page: request a review, follow it both ways, see newer saves, update it after a stale refusal", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const c = await save(w.a, await create(w.a, "Bump the version"), [put("src/app.ts", "export const version = 2;\nexport const name = \"atlas\";\n"), put("docs/notes.md", "notes\n")]);
    const page = w.alice;
    await page.goto(`${S.url}/repos/atlas/changes/${c.id}`);
    await expect(reviewOf(page)).toContainText("Not up for review yet.");
    await expect(page.getByRole("button", { name: "Request review" })).toBeEnabled();

    await w.dave.goto(`${S.url}/repos/atlas/changes/${c.id}`);
    await expect(w.dave.getByRole("heading", { name: "Bump the version" })).toBeVisible();
    await expect(w.dave.getByRole("button", { name: "Request review" }), "a reader can't ask for review").toHaveCount(0);

    await page.getByRole("button", { name: "Request review" }).click();
    const link = reviewOf(page).getByRole("link", { name: /^pull request #\d+$/ });
    await expect(link).toBeVisible();
    expect(await page.getByTestId("standing").count(), "where it stands stays on screen when the review is requested").toBe(1);
    await expect(reviewOf(page)).toContainText("In review as pull request #");
    await expect(page.getByRole("button", { name: /review$/ })).toHaveCount(0);

    const asked = await w.a.call<Reviewed>("GET", `${CH}/${c.id}`);
    expect(asked.review).toMatchObject({ state: "open", changeHead: c.head, moved: false, newerSaves: 0 });
    const prId = asked.review!.pr;
    expect(await link.getAttribute("href")).toBe(`/prs/${prId}`);
    const pr = await S.session(page, "GET", `/api/prs/${prId}`) as PR;
    expect(pr).toMatchObject({ state: "open", headSha: asked.review!.revision.id, change: { id: c.id, state: "open", moved: false } });
    const prDiff = await S.session(page, "GET", `/api/prs/${prId}/diff`) as Manifest;
    const changeDiff = await w.a.call<Manifest>("GET", `${CH}/${c.id}/diff?head=${c.head}`);
    expect(shape(prDiff), "the review shows the change's diff").toEqual(shape(changeDiff));

    await link.click();
    await expect(page).toHaveURL(new RegExp(`/prs/${prId}$`));
    const headLink = page.getByRole("link", { name: "Bump the version", exact: true }).first();
    await expect(headLink, "the header names the change it reviews").toHaveAttribute("href", `/repos/atlas/changes/${c.id}`);
    await expect(page.getByText(/refs\/unbottle\/review/)).toHaveCount(0);
    await expect(reviewedChange(page)).toContainText(`Reviews change ${c.id} into main`);
    await expect(reviewedChange(page).locator(".warn")).toHaveCount(0);
    await reviewedChange(page).getByRole("link", { name: c.id }).click();
    await expect(page).toHaveURL(new RegExp(`/repos/atlas/changes/${c.id}$`));

    const once = await save(w.a, c, [put("docs/notes.md", "notes, again\n")]);
    await expect(reviewOf(page)).toContainText("1 save newer than the review.", { timeout: 12_000 });
    const twice = await save(w.a, once, [put("docs/more.md", "more\n")]);
    await expect(reviewOf(page)).toContainText("2 saves newer than the review.", { timeout: 12_000 });
    await expect(page.getByRole("button", { name: "Update review" })).toBeEnabled();

    await page.goto(`${S.url}/prs/${prId}`);
    await expect(reviewedChange(page)).toContainText("2 saves newer than this revision.");
    await reviewedChange(page).getByRole("link", { name: c.id }).click();
    await expect(page.getByRole("button", { name: "Update review" })).toBeEnabled();

    let thrice: Change | undefined;
    await page.route(`**${CH}/${c.id}/review`, async (route) => {
      thrice = await save(w.a, twice, [put("docs/more.md", "more, again\n")]);
      await route.continue();
    });
    await page.getByRole("button", { name: "Update review" }).click();
    await expect(page.getByRole("alert")).toContainText("Not updated. It was saved again after you opened this");
    await page.unroute(`**${CH}/${c.id}/review`);
    await expect(reviewOf(page)).toContainText("3 saves newer than the review.");
    const stale = await w.a.call<Reviewed>("GET", `${CH}/${c.id}`);
    expect(stale.review!.changeHead, "the stale request changed nothing").toBe(c.head);

    await expect(reviewOf(page).locator("code")).toHaveText(thrice!.head.slice(0, 7));
    await page.getByRole("button", { name: "Update review" }).click();
    await expect(reviewOf(page)).toHaveText(/^In review as pull request #\d+\.$/);
    const updated = await w.a.call<Reviewed>("GET", `${CH}/${c.id}`);
    expect(updated.review).toMatchObject({ pr: prId, state: "open", changeHead: thrice!.head, moved: false });
    const after = await S.session(page, "GET", `/api/prs/${prId}`) as PR;
    expect(after.revisions?.length, "the update recorded a second revision on the same PR").toBe(2);
    expect(after.headSha).toBe(updated.review!.revision.id);

    await page.goto(`${S.url}/prs/${prId}`);
    await expect(reviewedChange(page)).toContainText(`Reviews change ${c.id} into main`);
    await expect(reviewedChange(page).locator(".warn")).toHaveCount(0);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("review page: a reviewed change lands through the queue from the merge control, and a refusal shows in place", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const page = w.alice;
    const ask = async (c: Change) => (await S.session(page, "POST", `${CH}/${c.id}/review`, { expectedHead: c.head }) as { pr: number }).pr;

    const duplicate = await save(w.a, await create(w.a, "Add the glossary"), [put("docs/glossary.md", "atlas: a book of maps\n")]);
    const duplicatePR = await ask(duplicate);
    await land(w.b, await save(w.b, await create(w.b, "Add the same glossary"), [put("docs/glossary.md", "atlas: a book of maps\n")]));
    await page.goto(`${S.url}/prs/${duplicatePR}`);
    await page.getByRole("button", { name: "Land…" }).click();
    const pop = page.getByRole("dialog", { name: "Land on main" });
    await expect(pop).toContainText("reported no blockers; Unbottle checks again when you land.");
    await pop.getByRole("button", { name: "Land on main" }).click();
    await expect(pop.getByRole("alert")).toHaveText("Not landed. main already has everything this change does. main was not changed.");
    expect((await w.a.call<Change>("GET", `${CH}/${duplicate.id}`)).state).toBe("open");
    expect((await S.session(page, "GET", `/api/prs/${duplicatePR}`) as PR).state).toBe("open");
    await page.keyboard.press("Escape");

    await reviewedChange(page).getByRole("button", { name: "Close review…" }).click();
    await page.getByRole("group", { name: "Close this review" }).getByRole("button", { name: "Close review" }).click();
    await expect(reviewedChange(page)).toContainText("This review is closed; the change stays open");
    await expect(page.locator(".review-bar").getByRole("button", { name: "Land…" })).toHaveCount(0);
    expect((await S.session(page, "GET", `/api/prs/${duplicatePR}`) as PR).state).toBe("closed");
    const closed = await w.a.call<Reviewed>("GET", `${CH}/${duplicate.id}`);
    expect(closed.state, "closing the review leaves the change open").toBe("open");
    expect(closed.review).toMatchObject({ pr: duplicatePR, state: "closed" });
    await reviewedChange(page).getByRole("link", { name: duplicate.id }).click();
    await expect(reviewOf(page)).toContainText(`Its review, pull request #${duplicatePR}, was closed.`);
    await page.getByRole("button", { name: "Request review" }).click();
    await expect(reviewOf(page)).toHaveText(`In review as pull request #${duplicatePR}.`);
    expect((await S.session(page, "GET", `/api/prs/${duplicatePR}`) as PR).state, "asking again reopens the same PR").toBe("open");

    let c = await save(w.a, await create(w.a, "Add the legend"), [put("docs/legend.md", "legend\n")]);
    const prId = await ask(c);
    await page.goto(`${S.url}/prs/${prId}`);
    await expect(reviewedChange(page)).toContainText(`Reviews change ${c.id} into main`);
    await page.getByRole("button", { name: "Land…" }).click();
    const landing = page.getByRole("dialog", { name: "Land on main" });
    await expect(landing).toContainText("reported no blockers; Unbottle checks again when you land.");
    const confirmedFor = (await S.session(page, "GET", `/api/prs/${prId}`) as PR).headSha;
    await expect(landing, "the confirmation binds to the revision on screen first").toContainText(`Lands ${confirmedFor.slice(0, 7)}, the revision shown`);
    c = await save(w.a, c, [put("docs/legend.md", "legend, revised\n")]);
    await ask(c);
    const newer = (await S.session(page, "GET", `/api/prs/${prId}`) as PR).headSha;
    await expect(page.getByText(`head ${newer.slice(0, 7)}`).first(), "the review page follows the new revision live").toBeVisible();
    await expect(landing.getByRole("status")).toContainText(`This confirmation is for ${confirmedFor.slice(0, 7)}; the review has moved to ${newer.slice(0, 7)}.`);
    await expect(landing.getByRole("button", { name: "Land on main" }), "an open confirmation never lands a revision it wasn't opened for").toBeDisabled();
    expect((await w.a.call<Change>("GET", `${CH}/${c.id}`)).state).toBe("open");
    await landing.getByRole("button", { name: `Continue with ${newer.slice(0, 7)}` }).click();
    await landing.getByRole("button", { name: "Land on main" }).click();
    await expect(reviewedChange(page)).toContainText(", landed as");
    await expect(page.locator(".review-bar .state-merged")).toHaveText("Merged");
    const landed = await w.a.call<Change>("GET", `${CH}/${c.id}`);
    expect(landed.state).toBe("landed");
    await expect(reviewedChange(page).getByRole("link", { name: landed.landedCommit!.slice(0, 7) })).toHaveAttribute("href", `/repos/atlas/history?rev=${landed.landedCommit}`);
    const pr = await S.session(page, "GET", `/api/prs/${prId}`) as PR;
    expect(pr).toMatchObject({ state: "merged", change: { id: c.id, state: "landed" } });
    const repo = await S.session(page, "GET", "/api/repos/atlas/refs") as { branches: { name: string; revision: { id: string } }[] };
    expect(repo.branches.find((b) => b.name === "main")?.revision.id, "main moved to the landed commit").toBe(landed.landedCommit);

    await page.reload();
    await expect(reviewedChange(page)).toContainText(`Reviews change ${c.id} into main (landed)`);
    await reviewedChange(page).getByRole("link", { name: c.id }).click();
    await expect(reviewOf(page)).toHaveText(/^Reviewed in pull request #\d+, merged when it landed\.$/);

    await w.a.call("POST", `${CH}/${duplicate.id}/abandon`);
    await page.goto(`${S.url}/prs/${duplicatePR}`);
    await expect(reviewedChange(page)).toContainText("This review is closed, and the change is now abandoned.");
    await expect(reviewedChange(page)).not.toContainText("asking for its review again");
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a protected target: the change shows its review not ready, then behind; verdicts and lands bind to the revision on screen", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const page = w.alice;
    await S.session(page, "POST", "/api/repos/atlas/protections", { pattern: "main", requiredApprovals: 1 });
    let c = await save(w.a, await create(w.a, "Shade the relief"), [put("docs/relief.md", "relief\n")]);
    const ask = async (head: string) => (await S.session(page, "POST", `${CH}/${c.id}/review`, { expectedHead: head }) as { pr: number }).pr;
    const prId = await ask(c.head);
    const pill = page.locator(".ch-head .ch-state");

    await page.goto(`${S.url}/repos/atlas/changes/${c.id}`);
    await expect(pill).toHaveText(/Review not ready to land$/);
    await expect(page.getByTestId("standing")).toContainText("its review doesn't yet have what main's protection rule asks for");
    c = await save(w.a, c, [put("docs/relief.md", "relief, shaded\n")]);
    await expect(pill).toHaveText(/Review is behind the change$/, { timeout: 12_000 });
    await expect(page.getByTestId("standing")).toContainText("so the review has to be updated before it can land");
    expect((await w.a.call<Change>("GET", `${CH}/${c.id}`)).status!.blockers).toEqual(["review_outdated"]);
    await page.getByRole("button", { name: "Update review" }).click();
    await expect(pill).toHaveText(/Review not ready to land$/);

    const bob = w.bob;
    await bob.goto(`${S.url}/prs/${prId}`);
    await expect(reviewedChange(bob)).toContainText(`Reviews change ${c.id} into main`);
    await bob.locator(".review-bar").getByRole("button", { name: "Review", exact: true }).click();
    const verdict = bob.getByRole("dialog", { name: "Finish your review" });
    await verdict.getByRole("radio", { name: /Approve/ }).check();
    await verdict.getByLabel("Review summary").fill("The relief reads well.");
    const draftedFor = (await S.session(page, "GET", `/api/prs/${prId}`) as PR).headSha;
    await expect(verdict, "the draft binds to the revision on screen first").toContainText(`Applies to ${draftedFor.slice(0, 7)}, the revision on screen.`);
    c = await save(w.a, c, [put("docs/relief.md", "relief, shaded live\n")]);
    const liveHead = (await S.session(page, "GET", `/api/prs/${await ask(c.head)}`) as PR).headSha;
    await expect(bob.getByText(`head ${liveHead.slice(0, 7)}`).first(), "the review page follows the new revision live").toBeVisible();
    await expect(verdict.getByRole("status")).toContainText(`This draft is for ${draftedFor.slice(0, 7)}; the review has moved to ${liveHead.slice(0, 7)}.`);
    await expect(verdict.getByRole("button", { name: "Submit review" }), "a draft never submits for a revision it wasn't written for").toBeDisabled();
    await expect(verdict.getByLabel("Review summary")).toHaveValue("The relief reads well.");
    await expect(verdict.getByRole("radio", { name: /Approve/ })).toBeChecked();
    expect(((await S.session(page, "GET", `/api/prs/${prId}/reviews`)) as { state: string }[]).filter((r) => r.state === "APPROVED")).toEqual([]);
    await verdict.getByRole("button", { name: `Continue with ${liveHead.slice(0, 7)}` }).click();
    await expect(verdict.getByRole("button", { name: "Submit review" })).toBeEnabled();
    await bob.route(`**/api/prs/${prId}/reviews`, async (route) => {
      if (route.request().method() !== "POST") return route.continue();
      c = await save(w.a, c, [put("docs/relief.md", "relief, shaded twice\n")]);
      await ask(c.head);
      await route.continue();
    });
    await verdict.getByRole("button", { name: "Submit review" }).click();
    await expect(verdict.getByRole("alert")).toContainText("Not submitted: the pull request moved to");
    await bob.unroute(`**/api/prs/${prId}/reviews`);
    const reviews = await S.session(page, "GET", `/api/prs/${prId}/reviews`) as { state: string }[];
    expect(reviews.filter((r) => r.state === "APPROVED"), "the refused verdict recorded nothing").toEqual([]);
    const moved = await S.session(page, "GET", `/api/prs/${prId}`) as PR;
    await expect(bob.getByText(`head ${moved.headSha.slice(0, 7)}`).first(), "the page now shows the newer revision").toBeVisible();
    await expect(verdict.getByRole("button", { name: "Submit review" })).toBeDisabled();
    await verdict.getByRole("button", { name: `Continue with ${moved.headSha.slice(0, 7)}` }).click();
    await verdict.getByRole("button", { name: "Submit review" }).click();
    await expect(verdict).toHaveCount(0);
    const approved = await S.session(page, "GET", `/api/prs/${prId}/reviews`) as { state: string; commitSha?: string }[];
    expect(approved.filter((r) => r.state === "APPROVED").map((r) => r.commitSha)).toEqual([moved.headSha]);

    await page.goto(`${S.url}/repos/atlas/changes/${c.id}`);
    await expect(pill).toHaveText(/No blockers reported$/);

    await page.goto(`${S.url}/prs/${prId}`);
    await page.locator(".review-bar").getByRole("button", { name: "Land…" }).click();
    const pop = page.getByRole("dialog", { name: "Land on main" });
    await expect(pop).toContainText("reported no blockers; Unbottle checks again when you land.");
    await page.route(`**/api/prs/${prId}/merge`, async (route) => {
      c = await save(w.a, c, [put("docs/relief.md", "relief, shaded thrice\n")]);
      await ask(c.head);
      await route.continue();
    });
    await pop.getByRole("button", { name: "Land on main" }).click();
    await expect(pop.getByRole("alert")).toContainText("A newer revision of the review was asked for meanwhile");
    await page.unroute(`**/api/prs/${prId}/merge`);
    expect((await w.a.call<Change>("GET", `${CH}/${c.id}`)).state, "nothing landed").toBe("open");
    await expect(pop.getByRole("list", { name: "Blocking the land" })).toContainText("approval");
    await expect(pop.getByRole("button", { name: "Land on main" })).toBeDisabled();
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("dialogs opened before the first diff arrives stay usable through successive moves, and a reopened verdict keeps its draft", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const page = w.alice;
    const bob = w.bob;
    let c = await save(w.a, await create(w.a, "Draw the scale bar"), [put("docs/scale.md", "1:1000\n")]);
    const ask = async () => (await S.session(page, "POST", `${CH}/${c.id}/review`, { expectedHead: c.head }) as { pr: number }).pr;
    const prId = await ask();
    const headOf = async () => (await S.session(page, "GET", `/api/prs/${prId}`) as PR).headSha;
    const move = async (content: string) => {
      c = await save(w.a, c, [put("docs/scale.md", content)]);
      await ask();
      return headOf();
    };
    const approvals = async () => ((await S.session(page, "GET", `/api/prs/${prId}/reviews`)) as { state: string; commitSha: string }[]).filter((r) => r.state === "APPROVED").map((r) => r.commitSha);
    const holdDiff = async (p: Page, head: string) => {
      let release = () => {};
      const held = new Promise<void>((resolve) => (release = resolve));
      await p.route((u) => u.pathname === `/api/prs/${prId}/diff` && u.searchParams.get("to") === head, async (route) => {
        await held;
        await route.continue().catch(() => {});
      });
      return release;
    };
    const s7 = (sha: string) => sha.slice(0, 7);

    const a = await headOf();
    const releaseA = await holdDiff(bob, a);
    await bob.goto(`${S.url}/prs/${prId}`);
    await expect(bob.getByRole("link", { name: "Draw the scale bar", exact: true }).first()).toHaveAttribute("href", `/repos/atlas/changes/${c.id}`);
    await bob.locator(".review-bar").getByRole("button", { name: "Review", exact: true }).click();
    const verdict = bob.getByRole("dialog", { name: "Finish your review" });
    const submit = verdict.getByRole("button", { name: "Submit review" });
    await expect(verdict).toContainText(`Submit is available once every changed line of ${s7(a)} is on screen.`);
    await expect(submit).toBeDisabled();
    await verdict.getByLabel("Review summary").fill("The scale reads right.");
    await verdict.getByRole("radio", { name: /Approve/ }).check();
    const b = await move("1:2000\n");
    await expect(bob.getByText(`head ${s7(b)}`).first()).toBeVisible();
    await expect(verdict.getByRole("status")).toContainText(`This draft is for ${s7(a)}; the review has moved to ${s7(b)}.`);
    await expect(submit).toBeDisabled();
    await verdict.getByRole("button", { name: `Continue with ${s7(b)}` }).click();
    await expect(verdict).toContainText(`Applies to ${s7(b)}, the revision on screen.`);
    await expect(submit).toBeEnabled();

    const c3 = await move("1:3000\n");
    await expect(verdict.getByRole("status")).toContainText(`This draft is for ${s7(b)}; the review has moved to ${s7(c3)}.`);
    const d = await move("1:4000\n");
    await expect(bob.getByText(`head ${s7(d)}`).first()).toBeVisible();
    await expect(verdict.getByRole("status")).toContainText(`This draft is for ${s7(b)}; the review has moved to ${s7(d)}.`);
    await expect(submit).toBeDisabled();
    expect(await approvals(), "nothing is submitted for a revision the draft wasn't confirmed for").toEqual([]);

    await bob.keyboard.press("Escape");
    await expect(verdict).toHaveCount(0);
    await bob.locator(".review-bar").getByRole("button", { name: "Review", exact: true }).click();
    await expect(verdict.getByLabel("Review summary"), "reopening keeps the draft").toHaveValue("The scale reads right.");
    await expect(verdict.getByRole("radio", { name: /Approve/ })).toBeChecked();
    await expect(verdict.getByRole("status")).toContainText(`This draft is for ${s7(b)}; the review has moved to ${s7(d)}.`);
    await verdict.getByRole("button", { name: `Continue with ${s7(d)}` }).click();
    await expect(verdict).toContainText(`Applies to ${s7(d)}, the revision on screen.`);
    await submit.click();
    await expect(verdict).toHaveCount(0);
    expect(await approvals()).toEqual([d]);
    releaseA();

    const releaseD = await holdDiff(page, d);
    await page.goto(`${S.url}/prs/${prId}`);
    await page.locator(".review-bar").getByRole("button", { name: "Land…" }).click();
    const landing = page.getByRole("dialog", { name: "Land on main" });
    const landButton = landing.getByRole("button", { name: "Land on main" });
    await expect(landing).toContainText(`Land is available once every changed line of ${s7(d)} is on screen.`);
    await expect(landButton).toBeDisabled();
    const e = await move("1:5000\n");
    await expect(page.getByText(`head ${s7(e)}`).first()).toBeVisible();
    await expect(landing.getByRole("status")).toContainText(`This confirmation is for ${s7(d)}; the review has moved to ${s7(e)}.`);
    await expect(landButton).toBeDisabled();
    expect((await w.a.call<Change>("GET", `${CH}/${c.id}`)).state, "nothing landed for an unconfirmed revision").toBe("open");
    await landing.getByRole("button", { name: `Continue with ${s7(e)}` }).click();
    await expect(landing).toContainText(`Lands ${s7(e)}, the revision shown`);
    await landButton.click();
    await expect(reviewedChange(page)).toContainText(", landed as");
    const landed = await w.a.call<Change>("GET", `${CH}/${c.id}`);
    expect(landed.state).toBe("landed");
    expect((await S.session(page, "GET", `/api/prs/${prId}`) as PR).state).toBe("merged");
    releaseD();
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a revision's actions wait until its diff rows are on screen, not just its manifest", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const page = w.alice;
    const bob = w.bob;
    let c = await save(w.a, await create(w.a, "Mark the north arrow"), [put("docs/north.md", "north: up\n")]);
    const ask = async () => (await S.session(page, "POST", `${CH}/${c.id}/review`, { expectedHead: c.head }) as { pr: number }).pr;
    const prId = await ask();
    const headOf = async () => (await S.session(page, "GET", `/api/prs/${prId}`) as PR).headSha;
    const approvals = async () => ((await S.session(page, "GET", `/api/prs/${prId}/reviews`)) as { state: string; commitSha: string }[]).filter((r) => r.state === "APPROVED").map((r) => r.commitSha);
    const s7 = (sha: string) => sha.slice(0, 7);
    const a = await headOf();

    await bob.goto(`${S.url}/prs/${prId}`);
    await bob.locator(".review-bar").getByRole("button", { name: "Review", exact: true }).click();
    const verdict = bob.getByRole("dialog", { name: "Finish your review" });
    await verdict.getByRole("radio", { name: /Approve/ }).check();
    await expect(verdict).toContainText(`Applies to ${s7(a)}, the revision on screen.`);
    await page.goto(`${S.url}/prs/${prId}`);
    await page.locator(".review-bar").getByRole("button", { name: "Land…" }).click();
    const landing = page.getByRole("dialog", { name: "Land on main" });
    await expect(landing).toContainText(`Lands ${s7(a)}, the revision shown`);

    let release = () => {};
    const held = new Promise<void>((resolve) => (release = resolve));
    const manifests: string[] = [];
    for (const p of [bob, page]) {
      await p.route((u) => u.pathname === `/api/prs/${prId}/walkthrough` && u.searchParams.get("to") !== a, async (route) => {
        await held;
        await route.continue().catch(() => {});
      });
      p.on("requestfinished", (r) => {
        const u = new URL(r.url());
        if (u.pathname === `/api/prs/${prId}/diff`) manifests.push(`${p === bob ? "bob" : "alice"}:${u.searchParams.get("to")}`);
      });
    }
    c = await save(w.a, c, [put("docs/north.md", "north: up, true north\n")]);
    await ask();
    const b = await headOf();
    for (const [p, who] of [[bob, "bob"], [page, "alice"]] as const) {
      await expect(p.getByText(`head ${s7(b)}`).first()).toBeVisible();
      await expect.poll(() => manifests.includes(`${who}:${b}`), { message: `${who} has B's manifest` }).toBe(true);
    }
    await bob.waitForTimeout(500);
    await expect(bob.getByText("true north"), "B's rows aren't on screen while its walkthrough is held").toHaveCount(0);
    await expect(verdict.getByRole("status")).toContainText(`the review has moved to ${s7(b)}`);
    await expect(verdict.getByRole("button", { name: `Loading ${s7(b)}…` })).toBeDisabled();
    await expect(verdict.getByRole("button", { name: "Submit review" })).toBeDisabled();
    await expect(landing.getByRole("button", { name: `Loading ${s7(b)}…` })).toBeDisabled();
    await expect(landing.getByRole("button", { name: "Land on main" })).toBeDisabled();
    expect(await approvals(), "no verdict while B's rows aren't shown").toEqual([]);
    expect((await w.a.call<Change>("GET", `${CH}/${c.id}`)).state, "nothing landed while B's rows aren't shown").toBe("open");

    release();
    await expect(bob.getByText("true north").first()).toBeVisible();
    await verdict.getByRole("button", { name: `Continue with ${s7(b)}` }).click();
    await verdict.getByRole("button", { name: "Submit review" }).click();
    await expect(verdict).toHaveCount(0);
    expect(await approvals()).toEqual([b]);
    await expect(page.getByText("true north").first()).toBeVisible();
    await landing.getByRole("button", { name: `Continue with ${s7(b)}` }).click();
    await landing.getByRole("button", { name: "Land on main" }).click();
    await expect(reviewedChange(page)).toContainText(", landed as");
    expect((await w.a.call<Change>("GET", `${CH}/${c.id}`)).state).toBe("landed");
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});
