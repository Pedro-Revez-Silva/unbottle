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

func TestGitHubOAuthClientSecretFile(t *testing.T) {
	data := t.TempDir()
	d, err := db.Open(filepath.Join(data, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	f := filepath.Join(data, "oauth-client-secret")
	if err := os.WriteFile(f, []byte("fixture-client-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UNBOTTLE_SECRET", strings.Repeat("s", 40))
	t.Setenv("UNBOTTLE_GITHUB_CLIENT_ID", "fixture-client")
	t.Setenv("UNBOTTLE_GITHUB_CLIENT_SECRET", "")
	t.Setenv("UNBOTTLE_GITHUB_CLIENT_SECRET_FILE", f)
	t.Setenv("UNBOTTLE_GITHUB_APP_ID", "")
	t.Setenv("UNBOTTLE_GITHUB_BOT_TOKEN", "")
	t.Setenv("UNBOTTLE_GITHUB_APP_SLUG", "")
	srv := &api.Server{PublicURL: "https://unbottle.example.test"}
	if err := configureAuth(context.Background(), srv, d, auth.ModeGitHub, data); err != nil {
		t.Fatal(err)
	}
	if srv.Auth.OAuth == nil || srv.Auth.OAuth.ClientSecret != "fixture-client-secret" || srv.Bot != nil {
		t.Fatal("OAuth-only file configuration was not loaded correctly")
	}
	t.Setenv("UNBOTTLE_GITHUB_CLIENT_SECRET", "another-fixture-secret")
	if err := configureAuth(context.Background(), &api.Server{}, d, auth.ModeGitHub, data); err == nil {
		t.Fatal("conflicting inline/file credentials must refuse startup")
	}
}
