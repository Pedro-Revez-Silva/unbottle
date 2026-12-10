import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { ApiError, api, owns, type Comment, type DiffManifest, type Line, type Media, type PR, type Proposal, type Review, type Range, type Section, type Walkthrough } from "../lib/api";
import { useHunkLines } from "../lib/hunks";
import type { ContentProblem } from "../lib/revisionBinding";
import { ago, disambiguatePaths, sectionLabel, short, useAtLeastWide, useKey, useMediaQuery, useStoredChoice, useStoredFlag, useTitle } from "../lib/util";
import { markdown } from "../lib/markdown";
import { AppBar } from "../components/AppBar";
import { Icon, type IconName } from "../components/Icons";
import { RecoveryPage } from "../components/NotFound";
import { CommentView, Composer, DiffView, type DiffViewHandle, type Focus, type LayoutChoice } from "../components/DiffView";
import { anchorOf, earlierNote, whereabouts, type Anchor, type Whereabouts } from "../lib/placement";
import { ThreadLinkContext, createThreadLink, useDiffReveal, useThreadLink, useThreadLinked } from "../lib/threadLink";
import { MediaPanel } from "../components/MediaPanel";
import { WalkthroughEditor, draftFrom, type DraftSection } from "../components/WalkthroughEditor";
import { ReviewBar } from "../components/ReviewBar";
import { ReviewedHead } from "../components/ReviewedChange";
import { StackBar } from "../components/StackBar";
import { CommentProvider, useCommentActions, useCommentCtx } from "../lib/comments";
import { LabelChip, MetaPanel } from "../components/MetaPanel";
import { GitHubNotice, PRSyncIndicator, SyncBadge } from "../components/SyncStatus";
import { OverviewCard, useDescriptionDraft } from "../components/OverviewCard";
import { OverviewEvidence, type EvidenceCheck } from "../components/OverviewEvidence";
import { SectionEvidence } from "../components/SectionEvidence";
import { FollowStage } from "../components/FollowStage";
import { DIFF_LAYOUT_KEY, DIFF_LAYOUTS, SPLIT_MIN_W } from "../lib/splitDiff";
import { focusFollowButton } from "../components/follow";
import { canFollow, followKey, placedInSections, type FollowAlong, type FollowAt } from "../lib/evidence";

