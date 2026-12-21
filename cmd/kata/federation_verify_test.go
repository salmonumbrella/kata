package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func TestFederationVerifyOptions(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	for _, tc := range []struct {
		args          []string
		group, repair bool
	}{
		{},
		{[]string{"--group"}, true, false},
		{[]string{"--repair"}, false, true},
		{[]string{"--group", "--repair"}, true, true},
	} {
		server := newFederationRebindCLIServer(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/projects/resolve":
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "example", r.URL.Query().Get("name"))
				writeFederationRebindJSON(t, w, map[string]any{"project": map[string]any{"id": 7, "name": "example"}})
			case "/api/v1/projects/7/federation/verify":
				assert.Equal(t, http.MethodPost, r.Method)
				var body map[string]bool
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, tc.group, body["group"])
				assert.Equal(t, tc.repair, body["repair"])
				writeFederationRebindJSON(t, w, map[string]any{"projects": []string{"example"}, "drift": []string{"issues"}, "repaired": tc.repair})
			default:
				http.NotFound(w, r)
			}
		})
		args := append([]string{"federation", "verify", "--project", "example", "--json"}, tc.args...)
		out, err := runFederationRebindAgainstServer(t, server.URL, args...)
		require.NoError(t, err)
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		assert.Equal(t, tc.repair, got["repaired"])
		assert.Equal(t, []any{"issues"}, got["drift"])
	}
}

func TestFederationVerifyWorkspaceLookupIsReadOnly(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_PROJECT", "")
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, "original"))
	paths, err := config.DiscoverPaths(dir)
	require.NoError(t, err)
	alias, err := config.ComputeAliasIdentity(t.Context(), paths)
	require.NoError(t, err)
	for _, identity := range []string{alias.Identity, "local:///other"} {
		server := newFederationRebindCLIServer(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/projects":
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "aliases", r.URL.Query().Get("include"))
				writeFederationRebindJSON(t, w, map[string]any{"projects": []any{
					map[string]any{"id": 8, "name": "original", "aliases": []any{}},
					map[string]any{"id": 7, "name": "renamed", "aliases": []any{map[string]any{"alias_identity": identity}}},
				}})
			case "/api/v1/projects/7/federation/verify":
				assert.Equal(t, alias.Identity, identity)
				writeFederationRebindJSON(t, w, map[string]any{"projects": []string{"example"}, "drift": []string{}, "repaired": false})
			default:
				t.Errorf("unexpected workspace request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		})
		_, err := runFederationRebindAgainstServer(t, server.URL, "federation", "verify", "--workspace", dir, "--repair", "--json")
		if identity != alias.Identity {
			// An archived alias may be absent while another active project
			// has taken over the old name in .kata.toml.
			ce := requireCLIError(t, err, ExitNotFound)
			require.Contains(t, ce.Hint, "--project")
		} else {
			require.NoError(t, err)
		}
		cfg, err := config.ReadProjectConfig(dir)
		require.NoError(t, err)
		require.Equal(t, "original", cfg.Project.Name)
	}
}
