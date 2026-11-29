//go:build pgtest

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/pricingrefresh"
)

// TestPricingStoreRefreshesHostedPricing runs the local archive's pricing
// refresh against a hosted tenant: fetched rates price the next read, a
// refresh inside the cooldown does not fetch, and a later refresh replaces
// rates that changed.
func TestPricingStoreRefreshesHostedPricing(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	m, _ := f.accept(t, "device-a", "priced", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("priced transcript")))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	var store pricingrefresh.Store = NewPricingStore(h.DB())

	input, output := "2", "3"
	fetches := 0
	fetch := func(context.Context) (pricing.Catalog, error) {
		fetches++
		return pricing.Catalog{LiteLLM: []pricing.ModelPricing{{
			ModelPattern:  "synthetic-model",
			InputPerMTok:  money.MustParseDollars(input),
			OutputPerMTok: money.MustParseDollars(output),
		}}}, nil
	}
	cost := func() int64 {
		t.Helper()
		usage, err := h.GetSessionUsage(t.Context(), "codex:portable", true)
		require.NoError(t, err)
		require.NotNil(t, usage)
		require.True(t, usage.HasCost)
		return usage.Cost.Microdollars
	}
	const cooldown = 24 * time.Hour
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	refreshed, err := pricingrefresh.RefreshIfStale(t.Context(), store, fetch, cooldown, now)
	require.NoError(t, err)
	assert.True(t, refreshed)
	assert.Equal(t, int64(43), cost())

	input, output = "5", "7"
	refreshed, err = pricingrefresh.RefreshIfStale(t.Context(), store, fetch, cooldown, now.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, refreshed, "inside the cooldown")
	assert.Equal(t, 1, fetches)
	assert.Equal(t, int64(43), cost())

	refreshed, err = pricingrefresh.RefreshIfStale(t.Context(), store, fetch, cooldown, now.Add(cooldown+time.Hour))
	require.NoError(t, err)
	assert.True(t, refreshed)
	assert.Equal(t, 2, fetches)
	assert.Equal(t, int64(104), cost())
}
