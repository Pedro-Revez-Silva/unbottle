package api

import (
	"context"
	"log/slog"
	"time"
)

const (
	prStatsTimeout        = 2 * time.Second
	prStatsBackfillLimit  = 20
	prStatsBackfillBudget = 5 * time.Second
)

type storedPRStats struct {
	files, adds, dels int
	sha               string
}

type statsBackfill struct {
	pr     PR
	repoID int64
}

func (p *PR) statsStored() bool {
	return p.HeadSHA != "" && p.stored.sha == p.HeadSHA
}

func (p *PR) applyStoredStats(st *PRStats) bool {
	if !p.statsStored() {
		return false
	}
	st.Files, st.Adds, st.Dels = p.stored.files, p.stored.adds, p.stored.dels
	return true
}

func (p *PR) statsMissing() bool {
	return p.MergeBase != "" && p.HeadSHA != "" && !p.statsStored()
}

func (s *Server) savePRStats(ctx context.Context, prID int64, mergeBase, headSHA string, files, adds, dels int) {
	if headSHA == "" {
		return
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE prs SET stats_files=?, stats_adds=?, stats_dels=?, stats_sha=? WHERE id=? AND head_sha=? AND merge_base=?`,
		files, adds, dels, headSHA, prID, headSHA, mergeBase); err != nil {
		slog.WarnContext(ctx, "saving PR diff stats", "pr", prID, "err", err)
	}
}

func (s *Server) saveFullDiffStats(ctx context.Context, p PR, from, to string, files, adds, dels int) {
	if p.HeadSHA == "" || from != p.MergeBase || to != p.HeadSHA {
		return
	}
	if p.stored == (storedPRStats{files, adds, dels, p.HeadSHA}) {
		return
	}
	s.savePRStats(ctx, p.ID, p.MergeBase, p.HeadSHA, files, adds, dels)
}

func (s *Server) computePRStats(ctx context.Context, p *PR, repo Repo) {
	ctx, cancel := context.WithTimeout(ctx, prStatsTimeout)
	defer cancel()
	m, err := s.mirror(repo)
	if err != nil {
		slog.WarnContext(ctx, "counting PR diff stats", "pr", p.ID, "err", err)
		return
	}
	files, adds, dels, err := m.DiffNumstat(ctx, p.MergeBase, p.HeadSHA)
	if err != nil {
		slog.WarnContext(ctx, "counting PR diff stats", "pr", p.ID, "err", err)
		return
	}
	p.stored = storedPRStats{files, adds, dels, p.HeadSHA}
	s.savePRStats(ctx, p.ID, p.MergeBase, p.HeadSHA, files, adds, dels)
}

func (s *Server) ensurePRStats(ctx context.Context, id int64) {
	p, repo, err := s.loadPR(ctx, id)
	if err != nil || !p.statsMissing() {
		return
	}
	s.computePRStats(ctx, &p, repo)
}

func (s *Server) backfillPRStats(ctx context.Context, missing []statsBackfill) {
	if len(missing) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, prStatsBackfillBudget)
	defer cancel()
	repos := map[int64]Repo{}
	for _, b := range missing[:min(len(missing), prStatsBackfillLimit)] {
		if ctx.Err() != nil {
			return
		}
		repo, found := repos[b.repoID]
		if !found {
			var err error
			if repo, err = s.loadRepo(ctx, "id=?", b.repoID); err != nil {
				slog.WarnContext(ctx, "loading a repository for PR diff stats", "repo", b.repoID, "err", err)
				continue
			}
			repos[b.repoID] = repo
		}
		s.computePRStats(ctx, &b.pr, repo)
		b.pr.applyStoredStats(b.pr.Stats)
	}
}
