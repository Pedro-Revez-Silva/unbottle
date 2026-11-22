package main

import (
	"path"
	"regexp"
	"strconv"
	"strings"
)

type ignoreRule struct {
	source   string
	line     int
	text     string
	negate   bool
	dirOnly  bool
	anchored bool
	re       *regexp.Regexp
}

type ignoreFile struct {
	dir         string
	rules       []ignoreRule
	unsupported []ignoreRule
}

type ignoreSet struct {
	files map[string]*ignoreFile
}

type ignoreVerdict struct {
	Ignored     bool
	Rule        string
	Unsupported string
}

func parseIgnoreFile(dir, source, content string) *ignoreFile {
	f := &ignoreFile{dir: dir}
	for i, raw := range strings.Split(content, "\n") {
		r, ok, supported := parseIgnoreLine(raw)
		if !ok {
			continue
		}
		r.source, r.line, r.text = source, i+1, raw
		if !supported {
			f.unsupported = append(f.unsupported, r)
			continue
		}
		f.rules = append(f.rules, r)
	}
	return f
}

func parseIgnoreLine(line string) (ignoreRule, bool, bool) {
	var r ignoreRule
	if strings.ContainsAny(line, "\r\t") {
		return r, strings.TrimSpace(line) != "", false
	}
	line = strings.TrimRight(line, " ")
	if line == "" || strings.HasPrefix(line, "#") {
		return r, false, true
	}
	if strings.HasSuffix(line, "\\") {
		return r, true, false
	}
	switch {
	case strings.HasPrefix(line, "\\#"), strings.HasPrefix(line, "\\!"):
		line = line[1:]
	case strings.HasPrefix(line, "!"):
		r.negate, line = true, line[1:]
	}
	if strings.ContainsAny(line, "[]\\") {
		return r, true, false
	}
	if strings.HasSuffix(line, "/") {
		r.dirOnly, line = true, strings.TrimSuffix(line, "/")
	}
	if line == "" || strings.HasSuffix(line, "/") {
		return r, true, false
	}
	if strings.Contains(line, "/") {
		r.anchored = true
		line = strings.TrimPrefix(line, "/")
	}
	r.re = regexp.MustCompile("^" + globRegexp(line) + "$")
	return r, true, true
}

func globRegexp(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); {
		switch {
		case strings.HasPrefix(p[i:], "**/") && i == 0:
			b.WriteString("(?:.*/)?")
			i += 3
		case strings.HasPrefix(p[i:], "/**/"):
			b.WriteString("/(?:.*/)?")
			i += 4
		case p[i:] == "/**":
			b.WriteString("/.*")
			i += 3
		case p[i] == '*':
			for i < len(p) && p[i] == '*' {
				i++
			}
			b.WriteString("[^/]*")
		case p[i] == '?':
			b.WriteString("[^/]")
			i++
		default:
			b.WriteString(regexp.QuoteMeta(string(rune(p[i]))))
			i++
		}
	}
	return b.String()
}

func byteRunes(s string) string {
	out := make([]rune, len(s))
	for i := 0; i < len(s); i++ {
		out[i] = rune(s[i])
	}
	return string(out)
}

func (r ignoreRule) matches(rel string, isDir bool) bool {
	if r.dirOnly && !isDir {
		return false
	}
	if r.anchored {
		return r.re.MatchString(byteRunes(rel))
	}
	return r.re.MatchString(byteRunes(path.Base(rel)))
}

func (s *ignoreSet) governing(p string) []*ignoreFile {
	var out []*ignoreFile
	for d := path.Dir(p); ; d = path.Dir(d) {
		key := d
		if d == "." {
			key = ""
		}
		if f := s.files[key]; f != nil {
			out = append(out, f)
		}
		if d == "." || d == "/" {
			break
		}
	}
	return out
}

func (s *ignoreSet) excluded(p string, isDir bool) (bool, string) {
	for _, f := range s.governing(p) {
		rel := p
		if f.dir != "" {
			rel = strings.TrimPrefix(p, f.dir+"/")
		}
		for i := len(f.rules) - 1; i >= 0; i-- {
			if r := f.rules[i]; r.matches(rel, isDir) {
				return !r.negate, r.where()
			}
		}
	}
	return false, ""
}

func (r ignoreRule) where() string {
	return r.source + ":" + strconv.Itoa(r.line) + ": " + r.text
}

func (s *ignoreSet) check(p string) ignoreVerdict {
	for _, f := range s.governing(p) {
		if len(f.unsupported) > 0 {
			return ignoreVerdict{Unsupported: f.unsupported[0].where()}
		}
	}
	segs := strings.Split(p, "/")
	for i := 1; i < len(segs); i++ {
		if ex, rule := s.excluded(strings.Join(segs[:i], "/"), true); ex {
			return ignoreVerdict{Ignored: true, Rule: rule}
		}
	}
	ex, rule := s.excluded(p, false)
	return ignoreVerdict{Ignored: ex, Rule: rule}
}

func (s *ignoreSet) dirIgnored(dir string) bool {
	for _, f := range s.governing(dir) {
		if len(f.unsupported) > 0 {
			return false
		}
	}
	segs := strings.Split(dir, "/")
	for i := 1; i <= len(segs); i++ {
		if ex, _ := s.excluded(strings.Join(segs[:i], "/"), true); ex {
			return true
		}
	}
	return false
}

func ignoreFilesFor(p string) []string {
	var out []string
	for d := path.Dir(p); ; d = path.Dir(d) {
		if d == "." {
			out = append(out, ".gitignore")
			break
		}
		out = append(out, d+"/.gitignore")
	}
	return out
}

var secretNames = []string{
	".env", ".env.*", "*.pem", "*.key", "*.p12", "*.pfx", "*.jks", "*.keystore",
	"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", ".netrc", "_netrc", ".npmrc", ".pypirc",
	".git-credentials", "credentials.json", "credentials", "*.tfvars",
}

var secretExamples = []string{".example", ".sample", ".template", ".dist"}

func likelySecret(p string) string {
	name := path.Base(p)
	for _, suffix := range secretExamples {
		if strings.HasSuffix(name, suffix) && strings.HasPrefix(name, ".env") {
			return ""
		}
	}
	for _, pat := range secretNames {
		if ok, _ := path.Match(pat, name); ok {
			return pat
		}
	}
	return ""
}
