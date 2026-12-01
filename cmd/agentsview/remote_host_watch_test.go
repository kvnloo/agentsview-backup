package main

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivepush"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/storage"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testutil"
)

type collectionTestPusher struct{ push func(context.Context) }

func (collectionTestPusher) EnsureSchema(context.Context) error { return nil }
func (p collectionTestPusher) PushWithOptions(ctx context.Context, _ storage.PushOptions, _ func(storage.PushProgress)) (storage.PushResult, error) {
	p.push(ctx)
	return storage.PushResult{}, nil
}
func (collectionTestPusher) Close() error { return nil }

// blockedCleanupError holds transport cleanup after the engine lock is free, so
// a shutdown that does not join the worker has nothing else to wait on.
type blockedCleanupError struct {
	cause   error
	entered chan struct{}
	release chan struct{}
}

func (e *blockedCleanupError) Error() string { return e.cause.Error() }
func (e *blockedCleanupError) Unwrap() error { return e.cause }
func (e *blockedCleanupError) RetryCleanup() error {
	close(e.entered)
	<-e.release
	return nil
}

func TestReplicaWatchCollectsScheduledHostsBeforePush(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}, RemoteHosts: []config.RemoteHost{
		{Host: "scheduled", Transport: config.RemoteTransportSSH, Interval: time.Hour},
		{Host: "manual"},
	}}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	calls := make(chan string, 2)
	runRemoteHostSync = func(ctx context.Context, _ config.Config, database *db.DB, host config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		calls <- host.Host
		err := database.UpsertSession(ctx, db.Session{ID: "scheduled~fixture", Project: "fixture", Agent: "claude", Machine: host.Host, MessageCount: 1})
		return remotesync.SyncStats{SessionsSynced: 1, ArchiveChanged: true}, err
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pushed := make(chan bool, 1)
	backend := &localArchiveWriteBackend{appCfg: cfg, database: database, watchHooks: &archivePushWatchHooks{
		startWatcher: func(config.Config, *syncpkg.Engine, syncpkg.WatchCallback, syncpkg.WatcherOptions) (func(), func(), []string) {
			return func() {}, func() {}, nil
		},
		newReplicaPusher: func(*syncpkg.Engine) *replicaPusher {
			return &replicaPusher{session: archivepush.ReplicaSession{Connect: func(context.Context) (storage.Pusher, error) {
				return collectionTestPusher{push: func(ctx context.Context) {
					session, err := database.GetSession(ctx, "scheduled~fixture")
					pushed <- err == nil && session != nil
					cancel()
				}}, nil
			}}}
		},
	}}
	require.NoError(t, backend.ReplicaPushWatch(ctx, pgReplica{}, embedTarget(), ReplicaPushConfig{}, nil, nil, time.Millisecond, time.Hour))
	assert.True(t, <-pushed, "first push must see the collected session")
	assert.Equal(t, "scheduled", <-calls)
	assert.Empty(t, calls, "manual host must not be fetched")
}

func TestWatchStartupFullPreservesManualHost(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}, RemoteHosts: []config.RemoteHost{
		{Host: "manual"}, {Host: "offline", Transport: config.RemoteTransportSSH, Interval: time.Hour},
	}}
	path := filepath.Join(t.TempDir(), "missing.jsonl")
	for _, host := range []string{"manual", "offline"} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: host + "~fixture", Project: "fixture", Agent: "claude", Machine: host, FilePath: &path, MessageCount: 1}))
	}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	runRemoteHostSync = func(_ context.Context, _ config.Config, _ *db.DB, host config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{}, &net.DNSError{Err: "unreachable", Name: host.Host}
	}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	rebuilt, err := pgWatchStartupSync(cfg, database, cfg.RemoteHosts[1:])(t.Context(), engine, true)
	require.NoError(t, err)
	assert.True(t, rebuilt)
	for _, host := range []string{"manual", "offline"} {
		preserved, err := database.GetSession(t.Context(), host+"~fixture")
		require.NoError(t, err)
		assert.NotNil(t, preserved)
	}
}

