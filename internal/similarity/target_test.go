package similarity_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kata/internal/similarity"
)

func TestDistinctGitHubTargets(t *testing.T) {
	const issue = "Build fork PR for example/widget#1822 and link upstream"
	const repo = "Update docs for repository example/widget"
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{issue, "Build fork PR for example/widget#1823 and link upstream", true},
		{issue, "Fix https://github.com/other/widget/issues/1822", true},
		{issue, "Fix https://github.com/example/widget/issues/1823/", true},
		{issue, "Fix example/widget#1823/", false},
		{issue, "https://github.com/EXAMPLE/Widget/issues/01822: fix docs", false},
		{issue, "example/widget#1823: fix docs", true},
		{"Fix example/widget#1822.", "Fix example/widget#1823.", true},
		{"Investigate GitHub issue example/widget#1822", "Investigate GitHub issue example/widget#1823", true},
		{"Update docs for GitHub example/widget", "Update docs for GitHub example/other", true},
		{"Update docs for GitHub example/widget", "Update docs for GitHub example/widget#1823", false},
		{repo, "Update docs per GitHub example/other", false},
		{issue, "Investigate failure per GitHub issue example/widget#1823", false},
		{"https://github.com/example/widget.git", "https://github.com/example/widget", false},
		{repo, "Update docs for repo example/other", true},
		{repo, "Update docs for https://github.com/example/other", true},
		{repo, "Update docs for https://github.com/example/other/", true},
		{repo, "Update docs for https://github.com/example/other//", false},
		{"https://github.com/topics/go", "https://github.com/topics/rust", false},
		{"https://github.com/features/actions", "https://github.com/features/copilot", false},
		{repo, "https://github.com/Topics/go/", false},
		{repo, "https://github.com/settings/profile", false},
		{repo, "https://github.com/about/careers", false},
		{repo, "https://github.com/about/diversity", false},
		{repo, "https://github.com/search/advanced", false},
		{repo, "https://github.com/notifications/subscriptions", false},
		{repo, "https://github.com/EXAMPLE/widget: update docs", false},
		{repo, "Update docs for docs/guide", false},
		{repo, issue, false},
		{issue, "Update docs (see example/widget#1823)", false},
		{issue, "Update docs per example/widget#1823", false},
		{issue, "Build fork PR like example/widget#1823", false},
		{issue, "Compare example/widget#1823 with upstream", false},
		{issue, "example/widget#1823: compare with example/widget#1824", false},
		{issue, "example/widget#1823: " + strings.Repeat("word ", 120) + "#1824", false},
		{issue, "Fix example/widget#0", false},
		{issue, "Fix example/widget#123abc", false},
		{issue, "Fix example/-/widget#123", false},
		{issue, "Fix -example/widget#123", false},
		{issue, "Fix https://github.com.example/org/widget/issues/123", false},
		{issue, "Fix https://github.com/org/widget/issues/123?query", false},
	} {
		assert.Equal(t, tc.want, similarity.DistinctGitHubTargets(tc.a, tc.b), "%q vs %q", tc.a, tc.b)
	}
}