export function PRPage({ id, since }: { id: number; since?: string }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const pr = useQuery({ queryKey: ["pr", id], queryFn: () => api.pr(id) });
  const head = pr.data?.headSha;
  const from = since ?? pr.data?.mergeBase;
  const range: Range = useMemo(() => ({ since, from, to: head }), [since, from, head]);
  const rangeKey = from ?? "full";
  const manifest = useQuery({ queryKey: ["diff", id, head, rangeKey], queryFn: () => api.diff(id, range), enabled: !!head, staleTime: Infinity });
  const wt = useQuery({ queryKey: ["walkthrough", id, head, rangeKey], queryFn: () => api.walkthrough(id, range), enabled: !!head });
  const comments = useQuery({ queryKey: ["comments", id], queryFn: () => api.comments(id) });
  const placementRetries = useRef({ id, count: 0 });
  const unplaced = (comments.data ?? []).some(
    (c) => (c.placement && (c.placement.reason === "not_placed" || c.placement.revision !== head)) || (!c.placement && !c.parentId && !!c.filePath && !!c.line && !!c.commitSha && c.commitSha !== head),
  );
  const refetchComments = comments.refetch;
  useEffect(() => {
    if (placementRetries.current.id !== id) placementRetries.current = { id, count: 0 };
    if (!unplaced || placementRetries.current.count >= PLACEMENT_RETRIES) return;
    const t = setTimeout(() => {
      placementRetries.current.count += 1;
      void refetchComments();
    }, PLACEMENT_RETRY_MS);
    return () => clearTimeout(t);
  }, [unplaced, comments.dataUpdatedAt, id, refetchComments]);
  const media = useQuery({ queryKey: ["media", id], queryFn: () => api.media(id) });
  const mediaItems = media.data?.media;
  const hasPlacedEvidence = !!mediaItems?.some((m) => m.placement || m.sectionPlacement?.sectionId);
  const evidenceRead = !hasPlacedEvidence || !head || media.data?.checkedHead === head;
  const evidenceShown = useRef(false);
  if (hasPlacedEvidence && evidenceRead) evidenceShown.current = true;
  const evidenceRetriedAt = useRef<string | undefined>(undefined);
  const refetchMedia = media.refetch;
  useEffect(() => {
    if (evidenceRead || media.isFetching || evidenceRetriedAt.current === head) return;
    evidenceRetriedAt.current = head;
    void refetchMedia();
  }, [evidenceRead, media.isFetching, head, refetchMedia]);
  const evidenceCheck: EvidenceCheck = evidenceRead ? "current" : media.isFetching || evidenceRetriedAt.current !== head ? (evidenceShown.current ? "checking" : "confirming") : "failed";
  const status = useQuery({ queryKey: ["status", id], queryFn: () => api.status(id), enabled: !!head });
  const proposals = useQuery({ queryKey: ["proposals", id], queryFn: () => api.proposals(id) });
  const diffKey = `${head}:${rangeKey}`;
  const { lines, request, failed: failedLines, absent: absentLines, retry: retryLines } = useHunkLines(id, range, diffKey);
  const [threadLink] = useState(createThreadLink);
  useEffect(() => {
    threadLink.hover(null);
    threadLink.activate(null, "panel");
  }, [threadLink, diffKey]);
  const [visibleHunks, setVisibleHunks] = useState<{ key: string | undefined; ids: string[] }>({ key: undefined, ids: [] });
  const handleVisibleHunks = useCallback((key: string | undefined, ids: string[]) => {
    setVisibleHunks((prev) => (prev.key === key && prev.ids.length === ids.length && prev.ids.every((v, i) => v === ids[i]) ? prev : { key, ids }));
  }, []);
  const [linesWanted, setLinesWanted] = useState(false);
  useEffect(() => {
    if (!linesWanted || !manifest.data) return;
    if (visibleHunks.key === diffKey && visibleHunks.ids.length) request(visibleHunks.ids);
  }, [linesWanted, manifest.data, visibleHunks, diffKey, request]);

  const [focus, setFocus] = useState<Focus | null>(null);
  const [activeSection, setActiveSection] = useState<string>("");
  const [activeFile, setActiveFile] = useState<string | undefined>();
  const [editing, setEditing] = useState<DraftSection[] | null>(null);
  const [previewId, setPreviewId] = useState<number | null>(null);
  const [editingFrom, setEditingFrom] = useState<number | null>(null);
  const [tabChoice, setTab] = useState<SideTab | null>(null);
  const overviewRef = useRef<HTMLElement>(null);
  const description = useDescriptionDraft(id);
  const [readingOverview, setReadingOverview] = useState(true);
  const [codeOnScreen, setCodeOnScreen] = useState(false);
  const [linkingCode, setLinkingCode] = useState(false);
  const [outlineFilter, setOutlineFilter] = useState("");
  const [pendingViewed, setPendingViewed] = useState<Map<string, { seq: number; v: boolean }>>(() => new Map());
  const [viewedError, setViewedError] = useState<string | null>(null);
  const viewedQueue = useRef<Promise<unknown>>(Promise.resolve());
  const viewedSeq = useRef(0);
  const diffRef = useRef<DiffViewHandle>(null);
  const [stage, setStage] = useState<Stage | null>(null);
  const staged = stage ? mediaItems?.find((m) => m.id === stage.media.id && canFollow(m)) : undefined;
  const following = !!staged;
  const docks = useMediaQuery(DOCKS) && !following;
  const narrow = !docks;
  const railDrawer = useMediaQuery("(max-width: 860px), (max-height: 560px)") || following;
  const phone = useMediaQuery("(max-width: 860px) and (min-height: 561px)");
  const [diffLayout, storeDiffLayout] = useStoredChoice(DIFF_LAYOUT_KEY, DIFF_LAYOUTS, "unified");
  const [layoutMoves, setLayoutMoves] = useState(false);
  const [paneWide, watchPane] = useAtLeastWide(SPLIT_MIN_W);
  const layoutFits = paneWide && !phone && !following;
  const layout: LayoutChoice = {
    choice: diffLayout,
    fits: layoutFits,
    split: layoutFits && diffLayout === "split",
    choose: (next) => {
      setLayoutMoves(true);
      storeDiffLayout(next);
    },
  };
  const [pinned, setPinned] = useStoredFlag("unbottle.inspector.pinned", false);
  const [sideOpen, setSideOpen] = useState(() => pinned && window.matchMedia(DOCKS).matches);
  const [rail, setRail] = useStoredFlag("unbottle.rail", true);
  const [outlineShown, setOutlineOpen] = useState(false);
  const outlineOpen = railDrawer && outlineShown;
  const unsent = useMemo(() => new Map<string, string>(), [me.data?.userId, me.data?.tenant?.slug]);
  const clearDescriptionDraft = description.setDraft;
  const accessLost = pr.error instanceof ApiError && (pr.error.status === 403 || pr.error.status === 404);
  useEffect(() => {
    if (!accessLost) return;
    unsent.clear();
    clearDescriptionDraft(null);
  }, [accessLost, unsent, clearDescriptionDraft]);
  const outlineRef = useRef<HTMLElement>(null);
  const sideRef = useRef<HTMLElement>(null);
  const mainRef = useRef<HTMLElement>(null);
  const attachMain = useCallback(
    (el: HTMLElement) => {
      mainRef.current = el;
      const unwatch = watchPane(el);
      return () => {
        mainRef.current = null;
        unwatch();
      };
    },
    [watchPane],
  );
  const drawerOpen = outlineOpen || (narrow && sideOpen);
  useEffect(() => {
    if (narrow && sideOpen && sideRef.current && !sideRef.current.contains(document.activeElement) && !document.querySelector('[role="dialog"], dialog[open]')) {
      sideRef.current.querySelector<HTMLElement>('[role="tab"][tabindex="0"]')?.focus();
    }
  }, [narrow, sideOpen]);
  useTitle(pr.data ? `${pr.data.title} · ${pr.data.repo} · Unbottle` : undefined);
  const focusDiff = () => {
    if (outlineOpen) {
      setOutlineOpen(false);
      requestAnimationFrame(() => mainRef.current?.focus({ preventScroll: true }));
    }
  };
  const toggleOutline = (open: boolean) => {
    setOutlineOpen(open);
    if (open) requestAnimationFrame(() => outlineRef.current?.querySelector<HTMLElement>("button, a[href]")?.focus());
    else requestAnimationFrame(() => focusTrigger("walkthrough"));
  };
  const toggleRail = () => {
    if (railDrawer) return toggleOutline(!outlineOpen);
    if (rail && outlineRef.current?.contains(document.activeElement)) requestAnimationFrame(() => focusTrigger("walkthrough"));
    setRail(!rail);
  };
  const sideOpener = useRef<SideTab | null>(null);
  const toggleSide = (open: boolean) => {
    const leaving = sideRef.current?.contains(document.activeElement);
    const from = sideOpener.current ?? tab;
    if (open) {
      setOutlineOpen(false);
      if (!sideOpen && !sideOpener.current && tab) sideOpener.current = tab;
    } else {
      sideOpener.current = null;
    }
    setSideOpen(open);
    if (open && narrow) requestAnimationFrame(() => sideRef.current?.querySelector<HTMLElement>('[role="tab"][tabindex="0"]')?.focus());
    if (!open && from && (narrow || leaving)) requestAnimationFrame(() => focusTrigger(from));
  };
  const [help, setHelp] = useState(false);
  const leftStage = useRef<Stage | null>(null);
  const [mediaShown, setMediaShown] = useState<number | undefined>();
  const followAlong: FollowAlong = {
    staged: staged?.id,
    start: (m, at, from) => {
      setStage({ media: m, at, from, scrollTop: stage?.scrollTop ?? diffRef.current?.scrollTop() ?? 0, side: stage?.side ?? sideOpen });
      setSideOpen(false);
      setOutlineOpen(false);
      diffRef.current?.announce("Follow-along on");
    },
    exit: () => {
      leftStage.current = stage;
      setMediaShown(stage?.media.id);
      setOutlineOpen(false);
      setSideOpen(!!stage?.side);
      setStage(null);
      diffRef.current?.announce("Follow-along off");
    },
  };
  useEffect(() => {
    if (stage && mediaItems && !staged) followAlong.exit();
  }, [stage, mediaItems, staged]);
  useLayoutEffect(() => {
    const left = leftStage.current;
    if (stage || !left) return;
    leftStage.current = null;
    let frames = RESTORE_FRAMES;
    const restore = () => {
      diffRef.current?.scrollTo(left.scrollTop);
      if (--frames > 0) requestAnimationFrame(restore);
      else focusFollowButton(followKey(left.media, left.from));
    };
    restore();
  }, [stage]);
  const published = comments.data?.filter((c) => !c.pending).length ?? 0;
  const drafts = (comments.data?.length ?? 0) - published;
  const tab: SideTab | undefined =
    tabChoice ??
    (pr.data && (mediaItems || media.isError) && (comments.data || comments.isError)
      ? mediaItems?.length || (!published && owns(me.data?.userId ?? 0, pr.data.authorId))
        ? "media"
        : "conversation"
      : undefined);
  const openTab = (t: SideTab) => {
    if (!sideOpen) sideOpener.current = t;
    setTab(t);
    toggleSide(true);
  };
  const popoverOpen = useRef(false);
  useEffect(() => {
    const note = () => (popoverOpen.current = !!document.querySelector(".popover, .account-menu, .dock-extras.open, [role='dialog'], dialog[open]"));
    window.addEventListener("keydown", note, true);
    return () => window.removeEventListener("keydown", note, true);
  }, []);

  const viewed = useMemo(() => {
    const s = new Set(wt.data?.viewed ?? []);
    pendingViewed.forEach(({ v }, k) => (v ? s.add(k) : s.delete(k)));
    return s;
  }, [wt.data, pendingViewed]);

  const previewing = since ? undefined : proposals.data?.find((x) => x.id === previewId);
  const draft = editing ?? (previewing ? proposalDraft(previewing) : null);
  const sections: Section[] = useMemo(() => {
    if (!draft || !manifest.data) return wt.data?.sections ?? [];
    const fileOf = new Map<string, string>();
    for (const f of manifest.data.files) {
      for (const h of f.hunks) fileOf.set(h.id, f.path);
      if (!f.hunks.length) fileOf.set(`file:${f.path}`, f.path);
    }
    const used = new Set(draft.flatMap((s) => s.hunks));
    const rest = [...fileOf.keys()].filter((h) => !used.has(h));
    const ref = (h: string) => ({ file: fileOf.get(h)!, hunkId: h });
    const out: Section[] = draft.map((s) => ({ key: s.key, id: s.id, title: s.title, body: s.body, auto: false, hunks: s.hunks.filter((h) => fileOf.has(h)).map(ref) }));
    if (rest.length) out.push({ key: "auto:unassigned", title: "Other changes", body: "", auto: true, hunks: rest.map(ref) });
    return out;
  }, [editing, previewing, wt.data, manifest.data]);
  const sectionEvidence = useMemo(() => (evidenceCheck === "confirming" ? undefined : placedInSections(mediaItems ?? [], sections)), [evidenceCheck, mediaItems, sections]);
  const [openSectionEvidence, setOpenSectionEvidence] = useState<ReadonlySet<string>>(() => new Set());
  if (sectionEvidence && [...openSectionEvidence].some((key) => !sectionEvidence.has(key))) setOpenSectionEvidence(new Set([...openSectionEvidence].filter((key) => sectionEvidence.has(key))));
  const placesEveryHunk = useMemo(() => !!manifest.data && placesAll(manifest.data, sections), [manifest.data, sections]);
  const revisionOnScreen = manifest.data && (manifest.data.files.length === 0 || placesEveryHunk) ? manifest.data.to : null;
  const annotations = useMemo(() => (status.data && revisionOnScreen && status.data.headSha === revisionOnScreen ? status.data.checks.flatMap((c) => c.annotations ?? []) : []), [status.data, revisionOnScreen]);

  const setViewed = (ids: string[], v: boolean) => {
    const seq = ++viewedSeq.current;
    setViewedError(null);
    setPendingViewed((m) => new Map([...m, ...ids.map((i) => [i, { seq, v }] as const)]));
    const settle = () =>
      setPendingViewed((m) => {
        const n = new Map(m);
        ids.forEach((i) => n.get(i)?.seq === seq && n.delete(i));
        return n;
      });
    viewedQueue.current = viewedQueue.current.then(() =>
      api.setViewed(id, ids, v).then(
        async () => {
          await qc.cancelQueries({ queryKey: ["walkthrough", id] });
          qc.setQueriesData<Walkthrough>({ queryKey: ["walkthrough", id] }, (w) => {
            if (!w) return w;
            const s = new Set(w.viewed);
            ids.forEach((i) => (v ? s.add(i) : s.delete(i)));
            return { ...w, viewed: [...s] };
          });
          settle();
        },
        (e: Error) => {
          setViewedError(e.message);
          settle();
        },
      ),
    );
  };
  const addComment = useMutation({
    mutationFn: (c: Parameters<typeof api.addComment>[1]) => api.addComment(id, c),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["comments", id] }),
  });
  const reply = useMutation({
    mutationFn: ({ parentId, body }: { parentId: number; body: string }) => api.addComment(id, { body, parentId }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["comments", id] }),
  });
  const delPending = useMutation({
    mutationFn: (cid: number) => api.deleteComment(cid),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["comments", id] }),
  });
  const resolve = useMutation({
    mutationFn: ({ cid, r }: { cid: number; r: boolean }) => api.resolveComment(cid, r),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["comments", id] }),
  });
  const saveWt = useMutation({
    mutationFn: async (d: DraftSection[]) => {
      await api.saveWalkthrough(id, d.map((s) => ({ id: s.id, title: s.title, body: s.body, hunks: s.hunks })));
      if (editingFrom !== null) await api.dismissProposal(id, editingFrom).catch(() => {});
    },
    onSuccess: () => {
      setEditing(null);
      setEditingFrom(null);
      qc.invalidateQueries({ queryKey: ["walkthrough", id] });
      qc.invalidateQueries({ queryKey: ["proposals", id] });
    },
  });
  const acceptProposal = useMutation({
    mutationFn: (pid: number) => api.acceptProposal(id, pid),
    onSuccess: () => {
      setPreviewId(null);
      qc.invalidateQueries({ queryKey: ["walkthrough", id] });
      qc.invalidateQueries({ queryKey: ["proposals", id] });
    },
  });
  const dismissProposal = useMutation({
    mutationFn: (pid: number) => api.dismissProposal(id, pid),
    onSuccess: () => {
      setPreviewId(null);
      qc.invalidateQueries({ queryKey: ["proposals", id] });
    },
  });
  const refresh = useMutation({
    mutationFn: () => api.refreshPR(id),
    onSuccess: () => Promise.all([qc.invalidateQueries({ queryKey: ["pr", id] }), hasPlacedEvidence && qc.invalidateQueries({ queryKey: ["media", id] })]),
  });
  const publish = useMutation({ mutationFn: () => api.publishPR(id), onSuccess: () => qc.invalidateQueries({ queryKey: ["pr", id] }) });
  const reviewed = useMutation({ mutationFn: () => api.markReviewed(id), onSuccess: () => qc.invalidateQueries({ queryKey: ["pr", id] }) });

  useKey(
    (e) => {
      if (e.key === "Escape") {
        if (help) setHelp(false);
        else if (outlineOpen) toggleOutline(false);
        else if (sideOpen && !popoverOpen.current && (narrow || !pinned)) toggleSide(false);
        else if (following && !popoverOpen.current && !document.fullscreenElement) followAlong.exit();
        else return;
      } else if (help) return;
      else if (e.key === "j") diffRef.current?.next("hunk", 1);
      else if (e.key === "k") diffRef.current?.next("hunk", -1);
      else if (e.key === "n") diffRef.current?.next("section", 1);
      else if (e.key === "p") diffRef.current?.next("section", -1);
      else if (e.key === "]") diffRef.current?.next("file", 1);
      else if (e.key === "[") diffRef.current?.next("file", -1);
      else if (e.key === "u") diffRef.current?.nextThread(1);
      else if (e.key === "U") diffRef.current?.nextThread(-1);
      else if (e.key === "v") diffRef.current?.toggleViewedCurrent();
      else if (e.key === "c" && !drawerOpen && !document.querySelector('[role="dialog"], dialog[open]')) diffRef.current?.commentCurrent();
      else if (e.key === "w") diffRef.current?.toggleWrap();
      else if (e.key === "x") diffRef.current?.toggleSplit();
      else if (e.key === "s") toggleSide(!sideOpen);
      else if (e.key === "\\") toggleRail();
      else if (e.key === "?") setHelp(true);
      else return;
      e.preventDefault();
    },
    [help, outlineOpen, narrow, sideOpen, pinned, rail, railDrawer, tab, stage, following],
  );

  if (pr.isPending) return <PRSkeleton />;
  if (pr.error instanceof ApiError && pr.error.status === 404) return <RecoveryPage title="Pull request not found" />;
  if (pr.error)
    return (
      <RecoveryPage title="Couldn't load this pull request" detail={<span className="error">{pr.error.message}</span>}>
        <button onClick={() => pr.refetch()} disabled={pr.isFetching}>
          {pr.isFetching ? "Retrying…" : "Try again"}
        </button>
      </RecoveryPage>
    );
  const p = pr.data;
  const labels = p.meta.labels.length > 0 && (
    <span className="pr-labels">
      {p.meta.labels.map((l) => (
        <LabelChip key={l.name} l={l} />
      ))}
    </span>
  );
  const prState = p.draft && p.state === "open" ? "draft" : p.state;
  const reviewedHead = p.lastReviewed === p.headSha;
  const sinceRev = since ? p.revisions?.find((r) => r.headSha === since) : undefined;
  const canSinceLast = p.lastReviewed && p.lastReviewed !== p.headSha && !since;

  const allHunks = sections.flatMap((s) => s.hunks.map((h) => h.hunkId));
  const viewedCount = allHunks.filter((h) => viewed.has(h)).length;
  const viewedPercent = allHunks.length ? (viewedCount / allHunks.length) * 100 : 0;

  const hasFiles = !!manifest.data && manifest.data.files.length > 0;
  const hasTextHunks = !!manifest.data && manifest.data.files.some((f) => f.hunks.some((h) => !h.id.startsWith("file:")));
  const hasFailedLines = !!manifest.data && manifest.data.files.some((f) => f.hunks.some((h) => failedLines.has(h.id)));
  const visibleLinesLoaded = !hasTextHunks || (visibleHunks.key === diffKey && visibleHunks.ids.every((hid) => lines.has(hid)));
  const changedLinesLoaded = !!manifest.data && !hasFailedLines && visibleLinesLoaded;
  const shownHead = revisionOnScreen && (!hasFiles || changedLinesLoaded) ? revisionOnScreen : null;
  const refetchComparison = () => {
    void manifest.refetch();
    void wt.refetch();
  };
  const linesProblem: ContentProblem = {
    message: `Some changed lines of ${short(manifest.data?.to ?? head ?? "")} couldn't load.`,
    retry: () => {
      if (absentLines.size) refetchComparison();
      retryLines();
    },
    retrying: false,
  };
  const contentProblem: ContentProblem | null =
    !manifest.data || !hasFiles
      ? null
      : !placesEveryHunk && wt.isError
        ? { message: `The walkthrough of ${short(manifest.data.to)} couldn't load, so its changed lines aren't on screen.`, retry: refetchComparison, retrying: wt.isFetching }
        : !placesEveryHunk && wt.data && !wt.isFetching && !manifest.isFetching
          ? { message: `The walkthrough of ${short(manifest.data.to)} doesn't match its diff, so some changed lines aren't on screen.`, retry: refetchComparison, retrying: false }
          : manifest.data.files.some((f) => f.hunks.some((h) => failedLines.has(h.id)))
            ? linesProblem
            : null;
  const diffError = manifest.error && (
    <div className="diff-status" role="alert">
      <span className="warn">Couldn't compute the diff: {manifest.error.message}</span>
      <button onClick={() => manifest.refetch()} disabled={manifest.isFetching}>
        Try again
      </button>
    </div>
  );

  const currentCode = () => diffRef.current?.codeOnScreen();

  const panelCount: Record<SideTab, number> = { media: mediaItems?.length ?? 0, details: 0, conversation: published };
  const panelTriggers = (className: string) =>
    SIDE_TABS.map((t) => (
      <button
        key={t}
        className={className}
        data-panel={t}
        aria-expanded={sideOpen && tab === t}
        aria-controls={sideOpen ? "side-panel" : undefined}
        title={SIDE_LABEL[t]}
        onClick={() => (sideOpen && tab === t ? toggleSide(false) : openTab(t))}
      >
        <Icon name={SIDE_ICON[t]} size={className === "panel-trigger" ? 18 : 15} />
        <span className="trigger-text">{SIDE_LABEL[t]}</span>
        {panelCount[t] > 0 && <span className="tab-count">{panelCount[t]}</span>}
        {t === "conversation" && drafts > 0 && (
          <span className="tab-draft">
            +{drafts}
            <span className="draft-word">
              {" "}
              draft{drafts === 1 ? "" : "s"}
            </span>
          </span>
        )}
      </button>
    ));

  const myId = me.data?.userId ?? 0;
  const isAuthor = owns(myId, p.authorId);
  const canWrite = p.permission === "write" || p.permission === "admin";
  const fork = p.headRef.startsWith("refs/pull/");
  const headName = p.change ? `change ${p.change.id}` : p.headRef.replace(/^refs\/pull\/(\d+)\/head$/, "PR #$1");
  const header = (
    <div className="doc-head">
      <StackBar prId={id} headSha={p.headSha} />
      <div className="doc-eyebrow">
        <span className={`state pill state-${prState}`}>
          <Icon name={prState === "merged" ? "git-merge" : prState === "draft" ? "git-pull-request-draft" : prState === "closed" ? "git-pull-request-closed" : "git-pull-request"} size={13} />
          {prState}
        </span>
        <span className="doc-branches">
          {p.change ? (
            <span className="doc-change">
              <ReviewedHead pr={p} change={p.change} />
            </span>
          ) : (
            <code>{headName}</code>
          )}
          <Icon name="arrow-right" size={12} />
          <code>{p.baseRef}</code>
        </span>
        <span className="doc-by">
          <strong>@{p.author}</strong> · updated {ago(p.updatedAt)}
        </span>
        <span className="doc-rev">head {short(p.headSha)}</span>
        {manifest.data && hasFiles && (
          <span className="diff-stats">
            {manifest.data.files.length} files · <span className="add">+{manifest.data.adds.toLocaleString()}</span> <span className="del">−{manifest.data.dels.toLocaleString()}</span>
          </span>
        )}
        {p.githubUrl ? (
          <a className="pr-github" href={p.githubUrl} target="_blank" rel="noreferrer">
            GitHub #{p.githubNumber}
            <Icon name="arrow-up-right" size={13} />
          </a>
        ) : (
          p.githubLinked &&
          me.data?.github &&
          canWrite &&
          !p.sync?.publish && (
            <button className="primary small" onClick={() => publish.mutate()} disabled={publish.isPending}>
              {publish.isPending ? "Opening…" : "Open on GitHub"}
            </button>
          )
        )}
        <PRSyncIndicator pr={p} me={myId} />
      </div>
      <h1 className="doc-title">{p.title}</h1>
      {labels}
      {publish.error && (
        <span className="warn" role="alert">
          {publish.error.message}
        </span>
      )}
      <GitHubNotice refreshOn={p.id} />
      {sinceRev && (
        <div className="since-banner">
          Showing changes since {short(sinceRev.headSha)}, including any force-pushes. <Link to="/prs/$id" params={{ id: String(id) }}>Show all changes</Link>
        </div>
      )}
    </div>
  );
  const dockActions = (
    <>
      <ReviewBar pr={p} me={myId} comments={comments.data ?? []} canMerge={canWrite} onUnresolved={() => diffRef.current?.nextThread(1) || openTab("conversation")} content={{ revision: revisionOnScreen, head: shownHead, problem: contentProblem, wantLines: setLinesWanted }} />
      {(refresh.error || reviewed.error) && (
        <span className="warn small dock-note" role="alert">
          {(refresh.error ?? reviewed.error)!.message}
        </span>
      )}
    </>
  );
  const dockTools = (
    <span className="dock-tools">
      {canSinceLast && (
        <button className="accent-btn small since-review" title="Changes since your review" onClick={() => navigate({ to: "/prs/$id", params: { id: String(id) }, search: { since: p.lastReviewed } })}>
          <Icon name="rotate-ccw" size={14} />
          <span className="dock-label">Changes since your review</span>
        </button>
      )}
      <span className="select">
        <select
          value={since ?? ""}
          aria-label="Compare against an earlier push"
          onChange={(e) => navigate({ to: "/prs/$id", params: { id: String(id) }, search: e.target.value ? { since: e.target.value } : {} })}
          title="Compare against an earlier push"
        >
          <option value="">All changes</option>
          {(p.revisions ?? [])
            .filter((r) => r.headSha !== p.headSha)
            .reverse()
            .map((r) => (
              <option key={r.headSha} value={r.headSha}>
                Since {short(r.headSha)} ({ago(r.seenAt)}){r.headSha === p.lastReviewed ? " · your last review" : ""}
              </option>
            ))}
        </select>
      </span>
      <button className="ghost small icon" onClick={() => refresh.mutate()} disabled={refresh.isPending} aria-label={refresh.isPending ? "Fetching…" : "Refresh"} title="Fetch the latest pushes">
        <Icon name="refresh-cw" className={refresh.isPending ? "spinning" : undefined} />
      </button>
      <button className="ghost small" onClick={() => reviewed.mutate()} disabled={reviewedHead || reviewed.isPending} title="Remember this head as reviewed, for “changes since your review”">
        <Icon name={reviewedHead ? "bookmark-check" : "bookmark"} size={14} />
        <span className="dock-label">{reviewedHead ? "Reviewed" : reviewed.isPending ? "Saving…" : "Mark reviewed"}</span>
      </button>
    </span>
  );
  const lead = (
    <>
      <OverviewCard
        ref={overviewRef}
        pr={p}
        canEdit={canWrite}
        refreshing={pr.isFetching}
        description={description}
      >
        <OverviewEvidence
          prId={id}
          media={mediaItems ?? []}
          canPlace={canWrite}
          check={evidenceCheck}
          shown={() => ({ files: manifest.data?.files ?? [], sections: hasFiles ? sections : [] })}
          onGo={(target) => setFocus({ ...target })}
          follow={followAlong}
        />
      </OverviewCard>
      {manifest.isLoading && (
        <div className="diff-status" role="status">
          <span className="spinner" /> Computing diff…
        </div>
      )}
      {diffError}
      {manifest.data && !hasFiles && <div className="empty">No changes in this range.</div>}
    </>
  );
  const applyHint = !canWrite
    ? "Committing suggestions needs write access to the repository."
    : !me.data?.github
      ? "Link your GitHub account to commit suggestions."
      : !p.githubNumber
        ? "Open the PR on GitHub to commit suggestions."
        : fork
          ? "This PR comes from a fork; its suggestions can't be committed from here."
          : p.state !== "open"
            ? "The PR is closed."
            : since
              ? "Show all changes to commit suggestions."
              : "";
  return (
    <CommentProvider prId={id} me={myId} isAuthor={isAuthor} canApply={!applyHint} applyHint={applyHint} canResolveAny={canWrite} drafts={unsent}>
    {help && <ShortcutsDialog onClose={() => setHelp(false)} />}
    <ThreadLinkContext.Provider value={threadLink}>
    <div className="pr-page">
      <AppBar
        compact
        start={
          <button
            className="ghost small icon rail-toggle"
            data-panel="walkthrough"
            aria-label="Walkthrough"
            aria-expanded={railDrawer ? outlineOpen : rail}
            aria-controls="walkthrough-rail"
            title="Show or hide the walkthrough (\)"
            onClick={toggleRail}
          >
            <Icon name="panel-left" size={16} />
          </button>
        }
        context={
          <nav className="pr-crumbs" aria-label="Breadcrumbs">
            <ol>
              <li>
                <Link to="/repos/$name" params={{ name: p.repo }} title={`Repository ${p.repo}`}>
                  {p.repo}
                </Link>
              </li>
              <li aria-current="page">
                <span className="crumb-pr">#{p.githubNumber > 0 ? p.githubNumber : p.id}</span>
              </li>
            </ol>
          </nav>
        }
      >
        <div className="inspector-triggers" role="group" aria-label="Inspector">
          {panelTriggers("ghost small inspector-trigger")}
        </div>
        <button className="ghost small icon help-toggle" onClick={() => setHelp(true)} title="Keyboard shortcuts (?)" aria-label="Keyboard shortcuts">
          <Icon name="keyboard" />
        </button>
      </AppBar>

      <div className={["pr-body", sideOpen && "side-open", sideOpen && docks && "side-docked", !rail && !railDrawer && "rail-closed", outlineOpen && "outline-open", following && "following"].filter(Boolean).join(" ")}>
        <button
          className="drawer-backdrop"
          aria-hidden
          tabIndex={-1}
          onClick={() => {
            if (outlineOpen) {
              if (narrow && sideOpen) {
                sideOpener.current = null;
                setSideOpen(false);
              }
              toggleOutline(false);
            } else if (narrow && sideOpen) {
              toggleSide(false);
            }
          }}
        />
        <nav className="outline" id="walkthrough-rail" aria-label="Walkthrough" ref={outlineRef}>
          <div className="outline-head">
            <strong>Walkthrough</strong>
            {wt.data?.mode === "auto" && !draft && <span className="tag" title="Ordered automatically: data model → logic → API → UI → tests">auto</span>}
            <span className="spacer" />
            {!editing && !since && !previewing && canWrite && (
              <button className="link" onClick={() => setEditing(draftFrom(wt.data?.sections ?? []))}>
                Edit
              </button>
            )}
          </div>
          <div className="outline-progress">
            <div className="progress-ring" role="progressbar" aria-label="Hunks viewed" aria-valuemin={0} aria-valuemax={allHunks.length} aria-valuenow={viewedCount}>
              <svg width={28} height={28} viewBox="0 0 28 28" aria-hidden>
                <circle className="marker-track" cx={14} cy={14} r={12} />
                {viewedCount > 0 && <circle className="marker-arc" cx={14} cy={14} r={12} strokeDasharray={`${(viewedCount / allHunks.length) * RING} ${RING}`} transform="rotate(-90 14 14)" />}
              </svg>
              <span className="outline-pct" aria-hidden>
                {Math.round(viewedPercent)}
              </span>
            </div>
            <div>
              <span className="outline-viewed">
                {viewedCount}/{allHunks.length} viewed
              </span>
              {manifest.data && hasFiles && (
                <span className="outline-stats">
                  {manifest.data.files.length} files · <span className="add">+{manifest.data.adds.toLocaleString()}</span> <span className="del">−{manifest.data.dels.toLocaleString()}</span>
                </span>
              )}
            </div>
          </div>
          {!editing && !since &&
            (proposals.data ?? []).map((x) => (
              <ProposalBanner
                key={x.id}
                proposal={x}
                mine={owns(myId, x.authorId)}
                canWrite={canWrite}
                previewing={previewing?.id === x.id}
                busy={acceptProposal.isPending || dismissProposal.isPending}
                error={(acceptProposal.variables === x.id && acceptProposal.error?.message) || (dismissProposal.variables === x.id && dismissProposal.error?.message) || ""}
                onPreview={() => setPreviewId(previewing?.id === x.id ? null : x.id)}
                onAccept={() => acceptProposal.mutate(x.id)}
                onDismiss={() => dismissProposal.mutate(x.id)}
                onEdit={() => {
                  setPreviewId(null);
                  setEditingFrom(x.id);
                  setEditing(proposalDraft(x));
                }}
              />
            ))}
          {viewedError && (
            <p className="warn small" role="alert">
              Couldn't save viewed state: {viewedError}
            </p>
          )}
          {editing && manifest.data ? (
            <WalkthroughEditor
              manifest={manifest.data}
              draft={editing}
              setDraft={setEditing}
              saving={saveWt.isPending}
              error={saveWt.error?.message}
              onCancel={() => {
                setEditing(null);
                setEditingFrom(null);
              }}
              onSave={() => saveWt.mutate(editing)}
            />
          ) : (
            <>
              {hasFiles && (manifest.data?.files.length ?? 0) > 1 && (
                <div className="outline-filter">
                  <Icon name="search" size={14} />
                  <input type="search" aria-label="Filter files" placeholder="Filter files…" value={outlineFilter} onChange={(e) => setOutlineFilter(e.target.value)} />
                </div>
              )}
              <ol className="outline-list">
                <li className={`outline-overview ${readingOverview ? "active" : ""}`}>
                  <button
                    className="outline-section"
                    aria-current={readingOverview ? "location" : undefined}
                    onClick={() => {
                      setOutlineOpen(false);
                      requestAnimationFrame(() => {
                        diffRef.current?.scrollToTop();
                        overviewRef.current?.focus({ preventScroll: true });
                      });
                    }}
                  >
                    <Icon name="file-text" />
                    <span className="title">Overview</span>
                  </button>
                </li>
                {sections.map((s, i) => {
                  const ids = s.hunks.map((h) => h.hunkId);
                  const done = ids.filter((h) => viewed.has(h)).length;
                  const files = [...new Set(s.hunks.map((h) => h.file))];
                  const labelsByPath = disambiguatePaths(files);
                  const query = outlineFilter.trim().toLowerCase();
                  const shownFiles = query ? files.filter((f) => f.toLowerCase().includes(query)) : files;
                  if (query && shownFiles.length === 0) return null;
                  const active = s.key === activeSection && !readingOverview;
                  const showFiles = active || !!query;
                  const complete = ids.length > 0 && done === ids.length;
                  return (
                    <li key={s.key} className={`${active ? "active" : ""} ${complete ? "done" : ""} ${s.auto ? "auto" : ""}`}>
                      <button
                        className="outline-section"
                        aria-current={active ? "location" : undefined}
                        onClick={() => {
                          setFocus({ sectionKey: s.key });
                          focusDiff();
                        }}
                      >
                        <SectionMarker ordinal={i + 1} done={done} total={ids.length} />
                        <span className="title">{sectionLabel(s.title, i + 1)}</span>
                        <span className="count" aria-label={`${done} of ${ids.length} viewed`}>
                          {done}/{ids.length}
                        </span>
                      </button>
                      {showFiles && (
                        <ul className="outline-files">
                          {shownFiles.map((f) => (
                            <li key={f} className={s.hunks.every((h) => h.file !== f || viewed.has(h.hunkId)) ? "done" : ""}>
                              <button
                                className={`link ${f === activeFile ? "current" : ""}`}
                                aria-current={f === activeFile ? "location" : undefined}
                                onClick={() => {
                                  setFocus({ sectionKey: s.key, filePath: f });
                                  focusDiff();
                                }}
                                title={f}
                              >
                                {labelsByPath.get(f) ?? f.split("/").pop()}
                              </button>
                            </li>
                          ))}
                        </ul>
                      )}
                    </li>
                  );
                })}
              </ol>
              {(wt.data?.orphaned ?? 0) > 0 && (
                <p className="warn small">
                  {wt.data!.orphaned} assigned hunk{wt.data!.orphaned > 1 ? "s" : ""} changed after the walkthrough was written.{" "}
                  {wt.data!.remapped > 0 ? "The new versions were kept in the same sections; worth re-reading." : "The new versions are in “Other changes”."}
                </p>
              )}
              <div className="outline-foot">
                <button className="ghost small" onClick={() => setHelp(true)}>
                  <Icon name="keyboard" size={14} />
                  Shortcuts <kbd>?</kbd>
                </button>
              </div>
            </>
          )}
        </nav>

        {staged && stage && (
          <FollowStage
            key={staged.id}
            media={staged}
            at={stage.at}
            diffKey={manifest.data && wt.data && !manifest.isPending && !wt.isPending ? `${manifest.data.to}:${manifest.data.from}` : undefined}
            sections={sections}
            inert={drawerOpen}
            onFocus={(f) => setFocus({ ...f, linked: true })}
            onExit={followAlong.exit}
          />
        )}

        <main className={["diff-pane", layout.split && "split-active", layoutMoves && "layout-moves"].filter(Boolean).join(" ")} id="main-content" tabIndex={-1} ref={attachMain} inert={drawerOpen || undefined}>
          <DiffView
            ref={diffRef}
            lead={lead}
            sectionEvidence={sectionEvidence}
            renderSectionEvidence={(key) => {
              const section = sections.find((s) => s.key === key);
              return (
                section && (
                  <SectionEvidence
                    prId={id}
                    section={section}
                    media={sectionEvidence?.get(key) ?? []}
                    canPlace={canWrite}
                    check={evidenceCheck}
                    open={openSectionEvidence.has(key)}
                    onOpen={(open) =>
                      setOpenSectionEvidence((was) => {
                        const next = new Set(was);
                        if (open) next.add(key);
                        else next.delete(key);
                        return next;
                      })
                    }
                    shown={() => ({ files: manifest.data?.files ?? [], sections })}
                    onGo={(target) => setFocus({ ...target })}
                    follow={followAlong}
                  />
                )
              );
            }}
            diffKey={diffKey}
            layout={layout}
            onReadingLead={setReadingOverview}
            onCodeOnScreen={sideOpen && tab === "media" && linkingCode ? setCodeOnScreen : undefined}
            onVisibleHunks={handleVisibleHunks}
            header={header}
            dockTitle={p.title}
            dockActions={dockActions}
            dockTools={dockTools}
            prId={id}
            headSha={p.headSha}
            baseSha={p.mergeBase}
            manifest={manifest.data ?? NO_DIFF}
            sections={hasFiles ? sections : []}
            lines={lines}
            requestLines={request}
            viewed={viewed}
            onViewed={setViewed}
            comments={comments.data ?? []}
            onComment={async (c) => {
              await addComment.mutateAsync(c.line && manifest.data ? { ...c, expectedHeadSha: manifest.data.to } : c);
            }}
            onReply={async (parentId, body) => {
              await reply.mutateAsync({ parentId, body });
            }}
            onResolve={(cid, r) => resolve.mutate({ cid, r })}
            onDeletePending={(cid) => delPending.mutate(cid)}
            annotations={since ? [] : annotations}
            me={myId}
            focus={focus}
            onActiveSection={(key, file) => {
              setActiveSection(key);
              setActiveFile(file);
            }}
            canComment={!since}
            editing={
              editing
                ? {
                    sectionOptions: [...editing.map((s) => ({ key: s.key, title: s.title })), { key: "auto:unassigned", title: "Other changes" }],
                    assign: (hid, key) =>
                      setEditing(editing.map((s) => ({ ...s, hunks: s.key === key ? [...s.hunks.filter((h) => h !== hid), hid] : s.hunks.filter((h) => h !== hid) }))),
                  }
                : undefined
            }
          />
        </main>

        {sideOpen && (
          <aside className="side inspector" aria-label="Media, details and conversation" ref={sideRef}>
            <div className="tabs">
              <div role="tablist" aria-label="Inspector" className="tablist" onKeyDown={tabKeys}>
                {SIDE_TABS.map((t) => (
                  <button
                    key={t}
                    role="tab"
                    id={`side-tab-${t}`}
                    aria-controls="side-panel"
                    aria-selected={tab === t}
                    tabIndex={tab === t || (!tab && t === "details") ? 0 : -1}
                    className={tab === t ? "active" : ""}
                    onClick={() => setTab(t)}
                  >
                    {SIDE_LABEL[t]}
                    {t === "media" && !!mediaItems?.length && <span className="tab-count">{mediaItems.length}</span>}
                    {t === "conversation" && published > 0 && <span className="tab-count">{published}</span>}
                    {t === "conversation" && drafts > 0 && (
                      <span className="tab-draft" title={`${drafts} draft comment${drafts === 1 ? "" : "s"} of yours, published when you finish your review`}>
                        +{drafts} draft{drafts === 1 ? "" : "s"}
                      </span>
                    )}
                  </button>
                ))}
              </div>
              {docks && (
                <button className="ghost small icon pin" aria-pressed={pinned} aria-label="Keep the inspector open" title="Keep open on every pull request" onClick={() => setPinned(!pinned)}>
                  <Icon name="pin" size={15} />
                </button>
              )}
              <button className="close" onClick={() => toggleSide(false)} title="Close panel (s)" aria-label="Close panel">
                <Icon name="x" />
              </button>
            </div>
            <div role="tabpanel" id="side-panel" aria-labelledby={tab ? `side-tab-${tab}` : undefined} className="side-panel">
            {!tab && (
              <div className="loading" aria-busy="true">
                <span className="spinner" aria-label="Loading" />
              </div>
            )}
            {tab === "media" && (
              media.error ? (
                <div className="empty-card" role="alert">
                  <strong>Couldn't load media</strong>
                  <span>{media.error.message}</span>
                  <button onClick={() => media.refetch()} disabled={media.isFetching}>
                    {media.isFetching ? "Retrying…" : "Try again"}
                  </button>
                </div>
              ) : (
                <MediaPanel
                  prId={id}
                  media={mediaItems ?? []}
                  sections={sections}
                  storage={!!me.data?.storage}
                  onFocus={(f) => setFocus({ ...f })}
                  currentCode={currentCode}
                  codeOnScreen={codeOnScreen}
                  onLinkingCode={setLinkingCode}
                  canPlace={canWrite}
                  follow={followAlong}
                  initial={mediaShown}
                />
              )
            )}
            {tab === "details" && (
              <>
                <MetaPanel pr={p} canEdit={canWrite} />
                <Commits pr={p} manifest={manifest.data} />
              </>
            )}
            {tab === "conversation" && (
              <>
                {comments.error && (
                  <div className="empty-card" role="alert">
                    <strong>Couldn't load comments</strong>
                    <span>{comments.error.message}</span>
                    <button onClick={() => comments.refetch()} disabled={comments.isFetching}>
                      {comments.isFetching ? "Retrying…" : "Try again"}
                    </button>
                  </div>
                )}
                {(resolve.error || delPending.error) && (
                  <p className="field-error" role="alert">
                    {resolve.error ? `Couldn't update thread: ${resolve.error.message}` : `Couldn't delete draft comment: ${delPending.error!.message}`}
                  </p>
                )}
                {!comments.error && (
                  <Conversation
                    id={id}
                    comments={comments.data ?? []}
                    manifest={manifest.data}
                    range={range}
                    diffKey={diffKey}
                    lines={lines}
                    onJump={(f) => setFocus(f)}
                    onResolve={(cid, r) => resolve.mutate({ cid, r })}
                    onReply={async (parentId, body) => {
                      await reply.mutateAsync({ parentId, body });
                    }}
                    github={!!p.githubNumber}
                    drafts={drafts}
                  />
                )}
              </>
            )}
            </div>
          </aside>
        )}
      </div>
      <BatchBar />
      {phone && !following && (
        <nav className="bottom-bar" aria-label="Panels">
          <button className="panel-trigger" data-panel="walkthrough" aria-expanded={outlineOpen} aria-controls="walkthrough-rail" onClick={() => toggleOutline(!outlineOpen)}>
            <Icon name="panel-left" size={18} />
            <span className="trigger-text">Walkthrough</span>
            <span className="tab-count">
              {viewedCount}/{allHunks.length}
            </span>
          </button>
          {panelTriggers("panel-trigger")}
        </nav>
      )}
    </div>
    </ThreadLinkContext.Provider>
    </CommentProvider>
  );
}

