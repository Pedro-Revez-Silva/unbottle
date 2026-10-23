package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
)

// MaxAuditExportRows bounds one export response; the trailer's nextAfter continues it.
const MaxAuditExportRows = 100_000

// auditExport downloads the caller's workspace audit trail (administrators only) as an
// audit archive: JSON Lines with a header, entries in ascending ID order and a checksummed
// trailer (see docs/audit-operations.md). It always covers the caller's current workspace:
// there is no parameter naming another, and one that tries is refused. The response streams
// with bounded memory, is never cached, and downloads as an attachment.
//
// Query: after (exclusive ID), through (inclusive ID; default the newest entry when the
// export starts), since / until (RFC 3339 or a date; until exclusive), limit (default and
// maximum MaxAuditExportRows). When the limit stops the export, the trailer has
// "complete":false and "nextAfter": request again with after=nextAfter and the same through.
func (s *Server) auditExport(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	if id == nil || id.Role != "admin" || id.Tenant.ID <= 0 {
		return errf(http.StatusForbidden, "only workspace administrators can export the audit log")
	}
	q := r.URL.Query()
	for k := range q {
		switch k {
		case "after", "through", "since", "until", "limit":
		case "tenant", "tenantId", "all", "scope":
			return errf(http.StatusBadRequest, "the export covers your current workspace only")
		default:
			return errf(http.StatusBadRequest, "unknown parameter %q", k)
		}
	}
	o := audit.ExportOptions{Scope: audit.Scope{TenantID: id.Tenant.ID, Tenant: id.Tenant.Slug}, Source: audit.SourceAPI, Limit: MaxAuditExportRows}
	var err error
	num := func(name string) (int64, error) {
		v := q.Get(name)
		if v == "" {
			return 0, nil
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return 0, errf(http.StatusBadRequest, "invalid %s", name)
		}
		return n, nil
	}
	when := func(name string) (time.Time, error) {
		v := q.Get(name)
		if v == "" {
			return time.Time{}, nil
		}
		t, err := audit.ParseTime(v)
		if err != nil {
			return t, errf(http.StatusBadRequest, "invalid %s: %v", name, err)
		}
		return t, nil
	}
	if o.AfterID, err = num("after"); err != nil {
		return err
	}
	if o.ThroughID, err = num("through"); err != nil {
		return err
	}
	if o.Since, err = when("since"); err != nil {
		return err
	}
	if o.Until, err = when("until"); err != nil {
		return err
	}
	if !o.Since.IsZero() && !o.Until.IsZero() && !o.Until.After(o.Since) {
		return errf(http.StatusBadRequest, "until must be after since")
	}
	if l, err := num("limit"); err != nil {
		return err
	} else if l > 0 && l < MaxAuditExportRows {
		o.Limit = int(l)
	}

	// An error once the body has started ends it without a trailer, which every reader of
	// the format treats as incomplete.
	started := false
	o.Start = func(h audit.Header) {
		started = true
		hd := w.Header()
		hd.Set("Content-Type", "application/x-ndjson; charset=utf-8")
		hd.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, audit.Filename(h)))
		hd.Set("Cache-Control", "no-store")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.WriteHeader(http.StatusOK)
	}
	rc := http.NewResponseController(w)
	o.Flush = func() { rc.Flush() }
	res, err := audit.Export(r.Context(), s.DB, w, o)
	detail := map[string]any{"via": "api", "archiveId": res.ArchiveID, "afterId": res.AfterID, "throughId": res.ThroughID,
		"rows": res.Trailer.Rows, "firstId": res.Trailer.FirstID, "lastId": res.Trailer.LastID, "complete": err == nil && res.Trailer.Complete}
	if res.Since != "" || res.Until != "" {
		detail["since"], detail["until"] = res.Since, res.Until
	}
	if err != nil {
		detail["failed"] = true
	}
	s.audit(r.Context(), "audit.exported", "", detail)
	if err != nil {
		if !started {
			return err
		}
		if !errors.Is(err, r.Context().Err()) {
			slog.ErrorContext(r.Context(), "audit export interrupted", "err", err)
		}
	}
	return nil
}
