package audit

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Retention is opt-in: by default the audit log is kept forever. MinRetentionDays guards
// against pruning recent evidence by mistake.
const MinRetentionDays = 30

type PruneOptions struct {
	Archive string    // path of an archive written by an operator export
	Scope   Scope     // must be exactly the archive's scope
	Cutoff  time.Time // only archived entries strictly older than this are removed
	Apply   bool      // false: verify everything and report, change nothing
	Now     func() time.Time
}

type PruneResult struct {
	Archive
	Eligible        int64 // archived entries older than the cutoff: removed (or, without Apply, removable)
	FirstID, LastID int64 // of those
	AlreadyPruned   int64 // archived entries an earlier prune removed
	Kept            int64 // archived entries not older than the cutoff
	Applied         bool
	AuditID         int64 // the audit.pruned entry
}

// testHookAfterDrop runs while the delete guard is lifted, inside the transaction.
var testHookAfterDrop func() error

// Prune removes audit entries that a durable operator archive proves were exported, and
// only those older than the cutoff. It is the only way entries leave audit_log; run it
// with the server stopped.
//
// In one write transaction it: checks the archive's integrity (checksum, canonical
// encoding, bounds), that it was exported from this database for exactly this scope, and
// that every entry in it is byte-for-byte the row in the database (or one an earlier,
// recorded prune removed); records the prune (audit.pruned and audit_prunes) before
// deleting, so the newest ID is never removed and IDs are never reused; lifts the
// append-only DELETE trigger, deletes exactly the verified IDs, and re-creates the identical
// trigger. Any failure rolls everything back: nothing is deleted and the trigger is
// unchanged. Entries not in the archive, including ones added later or concurrently, are
// never touched. Running it again with the same archive removes nothing more than has aged
// past the cutoff since.
func Prune(ctx context.Context, d *sql.DB, o PruneOptions) (res PruneResult, err error) {
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	if o.Cutoff.IsZero() {
		return res, errors.New("a cutoff is required")
	}
	if !o.Cutoff.Before(now()) {
		return res, errors.New("the cutoff must be in the past")
	}
	if !o.Scope.All && o.Scope.TenantID <= 0 {
		return res, errors.New("prune covers all tenants or one tenant")
	}
	scopeTenant := int64(0)
	if !o.Scope.All {
		scopeTenant = o.Scope.TenantID
	}
	// A refused prune is itself audited (after the transaction is gone), without the
	// archive's path or contents.
	defer func() {
		if errors.Is(err, ErrArchive) {
			Record(ctx, d, Entry{TenantID: scopeTenant, ActorKind: KindOperator, Action: "audit.prune_refused", Target: res.ArchiveID,
				Detail: map[string]any{"reason": strings.ReplaceAll(err.Error(), o.Archive, "<archive>"), "scope": o.Scope.String(), "apply": o.Apply}})
		}
	}()
	f, err := OpenArchive(o.Archive)
	if err != nil {
		return res, err
	}
	defer f.Close()

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	dbID, err := DatabaseID(ctx, tx)
	if err != nil {
		return res, err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS audit_prune_ids(id INTEGER PRIMARY KEY)`); err != nil {
		return res, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM temp.audit_prune_ids`); err != nil {
		return res, err
	}
	getRow, err := tx.PrepareContext(ctx, `SELECT `+itemColumns+` FROM audit_log WHERE id=?`)
	if err != nil {
		return res, err
	}
	defer getRow.Close()
	pruned, err := tx.PrepareContext(ctx, `SELECT 1 FROM audit_prunes WHERE first_id<=? AND last_id>=? AND (all_tenants=1 OR tenant_id=?) LIMIT 1`)
	if err != nil {
		return res, err
	}
	defer pruned.Close()
	mark, err := tx.PrepareContext(ctx, `INSERT INTO temp.audit_prune_ids(id) VALUES(?)`)
	if err != nil {
		return res, err
	}
	defer mark.Close()

	cutoff := FormatTime(o.Cutoff)
	var buf bytes.Buffer
	a, err := ReadArchive(f, func(h Header) error {
		res.Archive.Header = h
		switch {
		case h.Source != SourceOperator:
			return archiveErr("only an operator export (unbottle-server audit export) can back a prune; this archive is a %s download", h.Source)
		case h.DatabaseID != dbID:
			return archiveErr("the archive was exported from another database (%s; this one is %s)", h.DatabaseID, dbID)
		case h.AllTenants != o.Scope.All || (!h.AllTenants && h.TenantID != o.Scope.TenantID):
			return archiveErr("the archive covers %s, not %s", h.Scope(), o.Scope)
		}
		return nil
	}, func(it Item, line []byte) error {
		cur, err := scanItem(getRow.QueryRowContext(ctx, it.ID))
		if errors.Is(err, sql.ErrNoRows) {
			var one int
			switch err := pruned.QueryRowContext(ctx, it.ID, it.ID, it.TenantID).Scan(&one); {
			case err == nil:
				res.AlreadyPruned++
				return nil
			case errors.Is(err, sql.ErrNoRows):
				return archiveErr("entry %d isn't in this database, and no recorded prune removed it", it.ID)
			default:
				return err
			}
		}
		if err != nil {
			return err
		}
		canon, err := itemLine(&buf, cur)
		if err != nil {
			return err
		}
		if !bytes.Equal(canon, line) {
			return archiveErr("entry %d differs from the database", it.ID)
		}
		if it.At >= cutoff {
			res.Kept++
			return nil
		}
		if _, err := mark.ExecContext(ctx, it.ID); err != nil {
			return err
		}
		if res.Eligible == 0 {
			res.FirstID = it.ID
		}
		res.Eligible++
		res.LastID = it.ID
		return nil
	})
	res.Archive = a
	if err != nil {
		return res, err
	}
	if !a.Trailer.Complete {
		return res, archiveErr("the archive is incomplete (it stops at entry %d)", a.Trailer.LastID)
	}
	if !o.Apply || res.Eligible == 0 {
		return res, nil
	}

	var guard string
	if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='trigger' AND name='audit_log_no_delete' AND tbl_name='audit_log'`).Scan(&guard); err != nil {
		return res, fmt.Errorf("the audit log's append-only DELETE guard is missing; refusing to prune: %w", err)
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name='audit_log_no_update' AND tbl_name='audit_log'`).Scan(&n); err != nil || n != 1 {
		return res, fmt.Errorf("the audit log's append-only UPDATE guard is missing; refusing to prune")
	}

	// Record first: these become the newest entries, so the newest ID survives the delete.
	detail := map[string]any{"archiveId": a.ArchiveID, "archiveSha256": a.FileSHA256, "scope": o.Scope.String(), "cutoff": cutoff,
		"rows": res.Eligible, "firstId": res.FirstID, "lastId": res.LastID}
	if res.AuditID, err = write(ctx, tx, Entry{TenantID: scopeTenant, ActorKind: KindOperator, Action: "audit.pruned", Target: a.ArchiveID, Detail: detail}); err != nil {
		return res, err
	}
	if o.Scope.All {
		// Each tenant's own trail shows what left it.
		rows, err := tx.QueryContext(ctx, `SELECT tenant_id, COUNT(*), MIN(id), MAX(id) FROM audit_log WHERE id IN (SELECT id FROM temp.audit_prune_ids) AND tenant_id<>0 GROUP BY tenant_id ORDER BY tenant_id`)
		if err != nil {
			return res, err
		}
		type part struct{ tenant, rows, first, last int64 }
		var parts []part
		for rows.Next() {
			var p part
			if err := rows.Scan(&p.tenant, &p.rows, &p.first, &p.last); err != nil {
				rows.Close()
				return res, err
			}
			parts = append(parts, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, err
		}
		for _, p := range parts {
			if _, err := write(ctx, tx, Entry{TenantID: p.tenant, ActorKind: KindOperator, Action: "audit.pruned", Target: a.ArchiveID,
				Detail: map[string]any{"archiveId": a.ArchiveID, "archiveSha256": a.FileSHA256, "scope": o.Scope.String(), "cutoff": cutoff,
					"rows": p.rows, "firstId": p.first, "lastId": p.last}}); err != nil {
				return res, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_prunes(archive_id, archive_sha256, all_tenants, tenant_id, cutoff, first_id, last_id, rows, audit_id) VALUES(?,?,?,?,?,?,?,?,?)`,
		a.ArchiveID, a.FileSHA256, o.Scope.All, scopeTenant, cutoff, res.FirstID, res.LastID, res.Eligible, res.AuditID); err != nil {
		return res, err
	}

	if _, err := tx.ExecContext(ctx, `DROP TRIGGER audit_log_no_delete`); err != nil {
		return res, err
	}
	if testHookAfterDrop != nil {
		if err := testHookAfterDrop(); err != nil {
			return res, err
		}
	}
	r, err := tx.ExecContext(ctx, `DELETE FROM audit_log WHERE id IN (SELECT id FROM temp.audit_prune_ids)`)
	if err != nil {
		return res, err
	}
	if deleted, err := r.RowsAffected(); err != nil || deleted != res.Eligible {
		return res, fmt.Errorf("deleted %d entries, expected %d: rolled back", deleted, res.Eligible)
	}
	if _, err := tx.ExecContext(ctx, guard); err != nil {
		return res, err
	}
	var restored string
	if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='trigger' AND name='audit_log_no_delete' AND tbl_name='audit_log'`).Scan(&restored); err != nil || restored != guard {
		return res, errors.New("couldn't restore the append-only guard: rolled back")
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE temp.audit_prune_ids`); err != nil {
		return res, err
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	res.Applied = true
	return res, nil
}
