package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

// Operator commands work on the database directly. Run them with the server stopped (one
// process per database), e.g. `docker compose run --rm --no-deps unbottle unbottle-server tenants`.

func openData() (*sql.DB, error) {
	return db.Open(filepath.Join(env("UNBOTTLE_DATA_DIR", "./data"), "unbottle.db"))
}

func listTenants(ctx context.Context) error {
	d, err := openData()
	if err != nil {
		return err
	}
	defer d.Close()
	rows, err := d.QueryContext(ctx, `SELECT t.slug, t.kind, t.status, COALESCE(t.workos_org_id,''),
		(SELECT COUNT(*) FROM tenant_members m WHERE m.tenant_id=t.id AND m.status='active'),
		COALESCE((SELECT group_concat(r.name || CASE WHEN r.github_owner<>'' THEN ' (' || r.github_owner || '/' || r.github_repo ||
		  CASE WHEN r.identity_conflict<>'' THEN ', IDENTITY CONFLICT: run bind-github-repo' WHEN r.github_repo_id=0 THEN ', unbound: run bind-github-repo' ELSE '' END || ')'
		  ELSE ' (local)' END, ', ')
		  FROM repos r WHERE r.tenant_id=t.id), '')
		FROM tenants t ORDER BY t.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TENANT\tKIND\tSTATUS\tWORKOS ORG\tACTIVE MEMBERS\tREPOSITORIES")
	for rows.Next() {
		var slug, kind, status, org, repos string
		var members int
		if err := rows.Scan(&slug, &kind, &status, &org, &members, &repos); err != nil {
			return err
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n", slug, kind, status, org, members, repos)
	}
	return tw.Flush()
}

// adoptRepo moves one repository (with its PRs, discussion, media records and queued sync
// work) out of the quarantined legacy tenant (or the single-user development tenant) into a
// tenant whose owner has confirmed the data belongs to them. Nothing is assigned
// automatically.
func adoptRepo(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("adopt-repo", flag.ContinueOnError)
	repo := fs.String("repo", "", "repository name in the legacy tenant")
	to := fs.String("to", "", "destination tenant slug")
	from := fs.String("from", "legacy", "source tenant: legacy (quarantined pre-tenancy data) or local (development mode)")
	confirm := fs.String("confirm-owner", "", "who confirmed ownership, and how (recorded in the audit log)")
	githubRepoID := fs.Int64("github-repo-id", 0, "for a GitHub repository without a recorded identity: its numeric ID, verified by the operator (see bind-github-repo)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *repo == "" || *to == "" {
		return errors.New("usage: unbottle-server adopt-repo --repo <name> --to <tenant> --confirm-owner \"<statement>\"")
	}
	fromID := map[string]int64{"legacy": 1, "local": 3}[*from]
	if fromID == 0 {
		return errors.New("--from must be legacy or local: repositories in workspaces aren't moved between them")
	}
	if len(strings.TrimSpace(*confirm)) < 10 {
		return errors.New(`--confirm-owner must record who confirmed the destination owns this data, e.g. "Jane Doe (CTO) confirmed by email on 2026-10-23"`)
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
	var toID int64
	var kind, status string
	if err := tx.QueryRowContext(ctx, `SELECT id, kind, status FROM tenants WHERE slug=?`, *to).Scan(&toID, &kind, &status); err != nil {
		return fmt.Errorf("tenant %q not found (configure it and start the server once first)", *to)
	}
	if kind == "quarantine" || toID == fromID {
		return errors.New("the destination must be another, non-quarantine tenant")
	}
	var repoID int64
	var owner, name string
	if err := tx.QueryRowContext(ctx, `SELECT id, github_owner, github_repo FROM repos WHERE tenant_id=? AND name=?`, fromID, *repo).Scan(&repoID, &owner, &name); err != nil {
		return fmt.Errorf("no repository %q in the %s tenant", *repo, *from)
	}
	var clash int64
	tx.QueryRowContext(ctx, `SELECT id FROM repos WHERE tenant_id=? AND name=?`, toID, *repo).Scan(&clash)
	if clash != 0 {
		return fmt.Errorf("tenant %q already has a repository named %q", *to, *repo)
	}
	if owner != "" {
		tx.QueryRowContext(ctx, `SELECT id FROM repos WHERE tenant_id NOT IN (?, ?) AND github_owner=? COLLATE NOCASE AND github_repo=? COLLATE NOCASE`, fromID, toID, owner, name).Scan(&clash)
		if clash != 0 {
			return fmt.Errorf("%s/%s is already registered in another tenant", owner, name)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repos SET tenant_id=? WHERE id=?`, toID, repoID); err != nil {
		return err
	}
	if *githubRepoID > 0 {
		if owner == "" {
			return errors.New("--github-repo-id applies to GitHub repositories only")
		}
		var known int64
		tx.QueryRowContext(ctx, `SELECT github_repo_id FROM repos WHERE id=?`, repoID).Scan(&known)
		if known != 0 && known != *githubRepoID {
			return fmt.Errorf("this repository is already bound to GitHub repository %d; use bind-github-repo to change it", known)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repos SET github_repo_id=?, identity_conflict='' WHERE id=?`, *githubRepoID, repoID); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE sync_jobs SET tenant_id=? WHERE pr_id IN (SELECT id FROM prs WHERE repo_id=?)`, toID, repoID)
	if err != nil {
		return err
	}
	jobs, _ := res.RowsAffected()
	if _, err := tx.ExecContext(ctx, `DELETE FROM repo_grants WHERE repo_id=?`, repoID); err != nil {
		return err
	}
	var publishedStore string
	tx.QueryRowContext(ctx, `SELECT published_store FROM repos WHERE id=?`, repoID).Scan(&publishedStore)
	if _, err := tx.ExecContext(ctx, `UPDATE repos SET visibility='private', published_store='' WHERE id=?`, repoID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM published_branches WHERE repo_id=?`, repoID); err != nil {
		return err
	}
	var prs int
	tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM prs WHERE repo_id=?`, repoID).Scan(&prs)
	audit.Record(ctx, tx, audit.Entry{TenantID: toID, ActorKind: audit.KindOperator, Action: "repo.adopted", Target: fmt.Sprintf("repo:%d", repoID),
		Detail: map[string]any{"repo": *repo, "from": *from, "to": *to, "githubRepoId": *githubRepoID, "confirmation": strings.TrimSpace(*confirm), "prs": prs, "syncJobs": jobs}})
	if err := tx.Commit(); err != nil {
		return err
	}
	if publishedStore != "" {
		if err := os.RemoveAll(filepath.Join(env("UNBOTTLE_DATA_DIR", "./data"), "mirrors", publishedStore+".git")); err != nil {
			fmt.Printf("note: the repository's published copy (%s) could not be removed: %v. It is no longer served; delete it by hand.\n", publishedStore, err)
		}
	}
	var bound int64
	d.QueryRowContext(ctx, `SELECT github_repo_id FROM repos WHERE id=?`, repoID).Scan(&bound)
	if owner != "" && bound == 0 {
		fmt.Printf("note: %s's GitHub repository identity isn't recorded, so it stays inaccessible until you run bind-github-repo.\n", *repo)
	}
	fmt.Printf("moved %s (%d PRs, %d sync jobs) from %s to %s. Access is still checked per user: members need their own GitHub permission (or a local grant).\n", *repo, prs, jobs, *from, *to)
	return nil
}

func printAudit(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "export":
			return auditExport(ctx, args[1:])
		case "verify":
			return auditVerify(args[1:])
		case "prune":
			return auditPrune(ctx, args[1:])
		}
	}
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	tenant := fs.String("tenant", "", "only this tenant (slug)")
	limit := fs.Int("limit", 100, "entries to print (at most 500)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := openData()
	if err != nil {
		return err
	}
	defer d.Close()
	var tid int64
	if *tenant != "" {
		if err := d.QueryRowContext(ctx, `SELECT id FROM tenants WHERE slug=?`, *tenant).Scan(&tid); err != nil {
			return fmt.Errorf("tenant %q not found", *tenant)
		}
	}
	items, err := audit.List(ctx, d, tid, 0, *limit)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tAT\tTENANT\tACTOR\tACTION\tTARGET\tDETAIL")
	for _, it := range items {
		fmt.Fprintf(tw, "%d\t%s\t%d\t%s:%d\t%s\t%s\t%s\n", it.ID, it.At, it.TenantID, it.ActorKind, it.ActorID, it.Action, it.Target, it.Detail)
	}
	return tw.Flush()
}

