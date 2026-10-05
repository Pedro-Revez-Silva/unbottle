package diff

import (
	"bufio"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"path"
	"strconv"
	"strings"
)

type LineKind byte

const (
	Context LineKind = ' '
	Add     LineKind = '+'
	Del     LineKind = '-'
)

type Line struct {
	Kind  string `json:"k"` // " ", "+", "-"
	Old   int    `json:"o,omitempty"`
	New   int    `json:"n,omitempty"`
	Text  string `json:"t"`
	NoEOL bool   `json:"noeol,omitempty"`
	Move  int32  `json:"m,omitempty"` // ID of the moved block this line belongs to
}

type Hunk struct {
	ID       string    `json:"id"`
	OldStart int       `json:"oldStart"`
	OldLines int       `json:"oldLines"`
	NewStart int       `json:"newStart"`
	NewLines int       `json:"newLines"`
	Header   string    `json:"header"`
	Adds     int       `json:"adds"`
	Dels     int       `json:"dels"`
	Count    int       `json:"count"` // number of lines, so clients can size rows before loading them
	Moves    []MoveRef `json:"moves,omitempty"`
	Lines    []Line    `json:"lines,omitempty"`
}

type File struct {
	Path      string  `json:"path"`
	OldPath   string  `json:"oldPath,omitempty"`
	Status    string  `json:"status"` // added | deleted | modified | renamed
	Binary    bool    `json:"binary,omitempty"`
	Generated bool    `json:"generated,omitempty"`
	Adds      int     `json:"adds"`
	Dels      int     `json:"dels"`
	Hunks     []*Hunk `json:"hunks"`
}

type Diff struct {
	From  string  `json:"from"`
	To    string  `json:"to"`
	Files []*File `json:"files"`
	Adds  int     `json:"adds"`
	Dels  int     `json:"dels"`
	Moves []*Move `json:"-"`

	hunks    map[string]*Hunk
	hunkFile map[string]string
	files    map[string]*File
}

func (d *Diff) Hunk(id string) *Hunk      { return d.hunks[id] }
func (d *Diff) File(p string) *File       { return d.files[p] }
func (d *Diff) HunkFile(id string) string { return d.hunkFile[id] }

// Parse reads `git diff` output. It is streaming and line-oriented, so memory is
// proportional to the diff itself rather than to repository size.
func Parse(r io.Reader) (*Diff, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	d := &Diff{hunks: map[string]*Hunk{}, hunkFile: map[string]string{}, files: map[string]*File{}}
	var f *File
	var h *Hunk
	var oldN, newN int

	finishFile := func() {
		if f == nil {
			return
		}
		if f.Path == "" {
			f.Path = f.OldPath
		}
		if f.Status == "" {
			if f.OldPath != "" && f.OldPath != f.Path {
				f.Status = "renamed"
			} else {
				f.Status = "modified"
			}
		}
		if f.Status != "renamed" {
			f.OldPath = ""
		}
		for _, hk := range f.Hunks {
			hk.Count = len(hk.Lines)
			id := hunkID(f.Path, hk)
			// Identical changes in one file would collide; suffix keeps IDs unique and stable.
			for n := 2; d.hunks[id] != nil; n++ {
				id = hunkID(f.Path, hk) + "-" + strconv.Itoa(n)
			}
			hk.ID = id
			d.hunks[id] = hk
			d.hunkFile[id] = f.Path
		}
		d.files[f.Path] = f
		f.Generated = f.Generated || IsGenerated(f.Path)
		d.Adds += f.Adds
		d.Dels += f.Dels
		d.Files = append(d.Files, f)
		f, h = nil, nil
	}

	for sc.Scan() {
		line := sc.Text()
		if h != nil && len(line) > 0 && line[0] == '\\' {
			// "\ No newline at end of file" may follow the last line of a hunk.
			if n := len(h.Lines); n > 0 {
				h.Lines[n-1].NoEOL = true
			}
			continue
		}
		if h != nil && (oldN > 0 || newN > 0) {
			// Inside a hunk body: consume lines until the header-declared counts are met.
			k := byte(' ')
			text := ""
			if len(line) > 0 {
				k, text = line[0], line[1:]
			}
			switch k {
			case '+':
				h.Lines = append(h.Lines, Line{Kind: "+", New: h.NewStart + h.NewLines - newN, Text: text})
				newN--
				h.Adds++
				f.Adds++
			case '-':
				h.Lines = append(h.Lines, Line{Kind: "-", Old: h.OldStart + h.OldLines - oldN, Text: text})
				oldN--
				h.Dels++
				f.Dels++
			default:
				h.Lines = append(h.Lines, Line{Kind: " ", Old: h.OldStart + h.OldLines - oldN, New: h.NewStart + h.NewLines - newN, Text: text})
				oldN--
				newN--
			}
			if !f.Generated && len(f.Hunks) == 1 && len(h.Lines) <= 5 && k == '+' && strings.Contains(text, "DO NOT EDIT") {
				f.Generated = true
			}
			continue
		}

		switch {
		case strings.HasPrefix(line, "diff --git "):
			finishFile()
			f = &File{Hunks: []*Hunk{}}
			a, b := splitGitHeader(line[len("diff --git "):])
			f.OldPath, f.Path = a, b
		case f == nil:
			continue
		case strings.HasPrefix(line, "new file mode"):
			f.Status = "added"
		case strings.HasPrefix(line, "deleted file mode"):
			f.Status = "deleted"
		case strings.HasPrefix(line, "rename from "):
			f.OldPath = unquote(line[len("rename from "):])
			f.Status = "renamed"
		case strings.HasPrefix(line, "rename to "):
			f.Path = unquote(line[len("rename to "):])
			f.Status = "renamed"
		case strings.HasPrefix(line, "Binary files "):
			f.Binary = true
		case strings.HasPrefix(line, "--- "):
			if p := stripPrefix(line[4:], "a/"); p != "" {
				f.OldPath = p
			}
		case strings.HasPrefix(line, "+++ "):
			if p := stripPrefix(line[4:], "b/"); p != "" {
				f.Path = p
			} else if f.Status == "deleted" {
				f.Path = f.OldPath
			}
		case strings.HasPrefix(line, "@@ "):
			h = parseHunkHeader(line)
			if h == nil {
				continue
			}
			f.Hunks = append(f.Hunks, h)
			oldN, newN = h.OldLines, h.NewLines
		}
	}
	finishFile()
	if err := sc.Err(); err != nil {
		return d, err
	}
	d.detectMoves()
	return d, nil
}

