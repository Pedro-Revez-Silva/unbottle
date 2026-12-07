package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/continuous"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/logx"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/media"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/setup"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/storage"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

const usage = `Usage:
  unbottle-server                 run the server (configured with UNBOTTLE_* environment variables)
  unbottle-server backup <path>   write a consistent snapshot of $UNBOTTLE_DATA_DIR/unbottle.db to <path>
  unbottle-server healthcheck     exit 0 if the local server answers /healthz (for container health checks)
  unbottle-server prepare-recovery --confirm-restored-copy
                                  require fresh provider checks on a stopped restored copy; retain native grants
  unbottle-server tenants         list tenants and the repositories in each (operator, offline)
  unbottle-server adopt-repo --repo <name> --to <tenant> --confirm-owner "<statement>" [--from legacy|local]
                                  move a quarantined legacy (or dev-mode) repository into a tenant (stop the server first)
  unbottle-server claim-account --github-id <n> --workos-user user_… --confirm-owner "<statement>"
                                  give a WorkOS user the pre-WorkOS account holding a GitHub account
  unbottle-server bind-github-repo --repo <name> --tenant <slug> --github-repo-id <n> --confirm-owner "<statement>"
                                    [--github-owner <o> --github-name <r>]
                                  record (or correct) which GitHub repository a repository is
  unbottle-server audit [--tenant <slug>] [--limit N]
                                  print the audit log, newest first
  unbottle-server audit export --out <file> (--tenant <slug> | --all) [--since T] [--until T]
                                  write a private, verified audit archive (never overwrites)
  unbottle-server audit verify --archive <file>
                                  verify the archive format, scope, ordering and checksum
  unbottle-server audit prune --archive <file> (--tenant <slug> | --all) [--retention-days N] [--apply]
                                  verify archived rows and prune expired entries offline (dry run by default)
`

