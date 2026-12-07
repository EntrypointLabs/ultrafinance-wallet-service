// The payout worker. Each requested payout is locked on its own and sent one of three ways: from the till on
// the destination's chain when the reserve's spending limit covers it, as a reserve movement for the 2-of-3
// signers when it does not, or to the fiat provider for a bank destination. Bank payouts are marked sending
// before the provider is called with the payout id as its reference, so a crash is finished by the next run;
// a stranded one is re-stamped before the retry, so only one replica calls the provider per wait period, and it
// is retried with the same reference whatever happened to its destination since, because the provider may
// already be paying it. Only a provider's final refusal fails a sent payout. A payout that errors waits out a
// doubling delay in work_backoff, so it never holds up the payouts behind it.

package payout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fiat"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the wallet roles, the movement fields a payout uses, and how long a bank payout may wait for its provider answer.
const (
	roleTill          = "till"
	roleReserve       = "reserve"
	movementPayout    = "business_payout"
	routeSameChain    = "same_chain"
	routeFiat         = "fiat"
	movementQueued    = "queued"
	fiatRetryAfter    = 2 * time.Minute
	defaultBatchLimit = 50
	dispatchWork      = "payout_dispatch:"
	failureRejected   = "provider_rejected"
)

// DispatchOnce sends up to limit requested payouts and retries bank payouts whose provider answer was lost; it returns how many it handled.
func (s *Service) DispatchOnce(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = defaultBatchLimit
	}
	ready, err := readyPayouts(ctx, s.db, limit)
	if err != nil {
		return 0, err
	}
	stranded, err := strandedFiatPayouts(ctx, s.db, store.Now().Add(-fiatRetryAfter), limit)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, p := range append(ready, stranded...) {
		key := dispatchWork + p.ID.String()
		if err := s.dispatch(ctx, p.AppID, p.ID); err != nil {
			failures, waitErr := backoff.Failed(ctx, s.db, key, err)
			s.log.Error("payout dispatch failed", zap.String("payout_id", p.ID.String()), zap.Int("failures", failures), zap.Error(errors.Join(err, waitErr)))
			continue
		}
		if err := backoff.Cleared(ctx, s.db, key); err != nil {
			s.log.Error("payout dispatch backoff not cleared", zap.String("payout_id", p.ID.String()), zap.Error(err))
		}
		done++
	}
	return done, nil
}

// dispatch sends one payout, choosing the route from its destination.
func (s *Service) dispatch(ctx context.Context, appID int, id uuid.UUID) error {
	var proposal *model.Movement
	var bank *model.Payout
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		p, ok, err := lockPayout(ctx, tx, appID, id, statusRequested, statusSending)
		if err != nil || !ok {
			return err
		}
		if p.Status == statusSending {
			claimed, err := claimBank(ctx, tx, p)
			if err != nil || !claimed {
				return err
			}
			bank = &p
			return nil
		}
		dest, err := CheckDestination(ctx, tx, appID, p.PayoutDestinationID)
		if errors.Is(err, ErrDestinationUnusable) {
			return s.fail(ctx, tx, p, "destination_not_usable", statusFailed, TopicFailed)
		}
		if err != nil {
			return err
		}
		if dest.Kind == kindBank {
			claimed, err := claimBank(ctx, tx, p)
			if err != nil || !claimed {
				return err
			}
			bank = &p
			return nil
		}
		mv, toReserve, err := s.usdcMovement(ctx, tx, p, dest)
		if err != nil {
			return err
		}
		to := statusSending
		if toReserve {
			to, proposal = statusHeld, &mv
		}
		if _, err := setPayoutStatus(ctx, tx, p, to, statusRequested); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.App(appID, systemActor, "payout."+to, targetPayout, p.ID.String()).With(nil, map[string]any{"movement_id": mv.ID}))
	})
	if err != nil {
		return err
	}
	if proposal != nil {
		return s.reserve.Propose(ctx, *proposal)
	}
	if bank != nil {
		return s.sendBank(ctx, *bank)
	}
	return nil
}

// claimBank makes this replica the one that calls the provider: a requested payout moves to sending, and a stranded
// sending payout is re-stamped only if its wait is over, so no other replica calls the provider for it meanwhile.
func claimBank(ctx context.Context, tx bun.IDB, p model.Payout) (bool, error) {
	if p.Status == statusRequested {
		return setPayoutStatus(ctx, tx, p, statusSending, statusRequested)
	}
	return restampStranded(ctx, tx, p, store.Now().Add(-fiatRetryAfter))
}

