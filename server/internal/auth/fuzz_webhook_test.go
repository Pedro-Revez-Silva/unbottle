package auth

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/workos/workos-go/v10"
)

func FuzzWorkOSWebhookVerification(f *testing.F) {
	const secret = "whsec_fuzz"
	f.Add("", []byte(`{"id":"event_1","event":"user.deleted","data":{}}`), int64(0), false)
	f.Add("t=1, v1=00", []byte(`{}`), int64(0), false)
	f.Add("garbage", []byte(`{}`), int64(0), false)
	f.Add("t=,v1=", []byte(`{}`), int64(0), false)
	f.Add("", []byte(`{"id":"event_2","event":"session.revoked","data":{"id":"s"}}`), int64(0), true)
	f.Add("", []byte(`{"id":"event_3"}`), int64(-200_000), true)
	f.Add("", []byte(`not json`), int64(0), true)
	f.Add("", []byte(`{"id":7}`), int64(0), true)
	f.Add("", []byte(`{"ID":"event_4"}`), int64(0), true)
	f.Add("", []byte(`{"id":"event_numeric","extra":1e400}`), int64(0), true)
	f.Fuzz(func(t *testing.T, header string, body []byte, skewMillis int64, sign bool) {
		w := &sdkWorkOS{verifier: workos.NewWebhookVerifier(secret)}
		ts := strconv.FormatInt(time.Now().UnixMilli()+skewMillis%1_000_000, 10)
		sig := workos.ComputeWebhookSignature(secret, ts, string(body))
		if sign {
			header = "t=" + ts + ", v1=" + sig
		}
		ev, err := w.VerifyWebhook(header, body)
		if err != nil {
			if ev != nil {
				t.Fatalf("a refused webhook produced %+v", ev)
			}
			return
		}
		if ev == nil {
			t.Fatal("an accepted webhook produced no event")
		}
		signedAt, v1, perr := workos.ParseWebhookSignatureHeader(header)
		if perr != nil || v1 != workos.ComputeWebhookSignature(secret, signedAt, string(body)) {
			t.Fatalf("accepted header %q for body %q without a valid signature", header, body)
		}
		ms, perr := strconv.ParseInt(signedAt, 10, 64)
		if perr != nil || time.Since(time.UnixMilli(ms)).Abs() > 181*time.Second {
			t.Fatalf("accepted header %q outside the replay window", header)
		}
		var raw map[string]json.RawMessage
		if json.Unmarshal(body, &raw) != nil {
			t.Fatalf("accepted a body that isn't a JSON object: %q", body)
		}
		var expected struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(body, &expected) != nil {
			t.Fatalf("accepted a body whose id isn't a string: %q", body)
		}
		if expected.ID != ev.ID {
			t.Fatalf("event ID %q; the body says %q", ev.ID, expected.ID)
		}
	})
}

func FuzzParseTenantBindings(f *testing.F) {
	for _, seed := range []string{"", "acme=org_1", "acme=org_1,beta=org_2", "=org", "acme=", "acme", "acme=org_1,acme=org_2", " a = b , c=d ", ",,,"} {
		f.Add(seed)
	}
	f.Add("acme=org_abcd,legacy=org_efgh")
	f.Add("acme=org_abcd,beta=org_abcd")
	f.Fuzz(func(t *testing.T, v string) {
		bindings, err := ParseTenantBindings(v)
		if err != nil {
			if bindings != nil {
				t.Fatalf("a refused value %q produced %+v", v, bindings)
			}
			return
		}
		if len(bindings) == 0 {
			t.Fatalf("ParseTenantBindings(%q) accepted no tenants", v)
		}
		slugs, orgs := map[string]bool{}, map[string]bool{}
		for _, b := range bindings {
			if !slugPattern.MatchString(b.Slug) || reservedSlug[b.Slug] || !orgPattern.MatchString(b.OrgID) {
				t.Fatalf("ParseTenantBindings(%q) accepted %+v", v, b)
			}
			if slugs[b.Slug] || orgs[b.OrgID] {
				t.Fatalf("ParseTenantBindings(%q) accepted %+v twice", v, b)
			}
			slugs[b.Slug], orgs[b.OrgID] = true, true
			if !strings.Contains(v, b.Slug) || !strings.Contains(v, b.OrgID) {
				t.Fatalf("ParseTenantBindings(%q) invented %+v", v, b)
			}
		}
	})
}
