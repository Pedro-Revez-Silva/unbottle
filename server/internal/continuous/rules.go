package continuous

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// MaxRules bounds one policy.
const MaxRules = 50

// Rule kinds. Every rule is declarative and evaluated by the server over the candidate's
// stored content: no repository code runs.
const (
	RuleRequiredPath     = "required_path"
	RuleJSONValid        = "json_valid"
	RuleJSONPointerEqual = "json_pointer_equal"
	RuleBlobHash         = "blob_hash"
)

// RuleKinds lists the supported kinds.
var RuleKinds = []string{RuleRequiredPath, RuleJSONValid, RuleJSONPointerEqual, RuleBlobHash}

// PointerRef is a JSON Pointer (RFC 6901) into one file.
type PointerRef struct {
	Path    string `json:"path"`
	Pointer string `json:"pointer"`
}

// Rule is one policy check. Fields not used by its kind must be empty.
type Rule struct {
	ID     string      `json:"id"`
	Kind   string      `json:"kind"`
	Path   string      `json:"path,omitempty"`
	SHA256 string      `json:"sha256,omitempty"`
	Left   *PointerRef `json:"left,omitempty"`
	Right  *PointerRef `json:"right,omitempty"`
}

var ruleID = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)

// CheckRules validates a policy's rule list.
func CheckRules(rules []Rule) error {
	if len(rules) == 0 || len(rules) > MaxRules {
		return fmt.Errorf("a policy needs 1 to %d rules", MaxRules)
	}
	seen := map[string]bool{}
	for i, r := range rules {
		if !ruleID.MatchString(r.ID) {
			return fmt.Errorf("rule %d: id must be 1-64 of a-z 0-9 . _ -", i+1)
		}
		if seen[r.ID] {
			return fmt.Errorf("rule id %q is used twice", r.ID)
		}
		seen[r.ID] = true
		bad := func(format string, a ...any) error {
			return fmt.Errorf("rule %s: %s", r.ID, fmt.Sprintf(format, a...))
		}
		switch r.Kind {
		case RuleRequiredPath, RuleJSONValid, RuleBlobHash:
			if err := CheckPath(r.Path); err != nil {
				return bad("%v", err)
			}
			if r.Left != nil || r.Right != nil {
				return bad("left/right apply only to %s", RuleJSONPointerEqual)
			}
			if r.Kind == RuleBlobHash {
				if !strings.HasPrefix(r.SHA256, "sha256:") || !validHex(strings.TrimPrefix(r.SHA256, "sha256:")) {
					return bad(`sha256 must be "sha256:" followed by 64 lower-case hex digits`)
				}
			} else if r.SHA256 != "" {
				return bad("sha256 applies only to %s", RuleBlobHash)
			}
		case RuleJSONPointerEqual:
			if r.Path != "" || r.SHA256 != "" || r.Left == nil || r.Right == nil {
				return bad("needs left and right {path, pointer} only")
			}
			for _, p := range []*PointerRef{r.Left, r.Right} {
				if err := CheckPath(p.Path); err != nil {
					return bad("%v", err)
				}
				if _, err := parsePointer(p.Pointer); err != nil {
					return bad("%v", err)
				}
			}
		default:
			return bad("unknown kind %q (want one of %s)", r.Kind, strings.Join(RuleKinds, ", "))
		}
	}
	return nil
}

