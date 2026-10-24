package auth_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth/workosfake"
)

func TestWorkOSClientScopedIssuerNeedsExactTrustedConfiguration(t *testing.T) {
	for _, mode := range []string{"configured", "sdk-default", "wrong-issuer", "wrong-client"} {
		t.Run(mode, func(t *testing.T) {
			client := fmt.Sprintf("client_issuer_%d", time.Now().UnixNano())
			issuer := "https://api.workos.com/user_management/" + client
			fake := workosfake.New(client)
			fake.Issuer = issuer
			fake.AddUser("user_test", "test@example.test")
			fake.SetMembership("user_test", "org_test", "active", "admin")
			if mode == "wrong-client" {
				fake.TokenClientID = "client_other"
			}
			server := httptest.NewServer(fake)
			defer server.Close()
			cfg := auth.WorkOSConfig{APIKey: "test-key", ClientID: client, BaseURL: server.URL, Issuer: issuer, NoRetry: true}
			if mode == "sdk-default" {
				cfg.Issuer = ""
			} else if mode == "wrong-issuer" {
				cfg.Issuer = "https://wrong-issuer.example.test/"
			}
			provider, err := auth.NewWorkOS(cfg)
			if err != nil {
				t.Fatal(err)
			}
			authorize, verifier, err := provider.AuthorizeURL("https://app.example.test/callback", "browser-state", "org_test")
			if err != nil {
				t.Fatal(err)
			}
			callback, err := fake.Authorize(authorize, "user_test")
			if err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(callback)
			result, err := provider.ExchangeCode(context.Background(), u.Query().Get("code"), verifier)
			if mode == "configured" {
				if err != nil || result == nil || result.UserID != "user_test" || result.OrganizationID != "org_test" {
					t.Fatalf("configured client issuer rejected: %+v %v", result, err)
				}
			} else if result != nil || !errors.Is(err, auth.ErrUpstreamDenied) {
				t.Fatalf("untrusted issuer or client accepted: %+v %v", result, err)
			}
		})
	}
}