func parseHunkHeader(line string) *Hunk {
	// @@ -a,b +c,d @@ section
	end := strings.Index(line[3:], " @@")
	if end < 0 {
		return nil
	}
	ranges := strings.Fields(line[3 : 3+end])
	if len(ranges) != 2 {
		return nil
	}
	h := &Hunk{Header: strings.TrimSpace(line[3+end+3:]), Lines: []Line{}}
	h.OldStart, h.OldLines = parseRange(ranges[0][1:])
	h.NewStart, h.NewLines = parseRange(ranges[1][1:])
	return h
}

func parseRange(s string) (int, int) {
	start, count, found := strings.Cut(s, ",")
	a, _ := strconv.Atoi(start)
	if !found {
		return a, 1
	}
	b, _ := strconv.Atoi(count)
	return a, b
}

// hunkID hashes the file path and changed lines (not line numbers), so a hunk keeps its ID
// when unrelated edits shift it. This lets walkthrough assignments survive new pushes.
func hunkID(p string, h *Hunk) string {
	s := sha1.New()
	io.WriteString(s, p)
	s.Write([]byte{0})
	for _, l := range h.Lines {
		if l.Kind != " " {
			io.WriteString(s, l.Kind)
			io.WriteString(s, l.Text)
			s.Write([]byte{'\n'})
		}
	}
	if len(h.Lines) == 0 {
		io.WriteString(s, h.Header)
	}
	return hex.EncodeToString(s.Sum(nil))[:16]
}

func splitGitHeader(s string) (string, string) {
	if strings.HasPrefix(s, `"`) {
		// Quoted paths: "a/x" "b/y"
		if i := strings.Index(s[1:], `" `); i >= 0 {
			return stripPrefix(s[:i+2], "a/"), stripPrefix(s[i+3:], "b/")
		}
	}
	// Unquoted: paths are equal for non-renames, so split at the midpoint.
	if n := len(s); n%2 == 1 {
		a, b := s[:n/2], s[n/2+1:]
		if strings.HasPrefix(a, "a/") && strings.HasPrefix(b, "b/") && a[2:] == b[2:] {
			return a[2:], b[2:]
		}
	}
	if i := strings.Index(s, " b/"); i >= 0 {
		return stripPrefix(s[:i], "a/"), stripPrefix(s[i+1:], "b/")
	}
	return s, s
}

func stripPrefix(s, prefix string) string {
	s = strings.TrimRight(s, "\t")
	if s == "/dev/null" {
		return ""
	}
	s = unquote(s)
	return strings.TrimPrefix(s, prefix)
}

func unquote(s string) string {
	if strings.HasPrefix(s, `"`) {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
	}
	return s
}

var generatedNames = map[string]bool{
	"package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true, "bun.lock": true, "bun.lockb": true,
	"go.sum": true, "Cargo.lock": true, "poetry.lock": true, "composer.lock": true, "Gemfile.lock": true, "uv.lock": true,
}

var generatedDirs = []string{"vendor/", "node_modules/", "dist/", "build/", "__snapshots__/", "__generated__/", ".next/"}

func IsGenerated(p string) bool {
	base := path.Base(p)
	if generatedNames[base] {
		return true
	}
	for _, suf := range []string{".min.js", ".min.css", ".map", ".snap", ".pb.go", "_gen.go", ".generated.ts", ".g.dart"} {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	for _, d := range generatedDirs {
		if strings.HasPrefix(p, d) || strings.Contains(p, "/"+d) {
			return true
		}
	}
	return false
}
