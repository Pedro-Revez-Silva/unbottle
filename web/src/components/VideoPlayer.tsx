import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef, useState, type CSSProperties, type ReactNode } from "react";
import { api, type Chapter, type Media } from "../lib/api";
import { clock, useEvent } from "../lib/util";
import type { Focus } from "./DiffView";
import { FollowButton, rove, type Variant } from "./follow";
import { Icon } from "./Icons";
import "./media.css";

export type VideoAt = { sec: number; chapter: number };

export function VideoPlayer({
  media,
  follow,
  onFocus,
  seekTo,
  variant = "panel",
  chapterLink,
  onTime,
  onFollowAlong,
  followId,
}: {
  media: Media;
  follow: boolean;
  onFocus: (f: Focus) => void;
  seekTo?: { sec: number; nonce: number } | null;
  variant?: Variant;
  chapterLink?: (chapter: number) => ReactNode;
  onTime?: (at: VideoAt) => void;
  onFollowAlong?: (at: { sec: number }) => void;
  followId?: string;
}) {
  const ref = useRef<HTMLVideoElement>(null);
  const strip = useRef<HTMLOListElement>(null);
  const [t, setT] = useState(seekTo?.sec ?? 0);
  const [loadedDur, setLoadedDur] = useState(0);
  const [ratio, setRatio] = useState<number | null>(null);
  const [failed, setFailed] = useState(false);
  const lastChapter = useRef(-1);
  const [playRequested, setPlayRequested] = useState(false);
  const chapters = media.chapters;
  const inline = variant === "inline";

  const active = chapters.reduce((acc, c, i) => (t + 0.05 >= c.startSec ? i : acc), -1);

  useEffect(() => {
    if (!follow || active < 0 || active === lastChapter.current) return;
    lastChapter.current = active;
    const c = chapters[active];
    onFocus({ sectionKey: c.sectionKey, filePath: c.filePath, line: c.line });
  }, [active, follow]);

  useEffect(() => {
    if (seekTo && ref.current) {
      setPlayRequested(true);
      ref.current.currentTime = seekTo.sec;
      ref.current.play().catch(() => {});
    }
  }, [seekTo]);

  const reportTime = useEvent((at: VideoAt) => onTime?.(at));
  useEffect(() => {
    reportTime({ sec: t, chapter: active });
  }, [t, active, reportTime]);

  useEffect(() => {
    const list = strip.current;
    const chip = list?.children[active] as HTMLElement | undefined;
    if (!list || !chip || list.scrollWidth <= list.clientWidth) return;
    const left = chip.offsetLeft - list.offsetLeft;
    if (left < list.scrollLeft || left + chip.offsetWidth > list.scrollLeft + list.clientWidth) list.scrollTo({ left: left - 16, behavior: "smooth" });
  }, [active]);

  const seek = (c: Chapter, i: number) => {
    if (!ref.current) return;
    setPlayRequested(true);
    ref.current.currentTime = c.startSec;
    lastChapter.current = i;
    onFocus({ sectionKey: c.sectionKey, filePath: c.filePath, line: c.line });
    ref.current.play().catch(() => {});
  };

  const dur = media.duration || loadedDur;

  return (
    <div className={`video video-${variant}`} style={ratio ? ({ "--ar": ratio } as CSSProperties) : undefined}>
      <div className="video-well">
        <video
          ref={ref}
          src={media.url}
          poster={media.posterUrl}
          controls
          preload={inline ? "none" : "metadata"}
          playsInline={variant !== "panel"}
          onPlay={(e) => {
            pauseOtherVideos(e.currentTarget);
            setPlayRequested(true);
          }}
          onTimeUpdate={(e) => setT(e.currentTarget.currentTime)}
          onLoadedMetadata={(e) => {
            const { duration, videoWidth, videoHeight } = e.currentTarget;
            setFailed(false);
            if (Number.isFinite(duration)) setLoadedDur(duration);
            if (videoWidth && videoHeight) setRatio(videoWidth / videoHeight);
          }}
          onError={() => setFailed(true)}
        >
          {playRequested && media.captionsUrl && <track kind="captions" src={media.captionsUrl} srcLang="en" label="Transcript" default />}
        </video>
      </div>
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
        <ol ref={strip} className="chapters" aria-label="Chapters" onKeyDown={variant === "stage" ? rove : undefined}>
          {chapters.map((c, i) => (
            <li key={i} className={i === active ? "active" : ""}>
              <button className="list-button" aria-current={i === active ? "true" : undefined} onClick={() => seek(c, i)}>
                <span className="muted chapter-time">{clock(c.startSec)}</span> <span className="chapter-title">{c.title}</span>
                {c.filePath && !inline && (
                  <span className="muted small chapter-code">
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
      {(onFollowAlong || (active >= 0 && chapterLink)) && (
        <div className="video-band">
          {active >= 0 && chapterLink?.(active)}
          {onFollowAlong && <FollowButton id={followId} onClick={() => onFollowAlong({ sec: ref.current?.currentTime ?? t })} />}
        </div>
      )}
      {!inline && media.transcript === "ready" && (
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
      {!inline && media.transcript === "processing" && <p className="muted small">Transcribing…</p>}
      {!inline && media.transcript === "failed" && <p className="warn small" title={media.transcriptError}>Transcription failed.</p>}
    </div>
  );
}

function pauseOtherVideos(playing: HTMLVideoElement) {
  for (const other of document.querySelectorAll("video")) if (other !== playing) other.pause();
}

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
      <button className="link small transcript-toggle" aria-expanded={open} onClick={() => setOpen(!open)}>
        <Icon name="chevron-right" size={13} />
        Transcript ({lines.length} lines)
      </button>
      {open && (
        <ol ref={list} className="transcript-lines" aria-label="Transcript">
          {lines.map((s, i) => (
            <li key={i} className={i === active ? "active" : ""}>
              <button className="list-button" aria-current={i === active ? "true" : undefined} onClick={() => onSeek(s.start)}>
                <span className="muted chapter-time">{clock(s.start)}</span> {s.text}
              </button>
            </li>
          ))}
        </ol>
      )}
    </div>
  );
}
