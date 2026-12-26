package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJiraSyncBaseURL(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"https://JIRA.example:443/jira/", "https://jira.example/jira"},
		{"http://127.0.0.1:8080/context", "http://127.0.0.1:8080/context"},
	} {
		got, err := CanonicalJiraBaseURL(tc.input)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	for _, input := range []string{"http://jira.example", "https://user:secret@jira.example", "https://jira.example/a/../b", "https://jira.example/a%2fb", "https://jira.example/a%2eb", "https://jira.example/?q=x", "https://jira.example/#x"} {
		_, err := CanonicalJiraBaseURL(input)
		require.Error(t, err, input)
	}
}
