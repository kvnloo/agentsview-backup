package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/pricingrefresh"
)

// PricingStore keeps a hosted tenant's pricing tables current without a local
// archive: pricingrefresh.RefreshIfStale fetches the catalogs and writes them
// here, as it does to the local archive. Writes take the lock a push's pricing
// sync takes, so a refresh and a push never interleave.
type PricingStore struct {
	pg *sql.DB
}

// NewPricingStore returns a PricingStore over a tenant-scoped connection.
func NewPricingStore(pg *sql.DB) *PricingStore {
	return &PricingStore{pg: pg}
}

// pricingRefreshLockKey names the tenant's refresh lock: the connection's
// schema and tenant, so tenants sharing a database never contend.
const pricingRefreshLockKey = `hashtextextended('agentsview.pricing_refresh:' ||
	current_schema() || ':' || coalesce(current_setting('agentsview.tenant_id', true), ''), 0)`

// Refresh seeds the built-in rates and refreshes from the online catalogs
// when the last attempt is older than cooldown, as a local archive does.
// Seeding first keeps a price for models the online catalogs omit. One
// server refreshes a tenant at a time: while another holds the tenant's
// lock, Refresh returns false without fetching.
func (s *PricingStore) Refresh(
	ctx context.Context,
	fetch func(context.Context) (pricing.Catalog, error),
	cooldown time.Duration, now time.Time,
) (bool, error) {
	conn, err := s.pg.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("opening pg pricing refresh connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var locked bool
	if err := conn.QueryRowContext(ctx,
		`SELECT pg_try_advisory_lock(`+pricingRefreshLockKey+`)`,
	).Scan(&locked); err != nil {
		return false, fmt.Errorf("taking pg pricing refresh lock: %w", err)
	}
	if !locked {
		return false, nil
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx),
			`SELECT pg_advisory_unlock(`+pricingRefreshLockKey+`)`)
	}()
	if err := pricingrefresh.SeedFallbackContext(ctx, s); err != nil {
		return false, err
	}
	return pricingrefresh.RefreshIfStale(ctx, s, fetch, cooldown, now)
}

// IsPermissionDenied reports whether err is PostgreSQL's insufficient
// privilege error, as a runtime role without pricing grants gets.
func IsPermissionDenied(err error) bool {
	return isInsufficientPrivilege(err)
}

func (s *PricingStore) GetPricingMetaContext(ctx context.Context, key string) (string, error) {
	return readPGPricingMeta(ctx, s.pg, key)
}

func (s *PricingStore) SetPricingMetaContext(ctx context.Context, key, value string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		return upsertPGPricingMeta(ctx, tx, key, value)
	})
}

func (s *PricingStore) ListModelPricing(ctx context.Context) ([]db.ModelPricing, error) {
	return listPGModelPricing(ctx, s.pg)
}

// ReconcileModelPricingContext deletes removePatterns, writes the rows that
// changed, and writes meta in one transaction, like the local archive.
func (s *PricingStore) ReconcileModelPricingContext(
	ctx context.Context, prices []db.ModelPricing,
	removePatterns []string, meta db.PricingMeta,
) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		existing, err := listPGModelPricing(ctx, tx)
		if err != nil {
			return fmt.Errorf("listing pg model pricing: %w", err)
		}
		changed := db.ChangedModelPricing(existing, prices, removePatterns)
		if err := reconcileModelPricing(ctx, tx, changed, removePatterns); err != nil {
			return fmt.Errorf("reconciling pg model pricing: %w", err)
		}
		if meta.Key == "" {
			return nil
		}
		return upsertPGPricingMeta(ctx, tx, meta.Key, meta.Value)
	})
}

func (s *PricingStore) DeleteModelPricingContext(ctx context.Context, patterns []string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		return deletePGModelPricing(ctx, tx, patterns)
	})
}

// InsertMissingGenAIPricing writes the embedded GenAI document when none is
// stored, or replaces an older embedded one, never a fetched one.
func (s *PricingStore) InsertMissingGenAIPricing(
	ctx context.Context, document db.GenAIPricingDocument,
) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		existing, err := loadPGGenAIPricingState(ctx, tx)
		if err != nil {
			return err
		}
		if existing != nil && (existing.Source != db.GenAIPricingSourceEmbedded ||
			document.Source != db.GenAIPricingSourceEmbedded ||
			existing.Matches(&document)) {
			return nil
		}
		return upsertGenAIPricingNow(ctx, tx, document)
	})
}

// UpsertGenAIPricing replaces the GenAI document when its content changed,
// stamping it with the time of the change as the local archive does.
func (s *PricingStore) UpsertGenAIPricing(
	ctx context.Context, document db.GenAIPricingDocument,
) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		existing, err := loadPGGenAIPricingState(ctx, tx)
		if err != nil {
			return err
		}
		if existing.Matches(&document) {
			return nil
		}
		return upsertGenAIPricingNow(ctx, tx, document)
	})
}

func upsertGenAIPricingNow(ctx context.Context, tx *sql.Tx, document db.GenAIPricingDocument) error {
	if document.UpdatedAt == "" {
		document.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return upsertPGGenAIPricing(ctx, tx, document)
}

func (s *PricingStore) write(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning pg pricing write: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSyncMetadataRow(ctx, tx, pricingSyncLockKey); err != nil {
		return fmt.Errorf("locking pg model pricing: %w", err)
	}
	if err := work(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing pg pricing write: %w", err)
	}
	return nil
}
