package api

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"
)

const (
	prStatsTimeout        = 2 * time.Second
	prStatsBackfillLimit  = 20
	prStatsBackfillBudget = 5 * time.Second
	prStatsRetryCooldown  = 2 * time.Minute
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

func statsCooldownKey(prID int64, mergeBase, headSHA string) string {
	return fmt.Sprintf("%d:%s:%s", prID, mergeBase, headSHA)
}

func (s *Server) statsFailedAt(p PR) (time.Time, bool) {
	v, ok := s.statsCooldown.Load(statsCooldownKey(p.ID, p.MergeBase, p.HeadSHA))
	if !ok {
		return time.Time{}, false
	}
	at, ok := v.(time.Time)
	return at, ok
}

func (s *Server) statsCoolingDown(p PR) bool {
	at, ok := s.statsFailedAt(p)
	return ok && time.Since(at) < prStatsRetryCooldown
}

func (s *Server) computePRStats(parent context.Context, p *PR, repo Repo) bool {
	key := statsCooldownKey(p.ID, p.MergeBase, p.HeadSHA)
	ctx, cancel := context.WithTimeout(parent, prStatsTimeout)
	defer cancel()
	m, err := s.mirror(repo)
	if err != nil {
		if parent.Err() == nil {
			s.statsCooldown.Store(key, time.Now())
		}
		slog.WarnContext(ctx, "counting PR diff stats", "pr", p.ID, "err", err)
		return false
	}
	files, adds, dels, err := m.DiffNumstat(ctx, p.MergeBase, p.HeadSHA)
	if err != nil {
		if parent.Err() == nil {
			s.statsCooldown.Store(key, time.Now())
		}
		slog.WarnContext(ctx, "counting PR diff stats", "pr", p.ID, "err", err)
		return false
	}
	s.statsCooldown.Delete(key)
	p.stored = storedPRStats{files, adds, dels, p.HeadSHA}
	s.savePRStats(ctx, p.ID, p.MergeBase, p.HeadSHA, files, adds, dels)
	return true
}

func (s *Server) ensurePRStats(ctx context.Context, id int64) {
	p, repo, err := s.loadPR(ctx, id)
	if err != nil || !p.statsMissing() {
		return
	}
	s.computePRStats(ctx, &p, repo)
}

func (s *Server) ensurePRStatsBatch(ctx context.Context, ids []int64) {
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, prStatsBackfillBudget)
	defer cancel()
	tried := 0
	for _, id := range ids {
		if ctx.Err() != nil || tried >= prStatsBackfillLimit {
			return
		}
		p, repo, err := s.loadPR(ctx, id)
		if err != nil || !p.statsMissing() || s.statsCoolingDown(p) {
			continue
		}
		tried++
		s.computePRStats(ctx, &p, repo)
	}
}

func (s *Server) backfillPRStats(ctx context.Context, missing []statsBackfill) {
	if len(missing) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, prStatsBackfillBudget)
	defer cancel()
	ordered := append([]statsBackfill(nil), missing...)
	sort.SliceStable(ordered, func(i, j int) bool {
		ai, hi := s.statsFailedAt(ordered[i].pr)
		aj, hj := s.statsFailedAt(ordered[j].pr)
		if hi != hj {
			return !hi
		}
		if hi && !ai.Equal(aj) {
			return ai.Before(aj)
		}
		return false
	})
	repos := map[int64]Repo{}
	tried := 0
	for _, b := range ordered {
		if ctx.Err() != nil || tried >= prStatsBackfillLimit {
			return
		}
		if s.statsCoolingDown(b.pr) {
			continue
		}
		tried++
		repo, found := repos[b.repoID]
		if !found {
			var err error
			if repo, err = s.loadRepo(ctx, "id=?", b.repoID); err != nil {
				if ctx.Err() == nil {
					s.statsCooldown.Store(statsCooldownKey(b.pr.ID, b.pr.MergeBase, b.pr.HeadSHA), time.Now())
				}
				slog.WarnContext(ctx, "loading a repository for PR diff stats", "repo", b.repoID, "err", err)
				continue
			}
			repos[b.repoID] = repo
		}
		s.computePRStats(ctx, &b.pr, repo)
		b.pr.applyStoredStats(b.pr.Stats)
	}
}
