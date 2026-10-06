package walkthrough

import (
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
)

type HunkRef struct {
	File   string `json:"file"`
	HunkID string `json:"hunkId"`
}

type Section struct {
	Key   string    `json:"key"` // "s:<id>" for authored, "auto:<role>" for heuristic
	ID    int64     `json:"id,omitempty"`
	Title string    `json:"title"`
	Body  string    `json:"body"`
	Auto  bool      `json:"auto"`
	Hunks []HunkRef `json:"hunks"`
}

type Walkthrough struct {
	Mode     string    `json:"mode"` // authored | auto
	Sections []Section `json:"sections"`
	// Assignments whose hunk is no longer in the diff (the code changed after the walkthrough was written).
	Orphaned int `json:"orphaned"`
	// New hunks placed into a section because they replaced an assigned hunk in the same file.
	Remapped int `json:"remapped"`
}

// Authored is a stored section with its ordered hunk IDs.
type Authored struct {
	ID      int64
	Title   string
	Body    string
	HunkIDs []string
	Files   []string // file of each hunk when it was assigned, parallel to HunkIDs
}

// Build merges authored sections with the current diff and enforces the coverage rule:
// every hunk appears exactly once, so unassigned changes cannot be hidden.
func Build(d *diff.Diff, authored []Authored) Walkthrough {
	index := map[string]string{} // hunkID -> file
	for _, f := range d.Files {
		for _, h := range f.Hunks {
			index[h.ID] = f.Path
		}
		if len(f.Hunks) == 0 {
			index[fileOnlyID(f.Path)] = f.Path
		}
	}
	if len(authored) == 0 {
		return Walkthrough{Mode: "auto", Sections: Auto(d)}
	}
	w := Walkthrough{Mode: "authored"}
	used := map[string]bool{}
	for _, a := range authored {
		for _, id := range a.HunkIDs {
			if _, ok := index[id]; ok {
				used[id] = true
			}
		}
	}
	// When a push rewrites an assigned hunk its ID changes. The file's new, unassigned hunks
	// take its place in the section, so the author's structure survives iteration.
	placed := map[string]bool{}
	for _, a := range authored {
		s := Section{Key: "s:" + strconv.FormatInt(a.ID, 10), ID: a.ID, Title: a.Title, Body: a.Body, Hunks: []HunkRef{}}
		for i, id := range a.HunkIDs {
			if file, ok := index[id]; ok {
				if !placed[id] {
					placed[id] = true
					s.Hunks = append(s.Hunks, HunkRef{file, id})
				}
				continue
			}
			w.Orphaned++
			if i >= len(a.Files) {
				continue
			}
			if f := d.File(a.Files[i]); f != nil {
				for _, h := range f.Hunks {
					if !used[h.ID] && !placed[h.ID] {
						placed[h.ID] = true
						s.Hunks = append(s.Hunks, HunkRef{f.Path, h.ID})
						w.Remapped++
					}
				}
			}
		}
		w.Sections = append(w.Sections, s)
	}
	used = placed
	var rest []HunkRef
	for _, s := range Auto(d) {
		for _, h := range s.Hunks {
			if !used[h.HunkID] {
				rest = append(rest, h)
			}
		}
	}
	if len(rest) > 0 {
		w.Sections = append(w.Sections, Section{
			Key: "auto:unassigned", Title: "Other changes", Auto: true,
			Body:  "Changes not yet placed in a section. New pushes land here until the author assigns them.",
			Hunks: rest,
		})
	}
	return w
}

// fileOnlyID is used for files without hunks (binary, pure renames, mode changes).
func fileOnlyID(p string) string { return "file:" + p }

type role struct {
	key   string
	title string
	body  string
}

