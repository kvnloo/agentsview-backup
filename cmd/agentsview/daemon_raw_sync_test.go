package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawclient"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/rawwatch"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/kit/safefileio"
)

type fakeDaemonRawSyncRuntime struct {
	mu              sync.Mutex
	audits          int
	drains          int
	batches         []syncpkg.WatchBatch
	closed          bool
	auditErr        error
	auditIncomplete bool
	drainErr        error
	batchErr        error
	status          rawcheckpoint.ClientStatus
	onAudit         func()
	onDrain         func()
	onBatch         func(syncpkg.WatchBatch)
	onClose         func()
	roots           []syncpkg.WatchRoot
	handleCalled    chan syncpkg.WatchBatch
}

func (f *fakeDaemonRawSyncRuntime) HandleBatch(_ context.Context, batch syncpkg.WatchBatch) error {
	f.mu.Lock()
	f.batches = append(f.batches, batch)
	err := f.batchErr
	onBatch := f.onBatch
	ch := f.handleCalled
	f.mu.Unlock()
	if onBatch != nil {
		onBatch(batch)
	}
	if ch != nil {
		ch <- batch
	}
	return err
}

func (f *fakeDaemonRawSyncRuntime) AuditAllStatus(context.Context) (bool, error) {
	f.mu.Lock()
	f.audits++
	err := f.auditErr
	complete := err == nil && !f.auditIncomplete
	onAudit := f.onAudit
	f.mu.Unlock()
	if onAudit != nil {
		onAudit()
	}
	return complete, err
}

func (f *fakeDaemonRawSyncRuntime) Drain(context.Context) error {
	f.mu.Lock()
	f.drains++
	err := f.drainErr
	onDrain := f.onDrain
	f.mu.Unlock()
	if onDrain != nil {
		onDrain()
	}
	return err
}

func (f *fakeDaemonRawSyncRuntime) ClientSummary(context.Context) (rawcheckpoint.ClientStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, nil
}

func (f *fakeDaemonRawSyncRuntime) Roots() []syncpkg.WatchRoot {
	return f.roots
}

func (f *fakeDaemonRawSyncRuntime) Close() error {
	f.mu.Lock()
	f.closed = true
	onClose := f.onClose
	f.mu.Unlock()
	if onClose != nil {
		onClose()
	}
	return nil
}

func writePrivateRawSyncCredential(t *testing.T, dir, secret string) string {
	t.Helper()
	require.NoError(t, os.Chmod(dir, 0o700))
	path := filepath.Join(dir, "raw-sync.credential")
	f, err := safefileio.CreatePrivateFile(path)
	require.NoError(t, err)
	_, err = f.WriteString(secret + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	return path
}

func TestDaemonRawSyncBackoffRecoversFromLockContentionAndStopsCleanly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")

		dir := t.TempDir()
		credPath := writePrivateRawSyncCredential(t, dir, "avdc_lock_test")
		cfg := config.Config{
			DataDir: dir,
			RawSync: config.RawSyncConfig{
				Upload:         true,
				Server:         "https://hub.example.test",
				DeviceID:       "dev-lock",
				CredentialFile: credPath,
			},
		}

		board := rawwatch.NewStatusBoard(true)
		rt := &fakeDaemonRawSyncRuntime{
			status: rawcheckpoint.ClientStatus{DeviceID: "dev-lock"},
		}
		var attempts atomic.Int32
		runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
			SharedWatcher:       true,
			Debounce:            2 * time.Second,
			AuditInterval:       15 * time.Minute,
			RetryInterval:       time.Minute,
			SetupInitialBackoff: 5 * time.Second,
			SetupMaxBackoff:     time.Minute,
			OpenRuntime: func(context.Context, config.Config, rawSyncConnection, int) (daemonRawSyncRuntime, error) {
				if attempts.Add(1) <= 2 {
					return nil, rawcheckpoint.ErrStoreLocked
				}
				return rt, nil
			},
		})

		runner.Start(t.Context())
		synctest.Wait()

		// First attempt fails with lock busy -> error state recorded.
		assert.Equal(t, int32(1), attempts.Load())
		snap := board.Snapshot()
		assert.Equal(t, rawwatch.StateError, snap.State)
		assert.Equal(t, "checkpoint or spool is already in use", snap.LastError)

		// Advance past backoff attempts until third attempt succeeds.
		time.Sleep(time.Minute)
		synctest.Wait()

		assert.Equal(t, int32(3), attempts.Load())
		snap = board.Snapshot()
		assert.Equal(t, rawwatch.StateRunning, snap.State)
		assert.Empty(t, snap.LastError)
		rt.mu.Lock()
		assert.Equal(t, 1, rt.audits)
		rt.mu.Unlock()

		runner.Stop()
		rt.mu.Lock()
		assert.True(t, rt.closed)
		rt.mu.Unlock()
	})
}

