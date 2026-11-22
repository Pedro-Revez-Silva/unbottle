// Package audit appends security-relevant events to the audit_log table: identity linking,
// tenant membership and access changes, and sensitive actions. Entries hold identifiers and
// outcomes only, never secrets, tokens or review content.
//
// The table is append-only for the application (triggers refuse UPDATE and DELETE). That
// protects the trail from Unbottle itself, not from someone with write access to the
// database file; ship it elsewhere for tamper evidence against host administrators.
//
// Export (archive.go) writes verifiable JSON Lines archives for workspace administrators
// and operators; Prune (prune.go) is the one way rows leave the table: offline, opt-in,
// and only rows proven to be in a durable archive. See docs/audit-operations.md.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/logx"
)

const (
	KindUser     = "user"
	KindSystem   = "system"
	KindOperator = "operator"
	KindWorkOS   = "workos"
	KindGitHub   = "github"
)

type Entry struct {
	TenantID  int64
	ActorID   int64
	ActorKind string
	Action    string
	Target    string
	Detail    map[string]any
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// Record appends e. A failure is logged rather than returned: the action it describes has
// already happened or been refused.
func Record(ctx context.Context, db execer, e Entry) {
	if _, err := write(ctx, db, e); err != nil {
		slog.ErrorContext(ctx, "audit log write failed", "action", e.Action, "err", err)
		return
	}
	slog.DebugContext(ctx, "audit", "action", e.Action, "tenant", e.TenantID, "actor", e.ActorID, "kind", e.ActorKind, "target", e.Target)
}

func RecordRequired(ctx context.Context, db execer, e Entry) error {
	_, err := write(ctx, db, e)
	return err
}

// write appends e and returns its ID, for callers whose own change must not commit
// without its audit entry.
func write(ctx context.Context, db execer, e Entry) (int64, error) {
	if e.ActorKind == "" {
		e.ActorKind = KindSystem
	}
	detail := "{}"
	if len(e.Detail) > 0 {
		if b, err := json.Marshal(e.Detail); err == nil {
			detail = string(b)
		}
	}
	res, err := db.ExecContext(context.WithoutCancel(ctx), `INSERT INTO audit_log(tenant_id, actor_id, actor_kind, action, target, detail, request_id) VALUES(?,?,?,?,?,?,?)`,
		e.TenantID, e.ActorID, e.ActorKind, e.Action, e.Target, detail, logx.RequestID(ctx))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

type Item struct {
	ID        int64           `json:"id"`
	At        string          `json:"at"`
	TenantID  int64           `json:"tenantId"`
	ActorID   int64           `json:"actorId"`
	ActorKind string          `json:"actorKind"`
	Action    string          `json:"action"`
	Target    string          `json:"target"`
	Detail    json.RawMessage `json:"detail"`
	RequestID string          `json:"requestId,omitempty"`
}

// List returns the newest entries first; tenant 0 lists every tenant (operator use).
func List(ctx context.Context, db *sql.DB, tenant int64, before int64, limit int) ([]Item, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT id, at, tenant_id, actor_id, actor_kind, action, target, detail, request_id FROM audit_log WHERE 1=1`
	var args []any
	if tenant > 0 {
		q += ` AND tenant_id=?`
		args = append(args, tenant)
	}
	if before > 0 {
		q += ` AND id<?`
		args = append(args, before)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Item{}
	for rows.Next() {
		var r Item
		var detail string
		if err := rows.Scan(&r.ID, &r.At, &r.TenantID, &r.ActorID, &r.ActorKind, &r.Action, &r.Target, &detail, &r.RequestID); err != nil {
			return nil, err
		}
		r.Detail = json.RawMessage(detail)
		out = append(out, r)
	}
	return out, rows.Err()
}
