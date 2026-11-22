package changes

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ModeTree       = "40000"
	ModeFile       = "100644"
	ModeExecutable = "100755"
	ModeSymlink    = "120000"
	ModeGitlink    = "160000"
	EmptyTree      = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

var ErrCorrupt = errors.New("malformed git object")

type Entry struct {
	Mode string
	Name string
	OID  string
}

func (e Entry) IsTree() bool { return e.Mode == ModeTree || e.Mode == "040000" }

func (e Entry) IsGitlink() bool { return e.Mode == ModeGitlink }

func (e Entry) Kind() string {
	switch {
	case e.IsTree():
		return "tree"
	case e.IsGitlink():
		return "submodule"
	case e.Mode == ModeSymlink:
		return "symlink"
	}
	return "blob"
}

func (e Entry) objectType() string {
	switch {
	case e.IsTree():
		return "tree"
	case e.IsGitlink():
		return "commit"
	}
	return "blob"
}

func ObjectID(typ string, data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "%s %d\x00", typ, len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func IsOID(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func ParseTree(data []byte) ([]Entry, error) {
	var out []Entry
	for len(data) > 0 {
		sp := bytes.IndexByte(data, ' ')
		if sp <= 0 {
			return nil, ErrCorrupt
		}
		nul := bytes.IndexByte(data[sp+1:], 0)
		if nul <= 0 {
			return nil, ErrCorrupt
		}
		nul += sp + 1
		if len(data) < nul+21 {
			return nil, ErrCorrupt
		}
		out = append(out, Entry{Mode: string(data[:sp]), Name: string(data[sp+1 : nul]), OID: hex.EncodeToString(data[nul+1 : nul+21])})
		data = data[nul+21:]
	}
	return out, nil
}

func sortKey(e Entry) string {
	if e.IsTree() {
		return e.Name + "/"
	}
	return e.Name
}

func SortEntries(es []Entry) {
	sort.SliceStable(es, func(i, j int) bool { return sortKey(es[i]) < sortKey(es[j]) })
}

func EncodeTree(es []Entry) ([]byte, error) {
	var b bytes.Buffer
	for _, e := range es {
		raw, err := hex.DecodeString(e.OID)
		if err != nil || len(raw) != 20 {
			return nil, ErrCorrupt
		}
		b.WriteString(e.Mode)
		b.WriteByte(' ')
		b.WriteString(e.Name)
		b.WriteByte(0)
		b.Write(raw)
	}
	return b.Bytes(), nil
}

type Signature struct {
	Name, Email string
	When        time.Time
}

func sanitizeIdent(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '<' || r == '>' || r == '\n' || r == '\r' || r == 0 {
			return -1
		}
		return r
	}, s))
}

func (s Signature) encode() string {
	name := sanitizeIdent(s.Name)
	if name == "" {
		name = "Unbottle"
	}
	return fmt.Sprintf("%s <%s> %d +0000", name, sanitizeIdent(s.Email), s.When.Unix())
}

func CommitObject(tree string, parents []string, author, committer Signature, message string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "tree %s\n", tree)
	for _, p := range parents {
		fmt.Fprintf(&b, "parent %s\n", p)
	}
	fmt.Fprintf(&b, "author %s\ncommitter %s\n\n", author.encode(), committer.encode())
	b.WriteString(strings.ReplaceAll(message, "\x00", ""))
	if !strings.HasSuffix(message, "\n") {
		b.WriteByte('\n')
	}
	return b.Bytes()
}

func commitTreeOf(data []byte) (string, error) {
	line, _, _ := bytes.Cut(data, []byte{'\n'})
	tree, ok := strings.CutPrefix(string(line), "tree ")
	if !ok || !IsOID(tree) {
		return "", ErrCorrupt
	}
	return tree, nil
}

var zlibWriters = sync.Pool{New: func() any {
	zw, _ := zlib.NewWriterLevel(nil, zlib.BestSpeed)
	return zw
}}

func writeLoose(objectsDir, typ string, data []byte) (string, error) {
	oid := ObjectID(typ, data)
	dir := filepath.Join(objectsDir, oid[:2])
	final := filepath.Join(dir, oid[2:])
	if _, err := os.Stat(final); err == nil {
		return oid, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "tmp_obj_")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	fail := func(err error) (string, error) {
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	zw := zlibWriters.Get().(*zlib.Writer)
	defer zlibWriters.Put(zw)
	zw.Reset(f)
	if _, err := zw.Write([]byte(typ + " " + strconv.Itoa(len(data)) + "\x00")); err != nil {
		return fail(err)
	}
	if _, err := zw.Write(data); err != nil {
		return fail(err)
	}
	if err := zw.Close(); err != nil {
		return fail(err)
	}
	if err := f.Chmod(0o444); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		if _, statErr := os.Stat(final); statErr == nil {
			return oid, nil
		}
		return "", err
	}
	return oid, nil
}
