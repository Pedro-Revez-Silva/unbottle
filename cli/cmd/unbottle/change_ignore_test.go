package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

var oracleIgnoreFiles = map[string]string{
	"": "# comment\n\n*.log\n!important.log\nbuild/\n/root-only.txt\ndocs/**/*.tmp\n**/cache\na/**/z\nsecret?.txt\nout/**\n" +
		"\\#hash\n\\!bang\ntrailing   \ndir-only/\nnested/deep/file.md\n*.o\n!keep/*.o\nstar**name\n",
	"sub":        "!*.log\nlocal.txt\n/anchored-here\nx/\n",
	"sub/deeper": "*.md\n!README.md\n",
	"keep":       "!*.o\n",
	"utf":        "??.txt\n",
}

func TestIgnoreRulesMatchGitCheckIgnore(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git is needed on PATH: %v", err)
	}
	dirs := []string{"", "sub/", "sub/deeper/", "docs/", "docs/a/b/", "build/", "a/", "a/b/c/", "x/", "out/", "out/q/",
		"keep/", "sub/x/", "dir-only/", "nested/deep/", "sub/build/", "cache/", "sub/deeper/cache/", "utf/"}
	names := []string{"f.log", "important.log", "root-only.txt", "f.tmp", "z", "secret1.txt", "secret12.txt", "#hash", "!bang",
		"trailing", "f.o", "local.txt", "anchored-here", "README.md", "notes.md", "file.md", "plain.txt", "starXYname", "star/name",
		"é.txt", "ab.txt", "日.txt"}
	set := map[string]bool{}
	for _, d := range dirs {
		for _, n := range names {
			set[d+n] = true
		}
	}
	var paths []string
	for p := range set {
		clash := false
		for q := range set {
			if strings.HasPrefix(q, p+"/") {
				clash = true
				break
			}
		}
		if !clash {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	repo := t.TempDir()
	git := func(stdin string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
				t.Fatalf("git %v: %v", args, err)
			}
		}
		return string(out)
	}
	git("", "init", "-q")
	set2 := &ignoreSet{files: map[string]*ignoreFile{}}
	for dir, content := range oracleIgnoreFiles {
		p := filepath.Join(repo, dir, ".gitignore")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(content), 0o644)
		set2.files[dir] = parseIgnoreFile(dir, filepath.ToSlash(filepath.Join(dir, ".gitignore")), content)
	}
	for _, p := range paths {
		full := filepath.Join(repo, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, nil, 0o644)
	}
	oracle := map[string]bool{}
	for _, line := range strings.Split(git(strings.Join(paths, "\n")+"\n", "-c", "core.quotepath=false", "check-ignore", "--stdin", "--no-index"), "\n") {
		if line != "" {
			oracle[line] = true
		}
	}
	if len(oracle) == 0 || len(oracle) == len(paths) {
		t.Fatalf("the oracle ignored %d of %d paths; the corpus doesn't discriminate", len(oracle), len(paths))
	}
	var wrong []string
	for _, p := range paths {
		v := set2.check(p)
		if v.Unsupported != "" {
			t.Fatalf("%s: unexpected unsupported rule %s", p, v.Unsupported)
		}
		if v.Ignored != oracle[p] {
			wrong = append(wrong, p)
		}
	}
	if len(wrong) > 0 {
		t.Fatalf("%d of %d paths disagree with git check-ignore, e.g. %v", len(wrong), len(paths), wrong[:min(len(wrong), 10)])
	}
	t.Logf("%d paths checked against git check-ignore, %d ignored", len(paths), len(oracle))
}

func TestIgnoreRulesRefuseWhatTheyDoNotSupport(t *testing.T) {
	for _, line := range []string{"[abc].txt", "foo\\bar", "trailing\\ ", "tab\there", "crlf\r", "a//"} {
		f := parseIgnoreFile("", ".gitignore", "ok.txt\n"+line+"\n")
		if len(f.unsupported) != 1 {
			t.Fatalf("%q: %d unsupported rules", line, len(f.unsupported))
		}
		s := &ignoreSet{files: map[string]*ignoreFile{"": f}}
		if v := s.check("dir/new.txt"); v.Unsupported == "" || !strings.HasPrefix(v.Unsupported, ".gitignore:2: ") {
			t.Fatalf("%q: verdict %+v", line, v)
		}
	}
	s := &ignoreSet{files: map[string]*ignoreFile{"sub": parseIgnoreFile("sub", "sub/.gitignore", "[x]\n")}}
	if v := s.check("other/new.txt"); v.Unsupported != "" || v.Ignored {
		t.Fatalf("an unsupported rule decided a path it doesn't govern: %+v", v)
	}
}

func TestLikelySecretNames(t *testing.T) {
	for p, want := range map[string]bool{
		".env": true, "app/.env.local": true, ".env.production": true, ".env.example": false, ".env.sample": false,
		"certs/server.pem": true, "tls.key": true, "id_rsa": true, "id_rsa.pub": false, ".npmrc": true, "aws/credentials": true,
		"prod.tfvars": true, "README.md": false, "keys.go": false, "environment.ts": false,
	} {
		if got := likelySecret(p) != ""; got != want {
			t.Errorf("likelySecret(%q) = %v, want %v", p, got, want)
		}
	}
}
