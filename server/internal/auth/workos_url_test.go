package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"testing"
)

func TestWorkOSAuthorizeURLSelectsAuthKitAndPreservesPKCE(t *testing.T) {
	w, err := NewWorkOS(WorkOSConfig{APIKey: "test-api-key", ClientID: "client_test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, org := range []string{"", "org_workspace"} {
		t.Run("organization="+org, func(t *testing.T) {
			raw, verifier, err := w.AuthorizeURL("https://app.example.test/auth/workos/callback", "browser-bound-state", org)
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			q := u.Query()
			if q.Get("provider") != "authkit" {
				t.Fatalf("hosted sign-in needs provider=authkit; got %q", q.Get("provider"))
			}
			if q.Get("client_id") != "client_test" || q.Get("state") != "browser-bound-state" || q.Get("organization_id") != org || q.Get("redirect_uri") != "https://app.example.test/auth/workos/callback" {
				t.Fatal("authorization identity, callback or state changed")
			}
			sum := sha256.Sum256([]byte(verifier))
			if verifier == "" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) {
				t.Fatal("authorization URL lost its matching PKCE challenge")
			}
		})
	}
}
