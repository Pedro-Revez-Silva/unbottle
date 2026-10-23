package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
)

// prepareRecovery applies only to a stopped, restored copy. Normal server restarts
// retain outage leases; a restore must not inherit a recent cached provider answer
// that predates a revocation made after the backup.
func prepareRecovery(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("prepare-recovery", flag.ContinueOnError)
	confirmed := fs.Bool("confirm-restored-copy", false, "the server is stopped and this is the isolated restored copy")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*confirmed || fs.NArg() != 0 {
		return errors.New("usage: unbottle-server prepare-recovery --confirm-restored-copy (server stopped; use only on a restored copy)")
	}
	d, err := openData()
	if err != nil {
		return err
	}
	defer d.Close()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	detail := map[string]int64{}
	for _, change := range []struct{ key, sql string }{
		{"sessions", `UPDATE sessions SET validated_at=0 WHERE tenant_id IN (SELECT id FROM tenants WHERE kind='workos')`},
		{"memberships", `UPDATE tenant_members SET verified_at=0, version=version+1 WHERE tenant_id IN (SELECT id FROM tenants WHERE kind='workos')`},
		{"githubGrantsCleared", `DELETE FROM repo_grants WHERE source='github'`},
	} {
		r, err := tx.ExecContext(ctx, change.sql)
		if err != nil {
			return err
		}
		if detail[change.key], err = r.RowsAffected(); err != nil {
			return err
		}
	}
	var localGrants int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM repo_grants WHERE source='local'`).Scan(&localGrants); err != nil {
		return err
	}
	detail["nativeGrantsRetained"] = localGrants
	encoded, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	// An operator mutation must not succeed without its corresponding audit record.
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_log(actor_kind, action, target, detail) VALUES(?,?,?,?)`,
		audit.KindOperator, "recovery.prepared", "restored-copy", string(encoded)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Printf("Recovery prepared: %d sessions and %d memberships require fresh WorkOS checks; %d GitHub grants cleared; %d native grants retained.\n",
		detail["sessions"], detail["memberships"], detail["githubGrantsCleared"], detail["nativeGrantsRetained"])
	fmt.Println("Keep this copy isolated until provider checks pass and native grants are reviewed for changes after the backup point.")
	return nil
}
