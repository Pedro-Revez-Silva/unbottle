package api

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

const protectionMaxRequiredChecks = 20

type requiredCheck struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Commit string `json:"commit,omitempty"`
}

func validRequiredChecks(names []string) error {
	if len(names) > protectionMaxRequiredChecks {
		return errReason(400, "invalid_input", map[string]any{"field": "requiredChecks", "limit": protectionMaxRequiredChecks},
			"requiredChecks is limited to %d names", protectionMaxRequiredChecks)
	}
	seen := map[string]bool{}
	for i, n := range names {
		field := fmt.Sprintf("requiredChecks[%d]", i)
		if len(n) == 0 || len(n) > checkMaxName || !checkNameRE.MatchString(n) {
			return errReason(400, "invalid_input", map[string]any{"field": field},
				"%s must be 1 to %d characters of letters, digits and . _ : / -, starting with a letter or digit", field, checkMaxName)
		}
		if seen[n] {
			return errReason(400, "invalid_input", map[string]any{"field": field}, "%s names %q twice", field, n)
		}
		seen[n] = true
	}
	return nil
}

func encodeRequiredChecks(names []string) string {
	if len(names) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(names)
	return string(b)
}

func decodeRequiredChecks(raw string) ([]string, error) {
	names := []string{}
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return nil, fmt.Errorf("stored required checks: %w", err)
	}
	return names, nil
}

func inList(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func requiredChecksOn(ctx context.Context, q execer, repoID int64, names []string, content []string) ([]requiredCheck, error) {
	args := append([]any{repoID}, anyOf(names)...)
	args = append(args, anyOf(content)...)
	args = append(args, anyOf(content)...)
	rows, err := q.QueryContext(ctx, `SELECT c.name, c.commit_sha, c.status FROM check_reports c
		WHERE c.repo_id=? AND c.name IN (`+inList(len(names))+`) AND c.commit_sha IN (`+inList(len(content))+`)
		AND c.id=(SELECT MAX(x.id) FROM check_reports x WHERE x.repo_id=c.repo_id AND x.name=c.name AND x.commit_sha IN (`+inList(len(content))+`))`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := map[string]requiredCheck{}
	for rows.Next() {
		var rc requiredCheck
		if err := rows.Scan(&rc.Name, &rc.Commit, &rc.State); err != nil {
			return nil, err
		}
		found[rc.Name] = rc
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]requiredCheck, 0, len(names))
	for _, name := range names {
		rc, ok := found[name]
		if !ok {
			rc = requiredCheck{Name: name, State: "missing"}
		}
		out = append(out, rc)
	}
	return out, nil
}

func anyOf(list []string) []any {
	out := make([]any, len(list))
	for i, v := range list {
		out[i] = v
	}
	return out
}

func unmetChecks(list []requiredCheck) []requiredCheck {
	out := []requiredCheck{}
	for _, c := range list {
		if c.State != "passed" {
			out = append(out, c)
		}
	}
	return out
}

func requiredCheckState(c requiredCheck) string {
	if c.State == "missing" {
		return "no passing result"
	}
	return c.State
}

func requiredChecksSentence(named string, list []requiredCheck) string {
	unmet := unmetChecks(list)
	words := make([]string, len(unmet))
	for i, c := range unmet {
		words[i] = fmt.Sprintf("%s (%s)", c.Name, requiredCheckState(c))
	}
	return fmt.Sprintf("required checks have not passed for the content of %s: %s", short7(named), strings.Join(words, ", "))
}
