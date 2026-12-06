package api

import (
	"strings"
	"testing"
)

func TestOnlyStillImagesCountAsStill(t *testing.T) {
	pngChunk := func(kind string, data string) string {
		n := len(data)
		return string([]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}) + kind + data + "crc!"
	}
	png := "\x89PNG\r\n\x1a\n" + pngChunk("IHDR", "0123456789abc")
	for name, c := range map[string]struct {
		head  string
		still bool
	}{
		"png":                         {png + pngChunk("IDAT", "pixels"), true},
		"png with metadata first":     {png + pngChunk("iCCP", "profile") + pngChunk("IDAT", "pixels"), true},
		"png cut before its pixels":   {png, false},
		"png cut inside its metadata": {png + "\x00\x01\x00\x00iCCPprofile", false},
		"png with large metadata":     {png + pngChunk("tEXt", strings.Repeat("x", 70<<10)) + pngChunk("IDAT", "pixels"), true},
		"animated png after metadata": {png + pngChunk("tEXt", strings.Repeat("x", 70<<10)) + pngChunk("acTL", "\x00\x00\x00\x02\x00\x00\x00\x00") + pngChunk("IDAT", "pixels"), false},
		"animated png":                {png + pngChunk("acTL", "\x00\x00\x00\x02\x00\x00\x00\x00") + pngChunk("IDAT", "pixels"), false},
		"jpeg":                        {"\xff\xd8\xff\xe0\x00\x10JFIF", true},
		"still webp":                  {"RIFF\x00\x00\x00\x00WEBPVP8 \x00\x00\x00\x00\x00", true},
		"lossless webp":               {"RIFF\x00\x00\x00\x00WEBPVP8L\x00\x00\x00\x00\x2f", true},
		"webp cut after its header":   {"RIFF\x00\x00\x00\x00WEBP", false},
		"webp of unknown kind":        {"RIFF\x00\x00\x00\x00WEBPABCD\x00\x00\x00\x00\x00", false},
		"extended still webp":         {"RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x10\x00\x00\x00", true},
		"animated webp":               {"RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x12\x00\x00\x00", false},
		"gif":                         {"GIF89a\x01\x00\x01\x00", false},
		"svg":                         {"<svg xmlns='http://www.w3.org/2000/svg'/>", false},
		"empty":                       {"", false},
	} {
		if got := isStillImage(strings.NewReader(c.head)); got != c.still {
			t.Errorf("%s: still = %v, want %v", name, got, c.still)
		}
	}
}
