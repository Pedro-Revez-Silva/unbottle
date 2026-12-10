import { afterAll, beforeEach, expect, test } from "bun:test";
import { applyStoredTheme, getTheme, setTheme, subscribeTheme } from "../src/lib/theme";

const real = { localStorage: globalThis.localStorage, document: globalThis.document };
const saved = new Map<string, string>();
const dataset: Record<string, string> = {};
let blocked = false;

function guard() {
  if (blocked) throw new DOMException("denied", "SecurityError");
}

const storage = {
  getItem: (key: string) => (guard(), saved.get(key) ?? null),
  setItem: (key: string, value: string) => (guard(), void saved.set(key, value)),
};

function install(values: object) {
  for (const [key, value] of Object.entries(values)) Object.defineProperty(globalThis, key, { value, configurable: true, writable: true });
}

beforeEach(() => {
  install({ localStorage: storage, document: { documentElement: { dataset } } });
  blocked = false;
  saved.clear();
  applyStoredTheme();
});

afterAll(() => install(real));

test("the theme is dark until one is chosen", () => {
  expect(getTheme()).toBe("dark");
  expect(dataset.theme).toBeUndefined();
});

test("an unrecognised stored theme is dark", () => {
  saved.set("unbottle.theme", "sepia");
  applyStoredTheme();
  expect(getTheme()).toBe("dark");
  expect(dataset.theme).toBeUndefined();
});

test("toggling marks the document and returns to dark without the mark", () => {
  setTheme("light");
  expect(getTheme()).toBe("light");
  expect(dataset.theme).toBe("light");
  setTheme("dark");
  expect(getTheme()).toBe("dark");
  expect(dataset.theme).toBeUndefined();
});

test("the choice is stored and applied on the next start", () => {
  setTheme("light");
  expect(saved.get("unbottle.theme")).toBe("light");
  delete dataset.theme;
  applyStoredTheme();
  expect(dataset.theme).toBe("light");
  setTheme("dark");
  expect(saved.get("unbottle.theme")).toBe("dark");
});

test("listeners hear each change once and stop after unsubscribing", () => {
  const heard: string[] = [];
  const stop = subscribeTheme(() => heard.push(getTheme()));
  setTheme("light");
  setTheme("light");
  setTheme("dark");
  stop();
  setTheme("light");
  expect(heard).toEqual(["light", "dark"]);
});

test("a theme chosen while storage is blocked still applies", () => {
  blocked = true;
  setTheme("light");
  expect(getTheme()).toBe("light");
  expect(dataset.theme).toBe("light");
  applyStoredTheme();
  expect(getTheme()).toBe("dark");
});

test("applying or setting the theme without a document does not throw", () => {
  install({ document: undefined });
  expect(() => applyStoredTheme()).not.toThrow();
  expect(() => setTheme("light")).not.toThrow();
  expect(getTheme()).toBe("light");
  expect(() => setTheme("dark")).not.toThrow();
  expect(getTheme()).toBe("dark");
});
