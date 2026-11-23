package api

import (
	"container/list"
	"context"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

type Placement struct {
	Revision    string  `json:"revision"`
	Path        string  `json:"path,omitempty"`
	Line        int     `json:"line,omitempty"`
	Side        string  `json:"side,omitempty"`
	Reason      string  `json:"reason,omitempty"`
	WrittenText *string `json:"writtenText,omitempty"`
}

const (
	placementBudget       = 16
	placedFilesRemembered = 512
)

const (
	placeChanged     = "changed"
	placeFileGone    = "file_gone"
	placeLeftSide    = "left_side"
	placeNotPlaced   = "not_placed"
	placeUnavailable = "unavailable"
)

type placer struct {
	s      *Server
	ctx    context.Context
	repo   Repo
	mirror *gitx.Mirror
	head   string
	budget int
	diffs  map[string]*diff.Diff
	failed map[string]bool
}

type pendingText struct {
	c    *Comment
	rev  string
	path string
	line int
}

func (s *Server) placeComments(ctx context.Context, p PR, repo Repo, cs []Comment) {
	if p.HeadSHA == "" {
		return
	}
	m, merr := s.mirror(repo)
	pl := &placer{s: s, ctx: ctx, repo: repo, mirror: m, head: p.HeadSHA, budget: placementBudget, diffs: map[string]*diff.Diff{}, failed: map[string]bool{}}
	var texts []pendingText
	for i := range cs {
		c := &cs[i]
		if c.ParentID > 0 || c.FilePath == "" || c.Line <= 0 || c.CommitSHA == "" || c.CommitSHA == p.HeadSHA {
			continue
		}
		if merr != nil {
			c.Placement = &Placement{Revision: p.HeadSHA, Reason: placeUnavailable}
			continue
		}
		pc, t := pl.place(*c)
		c.Placement = pc
		if t != nil {
			t.c = c
			texts = append(texts, *t)
		}
	}
	for _, t := range texts {
		if text, ok := pl.lineText(t.rev, t.path, t.line); ok {
			t.c.Placement.WrittenText = &text
		}
	}
}

func (pl *placer) place(c Comment) (*Placement, *pendingText) {
	if c.Side == "LEFT" {
		return &Placement{Revision: pl.head, Reason: placeLeftSide}, nil
	}
	d, reason := pl.diff(c.CommitSHA)
	if d == nil {
		return &Placement{Revision: pl.head, Reason: reason}, nil
	}
	m := mapLine(d, c.FilePath, c.Line)
	if m.reason != "" {
		out := &Placement{Revision: pl.head, Path: m.path, Reason: m.reason, WrittenText: m.text}
		if m.text == nil && m.reason != placeUnavailable {
			return out, &pendingText{rev: c.CommitSHA, path: c.FilePath, line: c.Line}
		}
		return out, nil
	}
	out := &Placement{Revision: pl.head, Path: m.path, Line: m.line, Side: "RIGHT", WrittenText: m.text}
	if m.text == nil {
		return out, &pendingText{rev: pl.head, path: m.path, line: m.line}
	}
	return out, nil
}

func (pl *placer) diff(rev string) (*diff.Diff, string) {
	if d, ok := pl.diffs[rev]; ok {
		return d, ""
	}
	if pl.failed[rev] {
		return nil, placeUnavailable
	}
	if d, ok := pl.s.Cache.Peek(repoCacheKey(pl.repo)+":"+rev, pl.head); ok {
		pl.diffs[rev] = d
		return d, ""
	}
	if pl.budget <= 0 {
		return nil, placeNotPlaced
	}
	pl.budget--
	d, err := pl.s.diffFor(pl.ctx, pl.repo, rev, pl.head)
	if err != nil {
		pl.failed[rev] = true
		return nil, placeUnavailable
	}
	pl.diffs[rev] = d
	return d, ""
}

func (pl *placer) lineText(rev, path string, line int) (string, bool) {
	key := repoCacheKey(pl.repo) + ":" + rev + ":" + path
	lines, ok := placedFiles.get(key)
	if !ok {
		if pl.budget <= 0 {
			return "", false
		}
		pl.budget--
		var err error
		if lines, err = pl.mirror.FileLines(pl.ctx, rev, path, 1, 1<<30); err != nil {
			return "", false
		}
		placedFiles.put(key, lines)
	}
	if line < 1 || line > len(lines) {
		return "", false
	}
	return lines[line-1], true
}

type mappedLine struct {
	path   string
	line   int
	reason string
	text   *string
}

func mapLine(d *diff.Diff, path string, line int) mappedLine {
	m := followLine(d, path, line)
	for _, p := range []string{path, m.path} {
		if !utf8.ValidString(p) || strings.ContainsRune(p, utf8.RuneError) {
			return mappedLine{reason: placeUnavailable}
		}
	}
	return m
}

func followLine(d *diff.Diff, path string, line int) mappedLine {
	for _, f := range d.Files {
		old := f.Path
		if f.OldPath != "" {
			old = f.OldPath
		}
		if old != path || f.Status == "added" {
			continue
		}
		if f.Status == "deleted" {
			return mappedLine{reason: placeFileGone, text: removedText(f, line)}
		}
		if f.Binary {
			return mappedLine{path: f.Path, reason: placeChanged}
		}
		offset := 0
		for _, h := range f.Hunks {
			first := h.OldStart
			if h.OldLines == 0 {
				first = h.OldStart + 1
			}
			if line < first {
				return mappedLine{path: f.Path, line: line + offset}
			}
			if h.OldLines > 0 && line < h.OldStart+h.OldLines {
				for _, l := range h.Lines {
					if l.Old != line || l.Kind == "+" {
						continue
					}
					t := l.Text
					if l.Kind == " " {
						return mappedLine{path: f.Path, line: l.New, text: &t}
					}
					return mappedLine{path: f.Path, reason: placeChanged, text: &t}
				}
				return mappedLine{path: f.Path, reason: placeChanged}
			}
			offset += h.NewLines - h.OldLines
		}
		return mappedLine{path: f.Path, line: line + offset}
	}
	return mappedLine{path: path, line: line}
}

func removedText(f *diff.File, line int) *string {
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			if l.Kind == "-" && l.Old == line {
				t := l.Text
				return &t
			}
		}
	}
	return nil
}

type fileLines struct {
	mu    sync.Mutex
	ll    *list.List
	items map[string]*list.Element
}

type fileLinesEntry struct {
	key   string
	lines []string
}

var placedFiles = &fileLines{ll: list.New(), items: map[string]*list.Element{}}

func (f *fileLines) get(key string) ([]string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	el, ok := f.items[key]
	if !ok {
		return nil, false
	}
	f.ll.MoveToFront(el)
	return el.Value.(*fileLinesEntry).lines, true
}

func (f *fileLines) put(key string, lines []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if el, ok := f.items[key]; ok {
		f.ll.MoveToFront(el)
		return
	}
	f.items[key] = f.ll.PushFront(&fileLinesEntry{key, lines})
	for f.ll.Len() > placedFilesRemembered {
		old := f.ll.Back()
		f.ll.Remove(old)
		delete(f.items, old.Value.(*fileLinesEntry).key)
	}
}
