//go:build pgtest

package postgres

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/pricingrefresh"
)

const pricingTestCooldown = 24 * time.Hour

var pricingTestNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// pricedHostedFixture projects one session priced by synthetic-model and
// returns the hosted reader and a pricing store over its connection.
func pricedHostedFixture(t *testing.T) (projectionFixture, *HostedStore, *PricingStore) {
	t.Helper()
	f := newProjectionFixture(t)
	m, _ := f.accept(t, "device-a", "priced", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("priced transcript")))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	return f, h, NewPricingStore(h.DB())
}

func syntheticCatalog(input, output string) pricing.Catalog {
	return pricing.Catalog{LiteLLM: []pricing.ModelPricing{{
		ModelPattern:  "synthetic-model",
		InputPerMTok:  money.MustParseDollars(input),
		OutputPerMTok: money.MustParseDollars(output),
	}}}
}

func hostedSessionCost(t *testing.T, h *HostedStore) int64 {
	t.Helper()
	usage, err := h.GetSessionUsage(t.Context(), "codex:portable", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.True(t, usage.HasCost)
	return usage.Cost.Microdollars
}

// TestPricingStoreRefreshesHostedPricing runs the local archive's pricing
// lifecycle against a hosted tenant: fetched rates price the next read, a
// refresh inside the cooldown does not fetch, a later refresh replaces rates
// that changed, and built-in rates the catalogs omit stay priced.
func TestPricingStoreRefreshesHostedPricing(t *testing.T) {
	t.Parallel()
	_, h, store := pricedHostedFixture(t)
	var _ pricingrefresh.Store = store

	catalog := syntheticCatalog("2", "3")
	fetches := 0
	fetch := func(context.Context) (pricing.Catalog, error) {
		fetches++
		return catalog, nil
	}
	builtInOnly := func() {
		t.Helper()
		rows, err := store.ListModelPricing(t.Context())
		require.NoError(t, err)
		assert.True(t, slices.ContainsFunc(rows, func(r db.ModelPricing) bool {
			return r.ModelPattern == "k3-agent"
		}), "a supplemental-only rate must survive a refresh that omits it")
	}

	refreshed, err := store.Refresh(t.Context(), fetch, pricingTestCooldown, pricingTestNow)
	require.NoError(t, err)
	assert.True(t, refreshed)
	assert.Equal(t, int64(43), hostedSessionCost(t, h))
	builtInOnly()

	catalog = syntheticCatalog("5", "7")
	refreshed, err = store.Refresh(t.Context(), fetch, pricingTestCooldown, pricingTestNow.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, refreshed, "inside the cooldown")
	assert.Equal(t, 1, fetches)
	assert.Equal(t, int64(43), hostedSessionCost(t, h))

	refreshed, err = store.Refresh(t.Context(), fetch, pricingTestCooldown, pricingTestNow.Add(pricingTestCooldown+time.Hour))
	require.NoError(t, err)
	assert.True(t, refreshed)
	assert.Equal(t, 2, fetches)
	assert.Equal(t, int64(104), hostedSessionCost(t, h))
	builtInOnly()
}

// TestPricingStoreRefreshSkipsWhileAnotherServerRefreshes checks that two
// servers on one tenant never refresh together: the second returns at once
// without fetching while the first holds the tenant's refresh lock.
func TestPricingStoreRefreshSkipsWhileAnotherServerRefreshes(t *testing.T) {
	t.Parallel()
	f, h, first := pricedHostedFixture(t)
	second := NewPricingStore(f.runtime)

	entered, release := make(chan struct{}), make(chan struct{})
	var fetches atomic.Int32
	done := make(chan error, 1)
	go func() {
		_, err := first.Refresh(t.Context(), func(context.Context) (pricing.Catalog, error) {
			fetches.Add(1)
			close(entered)
			<-release
			return syntheticCatalog("2", "3"), nil
		}, pricingTestCooldown, pricingTestNow)
		done <- err
	}()
	<-entered

	// The second server's cooldown has passed, so only the lock keeps it from
	// refreshing while the first is still writing.
	refreshed, err := second.Refresh(t.Context(), func(context.Context) (pricing.Catalog, error) {
		fetches.Add(1)
		return syntheticCatalog("5", "7"), nil
	}, pricingTestCooldown, pricingTestNow.Add(pricingTestCooldown+time.Hour))
	require.NoError(t, err)
	assert.False(t, refreshed)

	close(release)
	require.NoError(t, <-done)
	assert.Equal(t, int32(1), fetches.Load())
	assert.Equal(t, int64(43), hostedSessionCost(t, h))
}

// TestPricingStoreRefreshNeedsDocumentedGrants checks a runtime role without
// pricing writes: the refresh reports a permission error before fetching,
// and the pricing grants in docs/hosted-raw-sync.md are enough to refresh.
func TestPricingStoreRefreshNeedsDocumentedGrants(t *testing.T) {
	t.Parallel()
	f, h, store := pricedHostedFixture(t)
	table := func(name string) string { return `"` + f.schema + `".` + name }
	role := `"` + f.role + `"`
	_, err := f.admin.ExecContext(t.Context(), `REVOKE INSERT, UPDATE, DELETE ON `+
		table("model_pricing")+`, `+table("model_pricing_bands")+`, `+table("genai_pricing")+`, `+
		table("pricing_meta")+`, `+table("sync_metadata")+` FROM `+role)
	require.NoError(t, err)

	fetches := 0
	fetch := func(context.Context) (pricing.Catalog, error) {
		fetches++
		return syntheticCatalog("2", "3"), nil
	}
	_, err = store.Refresh(t.Context(), fetch, pricingTestCooldown, pricingTestNow)
	require.Error(t, err)
	assert.True(t, IsPermissionDenied(err), "got %v", err)
	assert.Zero(t, fetches)

	for _, grant := range []string{
		`GRANT INSERT, UPDATE, DELETE ON ` + table("model_pricing") + ` TO ` + role,
		`GRANT INSERT, DELETE ON ` + table("model_pricing_bands") + ` TO ` + role,
		`GRANT INSERT, UPDATE ON ` + table("genai_pricing") + `, ` + table("pricing_meta") + `, ` +
			table("sync_metadata") + ` TO ` + role,
	} {
		_, err := f.admin.ExecContext(t.Context(), grant)
		require.NoError(t, err)
	}
	refreshed, err := store.Refresh(t.Context(), fetch, pricingTestCooldown, pricingTestNow)
	require.NoError(t, err)
	assert.True(t, refreshed)
	assert.Equal(t, int64(43), hostedSessionCost(t, h))
}
