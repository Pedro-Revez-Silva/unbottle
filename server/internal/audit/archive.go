package audit

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"time"
)

// Audit archives are JSON Lines: a header, one line per entry in ascending ID order, and a
// trailer. The trailer carries the SHA-256 of every byte before it, so a truncated or
// edited file is detected without the database; prune additionally compares every entry
// with the database row it claims to be. The same parameters over the same rows produce
// byte-identical archives.
//
//	{"type":"header","format":"unbottle-audit","version":1,"archiveId":"aud_…","databaseId":"…","source":"operator",…}
//	{"type":"entry","id":12,"at":"2026-10-23T09:00:00.000Z","tenantId":2,…}
//	{"type":"trailer","rows":1,"firstId":12,"lastId":12,"complete":true,"sha256":"…"}
const (
	ArchiveFormat  = "unbottle-audit"
	ArchiveVersion = 1

	SourceOperator = "operator" // offline export by the operator: can back a prune
	SourceAPI      = "api"      // a workspace administrator's download

	// TimeFormat is how audit_log stores times; filters and cutoffs use it so string
	// comparison is chronological.
	TimeFormat = "2006-01-02T15:04:05.000Z"

	pageSize     = 1000
	maxLineBytes = 16 << 20
)

// ErrArchive marks an archive that is malformed, truncated, edited or doesn't belong to
// the requested database or scope.
var ErrArchive = errors.New("audit archive rejected")

func archiveErr(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrArchive, fmt.Sprintf(format, a...))
}

// Scope selects whose entries an export covers: every tenant (including tenant 0, the
// system-wide entries), or exactly one.
type Scope struct {
	All      bool
	TenantID int64
	Tenant   string // slug, for people reading the archive
}

func (s Scope) String() string {
	if s.All {
		return "all tenants"
	}
	if s.Tenant != "" {
		return fmt.Sprintf("tenant %s (%d)", s.Tenant, s.TenantID)
	}
	return fmt.Sprintf("tenant %d", s.TenantID)
}

