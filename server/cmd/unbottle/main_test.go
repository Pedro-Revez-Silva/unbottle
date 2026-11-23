package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

func TestBackupCommand(t *testing.T) {
	data := t.TempDir()
	t.Setenv("UNBOTTLE_DATA_DIR", data)
	d, err := db.Open(filepath.Join(data, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`INSERT INTO repos(tenant_id, name, source) VALUES(3, 'r', '/src')`); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := backup(ctx, nil); err == nil {
		t.Fatal("backup without a path should fail")
	}
	dst := filepath.Join(t.TempDir(), "snap.db")
	if err := backup(ctx, []string{dst}); err != nil {
		t.Fatal(err)
	}
	if err := db.Check(ctx, dst); err != nil {
		t.Fatal(err)
	}
	b, err := db.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var name string
	if err := b.QueryRow(`SELECT name FROM repos`).Scan(&name); err != nil || name != "r" {
		t.Fatalf("repo %q, %v", name, err)
	}
}

// Hosted configuration fails closed: partial or conflicting settings refuse to start, and
// GitHub-only sign-in on a public address must be chosen explicitly.
func TestModeResolutionFailsClosed(t *testing.T) {
	clear := func() {
		for _, k := range []string{"UNBOTTLE_AUTH_MODE", "UNBOTTLE_GITHUB_CLIENT_ID", "UNBOTTLE_WORKOS_API_KEY", "UNBOTTLE_WORKOS_CLIENT_ID", "UNBOTTLE_WORKOS_TENANTS"} {
			t.Setenv(k, "")
		}
	}
	cases := []struct {
		env     map[string]string
		addr    string
		want    string
		wantErr bool
	}{
		{map[string]string{}, "127.0.0.1:7420", "dev", false},
		{map[string]string{}, "0.0.0.0:7420", "", false}, // setup-only
		{map[string]string{"UNBOTTLE_GITHUB_CLIENT_ID": "x"}, "127.0.0.1:7420", "github-compat", false},
		{map[string]string{"UNBOTTLE_GITHUB_CLIENT_ID": "x"}, "0.0.0.0:7420", "", true},
		{map[string]string{"UNBOTTLE_GITHUB_CLIENT_ID": "x", "UNBOTTLE_AUTH_MODE": "github-compat"}, "0.0.0.0:7420", "github-compat", false},
		{map[string]string{"UNBOTTLE_WORKOS_CLIENT_ID": "client_x"}, "0.0.0.0:7420", "workos", false},
		{map[string]string{"UNBOTTLE_WORKOS_CLIENT_ID": "client_x", "UNBOTTLE_AUTH_MODE": "github-compat", "UNBOTTLE_GITHUB_CLIENT_ID": "x"}, "0.0.0.0:7420", "", true},
		{map[string]string{"UNBOTTLE_AUTH_MODE": "dev"}, "0.0.0.0:7420", "", true},
		{map[string]string{"UNBOTTLE_AUTH_MODE": "dev", "UNBOTTLE_WORKOS_CLIENT_ID": "client_x"}, "127.0.0.1:7420", "", true},
		{map[string]string{"UNBOTTLE_AUTH_MODE": "bogus"}, "127.0.0.1:7420", "", true},
	}
	for _, c := range cases {
		clear()
		for k, v := range c.env {
			t.Setenv(k, v)
		}
		got, err := resolveMode(c.addr)
		if (err != nil) != c.wantErr || string(got) != c.want {
			t.Errorf("%v on %s: %q %v, want %q (error %v)", c.env, c.addr, got, err, c.want, c.wantErr)
		}
	}
}

func TestIncompleteWorkOSRefusesToStart(t *testing.T) {
	data := t.TempDir()
	d, err := db.Open(filepath.Join(data, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, env := range []map[string]string{
		{"UNBOTTLE_WORKOS_CLIENT_ID": "client_x", "UNBOTTLE_WORKOS_TENANTS": "acme=org_acme01"},                                      // no API key
		{"UNBOTTLE_WORKOS_API_KEY": "sk_x", "UNBOTTLE_WORKOS_TENANTS": "acme=org_acme01"},                                            // no client ID
		{"UNBOTTLE_WORKOS_API_KEY": "sk_x", "UNBOTTLE_WORKOS_CLIENT_ID": "client_x"},                                                 // no tenants
		{"UNBOTTLE_WORKOS_API_KEY": "sk_x", "UNBOTTLE_WORKOS_CLIENT_ID": "client_x", "UNBOTTLE_WORKOS_TENANTS": "legacy=org_acme01"}, // reserved slug
		{"UNBOTTLE_WORKOS_API_KEY": "sk_x", "UNBOTTLE_WORKOS_CLIENT_ID": "client_x", "UNBOTTLE_WORKOS_TENANTS": "acme=not-an-org"},   // malformed org
		{"UNBOTTLE_WORKOS_API_KEY": "sk_x", "UNBOTTLE_WORKOS_CLIENT_ID": "client_x", "UNBOTTLE_WORKOS_TENANTS": "acme=org_acme01", "UNBOTTLE_SECRET": "short"},
	} {
		for _, k := range []string{"UNBOTTLE_WORKOS_API_KEY", "UNBOTTLE_WORKOS_CLIENT_ID", "UNBOTTLE_WORKOS_TENANTS", "UNBOTTLE_GITHUB_CLIENT_ID"} {
			t.Setenv(k, "")
		}
		t.Setenv("UNBOTTLE_SECRET", "0123456789abcdef0123456789abcdef")
		for k, v := range env {
			t.Setenv(k, v)
		}
		srv := &api.Server{PublicURL: "https://unbottle.example"}
		if err := configureAuth(context.Background(), srv, d, auth.ModeWorkOS, data); err == nil {
			t.Errorf("started with incomplete WorkOS configuration %v", env)
		}
	}
	// Rebinding a configured tenant slug to another organization is refused.
	t.Setenv("UNBOTTLE_WORKOS_API_KEY", "sk_x")
	t.Setenv("UNBOTTLE_WORKOS_CLIENT_ID", "client_x")
	t.Setenv("UNBOTTLE_SECRET", "0123456789abcdef0123456789abcdef")
	t.Setenv("UNBOTTLE_WORKOS_TENANTS", "acme=org_acme01")
	if err := configureAuth(context.Background(), &api.Server{PublicURL: "https://unbottle.example"}, d, auth.ModeWorkOS, data); err != nil {
		t.Fatalf("complete configuration: %v", err)
	}
	t.Setenv("UNBOTTLE_WORKOS_TENANTS", "acme=org_other01")
	if err := configureAuth(context.Background(), &api.Server{PublicURL: "https://unbottle.example"}, d, auth.ModeWorkOS, data); err == nil {
		t.Fatal("tenant silently rebound to another organization")
	}
	// Plain HTTP on a public host is refused for WorkOS (cookies and redirects need TLS).
	t.Setenv("UNBOTTLE_WORKOS_TENANTS", "acme=org_acme01")
	if err := configureAuth(context.Background(), &api.Server{PublicURL: "http://unbottle.example"}, d, auth.ModeWorkOS, data); err == nil {
		t.Fatal("WorkOS mode accepted a non-TLS public URL")
	}
}

// Quarantined legacy repositories move to a tenant only by an explicit, recorded operator
// action.
func TestAdoptRepo(t *testing.T) {
	data := t.TempDir()
	t.Setenv("UNBOTTLE_DATA_DIR", data)
	d, err := db.Open(filepath.Join(data, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	d.Exec(`INSERT INTO repos(id, tenant_id, name, source, github_owner, github_repo) VALUES(1, 1, 'web', 'https://github.com/o/web.git', 'o', 'web')`)
	d.Exec(`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(1, 1, 'Legacy', 'main', 'feat')`)
	d.Exec(`INSERT INTO sync_jobs(kind, pr_id, entity, actor, tenant_id) VALUES('comment.create', 1, 'comment:1', 'alice', 1)`)
	d.Exec(`INSERT INTO tenants(slug, kind, workos_org_id) VALUES('acme', 'workos', 'org_acme01')`)
	d.Close()
	ctx := context.Background()
	if err := adoptRepo(ctx, []string{"--repo", "web", "--to", "acme"}); err == nil {
		t.Fatal("adopted without an ownership confirmation")
	}
	if err := adoptRepo(ctx, []string{"--repo", "web", "--to", "legacy", "--confirm-owner", "someone said so, really"}); err == nil {
		t.Fatal("adopted into the quarantine")
	}
	if err := adoptRepo(ctx, []string{"--repo", "web", "--to", "acme", "--confirm-owner", "Jane Doe (CTO) confirmed by email 2026-10-23"}); err != nil {
		t.Fatal(err)
	}
	d, _ = db.Open(filepath.Join(data, "unbottle.db"))
	defer d.Close()
	var tenant, jobTenant int64
	var detail string
	d.QueryRow(`SELECT tenant_id FROM repos WHERE id=1`).Scan(&tenant)
	d.QueryRow(`SELECT tenant_id FROM sync_jobs`).Scan(&jobTenant)
	d.QueryRow(`SELECT detail FROM audit_log WHERE action='repo.adopted'`).Scan(&detail)
	if tenant <= 3 || jobTenant != tenant || !strings.Contains(detail, "Jane Doe") {
		t.Fatalf("adoption: repo tenant %d, job tenant %d, audit %q", tenant, jobTenant, detail)
	}
	if err := adoptRepo(ctx, []string{"--repo", "web", "--to", "acme", "--confirm-owner", "Jane Doe (CTO) confirmed by email 2026-10-23"}); err == nil {
		t.Fatal("adopted a repository that isn't quarantined")
	}

	store := filepath.Join(data, "mirrors", "published", "pub.git")
	os.MkdirAll(store, 0o755)
	d.Exec(`INSERT INTO repos(id, tenant_id, name, source, authority, mirror, visibility, published_store) VALUES(2, 3, 'notes', '', 'local', 'store/full', 'public', 'published/pub')`)
	if _, err := d.Exec(`INSERT INTO published_branches(repo_id, name, tip) VALUES(2, 'main', 'abc')`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if err := adoptRepo(ctx, []string{"--repo", "notes", "--from", "local", "--to", "acme", "--confirm-owner", "Jane Doe (CTO) confirmed by email 2026-10-23"}); err != nil {
		t.Fatal(err)
	}
	d, _ = db.Open(filepath.Join(data, "unbottle.db"))
	defer d.Close()
	var visibility, published string
	var publications int
	d.QueryRow(`SELECT visibility, published_store FROM repos WHERE id=2`).Scan(&visibility, &published)
	d.QueryRow(`SELECT COUNT(*) FROM published_branches WHERE repo_id=2`).Scan(&publications)
	if visibility != "private" || published != "" || publications != 0 {
		t.Fatalf("adopted a public repository as %s %q with %d publications", visibility, published, publications)
	}
	if _, err := os.Stat(store); !os.IsNotExist(err) {
		t.Fatalf("published store kept: %v", err)
	}
}

// claim-account: an operator gives a WorkOS user the account from GitHub sign-in, keeping
// its comments, drafts and queued work, ending its old credentials, and recording it.
func TestClaimAccountCommand(t *testing.T) {
	data := t.TempDir()
	t.Setenv("UNBOTTLE_DATA_DIR", data)
	d, err := db.Open(filepath.Join(data, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_acme01')`,
		`INSERT INTO repos(id, tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(1, 10, 'web', '/x', 'o', 'web', 77)`,
		`INSERT INTO prs(id, repo_id, title, base_ref, head_ref, author, author_id) VALUES(1, 1, 'Legacy', 'main', 'feat', 'olduser', 1)`,
		`INSERT INTO users(id, github_id, login) VALUES(1, 4242, 'olduser')`,
		`INSERT INTO users(id, workos_user_id, email) VALUES(2, 'user_jane', 'jane@acme.test')`,
		`INSERT INTO tenant_members(tenant_id, user_id, status) VALUES(2, 1, 'active'), (10, 2, 'active')`,
		`INSERT INTO comments(pr_id, author, author_id, body) VALUES(1, 'olduser', 1, 'published'), (1, 'olduser', 1, 'draft')`,
		`UPDATE comments SET pending=1, file_path='a.go', line=1 WHERE body='draft'`,
		`INSERT INTO comments(pr_id, author, author_id, body) VALUES(1, 'jane', 2, 'written since WorkOS')`,
		`INSERT INTO sync_jobs(kind, pr_id, entity, actor, actor_id, actor_github_id, tenant_id, state, block_reason) VALUES('comment.create', 1, 'comment:1', 'olduser', 1, 4242, 10, 'blocked', 'auth')`,
		`INSERT INTO sessions(id_hash, user_id, csrf, expires_at, tenant_id) VALUES('old', 1, 'c', '2999-01-01T00:00:00Z', 2), ('new', 2, 'c', '2999-01-01T00:00:00Z', 10)`,
		`INSERT INTO api_tokens(user_id, tenant_id, name, hash, prefix, expires_at) VALUES(1, 2, 'old', 'h1', 'p', '2999-01-01T00:00:00Z')`,
		`INSERT INTO users(id, github_id, login, workos_user_id) VALUES(3, 5555, 'taken', 'user_other')`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	d.Close()
	ctx := context.Background()
	for _, bad := range [][]string{
		{"--github-id", "4242", "--workos-user", "user_jane"},                                                   // no confirmation
		{"--github-id", "5555", "--workos-user", "user_jane", "--confirm-owner", "operator checked identities"}, // already tied to a WorkOS user
		{"--github-id", "9999", "--workos-user", "user_jane", "--confirm-owner", "operator checked identities"}, // nobody holds it
	} {
		if err := claimAccount(ctx, bad); err == nil {
			t.Fatalf("claim-account %v succeeded", bad)
		}
	}
	if err := claimAccount(ctx, []string{"--github-id", "4242", "--workos-user", "user_jane", "--confirm-owner", "Jane confirmed in person, IT ticket 123"}); err != nil {
		t.Fatal(err)
	}
	d, _ = db.Open(filepath.Join(data, "unbottle.db"))
	defer d.Close()
	one := func(q string) any {
		var v any
		if err := d.QueryRow(q).Scan(&v); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return v
	}
	if one(`SELECT workos_user_id FROM users WHERE id=1`) != "user_jane" || one(`SELECT status FROM users WHERE id=2`) != "merged" || one(`SELECT github_id FROM users WHERE id=1`) != int64(4242) {
		t.Fatal("identities not moved to the old account")
	}
	if one(`SELECT COUNT(*) FROM comments WHERE author_id=1`) != int64(3) || one(`SELECT pending FROM comments WHERE body='draft'`) != int64(1) {
		t.Fatal("comments and drafts not kept with the account")
	}
	if one(`SELECT actor_id FROM sync_jobs`) != int64(1) || one(`SELECT user_id FROM sessions WHERE id_hash='new'`) != int64(1) {
		t.Fatal("queued work or the WorkOS session lost")
	}
	if one(`SELECT COUNT(*) FROM sessions WHERE id_hash='old'`) != int64(0) || one(`SELECT COUNT(*) FROM api_tokens`) != int64(0) {
		t.Fatal("old GitHub sign-in credentials survived")
	}
	if one(`SELECT COUNT(*) FROM tenant_members WHERE user_id=1 AND tenant_id=10`) != int64(1) {
		t.Fatal("workspace membership not moved")
	}
	if !strings.Contains(one(`SELECT detail FROM audit_log WHERE action='account.claimed'`).(string), "IT ticket 123") {
		t.Fatal("claim not audited with its confirmation")
	}
}

// bind-github-repo and adopt-repo --github-repo-id record a repository's GitHub identity
// only by an operator's explicit, recorded statement.
func TestBindGitHubRepoCommand(t *testing.T) {
	data := t.TempDir()
	t.Setenv("UNBOTTLE_DATA_DIR", data)
	d, err := db.Open(filepath.Join(data, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	d.Exec(`INSERT INTO tenants(slug, kind, workos_org_id) VALUES('acme', 'workos', 'org_acme01')`)
	d.Exec(`INSERT INTO repos(id, tenant_id, name, source, github_owner, github_repo) VALUES(1, 1, 'web', 'https://github.com/o/web.git', 'o', 'web')`)
	d.Exec(`INSERT INTO repos(id, tenant_id, name, source, github_owner, github_repo, github_repo_id, identity_conflict) VALUES(2, 1, 'api', 'https://github.com/o/api.git', 'o', 'api', 5, 'now 9')`)
	d.Close()
	ctx := context.Background()
	if err := adoptRepo(ctx, []string{"--repo", "web", "--to", "acme", "--github-repo-id", "7", "--confirm-owner", "Jane Doe confirmed by email 2026-10-24"}); err != nil {
		t.Fatal(err)
	}
	if err := bindGitHubRepo(ctx, []string{"--repo", "api", "--tenant", "legacy", "--github-repo-id", "7", "--confirm-owner", "ops verified gh api ids"}); err == nil {
		t.Fatal("two repositories bound to one GitHub repository")
	}
	if err := bindGitHubRepo(ctx, []string{"--repo", "api", "--tenant", "legacy", "--github-repo-id", "5"}); err == nil {
		t.Fatal("bound without a confirmation")
	}
	if err := bindGitHubRepo(ctx, []string{"--repo", "api", "--tenant", "legacy", "--github-repo-id", "5", "--github-owner", "o", "--github-name", "api-v2",
		"--confirm-owner", "ops verified gh api repos/o/api-v2 --jq .id = 5"}); err != nil {
		t.Fatal(err)
	}
	d, _ = db.Open(filepath.Join(data, "unbottle.db"))
	defer d.Close()
	var webID, apiID int64
	var conflict, apiName, source string
	d.QueryRow(`SELECT github_repo_id FROM repos WHERE id=1`).Scan(&webID)
	d.QueryRow(`SELECT github_repo_id, identity_conflict, github_repo, source FROM repos WHERE id=2`).Scan(&apiID, &conflict, &apiName, &source)
	if webID != 7 || apiID != 5 || conflict != "" || apiName != "api-v2" || source != "https://github.com/o/api-v2.git" {
		t.Fatalf("bindings: web=%d api=%d %q %s %s", webID, apiID, conflict, apiName, source)
	}
	var n int
	d.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action IN ('repo.adopted','repo.github_bound')`).Scan(&n)
	if n != 2 {
		t.Fatalf("operator actions not audited: %d", n)
	}
}

// The Continuous Lab is off unless UNBOTTLE_CONTINUOUS_POC turns it on; any other value, or
// a store that can't be prepared, refuses to start.
func TestContinuousLabFlag(t *testing.T) {
	data := t.TempDir()
	for _, v := range []string{"", "0", "off", "false", "OFF"} {
		t.Setenv("UNBOTTLE_CONTINUOUS_POC", v)
		if o, err := continuousLab(data); err != nil || o != nil {
			t.Fatalf("%q: %v %v", v, o, err)
		}
	}
	for _, v := range []string{"yes", "2", "enabled", " on"} {
		t.Setenv("UNBOTTLE_CONTINUOUS_POC", v)
		if _, err := continuousLab(data); err == nil {
			t.Fatalf("%q accepted", v)
		}
	}
	t.Setenv("UNBOTTLE_CONTINUOUS_POC", "on")
	o, err := continuousLab(data)
	if err != nil || o == nil || o.Root() != filepath.Join(data, "continuous") {
		t.Fatalf("on: %v %v", o, err)
	}
	if fi, err := os.Stat(o.Root()); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("store dir: %v %v", fi, err)
	}
	custom := filepath.Join(t.TempDir(), "lab")
	t.Setenv("UNBOTTLE_CONTINUOUS_DIR", custom)
	if o, err := continuousLab(data); err != nil || o.Root() != custom {
		t.Fatalf("custom dir: %v %v", o, err)
	}
	blocker := filepath.Join(t.TempDir(), "file")
	os.WriteFile(blocker, []byte("x"), 0o600)
	t.Setenv("UNBOTTLE_CONTINUOUS_DIR", filepath.Join(blocker, "sub"))
	if _, err := continuousLab(data); err == nil {
		t.Fatal("unusable store accepted")
	}
}

func TestChangesSwitch(t *testing.T) {
	newServer := func(t *testing.T) *api.Server {
		data := t.TempDir()
		d, err := db.Open(filepath.Join(data, "unbottle.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		srv := &api.Server{DB: d, MirrorRoot: filepath.Join(data, "mirrors"), Events: api.NewHub()}
		t.Cleanup(srv.DisableChanges)
		return srv
	}
	stores := func(srv *api.Server) bool {
		_, err := os.Stat(filepath.Join(srv.MirrorRoot, "change-stores"))
		return err == nil
	}
	ctx := context.Background()
	t.Setenv("UNBOTTLE_CHANGES", "maybe")
	if err := enableChanges(ctx, newServer(t)); err == nil || !strings.Contains(err.Error(), "UNBOTTLE_CHANGES must be on or off") {
		t.Fatalf("an unknown value: %v", err)
	}
	for _, off := range []string{"", "off", "0", "false"} {
		t.Setenv("UNBOTTLE_CHANGES", off)
		srv := newServer(t)
		if err := enableChanges(ctx, srv); err != nil || stores(srv) {
			t.Fatalf("%q: %v, change stores prepared: %v", off, err, stores(srv))
		}
	}
	t.Setenv("UNBOTTLE_CHANGES", "on")
	srv := newServer(t)
	if err := enableChanges(ctx, srv); err != nil || !stores(srv) {
		t.Fatalf("on: %v, change stores prepared: %v", err, stores(srv))
	}

	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "git"), []byte("#!/bin/sh\necho 'git: unknown option' >&2\nexit 129\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fake)
	err := enableChanges(ctx, newServer(t))
	if err == nil || !strings.Contains(err.Error(), "UNBOTTLE_CHANGES is on but changes can't start") || !strings.Contains(err.Error(), "git 2.45 or later") {
		t.Fatalf("a git without the needed features: %v", err)
	}
}

func TestOnOffSettings(t *testing.T) {
	for _, name := range []string{"UNBOTTLE_REPO_VISIBILITY", "UNBOTTLE_PUBLIC_REPOS"} {
		for _, v := range []string{"", "0", "off", "false", "OFF"} {
			t.Setenv(name, v)
			if on, err := onOff(name); err != nil || on {
				t.Fatalf("%s=%q: %v %v", name, v, on, err)
			}
		}
		for _, v := range []string{"1", "on", "true", "ON"} {
			t.Setenv(name, v)
			if on, err := onOff(name); err != nil || !on {
				t.Fatalf("%s=%q: %v %v", name, v, on, err)
			}
		}
		for _, v := range []string{"yes", "2", "workspace", "public", " on"} {
			t.Setenv(name, v)
			if _, err := onOff(name); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("%s=%q accepted: %v", name, v, err)
			}
		}
	}
}

func TestRequestLogsCoverBothGitAddresses(t *testing.T) {
	for path, want := range map[string]bool{
		"/git/3.git/info/refs":        true,
		"/public/git/3.git/info/refs": true,
		"/api/public/repos/3":         true,
		"/public/repos/3":             false,
		"/api/events":                 false,
	} {
		if got := logPath(path); got != want {
			t.Errorf("logPath(%q) = %v, want %v", path, got, want)
		}
	}
}
