import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { api, type Chapter, type Media } from "../lib/api";
import { clock } from "../lib/util";
import type { Focus } from "./DiffView";
import "./media.css";

// Plays a walkthrough video and keeps the diff in step: when playback enters a chapter the
// linked code scrolls into view, and clicking a chapter seeks the video.
export function VideoPlayer({
  media,
  follow,
  onFocus,
  seekTo,
  preload = "metadata",
  transcript = true,
  chapterLink,
}: {
  media: Media;
  follow: boolean;
  onFocus: (f: Focus) => void;
  seekTo?: { sec: number; nonce: number } | null;
  preload?: "metadata" | "none";
  transcript?: boolean;
  chapterLink?: (chapter: number) => ReactNode;
}) {
  const ref = useRef<HTMLVideoElement>(null);
  const [t, setT] = useState(0);
  // The server's duration is filled in after processing; the file's own metadata covers the gap.
  const [loadedDur, setLoadedDur] = useState(0);
  const [failed, setFailed] = useState(false);
  const lastChapter = useRef(-1);
  const captionsUntilPlayed = preload === "none";
  const captionsShown = useRef(!captionsUntilPlayed);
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

  const dur = media.duration || loadedDur;

  return (
    <div className="video">
      <video
        ref={ref}
        src={media.url}
        poster={media.posterUrl}
        controls
        preload={preload}
        onPlay={(e) => {
          pauseOtherVideos(e.currentTarget);
          if (!captionsShown.current) showCaptions(e.currentTarget);
          captionsShown.current = true;
        }}
        onTimeUpdate={(e) => setT(e.currentTarget.currentTime)}
        onLoadedMetadata={(e) => {
          setFailed(false);
          if (Number.isFinite(e.currentTarget.duration)) setLoadedDur(e.currentTarget.duration);
        }}
        onError={() => setFailed(true)}
      >
        {media.captionsUrl && <track kind="captions" src={media.captionsUrl} srcLang="en" label="Transcript" default={!captionsUntilPlayed} />}
      </video>
      {failed && (
        <div className="media-problem" role="alert">
          <span className="warn small">Couldn't load this video.</span>
          <button
            className="link"
            onClick={() => {
              setFailed(false);
              ref.current?.load();
            }}
          >
            Try again
          </button>
        </div>
      )}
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
                aria-label={`Play from ${clock(c.startSec)}: ${c.title}`}
                tabIndex={-1}
                onClick={() => seek(c, i)}
              />
            );
          })}
        </div>
      )}
      {chapters.length > 0 && (
        <ol className="chapters" aria-label="Chapters">
          {chapters.map((c, i) => (
            <li key={i} className={i === active ? "active" : ""}>
              <button className="list-button" aria-current={i === active ? "true" : undefined} onClick={() => seek(c, i)}>
                <span className="muted">{clock(c.startSec)}</span> {c.title}
                {c.filePath && (
                  <span className="muted small">
                    {" "}
                    · {c.filePath.split("/").pop()}
                    {c.line ? `:${c.line}` : ""}
                  </span>
                )}
              </button>
            </li>
          ))}
        </ol>
      )}
      {active >= 0 && chapterLink?.(active)}
      {transcript && media.transcript === "ready" && (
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
      {transcript && media.transcript === "processing" && <p className="muted small">Transcribing…</p>}
      {transcript && media.transcript === "failed" && <p className="warn small" title={media.transcriptError}>Transcription failed.</p>}
    </div>
  );
}

function pauseOtherVideos(playing: HTMLVideoElement) {
  for (const other of document.querySelectorAll("video")) if (other !== playing) other.pause();
}

function showCaptions(video: HTMLVideoElement) {
  for (const track of video.textTracks) if (track.kind === "captions" && track.mode === "disabled") track.mode = "showing";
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

  if (segs.isError)
    return (
      <div className="media-problem" role="alert">
        <span className="warn small">Couldn't load the transcript.</span>
        <button className="link" onClick={() => segs.refetch()}>
          Try again
        </button>
      </div>
    );
  if (!lines.length) return null;
  return (
    <div className="transcript">
      <button className="link small" aria-expanded={open} onClick={() => setOpen(!open)}>
        {open ? "▾" : "▸"} Transcript ({lines.length} lines)
      </button>
      {open && (
        <ol ref={list} className="transcript-lines" aria-label="Transcript">
          {lines.map((s, i) => (
            <li key={i} className={i === active ? "active" : ""}>
              <button className="list-button" aria-current={i === active ? "true" : undefined} onClick={() => onSeek(s.start)}>
                <span className="muted">{clock(s.start)}</span> {s.text}
              </button>
            </li>
          ))}
        </ol>
      )}
    </div>
  );
}