// PolicyHash is "sha256:" + SHA-256 of the rules' canonical JSON (struct field order,
// empty fields omitted).
func PolicyHash(rules []Rule) string {
	b, _ := json.Marshal(rules)
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// Result is one rule's outcome.
type Result struct {
	Rule    string `json:"rule"`
	Kind    string `json:"kind"`
	Status  string `json:"status"` // passed, failed, error
	Message string `json:"message"`
}

// Reader returns a file's verified content.
type Reader func(e Entry) ([]byte, error)

// Evaluate runs rules over m. A read failure (missing or damaged object) is an "error"
// result, never a pass.
func Evaluate(rules []Rule, m Manifest, read Reader) []Result {
	files := m.Map()
	cache := map[string][]byte{}
	load := func(p string) ([]byte, bool, error) {
		e, ok := files[p]
		if !ok {
			return nil, false, nil
		}
		if b, ok := cache[p]; ok {
			return b, true, nil
		}
		b, err := read(e)
		if err != nil {
			return nil, true, err
		}
		cache[p] = b
		return b, true, nil
	}
	out := make([]Result, 0, len(rules))
	for _, r := range rules {
		res := Result{Rule: r.ID, Kind: r.Kind}
		pass := func(msg string) { res.Status, res.Message = "passed", msg }
		fail := func(msg string) { res.Status, res.Message = "failed", msg }
		errd := func(err error) { res.Status, res.Message = "error", "content could not be read: "+err.Error() }
		switch r.Kind {
		case RuleRequiredPath:
			if _, ok := files[r.Path]; ok {
				pass(r.Path + " is present")
			} else {
				fail(r.Path + " is missing")
			}
		case RuleBlobHash:
			if e, ok := files[r.Path]; !ok {
				fail(r.Path + " is missing")
			} else if b, _, err := load(r.Path); err != nil {
				errd(err)
			} else if got := "sha256:" + Digest(b); got != r.SHA256 || "sha256:"+e.SHA256 != got {
				fail(fmt.Sprintf("%s has content %s, not %s", r.Path, got, r.SHA256))
			} else {
				pass(r.Path + " has the required content")
			}
		case RuleJSONValid:
			b, ok, err := load(r.Path)
			switch {
			case !ok:
				fail(r.Path + " is missing")
			case err != nil:
				errd(err)
			case !validJSON(b):
				fail(r.Path + " is not valid JSON")
			default:
				pass(r.Path + " is valid JSON")
			}
		case RuleJSONPointerEqual:
			lv, lmsg, lerr := pointerValue(load, *r.Left)
			rv, rmsg, rerr := pointerValue(load, *r.Right)
			switch {
			case lerr != nil:
				errd(lerr)
			case rerr != nil:
				errd(rerr)
			case lmsg != "":
				fail(lmsg)
			case rmsg != "":
				fail(rmsg)
			case !bytes.Equal(lv, rv):
				fail(fmt.Sprintf("%s#%s is %s but %s#%s is %s", r.Left.Path, r.Left.Pointer, clip(lv), r.Right.Path, r.Right.Pointer, clip(rv)))
			default:
				pass(fmt.Sprintf("%s#%s equals %s#%s (%s)", r.Left.Path, r.Left.Pointer, r.Right.Path, r.Right.Pointer, clip(lv)))
			}
		default:
			res.Status, res.Message = "error", "unknown rule kind"
		}
		out = append(out, res)
	}
	return out
}

func clip(b []byte) string {
	if len(b) > 120 {
		return string(b[:117]) + "..."
	}
	return string(b)
}

// validJSON: exactly one JSON value. Syntax only: a number's magnitude never makes a
// document invalid.
func validJSON(b []byte) bool { return json.Valid(b) }

// pointerValue resolves ref to canonical JSON. A non-empty msg is a failed check (missing
// file, invalid JSON, absent pointer); err is unreadable content.
func pointerValue(load func(string) ([]byte, bool, error), ref PointerRef) ([]byte, string, error) {
	b, ok, err := load(ref.Path)
	if !ok {
		return nil, ref.Path + " is missing", nil
	}
	if err != nil {
		return nil, "", err
	}
	if !validJSON(b) {
		return nil, ref.Path + " is not valid JSON", nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, ref.Path + " is not valid JSON", nil
	}
	toks, _ := parsePointer(ref.Pointer)
	for _, t := range toks {
		switch x := v.(type) {
		case map[string]any:
			n, ok := x[t]
			if !ok {
				return nil, fmt.Sprintf("%s has nothing at %s", ref.Path, ref.Pointer), nil
			}
			v = n
		case []any:
			i, err := strconv.Atoi(t)
			if err != nil || i < 0 || i >= len(x) || (len(t) > 1 && t[0] == '0') {
				return nil, fmt.Sprintf("%s has nothing at %s", ref.Path, ref.Pointer), nil
			}
			v = x[i]
		default:
			return nil, fmt.Sprintf("%s has nothing at %s", ref.Path, ref.Pointer), nil
		}
	}
	return CanonicalJSON(v), "", nil
}

func parsePointer(p string) ([]string, error) {
	if p == "" {
		return nil, nil
	}
	if !strings.HasPrefix(p, "/") || len(p) > 1024 {
		return nil, fmt.Errorf("pointer %q must be empty or start with /", p)
	}
	parts := strings.Split(p[1:], "/")
	for i, s := range parts {
		for j := 0; j < len(s); j++ {
			if s[j] == '~' && (j+1 >= len(s) || (s[j+1] != '0' && s[j+1] != '1')) {
				return nil, fmt.Errorf("pointer %q has an invalid ~ escape", p)
			}
		}
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(s, "~1", "/"), "~0", "~")
	}
	return parts, nil
}
