package sqlitestore

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFederationLinkUpgrade62(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "upgrade.db")
	store, err := Open(ctx, file)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `DROP TABLE federation_link_state; DROP TABLE federation_link_operations; UPDATE meta SET value='62' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.NoError(t, UpgradeInPlace(ctx, file))
	reopened, err := Open(ctx, file)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	_, err = reopened.ExecContext(ctx, `SELECT event_uid FROM federation_link_operations UNION ALL SELECT event_uid FROM federation_link_state`)
	require.NoError(t, err)
}