func main() {
	slog.SetDefault(logx.New(os.Stderr, os.Getenv("UNBOTTLE_LOG_FORMAT"), logx.ParseLevel(os.Getenv("UNBOTTLE_LOG_LEVEL"))))
	if len(os.Args) > 1 {
		var err error
		switch os.Args[1] {
		case "backup":
			err = backup(context.Background(), os.Args[2:])
		case "healthcheck":
			err = healthcheck(env("UNBOTTLE_ADDR", "127.0.0.1:7420"))
		case "prepare-recovery":
			err = prepareRecovery(context.Background(), os.Args[2:])
		case "tenants":
			err = listTenants(context.Background())
		case "adopt-repo":
			err = adoptRepo(context.Background(), os.Args[2:])
		case "audit":
			err = printAudit(context.Background(), os.Args[2:])
		case "claim-account":
			err = claimAccount(context.Background(), os.Args[2:])
		case "bind-github-repo":
			err = bindGitHubRepo(context.Background(), os.Args[2:])
		case "help", "-h", "-help", "--help":
			fmt.Print(usage)
			return
		default:
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "unbottle-server:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dataDir := env("UNBOTTLE_DATA_DIR", "./data")
	addr := env("UNBOTTLE_ADDR", "127.0.0.1:7420")
	mode, err := resolveMode(addr)
	if err != nil {
		return err
	}
	// Hosted data (source mirrors, the database) is readable by the service user only.
	perm := os.FileMode(0o755)
	if mode == auth.ModeWorkOS {
		perm = 0o700
	}
	for _, d := range []string{dataDir, filepath.Join(dataDir, "mirrors"), filepath.Join(dataDir, "work")} {
		if err := os.MkdirAll(d, perm); err != nil {
			return err
		}
	}
	// Sweep orphaned bundle upload temp files left by an earlier crash.
	if staleBundles, _ := filepath.Glob(filepath.Join(dataDir, "mirrors", "incoming", "bundle-*")); len(staleBundles) > 0 {
		for _, f := range staleBundles {
			os.Remove(f)
		}
	}
	database, err := db.Open(filepath.Join(dataDir, "unbottle.db"))
	if err != nil {
		return err
	}
	defer database.Close()

	webhookSecret, err := secretEnv("UNBOTTLE_WEBHOOK_SECRET")
	if err != nil {
		return err
	}
	srv := &api.Server{
		DB:            database,
		MirrorRoot:    filepath.Join(dataDir, "mirrors"),
		Cache:         diff.NewCache(5_000_000),
		PublicURL:     env("UNBOTTLE_PUBLIC_URL", "http://"+addr),
		WebhookSecret: webhookSecret,
		Events:        api.NewHub(),
	}
	if srv.AccessGrace, err = accessLease(); err != nil {
		return err
	}
	if srv.PullInterval, err = duration("UNBOTTLE_SYNC_PULL_INTERVAL", api.DefaultPullInterval); err != nil {
		return err
	}
	switch v := strings.ToLower(os.Getenv("UNBOTTLE_GIT_HTTP")); v {
	case "", "on", "1", "true":
	case "off", "0", "false":
		srv.GitHTTPDisabled = true
	default:
		return fmt.Errorf("UNBOTTLE_GIT_HTTP must be on or off, not %q", v)
	}
	if srv.PullInterval == 0 {
		srv.PullInterval = -1 // explicitly disabled: webhooks and manual sync only
	}
	if srv.RepoVisibility, err = onOff("UNBOTTLE_REPO_VISIBILITY"); err != nil {
		return err
	}
	if srv.RepoVisibility {
		slog.Info("workspace-readable repositories are on: members without a grant can read published branches of repositories set to workspace visibility")
	}
	if srv.SecretFiles, err = onOff("UNBOTTLE_SECRET_FILES"); err != nil {
		return err
	}
	if srv.SecretFiles {
		slog.Info("secret files are on: writers of repositories hosted by Unbottle can push and pull encrypted secret files with API tokens")
	}
	if srv.PublicRepos, err = onOff("UNBOTTLE_PUBLIC_REPOS"); err != nil {
		return err
	}
	switch {
	case srv.PublicRepos && !srv.RepoVisibility:
		slog.Warn("UNBOTTLE_PUBLIC_REPOS has no effect while UNBOTTLE_REPO_VISIBILITY is off: no repository is public")
	case srv.PublicRepos:
		if srv.PublicDB, err = db.OpenReadOnly(filepath.Join(dataDir, "unbottle.db"), api.PublicDBConnections); err != nil {
			return fmt.Errorf("open the read-only database handle for public repositories: %w", err)
		}
		defer srv.PublicDB.Close()
		slog.Warn("public repositories are on: anyone, without an account, can read and clone the published branches of repositories set to public visibility")
	}
	lab, err := continuousLab(dataDir)
	if err != nil {
		return err
	}
	if lab != nil {
		srv.SetContinuousLab(lab)
		slog.Warn("the experimental Continuous Lab is on; back up its object store with the database", "dir", lab.Root())
	}
	if err := enableChanges(ctx, srv); err != nil {
		return err
	}

	// Without a sign-in mode, Unbottle only runs single-user on loopback. On a public address
	// it serves just /setup and health checks until sign-in is configured.
	signIn := os.Getenv("UNBOTTLE_GITHUB_CLIENT_ID") != ""
	setupOnly := mode == ""
	if !setupOnly {
		if err := configureAuth(ctx, srv, database, mode, dataDir); err != nil {
			return err
		}
	}

	var store storage.Store
	switch ep := os.Getenv("UNBOTTLE_S3_ENDPOINT"); {
	case ep != "":
		s3Secret, err := secretEnv("UNBOTTLE_S3_SECRET_KEY")
		if err != nil {
			return err
		}
		cfg := storage.Config{
			Endpoint:  ep,
			AccessKey: os.Getenv("UNBOTTLE_S3_ACCESS_KEY"),
			SecretKey: s3Secret,
			Bucket:    env("UNBOTTLE_S3_BUCKET", "unbottle"),
			Region:    env("UNBOTTLE_S3_REGION", "us-east-1"),
			UseSSL:    env("UNBOTTLE_S3_SSL", "false") == "true",
		}
		// The store may still be starting (e.g. MinIO in the same compose project).
		var st *storage.S3
		for attempt := 1; ; attempt++ {
			if st, err = storage.New(ctx, cfg); err == nil || attempt == 10 || ctx.Err() != nil {
				break
			}
			slog.Info("waiting for object storage", "endpoint", ep, "err", err)
			time.Sleep(3 * time.Second)
		}
		if err != nil {
			slog.Warn("object storage unavailable; media disabled", "err", err)
			srv.StorageErr = err
		} else {
			store = st
			slog.Info("object storage connected", "endpoint", ep)
		}
	case os.Getenv("UNBOTTLE_STORAGE_DIR") != "":
		st, err := storage.NewDir(os.Getenv("UNBOTTLE_STORAGE_DIR"))
		if err != nil {
			return fmt.Errorf("UNBOTTLE_STORAGE_DIR: %w", err)
		}
		store = st
		slog.Info("media stored on the filesystem", "dir", os.Getenv("UNBOTTLE_STORAGE_DIR"))
	default:
		slog.Warn("neither UNBOTTLE_S3_ENDPOINT nor UNBOTTLE_STORAGE_DIR is set; media disabled")
	}
	if store != nil {
		srv.Store = store
		srv.Media = media.NewProcessor(database, store, filepath.Join(dataDir, "work"))
		srv.Media.OnDone = srv.OnMediaDone
		srv.Media.OnPlayable = srv.OnMediaPlayable
		srv.Media.TranscribeCmd = os.Getenv("UNBOTTLE_TRANSCRIBE_CMD")
		if srv.Media.TranscribeCmd != "" {
			slog.Info("video transcription enabled")
		}
		srv.Media.Start(ctx, 2)
	}

	mux := http.NewServeMux()
	mux.Handle("/healthz", srv.Health())
	mux.Handle("/readyz", srv.Health())
	if setupOnly || (mode == auth.ModeDev && !signIn) {
		sh := &setup.Handler{
			PublicURL: srv.PublicURL,
			WebURL:    os.Getenv("UNBOTTLE_GITHUB_WEB_URL"),
			APIURL:    os.Getenv("UNBOTTLE_GITHUB_API_URL"),
			Token:     os.Getenv("UNBOTTLE_SETUP_TOKEN"),
		}
		mux.Handle("/setup", sh)
		mux.Handle("/setup/", sh)
	}
	if setupOnly {
		slog.Warn("GitHub sign-in is not configured: serving only /setup and health checks", "addr", addr,
			"setup", srv.PublicURL+"/setup", "setup_token_set", os.Getenv("UNBOTTLE_SETUP_TOKEN") != "")
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Unbottle is not configured yet: open /setup to create its GitHub App (see docs/self-hosting.md).", http.StatusServiceUnavailable)
		})
	} else {
		routes := srv.Routes()
		mux.Handle("/api/", routes)
		mux.Handle("/media/", routes)
		mux.Handle("/webhooks/", routes)
		mux.Handle("/auth/", routes)
		mux.Handle("/mcp", routes)
		if !srv.GitHTTPDisabled {
			mux.Handle("/git/", routes)
			mux.Handle("/public/git/", routes)
		}
		mux.Handle("/", spa(env("UNBOTTLE_WEB_DIR", "./web/dist")))
	}

	if !setupOnly {
		// Review actions are saved locally and copied to GitHub by these workers; jobs left
		// running by a previous process are resumed (and reconciled) first.
		srv.StartSync(ctx, 3)
		srv.Auth.StartReconciler(ctx)
		slog.Info("GitHub sync running", "mode", mode, "access_lease", srv.AccessGrace, "identity_lease", srv.Auth.IdentityLease, "pull_interval", srv.PullInterval)
	}

	https := strings.HasPrefix(strings.ToLower(srv.PublicURL), "https://")
	handler := logx.Middleware(securityHeaders(gzipMiddleware(mux), https), logPath)
	hs := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		// Close long-lived SSE streams first so Shutdown drains cleanly instead of timing out.
		srv.Events.Close()
		sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := hs.Shutdown(sctx); err != nil {
			slog.Warn("http shutdown did not drain cleanly", "err", err)
		}
	}()
	slog.Info("unbottle listening", "addr", "http://"+addr)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-drained
	// In-flight sync jobs are bounded; anything interrupted is resumed on the next start.
	srv.WaitSync()
	if srv.Auth != nil {
		srv.Auth.WaitReconciler()
	}
	srv.DisableChanges()
	if srv.Media != nil {
		// Interrupted jobs stay "processing" and resume on the next start.
		srv.Media.Wait()
	}
	return nil
}