function placesAll(manifest: DiffManifest, sections: Section[]) {
  const placed = new Set(sections.flatMap((s) => s.hunks.map((h) => h.hunkId)));
  return manifest.files.every((f) => (f.hunks.length ? f.hunks.every((h) => placed.has(h.id)) : placed.has(`file:${f.path}`)));
}

const NO_DIFF: DiffManifest = { from: "", to: "", adds: 0, dels: 0, lines: 0, files: [] };

function SectionMarker({ ordinal, done, total }: { ordinal: number; done: number; total: number }) {
  const complete = total > 0 && done === total;
  const turn = 2 * Math.PI * 7.25;
  return (
    <span className={`marker ${complete ? "complete" : ""}`} aria-hidden>
      <svg className="marker-ring" width={18} height={18} viewBox="0 0 18 18">
        <circle className="marker-track" cx={9} cy={9} r={7.25} />
        {!complete && done > 0 && <circle className="marker-arc" cx={9} cy={9} r={7.25} strokeDasharray={`${(done / total) * turn} ${turn}`} transform="rotate(-90 9 9)" />}
      </svg>
      {complete ? <Icon name="check" size={11} strokeWidth={2.5} /> : <span className="marker-num" data-ordinal={ordinal} />}
    </span>
  );
}

type Stage = { media: Media; at: FollowAt; from: string; scrollTop: number; side: boolean };
const RESTORE_FRAMES = 4;

