package gh

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// AppCredentials is what GitHub returns when a manifest-created App is converted.
type AppCredentials struct {
	ID            int64  `json:"id"`
	Slug          string `json:"slug"`
	Name          string `json:"name"`
	HTMLURL       string `json:"html_url"`
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret"`
	WebhookSecret string `json:"webhook_secret"`
	PEM           string `json:"pem"`
	Owner         struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// ConvertManifest completes GitHub's App manifest flow: it exchanges the one-time code
// GitHub sent to the redirect URL for the new App's credentials. The endpoint needs no
// authentication; the code expires after an hour and works once.
func ConvertManifest(ctx context.Context, hc *http.Client, apiURL, code string) (AppCredentials, error) {
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	u := strings.TrimRight(apiURL, "/") + "/app-manifests/" + url.PathEscape(code) + "/conversions"
	req, err := http.NewRequestWithContext(ctx, "POST", u, nil)
	if err != nil {
		return AppCredentials{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := hc.Do(req)
	if err != nil {
		return AppCredentials{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return AppCredentials{}, fmt.Errorf("GitHub manifest conversion: %s %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var app AppCredentials
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&app); err != nil {
		return AppCredentials{}, fmt.Errorf("GitHub manifest conversion: %w", err)
	}
	if app.ID == 0 || app.ClientID == "" || app.PEM == "" {
		return AppCredentials{}, fmt.Errorf("GitHub manifest conversion: incomplete response")
	}
	return app, nil
}