func onOff(name string) (bool, error) {
	switch v := strings.ToLower(os.Getenv(name)); v {
	case "", "off", "0", "false":
		return false, nil
	case "on", "1", "true":
		return true, nil
	default:
		return false, fmt.Errorf("%s must be on or off, not %q", name, v)
	}
}

// duration reads a Go duration (e.g. 168h, 10m) from the environment.
// continuousLab opens the experimental Continuous Lab's object store when
// UNBOTTLE_CONTINUOUS_POC is on (UNBOTTLE_CONTINUOUS_DIR, default <data>/continuous). Any value
// other than on/off, or a store that can't be prepared, stops the server.
func continuousLab(dataDir string) (*continuous.Objects, error) {
	switch v := strings.ToLower(os.Getenv("UNBOTTLE_CONTINUOUS_POC")); v {
	case "", "off", "0", "false":
		return nil, nil
	case "on", "1", "true":
	default:
		return nil, fmt.Errorf("UNBOTTLE_CONTINUOUS_POC must be on or off, not %q", v)
	}
	dir := env("UNBOTTLE_CONTINUOUS_DIR", filepath.Join(dataDir, "continuous"))
	o, err := continuous.OpenObjects(dir)
	if err != nil {
		return nil, fmt.Errorf("UNBOTTLE_CONTINUOUS_DIR: %w", err)
	}
	return o, nil
}