type SideTab = "media" | "details" | "conversation";
const SIDE_TABS: SideTab[] = ["media", "details", "conversation"];
const SIDE_LABEL: Record<SideTab, string> = { media: "Media", details: "Details", conversation: "Conversation" };
const SIDE_ICON: Record<SideTab, IconName> = { media: "film", details: "info", conversation: "message-square" };
const DOCKS = "(min-width: 1440px) and (min-height: 561px)";
const RING = 2 * Math.PI * 12;

function focusTrigger(panel: "walkthrough" | SideTab) {
  [...document.querySelectorAll<HTMLElement>(`[data-panel="${panel}"]`)].find((el) => el.getClientRects().length)?.focus();
}

function tabKeys(e: KeyboardEvent<HTMLDivElement>) {
  const tabs = [...e.currentTarget.querySelectorAll<HTMLButtonElement>('[role="tab"]')];
  const i = tabs.indexOf(document.activeElement as HTMLButtonElement);
  if (i < 0) return;
  const next = e.key === "ArrowRight" ? (i + 1) % tabs.length : e.key === "ArrowLeft" ? (i - 1 + tabs.length) % tabs.length : e.key === "Home" ? 0 : e.key === "End" ? tabs.length - 1 : -1;
  if (next < 0) return;
  e.preventDefault();
  tabs[next].focus();
  tabs[next].click();
}

