package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/remotesource"
	"go.kenn.io/agentsview/internal/remotesync"
)

// A canceled explicit full import leaves a full journal even when the mirror
// and its recorded data version are current. Its next scheduled run must be
// allowed the full budget, including the work needed to reach the import.
func TestRetainedFullJournalGetsFullWatcherBudget(t *testing.T) {
	var delay atomic.Bool
	ts := newRemoteClaudeFixture(t, func(r *http.Request) {
		if delay.Load() && r.URL.Path == "/api/v1/remote-sync/manifest" {
			timer := time.NewTimer(250 * time.Millisecond) //nolint:kennlint // deadlinetest: the held manifest must outlast the incremental deadline
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
			}
		}
	})
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir()}
	host := config.RemoteHost{Host: "fixture", Transport: config.RemoteTransportHTTP, URL: ts.URL, Token: "remote-token", SyncTimeout: 100 * time.Millisecond, FullSyncTimeout: 3 * time.Second} //nolint:kennlint // deadlinetest: the held manifest outlasts the incremental deadline
	source, err := remotesource.For(host, remotesource.Options{DataDir: cfg.DataDir})
	require.NoError(t, err)
	remote := remotesync.RemoteSync{Host: host.Host, Source: source, DataDir: cfg.DataDir, DB: database}
	_, err = remote.Run(t.Context())
	require.NoError(t, err)
	remote.Full = true
	prepared, err := remote.Prepare(t.Context())
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = prepared.ImportActive(canceled)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, prepared.Close())

	delay.Store(true)
	stats, err := boundedRemoteRun(runRemoteHostSync)(t.Context(), cfg, database, host, false)
	require.NoError(t, err, "a retained full journal must receive the full attempt budget")
	assert.Equal(t, remotesync.FullImportExplicit, stats.FullReason)
	assert.Positive(t, stats.SessionsSynced)
}
