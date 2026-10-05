import { useEffect, useRef, useState } from "react";
import type { Chapter, Media } from "../lib/api";
import { clock } from "../lib/util";
import type { Focus } from "./DiffView";

// Plays a walkthrough video and keeps the diff in step: when playback enters a chapter the
// linked code scrolls into view, and clicking a chapter seeks the video.
export function VideoPlayer({
  media,
  follow,
  onFocus,
  seekTo,
}: {
  media: Media;
  follow: boolean;
  onFocus: (f: Focus) => void;
  seekTo?: { sec: number; nonce: number } | null;
}) {
  const ref = useRef<HTMLVideoElement>(null);
  const [t, setT] = useState(0);
  const lastChapter = useRef(-1);
  const chapters = media.chapters;

  const active = chapters.reduce((acc, c, i) => (t + 0.05 >= c.startSec ? i : acc), -1);

  useEffect(() => {
    if (!follow || active < 0 || active === lastChapter.current) return;
    lastChapter.current = active;
    const c = chapters[active];
    onFocus({ sectionKey: c.sectionKey, filePath: c.filePath, line: c.line });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active, follow]);

  useEffect(() => {
    if (seekTo && ref.current) {
      ref.current.currentTime = seekTo.sec;
      ref.current.play().catch(() => {});
    }
  }, [seekTo]);

  const seek = (c: Chapter, i: number) => {
    if (!ref.current) return;
    ref.current.currentTime = c.startSec;
    lastChapter.current = i;
    onFocus({ sectionKey: c.sectionKey, filePath: c.filePath, line: c.line });
    ref.current.play().catch(() => {});
  };

  const dur = media.duration || ref.current?.duration || 0;

  return (
    <div className="video">
      <video ref={ref} src={media.url} poster={media.posterUrl} controls preload="metadata" onTimeUpdate={(e) => setT(e.currentTarget.currentTime)} />
      {dur > 0 && chapters.length > 0 && (
        <div className="chapter-bar">
          {chapters.map((c, i) => {
            const end = chapters[i + 1]?.startSec ?? dur;
            return (
              <button
                key={i}
                className={`chapter-seg ${i === active ? "active" : ""}`}
                style={{ left: `${(c.startSec / dur) * 100}%`, width: `${((end - c.startSec) / dur) * 100}%` }}
                title={`${clock(c.startSec)} ${c.title}`}
                onClick={() => seek(c, i)}
              />
            );
          })}
        </div>
      )}
      {chapters.length > 0 && (
        <ol className="chapters">
          {chapters.map((c, i) => (
            <li key={i} className={i === active ? "active" : ""} onClick={() => seek(c, i)}>
              <span className="muted">{clock(c.startSec)}</span> {c.title}
              {c.filePath && (
                <span className="muted small">
                  {" "}
                  · {c.filePath.split("/").pop()}
                  {c.line ? `:${c.line}` : ""}
                </span>
              )}
            </li>
          ))}
        </ol>
      )}
    </div>
  );
}