func enableChanges(ctx context.Context, srv *api.Server) error {
	switch v := strings.ToLower(os.Getenv("UNBOTTLE_CHANGES")); v {
	case "", "off", "0", "false":
		return nil
	case "on", "1", "true":
	default:
		return fmt.Errorf("UNBOTTLE_CHANGES must be on or off, not %q", v)
	}
	if err := srv.EnableChanges(ctx); err != nil {
		return fmt.Errorf("UNBOTTLE_CHANGES is on but changes can't start: %w", err)
	}
	slog.Info("changes are on: agents can edit and land changes on hosted repositories")
	return nil
}

func duration(k string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(k)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s: want a duration such as 168h or 10m, got %q", k, v)
	}
	return d, nil
}

// backup snapshots the database with VACUUM INTO; it is safe while the server runs.
func backup(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: unbottle-server backup <path>")
	}
	src := filepath.Join(env("UNBOTTLE_DATA_DIR", "./data"), "unbottle.db")
	if err := db.Backup(ctx, src, args[0]); err != nil {
		return err
	}
	st, err := os.Stat(args[0])
	if err != nil {
		return err
	}
	fmt.Printf("backed up %s to %s (%d bytes)\n", src, args[0], st.Size())
	return nil
}

func healthcheck(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	hc := &http.Client{Timeout: 4 * time.Second}
	resp, err := hc.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/healthz returned %s", resp.Status)
	}
	return nil
}

// resolveMode decides how people sign in, failing closed on partial or conflicting
// configuration. "" means setup-only (nothing configured, public address).
//   - workos: the secure hosted, multi-tenant mode (WorkOS AuthKit + linked GitHub accounts).
//   - github-compat: the older GitHub sign-in with one tenant; on a public address it must be
//     chosen explicitly.
//   - dev: one local user, loopback only.
func resolveMode(addr string) (auth.Mode, error) {
	anyWorkOS := false
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "UNBOTTLE_WORKOS_") && v != "" {
			anyWorkOS = true
		}
	}
	gitHub := os.Getenv("UNBOTTLE_GITHUB_CLIENT_ID") != ""
	switch m := auth.Mode(os.Getenv("UNBOTTLE_AUTH_MODE")); m {
	case auth.ModeWorkOS:
		return m, nil
	case auth.ModeGitHub:
		if anyWorkOS {
			return "", errors.New("UNBOTTLE_AUTH_MODE=github-compat conflicts with UNBOTTLE_WORKOS_* settings; remove one")
		}
		if !gitHub {
			return "", errors.New("UNBOTTLE_AUTH_MODE=github-compat needs UNBOTTLE_GITHUB_CLIENT_ID and UNBOTTLE_GITHUB_CLIENT_SECRET")
		}
		return m, nil
	case auth.ModeDev:
		if !isLoopback(addr) {
			return "", fmt.Errorf("UNBOTTLE_AUTH_MODE=dev only listens on a loopback address, not %s", addr)
		}
		if anyWorkOS || gitHub {
			return "", errors.New("UNBOTTLE_AUTH_MODE=dev conflicts with configured WorkOS or GitHub sign-in")
		}
		return m, nil
	case "":
		switch {
		case anyWorkOS:
			return auth.ModeWorkOS, nil
		case gitHub && isLoopback(addr):
			return auth.ModeGitHub, nil
		case gitHub:
			return "", errors.New("GitHub-only sign-in is a compatibility mode, not the secure hosted mode: configure WorkOS (UNBOTTLE_AUTH_MODE=workos), " +
				"or set UNBOTTLE_AUTH_MODE=github-compat to run it on a public address deliberately (see docs/security.md)")
		case isLoopback(addr):
			return auth.ModeDev, nil
		}
		return "", nil
	default:
		return "", fmt.Errorf("UNBOTTLE_AUTH_MODE: want workos, github-compat or dev, got %q", m)
	}
}

