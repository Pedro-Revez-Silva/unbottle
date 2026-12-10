export type Theme = "dark" | "light";

const KEY = "unbottle.theme";
const listeners = new Set<() => void>();
let current: Theme = "dark";

function stored(): Theme {
  try {
    return localStorage.getItem(KEY) === "light" ? "light" : "dark";
  } catch {
    return "dark";
  }
}

function show(theme: Theme) {
  if (typeof document !== "undefined") {
    if (theme === "light") document.documentElement.dataset.theme = "light";
    else delete document.documentElement.dataset.theme;
  }
  if (theme === current) return;
  current = theme;
  for (const notify of listeners) notify();
}

export function getTheme(): Theme {
  return current;
}

export function setTheme(theme: Theme) {
  show(theme);
  try {
    localStorage.setItem(KEY, theme);
  } catch {
    return;
  }
}

export function applyStoredTheme() {
  show(stored());
}

export function subscribeTheme(notify: () => void) {
  listeners.add(notify);
  return () => {
    listeners.delete(notify);
  };
}