func TestDaemonRawSyncStopsRetryingOnPermanentDestinationConflict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")

		dir := t.TempDir()
		credPath := writePrivateRawSyncCredential(t, dir, "avdc_conflict_test")
		cfg := config.Config{
			DataDir: dir,
			RawSync: config.RawSyncConfig{
				Upload:         true,
				Server:         "https://hub.example.test",
				DeviceID:       "dev-1",
				CredentialFile: credPath,
			},
		}
		board := rawwatch.NewStatusBoard(true)
		var attempts atomic.Int32
		runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
			SharedWatcher:       true,
			SetupInitialBackoff: time.Second,
			SetupMaxBackoff:     time.Second,
			OpenRuntime: func(context.Context, config.Config, rawSyncConnection, int) (daemonRawSyncRuntime, error) {
				attempts.Add(1)
				return nil, rawcheckpoint.ErrDestinationMismatch
			},
		})

		runner.Start(t.Context())
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()

		assert.Equal(t, int32(1), attempts.Load(), "permanent checkpoint mismatch must not spin")
		snap := board.Snapshot()
		assert.Equal(t, rawwatch.StateConfigError, snap.State)
		assert.Equal(t, "server URL does not match checkpoint destination", snap.LastError)
		assert.Equal(t, "server URL does not match checkpoint destination", snap.Message)

		// A subsequent Reload recovers after a permanent stop without restarting
		// the daemon.
		runner.Reload(cfg)
		synctest.Wait()
		assert.Equal(t, int32(2), attempts.Load(), "reload must re-attempt after permanent stop")
		runner.Stop()
	})
}

func TestDaemonRawSyncCredentialFileErrorNeverLeaksPathAndReloadWakesBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")

		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o700))
		badCred := filepath.Join(dir, "secret-top-dir", "raw-sync.credential")
		require.NoError(t, os.MkdirAll(filepath.Dir(badCred), 0o700))
		require.NoError(t, os.WriteFile(badCred, []byte("avdc_secret_value\n"), 0o644))

		cfg := config.Config{
			DataDir: dir,
			RawSync: config.RawSyncConfig{
				Upload:         true,
				Server:         "https://hub.example.test",
				DeviceID:       "dev-cred",
				CredentialFile: badCred,
			},
		}
		board := rawwatch.NewStatusBoard(true)
		rt := &fakeDaemonRawSyncRuntime{
			status: rawcheckpoint.ClientStatus{DeviceID: "dev-cred"},
		}
		var opened atomic.Int32
		runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
			SharedWatcher:       true,
			SetupInitialBackoff: time.Hour,
			SetupMaxBackoff:     time.Hour,
			OpenRuntime: func(context.Context, config.Config, rawSyncConnection, int) (daemonRawSyncRuntime, error) {
				opened.Add(1)
				return rt, nil
			},
		})

		runner.Start(t.Context())
		synctest.Wait()

		snap := board.Snapshot()
		assert.Equal(t, rawwatch.StateConfigError, snap.State)
		assert.Equal(t, "credential_file is unreadable or not owner-only (0600)", snap.LastError)
		assert.NotContains(t, snap.LastError, badCred)
		assert.NotContains(t, snap.Message, badCred)
		assert.NotContains(t, snap.LastError, "secret-top-dir")
		assert.NotContains(t, snap.LastError, "avdc_secret_value")
		assert.Zero(t, opened.Load())

		// Recreating the file with owner-only permissions (including Windows
		// NTFS ACLs via CreatePrivateFile) and reloading wakes backoff
		// immediately without waiting for the 1-hour backoff timer.
		require.NoError(t, os.Remove(badCred))
		writePrivateRawSyncCredential(t, filepath.Dir(badCred), "avdc_secret_value")
		runner.Reload(cfg)
		synctest.Wait()

		assert.Equal(t, int32(1), opened.Load())
		snap = board.Snapshot()
		assert.Equal(t, rawwatch.StateRunning, snap.State)
		assert.Empty(t, snap.LastError)
		runner.Stop()
	})
}

