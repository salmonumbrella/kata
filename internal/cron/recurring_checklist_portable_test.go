package cron

import (
	"encoding/json/v2"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestRecurringChecklistPortableDocument(t *testing.T) {
	raw := []byte(`{"version":1,"kind":"job","trigger":{"kind":"interval","interval_seconds":3600},"action":{"kind":"notify","recipient":"operator"},"issue":{"kind":"per-run","parent_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","title":"Review","checklist":["Count","Reconcile"]},"overlap":"allow","catchup":"all"}`)
	job, err := ParseJob(raw)
	require.NoError(t, err)
	output, err := json.Marshal(job)
	require.NoError(t, err)
	require.Contains(t, string(output), `"checklist":["Count","Reconcile"]`)
}
