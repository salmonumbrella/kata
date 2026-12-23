package main

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronCLIReservation(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "worker")
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	job, run := cronCLIUID(t), cronCLIUID(t)
	def := cronCLIJob(t)
	def.Definition.Enabled = true
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "create", "--uid", job, "--file", cronCLIFile(t, def))
	require.NoError(t, err)
	key := "request:" + cronCLIUID(t)
	out, _, err := executeCronCLI(t, env.URL, nil, "job", "reserve", job, "--occurrence-key", key, "--run-uid", run)
	require.NoError(t, err)
	require.Contains(t, out, run)
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "reserve", job, "--occurrence-key", key, "--run-uid", cronCLIUID(t))
	require.ErrorContains(t, err, run)
	out, _, err = executeCronCLI(t, env.URL, nil, "job", "reservation", job, "--occurrence-key", key)
	require.NoError(t, err)
	require.Contains(t, out, run)
	missing := cronCLIUID(t)
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "reserve", missing, "--occurrence-key", key, "--run-uid", run)
	require.ErrorContains(t, err, "not found")
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "reservation", missing, "--occurrence-key", key)
	require.ErrorContains(t, err, "not found")
}