func TestDaemonRawSyncCoalescesObservedBatchesPreservesErrorAcrossBackoffAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")

		dir := t.TempDir()
		credPath := writePrivateRawSyncCredential(t, dir, "avdc_batch_test")
		cfg := config.Config{
			DataDir: dir,
			RawSync: config.RawSyncConfig{
				Upload:         true,
				Server:         "https://hub.example.test",
				DeviceID:       "dev-batch",
				CredentialFile: credPath,
			},
		}

		board := rawwatch.NewStatusBoard(true)
		capturedAt := time.Now().UTC()
		retryAt := capturedAt.Add(5 * time.Minute)
		rt := &fakeDaemonRawSyncRuntime{
			status: rawcheckpoint.ClientStatus{DeviceID: "dev-batch"},
		}
		runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
			SharedWatcher: true,
			Debounce:      2 * time.Second,
			AuditInterval: time.Hour,
			RetryInterval: time.Minute,
			OpenRuntime: func(context.Context, config.Config, rawSyncConnection, int) (daemonRawSyncRuntime, error) {
				return rt, nil
			},
		})

		runner.Start(t.Context())
		synctest.Wait()

		// Configure the next HandleBatch to fail with HTTP 503 and leave 1 pending generation.
		rt.mu.Lock()
		rt.batchErr = &rawclient.APIError{Status: http.StatusServiceUnavailable, Code: rawclient.CodeInternal}
		rt.status = rawcheckpoint.ClientStatus{
			DeviceID:                "dev-batch",
			LastCaptureAt:           &capturedAt,
			OldestPendingCapturedAt: &capturedAt,
			PendingGenerations:      1,
			RetryAt:                 &retryAt,
		}
		rt.mu.Unlock()

		// Two rapid events coalesce into a single HandleBatch call after debounce.
		runner.ObserveBatch(syncpkg.WatchBatch{Paths: []string{"/sessions/a.jsonl"}})
		runner.ObserveBatch(syncpkg.WatchBatch{Paths: []string{"/sessions/b.jsonl"}})
		time.Sleep(2 * time.Second)
		synctest.Wait()

		rt.mu.Lock()
		require.Len(t, rt.batches, 1)
		assert.ElementsMatch(t, []string{"/sessions/a.jsonl", "/sessions/b.jsonl"}, rt.batches[0].Paths)
		rt.mu.Unlock()

		snap := board.Snapshot()
		assert.Equal(t, rawwatch.StateRetrying, snap.State)
		assert.Equal(t, "HTTP 503 (internal_error)", snap.LastError)

		// Next retry tick runs watch retry; simulate backoff fence where HandleBatch
		// returns nil because retry_at hasn't elapsed yet (PendingGenerations still 1,
		// LastAcceptedAt unchanged). LastError must NOT be cleared yet.
		rt.mu.Lock()
		rt.batchErr = nil
		rt.mu.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()

		snap = board.Snapshot()
		assert.Equal(t, rawwatch.StateRetrying, snap.State)
		assert.Equal(t, "HTTP 503 (internal_error)", snap.LastError,
			"error must stay visible while pending work waits on retry_at")

		// Now simulate upload succeeding on the next retry tick.
		acceptedAt := time.Now().UTC()
		rt.mu.Lock()
		rt.status = rawcheckpoint.ClientStatus{
			DeviceID:           "dev-batch",
			LastCaptureAt:      &capturedAt,
			LastAcceptedAt:     &acceptedAt,
			PendingGenerations: 0,
		}
		rt.mu.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()

		snap = board.Snapshot()
		assert.Equal(t, rawwatch.StateRunning, snap.State)
		assert.Empty(t, snap.LastError)
		require.NotNil(t, snap.LastAcceptedAt)

		runner.Stop()
	})
}