// claimAccount gives a WorkOS user the account from GitHub sign-in that holds a GitHub
// account (by numeric ID), keeping its history and queued work. For people who can't
// complete the in-app claim (link GitHub, then confirm). The operator records who confirmed
// that the WorkOS user and the GitHub account are the same person.
func claimAccount(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("claim-account", flag.ContinueOnError)
	githubID := fs.Int64("github-id", 0, "numeric GitHub account ID held by the old account (gh api users/<login> --jq .id)")
	workosUser := fs.String("workos-user", "", "WorkOS user ID (user_…) to give the account to")
	confirm := fs.String("confirm-owner", "", "who confirmed both identities belong to the same person, and how (recorded in the audit log)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *githubID <= 0 || !strings.HasPrefix(*workosUser, "user_") {
		return errors.New(`usage: unbottle-server claim-account --github-id <number> --workos-user user_… --confirm-owner "<statement>"`)
	}
	if len(strings.TrimSpace(*confirm)) < 10 {
		return errors.New(`--confirm-owner must record who confirmed the identities, e.g. "Jane Doe confirmed in person with IT ticket 123 on 2026-10-24"`)
	}
	d, err := openData()
	if err != nil {
		return err
	}
	defer d.Close()
	a := &auth.Service{DB: d}
	legacy, ok := a.LegacyHolder(ctx, *githubID)
	if !ok {
		return fmt.Errorf("no claimable account holds GitHub account %d (it may already belong to a WorkOS user)", *githubID)
	}
	var newID int64
	d.QueryRowContext(ctx, `SELECT id FROM users WHERE workos_user_id=? AND status='active'`, *workosUser).Scan(&newID)
	if err := a.ClaimLegacyAccount(ctx, legacy, newID, *githubID, *workosUser, "operator", map[string]any{"confirmation": strings.TrimSpace(*confirm)}); err != nil {
		return err
	}
	fmt.Printf("account %d (GitHub %d) now belongs to WorkOS user %s", legacy, *githubID, *workosUser)
	if newID != 0 {
		fmt.Printf("; account %d was merged into it", newID)
	}
	fmt.Println(". Its old GitHub sign-in sessions and tokens were ended; repository access is re-verified on next use.")
	return nil
}

