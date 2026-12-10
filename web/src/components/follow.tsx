import type { KeyboardEvent } from "react";
import { Icon } from "./Icons";

export type Variant = "inline" | "panel" | "stage";

export function FollowButton({ id, label = "Follow along in split view", onClick }: { id?: string; label?: string; onClick: () => void }) {
  return (
    <button className="small accent-btn follow-cta" data-follow={id} onClick={onClick}>
      <Icon name="columns-2" size={14} />
      {label}
    </button>
  );
}

export function StagedNote({ onExit }: { onExit: () => void }) {
  return (
    <div className="staged-note">
      <Icon name="columns-2" size={16} />
      <span>Playing in follow-along</span>
      <button className="small" onClick={onExit}>
        Exit follow-along
      </button>
    </div>
  );
}

const ROVE: Record<string, (i: number, count: number) => number> = {
  ArrowDown: (i, count) => Math.min(count - 1, i + 1),
  ArrowRight: (i, count) => Math.min(count - 1, i + 1),
  ArrowUp: (i) => Math.max(0, i - 1),
  ArrowLeft: (i) => Math.max(0, i - 1),
  Home: () => 0,
  End: (_, count) => count - 1,
};

export function rove(e: KeyboardEvent<HTMLElement>) {
  const move = ROVE[e.key];
  if (!move || e.metaKey || e.ctrlKey || e.altKey) return;
  const buttons = [...e.currentTarget.querySelectorAll<HTMLButtonElement>("button")];
  const at = buttons.indexOf(document.activeElement as HTMLButtonElement);
  if (at < 0) return;
  e.preventDefault();
  const to = move(at, buttons.length);
  if (to === at) return;
  buttons[to].focus();
  buttons[to].click();
}

export function focusFollowButton(id: string) {
  const from = document.activeElement;
  let frames = 0;
  const look = () => {
    const now = document.activeElement;
    if (now && now !== document.body && now !== from) return;
    const button = [...document.querySelectorAll<HTMLElement>("[data-follow]")].find((el) => el.dataset.follow === id && el.getClientRects().length > 0);
    if (button) {
      button.focus({ preventScroll: true });
      button.scrollIntoView({ block: "nearest" });
    } else if (++frames < 90) requestAnimationFrame(look);
    else document.getElementById("overview-title")?.focus({ preventScroll: true });
  };
  requestAnimationFrame(look);
}