func TestDaemonRawSyncReloadRebuildsRuntimeAndOwnedWatcherStopsOnShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")

		dir := t.TempDir()
		credPath := writePrivateRawSyncCredential(t, dir, "avdc_reload_test")
		cfg := config.Config{
			DataDir: dir,
			RawSync: config.RawSyncConfig{
				Upload:         true,
				Server:         "https://hub.example.test",
				DeviceID:       "dev-reload",
				CredentialFile: credPath,
			},
		}

		board := rawwatch.NewStatusBoard(true)
		var openCount atomic.Int32
		var watcherStarts, watcherStops atomic.Int32
		var firstRT, secondRT *fakeDaemonRawSyncRuntime

		runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
			SharedWatcher: false,
			Debounce:      time.Second,
			AuditInterval: time.Hour,
			RetryInterval: time.Hour,
			OpenRuntime: func(context.Context, config.Config, rawSyncConnection, int) (daemonRawSyncRuntime, error) {
				n := openCount.Add(1)
				rt := &fakeDaemonRawSyncRuntime{status: rawcheckpoint.ClientStatus{DeviceID: "dev-reload"}}
				if n == 1 {
					firstRT = rt
				} else {
					secondRT = rt
				}
				return rt, nil
			},
			StartOwnedWatcher: func(config.Config, []syncpkg.WatchRoot, func(syncpkg.WatchBatch)) (func(), func() error, error) {
				watcherStarts.Add(1)
				return func() { watcherStops.Add(1) }, func() error { return nil }, nil
			},
		})

		runner.Start(t.Context())
		synctest.Wait()
		require.Equal(t, int32(1), openCount.Load())
		require.Equal(t, int32(1), watcherStarts.Load())

		runner.Reload(cfg)
		synctest.Wait()
		require.Equal(t, int32(2), openCount.Load())
		require.Equal(t, int32(2), watcherStarts.Load())
		assert.Equal(t, int32(1), watcherStops.Load())
		firstRT.mu.Lock()
		assert.True(t, firstRT.closed)
		firstRT.mu.Unlock()

		runner.Stop()
		assert.Equal(t, int32(2), watcherStops.Load())
		secondRT.mu.Lock()
		assert.True(t, secondRT.closed)
		secondRT.mu.Unlock()
	})
}

type stubRawSyncUpload struct {
	object rawsync.ObjectRef
	buf    bytes.Buffer
}

type stubRawSyncHub struct {
	mu        sync.Mutex
	objects   map[string][]byte
	uploads   map[string]*stubRawSyncUpload
	manifests []rawsync.Manifest
	committed chan rawsync.Manifest
}

func newStubRawSyncHub(t *testing.T, expectedDevice, expectedCred string) (*httptest.Server, *stubRawSyncHub) {
	t.Helper()
	hub := &stubRawSyncHub{
		objects:   make(map[string][]byte),
		uploads:   make(map[string]*stubRawSyncUpload),
		committed: make(chan rawsync.Manifest, 16),
	}
	var uploadSeq atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/tokens":
			if r.Header.Get("X-AgentsView-Device-ID") != expectedDevice ||
				r.Header.Get("Authorization") != "Bearer "+expectedCred {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"code":"unauthorized","error":"bad credential"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"token":"avdt_test","device_id":%q,"scopes":["raw_sync:upload","raw_sync:commit"],"expires_at":%q}`,
				expectedDevice, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/objects/missing":
			var req struct {
				Objects []rawsync.ObjectRef `json:"objects"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			hub.mu.Lock()
			missing := make([]rawsync.ObjectRef, 0)
			for _, obj := range req.Objects {
				if _, ok := hub.objects[obj.SHA256]; !ok {
					missing = append(missing, obj)
				}
			}
			hub.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			resp, _ := json.Marshal(map[string]any{"missing": missing})
			_, _ = w.Write(resp)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/uploads":
			var req struct {
				Object rawsync.ObjectRef `json:"object"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			id := fmt.Sprintf("upl_%d", uploadSeq.Add(1))
			hub.mu.Lock()
			hub.uploads[id] = &stubRawSyncUpload{object: req.Object}
			hub.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Location", "/api/v1/raw-sync/uploads/"+id)
			w.Header().Set("Upload-Offset", "0")
			_, _ = fmt.Fprintf(w, `{"upload_id":%q,"object":{"sha256":%q,"length":%d},"offset":0,"chunk_bytes":4194304,"complete":false}`,
				id, req.Object.SHA256, req.Object.Length)

		case r.Method == http.MethodPatch && len(r.URL.Path) > len("/api/v1/raw-sync/uploads/"):
			id := r.URL.Path[len("/api/v1/raw-sync/uploads/"):]
			chunk, _ := io.ReadAll(r.Body)
			hub.mu.Lock()
			up := hub.uploads[id]
			var obj rawsync.ObjectRef
			n := 0
			if up != nil {
				obj = up.object
				_, _ = up.buf.Write(chunk)
				n = up.buf.Len()
				sum := sha256.Sum256(up.buf.Bytes())
				hub.objects[hex.EncodeToString(sum[:])] = append([]byte(nil), up.buf.Bytes()...)
			}
			hub.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Upload-Offset", strconv.Itoa(n))
			w.Header().Set("Upload-Complete", "true")
			_, _ = fmt.Fprintf(w, `{"upload_id":%q,"object":{"sha256":%q,"length":%d},"offset":%d,"chunk_bytes":4194304,"complete":true}`,
				id, obj.SHA256, obj.Length, n)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/manifests":
			var manifest rawsync.Manifest
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &manifest)
			hub.mu.Lock()
			hub.manifests = append(hub.manifests, manifest)
			gen := int64(len(hub.manifests))
			hub.mu.Unlock()
			manifestID := fmt.Sprintf("%064x", gen*2)
			receipt := fmt.Sprintf("%064x", gen*2+1)
			select {
			case hub.committed <- manifest:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"manifest_id":%q,"receipt":%q,"generation":%d,"created":true}`, manifestID, receipt, gen)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, hub
}

