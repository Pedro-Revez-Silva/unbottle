import { useRef, useState, type CSSProperties } from "react";
import type { Media } from "../lib/api";
import "./media.css";

export function CompareSlider({ media, loading }: { media: Media; loading?: "lazy" }) {
  const [pos, setPos] = useState(50);
  const [broken, setBroken] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [natural, setNatural] = useState<{ width: number; height: number } | null>(null);
  const box = useRef<HTMLDivElement>(null);
  const dragging = useRef(false);

  const move = (clientX: number) => {
    const r = box.current?.getBoundingClientRect();
    if (!r || r.width === 0) return;
    setPos(Math.min(100, Math.max(0, ((clientX - r.left) / r.width) * 100)));
  };

  if (broken)
    return (
      <div className="media-problem" role="alert">
        <span className="warn small">Couldn't load the images for this comparison.</span>
        <button
          className="link"
          onClick={() => {
            setBroken(false);
            setAttempt((a) => a + 1);
          }}
        >
          Try again
        </button>
      </div>
    );

  const shown = Math.round(pos);
  const size = natural && ({ "--ar": natural.width / natural.height, "--nw": natural.width } as CSSProperties);
  return (
    <div className="compare" style={size ?? undefined}>
      <div
        ref={box}
        className="compare-box"
        onPointerDown={(e) => {
          dragging.current = true;
          e.currentTarget.setPointerCapture(e.pointerId);
          move(e.clientX);
        }}
        onPointerMove={(e) => dragging.current && move(e.clientX)}
        onPointerUp={() => (dragging.current = false)}
        onPointerCancel={() => (dragging.current = false)}
      >
        <img
          key={`b${attempt}`}
          loading={loading}
          src={media.beforeUrl}
          alt={`${media.title} (before)`}
          draggable={false}
          onLoad={(e) => {
            const { naturalWidth: width, naturalHeight: height } = e.currentTarget;
            if (width && height) setNatural({ width, height });
          }}
          onError={() => setBroken(true)}
        />
        <img
          key={`a${attempt}`}
          loading={loading}
          className="compare-after"
          src={media.url}
          alt={`${media.title} (after)`}
          draggable={false}
          style={{ clipPath: `inset(0 0 0 ${pos}%)` }}
          onError={() => setBroken(true)}
        />
        <div
          className="compare-handle"
          style={{ left: `${pos}%` }}
          role="slider"
          tabIndex={0}
          aria-label="Before / after position"
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={shown}
          aria-valuetext={`${shown}% before, ${100 - shown}% after`}
          onKeyDown={(e) => {
            const step = e.shiftKey ? 10 : 2;
            if (e.key === "ArrowLeft" || e.key === "ArrowDown") setPos((p) => Math.max(0, p - step));
            else if (e.key === "ArrowRight" || e.key === "ArrowUp") setPos((p) => Math.min(100, p + step));
            else if (e.key === "PageDown") setPos((p) => Math.max(0, p - 10));
            else if (e.key === "PageUp") setPos((p) => Math.min(100, p + 10));
            else if (e.key === "Home") setPos(0);
            else if (e.key === "End") setPos(100);
            else return;
            e.preventDefault();
            e.stopPropagation();
          }}
        />
        <span className="compare-label left">Before</span>
        <span className="compare-label right">After</span>
      </div>
    </div>
  );
}
