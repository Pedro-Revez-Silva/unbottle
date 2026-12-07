package media

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/storage"
)

// Processor turns uploaded videos into a web-friendly MP4 (H.264, faststart),
// a poster frame and a short GIF preview for the GitHub PR body, then transcribes the
// audio when TranscribeCmd is set.
// The media table doubles as the job queue: rows in "processing" are resumed on start.
type Processor struct {
	DB      *sql.DB
	Store   storage.Store
	WorkDir string
	OnDone  func(prID, mediaID int64, ok bool)
	// OnPlayable is called when a video is ready to play but still being transcribed.
	OnPlayable func(mediaID int64)
	// TranscribeCmd is a shell command template run on 16 kHz mono WAV audio. {in} is the
	// WAV file, {out} an output path without extension and {dir} its directory. It must
	// write a .vtt, .srt or whisper .json file next to {out} (or print VTT/SRT to stdout).
	TranscribeCmd string
	// JobTimeout bounds a single media transcode/transcription job (default 10m).
	JobTimeout time.Duration
	mu         sync.Mutex
	pending    []int64
	queued     map[int64]bool
	wake       chan struct{}
	wg         sync.WaitGroup
}

const defaultJobTimeout = 10 * time.Minute

func NewProcessor(db *sql.DB, st storage.Store, workDir string) *Processor {
	return &Processor{
		DB:      db,
		Store:   st,
		WorkDir: workDir,
		queued:  map[int64]bool{},
		wake:    make(chan struct{}, 1),
	}
}

func (p *Processor) jobTimeout() time.Duration {
	if p.JobTimeout > 0 {
		return p.JobTimeout
	}
	return defaultJobTimeout
}

func (p *Processor) pop() (int64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.pending) == 0 {
		return 0, false
	}
	id := p.pending[0]
	p.pending = p.pending[1:]
	delete(p.queued, id)
	return id, true
}

