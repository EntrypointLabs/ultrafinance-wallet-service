// Applies provider events to fiat_transfer rows and posts the ledger entries fiat money needs. Status moves are
// guarded on the current status so a repeated event changes nothing, and ledger keys come from the transfer
// id. Crediting locks the transfer row, so a return and a credit from different replicas never cross. The
// ledger post is always the last statement of its transaction.

package fiat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/outbox"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the transfer directions and statuses, the outbox topic and the audit target this package uses.
const (
	directionIn          = "in"
	directionOut         = "out"
	statusPending        = "pending"
	statusProcessing     = "processing"
	statusCompleted      = "completed"
	statusFailed         = "failed"
	statusReturned       = "returned"
	unitUSDC             = "USDC"
	TopicDepositCredited = "deposit.credited"
	targetFiatTransfer   = "fiat_transfer"
)

var ErrUnknownEvent = errors.New("fiat: unknown event kind")

var ErrNotCompleted = errors.New("fiat: transfer is not a completed deposit")

// PayoutSettler completes or fails the payout behind an outgoing transfer, inside the caller's transaction.
type PayoutSettler interface {
	SettleFiat(ctx context.Context, tx bun.IDB, ft model.FiatTransfer, ok bool, code string) error
}

// Outgoing describes the transfer recorded when a provider accepted a payout.
type Outgoing struct {
	AppID         int
	Provider      string
	DestinationID uuid.UUID
	AssetID       int
	USDCAmount    model.Amount
	Result        PayoutResult
}

// Service applies provider events.
type Service struct {
	db       *bun.DB
	payouts  PayoutSettler
	provider map[string]Provider
}

// NewService returns the fiat rules for the given providers.
func NewService(db *bun.DB, payouts PayoutSettler, providers ...Provider) *Service {
	byName := make(map[string]Provider, len(providers))
	for _, p := range providers {
		byName[p.Name()] = p
	}
	return &Service{db: db, payouts: payouts, provider: byName}
}

// Providers returns the configured providers by name.
func (s *Service) Providers() map[string]Provider {
	return s.provider
}

// systemActor is the audit actor for provider events.
var systemActor = audit.Actor{Type: audit.ActorSystem, ID: "fiat-provider"}

// RecordPayout stores the outgoing transfer for a payout the provider accepted, or returns the one already stored.
func RecordPayout(ctx context.Context, tx bun.IDB, o Outgoing) (model.FiatTransfer, error) {
	row := model.FiatTransfer{
		AppID: o.AppID, Direction: directionOut, Provider: o.Provider, ProviderRef: o.Result.ProviderRef,
		Currency: o.Result.Currency, FiatAmountMinor: o.Result.FiatAmountMinor, AssetID: &o.AssetID,
		USDCAmount: &o.USDCAmount, Rate: o.Result.Rate, PayoutDestinationID: &o.DestinationID, Status: statusProcessing,
	}
	if err := insertTransfer(ctx, tx, &row); err != nil {
		return row, err
	}
	return row, audit.Record(ctx, tx, audit.App(o.AppID, systemActor, "fiat_transfer.create", targetFiatTransfer, row.ID.String()).With(nil, row))
}

// Apply records one provider event; running it twice leaves the same result.
func (s *Service) Apply(ctx context.Context, provider string, ev Event) error {
	return store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		fresh, err := firstDelivery(ctx, tx, provider, ev)
		if err != nil || !fresh {
			return err
		}
		switch ev.Kind {
		case EventDepositCompleted, EventDepositFailed:
			return s.deposit(ctx, tx, provider, ev)
		case EventDepositReturned:
			return s.returned(ctx, tx, provider, ev)
		case EventPayoutCompleted, EventPayoutFailed:
			return s.payout(ctx, tx, provider, ev)
		}
		return fmt.Errorf("%w: %s", ErrUnknownEvent, ev.Kind)
	})
}

// deposit records an incoming transfer and moves it to completed or failed.
func (s *Service) deposit(ctx context.Context, tx bun.IDB, provider string, ev Event) error {
	row := model.FiatTransfer{
		AppID: ev.AppID, Direction: directionIn, Provider: provider, ProviderRef: ev.ProviderRef,
		Currency: ev.Currency, FiatAmountMinor: ev.FiatAmountMinor,
	}
	if err := insertTransfer(ctx, tx, &row); err != nil {
		return err
	}
	if row.Direction != directionIn {
		return fmt.Errorf("fiat: %s %s is not a deposit", provider, ev.ProviderRef)
	}
	if ev.Kind == EventDepositFailed {
		_, err := moveTransfer(ctx, tx, row, statusFailed, ev, statusPending, statusProcessing)
		return err
	}
	if ev.AssetID == nil || ev.USDCAmount == nil || ev.USDCAmount.Sign() <= 0 {
		return fmt.Errorf("fiat: completed deposit %s carries no USDC amount", ev.ProviderRef)
	}
	_, err := moveTransfer(ctx, tx, row, statusCompleted, ev, statusPending, statusProcessing)
	return err
}

