package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const protectionMaxRequiredChecks = 20

type requiredCheck struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Commit string `json:"commit,omitempty"`
}

type checkSubject struct {
	content []string
	history func(context.Context, execer) ([]string, error)
}

func (subj checkSubject) earlier(ctx context.Context, q execer) ([]string, error) {
	if subj.history == nil {
		return nil, nil
	}
	history, err := subj.history(ctx, q)
	if err != nil {
		return nil, err
	}
	exact := map[string]bool{}
	for _, c := range subj.content {
		exact[c] = true
	}
	earlier := []string{}
	for _, c := range history {
		if !exact[c] {
			earlier = append(earlier, c)
		}
	}
	return earlier, nil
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

func requiredChecksOn(ctx context.Context, q execer, repoID int64, names []string, subj checkSubject) ([]requiredCheck, error) {
	out := make([]requiredCheck, 0, len(names))
	var earlier []string
	resolved := false
	for _, name := range names {
		rc, err := currentRequiredCheck(ctx, q, repoID, name, subj.content)
		if err != nil {
			return nil, err
		}
		if rc.State == "missing" {
			if !resolved {
				if earlier, err = subj.earlier(ctx, q); err != nil {
					return nil, err
				}
				resolved = true
			}
			if rc, err = earlierRequiredCheck(ctx, q, repoID, name, earlier); err != nil {
				return nil, err
			}
		}
		out = append(out, rc)
	}
	return out, nil
}

func currentRequiredCheck(ctx context.Context, q execer, repoID int64, name string, content []string) (requiredCheck, error) {
	rc := requiredCheck{Name: name, State: "missing"}
	if len(content) == 0 {
		return rc, nil
	}
	args := append([]any{repoID, name}, anyOf(content)...)
	var commit, status string
	err := q.QueryRowContext(ctx, `SELECT commit_sha, status FROM check_reports WHERE repo_id=? AND name=? AND commit_sha IN (`+inList(len(content))+`)
		ORDER BY id DESC LIMIT 1`, args...).Scan(&commit, &status)
	switch {
	case err == nil:
		rc.State, rc.Commit = status, commit
	case !errors.Is(err, sql.ErrNoRows):
		return rc, err
	}
	return rc, nil
}

func earlierRequiredCheck(ctx context.Context, q execer, repoID int64, name string, earlier []string) (requiredCheck, error) {
	rc := requiredCheck{Name: name, State: "missing"}
	if len(earlier) == 0 {
		return rc, nil
	}
	args := append([]any{repoID, name}, anyOf(earlier)...)
	rows, err := q.QueryContext(ctx, `SELECT c.commit_sha, c.status FROM check_reports c WHERE c.repo_id=? AND c.name=? AND c.commit_sha IN (`+inList(len(earlier))+`)
		AND c.id=(SELECT MAX(id) FROM check_reports x WHERE x.repo_id=c.repo_id AND x.commit_sha=c.commit_sha AND x.name=c.name)`, args...)
	if err != nil {
		return rc, err
	}
	defer rows.Close()
	current := map[string]string{}
	for rows.Next() {
		var commit, status string
		if err := rows.Scan(&commit, &status); err != nil {
			return rc, err
		}
		current[commit] = status
	}
	if err := rows.Err(); err != nil {
		return rc, err
	}
	for _, commit := range earlier {
		if status, found := current[commit]; found {
			if status == "passed" {
				rc.State, rc.Commit = "passed_earlier", commit
			}
			return rc, nil
		}
	}
	return rc, nil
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

func requiredCheckWords(c requiredCheck) string {
	switch c.State {
	case "missing":
		return c.Name + " has not been reported"
	case "running":
		return c.Name + " is still running"
	case "failed":
		return c.Name + " failed"
	case "neutral":
		return c.Name + " is neutral, not passed"
	case "skipped":
		return c.Name + " was skipped, not passed"
	case "passed_earlier":
		return fmt.Sprintf("%s passed only on an earlier commit (%s)", c.Name, short7(c.Commit))
	}
	return c.Name + " is " + c.State
}

func requiredChecksMessage(commit string, unmet []requiredCheck) string {
	words := make([]string, len(unmet))
	for i, c := range unmet {
		words[i] = requiredCheckWords(c)
	}
	return fmt.Sprintf("required checks have not passed on %s: %s", short7(commit), strings.Join(words, "; "))
}
