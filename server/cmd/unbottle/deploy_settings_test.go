package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

var notPassedByCompose = map[string]string{
	"UNBOTTLE_ADDR":                   "fixed by the production image",
	"UNBOTTLE_DATA_DIR":               "fixed by the production image",
	"UNBOTTLE_WEB_DIR":                "fixed by the production image",
	"UNBOTTLE_ACCESS_GRACE":           "deprecated alias, folded into UNBOTTLE_ACCESS_LEASE by compose.yml",
	"UNBOTTLE_GITHUB_APP_PRIVATE_KEY": "the Compose deployment mounts the key and passes UNBOTTLE_GITHUB_APP_PRIVATE_KEY_FILE",
	"UNBOTTLE_WORKOS_BASE_URL":        "test fixtures only; deploy/rehearsal passes it",
	"UNBOTTLE_WORKOS_":                "a prefix resolveMode matches, not a setting",
}

var settingName = regexp.MustCompile(`^UNBOTTLE_[A-Z0-9_]+$`)

var ownInterpolation = regexp.MustCompile(`^\$\{(UNBOTTLE_[A-Z0-9_]+)(?::[-?][^${}]*)?\}$`)

var interpolatedOtherwise = map[string]string{
	"UNBOTTLE_ACCESS_LEASE": "${UNBOTTLE_ACCESS_LEASE:-${UNBOTTLE_ACCESS_GRACE:-24h}}",
}

func stringLiteral(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	v, err := strconv.Unquote(lit.Value)
	return v, err == nil
}

func passesItsOwnSetting(name string, value yaml.Node) bool {
	if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
		return false
	}
	s := value.Value
	if want, excepted := interpolatedOtherwise[name]; excepted {
		return s == want
	}
	m := ownInterpolation.FindStringSubmatch(s)
	return m != nil && m[1] == name
}

func settingsReadByServer(t *testing.T) map[string]bool {
	t.Helper()
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	fset := token.NewFileSet()
	for _, f := range sources {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				if v, ok := stringLiteral(n); ok && settingName.MatchString(v) {
					read[v] = true
				}
			case *ast.CallExpr:
				if fn, ok := n.Fun.(*ast.Ident); ok && fn.Name == "secretEnv" && len(n.Args) == 1 {
					if v, ok := stringLiteral(n.Args[0]); ok {
						read[v+"_FILE"] = true
					} else {
						t.Errorf("%s: secretEnv is called with something other than a string literal; the setting's _FILE name can't be checked", fset.Position(n.Pos()))
					}
				}
			}
			return true
		})
	}
	return read
}

func composeTags(n *yaml.Node, found *[]string) {
	if n.Tag != "" && !strings.HasPrefix(n.Tag, "!!") {
		*found = append(*found, n.Tag+" at line "+strconv.Itoa(n.Line))
	}
	for _, c := range n.Content {
		composeTags(c, found)
	}
}

func serverEnvironment(t *testing.T, composeFile string) map[string]yaml.Node {
	t.Helper()
	b, err := os.ReadFile(composeFile)
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]struct {
			Environment map[string]yaml.Node `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(b, &compose); err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(b, &document); err != nil {
		t.Fatal(err)
	}
	var tags []string
	composeTags(&document, &tags)
	if len(tags) > 0 {
		t.Errorf("%s uses the Compose merge tags %v, which can drop or replace what the unbottle service receives; this test can't follow them", composeFile, tags)
	}
	service, ok := compose.Services["unbottle"]
	if !ok {
		t.Fatalf("%s has no unbottle service", composeFile)
	}
	return service.Environment
}

func TestTheComposeDeploymentPassesEverySettingTheServerReads(t *testing.T) {
	read := settingsReadByServer(t)
	passed := serverEnvironment(t, filepath.Join("..", "..", "..", "deploy", "compose.yml"))
	example := map[string]bool{}
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`(?m)^#? ?(UNBOTTLE_[A-Z0-9_]+)=`).FindAllStringSubmatch(string(b), -1) {
		example[m[1]] = true
	}
	var missing, stale, undocumented, misrouted []string
	isPassed := func(name string) bool {
		_, ok := passed[name]
		return ok
	}
	for name := range read {
		if _, excused := notPassedByCompose[name]; !excused && !isPassed(name) {
			missing = append(missing, name)
		}
	}
	for name := range notPassedByCompose {
		if !read[name] || isPassed(name) {
			stale = append(stale, name)
		}
	}
	for name, value := range passed {
		if !strings.HasPrefix(name, "UNBOTTLE_") {
			continue
		}
		if !example[name] {
			undocumented = append(undocumented, name)
		}
		if !passesItsOwnSetting(name, value) {
			misrouted = append(misrouted, name)
		}
	}
	for name := range interpolatedOtherwise {
		if !isPassed(name) {
			stale = append(stale, name)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	sort.Strings(undocumented)
	sort.Strings(misrouted)
	if len(read) < 20 || len(passed) < 20 {
		t.Fatalf("found %d settings read and %d passed; the server's code or compose.yml changed shape", len(read), len(passed))
	}
	if len(missing) > 0 {
		t.Errorf("the server reads %v, which deploy/compose.yml's unbottle service doesn't receive; add them there and to deploy/.env.example, or to notPassedByCompose with the reason", missing)
	}
	if len(stale) > 0 {
		t.Errorf("notPassedByCompose or interpolatedOtherwise lists %v, which the server no longer reads, compose.yml now passes, or compose.yml no longer passes", stale)
	}
	if len(misrouted) > 0 {
		t.Errorf("deploy/compose.yml gives %v a value other than ${NAME}, ${NAME:-default} or ${NAME:?message} of the same setting, so what deploy/.env sets for them doesn't reach the server", misrouted)
	}
	if len(undocumented) > 0 {
		t.Errorf("deploy/compose.yml passes %v, which deploy/.env.example doesn't show", undocumented)
	}
}