func TestReplicaWatchJoinsRemoteWorkerOnShutdown(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}, RemoteHosts: []config.RemoteHost{
		{Host: "scheduled", Transport: config.RemoteTransportSSH, Interval: 10 * time.Millisecond},
	}}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	started := make(chan struct{})
	cleaning := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	runRemoteHostSync = func(ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		if calls.Add(1) == 1 {
			return remotesync.SyncStats{}, nil
		}
		close(started)
		<-ctx.Done()
		return remotesync.SyncStats{}, &blockedCleanupError{cause: ctx.Err(), entered: cleaning, release: release}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	backend := &localArchiveWriteBackend{appCfg: cfg, database: database, watchHooks: &archivePushWatchHooks{
		startWatcher: func(config.Config, *syncpkg.Engine, syncpkg.WatchCallback, syncpkg.WatcherOptions) (func(), func(), []string) {
			return func() {}, func() {}, nil
		},
		newReplicaPusher: func(*syncpkg.Engine) *replicaPusher {
			return &replicaPusher{session: archivepush.ReplicaSession{Connect: func(context.Context) (storage.Pusher, error) {
				return collectionTestPusher{push: func(context.Context) {}}, nil
			}}}
		},
	}}
	done := make(chan error, 1)
	go func() {
		done <- backend.ReplicaPushWatch(ctx, pgReplica{}, embedTarget(), ReplicaPushConfig{}, nil, nil, time.Millisecond, time.Hour)
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		cancel()
		close(release)
		require.FailNow(t, "remote worker did not start")
	}
	cancel()
	select {
	case <-cleaning:
	case <-time.After(10 * time.Second):
		close(release)
		require.FailNow(t, "canceled worker did not reach transport cleanup")
	}
	select {
	case <-done:
		assert.Fail(t, "watch returned before its worker exited")
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the worker is held until release
	}
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "watch did not stop")
	}
}

func TestRemoteHostBudgetStartsAfterLockAdmission(t *testing.T) {
	for _, tc := range []struct {
		name                string
		startup, engineHeld bool
	}{
		{"scheduled behind registry", false, false},
		{"scheduled behind engine", false, true},
		{"startup behind registry", true, false},
		{"startup behind engine", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
			host := config.RemoteHost{Host: "fixture", Transport: config.RemoteTransportSSH, FullSyncTimeout: 40 * time.Millisecond} //nolint:kennlint // deadlinetest: the held lock outlasts the host deadline
			engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
			defer engine.Close()
			old := runRemoteHostSync
			t.Cleanup(func() { runRemoteHostSync = old })
			called := make(chan error, 1)
			runRemoteHostSync = func(ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
				reportRemoteImportScope(ctx)(true)
				called <- ctx.Err()
				return remotesync.SyncStats{}, ctx.Err()
			}
			locked := make(chan struct{})
			release := make(chan struct{})
			lockDone := make(chan error, 1)
			go func() {
				hold := func() error { close(locked); <-release; return nil }
				if tc.engineHeld {
					lockDone <- engine.RunExclusiveCtx(t.Context(), hold)
					return
				}
				_, err := httpRemoteCleanupRegistry.Run(func() (remotesync.SyncStats, error) { return remotesync.SyncStats{}, hold() })
				lockDone <- err
			}()
			<-locked
			done := make(chan error, 1)
			go func() {
				if tc.startup {
					_, err := pgWatchStartupSync(cfg, database, []config.RemoteHost{host})(t.Context(), engine, false)
					done <- err
					return
				}
				_, err := scheduledRemoteAttempt(t.Context(), cfg, database, engine, host)()
				done <- err
			}()
			blockedIn := "lockctx.Lock"
			if tc.startup && tc.engineHeld {
				blockedIn = "lockSyncWithProgress"
			}
			observed := assert.Eventually(t, func() bool {
				return testutil.GoroutineBlockedOnMutexIn(blockedIn)
			}, 10*time.Second, 5*time.Millisecond, "contender must reach the held lock")
			unexpected := false
			if observed {
				select {
				case <-called:
					assert.Fail(t, "remote sync entered while the lock was held")
					unexpected = true
				case <-done:
					assert.Fail(t, "contender returned while the lock was held")
					unexpected = true
				case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the held lock keeps the contender out beyond the host deadline
				}
			}
			close(release)
			require.NoError(t, <-lockDone)
			if unexpected {
				return
			}
			require.NoError(t, <-done)
			require.NoError(t, <-called, "waiting for a shared lock must not consume the host budget")
		})
	}
}