// returned handles a deposit the bank sent back: it is marked returned and, if it was already credited, taken back with fiat_return.
func (s *Service) returned(ctx context.Context, tx bun.IDB, provider string, ev Event) error {
	row, err := transferByRef(ctx, tx, provider, ev.ProviderRef)
	if err != nil {
		return err
	}
	moved, err := moveTransfer(ctx, tx, row, statusReturned, ev, statusPending, statusProcessing, statusCompleted)
	if err != nil || !moved {
		return err
	}
	credit, err := depositPosting(ctx, tx, row.ID)
	if err != nil || credit == nil {
		return err
	}
	return takeBack(ctx, tx, row, credit)
}

// payout applies the provider's outcome for an outgoing transfer and settles its payout.
func (s *Service) payout(ctx context.Context, tx bun.IDB, provider string, ev Event) error {
	row, err := transferByRef(ctx, tx, provider, ev.ProviderRef)
	if err != nil {
		return err
	}
	ok := ev.Kind == EventPayoutCompleted
	to := statusFailed
	if ok {
		to = statusCompleted
	}
	moved, err := moveTransfer(ctx, tx, row, to, ev, statusPending, statusProcessing)
	if err != nil || !moved {
		return err
	}
	code := ev.FailureCode
	if code == "" {
		code = "provider_failed"
	}
	return s.payouts.SettleFiat(ctx, tx, row, ok, code)
}

// CreditDeposit credits the treasury once for a completed fiat deposit whose USDC landed in the given reserve wallet; the chain
// reader calls it. The transfer row stays locked until commit, so a return or a second replica waits and then sees the credit.
func CreditDeposit(ctx context.Context, tx bun.IDB, appID int, fiatTransferID, reserveWalletID uuid.UUID) error {
	var ft model.FiatTransfer
	err := tx.NewSelect().Model(&ft).Where("app_id = ?", appID).Where("id = ?", fiatTransferID).For("update").Scan(ctx)
	if err != nil {
		return store.Wrap(err)
	}
	if ft.Direction != directionIn || ft.Status != statusCompleted || ft.AssetID == nil || ft.USDCAmount == nil {
		return ErrNotCompleted
	}
	if credited, err := depositPosting(ctx, tx, ft.ID); err != nil || credited != nil {
		return err
	}
	wallet, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: unitUSDC, AssetID: ft.AssetID, PlatformWalletID: &reserveWalletID})
	if err != nil {
		return err
	}
	treasury, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: unitUSDC, AppID: &appID})
	if err != nil {
		return err
	}
	key := ledger.Key(ledger.KindFiatDeposit, ft.ID)
	view := map[string]any{"fiat_transfer_id": ft.ID, "amount": ft.USDCAmount, "asset_id": ft.AssetID}
	if err := audit.Record(ctx, tx, audit.App(appID, systemActor, "deposit.credited", targetFiatTransfer, ft.ID.String()).With(nil, view)); err != nil {
		return err
	}
	if err := outbox.Enqueue(ctx, tx, appID, TopicDepositCredited, key, view); err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: ledger.KindFiatDeposit, AppID: &appID, FiatTransferID: &ft.ID, IdempotencyKey: key, ActorType: ledger.ActorSystem,
		Entries: []ledger.Entry{
			{AccountID: wallet.ID, Direction: ledger.Debit, Amount: *ft.USDCAmount},
			{AccountID: treasury.ID, Direction: ledger.Credit, Amount: *ft.USDCAmount},
		},
	})
	return err
}