func TestDaemonHostedRawCaptureEndToEndAndCleanShutdown(t *testing.T) {
	isolateServeTestHome(t)
	t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
	t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
	t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")

	dataDir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
	credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_e2e_secret")

	claudeDir := filepath.Join(t.TempDir(), "claude-projects")
	projDir := filepath.Join(claudeDir, "-tmp-demo")
	require.NoError(t, os.MkdirAll(projDir, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "sess-1.jsonl"),
		[]byte(`{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"hello hosted raw"}}`+"\n"),
		0o600,
	))

	hubServer, hub := newStubRawSyncHub(t, "laptop-e2e", "avdc_e2e_secret")

	cfg := config.Config{
		DataDir:                dataDir,
		DBPath:                 filepath.Join(dataDir, "sessions.db"),
		Host:                   "127.0.0.1",
		ArchiveContent:         config.ArchiveContentFull,
		EventsCoalesceInterval: 0,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
		},
		RawSync: config.RawSyncConfig{
			Hosted:            true,
			Upload:            true,
			Server:            hubServer.URL,
			DeviceID:          "laptop-e2e",
			CredentialFile:    credPath,
			AllowInsecureHTTP: true,
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runServe(ctx, cfg, serveOptions{}, 0) }()
	base := "http://127.0.0.1:" + strconv.Itoa(waitForRestartRuntime(t, dataDir).Port)

	// Wait for the daemon's initial raw-capture audit to upload the fixture to the hub.
	select {
	case manifest := <-hub.committed:
		assert.Equal(t, "claude", string(manifest.Provider))
	case <-time.After(10 * time.Second):
		debugLog, _ := os.ReadFile(filepath.Join(dataDir, "debug.log"))
		require.FailNowf(t, "timed out waiting for daemon raw capture to commit manifest",
			"status=%s\ndebug.log=%s", restartGet(t, base+"/api/v1/daemon/raw-sync"), string(debugLog))
	}

	// Verify /api/v1/daemon/raw-sync reports live healthy upload state.
	var status rawwatch.UploadStatus
	require.Eventually(t, func() bool {
		body := restartGet(t, base+"/api/v1/daemon/raw-sync")
		if err := json.Unmarshal([]byte(body), &status); err != nil {
			return false
		}
		return status.Enabled && status.LastAcceptedAt != nil && status.PendingGenerations == 0
	}, 10*time.Second, 50*time.Millisecond)
	assert.Equal(t, rawwatch.StateRunning, status.State)
	assert.Equal(t, "laptop-e2e", status.DeviceID)
	assert.NotNil(t, status.LastCaptureAt)
	assert.NotNil(t, status.LastAcceptedAt)
	assert.False(t, status.Stalled)
	assert.Empty(t, status.LastError)

	// Verify daemon status CLI output renders raw-sync health lines.
	lines := rawSyncStatusLines(t.Context(), base, "", true)
	require.NotEmpty(t, lines)
	assert.Contains(t, lines[0], "raw-sync: up to date")

	// Unreachable server prints unavailable only when showUnavailable is true.
	closedSrv := httptest.NewServer(http.NotFoundHandler())
	closedSrv.Close()
	assert.Empty(t, rawSyncStatusLines(t.Context(), closedSrv.URL, "", false))
	assert.NotEmpty(t, rawSyncStatusLines(t.Context(), closedSrv.URL, "", true))

	// Hosted mode must not create a local sessions.db archive.
	_, err := os.Stat(cfg.DBPath)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Shut down the daemon cleanly and verify the checkpoint lock is released.
	cancel()
	select {
	case serveErr := <-done:
		require.NoError(t, serveErr)
	case <-time.After(30 * time.Second):
		require.FailNow(t, "daemon did not shut down cleanly")
	}

	reopened, err := rawcheckpoint.Open(t.Context(), rawSyncCheckpointPath(dataDir))
	require.NoError(t, err, "daemon shutdown must release the rawcheckpoint lock")
	require.NoError(t, reopened.Close())
}

