package diff

import (
	"container/heap"
	"hash/maphash"
	"sort"
	"strings"
)

// Move is a block of deleted lines that reappears as added lines elsewhere in the diff.
type Move struct {
	ID    int
	Exact bool // every line matches ignoring surrounding whitespace
	// Reindent is set on exact moves whose lines differ only in leading/trailing whitespace.
	Reindent bool
	Matched  int // number of non-blank line pairs that match
	From     MoveEnd
	To       MoveEnd
}

// MoveEnd locates one side of a move: old line numbers for From, new ones for To.
type MoveEnd struct {
	Path  string
	Hunk  string
	Start int
	End   int
}

// MoveRef is a move as seen from one hunk, carried on the diff manifest.
type MoveRef struct {
	ID       int    `json:"id"`
	Dir      string `json:"dir"`   // "to": these deleted lines moved to Path:Line; "from": these added lines came from Path:Line
	Start    int    `json:"start"` // old line numbers for "to", new ones for "from"
	End      int    `json:"end"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Hunk     string `json:"hunk"`
	Exact    bool   `json:"exact,omitempty"`
	Reindent bool   `json:"reindent,omitempty"`
}

const (
	minMoveLines = 3
	// Blocks need some substance, or every run of closing braces would count as a move.
	minMoveAlnum = 10
	minMoveRatio = 0.8
	// Lines repeated more often than this (on the added side) don't seed matches; they can
	// still be part of a move found from a rarer neighbouring line.
	maxSeedFanout = 16
	// Largest gap (in non-blank lines, on either side) bridged inside a modified move.
	maxMoveGap = 3
)

type moveTok struct {
	h   uint64
	seg int32
	li  int32 // index into the hunk's Lines
}

type moveSeg struct {
	file *File
	hunk *Hunk
}

type moveSide struct {
	toks []moveTok
	segs []moveSeg
}

// piece is an exact diagonal run: del tokens [i, i+n) match add tokens [j, j+n).
type piece struct{ i, j, n int32 }

type moveCand struct {
	pieces  []piece
	matched int32
	span    int32
	score   int32 // matched lines with letters or digits; lines like "}" don't make a move longer
}

func (c *moveCand) recompute(code func(int32) bool) {
	c.matched, c.score = 0, 0
	for _, p := range c.pieces {
		c.matched += p.n
		for k := p.i; k < p.i+p.n; k++ {
			if code(k) {
				c.score++
			}
		}
	}
	c.span = chainSpan(c.pieces[0], c.pieces[len(c.pieces)-1])
}

func chainSpan(first, last piece) int32 {
	return max(last.i+last.n-first.i, last.j+last.n-first.j)
}

func similar(matched, span int32) bool {
	return float64(matched) >= minMoveRatio*float64(span)
}

func (c *moveCand) valid() bool {
	return c.matched >= minMoveLines && similar(c.matched, c.span)
}

type candHeap []*moveCand

func (h candHeap) Len() int { return len(h) }
func (h candHeap) Less(a, b int) bool {
	if h[a].score != h[b].score {
		return h[a].score > h[b].score
	}
	if h[a].matched != h[b].matched {
		return h[a].matched > h[b].matched
	}
	if h[a].span != h[b].span {
		return h[a].span < h[b].span
	}
	return h[a].pieces[0].i < h[b].pieces[0].i
}
func (h candHeap) Swap(a, b int) { h[a], h[b] = h[b], h[a] }
func (h *candHeap) Push(x any)   { *h = append(*h, x.(*moveCand)) }
func (h *candHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// detectMoves finds moved blocks, marks their lines and records them on hunks. Lines are
// compared by a hash of their trimmed text; matching is seeded from lines that are rare
// on the added side, so cost stays near-linear in the size of the diff.
func (d *Diff) detectMoves() {
	del := moveSide{toks: make([]moveTok, 0, d.Dels)}
	add := moveSide{toks: make([]moveTok, 0, d.Adds)}
	for _, f := range d.Files {
		if f.Generated || f.Binary {
			continue
		}
		for _, h := range f.Hunks {
			// A segment is a run of consecutively numbered deleted (or added) lines; context
			// lines and hunk boundaries end it. Moves never span segments.
			lastOld, lastNew := -2, -2
			for li := range h.Lines {
				l := &h.Lines[li]
				switch l.Kind {
				case " ":
					continue
				case "-":
					if l.Old != lastOld+1 {
						del.segs = append(del.segs, moveSeg{f, h})
					}
					lastOld = l.Old
				case "+":
					if l.New != lastNew+1 {
						add.segs = append(add.segs, moveSeg{f, h})
					}
					lastNew = l.New
				}
				t := strings.TrimSpace(l.Text)
				if t == "" {
					continue
				}
				side := &del
				if l.Kind == "+" {
					side = &add
				}
				side.toks = append(side.toks, moveTok{maphash.String(moveSeed, t), int32(len(side.segs) - 1), int32(li)})
			}
		}
	}
	if len(del.toks) < minMoveLines || len(add.toks) < minMoveLines {
		return
	}

	// Index added lines by hash: head[h] is the first token, next[] chains the rest.
	head := newHashIndex(len(add.toks))
	next := make([]int32, len(add.toks))
	for j := len(add.toks) - 1; j >= 0; j-- {
		c := head.slot(add.toks[j].h)
		next[j] = c.first
		c.first = int32(j)
		c.n++
	}

	sameDiag := func(i, j int32) bool {
		return i >= 0 && j >= 0 && int(i) < len(del.toks) && int(j) < len(add.toks) &&
			del.toks[i].h == add.toks[j].h
	}
	// Many seeds lie on the same diagonal; remember where each walked diagonal ends so every
	// one is walked once, keeping the total work linear in the number of matching pairs.
	type diag struct{ ds, as, off int32 }
	walked := map[diag]int32{}
	var pieces []piece
	for i := range del.toks {
		dt := del.toks[i]
		c := head.get(dt.h)
		if c == nil || c.n > maxSeedFanout {
			continue
		}
		for k := c.first; k >= 0; k = next[k] {
			at := add.toks[k]
			key := diag{dt.seg, at.seg, int32(i) - k}
			if end, ok := walked[key]; ok && int32(i) < end {
				continue
			}
			i0, j0 := int32(i), k
			for sameDiag(i0-1, j0-1) && del.toks[i0-1].seg == dt.seg && add.toks[j0-1].seg == at.seg {
				i0, j0 = i0-1, j0-1
			}
			n := int32(1)
			for sameDiag(i0+n, j0+n) && del.toks[i0+n].seg == dt.seg && add.toks[j0+n].seg == at.seg {
				n++
			}
			walked[key] = i0 + n
			pieces = append(pieces, piece{i0, j0, n})
		}
	}
	if len(pieces) == 0 {
		return
	}

	codeCache := make([]int8, len(del.toks))
	code := func(k int32) bool {
		if codeCache[k] == 0 {
			t := del.toks[k]
			codeCache[k] = 1
			if countAlnum(del.segs[t.seg].hunk.Lines[t.li].Text) > 0 {
				codeCache[k] = 2
			}
		}
		return codeCache[k] == 2
	}
	splitValid := func(ps []piece) []*moveCand { return splitValid(ps, code) }

	// Chain pieces on the same segment pair separated by small gaps into candidate moves,
	// which lets a block with a few edited, inserted or removed lines still count. A piece
	// only joins a chain that stays similar enough with it, and long pieces are also
	// candidates on their own, so a stray matching line can't drag a real block down.
	segOf := func(p piece) (int32, int32) { return del.toks[p.i].seg, add.toks[p.j].seg }
	sort.Slice(pieces, func(a, b int) bool {
		sa, ta := segOf(pieces[a])
		sb, tb := segOf(pieces[b])
		if sa != sb {
			return sa < sb
		}
		if ta != tb {
			return ta < tb
		}
		if pieces[a].i != pieces[b].i {
			return pieces[a].i < pieces[b].i
		}
		return pieces[a].j < pieces[b].j
	})
	var cands candHeap
	var open []*moveCand
	flush := func() {
		for _, c := range open {
			cands = append(cands, splitValid(c.pieces)...)
		}
		open = open[:0]
	}
	for x, p := range pieces {
		if x > 0 {
			s0, t0 := segOf(pieces[x-1])
			if s1, t1 := segOf(p); s0 != s1 || t0 != t1 {
				flush()
			}
		}
		var best *moveCand
		bestGap := int32(1 << 30)
		kept := open[:0]
		for _, c := range open {
			last := c.pieces[len(c.pieces)-1]
			gi, gj := p.i-(last.i+last.n), p.j-(last.j+last.n)
			if gi > maxMoveGap {
				cands = append(cands, splitValid(c.pieces)...)
				continue
			}
			kept = append(kept, c)
			if gi >= 0 && gj >= 0 && gj <= maxMoveGap && gi+gj < bestGap && similar(c.matched+p.n, chainSpan(c.pieces[0], p)) {
				best, bestGap = c, gi+gj
			}
		}
		open = kept
		if best != nil {
			if p.n >= minMoveLines {
				cands = append(cands, splitValid([]piece{p})...)
			}
			best.pieces = append(best.pieces, p)
			best.matched += p.n
		} else {
			open = append(open, &moveCand{pieces: []piece{p}, matched: p.n})
		}
	}
	flush()
	heap.Init(&cands)

	delUsed := make([]bool, len(del.toks))
	addUsed := make([]bool, len(add.toks))
	var accepted []*moveCand
	for cands.Len() > 0 {
		c := heap.Pop(&cands).(*moveCand)
		trimmed := make([]piece, 0, len(c.pieces))
		changed := false
		for _, p := range c.pieces {
			q := longestFree(p, delUsed, addUsed)
			if q != p {
				changed = true
			}
			if q.n > 0 {
				trimmed = append(trimmed, q)
			}
		}
		if changed {
			for _, nc := range splitValid(trimmed) {
				heap.Push(&cands, nc)
			}
			continue
		}
		// Unmatched lines between pieces join the move too, so they must be free as well.
		if cut := blockedGap(c.pieces, delUsed, addUsed); cut > 0 {
			for _, nc := range append(splitValid(c.pieces[:cut]), splitValid(c.pieces[cut:])...) {
				heap.Push(&cands, nc)
			}
			continue
		}
		alnum := 0
		for _, p := range c.pieces {
			for k := p.i; k < p.i+p.n; k++ {
				t := del.toks[k]
				alnum += countAlnum(del.segs[t.seg].hunk.Lines[t.li].Text)
			}
		}
		if alnum < minMoveAlnum {
			continue
		}
		first, last := c.pieces[0], c.pieces[len(c.pieces)-1]
		for k := first.i; k < last.i+last.n; k++ {
			delUsed[k] = true
		}
		for k := first.j; k < last.j+last.n; k++ {
			addUsed[k] = true
		}
		accepted = append(accepted, c)
	}
	sort.Slice(accepted, func(a, b int) bool { return accepted[a].pieces[0].i < accepted[b].pieces[0].i })

	for n, c := range accepted {
		first, last := c.pieces[0], c.pieces[len(c.pieces)-1]
		dt0, dt1 := del.toks[first.i], del.toks[last.i+last.n-1]
		at0, at1 := add.toks[first.j], add.toks[last.j+last.n-1]
		ds, as := del.segs[dt0.seg], add.segs[at0.seg]
		m := &Move{
			ID:      n + 1,
			Exact:   len(c.pieces) == 1 && c.matched == c.span,
			Matched: int(c.matched),
			From:    MoveEnd{Path: ds.file.Path, Hunk: ds.hunk.ID, Start: ds.hunk.Lines[dt0.li].Old, End: ds.hunk.Lines[dt1.li].Old},
			To:      MoveEnd{Path: as.file.Path, Hunk: as.hunk.ID, Start: as.hunk.Lines[at0.li].New, End: as.hunk.Lines[at1.li].New},
		}
		if m.Exact {
			for k := int32(0); k < first.n; k++ {
				if ds.hunk.Lines[del.toks[first.i+k].li].Text != as.hunk.Lines[add.toks[first.j+k].li].Text {
					m.Reindent = true
					break
				}
			}
		}
		// Only matching lines are marked, so edits inside a modified move still read as changes.
		for _, p := range c.pieces {
			markMove(ds.hunk, "-", del.toks[p.i].li, del.toks[p.i+p.n-1].li, m.ID)
			markMove(as.hunk, "+", add.toks[p.j].li, add.toks[p.j+p.n-1].li, m.ID)
		}
		ds.hunk.Moves = append(ds.hunk.Moves, MoveRef{ID: m.ID, Dir: "to", Start: m.From.Start, End: m.From.End, Path: m.To.Path, Line: m.To.Start, Hunk: m.To.Hunk, Exact: m.Exact, Reindent: m.Reindent})
		as.hunk.Moves = append(as.hunk.Moves, MoveRef{ID: m.ID, Dir: "from", Start: m.To.Start, End: m.To.End, Path: m.From.Path, Line: m.From.Start, Hunk: m.From.Hunk, Exact: m.Exact, Reindent: m.Reindent})
		d.Moves = append(d.Moves, m)
	}
	for _, f := range d.Files {
		for _, h := range f.Hunks {
			if len(h.Moves) > 1 {
				sort.Slice(h.Moves, func(a, b int) bool { return h.Moves[a].Start < h.Moves[b].Start })
			}
		}
	}
}

// splitValid breaks a chain wherever consecutive pieces are too far apart (or out of
// order, after trimming) and returns the parts that qualify as moves.
func splitValid(ps []piece, code func(int32) bool) []*moveCand {
	var out []*moveCand
	start := 0
	emit := func(end int) {
		// A lone matching line at either end is likely coincidence ("}", "return nil"); only
		// bridge edits that have real matches on both sides.
		for end-start > 1 && ps[start].n < 2 {
			start++
		}
		for end-start > 1 && ps[end-1].n < 2 {
			end--
		}
		if end <= start {
			return
		}
		c := &moveCand{pieces: append([]piece(nil), ps[start:end]...)}
		c.recompute(code)
		if c.valid() {
			out = append(out, c)
		}
	}
	for k := 1; k < len(ps); k++ {
		a, b := ps[k-1], ps[k]
		gi, gj := b.i-(a.i+a.n), b.j-(a.j+a.n)
		if gi < 0 || gj < 0 || gi > maxMoveGap || gj > maxMoveGap {
			emit(k)
			start = k
		}
	}
	emit(len(ps))
	return out
}

func markMove(h *Hunk, kind string, from, to int32, id int) {
	for li := from; li <= to; li++ {
		if l := &h.Lines[li]; l.Kind == kind {
			l.Move = int32(id)
		}
	}
}

// blockedGap returns the index of the first piece whose preceding gap contains a claimed line.
func blockedGap(ps []piece, delUsed, addUsed []bool) int {
	for x := 1; x < len(ps); x++ {
		q, p := ps[x-1], ps[x]
		if anyUsed(delUsed, q.i+q.n, p.i) || anyUsed(addUsed, q.j+q.n, p.j) {
			return x
		}
	}
	return 0
}

func anyUsed(used []bool, from, to int32) bool {
	for k := from; k < to; k++ {
		if used[k] {
			return true
		}
	}
	return false
}

// longestFree returns the longest sub-run of p whose lines on both sides are unclaimed.
func longestFree(p piece, delUsed, addUsed []bool) piece {
	best := piece{p.i, p.j, 0}
	run := int32(0)
	for k := int32(0); k < p.n; k++ {
		if delUsed[p.i+k] || addUsed[p.j+k] {
			run = 0
			continue
		}
		run++
		if run > best.n {
			best = piece{p.i + k - run + 1, p.j + k - run + 1, run}
		}
	}
	return best
}

var moveSeed = maphash.MakeSeed()

type hashChain struct {
	h     uint64
	first int32 // first added token with this hash, -1 for an empty slot
	n     int32
}

// hashIndex is an open-addressing table from line hash to its chain of added tokens.
// It is noticeably faster than a Go map at this size because hashes are already uniform.
type hashIndex struct {
	slots []hashChain
	mask  uint64
}

func newHashIndex(n int) *hashIndex {
	size := 16
	for size < 2*n {
		size <<= 1
	}
	slots := make([]hashChain, size)
	for i := range slots {
		slots[i].first = -1
	}
	return &hashIndex{slots, uint64(size - 1)}
}

func (x *hashIndex) slot(h uint64) *hashChain {
	for i := h & x.mask; ; i = (i + 1) & x.mask {
		c := &x.slots[i]
		if c.first < 0 {
			c.h = h
			return c
		}
		if c.h == h {
			return c
		}
	}
}

func (x *hashIndex) get(h uint64) *hashChain {
	for i := h & x.mask; ; i = (i + 1) & x.mask {
		c := &x.slots[i]
		if c.first < 0 {
			return nil
		}
		if c.h == h {
			return c
		}
	}
}

func countAlnum(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80 {
			n++
		}
	}
	return n
}