function proposalDraft(p: Proposal): DraftSection[] {
  return p.sections.map((s, i) => ({ key: `p${p.id}:${i}`, title: s.title, body: s.body ?? "", hunks: s.hunks }));
}

function ProposalBanner({
  proposal: x,
  mine,
  canWrite,
  previewing,
  busy,
  error,
  onPreview,
  onAccept,
  onDismiss,
  onEdit,
}: {
  proposal: Proposal;
  mine: boolean;
  canWrite: boolean;
  previewing: boolean;
  busy: boolean;
  error: string;
  onPreview: () => void;
  onAccept: () => void;
  onDismiss: () => void;
  onEdit: () => void;
}) {
  return (
    <div className={`proposal-banner ${previewing ? "active" : ""}`}>
      <div>
        <strong>@{x.author}</strong> proposed a walkthrough <span className="muted small">· {ago(x.createdAt)}</span>
      </div>
      {x.rationale && <div className="md small" dangerouslySetInnerHTML={{ __html: markdown(x.rationale) }} />}
      {x.stale && <div className="warn small">Made before the latest push; changed hunks will land in “Other changes”.</div>}
      {previewing && <div className="muted small">Previewing: the outline and diff show this proposal.</div>}
      <div className="row">
        <button className="small" onClick={onPreview}>
          {previewing ? "Exit preview" : "Preview"}
        </button>
        {canWrite && (
          <>
            <button className="small primary" onClick={onAccept} disabled={busy} title="Replace the walkthrough with this proposal">
              Accept
            </button>
            <button className="link small" onClick={onEdit} title="Open it in the editor before saving">
              Edit
            </button>
          </>
        )}
        <span className="spacer" />
        {(mine || canWrite) && (
          <button className="link danger small" onClick={onDismiss} disabled={busy} title={mine ? "Withdraw your proposal" : "Dismiss this proposal"}>
            {mine ? "Withdraw" : "Dismiss"}
          </button>
        )}
      </div>
      {error && <div className="warn small">{error}</div>}
    </div>
  );
}

