package media

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Pedro-Revez-Silva/lens/server/internal/storage"
)

// Processor turns uploaded videos into a web-friendly MP4 (H.264, faststart),
// a poster frame and a short GIF preview for the GitHub PR body.
// The media table doubles as the job queue: rows in "processing" are resumed on start.
type Processor struct {
	DB      *sql.DB
	Store   *storage.Store
	WorkDir string
	OnDone  func(prID, mediaID int64, ok bool)
	queue   chan int64
}

func NewProcessor(db *sql.DB, st *storage.Store, workDir string) *Processor {
	return &Processor{DB: db, Store: st, WorkDir: workDir, queue: make(chan int64, 256)}
}

func (p *Processor) Start(ctx context.Context, workers int) {
	for i := 0; i < workers; i++ {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case id := <-p.queue:
					err := p.process(ctx, id)
					if err != nil {
						slog.Error("media processing failed", "media", id, "err", err)
						p.DB.Exec(`UPDATE media SET status='failed', error=? WHERE id=?`, err.Error(), id)
					}
					if p.OnDone != nil {
						var prID int64
						p.DB.QueryRow(`SELECT pr_id FROM media WHERE id=?`, id).Scan(&prID)
						p.OnDone(prID, id, err == nil)
					}
				}
			}
		}()
	}
	rows, err := p.DB.Query(`SELECT id FROM media WHERE status='processing'`)
	if err != nil {
		return
	}
	var pending []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		pending = append(pending, id)
	}
	rows.Close()
	for _, id := range pending {
		p.Enqueue(id)
	}
}

// Enqueue never blocks the caller; rows stay "processing" in SQLite, so nothing is lost on restart.
func (p *Processor) Enqueue(id int64) {
	go func() { p.queue <- id }()
}

func (p *Processor) process(ctx context.Context, id int64) error {
	var key, kind string
	if err := p.DB.QueryRow(`SELECT object_key, kind FROM media WHERE id=?`, id).Scan(&key, &kind); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(p.WorkDir, fmt.Sprintf("media-%d-", id))
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	src := filepath.Join(dir, "source")
	if err := p.Store.GetFile(ctx, key, src); err != nil {
		return fmt.Errorf("download: %w", err)
	}
	if kind != "video" {
		_, err := p.DB.Exec(`UPDATE media SET status='ready' WHERE id=?`, id)
		return err
	}

	dur := probeDuration(ctx, src)
	base := strings.TrimSuffix(key, filepath.Ext(key))
	web := filepath.Join(dir, "web.mp4")
	poster := filepath.Join(dir, "poster.jpg")
	gif := filepath.Join(dir, "preview.gif")

	// Scale to at most 1920 wide with even dimensions; keep audio for narrated walkthroughs.
	if err := ffmpeg(ctx, "-i", src, "-map", "0:v:0", "-map", "0:a?",
		"-vf", "scale='min(1920,iw)':-2", "-c:v", "libx264", "-preset", "veryfast", "-crf", "23",
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "128k", "-movflags", "+faststart", web); err != nil {
		return fmt.Errorf("transcode: %w", err)
	}
	at := "0"
	if dur > 2 {
		at = strconv.FormatFloat(min(dur/3, 5), 'f', 2, 64)
	}
	if err := ffmpeg(ctx, "-ss", at, "-i", web, "-frames:v", "1", "-vf", "scale='min(1280,iw)':-2", "-q:v", "3", poster); err != nil {
		return fmt.Errorf("poster: %w", err)
	}
	if err := ffmpeg(ctx, "-t", "6", "-i", web,
		"-vf", "fps=10,scale=640:-2:flags=lanczos,split[a][b];[a]palettegen=max_colors=128[p];[b][p]paletteuse", gif); err != nil {
		return fmt.Errorf("gif: %w", err)
	}
	webKey, posterKey, gifKey := base+"/web.mp4", base+"/poster.jpg", base+"/preview.gif"
	for _, u := range [][3]string{{webKey, web, "video/mp4"}, {posterKey, poster, "image/jpeg"}, {gifKey, gif, "image/gif"}} {
		if err := p.Store.PutFile(ctx, u[0], u[1], u[2]); err != nil {
			return fmt.Errorf("upload %s: %w", u[0], err)
		}
	}
	st, _ := os.Stat(web)
	_, err = p.DB.Exec(`UPDATE media SET status='ready', error='', object_key=?, content_type='video/mp4', size=?, poster_key=?, duration=? WHERE id=?`,
		webKey, st.Size(), posterKey, dur, id)
	return err
}

func probeDuration(ctx context.Context, file string) float64 {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", file).Output()
	if err != nil {
		return 0
	}
	f, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return f
}

func ffmpeg(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "ffmpeg", append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
