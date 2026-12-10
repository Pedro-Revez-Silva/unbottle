import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";

const css = readFileSync(resolve(import.meta.dir, "../src/tokens.css"), "utf8");

type Color = { r: number; g: number; b: number; a: number };

function block(selector: string) {
  const start = css.indexOf(`${selector} {`);
  if (start < 0) throw new Error(`tokens.css has no ${selector} block`);
  return new Map([...css.slice(start, css.indexOf("\n}", start)).matchAll(/(--[\w-]+)\s*:\s*([^;]+);/g)].map((m) => [m[1], m[2].trim()] as const));
}

const dark = block(":root");
const themes = { dark, light: new Map([...dark, ...block(':root[data-theme="light"]')]) };

function parse(value: string): Color {
  const hex = /^#([0-9a-f]{6})$/i.exec(value);
  if (hex) {
    const n = parseInt(hex[1], 16);
    return { r: n >> 16, g: (n >> 8) & 255, b: n & 255, a: 1 };
  }
  const rgba = /^rgba\(\s*(\d+),\s*(\d+),\s*(\d+),\s*([\d.]+)\s*\)$/.exec(value);
  if (!rgba) throw new Error(`Can't read the colour ${value}`);
  return { r: Number(rgba[1]), g: Number(rgba[2]), b: Number(rgba[3]), a: Number(rgba[4]) };
}

const over = (top: Color, under: Color): Color => {
  const mix = (a: number, b: number) => a * top.a + b * (1 - top.a);
  return { r: mix(top.r, under.r), g: mix(top.g, under.g), b: mix(top.b, under.b), a: 1 };
};

function luminance(c: Color) {
  const channel = (v: number) => {
    const s = v / 255;
    return s <= 0.04045 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
  };
  return 0.2126 * channel(c.r) + 0.7152 * channel(c.g) + 0.0722 * channel(c.b);
}

function ratio(text: Color, surface: Color) {
  const [hi, lo] = [luminance(text), luminance(surface)].sort((a, b) => b - a);
  return (hi + 0.05) / (lo + 0.05);
}

const TEXT = ["--fg", "--fg-2", "--muted", "--accent", "--editorial", "--add", "--del", "--move", "--warn"];
const SYNTAX = [...dark.keys()].filter((name) => name.startsWith("--syn-"));

for (const [theme, tokens] of Object.entries(themes)) {
  const color = (name: string) => {
    const value = tokens.get(name);
    if (!value) throw new Error(`tokens.css has no ${name}`);
    return parse(value);
  };
  const surface = (...layers: string[]) => layers.map(color).reduce((under, top) => over(top, under));
  const low = (names: string[], layers: string[], least: number) => {
    const under = surface(...layers);
    return names
      .map((name) => ({ name, on: layers.join(" + "), ratio: Math.round(ratio(over(color(name), under), under) * 100) / 100 }))
      .filter((pair) => pair.ratio < least);
  };

  test(`${theme}: text reads on the canvas and on cards`, () => {
    expect([...low(TEXT, ["--bg"], 4.5), ...low(TEXT, ["--surface-1"], 4.5)]).toEqual([]);
  });

  test(`${theme}: code reads on plain, added and deleted lines`, () => {
    expect(SYNTAX.length).toBeGreaterThan(5);
    expect([["--surface-1"], ["--surface-1", "--add-bg"], ["--surface-1", "--del-bg"]].flatMap((layers) => low(SYNTAX, layers, 4.5))).toEqual([]);
  });

  test(`${theme}: line numbers stand out from the card`, () => {
    expect(low(["--faint"], ["--surface-1"], 3)).toEqual([]);
  });
}

test("the ratio matches the WCAG reference values", () => {
  expect(ratio(parse("#000000"), parse("#ffffff"))).toBeCloseTo(21, 5);
  expect(ratio(parse("#777777"), parse("#ffffff"))).toBeCloseTo(4.48, 2);
  expect(over(parse("rgba(255, 255, 255, 0.5)"), parse("#000000"))).toEqual({ r: 127.5, g: 127.5, b: 127.5, a: 1 });
});

test("the two themes define the same colours", () => {
  const colours = [...dark].filter(([, value]) => /^(#|rgba)/.test(value)).map(([name]) => name);
  const light = block(':root[data-theme="light"]');
  expect(colours.filter((name) => !light.has(name))).toEqual(["--on-solid"]);
});