type Header struct {
	Type       string `json:"type"`
	Format     string `json:"format"`
	Version    int    `json:"version"`
	ArchiveID  string `json:"archiveId"`
	DatabaseID string `json:"databaseId"`
	Source     string `json:"source"`
	AllTenants bool   `json:"allTenants"`
	TenantID   int64  `json:"tenantId"`
	Tenant     string `json:"tenant,omitempty"`
	AfterID    int64  `json:"afterId"`   // entries have IDs > AfterID
	ThroughID  int64  `json:"throughId"` // and <= ThroughID, fixed when the export started
	Since      string `json:"since,omitempty"`
	Until      string `json:"until,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

func (h Header) Scope() Scope {
	return Scope{All: h.AllTenants, TenantID: h.TenantID, Tenant: h.Tenant}
}

type Trailer struct {
	Type      string `json:"type"`
	Rows      int64  `json:"rows"`
	FirstID   int64  `json:"firstId"`
	LastID    int64  `json:"lastId"`
	Complete  bool   `json:"complete"`            // every entry within the bounds is present
	NextAfter int64  `json:"nextAfter,omitempty"` // when not: continue with afterId=NextAfter
	SHA256    string `json:"sha256"`              // of every byte before this line
}

type entryLine struct {
	Type string `json:"type"`
	Item
}

// encodeLine is the one canonical encoding of an archive line.
func encodeLine(buf *bytes.Buffer, v any) ([]byte, error) {
	buf.Reset()
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// itemLine encodes an entry. Detail that isn't valid JSON (never written by Record) is
// carried as a JSON string rather than failing the export.
func itemLine(buf *bytes.Buffer, it Item) ([]byte, error) {
	if !json.Valid(it.Detail) {
		s, _ := json.Marshal(string(it.Detail))
		it.Detail = s
	}
	return encodeLine(buf, entryLine{Type: "entry", Item: it})
}

const itemColumns = `id, at, tenant_id, actor_id, actor_kind, action, target, detail, request_id`

type scanner interface{ Scan(...any) error }

func scanItem(r scanner) (Item, error) {
	var it Item
	var detail string
	err := r.Scan(&it.ID, &it.At, &it.TenantID, &it.ActorID, &it.ActorKind, &it.Action, &it.Target, &detail, &it.RequestID)
	it.Detail = json.RawMessage(detail)
	return it, err
}

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// DatabaseID identifies this database in archives (migration 13).
func DatabaseID(ctx context.Context, q querier) (string, error) {
	var id string
	if err := q.QueryRowContext(ctx, `SELECT database_id FROM audit_database WHERE id=1`).Scan(&id); err != nil {
		return "", fmt.Errorf("audit database identity unavailable (is the audit retention migration applied?): %w", err)
	}
	return id, nil
}

// FormatTime renders t the way audit_log stores times.
func FormatTime(t time.Time) string { return t.UTC().Format(TimeFormat) }

// ParseTime accepts RFC 3339 (with or without fractional seconds) or a date (midnight UTC).
func ParseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid time %q: use RFC 3339 (2026-10-23T09:00:00Z) or a date (2026-10-23)", s)
}

type ExportOptions struct {
	Scope  Scope
	Source string // SourceOperator or SourceAPI
	// AfterID and ThroughID bound entry IDs (exclusive, inclusive). ThroughID 0, or one
	// beyond the newest entry in scope, means the newest entry when the export starts:
	// entries added during the export are never included, and a later export with the same
	// ThroughID gives the same entries.
	AfterID, ThroughID int64
	// Since and Until bound entry times (inclusive, exclusive); zero means unbounded.
	Since, Until time.Time
	// Limit caps the entries written (0: none). The trailer then says whether more remain.
	Limit int
	// Start, if set, is called with the header before anything is written (HTTP headers).
	Start func(Header)
	// Flush, if set, is called after each page of entries (HTTP streaming).
	Flush func()
}

// ExportResult describes what an export wrote.
type ExportResult = Archive

// Export streams the entries selected by o to w. Memory use is bounded by one page of
// entries; each page is a separate short query, so no long transaction holds the database.
func Export(ctx context.Context, d *sql.DB, w io.Writer, o ExportOptions) (ExportResult, error) {
	var res ExportResult
	if o.Source != SourceOperator && o.Source != SourceAPI {
		return res, fmt.Errorf("unknown export source %q", o.Source)
	}
	if !o.Scope.All && o.Scope.TenantID <= 0 {
		return res, errors.New("an export covers all tenants or one tenant")
	}
	if o.AfterID < 0 || o.ThroughID < 0 || o.Limit < 0 {
		return res, errors.New("negative bounds")
	}
	if !o.Since.IsZero() && !o.Until.IsZero() && !o.Until.After(o.Since) {
		return res, errors.New("until must be after since")
	}
	dbID, err := DatabaseID(ctx, d)
	if err != nil {
		return res, err
	}
	where, args := ` WHERE id > ? AND id <= ?`, []any{}
	if !o.Scope.All {
		where += ` AND tenant_id = ?`
		args = append(args, o.Scope.TenantID)
	}
	h := Header{Type: "header", Format: ArchiveFormat, Version: ArchiveVersion, DatabaseID: dbID, Source: o.Source,
		AllTenants: o.Scope.All, TenantID: o.Scope.TenantID, Tenant: o.Scope.Tenant, AfterID: o.AfterID, Limit: o.Limit}
	if o.Scope.All {
		h.TenantID, h.Tenant = 0, ""
	}
	if !o.Since.IsZero() {
		h.Since = FormatTime(o.Since)
		where += ` AND at >= ?`
		args = append(args, h.Since)
	}
	if !o.Until.IsZero() {
		h.Until = FormatTime(o.Until)
		where += ` AND at < ?`
		args = append(args, h.Until)
	}
	// The upper bound is the newest entry in scope now. IDs only grow (prune never removes
	// the newest entry), so later entries all fall above it.
	var newest int64
	q := `SELECT COALESCE(MAX(id), 0) FROM audit_log`
	if !o.Scope.All {
		q += ` WHERE tenant_id = ?`
		if err := d.QueryRowContext(ctx, q, o.Scope.TenantID).Scan(&newest); err != nil {
			return res, err
		}
	} else if err := d.QueryRowContext(ctx, q).Scan(&newest); err != nil {
		return res, err
	}
	h.ThroughID = newest
	if o.ThroughID > 0 && o.ThroughID < newest {
		h.ThroughID = o.ThroughID
	}
	h.ArchiveID = archiveID(h)
	res.Header = h
	if o.Start != nil {
		o.Start(h)
	}

	out := newArchiveWriter(w)
	var buf bytes.Buffer
	line, err := encodeLine(&buf, h)
	if err != nil {
		return res, err
	}
	if err := out.body(line); err != nil {
		return res, err
	}
	t := Trailer{Type: "trailer", Complete: true}
	after := o.AfterID
	for after < h.ThroughID {
		n := pageSize
		if o.Limit > 0 && o.Limit-int(t.Rows) < n {
			n = o.Limit - int(t.Rows)
		}
		if n == 0 {
			var more int
			err := d.QueryRowContext(ctx, `SELECT 1 FROM audit_log`+where+` LIMIT 1`, append([]any{after, h.ThroughID}, args...)...).Scan(&more)
			if err == nil {
				t.Complete, t.NextAfter = false, after
			} else if !errors.Is(err, sql.ErrNoRows) {
				return res, err
			}
			break
		}
		got, last, err := exportPage(ctx, d, out, &buf, `SELECT `+itemColumns+` FROM audit_log`+where+` ORDER BY id LIMIT ?`,
			append(append([]any{after, h.ThroughID}, args...), n), &t)
		if err != nil {
			return res, err
		}
		if err := out.flush(); err != nil {
			return res, err
		}
		if o.Flush != nil {
			o.Flush()
		}
		if got < n {
			break
		}
		after = last
	}
	t.SHA256 = out.bodySum()
	if line, err = encodeLine(&buf, t); err != nil {
		return res, err
	}
	if err := out.trailer(line); err != nil {
		return res, err
	}
	return Archive{Header: h, Trailer: t, FileSHA256: out.fileSum()}, nil
}

func exportPage(ctx context.Context, d *sql.DB, out *archiveWriter, buf *bytes.Buffer, q string, args []any, t *Trailer) (int, int64, error) {
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	got, last := 0, int64(0)
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return 0, 0, err
		}
		line, err := itemLine(buf, it)
		if err != nil {
			return 0, 0, err
		}
		if err := out.body(line); err != nil {
			return 0, 0, err
		}
		if t.Rows == 0 {
			t.FirstID = it.ID
		}
		t.Rows++
		t.LastID = it.ID
		got, last = got+1, it.ID
	}
	return got, last, rows.Err()
}

// archiveID names an export deterministically from what it covers.
func archiveID(h Header) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%t|%d|%d|%d|%s|%s|%d", h.DatabaseID, h.Source, h.AllTenants, h.TenantID, h.AfterID, h.ThroughID, h.Since, h.Until, h.Limit))
	return "aud_" + hex.EncodeToString(sum[:12])
}

// archiveWriter buffers output and hashes it: body (everything before the trailer) and the
// whole file.
type archiveWriter struct {
	w          *bufio.Writer
	bodyH, all hash.Hash
}

func newArchiveWriter(w io.Writer) *archiveWriter {
	a := &archiveWriter{bodyH: sha256.New(), all: sha256.New()}
	a.w = bufio.NewWriterSize(io.MultiWriter(w, a.all), 64<<10)
	return a
}

func (a *archiveWriter) body(line []byte) error {
	a.bodyH.Write(line)
	_, err := a.w.Write(line)
	return err
}

func (a *archiveWriter) trailer(line []byte) error {
	if _, err := a.w.Write(line); err != nil {
		return err
	}
	return a.w.Flush()
}

func (a *archiveWriter) flush() error    { return a.w.Flush() }
func (a *archiveWriter) bodySum() string { return hex.EncodeToString(a.bodyH.Sum(nil)) }
func (a *archiveWriter) fileSum() string { return hex.EncodeToString(a.all.Sum(nil)) }

// Archive summarises an archive.
type Archive struct {
	Header
	Trailer    Trailer
	FileSHA256 string // of the whole file, trailer included
}

// ReadArchive verifies an archive read from r: header, canonical entry encoding, ascending
// IDs within the declared bounds and scope, and a trailer whose counts and SHA-256 match.
// onHeader runs before any entry (to reject the wrong database or scope early); onEntry
// receives each entry with its exact line. The archive is valid only if ReadArchive
// returns nil, after the last callback: callers must not act on entries before then.
func ReadArchive(r io.Reader, onHeader func(Header) error, onEntry func(it Item, line []byte) error) (Archive, error) {
	var a Archive
	all, bodyH := sha256.New(), sha256.New()
	br := bufio.NewReaderSize(io.TeeReader(r, all), 64<<10)
	var buf bytes.Buffer
	var since, until string
	var prev int64
	haveHeader, haveTrailer := false, false
	for {
		line, err := readLine(br)
		if err == io.EOF {
			break
		}
		if err != nil {
			return a, err
		}
		if haveTrailer {
			return a, archiveErr("data after the trailer")
		}
		var kind struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(line, &kind); err != nil {
			return a, archiveErr("line is not JSON (truncated or edited)")
		}
		switch {
		case !haveHeader:
			if kind.Type != "header" {
				return a, archiveErr("missing header")
			}
			if err := strictDecode(line, &a.Header); err != nil {
				return a, archiveErr("invalid header: %v", err)
			}
			if a.Format != ArchiveFormat || a.Version != ArchiveVersion {
				return a, archiveErr("not an Unbottle audit archive (format %q version %d)", a.Format, a.Version)
			}
			if canon, err := encodeLine(&buf, a.Header); err != nil || !bytes.Equal(canon, line) {
				return a, archiveErr("header was edited")
			}
			if a.Header.ArchiveID != archiveID(a.Header) {
				return a, archiveErr("archive ID doesn't match its bounds")
			}
			since, until, prev = a.Since, a.Until, a.AfterID
			haveHeader = true
			bodyH.Write(line)
			if onHeader != nil {
				if err := onHeader(a.Header); err != nil {
					return a, err
				}
			}
		case kind.Type == "entry":
			var e entryLine
			if err := strictDecode(line, &e); err != nil {
				return a, archiveErr("invalid entry: %v", err)
			}
			if canon, err := itemLine(&buf, e.Item); err != nil || !bytes.Equal(canon, line) {
				return a, archiveErr("entry %d was edited", e.ID)
			}
			switch {
			case e.ID <= prev:
				return a, archiveErr("entry %d is out of order", e.ID)
			case e.ID > a.ThroughID:
				return a, archiveErr("entry %d is beyond the archive's bound %d", e.ID, a.ThroughID)
			case !a.AllTenants && e.TenantID != a.Header.TenantID:
				return a, archiveErr("entry %d belongs to another tenant", e.ID)
			case since != "" && e.At < since, until != "" && e.At >= until:
				return a, archiveErr("entry %d is outside the archive's time range", e.ID)
			case a.Limit > 0 && a.Trailer.Rows >= int64(a.Limit):
				return a, archiveErr("more entries than the archive's limit")
			}
			if a.Trailer.Rows == 0 {
				a.Trailer.FirstID = e.ID
			}
			a.Trailer.Rows++
			a.Trailer.LastID, prev = e.ID, e.ID
			bodyH.Write(line)
			if onEntry != nil {
				if err := onEntry(e.Item, line); err != nil {
					return a, err
				}
			}
		case kind.Type == "trailer":
			var t Trailer
			if err := strictDecode(line, &t); err != nil {
				return a, archiveErr("invalid trailer: %v", err)
			}
			if t.SHA256 != hex.EncodeToString(bodyH.Sum(nil)) {
				return a, archiveErr("checksum mismatch (edited or corrupted)")
			}
			if t.Rows != a.Trailer.Rows || t.FirstID != a.Trailer.FirstID || t.LastID != a.Trailer.LastID {
				return a, archiveErr("trailer counts don't match the entries (%d entries, trailer says %d)", a.Trailer.Rows, t.Rows)
			}
			if t.Complete == (t.NextAfter != 0) {
				return a, archiveErr("inconsistent completeness")
			}
			if canon, err := encodeLine(&buf, t); err != nil || !bytes.Equal(canon, line) {
				return a, archiveErr("trailer was edited")
			}
			a.Trailer = t
			haveTrailer = true
		default:
			return a, archiveErr("unexpected %q line", kind.Type)
		}
	}
	if !haveHeader {
		return a, archiveErr("empty file")
	}
	if !haveTrailer {
		return a, archiveErr("no trailer: the archive is truncated or the export didn't finish")
	}
	a.FileSHA256 = hex.EncodeToString(all.Sum(nil))
	return a, nil
}

// readLine returns one newline-terminated line (newline included). A final line without
// a newline is incomplete.
func readLine(br *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		chunk, err := br.ReadSlice('\n')
		out = append(out, chunk...)
		if len(out) > maxLineBytes {
			return nil, archiveErr("line longer than %d bytes", maxLineBytes)
		}
		switch {
		case err == nil:
			return out, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if len(out) == 0 {
				return nil, io.EOF
			}
			return nil, archiveErr("last line is incomplete (truncated)")
		default:
			return nil, err
		}
	}
}

func strictDecode(line []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

// sanitizeFilename keeps a slug safe for a Content-Disposition filename.
func sanitizeFilename(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "workspace"
	}
	if b.Len() > 64 {
		return b.String()[:64]
	}
	return b.String()
}

// Filename suggests a download name for an export.
func Filename(h Header) string {
	scope := "all"
	if !h.AllTenants {
		scope = sanitizeFilename(h.Tenant)
	}
	return fmt.Sprintf("unbottle-audit-%s-%d-%d.jsonl", scope, h.AfterID, h.ThroughID)
}
