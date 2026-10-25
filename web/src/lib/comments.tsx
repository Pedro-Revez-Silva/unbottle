import { useMutation, useQueryClient } from "@tanstack/react-query";
import { createContext, useContext, useState, type ReactNode } from "react";
import { api } from "./api";

// Comment actions shared by every comment view on a PR page, so threads in the diff and
// in the conversation tab behave the same without prop drilling.
type Ctx = {
  prId: number;
  me: number; // the viewer's user ID (see owns)
  isAuthor: boolean; // the viewer authored the PR (they may resolve any thread on it)
  canApply: boolean;
  applyHint: string; // why suggestions can't be committed here, when canApply is false
  canResolveAny: boolean; // write access: resolve threads started by anyone
  // Unsent comment text by composer (see PRPage): survives virtualized rows unmounting.
  drafts: Map<string, string>;
  batch: Map<string, { commentId: number; index: number }>;
  toggleBatch: (commentId: number, index: number) => void;
  clearBatch: () => void;
};

const CommentCtx = createContext<Ctx | null>(null);

export function CommentProvider({
  prId,
  me,
  isAuthor,
  canApply,
  applyHint,
  canResolveAny,
  drafts,
  children,
}: {
  prId: number;
  me: number;
  isAuthor: boolean;
  canApply: boolean;
  applyHint: string;
  canResolveAny: boolean;
  drafts: Map<string, string>;
  children: ReactNode;
}) {
  const [batch, setBatch] = useState<Map<string, { commentId: number; index: number }>>(() => new Map());
  return (
    <CommentCtx.Provider
      value={{
        prId,
        me,
        isAuthor,
        canApply,
        applyHint,
        canResolveAny,
        drafts,
        batch,
        toggleBatch: (commentId, index) =>
          setBatch((b) => {
            const n = new Map(b);
            const k = `${commentId}:${index}`;
            n.has(k) ? n.delete(k) : n.set(k, { commentId, index });
            return n;
          }),
        clearBatch: () => setBatch(new Map()),
      }}
    >
      {children}
    </CommentCtx.Provider>
  );
}

export function useCommentCtx() {
  return useContext(CommentCtx);
}

export function useCommentActions() {
  const ctx = useCommentCtx();
  const qc = useQueryClient();
  const refresh = () => {
    if (!ctx) return;
    qc.invalidateQueries({ queryKey: ["comments", ctx.prId] });
  };
  const edit = useMutation({ mutationFn: ({ id, body }: { id: number; body: string }) => api.editComment(id, body), onSuccess: refresh });
  const del = useMutation({ mutationFn: (id: number) => api.deleteComment(id), onSuccess: refresh });
  const apply = useMutation({
    mutationFn: (items: { commentId: number; index: number }[]) => api.applySuggestions(ctx!.prId, items),
    onSuccess: () => {
      refresh();
      ctx?.clearBatch();
      qc.invalidateQueries({ queryKey: ["pr", ctx!.prId] });
    },
  });
  return { edit, del, apply };
}
