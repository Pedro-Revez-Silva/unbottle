package api

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Bot transport. When a repository's administrators choose it, review work is copied to
// GitHub by the configured GitHub App / bot instead of each person's own GitHub account.
// The bot is only the transport author: every copy names the local source author (their
// display name or GitHub login, and their stable Unbottle user number, never an email),
// Unbottle keeps the real author and verdict, and the bot never stands in for a person's
// approval:
//   - review verdicts are sent as COMMENT reviews whose text states the local verdict, the
//     reviewed commit and the reviewer, so they can't satisfy (or block) GitHub's required
//     human reviews, and a bot-opened PR never needs the bot to review itself;
//   - per-file viewed state is personal on GitHub and stays in Unbottle;
//   - merges, suggestion commits and branch updates are never sent by the bot.

// attributionRe matches the line the bot adds in front of a copy (see attribution).
var attributionRe = regexp.MustCompile(`^<sub>(?:Posted|Reviewed|Opened) in Unbottle by [^\n<]*· Unbottle user \d+[^\n<]*</sub>\n\n`)

// stripAttribution returns the text of a bot copy without its attribution line.
func stripAttribution(body string) string { return attributionRe.ReplaceAllString(body, "") }

// safeDisplay keeps a name readable and inert on GitHub: no markup, mentions, links,
// emails or line breaks.
func safeDisplay(s string) string {
	if strings.Contains(s, "@") {
		return ""
	}
	var b strings.Builder
	n := 0
	for _, r := range strings.TrimSpace(s) {
		if n >= 60 {
			break
		}
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '-' || r == '.' || r == '\'':
			b.WriteRune(r)
			n++
		}
	}
	return strings.TrimSpace(b.String())
}

// attribution is the line naming the local author of a bot copy. verb is Posted,
// Reviewed or Opened; extra (e.g. the verdict) is appended.
func (s *Server) attribution(ctx context.Context, uid int64, verb, extra string) string {
	var name, login string
	s.DB.QueryRowContext(ctx, `SELECT name, login FROM users WHERE id=?`, uid).Scan(&name, &login)
	who := safeDisplay(name)
	if l := safeDisplay(login); l != "" {
		if who == "" {
			who = l + " (GitHub)"
		} else if !strings.EqualFold(who, l) {
			who += " (" + l + " on GitHub)"
		}
	}
	if who == "" {
		who = "a member"
	}
	line := fmt.Sprintf("<sub>%s in Unbottle by %s · Unbottle user %d", verb, who, uid)
	if extra != "" {
		line += " · " + extra
	}
	return line + "</sub>\n\n"
}

// outBody is the text a job sends for content written by uid: as is through the author's
// own account, with an attribution line through the bot.
func (s *Server) outBody(ctx context.Context, j *job, uid int64, body string) string {
	if j.Transport != transportBot {
		return body
	}
	return s.attribution(ctx, uid, "Posted", "") + body
}

// via records which credentials own a GitHub copy (empty for the author's own account).
func via(j *job) string {
	if j.Transport == transportBot {
		return transportBot
	}
	return ""
}

// botVerdict describes a local verdict for the bot's COMMENT review.
func botVerdict(event, commit string) string {
	v := map[string]string{"APPROVE": "approved", "REQUEST_CHANGES": "requested changes", "COMMENT": "commented"}[event]
	if v == "" {
		v = "commented"
	}
	if len(commit) > 12 {
		commit = commit[:12]
	}
	if commit != "" {
		v += " at " + commit
	}
	return "verdict: " + v + " (an Unbottle review, not a GitHub approval)"
}
