package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// config is stored at ~/.config/unbottle/config.json (0600). Tokens are keyed by server URL
// so one machine can talk to several Unbottle instances.
type config struct {
	URL    string            `json:"url,omitempty"`
	Tokens map[string]string `json:"tokens,omitempty"`
	Logins map[string]string `json:"logins,omitempty"`
}

func configPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(dir, "unbottle", "config.json")
}

func loadConfigStrict() (config, error) {
	var c config
	b, err := os.ReadFile(configPath())
	if err != nil && !os.IsNotExist(err) {
		return config{}, err
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &c); err != nil {
			return config{}, fmt.Errorf("parse %s: %w", configPath(), err)
		}
	}
	if c.Tokens == nil {
		c.Tokens = map[string]string{}
	}
	if c.Logins == nil {
		c.Logins = map[string]string{}
	}
	return c, nil
}

func loadConfig() config {
	c, err := loadConfigStrict()
	if err != nil {
		fmt.Fprintf(os.Stderr, "unbottle: warning: %v\n", err)
		return config{Tokens: map[string]string{}, Logins: map[string]string{}}
	}
	return c
}

func (c config) tokenFor(u string) string { return c.Tokens[u] }

func (c config) save() error {
	p := configPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(p, b, 0o600)
}

func firstOf(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

// authLogin opens the browser to Unbottle's GitHub sign-in. Unbottle redirects back to a one-shot
// listener on 127.0.0.1 with a new Unbottle API token; the GitHub token never leaves the server.
func authLogin(args []string) error {
	fs := flag.NewFlagSet("auth login", flag.ExitOnError)
	server := fs.String("server", "", "Unbottle URL (default: current)")
	fs.Parse(args)
	if *server != "" {
		base = trimSlash(*server)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	nb := make([]byte, 16)
	rand.Read(nb)
	nonce := hex.EncodeToString(nb)

	type result struct {
		token, login string
		err          error
	}
	done := make(chan result, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		gotNonce := q.Get("nonce")
		if len(gotNonce) != len(nonce) || subtle.ConstantTimeCompare([]byte(gotNonce), []byte(nonce)) != 1 || q.Get("token") == "" {
			http.Error(w, "unexpected sign-in response", http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, "<!doctype html><title>Unbottle</title><body style='font:16px system-ui;text-align:center;padding:60px'>Signed in to Unbottle. You can close this tab.</body>")
		select {
		case done <- result{token: q.Get("token"), login: q.Get("login")}:
		default:
		}
	})}
	go srv.Serve(ln)
	defer srv.Shutdown(context.Background())

	u := base + "/auth/login?" + url.Values{"cli_port": {fmt.Sprint(port)}, "cli_nonce": {nonce}}.Encode()
	fmt.Printf("Opening your browser to sign in:\n  %s\n", u)
	openBrowser(u)

	select {
	case res := <-done:
		if res.err != nil {
			return res.err
		}
		c, err := loadConfigStrict()
		if err != nil {
			return err
		}
		c.URL = base
		c.Tokens[base] = res.token
		c.Logins[base] = res.login
		if err := c.save(); err != nil {
			return err
		}
		who := res.login
		if !strings.Contains(who, "@") {
			who = "@" + who // a GitHub login (an email address in WorkOS mode)
		}
		fmt.Printf("Signed in to %s as %s\n", base, who)
		return nil
	case <-time.After(5 * time.Minute):
		return errors.New("timed out waiting for sign-in")
	}
}

func authLogout(args []string) error {
	fs := flag.NewFlagSet("auth logout", flag.ExitOnError)
	server := fs.String("server", "", "Unbottle URL (default: current)")
	fs.Parse(args)
	if *server != "" {
		base = trimSlash(*server)
	}
	c, err := loadConfigStrict()
	if err != nil {
		return err
	}
	tok := c.Tokens[base]
	revoked := false
	if tok != "" {
		var tokens []struct {
			ID     int64  `json:"id"`
			Prefix string `json:"prefix"`
		}
		if call("GET", "/api/tokens", nil, &tokens) == nil {
			for _, t := range tokens {
				if t.Prefix != "" && strings.HasPrefix(tok, t.Prefix) {
					if call("DELETE", fmt.Sprintf("/api/tokens/%d", t.ID), nil, nil) == nil {
						revoked = true
					}
					break
				}
			}
		}
	}
	delete(c.Tokens, base)
	delete(c.Logins, base)
	if err := c.save(); err != nil {
		return err
	}
	if revoked {
		fmt.Printf("Signed out of %s and revoked its API token\n", base)
	} else {
		fmt.Printf("Signed out of %s (the token remains listed in Settings until revoked)\n", base)
	}
	return nil
}

func authStatus(args []string) error {
	fs := flag.NewFlagSet("auth status", flag.ExitOnError)
	server := fs.String("server", "", "Unbottle URL (default: current)")
	fs.Parse(args)
	if *server != "" {
		base = trimSlash(*server)
	}
	var me struct {
		User   string `json:"user"`
		Auth   bool   `json:"auth"`
		GitHub bool   `json:"github"`
		Mode   string `json:"mode"`
		Tenant struct {
			Slug string `json:"slug"`
		} `json:"tenant"`
		Profile struct {
			Email string `json:"email"`
		} `json:"profile"`
		TokenExpiresAt string `json:"tokenExpiresAt"`
	}
	if err := call("GET", "/api/me", nil, &me); err != nil {
		return err
	}
	who := "@" + me.User
	if me.User == "" {
		who = me.Profile.Email
	}
	switch me.Mode {
	case "workos":
		gh := "GitHub not linked: link it in Settings to reach repositories"
		if me.GitHub {
			gh = "GitHub @" + me.User
		}
		fmt.Printf("%s: %s in workspace %s (%s)\n", base, who, me.Tenant.Slug, gh)
	case "dev":
		fmt.Printf("%s: %s (single-user dev mode, GitHub %v)\n", base, who, me.GitHub)
	default:
		fmt.Printf("%s: %s (GitHub sign-in, GitHub %v)\n", base, who, me.GitHub)
	}
	if me.TokenExpiresAt != "" {
		fmt.Printf("token expires %s\n", me.TokenExpiresAt)
	}
	return nil
}

func openBrowser(u string) {
	var cmd string
	switch runtime.GOOS {
	case "darwin":
		cmd = "open"
	case "windows":
		exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
		return
	default:
		cmd = "xdg-open"
	}
	if _, err := exec.LookPath(cmd); err == nil {
		exec.Command(cmd, u).Start()
	}
}

func trimSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}
