package similarity

import (
	"regexp"
	"strings"
)

// DistinctGitHubTargets requires positive evidence in both complete titles.
// A repository and one of its issues may describe the same work.
func DistinctGitHubTargets(a, b string) bool {
	left, ok := primaryTarget(a)
	if !ok {
		return false
	}
	right, ok := primaryTarget(b)
	return ok && (left.number == "") == (right.number == "") &&
		(left.number != right.number || !strings.EqualFold(left.repo, right.repo))
}

type githubTarget struct {
	repo, number string
}

// A target can be a leading label or the direct object of a task.
// Keep the accepted phrases narrow so "see", "per" and comparisons
// never turn an incidental reference into a primary target.
const (
	action = `(?:build|prepare|create|open|write|update|fix|add|review|implement|resolve|address|track|document|audit|port|sync|patch|handle|link|investigate)`
	object = `(?:(?:a |the )?(?:fork pr|pr|pull request|docs|documentation|readme|tests|changes?|fix|patch) (?:for|in|on|to) )`
)

var (
	taskPrefix       = regexp.MustCompile(`(?i)^(?:` + action + ` ` + object + `?)?(github )?(issue |repo |repository )?$`)
	taskContinuation = regexp.MustCompile(`(?i)^and ` + action + ` `)
	targetToken      = regexp.MustCompile(`^((?i:https://github\.com/))?([a-zA-Z0-9][a-zA-Z0-9-]{0,38})/([a-zA-Z0-9._-]{1,100})(?:(#|/issues/)([0-9]+))?$`)
)

func primaryTarget(title string) (githubTarget, bool) {
	// Split at the only token containing a slash. Extra references anywhere
	// in the title, even beyond the scoring prefix, make the target uncertain.
	fields := strings.Fields(title)
	for i, field := range fields {
		if !strings.Contains(field, "/") {
			continue
		}
		prefix := strings.Join(fields[:i], " ")
		if prefix != "" {
			prefix += " "
		}
		context := taskPrefix.FindStringSubmatch(prefix)
		suffix := strings.Join(fields[i+1:], " ")
		if context == nil || strings.ContainsAny(suffix, "/#") {
			return githubTarget{}, false
		}
		token := strings.TrimSuffix(field, ":")
		if suffix != "" && token == field && !taskContinuation.MatchString(suffix) &&
			!strings.HasPrefix(suffix, "- ") && !strings.HasPrefix(suffix, "— ") {
			return githubTarget{}, false
		}
		if suffix == "" && token == field {
			token = strings.TrimRight(token, ".!?")
		}
		if strings.Contains(token, "://") {
			token = strings.TrimSuffix(token, "/")
		}
		m := targetToken.FindStringSubmatch(token)
		if m == nil || strings.HasSuffix(m[2], "-") || strings.Contains(m[2], "--") ||
			m[3] == "." || m[3] == ".." || strings.HasSuffix(m[3], ".") {
			return githubTarget{}, false
		}
		// A clone URL can name the same repository with a .git suffix.
		// Leave ambiguous names to ordinary similarity scoring.
		if strings.HasSuffix(strings.ToLower(m[3]), ".git") {
			return githubTarget{}, false
		}
		url, github, kind := m[1] != "", context[1] != "", strings.ToLower(context[2])
		if url {
			// GitHub site routes can have the same shape as owner/repo.
			switch strings.ToLower(m[2]) {
			case "about", "collections", "explore", "features", "marketplace", "notifications",
				"orgs", "search", "settings", "sponsors", "topics", "trending", "users":
				return githubTarget{}, false
			}
		}
		target := githubTarget{repo: m[2] + "/" + m[3]}
		if m[4] == "" {
			// A bare pair can just as easily be a relative path.
			return target, kind != "issue " && (url || github || kind == "repo " || kind == "repository ")
		}
		if url != (m[4] == "/issues/") || kind != "" && kind != "issue " {
			return githubTarget{}, false
		}
		target.number = strings.TrimLeft(m[5], "0")
		return target, target.number != ""
	}
	return githubTarget{}, false
}