func TestWatchStartupStalledFirstHostDoesNotBlockHealthyHost(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
	hosts := []config.RemoteHost{{Host: "stalled", Transport: config.RemoteTransportSSH, FullSyncTimeout: 30 * time.Millisecond}, {Host: "healthy", Transport: config.RemoteTransportSSH}} //nolint:kennlint // deadlinetest: the stalled host waits for its deadline before the healthy host runs
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	runRemoteHostSync = func(ctx context.Context, _ config.Config, database *db.DB, host config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		if host.Host == "stalled" {
			reportRemoteImportScope(ctx)(true)
			<-ctx.Done()
			return remotesync.SyncStats{}, ctx.Err()
		}
		err := database.UpsertSession(ctx, db.Session{ID: "healthy~fixture", Project: "fixture", Agent: "claude", Machine: host.Host, MessageCount: 1})
		return remotesync.SyncStats{SessionsSynced: 1, ArchiveChanged: true}, err
	}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	_, err := pgWatchStartupSync(cfg, database, hosts)(t.Context(), engine, false)
	require.NoError(t, err)
	session, err := database.GetSession(t.Context(), "healthy~fixture")
	require.NoError(t, err)
	assert.NotNil(t, session)
}

func TestWatchStartupRetainedCleanupBlocksFollowingHost(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
	hosts := []config.RemoteHost{{Host: "first"}, {Host: "second"}}
	owner := &syncTransportCleanupError{cause: errors.New("cleanup pending"), results: []error{errors.New("still pending"), errors.New("still pending")}}
	old := runRemoteHostSync
	oldRegistry := httpRemoteCleanupRegistry
	httpRemoteCleanupRegistry = new(remotesync.CleanupRegistry)
	t.Cleanup(func() { runRemoteHostSync = old; httpRemoteCleanupRegistry = oldRegistry })
	var calls []string
	runRemoteHostSync = func(_ context.Context, _ config.Config, _ *db.DB, host config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		calls = append(calls, host.Host)
		if host.Host == "first" && len(calls) == 1 {
			return remotesync.SyncStats{}, owner
		}
		return remotesync.SyncStats{}, nil
	}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	startup := pgWatchStartupSync(cfg, database, hosts)
	_, err := startup(t.Context(), engine, false)
	require.Error(t, err)
	assert.Equal(t, []string{"first"}, calls)
	_, err = startup(t.Context(), engine, false)
	require.Error(t, err)
	assert.Equal(t, []string{"first"}, calls, "a retry must wait for the registry to release cleanup")
}

func TestWatchStartupFullRetryPreservesPendingHosts(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
	hosts := []config.RemoteHost{{Host: "first"}, {Host: "blocked"}, {Host: "last"}}
	owner := &syncTransportCleanupError{cause: errors.New("cleanup pending"), results: []error{errors.New("still pending"), nil}}
	old, oldRegistry := runRemoteHostSync, httpRemoteCleanupRegistry
	httpRemoteCleanupRegistry = new(remotesync.CleanupRegistry)
	t.Cleanup(func() { runRemoteHostSync = old; httpRemoteCleanupRegistry = oldRegistry })
	type call struct {
		host string
		full bool
	}
	var calls []call
	runRemoteHostSync = func(_ context.Context, _ config.Config, _ *db.DB, host config.RemoteHost, full bool) (remotesync.SyncStats, error) {
		calls = append(calls, call{host.Host, full})
		if host.Host == "blocked" && len(calls) == 2 {
			return remotesync.SyncStats{}, owner
		}
		return remotesync.SyncStats{}, nil
	}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	startup := pgWatchStartupSync(cfg, database, hosts)
	initialID, err := database.GetDatabaseID(t.Context())
	require.NoError(t, err)
	_, err = startup(t.Context(), engine, true)
	require.Error(t, err, "pending cleanup must keep startup from publishing")
	assert.Equal(t, []call{{"first", true}, {"blocked", true}}, calls)
	rebuiltID, err := database.GetDatabaseID(t.Context())
	require.NoError(t, err)
	require.NotEqual(t, initialID, rebuiltID)
	_, err = startup(t.Context(), engine, false)
	require.NoError(t, err)
	assert.Equal(t, []call{{"first", true}, {"blocked", true}, {"blocked", true}, {"last", true}}, calls)
	retryID, err := database.GetDatabaseID(t.Context())
	require.NoError(t, err)
	assert.Equal(t, rebuiltID, retryID, "retry must not rebuild the archive again")
}

