//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestSessionUsageSplitResponseCountsOnce(t *testing.T) {
	t.Parallel()
	const schema = usageTestSchema
	ctx := t.Context()
	pgURL := testPGSchemaURL(t, schema)

	local := testDB(t)
	dbtest.SeedSplitResponseSession(t, local)
	syncer, err := New(
		ctx, pgURL, schema, local, "split-response-machine", true, storage.PusherOptions{},
	)
	require.NoError(t, err, "create PostgreSQL sync")
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err, "push split-response session")

	remote, err := NewStore(ctx, pgURL, schema, true)
	require.NoError(t, err, "open PostgreSQL store")
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	dbtest.AssertSplitResponseSession(t, remote)
}
