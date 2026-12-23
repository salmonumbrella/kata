package jirasync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func TestCloudPaginationAndAuthentication(t *testing.T) {
	page := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/jira/rest/api/2/search/jql", r.URL.Path)
		user, pass, ok := r.BasicAuth()
		require.True(t, ok)
		require.Equal(t, "dummy@example.invalid", user)
		require.Equal(t, "dummy-token", pass)
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		if page == 0 {
			require.NotContains(t, body, "nextPageToken")
			_, _ = w.Write([]byte(`{"issues":[],"isLast":false,"nextPageToken":"next"}`))
		} else {
			require.Equal(t, "next", body["nextPageToken"])
			_, _ = w.Write([]byte(`{"issues":[],"isLast":true}`))
		}
		page++
	}))
	defer server.Close()
	client, err := NewClient(config.JiraSyncConfig{BaseURL: server.URL + "/jira"}, func(name string) (string, bool) {
		if name == "KATA_JIRA_USER" {
			return "dummy@example.invalid", true
		}
		return "dummy-token", true
	})
	require.NoError(t, err)
	_, err = client.Issues(t.Context(), "10000", true, nil)
	require.NoError(t, err)
	require.Equal(t, 2, page)
}

func TestCloudTokenOnlyPagination(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		if requests == 0 {
			require.NotContains(t, body, "nextPageToken")
			_, _ = w.Write([]byte(`{"issues":[{"id":"101","fields":{"project":{"id":"10000"}}}],"nextPageToken":"next"}`))
		} else {
			require.Equal(t, "next", body["nextPageToken"])
			_, _ = w.Write([]byte(`{"issues":[{"id":"101","fields":{"project":{"id":"10000"}}},{"id":"102","fields":{"project":{"id":"10000"}}}]}`))
		}
		requests++
	}))
	defer server.Close()
	client, err := NewClient(config.JiraSyncConfig{BaseURL: server.URL}, func(string) (string, bool) { return "dummy", true })
	require.NoError(t, err)
	issues, err := client.Issues(t.Context(), "10000", true, nil)
	require.NoError(t, err)
	require.Len(t, issues, 2)
	require.Equal(t, "101", issues[0].ID)
	require.Equal(t, "102", issues[1].ID)
	require.Equal(t, 2, requests)
}

func TestCloudPaginationEnvelopes(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		valid          bool
	}{
		{"historical final", `{"issues":[]}`, true},
		{"explicit final", `{"issues":[],"isLast":true}`, true},
		{"false without token", `{"issues":[],"isLast":false}`, false},
		{"true with token", `{"issues":[],"isLast":true,"nextPageToken":"unexpected"}`, false},
		{"invalid UTF-8 status", `{"issues":[{"id":"101","fields":{"project":{"id":"10000"},"status":{"id":"` + "\xff" + `"}}}]}`, false},
		{"missing issues", `{"isLast":true}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(tc.response)) }))
			defer server.Close()
			client, err := NewClient(config.JiraSyncConfig{BaseURL: server.URL}, func(string) (string, bool) { return "dummy", true })
			require.NoError(t, err)
			_, err = client.Issues(t.Context(), "10000", true, nil)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestCloudResponseSizeLimit(t *testing.T) {
	for _, size := range []int{8 << 20, (8 << 20) + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			prefix := []byte(`{"issues":[],"isLast":true}`)
			body := append(prefix, bytes.Repeat([]byte(" "), size-len(prefix))...)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
			defer server.Close()
			client, err := NewClient(config.JiraSyncConfig{BaseURL: server.URL}, func(string) (string, bool) { return "dummy", true })
			require.NoError(t, err)
			_, err = client.Issues(t.Context(), "10000", true, nil)
			if size == 8<<20 {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestSelfManagedOffsetAndBearer(t *testing.T) {
	page := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/rest/api/2/search", r.URL.Path)
		require.Equal(t, "Bearer dummy-token", r.Header.Get("Authorization"))
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.Equal(t, float64(page), body["startAt"])
		require.Equal(t, "project = 10000 AND updated >= 1767225600000 ORDER BY id ASC", body["jql"])
		if page == 0 {
			_, _ = w.Write([]byte(`{"issues":[{"id":"101","fields":{"project":{"id":"10000"}}},{"id":"102","fields":{"project":{"id":"10000"}}}],"startAt":0,"maxResults":2,"total":3}`))
		} else {
			_, _ = w.Write([]byte(`{"issues":[{"id":"102","fields":{"project":{"id":"10000"}}},{"id":"103","fields":{"project":{"id":"10000"}}}],"startAt":1,"maxResults":2,"total":3}`))
		}
		page++
	}))
	defer server.Close()
	client, err := NewClient(config.JiraSyncConfig{BaseURL: server.URL}, func(k string) (string, bool) { return "dummy-token", k == "KATA_JIRA_TOKEN" })
	require.NoError(t, err)
	issues, err := client.Issues(t.Context(), "10000", false, new(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
	require.NoError(t, err)
	require.Len(t, issues, 3)
}

func TestCloudRejectsRepeatedPageToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"issues":[],"isLast":false,"nextPageToken":"same"}`))
	}))
	defer server.Close()
	client, err := NewClient(config.JiraSyncConfig{BaseURL: server.URL}, func(string) (string, bool) { return "dummy", true })
	require.NoError(t, err)
	_, err = client.Issues(t.Context(), "10000", true, nil)
	require.Error(t, err)
}

func TestRedirectDoesNotForwardCredentials(t *testing.T) {
	forwarded := false
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded = true }))
	defer destination.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, destination.URL, http.StatusFound) }))
	defer server.Close()
	client, err := NewClient(config.JiraSyncConfig{BaseURL: server.URL}, func(string) (string, bool) { return "dummy", true })
	require.NoError(t, err)
	_, err = client.Project(t.Context(), "EXAMPLE")
	require.Error(t, err)
	require.False(t, forwarded)
}

func TestSelfManagedShift(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ StartAt int }
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(400)
			return
		}
		switch body.StartAt {
		case 0:
			_, _ = w.Write([]byte(`{"issues":[{"id":"101","fields":{"project":{"id":"100"}}},{"id":"102","fields":{"project":{"id":"100"}}}],"startAt":0,"maxResults":2,"total":4}`))
		case 1:
			_, _ = w.Write([]byte(`{"issues":[{"id":"103","fields":{"project":{"id":"100"}}},{"id":"104","fields":{"project":{"id":"100"}}}],"startAt":1,"maxResults":2,"total":3}`))
		case 2:
			_, _ = w.Write([]byte(`{"issues":[{"id":"104","fields":{"project":{"id":"100"}}}],"startAt":2,"maxResults":2,"total":3}`))
		}
	}))
	defer server.Close()
	c, err := NewClient(config.JiraSyncConfig{BaseURL: server.URL}, func(string) (string, bool) { return "dummy", true })
	require.NoError(t, err)
	_, err = c.Issues(t.Context(), "100", false, nil)
	require.Error(t, err)
}
