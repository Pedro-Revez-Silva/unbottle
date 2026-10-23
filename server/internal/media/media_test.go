package media

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/storage"
)

func TestParseVTT(t *testing.T) {
	in := "\ufeffWEBVTT - demo\nKind: captions\n\nNOTE a comment\nspanning lines\n\n" +
		"intro\n00:01.000 --> 00:02.500 align:start position:10%\n<v Pedro>Hello &amp; <i>welcome</i></v>\nsecond line\n\n" +
		"01:00:00.250 --> 01:00:03.000\r\nlate cue\r\n\r\n" +
		"00:00:05.000 --> 00:00:06.000\n\n"
	got, err := ParseTranscript([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	want := []Segment{{1, 2.5, "Hello & welcome second line"}, {3600.25, 3603, "late cue"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestParseSRT(t *testing.T) {
	in := "1\n00:00:00,500 --> 00:00:02,000\nFirst line\nwraps here\n\n2\n00:00:02,000 --> 00:00:04,750\n<font color=\"red\">Second</font>\n"
	got, err := ParseTranscript([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	want := []Segment{{0.5, 2, "First line wraps here"}, {2, 4.75, "Second"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestParseWhisperJSON(t *testing.T) {
	cpp := `{"transcription":[{"offsets":{"from":0,"to":1500},"text":" Hello there."},{"offsets":{"from":1500,"to":2000},"text":"  "}]}`
	got, err := ParseTranscript([]byte(cpp))
	if err != nil || !reflect.DeepEqual(got, []Segment{{0, 1.5, "Hello there."}}) {
		t.Fatalf("whisper.cpp: %+v %v", got, err)
	}
	py := `{"text":"x","segments":[{"start":1.0,"end":2.0,"text":" Hi"}]}`
	got, err = ParseTranscript([]byte(py))
	if err != nil || !reflect.DeepEqual(got, []Segment{{1, 2, "Hi"}}) {
		t.Fatalf("openai-whisper: %+v %v", got, err)
	}
	if _, err := ParseTranscript([]byte("just words")); err == nil {
		t.Fatal("garbage parsed")
	}
}

func TestWebVTTRoundTrip(t *testing.T) {
	segs := []Segment{{0, 1.5, "a <b> & c --> d"}, {3661.042, 3661.042, "e"}}
	out := WebVTT(segs)
	if !strings.HasPrefix(out, "WEBVTT\n\n00:00:00.000 --> 00:00:01.500\na &lt;b&gt; &amp; c --&gt; d\n") || !strings.Contains(out, "01:01:01.042 --> 01:01:03.042") {
		t.Fatalf("vtt:\n%s", out)
	}
	back, err := ParseTranscript([]byte(out))
	if err != nil || len(back) != 2 || back[0].Text != "a <b> & c --> d" {
		t.Fatalf("round trip: %+v %v", back, err)
	}
}

func TestTranscribePipeline(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	st, err := storage.NewDir(filepath.Join(tmp, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	video := func(name string, audio bool) int64 {
		src := filepath.Join(tmp, name)
		args := []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=3"}
		if audio {
			args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:duration=3", "-shortest")
		}
		if out, err := exec.Command("ffmpeg", append(args, "-pix_fmt", "yuv420p", src)...).CombinedOutput(); err != nil {
			t.Fatalf("make video: %v %s", err, out)
		}
		if err := st.PutFile(ctx, "prs/1/"+name, src, "video/mp4"); err != nil {
			t.Fatal(err)
		}
		res, err := database.Exec(`INSERT INTO media(pr_id, kind, title, object_key, status) VALUES(1, 'video', ?, ?, 'processing')`, name, "prs/1/"+name)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	database.Exec(`INSERT INTO repos(id, tenant_id, name, source) VALUES(1, 3, 'r', '/nonexistent')`)
	database.Exec(`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(1, 1, 't', 'main', 'feat')`)
	withAudio, silent := video("talk.mp4", true), video("silent.mp4", false)

	script, _ := filepath.Abs("testdata/fake-transcribe.sh")
	p := NewProcessor(database, st, tmp)
	p.TranscribeCmd = script + " {in} {out}"
	done := make(chan int64, 2)
	p.OnDone = func(_, id int64, ok bool) {
		if !ok {
			t.Errorf("media %d failed", id)
		}
		done <- id
	}
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p.Start(pctx, 2)
	for range 2 {
		select {
		case <-done:
		case <-time.After(60 * time.Second):
			t.Fatal("processing timed out")
		}
	}

	status := func(id int64) (st, msg string) {
		database.QueryRow(`SELECT transcript_status, transcript_error FROM media WHERE id=?`, id).Scan(&st, &msg)
		return
	}
	if s, msg := status(withAudio); s != "ready" {
		t.Fatalf("transcript status %q %s", s, msg)
	}
	segs := segments(t, database, withAudio)
	if len(segs) != 2 || segs[0].Text != "Here is the login flow." || segs[1].Start != 1.2 {
		t.Fatalf("segments %+v", segs)
	}
	var n int
	database.QueryRow(`SELECT COUNT(*) FROM transcript_fts WHERE transcript_fts MATCH 'password'`).Scan(&n)
	if n != 1 {
		t.Fatalf("FTS hits = %d", n)
	}
	if s, _ := status(silent); s != "none" || len(segments(t, database, silent)) != 0 {
		t.Fatalf("video without audio: status %q", s)
	}

	// A broken command marks the transcript failed but leaves the video usable.
	p.TranscribeCmd = "echo boom >&2; exit 3"
	database.Exec(`UPDATE media SET status='processing', object_key='prs/1/talk.mp4' WHERE id=?`, withAudio)
	p.Enqueue(withAudio)
	<-done
	var vs string
	database.QueryRow(`SELECT status FROM media WHERE id=?`, withAudio).Scan(&vs)
	if s, msg := status(withAudio); vs != "ready" || s != "failed" || !strings.Contains(msg, "boom") {
		t.Fatalf("failed transcription: video %q transcript %q %q", vs, s, msg)
	}
}

// A job interrupted by shutdown stays queued in SQLite, is not marked failed, and is
// finished by the next process.
func TestShutdownResumes(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	st, err := storage.NewDir(filepath.Join(tmp, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	src := filepath.Join(tmp, "talk.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-shortest", "-pix_fmt", "yuv420p", src).CombinedOutput(); err != nil {
		t.Fatalf("make video: %v %s", err, out)
	}
	if err := st.PutFile(ctx, "prs/1/talk.mp4", src, "video/mp4"); err != nil {
		t.Fatal(err)
	}
	database.Exec(`INSERT INTO repos(id, tenant_id, name, source) VALUES(1, 3, 'r', '/nonexistent')`)
	database.Exec(`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(1, 1, 't', 'main', 'feat')`)
	res, err := database.Exec(`INSERT INTO media(pr_id, kind, title, object_key, status) VALUES(1, 'video', 'talk', 'prs/1/talk.mp4', 'processing')`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	work := filepath.Join(tmp, "work")
	os.MkdirAll(work, 0o755)

	marker := filepath.Join(tmp, "transcribing")
	p := NewProcessor(database, st, work)
	p.TranscribeCmd = "touch " + marker + "; exec sleep 30"
	p.OnDone = func(_, id int64, ok bool) { t.Errorf("OnDone(%d, %v) called for an interrupted job", id, ok) }
	pctx, cancel := context.WithCancel(ctx)
	p.Start(pctx, 1)
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("transcription never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	p.Wait()

	var vs, ts, verr string
	database.QueryRow(`SELECT status, transcript_status, error FROM media WHERE id=?`, id).Scan(&vs, &ts, &verr)
	if vs != "ready" || ts != "processing" || verr != "" {
		t.Fatalf("after shutdown: video %q transcript %q error %q", vs, ts, verr)
	}
	if left, _ := filepath.Glob(filepath.Join(work, "media-*")); len(left) != 0 {
		t.Fatalf("scratch left behind: %v", left)
	}

	script, _ := filepath.Abs("testdata/fake-transcribe.sh")
	p2 := NewProcessor(database, st, work)
	p2.TranscribeCmd = script + " {in} {out}"
	done := make(chan bool, 1)
	p2.OnDone = func(_, _ int64, ok bool) { done <- ok }
	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	p2.Start(ctx2, 1)
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("resumed job failed")
		}
	case <-time.After(60 * time.Second):
		t.Fatal("resumed job timed out")
	}
	database.QueryRow(`SELECT transcript_status FROM media WHERE id=?`, id).Scan(&ts)
	if ts != "ready" || len(segments(t, database, id)) == 0 {
		t.Fatalf("resumed transcript status %q", ts)
	}
}

func segments(t *testing.T, d *sql.DB, id int64) []Segment {
	rows, err := d.Query(`SELECT start_sec, end_sec, text FROM transcript_segments WHERE media_id=? ORDER BY position`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []Segment
	for rows.Next() {
		var s Segment
		rows.Scan(&s.Start, &s.End, &s.Text)
		out = append(out, s)
	}
	return out
}

func TestRunTranscriberStdout(t *testing.T) {
	dir := t.TempDir()
	wav := filepath.Join(dir, "a b.wav")
	os.WriteFile(wav, nil, 0o644)
	segs, err := RunTranscriber(context.Background(), `test -f {in} && printf '1\n00:00:01,000 --> 00:00:02,000\nfrom stdout\n'`, wav, filepath.Join(dir, "out"), time.Minute)
	if err != nil || len(segs) != 1 || segs[0].Text != "from stdout" {
		t.Fatalf("%+v %v", segs, err)
	}
}
