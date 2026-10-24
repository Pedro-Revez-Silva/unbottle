package auth

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// The server-rendered sign-in pages use the app's dark theme, keep their restrictive CSP,
// show each workspace's name with its slug when they differ, and escape what they show.
func TestSignInPagesUseAppThemeAndEscape(t *testing.T) {
	rec := httptest.NewRecorder()
	renderPage(rec, 200, map[string]any{
		"Title": "Choose a workspace", "Message": "Pick one.", "Flow": "flow-1",
		"Choices": []choice{{Slug: "acme", Name: "Acme <Corp>"}, {Slug: "beta", Name: "beta"}},
	})
	body := rec.Body.String()
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "form-action 'self'") {
		t.Fatalf("CSP changed: %q", csp)
	}
	for _, want := range []string{
		"background:#0d1117", `class="brand"`,
		`<button class="choice" name="tenant" value="acme"><span>Acme &lt;Corp&gt;</span><span class="slug">acme</span></button>`,
		`<button class="choice" name="tenant" value="beta"><span>beta</span></button>`,
		`name="flow" value="flow-1"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("workspace page lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "<Corp>") || strings.Contains(body, "#1f2328") {
		t.Fatalf("unescaped name or old light theme:\n%s", body)
	}

	var claim strings.Builder
	if err := claimTmpl.Execute(&claim, map[string]any{"Login": "octo<cat>", "Items": 3, "Flow": "flow-2"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"background:#0d1117", "@octo&lt;cat&gt;", `action="/auth/github/claim"`, `value="flow-2"`, "Use my existing account"} {
		if !strings.Contains(claim.String(), want) {
			t.Fatalf("claim page lacks %q:\n%s", want, claim.String())
		}
	}
}