// secretEnv reads NAME, or the file named by NAME_FILE.
func secretEnv(name string) (string, error) {
	v := os.Getenv(name)
	f := os.Getenv(name + "_FILE")
	switch {
	case v != "" && f != "":
		return "", fmt.Errorf("set %s or %s_FILE, not both", name, name)
	case f != "":
		b, err := os.ReadFile(f)
		if err != nil {
			return "", fmt.Errorf("%s_FILE: %w", name, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return v, nil
}

// accessLease is the GitHub outage lease (UNBOTTLE_ACCESS_LEASE, formerly
// UNBOTTLE_ACCESS_GRACE). 0 disables it: access GitHub can't confirm is refused at once.
func accessLease() (time.Duration, error) {
	name := "UNBOTTLE_ACCESS_LEASE"
	if os.Getenv(name) == "" && os.Getenv("UNBOTTLE_ACCESS_GRACE") != "" {
		name = "UNBOTTLE_ACCESS_GRACE"
		slog.Warn("UNBOTTLE_ACCESS_GRACE is deprecated; use UNBOTTLE_ACCESS_LEASE")
	}
	d, err := duration(name, api.DefaultAccessGrace)
	if err != nil {
		return 0, err
	}
	if os.Getenv(name) != "" && d == 0 {
		return -1, nil
	}
	return d, nil
}

// configureAuth sets up the chosen mode. Background work (fetches, webhooks, discovery)
// uses the GitHub App (UNBOTTLE_GITHUB_APP_ID + key) or UNBOTTLE_GITHUB_BOT_TOKEN; it
// never decides what a person may see.
func configureAuth(ctx context.Context, srv *api.Server, database *sql.DB, mode auth.Mode, dataDir string) error {
	apiURL := os.Getenv("UNBOTTLE_GITHUB_API_URL")
	clientID := os.Getenv("UNBOTTLE_GITHUB_CLIENT_ID")

	if mode == auth.ModeDev {
		a, _ := auth.New(database, strings.Repeat("dev", 11))
		a.Mode = auth.ModeDev
		srv.Auth = a
		login := "local"
		defer func() {
			if err := a.EnsureDevUser(ctx, login); err != nil {
				slog.Error("dev user", "err", err)
			}
		}()
		if token := githubToken(); token != "" {
			c, err := gh.New(ctx, token, apiURL)
			loginFile := filepath.Join(dataDir, "github-login")
			switch {
			case err == nil:
				os.WriteFile(loginFile, []byte(c.Login), 0o600)
			case gh.Classify(err).Retry:
				// GitHub is unreachable: keep acting as the last known login, so local work
				// stays attributed to the same person and queues for GitHub.
				b, rerr := os.ReadFile(loginFile)
				if rerr != nil || strings.TrimSpace(string(b)) == "" {
					slog.Warn("GitHub unreachable and no previous login known; running local-only", "err", err)
					return nil
				}
				if c, err = gh.NewWithToken(token, apiURL); err != nil {
					return err
				}
				c.Login = strings.TrimSpace(string(b))
				slog.Warn("GitHub unreachable at start-up; using the last known login", "github", c.Login, "err", err)
			default:
				slog.Warn("GitHub disabled", "err", err)
				return nil
			}
			login = c.Login
			a.DevClient = c
			srv.Bot = api.BotFromToken(c)
			slog.Info("single-user dev mode", "github", c.Login)
		} else {
			slog.Warn("no GitHub token (set GITHUB_TOKEN or log in with gh); running local-only")
		}
		return nil
	}

	secret, err := secretEnv("UNBOTTLE_SECRET")
	if err != nil {
		return err
	}
	a, err := auth.New(database, secret)
	if err != nil {
		return err
	}
	a.Mode = mode
	a.APIURL = apiURL
	a.PublicURL = srv.PublicURL
	if a.SessionTTL, err = duration("UNBOTTLE_SESSION_TTL", 0); err != nil {
		return err
	}
	if a.TokenTTL, err = duration("UNBOTTLE_API_TOKEN_TTL", auth.DefaultTokenTTL); err != nil {
		return err
	}
	if a.TokenTTL <= 0 {
		return errors.New("UNBOTTLE_API_TOKEN_TTL must be positive: API tokens always expire")
	}
	if clientID != "" {
		clientSecret, err := secretEnv("UNBOTTLE_GITHUB_CLIENT_SECRET")
		if err != nil {
			return err
		}
		a.OAuth = &gh.OAuth{ClientID: clientID, ClientSecret: clientSecret, WebURL: os.Getenv("UNBOTTLE_GITHUB_WEB_URL")}
		if a.OAuth.ClientSecret == "" {
			return errors.New("UNBOTTLE_GITHUB_CLIENT_SECRET is required with UNBOTTLE_GITHUB_CLIENT_ID")
		}
	}
	srv.GitHubAppSlug = strings.TrimSpace(os.Getenv("UNBOTTLE_GITHUB_APP_SLUG"))
	srv.Auth = a

	if mode == auth.ModeWorkOS {
		if err := configureWorkOS(ctx, a); err != nil {
			return err
		}
		if a.OAuth == nil {
			slog.Warn("UNBOTTLE_GITHUB_CLIENT_ID is not set: people can sign in, but can't link GitHub accounts, so GitHub-backed repositories stay inaccessible")
		}
	} else {
		slog.Warn("running the GitHub sign-in compatibility mode: one tenant, GitHub as identity; use UNBOTTLE_AUTH_MODE=workos for the secure hosted mode")
	}

	botToken, err := secretEnv("UNBOTTLE_GITHUB_BOT_TOKEN")
	if err != nil {
		return err
	}
	switch {
	case os.Getenv("UNBOTTLE_GITHUB_APP_ID") != "":
		appID, err := strconv.ParseInt(os.Getenv("UNBOTTLE_GITHUB_APP_ID"), 10, 64)
		if err != nil {
			return fmt.Errorf("UNBOTTLE_GITHUB_APP_ID: %w", err)
		}
		pemStr, err := secretEnv("UNBOTTLE_GITHUB_APP_PRIVATE_KEY")
		if err != nil {
			return err
		}
		key, err := gh.ParsePrivateKey([]byte(pemStr))
		if err != nil {
			return err
		}
		srv.Bot = api.BotFromApp(&gh.App{ID: appID, Key: key, APIURL: apiURL}, apiURL)
		slog.Info("background GitHub work uses the GitHub App", "app", appID)
	case botToken != "":
		c, err := gh.New(ctx, botToken, apiURL)
		if err != nil && gh.Classify(err).Retry {
			// Don't refuse to start during a GitHub outage; the token is checked on use.
			slog.Warn("GitHub unreachable at start-up; bot token not verified", "err", err)
			c, err = gh.NewWithToken(botToken, apiURL)
		}
		if err != nil {
			return fmt.Errorf("UNBOTTLE_GITHUB_BOT_TOKEN: %w", err)
		}
		srv.Bot = api.BotFromToken(c)
		slog.Info("background GitHub work uses a bot token", "bot", c.Login)
	default:
		slog.Info("GitHub proxy mode: background reads use the account that explicitly connected each repository, with membership and access rechecked")
	}
	return nil
}

// configureWorkOS requires a complete WorkOS configuration: there is no fallback to a
// weaker mode.
func configureWorkOS(ctx context.Context, a *auth.Service) error {
	key, err := secretEnv("UNBOTTLE_WORKOS_API_KEY")
	if err != nil {
		return err
	}
	hook, err := secretEnv("UNBOTTLE_WORKOS_WEBHOOK_SECRET")
	if err != nil {
		return err
	}
	cfg := auth.WorkOSConfig{APIKey: key, ClientID: os.Getenv("UNBOTTLE_WORKOS_CLIENT_ID"), BaseURL: os.Getenv("UNBOTTLE_WORKOS_BASE_URL"),
		Issuer: os.Getenv("UNBOTTLE_WORKOS_ISSUER"), WebhookSecret: hook}
	var missing []string
	if cfg.APIKey == "" {
		missing = append(missing, "UNBOTTLE_WORKOS_API_KEY")
	}
	if cfg.ClientID == "" {
		missing = append(missing, "UNBOTTLE_WORKOS_CLIENT_ID")
	}
	if os.Getenv("UNBOTTLE_WORKOS_TENANTS") == "" {
		missing = append(missing, "UNBOTTLE_WORKOS_TENANTS")
	}
	if !strings.HasPrefix(a.PublicURL, "https://") && !isLoopbackURL(a.PublicURL) {
		missing = append(missing, "an https:// UNBOTTLE_PUBLIC_URL")
	}
	if len(missing) > 0 {
		return fmt.Errorf("WorkOS mode is incomplete; set %s (see docs/security.md)", strings.Join(missing, ", "))
	}
	bindings, err := auth.ParseTenantBindings(os.Getenv("UNBOTTLE_WORKOS_TENANTS"))
	if err != nil {
		return fmt.Errorf("UNBOTTLE_WORKOS_TENANTS: %w", err)
	}
	if a.WorkOS, err = auth.NewWorkOS(cfg); err != nil {
		return err
	}
	if a.IdentityLease, err = duration("UNBOTTLE_IDENTITY_LEASE", auth.DefaultIdentityLease); err != nil {
		return err
	}
	if a.IdentityRecheck, err = duration("UNBOTTLE_IDENTITY_RECHECK", auth.DefaultIdentityRecheck); err != nil {
		return err
	}
	if a.IdentityRecheck <= 0 {
		return errors.New("UNBOTTLE_IDENTITY_RECHECK must be positive")
	}
	a.AllowImpersonation = os.Getenv("UNBOTTLE_WORKOS_ALLOW_IMPERSONATION") == "true"
	if err := a.ConfigureTenants(ctx, bindings); err != nil {
		return err
	}
	if hook == "" {
		slog.Warn("UNBOTTLE_WORKOS_WEBHOOK_SECRET is not set: WorkOS changes are picked up by polling only (every identity recheck interval)")
	}
	slog.Info("WorkOS sign-in enabled", "tenants", len(bindings), "identity_lease", a.IdentityLease, "identity_recheck", a.IdentityRecheck)
	return nil
}

func isLoopbackURL(u string) bool {
	p, err := url.Parse(u)
	return err == nil && p.Hostname() != "" && isLoopback(net.JoinHostPort(p.Hostname(), "0"))
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func githubToken() string {
	if t := os.Getenv("GITHUB_TOKEN"); t != "" {
		return t
	}
	out, err := exec.Command("gh", "auth", "token").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// spa serves the built frontend, falling back to index.html for client-side routes.
func spa(dir string) http.Handler {
	root := os.DirFS(dir)
	files := http.FileServerFS(root)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(filepath.Clean(r.URL.Path), "/")
		if p != "" && p != "." {
			if st, err := fs.Stat(root, p); err == nil && !st.IsDir() {
				if strings.HasPrefix(p, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					w.Header().Set("Cache-Control", "public, max-age=3600")
				}
				files.ServeHTTP(w, r)
				return
			}
		}
		b, err := fs.ReadFile(root, "index.html")
		if err != nil {
			http.Error(w, "frontend not built: run `bun run build` in web/ (or use the Vite dev server)", http.StatusNotFound)
			return
		}
		etag := weakETag(b)
		w.Header().Set("Content-Security-Policy", spaCSP)
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Write(b)
	})
}

// logPath limits request logs to API traffic; static assets and the long-lived event
// stream would drown it out.
func logPath(p string) bool {
	return p != "/api/events" && (strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/webhooks/") ||
		strings.HasPrefix(p, "/auth/") || strings.HasPrefix(p, "/setup") || strings.HasPrefix(p, "/git/") || strings.HasPrefix(p, "/public/git/") || p == "/mcp")
}
