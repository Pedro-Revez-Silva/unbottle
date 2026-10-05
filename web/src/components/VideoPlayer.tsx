import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { api, type Chapter, type Media } from "../lib/api";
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
      <video ref={ref} src={media.url} poster={media.posterUrl} controls preload="metadata" onTimeUpdate={(e) => setT(e.currentTarget.currentTime)}>
        {media.captionsUrl && <track kind="captions" src={media.captionsUrl} srcLang="en" label="Transcript" default />}
      </video>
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
      {media.transcript === "ready" && (
        <Transcript
          mediaId={media.id}
          t={t}
          onSeek={(sec) => {
            if (!ref.current) return;
            ref.current.currentTime = sec;
            ref.current.play().catch(() => {});
          }}
        />
      )}
      {media.transcript === "processing" && <p className="muted small">Transcribing…</p>}
      {media.transcript === "failed" && <p className="warn small" title={media.transcriptError}>Transcription failed.</p>}
    </div>
  );
}

// Transcript lines follow playback; clicking one seeks the video there.
function Transcript({ mediaId, t, onSeek }: { mediaId: number; t: number; onSeek: (sec: number) => void }) {
  const segs = useQuery({ queryKey: ["transcript", mediaId], queryFn: () => api.transcript(mediaId), staleTime: Infinity });
  const [open, setOpen] = useState(true);
  const list = useRef<HTMLOListElement>(null);
  const lines = segs.data ?? [];
  const active = lines.reduce((acc, s, i) => (t + 0.05 >= s.start ? i : acc), -1);

  useEffect(() => {
    const el = list.current?.children[active] as HTMLElement | undefined;
    const box = list.current;
    if (!el || !box) return;
    if (el.offsetTop < box.scrollTop || el.offsetTop + el.offsetHeight > box.scrollTop + box.clientHeight) {
      box.scrollTo({ top: el.offsetTop - box.clientHeight / 3, behavior: "smooth" });
    }
  }, [active]);

  if (!lines.length) return null;
  return (
    <div className="transcript">
      <button className="link small" onClick={() => setOpen(!open)}>
        {open ? "▾" : "▸"} Transcript ({lines.length} lines)
      </button>
      {open && (
        <ol ref={list} className="transcript-lines">
          {lines.map((s, i) => (
            <li key={i} className={i === active ? "active" : ""} onClick={() => onSeek(s.start)}>
              <span className="muted">{clock(s.start)}</span> {s.text}
            </li>
          ))}
        </ol>
      )}
    </div>
  );
}