func TestDaemonRawSyncNoSyncAndDualMode(t *testing.T) {
	t.Run("no-sync keeps raw capture off and reports state", func(t *testing.T) {
		isolateServeTestHome(t)
		t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")

		dataDir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
		cfg := config.Config{
			DataDir:                dataDir,
			DBPath:                 filepath.Join(dataDir, "sessions.db"),
			Host:                   "127.0.0.1",
			NoSync:                 true,
			ArchiveContent:         config.ArchiveContentFull,
			EventsCoalesceInterval: 0,
			RawSync: config.RawSyncConfig{
				Upload:   true,
				Server:   "https://hub.example.test",
				DeviceID: "dev-nosync",
			},
		}
		base := startRestartServe(t, cfg, serveOptions{})
		body := restartGet(t, base+"/api/v1/daemon/raw-sync")
		var status rawwatch.UploadStatus
		require.NoError(t, json.Unmarshal([]byte(body), &status))
		assert.True(t, status.Enabled)
		assert.Equal(t, rawwatch.StateOffNoSync, status.State)
		assert.Contains(t, status.Message, "--no-sync")

		lines := rawSyncStatusLines(t.Context(), base, "", true)
		require.NotEmpty(t, lines)
		assert.Contains(t, lines[0], "raw-sync: off (--no-sync)")
	})

	t.Run("dual mode runs local archive sync and raw capture together", func(t *testing.T) {
		isolateServeTestHome(t)
		t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")

		dataDir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
		credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_dual_secret")

		claudeDir := filepath.Join(t.TempDir(), "claude-projects")
		projDir := filepath.Join(claudeDir, "-tmp-dual")
		require.NoError(t, os.MkdirAll(projDir, 0o700))
		require.NoError(t, os.WriteFile(
			filepath.Join(projDir, "11111111-1111-1111-1111-111111111111.jsonl"),
			[]byte(`{"type":"user","uuid":"u1","sessionId":"11111111-1111-1111-1111-111111111111","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"hello dual mode"},"cwd":"/work/dual"}`+"\n"+
				`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"11111111-1111-1111-1111-111111111111","timestamp":"2026-12-06T10:00:01Z","message":{"role":"assistant","content":"reply dual one"}}`+"\n"),
			0o600,
		))

		hubServer, hub := newStubRawSyncHub(t, "laptop-dual", "avdc_dual_secret")
		cfg := config.Config{
			DataDir:                dataDir,
			DBPath:                 filepath.Join(dataDir, "sessions.db"),
			Host:                   "127.0.0.1",
			ArchiveContent:         config.ArchiveContentFull,
			EventsCoalesceInterval: 0,
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentClaude: {claudeDir},
			},
			RawSync: config.RawSyncConfig{
				Hosted:            false,
				Upload:            true,
				Server:            hubServer.URL,
				DeviceID:          "laptop-dual",
				CredentialFile:    credPath,
				AllowInsecureHTTP: true,
			},
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- runServe(ctx, cfg, serveOptions{}, 0) }()
		base := "http://127.0.0.1:" + strconv.Itoa(waitForRestartRuntime(t, dataDir).Port)

		select {
		case manifest := <-hub.committed:
			assert.Equal(t, "claude", string(manifest.Provider))
		case <-time.After(15 * time.Second):
			debugLog, _ := os.ReadFile(filepath.Join(dataDir, "debug.log"))
			require.FailNowf(t, "timed out waiting for dual-mode raw capture commit",
				"status=%s\ndebug.log=%s", restartGet(t, base+"/api/v1/daemon/raw-sync"), string(debugLog))
		}

		// Writing a second session file after startup must be picked up through
		// the shared daemon watcher (well before the 15-minute audit interval).
		require.NoError(t, os.WriteFile(
			filepath.Join(projDir, "22222222-2222-2222-2222-222222222222.jsonl"),
			[]byte(`{"type":"user","uuid":"u2","sessionId":"22222222-2222-2222-2222-222222222222","timestamp":"2026-12-06T10:05:00Z","message":{"role":"user","content":"second dual session"},"cwd":"/work/dual"}`+"\n"+
				`{"type":"assistant","uuid":"a2","parentUuid":"u2","sessionId":"22222222-2222-2222-2222-222222222222","timestamp":"2026-12-06T10:05:01Z","message":{"role":"assistant","content":"reply dual two"}}`+"\n"),
			0o600,
		))
		select {
		case manifest := <-hub.committed:
			assert.Equal(t, "claude", string(manifest.Provider))
		case <-time.After(15 * time.Second):
			debugLog, _ := os.ReadFile(filepath.Join(dataDir, "debug.log"))
			require.FailNowf(t, "timed out waiting for shared-watcher commit of new file",
				"status=%s\ndebug.log=%s", restartGet(t, base+"/api/v1/daemon/raw-sync"), string(debugLog))
		}

		// Local archive was also created and synced both startup and post-startup
		// sessions (with their message contents) through the shared watcher.
		require.FileExists(t, cfg.DBPath)
		type sessionListResp struct {
			Sessions []struct {
				ID           string `json:"id"`
				FirstMessage string `json:"first_message"`
			} `json:"sessions"`
		}
		var lastSessionsBody string
		var firstID, secondID string
		if !assert.Eventually(t, func() bool {
			lastSessionsBody = restartGet(t, base+"/api/v1/sessions?include_one_shot=true")
			var resp sessionListResp
			if err := json.Unmarshal([]byte(lastSessionsBody), &resp); err != nil {
				return false
			}
			firstID, secondID = "", ""
			for _, s := range resp.Sessions {
				switch s.FirstMessage {
				case "hello dual mode":
					firstID = s.ID
				case "second dual session":
					secondID = s.ID
				}
			}
			return firstID != "" && secondID != ""
		}, 15*time.Second, 50*time.Millisecond) {
			debugLog, _ := os.ReadFile(filepath.Join(dataDir, "debug.log"))
			require.FailNowf(t, "both fixture sessions must be synced into local SQLite archive",
				"sessions=%s\ndebug.log=%s", lastSessionsBody, string(debugLog))
		}
		assert.Contains(t, restartGet(t, base+"/api/v1/sessions/"+firstID+"/messages"), "reply dual one")
		assert.Contains(t, restartGet(t, base+"/api/v1/sessions/"+secondID+"/messages"), "reply dual two")

		cancel()
		select {
		case serveErr := <-done:
			require.NoError(t, serveErr)
		case <-time.After(30 * time.Second):
			require.FailNow(t, "dual-mode daemon did not shut down cleanly")
		}
	})
}

