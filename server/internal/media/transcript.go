package media

import (
	"bufio"
	"encoding/json"
	"fmt"
	"html"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Segment is one timed line of a transcript.
type Segment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

// ParseTranscript reads WebVTT, SRT or whisper JSON (whisper.cpp's -oj or openai-whisper's
// segments), detected from the content.
func ParseTranscript(b []byte) ([]Segment, error) {
	s := strings.TrimPrefix(string(b), "\ufeff")
	if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") {
		return parseWhisperJSON([]byte(t))
	}
	if !strings.Contains(s, "-->") {
		return nil, fmt.Errorf("not a VTT, SRT or whisper JSON transcript")
	}
	return parseCues(s)
}

// parseCues handles both WebVTT and SRT: every cue is a timing line ("a --> b") followed by
// text lines up to a blank line. Headers, NOTE blocks, cue identifiers and SRT indexes are
// the lines outside cues, so they're skipped.
func parseCues(s string) ([]Segment, error) {
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	var out []Segment
	var cur *Segment
	var text []string
	flush := func() {
		if cur != nil {
			cur.Text = cleanCueText(strings.Join(text, " "))
			if cur.Text != "" {
				out = append(out, *cur)
			}
		}
		cur, text = nil, nil
	}
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if a, b, ok := strings.Cut(line, "-->"); ok {
			start, err1 := parseTimestamp(a)
			end, err2 := parseTimestamp(firstField(b))
			if err1 != nil || err2 != nil {
				if cur == nil {
					continue
				}
				text = append(text, line)
				continue
			}
			flush()
			cur = &Segment{Start: start, End: end}
			continue
		}
		if cur != nil {
			text = append(text, line)
		}
	}
	flush()
	return out, sc.Err()
}

func firstField(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}

// parseTimestamp accepts hh:mm:ss.mmm, mm:ss.mmm and the SRT comma form.
func parseTimestamp(s string) (float64, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", ".")
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, fmt.Errorf("bad timestamp %q", s)
	}
	var total float64
	for i, p := range parts {
		v, err := strconv.ParseFloat(p, 64)
		if err != nil || v < 0 || (i < len(parts)-1 && strings.Contains(p, ".")) {
			return 0, fmt.Errorf("bad timestamp %q", s)
		}
		total = total*60 + v
	}
	return total, nil
}

var cueTag = regexp.MustCompile(`<[^>]*>`)

func cleanCueText(s string) string {
	s = cueTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

func parseWhisperJSON(b []byte) ([]Segment, error) {
	var in struct {
		// whisper.cpp -oj
		Transcription []struct {
			Offsets struct {
				From float64 `json:"from"`
				To   float64 `json:"to"`
			} `json:"offsets"`
			Text string `json:"text"`
		} `json:"transcription"`
		// openai-whisper and faster-whisper
		Segments []struct {
			Start float64 `json:"start"`
			End   float64 `json:"end"`
			Text  string  `json:"text"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, fmt.Errorf("whisper JSON: %w", err)
	}
	var out []Segment
	for _, t := range in.Transcription {
		out = append(out, Segment{Start: t.Offsets.From / 1000, End: t.Offsets.To / 1000, Text: t.Text})
	}
	for _, t := range in.Segments {
		out = append(out, Segment{Start: t.Start, End: t.End, Text: t.Text})
	}
	res := out[:0]
	for _, s := range out {
		if s.Text = strings.Join(strings.Fields(s.Text), " "); s.Text != "" {
			res = append(res, s)
		}
	}
	return res, nil
}

// WebVTT renders segments as a caption track for <track kind="captions">.
func WebVTT(segs []Segment) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "-->", "--&gt;")
	for _, s := range segs {
		end := s.End
		if end <= s.Start {
			end = s.Start + 2
		}
		fmt.Fprintf(&b, "%s --> %s\n%s\n\n", vttTime(s.Start), vttTime(end), esc.Replace(strings.Join(strings.Fields(s.Text), " ")))
	}
	return b.String()
}

func vttTime(sec float64) string {
	ms := int64(math.Round(sec * 1000))
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}
