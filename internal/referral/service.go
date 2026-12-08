// Package referral is what the business and staff can do with rewards: list and read them, cancel one still in its
// hold, and mark one released to the business as paid. Both writes check the status under a row lock and answer a
// repeat with the reward as it is, so retries change nothing.
package referral

import (
	"context"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// Service serves the reward routes.
type Service struct {
	db *bun.DB
}

// NewService returns a Service working on db.
func NewService(db *bun.DB) *Service {
	return &Service{db: db}
}

// Filter narrows a reward list to one recipient, one link or one status; empty fields match everything.
type Filter struct {
	CustomerID uuid.UUID
	ReferralID uuid.UUID
	Status     string
}

// List returns one page of a business's rewards, oldest first, fetching one extra row to tell whether more follow.
func (s *Service) List(ctx context.Context, appID int, f Filter, page store.Page) ([]Reward, error) {
	var rows []Reward
	q := s.db.NewSelect().Model(&rows).Where("w.app_id = ?", appID).Where("w.id > ?", page.After)
	if f.CustomerID != uuid.Nil {
		q = q.Where("w.recipient_customer_id = ?", f.CustomerID)
	}
	if f.ReferralID != uuid.Nil {
		q = q.Where("w.referral_id = ?", f.ReferralID)
	}
	if f.Status != "" {
		q = q.Where("w.status = ?", f.Status)
	}
	if err := q.Order("w.id").Limit(int64(page.Limit + 1)).Scan(ctx); err != nil {
		return nil, fmt.Errorf("referral: list rewards: %w", err)
	}
	return rows, nil
}

// Get returns one reward of the business.
func (s *Service) Get(ctx context.Context, appID int, id uuid.UUID) (Reward, error) {
	var w Reward
	err := s.db.NewSelect().Model(&w).Where("w.app_id = ?", appID).Where("w.id = ?", id).Scan(ctx)
	return w, store.Wrap(err)
}

// Cancel cancels a reward still in its holding period; cancelling one already cancelled returns it unchanged.
func (s *Service) Cancel(ctx context.Context, appID int, id uuid.UUID, actor audit.Actor) (Reward, error) {
	w, changed, err := cancelReward(ctx, s.db, cancelRequest{id: id, appID: appID, reason: reasonBusiness, actor: actor, from: []string{StatusPending}})
	switch {
	case err != nil:
		return Reward{}, err
	case changed, w.Status == StatusCancelled:
		return w, nil
	}
	return Reward{}, httperror.Conflict("this reward is " + w.Status + " and can no longer be cancelled").Wrap(ErrNotCancellable)
}

// MarkPaid records that the business paid a reward released to it, with its own reference; a repeat returns it unchanged.
func (s *Service) MarkPaid(ctx context.Context, appID int, id uuid.UUID, ref string, actor audit.Actor) (Reward, error) {
	var w Reward
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		if err := tx.NewSelect().Model(&w).Where("w.app_id = ?", appID).Where("w.id = ?", id).For("UPDATE").Scan(ctx); err != nil {
			return store.Wrap(err)
		}
		if w.Status == StatusPaid && w.MovementID == nil {
			return nil
		}
		if w.Status != StatusReleased {
			return httperror.Conflict("this reward is " + w.Status + "; only a reward released to the business can be marked paid").Wrap(ErrNotReleased)
		}
		before := w
		now := time.Now()
		w.Status, w.PaidAt = StatusPaid, &now
		if ref != "" {
			w.PaidRef = &ref
		}
		_, err := tx.NewUpdate().Model(&w).Column("status", "paid_at", "paid_ref").Set("updated_at = now()").WherePK().Exec(ctx)
		if err != nil {
			return store.Wrap(err)
		}
		return announce(ctx, tx, w, TopicPaid, ActionMarkedPaid, actor, &before)
	})
	if err != nil {
		return Reward{}, err
	}
	return w, nil
}