// bindGitHubRepo records which GitHub repository (by immutable ID) a repository is: for data
// from before IDs were recorded, and to resolve an identity conflict (the path now resolves
// to another repository, or it was renamed and its old path reused). The operator verifies
// the ID independently, e.g. `gh api repos/OWNER/NAME --jq .id` and that the repository's
// PRs match the ones Unbottle holds; it is never inferred from the current path.
func bindGitHubRepo(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("bind-github-repo", flag.ContinueOnError)
	repo := fs.String("repo", "", "repository name")
	tenant := fs.String("tenant", "", "tenant slug the repository is in (legacy for quarantined data)")
	id := fs.Int64("github-repo-id", 0, "the GitHub repository's numeric ID, verified by the operator")
	owner := fs.String("github-owner", "", "new owner, if the repository was renamed or moved")
	name := fs.String("github-name", "", "new name, if the repository was renamed")
	confirm := fs.String("confirm-owner", "", "who verified this is the same repository, and how (recorded in the audit log)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *repo == "" || *tenant == "" || *id <= 0 || (*owner == "") != (*name == "") {
		return errors.New(`usage: unbottle-server bind-github-repo --repo <name> --tenant <slug> --github-repo-id <n> --confirm-owner "<statement>" [--github-owner <o> --github-name <r>]`)
	}
	if len(strings.TrimSpace(*confirm)) < 10 {
		return errors.New(`--confirm-owner must record who verified the repository, e.g. "ops@ verified gh api repos/acme/web --jq .id and PR #12 on 2026-10-24"`)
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
	var repoID, tenantID, oldID int64
	var oldOwner, oldName, conflict string
	if err := tx.QueryRowContext(ctx, `SELECT r.id, r.tenant_id, r.github_repo_id, r.github_owner, r.github_repo, r.identity_conflict FROM repos r JOIN tenants t ON t.id=r.tenant_id
		WHERE t.slug=? AND r.name=?`, *tenant, *repo).Scan(&repoID, &tenantID, &oldID, &oldOwner, &oldName, &conflict); err != nil {
		return fmt.Errorf("no repository %q in tenant %q", *repo, *tenant)
	}
	if oldOwner == "" {
		return errors.New("that repository isn't linked to GitHub")
	}
	var other int64
	tx.QueryRowContext(ctx, `SELECT id FROM repos WHERE github_repo_id=? AND id<>?`, *id, repoID).Scan(&other)
	if other != 0 {
		return fmt.Errorf("GitHub repository %d is already bound to Unbottle repository %d", *id, other)
	}
	newOwner, newName := oldOwner, oldName
	if *owner != "" {
		newOwner, newName = *owner, *name
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repos SET github_repo_id=?, identity_conflict='', github_owner=?, github_repo=?,
		source=CASE WHEN source LIKE 'https://github.com/%' THEN ? ELSE source END WHERE id=?`,
		*id, newOwner, newName, "https://github.com/"+newOwner+"/"+newName+".git", repoID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM repo_grants WHERE repo_id=? AND source='github'`, repoID); err != nil {
		return err
	}
	audit.Record(ctx, tx, audit.Entry{TenantID: tenantID, ActorKind: audit.KindOperator, Action: "repo.github_bound", Target: fmt.Sprintf("repo:%d", repoID),
		Detail: map[string]any{"githubRepoId": *id, "previousId": oldID, "previousConflict": conflict, "from": oldOwner + "/" + oldName, "to": newOwner + "/" + newName,
			"confirmation": strings.TrimSpace(*confirm)}})
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Printf("%s is now GitHub repository %d (%s/%s). Access is re-verified per user on next use.\n", *repo, *id, newOwner, newName)
	return nil
}

// auditScope resolves --tenant/--all: exactly one is required, so a whole-database export
// or prune is always explicit.
func auditScope(ctx context.Context, d *sql.DB, tenant string, all bool) (audit.Scope, error) {
	if (tenant == "") == !all {
		return audit.Scope{}, errors.New("choose the scope: --tenant <slug> or --all")
	}
	if all {
		return audit.Scope{All: true}, nil
	}
	var id int64
	if err := d.QueryRowContext(ctx, `SELECT id FROM tenants WHERE slug=?`, tenant).Scan(&id); err != nil {
		return audit.Scope{}, fmt.Errorf("tenant %q not found", tenant)
	}
	return audit.Scope{TenantID: id, Tenant: tenant}, nil
}

func parseWhen(name, v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	t, err := audit.ParseTime(v)
	if err != nil {
		return t, fmt.Errorf("--%s: %w", name, err)
	}
	return t, nil
}

// auditExport writes an audit archive (see docs/audit-operations.md). The file is created
// private (0600), never overwrites anything, appears only once complete and synced, and is
// read back and verified before the command succeeds. Safe while the server runs.
func auditExport(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("audit export", flag.ContinueOnError)
	out := fs.String("out", "", "archive file to create (must not exist); - writes to stdout (can't back a prune unless saved privately)")
	tenant := fs.String("tenant", "", "export this tenant's entries (slug)")
	all := fs.Bool("all", false, "export every tenant's entries, including system-wide ones")
	after := fs.Int64("after-id", 0, "only entries with a higher ID (continue from a previous archive's lastId)")
	through := fs.Int64("through-id", 0, "only entries up to this ID (default: the newest when the export starts)")
	since := fs.String("since", "", "only entries at or after this time (RFC 3339 or YYYY-MM-DD, UTC)")
	until := fs.String("until", "", "only entries before this time")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("usage: unbottle-server audit export --out <file> (--tenant <slug> | --all) [--after-id N] [--through-id N] [--since T] [--until T]")
	}
	o := audit.ExportOptions{Source: audit.SourceOperator, AfterID: *after, ThroughID: *through}
	var err error
	if o.Since, err = parseWhen("since", *since); err != nil {
		return err
	}
	if o.Until, err = parseWhen("until", *until); err != nil {
		return err
	}
	d, err := openData()
	if err != nil {
		return err
	}
	defer d.Close()
	if o.Scope, err = auditScope(ctx, d, *tenant, *all); err != nil {
		return err
	}
	var res audit.ExportResult
	if *out == "-" {
		res, err = audit.Export(ctx, d, os.Stdout, o)
	} else {
		err = audit.WriteArchiveFile(*out, func(w io.Writer) error {
			var err error
			res, err = audit.Export(ctx, d, w, o)
			return err
		})
		if err == nil {
			var back audit.Archive
			if back, err = audit.VerifyFile(*out); err == nil && back.FileSHA256 != res.FileSHA256 {
				err = errors.New("the archive on disk differs from what was written")
			}
			if err != nil {
				err = fmt.Errorf("read-back verification of %s failed: %w", *out, err)
			}
		}
	}
	if err != nil {
		return err
	}
	tenantID := int64(0)
	if !o.Scope.All {
		tenantID = o.Scope.TenantID
	}
	audit.Record(ctx, d, audit.Entry{TenantID: tenantID, ActorKind: audit.KindOperator, Action: "audit.exported", Target: res.ArchiveID,
		Detail: map[string]any{"via": "operator", "scope": o.Scope.String(), "afterId": res.AfterID, "throughId": res.ThroughID, "since": res.Since, "until": res.Until,
			"rows": res.Trailer.Rows, "firstId": res.Trailer.FirstID, "lastId": res.Trailer.LastID, "sha256": res.FileSHA256}})
	msg := fmt.Sprintf("archive %s: %d entries of %s (IDs %d–%d, bound %d–%d), sha256 %s\n", res.ArchiveID, res.Trailer.Rows, o.Scope,
		res.Trailer.FirstID, res.Trailer.LastID, res.AfterID, res.ThroughID, res.FileSHA256)
	if *out == "-" {
		fmt.Fprint(os.Stderr, msg)
		return nil
	}
	fmt.Printf("wrote and verified %s\n%s", *out, msg)
	return nil
}

