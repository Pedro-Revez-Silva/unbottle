package auth

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestTokenRejectionHintsNeverIncludeClaimValues(t *testing.T) {
	encode := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	header := encode(map[string]any{"alg": "RS256", "kid": "key"})
	for _, tc := range []struct {
		issuer string
		aud    any
		want   string
	}{
		{"https://api.workos.com/", "client_test", "signature_or_key"},
		{"https://api.workos.com/user_management/client_test", "client_test", "issuer_workos_client"},
		{"https://tenant.authkit.app", "client_test", "issuer_authkit_domain"},
		{"private-sentinel", "private-sentinel", "issuer_mismatch"},
		{"https://api.workos.com/", "private-sentinel", "audience_mismatch"},
		{"https://api.workos.com/", nil, "audience_null"},
	} {
		token := header + "." + encode(map[string]any{"iss": tc.issuer, "aud": tc.aud, "sub": "private-sentinel", "email": "private-sentinel"}) + ".invalid-signature"
		got := tokenRejectionHint(token, WorkOSConfig{ClientID: "client_test"})
		if got != tc.want || strings.Contains(got, "private-sentinel") {
			t.Fatalf("hint %q, expected %q without claim values", got, tc.want)
		}
	}
}
