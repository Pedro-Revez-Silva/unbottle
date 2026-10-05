import { useRef, useState } from "react";
import type { Media } from "../lib/api";

// Before/after comparison: the "after" image sits on top, clipped to the slider position,
// so dragging (or the arrow keys) reveals one over the other.
export function CompareSlider({ media }: { media: Media }) {
  const [pos, setPos] = useState(50);
  const box = useRef<HTMLDivElement>(null);
  const dragging = useRef(false);

  const move = (clientX: number) => {
    const r = box.current?.getBoundingClientRect();
    if (!r || r.width === 0) return;
    setPos(Math.min(100, Math.max(0, ((clientX - r.left) / r.width) * 100)));
  };

  return (
    <div className="compare">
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
        <img src={media.beforeUrl} alt={`${media.title} (before)`} draggable={false} />
        <img className="compare-after" src={media.url} alt={`${media.title} (after)`} draggable={false} style={{ clipPath: `inset(0 0 0 ${pos}%)` }} />
        <div
          className="compare-handle"
          style={{ left: `${pos}%` }}
          role="slider"
          tabIndex={0}
          aria-label="Before / after position"
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={Math.round(pos)}
          onKeyDown={(e) => {
            const step = e.shiftKey ? 10 : 2;
            if (e.key === "ArrowLeft") setPos((p) => Math.max(0, p - step));
            else if (e.key === "ArrowRight") setPos((p) => Math.min(100, p + step));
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
