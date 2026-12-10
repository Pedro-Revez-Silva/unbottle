import { useSyncExternalStore } from "react";
import { flushSync } from "react-dom";
import { getTheme, setTheme, subscribeTheme, type Theme } from "../lib/theme";
import { Icon } from "./Icons";

const THEMES = [
  { value: "dark", label: "Dark", icon: "moon" },
  { value: "light", label: "Light", icon: "sun" },
] as const;

export const useTheme = () => useSyncExternalStore(subscribeTheme, getTheme);

function switchTheme(next: Theme) {
  if (!document.startViewTransition || window.matchMedia("(prefers-reduced-motion: reduce)").matches) return setTheme(next);
  document.startViewTransition(() => flushSync(() => setTheme(next)));
}

export function ThemeButton() {
  const next: Theme = useTheme() === "dark" ? "light" : "dark";
  const action = `Switch to ${next} theme`;
  return (
    <button type="button" className="ghost small icon theme-toggle" aria-label={action} title={action} onClick={() => switchTheme(next)}>
      <Icon name={next === "light" ? "sun" : "moon"} />
    </button>
  );
}

export function ThemeHint() {
  const theme = useTheme();
  return (
    <button type="button" className="ghost small theme-hint" aria-label={`Dark · Light, showing ${theme}`} title="Switch theme" onClick={() => switchTheme(theme === "dark" ? "light" : "dark")}>
      <span className={theme === "dark" ? "on" : undefined}>Dark</span>
      <span aria-hidden>·</span>
      <span className={theme === "light" ? "on" : undefined}>Light</span>
    </button>
  );
}

export function ThemeSegmented() {
  const theme = useTheme();
  return (
    <div className="settings-theme">
      <span className="muted small">Appearance</span>
      <div className="segmented" role="group" aria-label="Appearance">
        {THEMES.map((t) => (
          <button key={t.value} type="button" aria-pressed={theme === t.value} onClick={() => setTheme(t.value)}>
            <Icon name={t.icon} size={13} />
            {t.label}
          </button>
        ))}
      </div>
    </div>
  );
}