function Commits({ pr: p, manifest }: { pr: PR; manifest?: DiffManifest }) {
  const stats = p.stats ?? (manifest ? { files: manifest.files.length, adds: manifest.adds, dels: manifest.dels } : undefined);
  return (
    <div className="commits-panel">
      {stats && (
        <p className="muted small">
          {stats.files} files · <span className="add">+{stats.adds}</span> <span className="del">−{stats.dels}</span>
        </p>
      )}
      <strong className="commits-head">Commits ({p.commits?.length ?? 0})</strong>
      <ul className="commits">
        {(p.commits ?? []).map((c) => (
          <li key={c.sha}>
            <code>{short(c.sha)}</code>
            <span className="commit-line">
              {c.subject} <span className="commit-author">· {c.author}</span>
            </span>
          </li>
        ))}
      </ul>
    </div>
  );
}

const PLACEMENT_RETRIES = 3;
const PLACEMENT_RETRY_MS = 2000;

function jumpTarget(c: Comment, where: Whereabouts): Focus {
  if (where.kind === "followed") return { filePath: where.path, line: where.line, hunkId: where.hunkId };
  if (where.kind === "earlier") return { filePath: c.filePath };
  return { filePath: c.filePath, line: c.line, hunkId: c.hunkId };
}

function EarlierMark({ c, where }: { c: Comment; where: Whereabouts }) {
  if (where.kind !== "earlier") return null;
  return (
    <div className="earlier-mark">
      <p className="muted small">{earlierNote(c, where.reason)}</p>
      {c.placement?.writtenText !== undefined && (
        <pre className="written-text" aria-label="The line it was written on">
          <code>{c.placement.writtenText}</code>
        </pre>
      )}
    </div>
  );
}

