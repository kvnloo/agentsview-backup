package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"go.kenn.io/agentsview/internal/db"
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
		if document.UpdatedAt == "" {
			document.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		}
		return upsertPGGenAIPricing(ctx, tx, document)
	})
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
