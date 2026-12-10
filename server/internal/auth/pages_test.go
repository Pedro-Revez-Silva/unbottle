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
		"background:#111110", `class="brand"`,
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
	for _, want := range []string{"background:#111110", "@octo&lt;cat&gt;", `action="/auth/github/claim"`, `value="flow-2"`, "Use my existing account"} {
		if !strings.Contains(claim.String(), want) {
			t.Fatalf("claim page lacks %q:\n%s", want, claim.String())
		}
	}

	// A refused sign-in names the account (escaped) and offers a same-site sign-out form; the
	// sign-out page continues to the provider without a form or script.
	rec = httptest.NewRecorder()
	renderPage(rec, 403, map[string]any{"Title": "No workspace access", "Message": "m", "SignOut": "flow-3", "Account": "x<y>@example.test"})
	body = rec.Body.String()
	for _, want := range []string{"You signed in as <strong>x&lt;y&gt;@example.test</strong>", `<form method="post" action="/auth/workos/denied-signout"><input type="hidden" name="flow" value="flow-3"><button>Sign out and use another account</button></form>`} {
		if !strings.Contains(body, want) {
			t.Fatalf("refusal page lacks %q:\n%s", want, body)
		}
	}
	rec = httptest.NewRecorder()
	renderPage(rec, 200, map[string]any{"Title": "Signing you out", "Message": "m", "Continue": `https://auth.example/logout?session_id=s1&return_to=https%3A%2F%2Fu.example%2F"><script>`})
	body = rec.Body.String()
	if strings.Contains(body, "<script>") || strings.Contains(body, "<form") ||
		!strings.Contains(body, `<meta http-equiv="refresh" content="0;url=https://auth.example/logout?session_id=s1&amp;return_to=https%3A%2F%2Fu.example%2F&#34;&gt;&lt;script&gt;">`) ||
		!strings.Contains(body, `<a href="https://auth.example/logout?session_id=s1&amp;return_to=https%3A%2F%2Fu.example%2F%22%3e%3cscript%3e">Continue signing out</a>`) {
		t.Fatalf("sign-out page:\n%s", body)
	}
}