// Ordered so readers see contracts first, then behaviour, then consumers, then proof.
var roles = []role{
	{"schema", "Data model & migrations", "Schema, migrations and persisted shapes. Read first: everything else depends on these."},
	{"types", "Types & interfaces", "Shared types, contracts and API definitions."},
	{"core", "Core logic", "Implementation of the behaviour this PR changes."},
	{"api", "API & handlers", "Entry points that expose the core logic."},
	{"ui", "UI", "Components, pages and styles."},
	{"tests", "Tests", "How the change is verified."},
	{"config", "Config, build & CI", "Tooling, dependencies and pipeline changes."},
	{"docs", "Docs", "Documentation."},
	{"generated", "Generated & lockfiles", "Machine-generated output. Usually safe to skim."},
}

func classify(p string, generated bool) string {
	lp := strings.ToLower(p)
	base := path.Base(lp)
	ext := path.Ext(base)
	has := func(parts ...string) bool {
		for _, s := range parts {
			if strings.Contains("/"+lp, s) {
				return true
			}
		}
		return false
	}
	switch {
	case generated || diff.IsGenerated(p):
		return "generated"
	case has("/test/", "/tests/", "/__tests__/", "/e2e/", "/spec/", "/testdata/", "/fixtures/") ||
		strings.Contains(base, "_test.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") || strings.HasPrefix(base, "test_"):
		return "tests"
	case has("/migrations/", "/migration/", "/migrate/", "/schema/", "/db/") || ext == ".sql" || ext == ".prisma" || base == "schema.graphql":
		return "schema"
	case ext == ".md" || ext == ".mdx" || ext == ".rst" || has("/docs/", "/doc/"):
		return "docs"
	case has("/.github/", "/ci/", "/scripts/", "/deploy/", "/infra/", "/helm/", "/terraform/") ||
		base == "dockerfile" || base == "makefile" || base == "package.json" || base == "go.mod" || base == "cargo.toml" ||
		strings.HasPrefix(base, ".") || strings.HasSuffix(base, ".config.ts") || strings.HasSuffix(base, ".config.js") ||
		ext == ".yml" || ext == ".yaml" || ext == ".toml" || ext == ".ini":
		return "config"
	case has("/types/", "/models/", "/model/", "/entities/", "/interfaces/", "/proto/", "/contracts/", "/dto/") ||
		strings.HasSuffix(base, ".d.ts") || base == "types.ts" || base == "types.go" || ext == ".proto":
		return "types"
	case has("/components/", "/pages/", "/views/", "/ui/", "/routes/", "/app/", "/web/", "/frontend/", "/styles/") ||
		ext == ".tsx" || ext == ".jsx" || ext == ".vue" || ext == ".svelte" || ext == ".css" || ext == ".scss" || ext == ".html":
		return "ui"
	case has("/api/", "/handlers/", "/handler/", "/controllers/", "/controller/", "/server/", "/cmd/", "/rpc/", "/endpoints/"):
		return "api"
	default:
		return "core"
	}
}

// Auto groups hunks by role, then by directory so related files stay adjacent.
func Auto(d *diff.Diff) []Section {
	groups := map[string][]*diff.File{}
	for _, f := range d.Files {
		r := classify(f.Path, f.Generated)
		groups[r] = append(groups[r], f)
	}
	var out []Section
	for _, r := range roles {
		files := groups[r.key]
		if len(files) == 0 {
			continue
		}
		sort.SliceStable(files, func(i, j int) bool {
			di, dj := path.Dir(files[i].Path), path.Dir(files[j].Path)
			if di != dj {
				return di < dj
			}
			// Within a directory, non-index files first, then by name.
			return files[i].Path < files[j].Path
		})
		s := Section{Key: "auto:" + r.key, Title: r.title, Body: r.body, Auto: true, Hunks: []HunkRef{}}
		for _, f := range files {
			if len(f.Hunks) == 0 {
				s.Hunks = append(s.Hunks, HunkRef{f.Path, fileOnlyID(f.Path)})
			}
			for _, h := range f.Hunks {
				s.Hunks = append(s.Hunks, HunkRef{f.Path, h.ID})
			}
		}
		out = append(out, s)
	}
	return out
}
