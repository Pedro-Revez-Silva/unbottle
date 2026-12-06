package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
)

const stillImageScanBytes = 32 << 20

func isStillImage(r io.Reader) bool {
	in := bufio.NewReader(io.LimitReader(r, stillImageScanBytes))
	head, _ := in.Peek(12)
	switch {
	case bytes.HasPrefix(head, []byte("\xff\xd8\xff")):
		return true
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		in.Discard(8)
		return pngIsStill(in)
	case len(head) == 12 && bytes.Equal(head[:4], []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP")):
		in.Discard(12)
		return webpIsStill(in)
	default:
		return false
	}
}

func pngIsStill(chunks *bufio.Reader) bool {
	header := make([]byte, 8)
	for {
		if _, err := io.ReadFull(chunks, header); err != nil {
			return false
		}
		switch string(header[4:8]) {
		case "acTL":
			return false
		case "IDAT":
			return true
		}
		skip := int64(binary.BigEndian.Uint32(header[:4])) + 4
		if n, _ := io.CopyN(io.Discard, chunks, skip); n != skip {
			return false
		}
	}
}

func webpIsStill(chunks *bufio.Reader) bool {
	const animationFlag = 0x02
	first, err := chunks.Peek(9)
	if err != nil {
		return false
	}
	switch string(first[:4]) {
	case "VP8 ", "VP8L":
		return true
	case "VP8X":
		return first[8]&animationFlag == 0
	default:
		return false
	}
}

func (s *Server) comparisonIsStill(ctx context.Context, keys ...string) (bool, error) {
	if s.Store == nil {
		return false, errf(503, "object storage is not configured")
	}
	for _, key := range keys {
		obj, _, err := s.Store.Open(ctx, key)
		if err != nil {
			return false, err
		}
		still := isStillImage(obj)
		obj.Close()
		if !still {
			return false, nil
		}
	}
	return true, nil
}
