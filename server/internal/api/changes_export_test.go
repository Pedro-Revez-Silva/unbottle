package api

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/changes"
)

type exportedFile struct {
	mode, oid, skipped string
	data               []byte
}

func exportTar(t *testing.T, c client, url string, body any) (int, string, map[string]exportedFile, []string) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", c.base+url, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw), nil, nil
	}
	files := map[string]exportedFile{}
	var order []string
	tr := tar.NewReader(resp.Body)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[hdr.Name] = exportedFile{mode: hdr.PAXRecords["UNBOTTLE.mode"], oid: hdr.PAXRecords["UNBOTTLE.oid"], skipped: hdr.PAXRecords["UNBOTTLE.skipped"], data: data}
		order = append(order, hdr.Name)
	}
	return 200, resp.Header.Get("Unbottle-Revision"), files, order
}

func (f *changeFixture) pushToMain(t *testing.T, edit func(dir string), msg string) string {
	t.Helper()
	mustGit(t, f.h.clone, f.carol.token, "pull", "-q", "--rebase", "origin", "main")
	edit(f.h.clone)
	mustGit(t, f.h.clone, "", "add", "-A")
	mustGit(t, f.h.clone, "", "commit", "-qm", msg)
	mustGit(t, f.h.clone, f.carol.token, "push", "-q", "origin", "HEAD:main")
	return f.tip()
}

func TestChangeExportStreamsTheTreeAndListsItRecursively(t *testing.T) {
	f := newChangeFixture(t)
	f.pushToMain(t, func(dir string) {
		writeFile(t, dir, "a/b/c.txt", "deep\n")
		writeFile(t, dir, "a/z.bin", "\x00\x01\x02binary")
		writeFile(t, dir, "bin/run", "#!/bin/sh\necho run\n")
		os.Chmod(filepath.Join(dir, "bin/run"), 0o755)
		os.Symlink("README.md", filepath.Join(dir, "link"))
	}, "more files")
	ch := f.create(f.dan, "Export")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("docs/new.md", "new\n"), del("src/app.go"))

	var listing struct {
		Revision  string         `json:"revision"`
		Recursive bool           `json:"recursive"`
		Entries   []treeEntryOut `json:"entries"`
		Truncated bool           `json:"truncated"`
	}
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/tree?recursive=true", nil, &listing); code != 200 || !listing.Recursive || listing.Truncated || listing.Revision != ch.Head {
		t.Fatalf("recursive listing: %d %+v", code, listing)
	}
	var got []string
	for _, e := range listing.Entries {
		got = append(got, e.Mode+" "+e.OID+" "+e.Path)
	}
	want := gitIn(t, f.storeDir(), "ls-tree", "-r", "--format=%(objectmode) %(objectname) %(path)", ch.Head)
	if strings.Join(got, "\n") != want {
		t.Fatalf("recursive listing:\n%s\nwant (git ls-tree -r):\n%s", strings.Join(got, "\n"), want)
	}
	var sub struct {
		Entries []treeEntryOut `json:"entries"`
	}
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/tree?recursive=true&path=a", nil, &sub); code != 200 || len(sub.Entries) != 2 || sub.Entries[0].Path != "a/b/c.txt" || sub.Entries[1].Path != "a/z.bin" {
		t.Fatalf("subtree listing: %d %+v", code, sub)
	}

	code, rev, files, order := exportTar(t, f.erin, f.base+"/"+ch.ID+"/export", map[string]any{"paths": []string{""}, "revision": ch.Head})
	if code != 200 || rev != ch.Head || len(files) != len(listing.Entries) {
		t.Fatalf("export: %d %s %d files, listing has %d", code, rev, len(files), len(listing.Entries))
	}
	for i, e := range listing.Entries {
		x := files[e.Path]
		if order[i] != e.Path || x.oid != e.OID || x.mode != e.Mode {
			t.Fatalf("export entry %d %s: %+v, listing %+v", i, order[i], x, e)
		}
		switch e.Type {
		case "symlink":
			if x.skipped != "symlink" || len(x.data) != 0 {
				t.Fatalf("symlink exported: %+v", x)
			}
		default:
			if x.skipped != "" || changes.ObjectID("blob", x.data) != e.OID {
				t.Fatalf("%s: content does not hash to %s", e.Path, e.OID)
			}
		}
	}
	if string(files["docs/new.md"].data) != "new\n" || files["bin/run"].mode != "100755" {
		t.Fatalf("saved file or mode: %+v %+v", files["docs/new.md"], files["bin/run"])
	}
	if _, ok := files["src/app.go"]; ok {
		t.Fatal("a deleted file was exported")
	}

	code, _, files, order = exportTar(t, f.dan, f.base+"/"+ch.ID+"/export", map[string]any{"paths": []string{"docs", "", "a", "", "a/b"}})
	if code != 200 || len(order) != len(listing.Entries) || len(files) != len(listing.Entries) {
		t.Fatalf("overlapping and repeated roots: %d, %d entries for %d files", code, len(order), len(listing.Entries))
	}
	code, _, files, _ = exportTar(t, f.dan, f.base+"/"+ch.ID+"/export", map[string]any{"paths": []string{"a", "a/b/c.txt"}, "at": "base"})
	if code != 200 || len(files) != 2 || string(files["a/b/c.txt"].data) != "deep\n" {
		t.Fatalf("overlapping selection: %d %v", code, files)
	}
	code, _, files, _ = exportTar(t, f.dan, f.base+"/"+ch.ID+"/export", map[string]any{"paths": []string{"src/app.go"}, "at": "base"})
	if code != 200 || len(files) != 1 {
		t.Fatalf("export at base: %d %v", code, files)
	}
	if code, body, _, _ := exportTar(t, f.dan, f.base+"/"+ch.ID+"/export", map[string]any{"paths": []string{""}, "revision": ch.Base}); code != 409 || !strings.Contains(body, `"reason":"revision_moved"`) || !strings.Contains(body, ch.Head) {
		t.Fatalf("stale revision: %d %s", code, body)
	}
	if code, body, _, _ := exportTar(t, f.dan, f.base+"/"+ch.ID+"/export", map[string]any{"paths": []string{"README.md", "nope/x"}}); code != 404 || !strings.Contains(body, `"paths":["nope/x"]`) {
		t.Fatalf("missing path: %d %s", code, body)
	}
	if code, body, _, _ := exportTar(t, f.dan, f.base+"/"+ch.ID+"/export", map[string]any{"paths": []string{"a", "a/nope.txt", "README.md/x"}}); code != 404 || !strings.Contains(body, `"paths":["README.md/x","a/nope.txt"]`) {
		t.Fatalf("missing paths below requested ones: %d %s", code, body)
	}
	if code, body, _, _ := exportTar(t, f.dan, f.base+"/"+ch.ID+"/export", map[string]any{"paths": []string{"../x"}}); code != 400 || !strings.Contains(body, "invalid_path") {
		t.Fatalf("invalid path: %d %s", code, body)
	}
	if code, body, _, _ := exportTar(t, f.dan, f.base+"/"+ch.ID+"/export", map[string]any{"paths": []string{}}); code != 400 {
		t.Fatalf("no paths: %d %s", code, body)
	}
	if code, _, _, _ := exportTar(t, f.bob, f.base+"/"+ch.ID+"/export", map[string]any{"paths": []string{""}}); code != 404 {
		t.Fatalf("another workspace exported: %d", code)
	}
}