func TestDaemonRawSyncCaptureErrorPersistsAcrossEmptyDrainAndDoesNotStarveUploads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")

		dir := t.TempDir()
		credPath := writePrivateRawSyncCredential(t, dir, "avdc_capture_err")
		cfg := config.Config{
			DataDir: dir,
			RawSync: config.RawSyncConfig{
				Upload:         true,
				Server:         "https://hub.example.test",
				DeviceID:       "dev-cap",
				CredentialFile: credPath,
			},
		}

		board := rawwatch.NewStatusBoard(true)
		rt := &fakeDaemonRawSyncRuntime{
			status:   rawcheckpoint.ClientStatus{DeviceID: "dev-cap"},
			auditErr: &os.PathError{Op: "open", Path: "/private/unreadable.jsonl", Err: os.ErrPermission},
		}
		runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
			SharedWatcher: true,
			Debounce:      2 * time.Second,
			AuditInterval: 15 * time.Minute,
			RetryInterval: time.Minute,
			OpenRuntime: func(context.Context, config.Config, rawSyncConnection, int) (daemonRawSyncRuntime, error) {
				return rt, nil
			},
		})

		runner.Start(t.Context())
		synctest.Wait()

		// Initial audit failed with permission denied and zero pending uploads ->
		// state must be StateError (not "up to date").
		snap := board.Snapshot()
		assert.Equal(t, rawwatch.StateError, snap.State)
		assert.Equal(t, "permission denied", snap.LastError)

		// One minute later, an empty Drain tick succeeds. That must NOT clear
		// the unresolved capture error.
		time.Sleep(time.Minute)
		synctest.Wait()

		rt.mu.Lock()
		drainsAfterFirstTick := rt.drains
		rt.mu.Unlock()
		assert.Equal(t, 1, drainsAfterFirstTick)
		snap = board.Snapshot()
		assert.Equal(t, rawwatch.StateError, snap.State)
		assert.Equal(t, "permission denied", snap.LastError)

		// Now queue a watch batch whose capture fails persistently. Each retry
		// tick must retain the batch AND still call Drain so queued generations
		// from other sources are not starved.
		rt.mu.Lock()
		rt.batchErr = &os.PathError{Op: "open", Path: "/private/broken.jsonl", Err: os.ErrPermission}
		rt.mu.Unlock()
		runner.ObserveBatch(syncpkg.WatchBatch{Paths: []string{"/private/broken.jsonl"}})
		time.Sleep(2 * time.Second)
		synctest.Wait()

		// Next retry tick runs watch retry (fails) and must still call Drain.
		time.Sleep(time.Minute)
		synctest.Wait()
		rt.mu.Lock()
		drainsAfterFailedBatchRetry := rt.drains
		rt.mu.Unlock()
		assert.Equal(t, drainsAfterFirstTick+1, drainsAfterFailedBatchRetry,
			"failed capture batch retry must still drain queued uploads")

		// An unrelated succeeding watch batch clears only the batch error, NOT
		// the unresolved initial audit error.
		rt.mu.Lock()
		rt.batchErr = nil
		rt.mu.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()

		snap = board.Snapshot()
		assert.Equal(t, rawwatch.StateError, snap.State,
			"unrelated batch success must not clear unresolved audit error")
		assert.Equal(t, "permission denied", snap.LastError)

		// A restarted bounded audit that stops at its work limit before
		// finishing discovery must NOT clear the earlier audit error.
		rt.mu.Lock()
		rt.auditErr = nil
		rt.auditIncomplete = true
		rt.mu.Unlock()
		time.Sleep(15 * time.Minute)
		synctest.Wait()

		snap = board.Snapshot()
		assert.Equal(t, rawwatch.StateError, snap.State,
			"incomplete bounded audit pass must not clear unresolved audit error")
		assert.Equal(t, "permission denied", snap.LastError)

		// Once the discovery pass actually finishes, the audit error clears.
		rt.mu.Lock()
		rt.auditIncomplete = false
		rt.mu.Unlock()
		time.Sleep(15 * time.Minute)
		synctest.Wait()

		snap = board.Snapshot()
		assert.Equal(t, rawwatch.StateRunning, snap.State)
		assert.Empty(t, snap.LastError)
		runner.Stop()
	})
}