const EXCERPT_HUNKS = 40;

function Conversation({
  id,
  comments,
  manifest,
  range,
  diffKey,
  lines,
  onJump,
  onResolve,
  onReply,
  github,
  drafts,
}: {
  id: number;
  comments: Comment[];
  manifest?: DiffManifest;
  range: Range;
  diffKey: string;
  lines: ReadonlyMap<string, Line[]>;
  onJump: (f: Focus) => void;
  onResolve: (cid: number, r: boolean) => void;
  onReply: (parentId: number, body: string) => Promise<void>;
  github: boolean;
  drafts: number;
}) {
  const qc = useQueryClient();
  const commentCtx = useCommentCtx();
  const viewer = commentCtx?.me ?? 0;
  const unsentDrafts = commentCtx?.drafts;
  const [body, setBodyState] = useState(() => unsentDrafts?.get("pr:comment") ?? "");
  const setBody = (next: string) => {
    if (next) unsentDrafts?.set("pr:comment", next);
    else unsentDrafts?.delete("pr:comment");
    setBodyState(next);
  };
  const [filter, setFilter] = useState<"all" | "unresolved">("all");
  const [replyingTo, setReplyingTo] = useState<Set<number>>(
    () => new Set(comments.filter((c) => !c.parentId && unsentDrafts?.has(`reply:${c.id}`)).map((c) => c.id)),
  );
  const toggleReply = (cid: number, open: boolean) =>
    setReplyingTo((prev) => {
      const next = new Set(prev);
      if (open) next.add(cid);
      else next.delete(cid);
      return next;
    });
  const reviews = useQuery({ queryKey: ["reviews", id], queryFn: () => api.reviews(id) });
  const add = useMutation({
    mutationFn: () => api.addComment(id, { body }),
    onSuccess: () => {
      setBody("");
      qc.invalidateQueries({ queryKey: ["comments", id] });
    },
  });
  const sync = useMutation({
    mutationFn: () => api.syncComments(id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["comments", id] });
      qc.invalidateQueries({ queryKey: ["reviews", id] });
    },
  });
  const anchors = useMemo(() => {
    const files = new Map((manifest?.files ?? []).map((f) => [f.path, f]));
    const hunks = new Set((manifest?.files ?? []).flatMap((f) => f.hunks.map((h) => h.id)));
    const out = new Map<number, Anchor>();
    for (const c of comments) {
      const at = c.parentId ? undefined : anchorOf(c, whereabouts(c, manifest), files, hunks);
      if (at) out.set(c.id, at);
    }
    return out;
  }, [comments, manifest]);
  const { lines: excerptLines, request: requestExcerpts } = useHunkLines(id, range, diffKey);
  useEffect(() => {
    const ids = [...new Set([...anchors.values()].map((a) => a.hunkId))].filter((hid) => !lines.has(hid));
    if (ids.length) requestExcerpts(ids.slice(0, EXCERPT_HUNKS));
  }, [anchors, lines, requestExcerpts]);
  const excerptOf = (c: Comment) => {
    const at = anchors.get(c.id);
    const body = at && (lines.get(at.hunkId) ?? excerptLines.get(at.hunkId));
    return body?.find((l) => (at!.side === "LEFT" ? l.k === "-" && l.o === at!.line : l.n === at!.line));
  };
  const published = comments.filter((c) => !c.pending);
  const where = (c: Comment) => whereabouts(c, manifest);
  const roots = comments.filter((c) => !c.parentId && (!c.pending || (c.filePath && where(c).kind === "earlier")));
  const open = roots.filter((c) => !c.resolved && c.filePath);
  type Item = { at: string; kind: "comment"; c: (typeof comments)[number] } | { at: string; kind: "review"; r: Review };
  const allItems: Item[] = [
    ...roots.map((c) => ({ at: c.createdAt, kind: "comment" as const, c })),
    ...(reviews.data ?? []).map((r) => ({ at: r.submittedAt, kind: "review" as const, r })),
  ].sort((a, b) => a.at.localeCompare(b.at));
  const items = filter === "unresolved" ? allItems.filter((it) => it.kind === "comment" && !it.c.resolved && !!it.c.filePath) : allItems;
  return (
    <div className="conversation">
      <div className="row">
        <span className="muted small">{open.length} unresolved thread{open.length === 1 ? "" : "s"}</span>
        <span className="spacer" />
        {github && (
          <button className="link small" onClick={() => sync.mutate()} disabled={sync.isPending}>
            <Icon name="refresh-cw" size={13} className={sync.isPending ? "spinning" : undefined} />
            {sync.isPending ? "Syncing…" : "Pull from GitHub"}
          </button>
        )}
      </div>
      {allItems.length > 0 && (
        <div className="conv-filters" role="group" aria-label="Filter conversation">
          <button className={`ghost small ${filter === "all" ? "active" : ""}`} aria-pressed={filter === "all"} onClick={() => setFilter("all")}>
            All ({allItems.length})
          </button>
          <button
            className={`ghost small ${filter === "unresolved" ? "active" : ""}`}
            aria-pressed={filter === "unresolved"}
            onClick={() => setFilter("unresolved")}
          >
            Unresolved ({open.length})
          </button>
        </div>
      )}
      {drafts > 0 && (
        <p className="muted small draft-note">
          {drafts} draft comment{drafts === 1 ? "" : "s"} of yours {drafts === 1 ? "is" : "are"} shown in the diff and published when you finish your
          review.
        </p>
      )}
      {sync.error && (
        <p className="field-error" role="alert">
          Couldn't pull from GitHub: {sync.error.message}
        </p>
      )}
      {allItems.length === 0 && <p className="muted small">No comments yet. Start the conversation below, or hover a line and click the + in the gutter, click its line number, or press c.</p>}
      {allItems.length > 0 && items.length === 0 && <p className="muted small">No unresolved threads.</p>}
      {items.map((it) =>
        it.kind === "review" ? (
          <div key={`r${it.r.id}`} className={`review-item rv-${it.r.state.toLowerCase()}`}>
            <Icon name={reviewIcon(it.r.state)} size={15} />
            <div>
              <strong>@{it.r.author}</strong> {reviewVerb(it.r.state)}{" "}
              <span className="muted small">
                {ago(it.r.submittedAt)} · {short(it.r.commitSha)}
              </span>{" "}
              <SyncBadge s={it.r.sync} prId={id} mine={owns(viewer, it.r.authorId)} />
            </div>
            {it.r.body && <div className="md" dangerouslySetInnerHTML={{ __html: markdown(it.r.body) }} />}
          </div>
        ) : (
          <ConversationItem
            key={it.c.id}
            c={it.c}
            where={where(it.c)}
            excerpt={excerptOf(it.c)}
            replies={published.filter((r) => r.parentId === it.c.id)}
            replying={replyingTo.has(it.c.id)}
            onReplying={(open) => toggleReply(it.c.id, open)}
            onJump={onJump}
            onResolve={onResolve}
            onReply={onReply}
          />
        ),
      )}
      <textarea
        rows={3}
        aria-label="Comment on the whole PR"
        placeholder="Comment on the whole PR…"
        value={body}
        onChange={(e) => setBody(e.target.value)}
        onKeyDown={(e) => e.key === "Enter" && (e.metaKey || e.ctrlKey) && body.trim() && !add.isPending && add.mutate()}
      />
      <div className="row-end">
        {add.error && (
          <span className="field-error spacer-right" role="alert">
            Couldn't post: {add.error.message}
          </span>
        )}
        <button className="primary" disabled={!body.trim() || add.isPending} onClick={() => add.mutate()}>
          {add.isPending ? "Posting…" : "Comment"}
        </button>
      </div>
    </div>
  );
}