// Start runs the workers until ctx is cancelled. A job interrupted by shutdown is left in
// "processing" (outputs are only recorded once every object is uploaded) and is redone
// from scratch on the next start; Wait blocks until the workers have stopped.
func (p *Processor) Start(ctx context.Context, workers int) {
	// Scratch left by a process that was killed outright.
	old, _ := filepath.Glob(filepath.Join(p.WorkDir, "media-*"))
	for _, d := range old {
		os.RemoveAll(d)
	}
	for i := 0; i < workers; i++ {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			for {
				id, ok := p.pop()
				if !ok {
					select {
					case <-ctx.Done():
						return
					case <-p.wake:
						continue
					}
				}
				if ctx.Err() != nil {
					return
				}
				jctx, cancel := context.WithTimeout(ctx, p.jobTimeout())
				err := p.process(jctx, id)
				cancel()
				if ctx.Err() != nil {
					slog.Info("media processing interrupted by shutdown; will resume on start", "media", id)
					return
				}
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
		}()
	}
	rows, err := p.DB.Query(`SELECT id FROM media WHERE status='processing' OR transcript_status='processing'`)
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

// Wait blocks until all workers have returned after the Start context is cancelled.
func (p *Processor) Wait() { p.wg.Wait() }

// Enqueue never blocks the caller and spawns no goroutines; rows stay "processing" in
// SQLite, so nothing is lost on restart.
func (p *Processor) Enqueue(id int64) {
	p.mu.Lock()
	if !p.queued[id] {
		p.queued[id] = true
		p.pending = append(p.pending, id)
	}
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Processor) process(ctx context.Context, id int64) error {
	var key, kind, status string
	var dur float64
	if err := p.DB.QueryRow(`SELECT object_key, kind, status, duration FROM media WHERE id=?`, id).Scan(&key, &kind, &status, &dur); err != nil {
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
	if status == "ready" {
		// Already transcoded; only the transcript is outstanding (e.g. after a restart).
		return p.storeTranscript(ctx, id, dir, src, dur)
	}

	dur = probeDuration(ctx, src)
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
	st, err := os.Stat(web)
	if err != nil {
		return fmt.Errorf("stat transcoded video: %w", err)
	}
	tstatus := ""
	if p.TranscribeCmd != "" {
		tstatus = "processing"
	}
	if _, err := p.DB.Exec(`UPDATE media SET status='ready', error='', object_key=?, content_type='video/mp4', size=?, poster_key=?, duration=?, transcript_status=? WHERE id=?`,
		webKey, st.Size(), posterKey, dur, tstatus, id); err != nil {
		return err
	}
	// The video is playable now; the transcript follows. A failed transcript doesn't fail
	// the video; it is recorded alongside it.
	if p.TranscribeCmd != "" {
		if p.OnPlayable != nil {
			p.OnPlayable(id)
		}
		return p.storeTranscript(ctx, id, dir, web, dur)
	}
	return nil
}

func (p *Processor) storeTranscript(ctx context.Context, id int64, dir, video string, dur float64) error {
	status, terr := "ready", ""
	segs, err := p.transcribe(ctx, dir, video, dur)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch {
	case err != nil:
		slog.Warn("transcription failed", "media", id, "err", err)
		status, terr = "failed", err.Error()
	case segs == nil:
		status = "none"
	}
	return StoreTranscript(ctx, p.DB, id, segs, status, terr)
}

// transcribe extracts the audio as 16 kHz mono WAV (what whisper and most STT tools
// expect) and runs TranscribeCmd on it. A video without audio yields no segments.
func (p *Processor) transcribe(ctx context.Context, dir, video string, dur float64) ([]Segment, error) {
	if !hasAudio(ctx, video) {
		return nil, nil
	}
	wav := filepath.Join(dir, "audio.wav")
	if err := ffmpeg(ctx, "-i", video, "-vn", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", wav); err != nil {
		return nil, fmt.Errorf("extract audio: %w", err)
	}
	segs, err := RunTranscriber(ctx, p.TranscribeCmd, wav, filepath.Join(dir, "transcript"), 10*time.Minute+time.Duration(dur*3)*time.Second)
	if err == nil && segs == nil {
		segs = []Segment{}
	}
	return segs, err
}

// RunTranscriber runs the command template on wav, writing into outDir, and parses the
// transcript it produced.
func RunTranscriber(ctx context.Context, tmpl, wav, outDir string, timeout time.Duration) ([]Segment, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	out := filepath.Join(outDir, "transcript")
	cmdline := strings.NewReplacer("{in}", shellQuote(wav), "{out}", shellQuote(out), "{dir}", shellQuote(outDir)).Replace(tmpl)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", cmdline)
	cmd.Dir = outDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 500 {
			msg = "…" + msg[len(msg)-500:]
		}
		return nil, fmt.Errorf("transcribe command: %v: %s", err, msg)
	}
	// outDir starts empty, so whatever transcript file the tool wrote there is the result,
	// whichever naming convention it follows.
	for _, ext := range []string{".vtt", ".srt", ".json"} {
		if matches, _ := filepath.Glob(filepath.Join(outDir, "*"+ext)); len(matches) > 0 {
			b, err := os.ReadFile(matches[0])
			if err != nil {
				return nil, err
			}
			return ParseTranscript(b)
		}
	}
	if strings.Contains(stdout.String(), "-->") {
		return ParseTranscript(stdout.Bytes())
	}
	return nil, errors.New("transcribe command wrote no .vtt, .srt or .json file")
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// StoreTranscript replaces a media item's transcript segments and records the outcome.
func StoreTranscript(ctx context.Context, db *sql.DB, id int64, segs []Segment, status, errMsg string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM transcript_segments WHERE media_id=?`, id); err != nil {
		return err
	}
	for i, s := range segs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO transcript_segments(media_id, position, start_sec, end_sec, text) VALUES(?,?,?,?,?)`,
			id, i, s.Start, s.End, s.Text); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE media SET transcript_status=?, transcript_error=? WHERE id=?`, status, errMsg, id); err != nil {
		return err
	}
	return tx.Commit()
}

func hasAudio(ctx context.Context, file string) bool {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "a", "-show_entries", "stream=index", "-of", "csv=p=0", file).Output()
	return err == nil && strings.TrimSpace(string(out)) != ""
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