type conflictSideT struct{ Type, Mode, OID string }

type conflictT struct {
	Path               string
	Base, Head, Target *conflictSideT
	Merged             *struct {
		conflictSideT
		Text *string
	}
}

func TestChangeConflictsGiveTheThreeVersionsAndSyncChecksTheTip(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Conflicts")
	var clean map[string]any
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/conflicts", nil, &clean); code != 200 || clean["upToDate"] != true || len(clean["conflicts"].([]any)) != 0 {
		t.Fatalf("up to date: %d %v", code, clean)
	}
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("README.md", "# dan\n"), put("only-dan.txt", "d\n"))
	tip := f.pushToMain(t, func(dir string) { writeFile(t, dir, "README.md", "# carol\n") }, "carol edits")

	var out struct {
		Base, Head, Tip string
		UpToDate        bool `json:"upToDate"`
		Truncated       bool
		Conflicts       []conflictT
	}
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/conflicts", nil, &out); code != 200 {
		t.Fatalf("conflicts: %d", code)
	}
	if out.Tip != tip || out.Head != ch.Head || out.Base != ch.Base || out.UpToDate || len(out.Conflicts) != 1 {
		t.Fatalf("conflicts: %+v", out)
	}
	c := out.Conflicts[0]
	main := f.mainDir()
	if c.Path != "README.md" || c.Base == nil || c.Head == nil || c.Target == nil || c.Merged == nil || c.Merged.Text == nil ||
		c.Base.OID != gitIn(t, main, "rev-parse", ch.Base+":README.md") || c.Target.OID != gitIn(t, main, "rev-parse", tip+":README.md") ||
		c.Head.OID != gitIn(t, f.storeDir(), "rev-parse", ch.Head+":README.md") {
		t.Fatalf("versions: %+v", c)
	}
	wantText := "<<<<<<< target main at " + tip[:12] + "\n# carol\n=======\n# dan\n>>>>>>> change " + ch.ID + " at " + ch.Head[:12] + "\n"
	if *c.Merged.Text != wantText {
		t.Fatalf("merged text:\n%s\nwant:\n%s", *c.Merged.Text, wantText)
	}

	body := map[string]any{"expectedHead": ch.Head, "idempotencyKey": nextKey(), "expectedTip": ch.Base,
		"resolutions": []map[string]any{put("README.md", "# both\n")}}
	code, refused := f.dan.raw("POST", f.base+"/"+ch.ID+"/sync", body)
	if code != 409 || refused["reason"] != "target_moved" || refused["tip"] != tip {
		t.Fatalf("stale expectedTip: %d %v", code, refused)
	}
	body["expectedTip"], body["idempotencyKey"] = tip, nextKey()
	var synced changeWriteT
	if code := f.dan.do("POST", f.base+"/"+ch.ID+"/sync", body, &synced); code != 201 || synced.Change.Base != tip || !synced.Change.Status.Mergeable {
		t.Fatalf("sync with expectedTip: %d %+v", code, synced)
	}
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/conflicts", nil, &clean); code != 200 || clean["upToDate"] != true {
		t.Fatalf("after sync: %d %v", code, clean)
	}
	if code, _ := f.land(f.dan, ch.ID, synced.Change.Head); code != 200 {
		t.Fatalf("land: %d", code)
	}
	if code, closed := f.erin.raw("GET", f.base+"/"+ch.ID+"/conflicts", nil); code != 409 || closed["reason"] != "change_closed" {
		t.Fatalf("closed change: %d %v", code, closed)
	}
}