func TestDaemonRawSyncOutboxCapacityDegradationReportsErrorNotUpToDate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")

		dataDir := t.TempDir()
		credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_cap_limit")
		claudeDir := filepath.Join(t.TempDir(), "claude-projects")
		projDir := filepath.Join(claudeDir, "-tmp-big")
		require.NoError(t, os.MkdirAll(projDir, 0o700))
		// Write a transcript larger than the isolated 1 KiB outbox limit so the
		// initial audit hits ErrOutboxFull and marks root coverage degraded.
		bigLine := fmt.Sprintf(`{"type":"user","uuid":"u1","sessionId":"big-1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"%s"}}`+"\n",
			bytes.Repeat([]byte("x"), 2048))
		require.NoError(t, os.WriteFile(filepath.Join(projDir, "big-1.jsonl"), []byte(bigLine), 0o600))

		cfg := config.Config{
			DataDir: dataDir,
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentClaude: {claudeDir},
			},
			RawSync: config.RawSyncConfig{
				Upload:         true,
				Server:         "https://hub.example.test",
				DeviceID:       "dev-cap-limit",
				CredentialFile: credPath,
			},
		}

		board := rawwatch.NewStatusBoard(true)
		runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
			SharedWatcher: true,
			Debounce:      2 * time.Second,
			AuditInterval: 15 * time.Minute,
			RetryInterval: time.Minute,
			OpenRuntime: func(ctx context.Context, appCfg config.Config, conn rawSyncConnection, auditLimit int) (daemonRawSyncRuntime, error) {
				providers, roots, err := rawSyncProvidersAndRoots(ctx, appCfg)
				if err != nil {
					return nil, err
				}
				store, err := rawcheckpoint.OpenWithOptions(ctx, rawSyncCheckpointPath(appCfg.DataDir), rawcheckpoint.Options{
					MaxOutboxBytes: 1024,
				})
				if err != nil {
					return nil, err
				}
				if err := store.EnsureDevice(ctx, conn.DeviceID); err != nil {
					_ = store.Close()
					return nil, err
				}
				if err := store.EnsureDestination(ctx, conn.Server); err != nil {
					_ = store.Close()
					return nil, err
				}
				capturer := rawcapture.New(store)
				auditor := rawwatch.NewAuditor(store, capturer, auditLimit)
				worker := rawwatch.NewWorker(providers, capturer, auditor, nil)
				return &rawSyncRuntime{
					store:   store,
					auditor: auditor,
					worker:  worker,
					roots:   roots,
				}, nil
			},
		})

		runner.Start(t.Context())
		synctest.Wait()

		snap := board.Snapshot()
		assert.Zero(t, snap.PendingGenerations)
		assert.Equal(t, rawwatch.StateError, snap.State,
			"outbox capacity degradation must report error, not up to date")
		assert.Equal(t, "local outbox is full", snap.LastError)

		runner.Stop()
	})
}