func TestWatchStartupAbortedRebuildHoldsCollection(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	missing := filepath.Join(t.TempDir(), "missing.jsonl")
	dbtest.SeedSession(t, database, "existing", "project", func(s *db.Session) { s.FilePath = &missing })
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	calls := 0
	runRemoteHostSync = func(context.Context, config.Config, *db.DB, config.RemoteHost, bool) (remotesync.SyncStats, error) {
		calls++
		return remotesync.SyncStats{}, nil
	}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	_, err := pgWatchStartupSync(cfg, database, []config.RemoteHost{{Host: "scheduled"}})(t.Context(), engine, true)
	require.ErrorIs(t, err, syncpkg.ErrUnifiedRebuildAborted)
	assert.Zero(t, calls)
	row, err := database.GetSession(t.Context(), "existing")
	require.NoError(t, err)
	assert.NotNil(t, row)
}

func TestRemoteAttemptBudget(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir()}
	for _, tc := range []struct {
		name       string
		sync, full time.Duration
		reported   bool
		reportFull bool
		wantExpiry bool
	}{
		{name: "unreported scope holds the larger budget", sync: 50 * time.Millisecond, full: time.Hour},
		{name: "incremental scope expires at sync_timeout", sync: 50 * time.Millisecond, full: time.Hour, reported: true, wantExpiry: true},
		{name: "full scope expires at a smaller full_sync_timeout", sync: time.Hour, full: 50 * time.Millisecond, reported: true, reportFull: true, wantExpiry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := config.RemoteHost{Host: "fixture", Transport: config.RemoteTransportSSH, SyncTimeout: tc.sync, FullSyncTimeout: tc.full}
			_, err := boundedRemoteRun(func(ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				assert.Greater(t, time.Until(deadline), 59*time.Minute, "an unreported scope is held to the larger budget")
				if !tc.reported {
					return remotesync.SyncStats{}, nil
				}
				reportRemoteImportScope(ctx)(tc.reportFull)
				select {
				case <-ctx.Done():
					return remotesync.SyncStats{}, ctx.Err()
				case <-time.After(5 * time.Second):
					return remotesync.SyncStats{}, nil
				}
			})(t.Context(), cfg, database, host, false)
			if !tc.wantExpiry {
				require.NoError(t, err)
				return
			}
			var deadlineErr *remotesync.AttemptDeadlineError
			require.ErrorAs(t, err, &deadlineErr)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.False(t, remotesync.IsHostUnavailable(err))
			assert.Equal(t, "exceeded its time limit; raise sync_timeout or full_sync_timeout for this host", remotesync.FailureSummary(err))
		})
	}
}

func TestRemotePartialChangeNotifiesOnError(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir()}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	emitter := &scopedEmitter{scopes: make(chan string, 1)}
	attempt := remoteHostSyncFunc(t.Context(), cfg, database, engine, config.RemoteHost{Host: "fixture"}, func(context.Context, config.Config, *db.DB, config.RemoteHost, bool) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{ArchiveChanged: true}, errors.New("partial import")
	})
	n, err := notifyPartialRemote(attempt, emitter)()
	require.ErrorContains(t, err, "partial import")
	assert.Equal(t, 1, n)
	select {
	case scope := <-emitter.scopes:
		assert.Equal(t, "sessions", scope)
	default:
		require.FailNow(t, "partial change did not notify")
	}
}
