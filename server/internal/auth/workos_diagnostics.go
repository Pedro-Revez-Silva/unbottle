package auth

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	workos "github.com/workos/workos-go/v10"
)

// tokenRejectionHint describes a token the SDK has already refused. It never
// authenticates it, changes verification, or returns claim values or credentials.
func tokenRejectionHint(token string, cfg WorkOSConfig) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "malformed_token"
	}
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "malformed_header"
	}
	var h struct {
		Alg  string          `json:"alg"`
		Kid  string          `json:"kid"`
		Crit json.RawMessage `json:"crit"`
	}
	if json.Unmarshal(header, &h) != nil {
		return "malformed_header"
	}
	if h.Alg != "RS256" {
		return "algorithm_not_rs256"
	}
	if h.Kid == "" {
		return "missing_key_id"
	}
	if len(h.Crit) != 0 {
		return "critical_header"
	}
	claims, err := jwtPayload(token)
	if err != nil {
		return "malformed_claims"
	}
	issuer := cfg.Issuer
	if issuer == "" {
		issuer = "https://api.workos.com/"
	}
	iss, _ := claims["iss"].(string)
	if strings.TrimRight(iss, "/") != strings.TrimRight(issuer, "/") {
		if iss == "https://api.workos.com/user_management/"+cfg.ClientID {
			return "issuer_workos_client"
		}
		if strings.HasPrefix(iss, "https://") && strings.HasSuffix(strings.TrimRight(iss, "/"), ".authkit.app") {
			return "issuer_authkit_domain"
		}
		return "issuer_mismatch"
	}
	if aud, present := claims["aud"]; present {
		switch a := aud.(type) {
		case nil:
			return "audience_null"
		case string:
			if a != cfg.ClientID {
				return "audience_mismatch"
			}
		case []any:
			matches := false
			for _, v := range a {
				matches = matches || v == cfg.ClientID
			}
			if !matches {
				return "audience_mismatch"
			}
		default:
			return "audience_shape"
		}
	}
	if nbf, ok := claims["nbf"].(float64); ok && nbf > float64(time.Now().Add(time.Minute).Unix()) {
		return "not_yet_valid"
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var parsed workos.JWTClaims
	if json.Unmarshal(payload, &parsed) != nil {
		return "session_claim_shape"
	}
	return "signature_or_key"
}