// takeBack posts fiat_return: the returned amount leaves the wallet the deposit was credited against, charged to the treasury as far as it goes and the rest owed by the business.
func takeBack(ctx context.Context, tx bun.IDB, ft model.FiatTransfer, credit *model.LedgerEntry) error {
	amount := *ft.USDCAmount
	treasury, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: unitUSDC, AppID: &ft.AppID})
	if err != nil {
		return err
	}
	balance, err := ledger.Balance(ctx, tx, treasury.ID)
	if err != nil {
		return err
	}
	fromTreasury := amount
	if balance.Cmp(amount) < 0 {
		fromTreasury = balance
	}
	entries := []ledger.Entry{{AccountID: credit.LedgerAccountID, Direction: ledger.Credit, Amount: amount}}
	if fromTreasury.Sign() > 0 {
		entries = append(entries, ledger.Entry{AccountID: treasury.ID, Direction: ledger.Debit, Amount: fromTreasury})
	}
	if rest := amount.Sub(fromTreasury); rest.Sign() > 0 {
		owed, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountBusinessReceivable, Unit: unitUSDC, AppID: &ft.AppID})
		if err != nil {
			return err
		}
		entries = append(entries, ledger.Entry{AccountID: owed.ID, Direction: ledger.Debit, Amount: rest})
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: ledger.KindFiatReturn, AppID: &ft.AppID, FiatTransferID: &ft.ID,
		IdempotencyKey: ledger.Key(ledger.KindFiatReturn, ft.ID), ActorType: ledger.ActorSystem, Entries: entries,
	})
	return err
}

// insertTransfer writes a transfer once per provider reference and reads back the stored row.
func insertTransfer(ctx context.Context, tx bun.IDB, row *model.FiatTransfer) error {
	_, err := tx.NewInsert().Model(row).ExcludeColumn("id", "created_at", "updated_at").
		On("conflict (provider, provider_ref) do nothing").Exec(ctx)
	if err != nil {
		return store.Wrap(err)
	}
	stored, err := transferByRef(ctx, tx, row.Provider, row.ProviderRef)
	if err != nil {
		return err
	}
	if stored.AppID != row.AppID {
		return fmt.Errorf("fiat: %s %s belongs to another app", row.Provider, row.ProviderRef)
	}
	*row = stored
	return nil
}

// transferByRef returns the transfer with the provider's own reference.
func transferByRef(ctx context.Context, tx bun.IDB, provider, ref string) (model.FiatTransfer, error) {
	var row model.FiatTransfer
	err := tx.NewSelect().Model(&row).Where("provider = ?", provider).Where("provider_ref = ?", ref).Scan(ctx)
	return row, store.Wrap(err)
}

// moveTransfer moves a transfer from one of the given statuses, saving the event's amounts on completion, and audits it; moved is false when it had already moved.
func moveTransfer(ctx context.Context, tx bun.IDB, row model.FiatTransfer, to string, ev Event, from ...string) (bool, error) {
	q := tx.NewUpdate().Model((*model.FiatTransfer)(nil)).Set("status = ?", to).Set("updated_at = now()").
		Where("app_id = ?", row.AppID).Where("id = ?", row.ID).Where("status in (?)", bun.In(from))
	if to == statusCompleted {
		q = q.Set("completed_at = now()")
		if ev.USDCAmount != nil {
			q = q.Set("usdc_amount = ?", *ev.USDCAmount).Set("asset_id = ?", *ev.AssetID).Set("rate = ?", ev.Rate)
		}
	}
	if ev.FailureCode != "" {
		q = q.Set("failure_code = ?", ev.FailureCode)
	}
	res, err := q.Exec(ctx)
	if err != nil {
		return false, store.Wrap(err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	return true, audit.Record(ctx, tx, audit.App(row.AppID, systemActor, "fiat_transfer."+to, targetFiatTransfer, row.ID.String()).
		Because(ev.ID).With(map[string]string{"status": row.Status}, map[string]string{"status": to}))
}

// depositPosting returns the wallet entry of the fiat_deposit posted for a transfer, or nil when it was never credited.
func depositPosting(ctx context.Context, tx bun.IDB, fiatTransferID uuid.UUID) (*model.LedgerEntry, error) {
	var e model.LedgerEntry
	err := tx.NewSelect().Model(&e).
		Join("join ledger_transaction as t on t.id = ledger_entry.ledger_transaction_id").
		Where("t.fiat_transfer_id = ?", fiatTransferID).Where("t.kind = ?", ledger.KindFiatDeposit).
		Where("ledger_entry.direction = ?", ledger.Debit).Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &e, store.Wrap(err)
}

// firstDelivery records the provider's event id in inbound_event and reports whether this is its first delivery.
func firstDelivery(ctx context.Context, tx bun.IDB, provider string, ev Event) (bool, error) {
	if ev.ID == "" {
		return true, nil
	}
	row := model.InboundEvent{Provider: providercall.ProviderFiat, EventID: provider + ":" + ev.ID}
	if ev.AppID != 0 {
		row.AppID = &ev.AppID
	}
	res, err := tx.NewInsert().Model(&row).On("conflict (provider, event_id) do nothing").Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("fiat: record event %s: %w", ev.ID, err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
