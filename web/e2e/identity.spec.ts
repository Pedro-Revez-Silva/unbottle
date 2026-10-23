import { test, expect } from "./fixtures";

// Every open tab follows the browser's identity: when another account signs in or the
// session ends in one tab, the others drop what they showed for the previous identity.
test("other tabs follow an account change and a sign-out", async ({ app, page, context }) => {
  await app.signIn(page, "author");
  const other = await context.newPage();
  await other.goto(app.url);
  await expect(other.locator(".home-side")).toContainText("Signed in as @author");

  // A different account signs in from the second tab (replacing the browser's session).
  expect((await fetch(`${app.github}/_fake/login?as=reviewer`, { method: "POST" })).ok).toBe(true);
  await other.goto(`${app.url}/auth/login`);
  await expect(other.locator(".home-side")).toContainText("Signed in as @reviewer");
  // The first tab, untouched, no longer shows @author's view.
  await expect(page.locator(".home-side")).toContainText("Signed in as @reviewer");

  // Signing out in the second tab returns the first to sign-in.
  await other.getByTitle("reviewer", { exact: true }).click();
  await other.getByRole("button", { name: "Sign out", exact: true }).click();
  await expect(page.getByRole("link", { name: "Sign in with GitHub" })).toBeVisible();
  expect((await page.request.get(`${app.url}/api/me`)).status()).toBe(401);
});
