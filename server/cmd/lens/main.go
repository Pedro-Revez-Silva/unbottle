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
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Pedro-Revez-Silva/lens/server/internal/api"
	"github.com/Pedro-Revez-Silva/lens/server/internal/auth"
	"github.com/Pedro-Revez-Silva/lens/server/internal/db"
	"github.com/Pedro-Revez-Silva/lens/server/internal/diff"
	"github.com/Pedro-Revez-Silva/lens/server/internal/gh"
	"github.com/Pedro-Revez-Silva/lens/server/internal/media"
	"github.com/Pedro-Revez-Silva/lens/server/internal/storage"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

const usage = `Usage:
  lens-server                 run the server (configured with LENS_* environment variables)
  lens-server backup <path>   write a consistent snapshot of $LENS_DATA_DIR/lens.db to <path>
`

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if len(os.Args) > 1 {
		var err error
		switch os.Args[1] {
		case "backup":
			err = backup(context.Background(), os.Args[2:])
		case "help", "-h", "-help", "--help":
			fmt.Print(usage)
			return
		default:
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "lens-server:", err)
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

	dataDir := env("LENS_DATA_DIR", "./data")
	addr := env("LENS_ADDR", "127.0.0.1:7420")
	for _, d := range []string{dataDir, filepath.Join(dataDir, "mirrors"), filepath.Join(dataDir, "work")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	database, err := db.Open(filepath.Join(dataDir, "lens.db"))
	if err != nil {
		return err
	}
	defer database.Close()

	srv := &api.Server{
		DB:            database,
		MirrorRoot:    filepath.Join(dataDir, "mirrors"),
		Cache:         diff.NewCache(5_000_000),
		PublicURL:     env("LENS_PUBLIC_URL", "http://"+addr),
		WebhookSecret: os.Getenv("LENS_WEBHOOK_SECRET"),
		Events:        api.NewHub(),
	}

	if err := configureAuth(ctx, srv, database, addr); err != nil {
		return err
	}

	var store storage.Store
	switch ep := os.Getenv("LENS_S3_ENDPOINT"); {
	case ep != "":
		st, err := storage.New(ctx, storage.Config{
			Endpoint:  ep,
			AccessKey: os.Getenv("LENS_S3_ACCESS_KEY"),
			SecretKey: os.Getenv("LENS_S3_SECRET_KEY"),
			Bucket:    env("LENS_S3_BUCKET", "lens"),
			Region:    env("LENS_S3_REGION", "us-east-1"),
			UseSSL:    env("LENS_S3_SSL", "false") == "true",
		})
		if err != nil {
			slog.Warn("object storage unavailable; media disabled", "err", err)
			srv.StorageErr = err
		} else {
			store = st
			slog.Info("object storage connected", "endpoint", ep)
		}
	case os.Getenv("LENS_STORAGE_DIR") != "":
		st, err := storage.NewDir(os.Getenv("LENS_STORAGE_DIR"))
		if err != nil {
			return fmt.Errorf("LENS_STORAGE_DIR: %w", err)
		}
		store = st
		slog.Info("media stored on the filesystem", "dir", os.Getenv("LENS_STORAGE_DIR"))
	default:
		slog.Warn("neither LENS_S3_ENDPOINT nor LENS_STORAGE_DIR is set; media disabled")
	}
	if store != nil {
		srv.Store = store
		srv.Media = media.NewProcessor(database, store, filepath.Join(dataDir, "work"))
		srv.Media.OnDone = srv.OnMediaDone
		srv.Media.OnPlayable = srv.OnMediaPlayable
		srv.Media.TranscribeCmd = os.Getenv("LENS_TRANSCRIBE_CMD")
		if srv.Media.TranscribeCmd != "" {
			slog.Info("video transcription enabled")
		}
		srv.Media.Start(ctx, 2)
	}

	mux := http.NewServeMux()
	routes := srv.Routes()
	mux.Handle("/api/", routes)
	mux.Handle("/media/", routes)
	mux.Handle("/webhooks/", routes)
	mux.Handle("/auth/", routes)
	mux.Handle("/mcp", routes)
	mux.Handle("/healthz", routes)
	mux.Handle("/readyz", routes)
	mux.Handle("/", spa(env("LENS_WEB_DIR", "./web/dist")))

	hs := &http.Server{Addr: addr, Handler: logRequests(mux), ReadHeaderTimeout: 10 * time.Second}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()
	slog.Info("lens listening", "addr", "http://"+addr)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-drained
	if srv.Media != nil {
		// Interrupted jobs stay "processing" and resume on the next start.
		srv.Media.Wait()
	}
	return nil
}

// backup snapshots the database with VACUUM INTO; it is safe while the server runs.
func backup(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: lens-server backup <path>")
	}
	src := filepath.Join(env("LENS_DATA_DIR", "./data"), "lens.db")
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

// configureAuth picks one of three modes:
//   - GitHub sign-in (LENS_GITHUB_CLIENT_ID/SECRET + LENS_SECRET): every user acts as
//     themselves; background work uses the GitHub App (LENS_GITHUB_APP_ID + key) or
//     LENS_GITHUB_BOT_TOKEN.
//   - Single-user dev mode: no sign-in, one token (GITHUB_TOKEN or `gh auth token`).
//     Only allowed on a loopback address.
//   - Local-only: no GitHub at all.
func configureAuth(ctx context.Context, srv *api.Server, database *sql.DB, addr string) error {
	apiURL := os.Getenv("LENS_GITHUB_API_URL")
	clientID := os.Getenv("LENS_GITHUB_CLIENT_ID")

	if clientID == "" {
		if !isLoopback(addr) {
			return fmt.Errorf("LENS_ADDR %s is not loopback: configure GitHub sign-in (LENS_GITHUB_CLIENT_ID, LENS_GITHUB_CLIENT_SECRET, LENS_SECRET) before exposing Lens", addr)
		}
		a, _ := auth.New(database, strings.Repeat("dev", 11))
		srv.Auth = a
		a.DevUser = auth.User{Login: "local"}
		if token := githubToken(); token != "" {
			c, err := gh.New(ctx, token, apiURL)
			if err != nil {
				slog.Warn("GitHub disabled", "err", err)
				return nil
			}
			a.DevUser = auth.User{Login: c.Login}
			a.DevClient = c
			srv.Bot = api.BotFromToken(c)
			slog.Info("single-user dev mode", "github", c.Login)
		} else {
			slog.Warn("no GitHub token (set GITHUB_TOKEN or log in with gh); running local-only")
		}
		return nil
	}

	a, err := auth.New(database, os.Getenv("LENS_SECRET"))
	if err != nil {
		return err
	}
	a.OAuth = &gh.OAuth{ClientID: clientID, ClientSecret: os.Getenv("LENS_GITHUB_CLIENT_SECRET"), WebURL: os.Getenv("LENS_GITHUB_WEB_URL")}
	if a.OAuth.ClientSecret == "" {
		return errors.New("LENS_GITHUB_CLIENT_SECRET is required with LENS_GITHUB_CLIENT_ID")
	}
	a.APIURL = apiURL
	a.PublicURL = srv.PublicURL
	srv.Auth = a

	switch {
	case os.Getenv("LENS_GITHUB_APP_ID") != "":
		appID, err := strconv.ParseInt(os.Getenv("LENS_GITHUB_APP_ID"), 10, 64)
		if err != nil {
			return fmt.Errorf("LENS_GITHUB_APP_ID: %w", err)
		}
		pemBytes := []byte(os.Getenv("LENS_GITHUB_APP_PRIVATE_KEY"))
		if f := os.Getenv("LENS_GITHUB_APP_PRIVATE_KEY_FILE"); f != "" {
			if pemBytes, err = os.ReadFile(f); err != nil {
				return err
			}
		}
		key, err := gh.ParsePrivateKey(pemBytes)
		if err != nil {
			return err
		}
		srv.Bot = api.BotFromApp(&gh.App{ID: appID, Key: key, APIURL: apiURL}, apiURL)
		slog.Info("GitHub sign-in enabled; background work uses the GitHub App", "app", appID)
	case os.Getenv("LENS_GITHUB_BOT_TOKEN") != "":
		c, err := gh.New(ctx, os.Getenv("LENS_GITHUB_BOT_TOKEN"), apiURL)
		if err != nil {
			return fmt.Errorf("LENS_GITHUB_BOT_TOKEN: %w", err)
		}
		srv.Bot = api.BotFromToken(c)
		slog.Info("GitHub sign-in enabled; background work uses a bot token", "bot", c.Login)
	default:
		slog.Warn("GitHub sign-in enabled without an App or bot token: webhooks and background fetches of private repos will fail")
	}
	return nil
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
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(b)
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) { w.code = c; w.ResponseWriter.WriteHeader(c) }
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		h.ServeHTTP(sw, r)
		if r.URL.Path != "/api/events" && (strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/webhooks/")) {
			slog.Info("http", "method", r.Method, "path", r.URL.Path, "status", sw.code, "dur", time.Since(start).Round(time.Millisecond))
		}
	})
}
