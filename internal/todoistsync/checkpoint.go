package todoistsync

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	"go.kenn.io/kata/internal/db"
)

const searchedKey = "searched_missing_tasks"

// An unreadable checkpoint just causes another search.
func searchedTasks(raw jsontext.Value) []string {
	var fields, checkpoint map[string]jsontext.Value
	var ids []string
	if json.Unmarshal(raw, &fields) != nil ||
		json.Unmarshal(fields[db.IssueSyncProviderCheckpointKey], &checkpoint) != nil ||
		json.Unmarshal(checkpoint[searchedKey], &ids) != nil {
		return nil
	}
	return ids
}

func (a *Adapter) recordSearch(binding db.IssueSyncBinding, startedAt time.Time, ids []string) func(context.Context, db.ImportBatchResult) (db.IssueSyncBinding, error) {
	return func(ctx context.Context, _ db.ImportBatchResult) (db.IssueSyncBinding, error) {
		var fields, checkpoint map[string]jsontext.Value
		if err := json.Unmarshal(binding.Config, &fields); err != nil {
			return binding, err
		}
		if json.Unmarshal(fields[db.IssueSyncProviderCheckpointKey], &checkpoint) != nil || checkpoint == nil {
			checkpoint = map[string]jsontext.Value{}
		}
		value, err := json.Marshal(ids)
		if err != nil {
			return binding, err
		}
		checkpoint[searchedKey] = value
		raw, err := json.Marshal(checkpoint, json.Deterministic(true))
		if err != nil {
			return binding, err
		}
		fields[db.IssueSyncProviderCheckpointKey] = raw
		config, err := json.Marshal(fields, json.Deterministic(true))
		if err != nil {
			return binding, err
		}
		return a.store.RefreshIssueSyncBinding(ctx, db.IssueSyncBindingUpdateParams{
			BindingID: binding.ID, DisplayName: binding.DisplayName, Config: config, StartedAt: &startedAt,
			BindingUpdatedAt: new(binding.UpdatedAt), ReplaceProviderCheckpoint: true,
		})
	}
}