function ConversationItem({
  c,
  where,
  excerpt,
  replies,
  replying,
  onReplying,
  onJump,
  onResolve,
  onReply,
}: {
  c: Comment;
  where: Whereabouts;
  excerpt?: Line;
  replies: Comment[];
  replying: boolean;
  onReplying: (open: boolean) => void;
  onJump: (f: Focus) => void;
  onResolve: (cid: number, r: boolean) => void;
  onReply: (parentId: number, body: string) => Promise<void>;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const link = useThreadLink();
  const linked = useThreadLinked(c.filePath ? c.id : undefined);
  const reveal = useDiffReveal(c.id);
  useEffect(() => {
    if (reveal > 0) ref.current?.scrollIntoView({ block: "nearest" });
  }, [reveal]);
  return (
    <div
      ref={ref}
      id={`conv-${c.id}`}
      className={["conv-item", c.resolved && "resolved", linked].filter(Boolean).join(" ")}
      aria-current={linked === "active" ? "true" : undefined}
      onPointerEnter={() => c.filePath && link?.hover(c.id)}
      onPointerLeave={() => link?.hover(null)}
    >
      {c.filePath && (
        <ConversationPlace
          path={c.filePath}
          line={c.line}
          onClick={() => {
            link?.activate(c.id, "panel");
            onJump(jumpTarget(c, where));
          }}
        />
      )}
      {excerpt && (
        <pre className={`conv-excerpt ${excerpt.k === "+" ? "add" : excerpt.k === "-" ? "del" : ""}`} aria-hidden>
          <code>{excerpt.t.trimStart()}</code>
        </pre>
      )}
      <EarlierMark c={c} where={where} />
      <CommentView c={c} onResolve={c.filePath && !c.pending ? onResolve : undefined} />
      {replies.map((r) => (
        <div key={r.id} className="reply">
          <CommentView c={r} />
        </div>
      ))}
      {c.filePath &&
        !c.pending &&
        (replying ? (
          <Composer
            draftKey={`reply:${c.id}`}
            onCancel={() => onReplying(false)}
            onSubmit={async (text) => {
              await onReply(c.id, text);
              onReplying(false);
            }}
          />
        ) : (
          <button className="reply-box" onClick={() => onReplying(true)}>
            Reply…
          </button>
        ))}
    </div>
  );
}

function ConversationPlace({ path, line, onClick }: { path: string; line?: number; onClick: () => void }) {
  const place = line ? `${path}:${line}` : path;
  const base = path.lastIndexOf("/") + 1;
  return (
    <button className="link small conv-loc" aria-label={place} title={place} onClick={onClick}>
      <Icon name="code-xml" size={13} />
      <span className="conv-path">
        {base > 0 && <span className="path-dir">{path.slice(0, base)}</span>}
        <span className="path-base">{place.slice(base)}</span>
      </span>
    </button>
  );
}

function reviewIcon(state: string): IconName {
  return state === "APPROVED" ? "circle-check" : state === "CHANGES_REQUESTED" ? "circle-x" : "message-square";
}

function reviewVerb(state: string) {
  return { APPROVED: "approved", CHANGES_REQUESTED: "requested changes", COMMENTED: "reviewed", DISMISSED: "review dismissed" }[state] ?? state.toLowerCase();
}

function BatchBar() {
  const ctx = useCommentCtx();
  const { apply } = useCommentActions();
  if (!ctx || ctx.batch.size === 0) return null;
  return (
    <div className="batch-bar" role="region" aria-label="Suggestions to commit">
      {ctx.batch.size} suggestion{ctx.batch.size > 1 ? "s" : ""} selected
      <button className="primary small" disabled={apply.isPending} onClick={() => apply.mutate([...ctx.batch.values()])}>
        Commit as one change
      </button>
      <button className="link" onClick={ctx.clearBatch}>
        Clear
      </button>
      {apply.error && <span className="warn small">{apply.error.message}</span>}
    </div>
  );
}

function PRSkeleton() {
  return (
    <div className="pr-page" aria-busy="true" aria-label="Loading pull request">
      <AppBar compact />
      <div className="pr-body">
        <div className="outline">
          <div className="pr-skeleton">
            {[70, 55, 80, 45].map((w) => (
              <span key={w} className="skeleton" style={{ width: `${w}%` }} />
            ))}
          </div>
        </div>
        <div className="pr-skeleton-canvas">
          <div className="canvas">
            <div className="doc-head">
              <span className="skeleton skeleton-eyebrow" />
              <span className="skeleton skeleton-title" />
            </div>
            <div className="doc-dock" />
            <div className="pr-skeleton">
              {[90, 75, 60].map((w) => (
                <span key={w} className="skeleton" style={{ width: `${w}%` }} />
              ))}
            </div>
            <div className="skeleton-card" />
          </div>
        </div>
      </div>
    </div>
  );
}

const SHORTCUTS: [string, [string, string][]][] = [
  [
    "Reading",
    [
      ["j / k", "Next / previous hunk"],
      ["] / [", "Next / previous file"],
      ["n / p", "Next / previous walkthrough section"],
      ["u / U", "Next / previous unresolved thread"],
      ["v", "Mark the current hunk viewed and move on"],
      ["w", "Wrap long lines"],
      ["x", "Toggle split diff"],
    ],
  ],
  [
    "Layout",
    [
      ["\\", "Show or hide the walkthrough"],
      ["s", "Show or hide the inspector (media, details, conversation)"],
      ["?", "This list"],
      ["Esc", "Close dialogs, drawers and the comment box"],
    ],
  ],
  [
    "Commenting",
    [
      ["c", "Comment on the current hunk's first changed line"],
      ["Line number", "Click (or focus + Enter on the +) to comment"],
      ["⌘/Ctrl + Enter", "Add the comment to your review"],
    ],
  ],
];

function ShortcutsDialog({ onClose }: { onClose: () => void }) {
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const prev = document.activeElement as HTMLElement | null;
    ref.current?.focus();
    return () => prev?.focus();
  }, []);
  const trapTab = (e: KeyboardEvent) => {
    if (e.key !== "Tab" || !ref.current) return;
    const items = [...ref.current.querySelectorAll<HTMLElement>('button:not(:disabled), [href], input:not(:disabled), [tabindex]:not([tabindex="-1"])')];
    const first = items[0];
    const last = items[items.length - 1];
    const at = document.activeElement;
    if (!first) e.preventDefault();
    else if (e.shiftKey ? at === first || at === ref.current : at === last) {
      e.preventDefault();
      (e.shiftKey ? last : first).focus();
    }
  };
  return (
    <div className="dialog-backdrop" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <div className="dialog" role="dialog" aria-modal="true" aria-labelledby="shortcuts-title" tabIndex={-1} ref={ref} onKeyDown={trapTab}>
        <h2 id="shortcuts-title">
          Keyboard shortcuts <span className="spacer" />
          <button className="ghost small icon" onClick={onClose} aria-label="Close">
            <Icon name="x" />
          </button>
        </h2>
        <div className="shortcut-groups">
          {SHORTCUTS.map(([group, keys]) => (
            <section key={group}>
              <h3 className="shortcut-group">{group}</h3>
              <dl className="shortcut-list">
                {keys.map(([k, what]) => (
                  <div key={k} style={{ display: "contents" }}>
                    <dt>
                      {k.split(" / ").map((part, i) => (
                        <span key={part}>
                          {i > 0 && " / "}
                          <kbd>{part}</kbd>
                        </span>
                      ))}
                    </dt>
                    <dd>{what}</dd>
                  </div>
                ))}
              </dl>
            </section>
          ))}
        </div>
      </div>
    </div>
  );
}
