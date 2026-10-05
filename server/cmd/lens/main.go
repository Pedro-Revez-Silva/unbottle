package main

import (
	"context"
	"encoding/base64"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Pedro-Revez-Silva/lens/server/internal/api"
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

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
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

	if token := githubToken(); token != "" {
		c, err := gh.New(ctx, token, os.Getenv("LENS_GITHUB_API_URL"))
		if err != nil {
			slog.Warn("GitHub disabled", "err", err)
		} else {
			srv.GH = c
			// Supply credentials to git at runtime only; nothing is written to mirror config.
			srv.GitEnv = []string{
				"GIT_CONFIG_COUNT=1",
				"GIT_CONFIG_KEY_0=http.https://github.com/.extraheader",
				"GIT_CONFIG_VALUE_0=Authorization: Basic " + basic("x-access-token", token),
			}
			slog.Info("GitHub connected", "user", c.Login)
		}
	} else {
		slog.Warn("no GitHub token (set GITHUB_TOKEN or log in with gh); running local-only")
	}

	if ep := os.Getenv("LENS_S3_ENDPOINT"); ep != "" {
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
		} else {
			srv.Store = st
			srv.Media = media.NewProcessor(database, st, filepath.Join(dataDir, "work"))
			srv.Media.OnDone = srv.OnMediaDone
			srv.Media.Start(ctx, 2)
			slog.Info("object storage connected", "endpoint", ep)
		}
	} else {
		slog.Warn("LENS_S3_ENDPOINT not set; media disabled")
	}

	mux := http.NewServeMux()
	routes := srv.Routes()
	mux.Handle("/api/", routes)
	mux.Handle("/media/", routes)
	mux.Handle("/webhooks/", routes)
	mux.Handle("/", spa(env("LENS_WEB_DIR", "./web/dist")))

	hs := &http.Server{Addr: addr, Handler: logRequests(mux), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()
	slog.Info("lens listening", "addr", "http://"+addr)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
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

func basic(user, pass string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
}
