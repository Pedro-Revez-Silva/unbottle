import { expect, test } from "bun:test";
import { readdirSync, readFileSync } from "node:fs";
import { resolve } from "node:path";

const src = resolve(import.meta.dir, "../src");
const sheets = readdirSync(src, { recursive: true, encoding: "utf8" })
  .filter((path) => path.endsWith(".css") && path !== "tokens.css")
  .sort();
const tokens = readFileSync(resolve(src, "tokens.css"), "utf8");
const literal = /#[0-9a-f]{3,8}\b|\b(?:rgb|hsl)a?\(/i;
const allowed = [
  { selector: ".media-html", value: "background: #fff" },
  { selector: ".video video, .chapter-editor video", value: "background: #000" },
];

const setByComponents = new Set(["--label"]);

function declarations(css: string) {
  const out: { selector: string; value: string }[] = [];
  for (const rule of css.replace(/\/\*[\s\S]*?\*\//g, "").matchAll(/([^{};]+)\{([^{}]*)\}/g)) {
    for (const value of rule[2].split(";")) out.push({ selector: rule[1].trim(), value: value.trim() });
  }
  return out;
}

function rawColors(css: string) {
  return declarations(css).filter(({ selector, value }) => literal.test(value) && !allowed.some((a) => a.selector === selector && a.value === value));
}

function unknownTokens(css: string) {
  const known = new Set([...(tokens + css).matchAll(/(--[\w-]+)\s*:/g)].map((m) => m[1]));
  return [...css.matchAll(/var\((--[\w-]+)\s*\)/g)].map((m) => m[1]).filter((name) => !known.has(name) && !setByComponents.has(name));
}

test("every stylesheet is checked", () => {
  expect(sheets).toEqual(expect.arrayContaining(["styles.css", "components/media.css", "components/WalkthroughEditor.css", "routes/repo.css", "routes/changes.css", "routes/lab.css"]));
});

for (const sheet of sheets) {
  test(`${sheet} takes every colour from tokens.css`, () => {
    const css = readFileSync(resolve(src, sheet), "utf8");
    expect(declarations(css).length).toBeGreaterThan(5);
    expect(rawColors(css)).toEqual([]);
  });

  test(`${sheet} uses only tokens that exist`, () => {
    expect(unknownTokens(readFileSync(resolve(src, sheet), "utf8"))).toEqual([]);
  });
}

test("a raw colour is caught in any notation, and an id selector is not one", () => {
  for (const value of ["#fff", "#0c0d10", "1px solid #30363dff", "rgb(0 0 0 / 0.2)", "rgba(1, 2, 3, 0.4)", "hsl(0 0% 0%)"]) {
    expect(rawColors(`.x { color: ${value}; }`)).toEqual([{ selector: ".x", value: `color: ${value}` }]);
    expect(rawColors(`@media (max-width: 9px) { .x { color: ${value} } }`)).toHaveLength(1);
  }
  expect(rawColors("#fade { color: var(--fg); }")).toEqual([]);
  expect(rawColors(".media-html { background: #fff; }")).toEqual([]);
  expect(rawColors(".other { background: #fff; }")).toHaveLength(1);
});
