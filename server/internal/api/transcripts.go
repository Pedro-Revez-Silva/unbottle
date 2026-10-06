package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/media"
)

func (s *Server) transcript(ctx context.Context, mid int64) ([]media.Segment, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT start_sec, end_sec, text FROM transcript_segments WHERE media_id=? ORDER BY position`, mid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []media.Segment{}
	for rows.Next() {
		var sg media.Segment
		if err := rows.Scan(&sg.Start, &sg.End, &sg.Text); err != nil {
			return nil, err
		}
		out = append(out, sg)
	}
	return out, rows.Err()
}

func (s *Server) getTranscript(w http.ResponseWriter, r *http.Request) error {
	mid, err := pathID(r, "mid")
	if err != nil {
		return err
	}
	if _, err := s.mediaPR(r, mid); err != nil {
		return err
	}
	segs, err := s.transcript(r.Context(), mid)
	if err != nil {
		return err
	}
	return ok(w, segs)
}

// serveCaptions renders the transcript as a WebVTT track; access is checked by serveMedia.
func (s *Server) serveCaptions(w http.ResponseWriter, r *http.Request, mid int64) {
	segs, err := s.transcript(r.Context(), mid)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if len(segs) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	io.WriteString(w, media.WebVTT(segs))
}

type TranscriptHit struct {
	MediaID int64   `json:"mediaId"`
	Title   string  `json:"title"`
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Text    string  `json:"text"`
}

// ftsQuery turns free text into an FTS5 query: every word must match as a prefix, so
// "valid pass" finds "validates the password". Quoting each term keeps FTS syntax out of
// user input.
func ftsQuery(q string) string {
	words := strings.FieldsFunc(q, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\'' })
	var terms []string
	for _, w := range words {
		terms = append(terms, `"`+strings.ReplaceAll(w, `"`, `""`)+`"*`)
	}
	return strings.Join(terms, " ")
}

// searchMedia finds transcript lines in a PR's media, using the SQLite FTS5 index.
func (s *Server) searchMedia(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	match := ftsQuery(r.URL.Query().Get("q"))
	out := []TranscriptHit{}
	if match == "" {
		return ok(w, out)
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT m.id, m.title, t.start_sec, t.end_sec, t.text
		FROM transcript_fts f JOIN transcript_segments t ON t.id=f.rowid JOIN media m ON m.id=t.media_id
		WHERE transcript_fts MATCH ? AND m.pr_id=?
		ORDER BY m.id, t.position LIMIT 200`, match, p.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var h TranscriptHit
		if err := rows.Scan(&h.MediaID, &h.Title, &h.Start, &h.End, &h.Text); err != nil {
			return err
		}
		out = append(out, h)
	}
	return ok(w, out)
}

// transcriptBudget caps transcript text in agent context so a long recording can't crowd
// out the diff. Lines past the budget are summarised as a count.
const transcriptBudget = 6000

func (s *Server) writeTranscripts(ctx context.Context, b *strings.Builder, ms []Media) {
	left := transcriptBudget
	for _, m := range ms {
		if m.Transcript != "ready" {
			continue
		}
		segs, err := s.transcript(ctx, m.ID)
		if err != nil || len(segs) == 0 {
			continue
		}
		fmt.Fprintf(b, "\n### Transcript: %s\n", m.Title)
		for i, sg := range segs {
			line := fmt.Sprintf("[%s] %s\n", clock(sg.Start), oneLine(sg.Text))
			if len(line) > left {
				fmt.Fprintf(b, "… %d more lines (GET /api/media/%d/transcript)\n", len(segs)-i, m.ID)
				left = 0
				break
			}
			b.WriteString(line)
			left -= len(line)
		}
	}
}
