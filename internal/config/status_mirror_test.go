package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func TestDaemonStatusMirror(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	read := func(data string) (*config.DaemonConfig, error) {
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(data), 0o600))
		return config.ReadDaemonConfig()
	}
	cfg, err := read("")
	require.NoError(t, err)
	require.Empty(t, cfg.StatusMirrors)
	const route = "[[status_mirror]]\nproject = 'work'\nsource = 'todoist:Work'\n"
	const valid = route + "destinations = ['notion:Tasks', 'linear:Inbox']\n"
	cfg, err = read(valid)
	require.NoError(t, err)
	require.Equal(t, []config.StatusMirror{{Project: "work", Source: "todoist:Work", Destinations: []string{"notion:Tasks", "linear:Inbox"}}}, cfg.StatusMirrors)
	for _, invalid := range []string{
		route, valid + valid,
		route + "destinations = ['todoist:Work']",
		route + "destinations = ['notion:Tasks', 'notion:Tasks']",
		route + "destinations = ['gitlab:Other']",
		route + "destinations = ['notion:']",
	} {
		_, err := read(invalid)
		require.ErrorContains(t, err, "status_mirror")
	}
}