// usdcMovement queues the payout's movement from the till when its spending limit covers it, otherwise from the reserve.
func (s *Service) usdcMovement(ctx context.Context, tx bun.IDB, p model.Payout, dest model.PayoutDestination) (model.Movement, bool, error) {
	chain := *dest.ChainID
	from, toReserve, err := s.payingWallet(ctx, tx, p, chain)
	if err != nil {
		return model.Movement{}, false, err
	}
	mv := model.Movement{
		AppID: &p.AppID, Kind: movementPayout, AssetID: p.AssetID, Amount: p.Amount, Route: routeSameChain,
		FromPlatformWalletID: &from, ToPayoutDestinationID: &dest.ID, PayoutID: &p.ID,
		Status: movementQueued, IdempotencyKey: "payout:" + p.ID.String(),
	}
	return mv, toReserve, insertMovement(ctx, tx, &mv)
}

// payingWallet picks the till when the reserve's spending limit still covers the amount, else the reserve; toReserve says which.
func (s *Service) payingWallet(ctx context.Context, tx bun.IDB, p model.Payout, chain string) (uuid.UUID, bool, error) {
	till, ok, err := activeWallet(ctx, tx, roleTill, chain)
	if err != nil {
		return uuid.Nil, false, err
	}
	if ok {
		limit, found, err := activeLimit(ctx, tx, till.ID, p.AssetID)
		if err != nil {
			return uuid.Nil, false, err
		}
		if found {
			remaining := limit.Amount
			if s.allowance != nil {
				if remaining, err = s.allowance.Remaining(ctx, limit); err != nil {
					return uuid.Nil, false, err
				}
			}
			if p.Amount.Cmp(remaining) <= 0 {
				return till.ID, false, nil
			}
		}
	}
	reserve, ok, err := activeWallet(ctx, tx, roleReserve, chain)
	if err != nil {
		return uuid.Nil, false, err
	}
	if !ok {
		return uuid.Nil, false, fmt.Errorf("payout: no active reserve on %s", chain)
	}
	return reserve.ID, true, nil
}

// sendBank asks the fiat provider to pay the bank destination and records the outgoing fiat transfer.
func (s *Service) sendBank(ctx context.Context, p model.Payout) error {
	dest, err := getDestination(ctx, s.db, p.AppID, p.PayoutDestinationID)
	if err != nil {
		return err
	}
	provider, ok := s.providers[*dest.Provider]
	if !ok {
		return fmt.Errorf("payout: no fiat provider %q", *dest.Provider)
	}
	req := fiat.PayoutRequest{
		Reference: p.ID.String(), AppID: p.AppID, AccountRef: *dest.ProviderAccountRef, AssetID: p.AssetID, USDCAmount: p.Amount,
	}
	call, err := providercall.Begin(ctx, s.db, providercall.Intent{
		AppID: &p.AppID, Provider: providercall.ProviderFiat, Operation: "create_payout:" + *dest.Provider,
		IdempotencyKey: "payout:" + p.ID.String(), Request: req, TargetType: targetPayout, TargetID: &p.ID,
	})
	if err != nil {
		return err
	}
	res, err := provider.CreatePayout(ctx, req)
	if rejected, ok := fiat.AsRejected(err); ok {
		return s.rejectBank(ctx, p, call, rejected)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("payout: provider %s: %w", *dest.Provider, err), providercall.MarkUnknown(ctx, s.db, call, err))
	}
	if err := providercall.MarkSucceeded(ctx, s.db, call, res.ProviderRef); err != nil {
		return err
	}
	return store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		cur, ok, err := lockPayout(ctx, tx, p.AppID, p.ID, statusSending)
		if err != nil || !ok || cur.FiatTransferID != nil {
			return err
		}
		ft, err := fiat.RecordPayout(ctx, tx, fiat.Outgoing{
			AppID: p.AppID, Provider: *dest.Provider, DestinationID: dest.ID, AssetID: p.AssetID, USDCAmount: p.Amount, Result: res,
		})
		if err != nil {
			return err
		}
		cur.FiatTransferID = &ft.ID
		if _, err := setPayoutStatus(ctx, tx, cur, statusSending, statusSending); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.App(p.AppID, systemActor, "payout.sent_to_provider", targetPayout, p.ID.String()).With(nil, map[string]any{"fiat_transfer_id": ft.ID}))
	})
}

// rejectBank fails a bank payout the provider refused for good, releases its hold and closes the provider call in one transaction.
func (s *Service) rejectBank(ctx context.Context, p model.Payout, call model.ProviderCall, rejected *fiat.RejectedError) error {
	return store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		if err := providercall.MarkFailed(ctx, tx, call, rejected); err != nil {
			return err
		}
		cur, ok, err := lockPayout(ctx, tx, p.AppID, p.ID, statusSending)
		if err != nil || !ok || cur.FiatTransferID != nil {
			return err
		}
		code := failureRejected
		if rejected.Code != "" {
			code = rejected.Code
		}
		return s.fail(ctx, tx, cur, code, statusFailed, TopicFailed)
	})
}