// auditVerify checks an archive file on its own: format, checksums, order and bounds.
func auditVerify(args []string) error {
	fs := flag.NewFlagSet("audit verify", flag.ContinueOnError)
	path := fs.String("archive", "", "archive file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *path == "" {
		return errors.New("usage: unbottle-server audit verify --archive <file>")
	}
	a, err := audit.VerifyFile(*path)
	if err != nil {
		return err
	}
	fmt.Printf("ok: archive %s from database %s (%s export) covers %s, IDs %d–%d: %d entries (%d–%d), complete=%t, sha256 %s\n",
		a.ArchiveID, a.DatabaseID, a.Source, a.Scope(), a.AfterID+1, a.ThroughID, a.Trailer.Rows, a.Trailer.FirstID, a.Trailer.LastID, a.Trailer.Complete, a.FileSHA256)
	return nil
}

// retentionDays reads UNBOTTLE_AUDIT_RETENTION_DAYS: unset, empty or 0 keeps the audit log
// forever.
func retentionDays() (int, error) {
	v := strings.TrimSpace(os.Getenv("UNBOTTLE_AUDIT_RETENTION_DAYS"))
	if v == "" || v == "0" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("UNBOTTLE_AUDIT_RETENTION_DAYS=%q: use a number of days, or 0 to keep forever", v)
	}
	return n, nil
}

