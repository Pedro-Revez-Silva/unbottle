package api

import (
	"context"
	"encoding/json"
	"path"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

const maxPinLookups = 4096

type lineLink struct {
	FilePath string `json:"filePath"`
	Line     int    `json:"line"`
}

func (l lineLink) linksLine() bool {
	return l.Line > 0 && l.FilePath != "" && path.Clean(l.FilePath) == l.FilePath && !path.IsAbs(l.FilePath) &&
		l.FilePath != ".." && !strings.HasPrefix(l.FilePath, "../") && !strings.ContainsAny(l.FilePath, "\n\r")
}

func diagramLineLinks(raw json.RawMessage) []lineLink {
	var d struct {
		Steps []lineLink `json:"steps"`
	}
	if json.Unmarshal(raw, &d) != nil {
		return nil
	}
	return d.Steps
}

func (s *Server) pinPlacedDiagramSteps(ctx context.Context, repo Repo, p PR, ms []Media) {
	var placed []*Media
	for i := range ms {
		if ms[i].Kind == "diagram" && ms[i].Placement != nil {
			placed = append(placed, &ms[i])
		}
	}
	if len(placed) == 0 || !gitx.IsSHA(p.HeadSHA) {
		return
	}
	heads, ok := s.recordedHeads(ctx, p, placed)
	if !ok {
		return
	}
	links := make([][]lineLink, len(placed))
	var paths []string
	seen := map[string]bool{}
	for i, x := range placed {
		links[i] = diagramLineLinks(x.Diagram)
		for _, l := range links[i] {
			if l.linksLine() && !seen[l.FilePath] {
				seen[l.FilePath] = true
				paths = append(paths, l.FilePath)
			}
		}
	}
	unchanged := map[string]bool{}
	if len(paths) > 0 {
		var confirmed bool
		if unchanged, confirmed = s.unchangedInEveryHead(ctx, repo, p.HeadSHA, heads, paths); !confirmed {
			return
		}
	}
	for i, x := range placed {
		pinned := []int{}
		for j, l := range links[i] {
			if l.linksLine() && unchanged[l.FilePath] {
				pinned = append(pinned, j)
			}
		}
		x.PinnedSteps = &pinned
	}
}

func (s *Server) recordedHeads(ctx context.Context, p PR, placed []*Media) ([]string, bool) {
	rows, err := s.DB.QueryContext(ctx, `SELECT head_sha FROM revisions WHERE pr_id=?`, p.ID)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	seen := map[string]bool{p.HeadSHA: true}
	var heads []string
	add := func(sha string) bool {
		if sha == "" || seen[sha] {
			return true
		}
		seen[sha] = true
		heads = append(heads, sha)
		return gitx.IsSHA(sha)
	}
	for rows.Next() {
		var sha string
		if rows.Scan(&sha) != nil || !add(sha) {
			return nil, false
		}
	}
	if rows.Err() != nil {
		return nil, false
	}
	for _, x := range placed {
		if !add(x.HeadSHA) {
			return nil, false
		}
	}
	return heads, true
}

func (s *Server) unchangedInEveryHead(ctx context.Context, repo Repo, head string, heads, paths []string) (map[string]bool, bool) {
	commits := append([]string{head}, heads...)
	if len(commits)*(len(paths)+1) > maxPinLookups {
		return nil, false
	}
	m, err := s.mirror(repo)
	if err != nil {
		return nil, false
	}
	specs := append([]string{}, commits...)
	for _, file := range paths {
		for _, c := range commits {
			specs = append(specs, c+":"+file)
		}
	}
	objects, err := m.Objects(ctx, specs)
	if err != nil {
		return nil, false
	}
	for _, o := range objects[:len(commits)] {
		if o.Type != "commit" {
			return nil, false
		}
	}
	unchanged := map[string]bool{}
	for i, file := range paths {
		at := objects[len(commits)*(i+1) : len(commits)*(i+2)]
		same := at[0].Type == "blob"
		for _, o := range at[1:] {
			if o.Type != "" && (o.Type != "blob" || o.ID != at[0].ID) {
				same = false
			}
		}
		unchanged[file] = same
	}
	return unchanged, true
}