// auditPrune removes audit entries older than the retention period that an archive from
// `audit export` proves were exported. Without --apply it only verifies and reports. Stop
// the server first: the prune holds the database's write lock.
func auditPrune(ctx context.Context, args []string) error {
	def, err := retentionDays()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("audit prune", flag.ContinueOnError)
	path := fs.String("archive", "", "archive from audit export covering the entries to remove")
	tenant := fs.String("tenant", "", "the archive's tenant (slug)")
	all := fs.Bool("all", false, "the archive covers every tenant")
	days := fs.Int("retention-days", def, "keep entries newer than this many days (default $UNBOTTLE_AUDIT_RETENTION_DAYS; 0 keeps everything)")
	apply := fs.Bool("apply", false, "remove the entries (default: verify and report only)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *path == "" {
		return errors.New("usage: unbottle-server audit prune --archive <file> (--tenant <slug> | --all) [--retention-days N] [--apply]")
	}
	if *days == 0 {
		return errors.New("audit retention is disabled (entries are kept forever): set UNBOTTLE_AUDIT_RETENTION_DAYS or --retention-days to prune")
	}
	if *days < audit.MinRetentionDays {
		return fmt.Errorf("--retention-days must be at least %d", audit.MinRetentionDays)
	}
	d, err := openData()
	if err != nil {
		return err
	}
	defer d.Close()
	scope, err := auditScope(ctx, d, *tenant, *all)
	if err != nil {
		return err
	}
	now := time.Now()
	cutoff := now.Add(-time.Duration(*days) * 24 * time.Hour)
	res, err := audit.Prune(ctx, d, audit.PruneOptions{Archive: *path, Scope: scope, Cutoff: cutoff, Apply: *apply, Now: func() time.Time { return now }})
	if err != nil {
		return err
	}
	fmt.Printf("archive %s verified against this database: %d entries of %s (sha256 %s)\n", res.ArchiveID, res.Trailer.Rows, scope, res.FileSHA256)
	fmt.Printf("  older than %s (%d days): %d", audit.FormatTime(cutoff), *days, res.Eligible)
	if res.Eligible > 0 {
		fmt.Printf(" (IDs %d–%d)", res.FirstID, res.LastID)
	}
	fmt.Printf("; newer, kept: %d; removed by an earlier prune: %d\n", res.Kept, res.AlreadyPruned)
	switch {
	case res.Applied:
		fmt.Printf("removed %d entries (recorded as audit entry %d). Keep the archive: it is now the only copy.\n", res.Eligible, res.AuditID)
	case res.Eligible == 0:
		fmt.Println("nothing to remove.")
	default:
		fmt.Println("dry run: nothing removed. Run again with --apply to remove them.")
	}
	return nil
}
