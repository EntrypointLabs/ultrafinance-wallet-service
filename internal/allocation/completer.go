// What happens when an allocation's or deallocation's transfer finishes, inside the movement worker's transaction: the
// webhook and audit event first, the ledger posts last, keyed by movement or venue account id so a rerun posts once.
// Solana venues book against the customer's one Solana wallet holding. If the ledger refuses the closing post, Refused
// only emits the failed webhook and staff settle the rest.

package allocation

import (
	"context"
	"fmt"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/outbox"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/provisioning"
)

const (
	TopicAllocationCompleted   = "allocation.completed"
	TopicAllocationFailed      = "allocation.failed"
	TopicDeallocationCompleted = "deallocation.completed"
	TopicDeallocationFailed    = "deallocation.failed"
)

// event is the webhook payload for allocation and deallocation outcomes.
type event struct {
	MovementID  uuid.UUID    `json:"movement_id"`
	CustomerID  uuid.UUID    `json:"customer_id"`
	Amount      model.Amount `json:"amount"`
	Status      string       `json:"status"`
	FailureCode *string      `json:"failure_code,omitempty"`
}

// FundCompleter finishes fund_customer movements.
type FundCompleter struct{}

// ReturnCompleter finishes customer_return movements.
type ReturnCompleter struct{}

// Completers returns the completers the movement worker needs, keyed by movement kind.
func Completers() map[string]movement.Completer {
	return map[string]movement.Completer{
		movement.KindFundCustomer:   FundCompleter{},
		movement.KindCustomerReturn: ReturnCompleter{},
	}
}

// Confirmed posts fund_customer, Hyperliquid's activation fee on a first funding, and emits allocation.completed.
func (FundCompleter) Confirmed(ctx context.Context, tx bun.Tx, m model.Movement) error {
	va, till, venue, err := locations(ctx, tx, m, *m.ToVenueAccountID, *m.FromPlatformWalletID)
	if err != nil {
		return err
	}
	first := va.ActivatedAt == nil
	if first {
		_, err := tx.NewUpdate().Model((*model.VenueAccount)(nil)).Set("activated_at = now()").Set("updated_at = now()").
			Where("app_id = ?", va.AppID).Where("id = ?", va.ID).Where("activated_at is null").Exec(ctx)
		if err != nil {
			return fmt.Errorf("allocation: mark venue account active: %w", err)
		}
	}
	if err := announce(ctx, tx, m, TopicAllocationCompleted); err != nil {
		return err
	}
	if _, err := ledger.Post(ctx, tx, locationMove(ledger.KindFundCustomer, m, venue, till)); err != nil {
		return err
	}
	if !first || va.Venue != venueHyperliquid {
		return nil
	}
	return postActivationFee(ctx, tx, m, va, venue)
}

// Failed gives the customer's allocated balance back to the treasury and emits allocation.failed.
func (FundCompleter) Failed(ctx context.Context, tx bun.Tx, m model.Movement, _ string) error {
	if err := announce(ctx, tx, m, TopicAllocationFailed); err != nil {
		return err
	}
	treasury, balance, err := ownerAccounts(ctx, tx, *m.AppID, *m.CustomerID)
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, transfer(ledger.KindDeallocate, *m.AppID, *m.CustomerID, ledger.Key(ledger.KindDeallocate, releaseRef, m.ID), balance, treasury, m.Amount))
	return err
}

// Confirmed posts customer_return (venue account back to the till) and emits deallocation.completed.
func (ReturnCompleter) Confirmed(ctx context.Context, tx bun.Tx, m model.Movement) error {
	_, till, venue, err := locations(ctx, tx, m, *m.FromVenueAccountID, *m.ToPlatformWalletID)
	if err != nil {
		return err
	}
	if err := announce(ctx, tx, m, TopicDeallocationCompleted); err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, locationMove(ledger.KindCustomerReturn, m, till, venue))
	return err
}

// Failed allocates the amount back to the customer, since the coins never left their account, and emits deallocation.failed.
func (ReturnCompleter) Failed(ctx context.Context, tx bun.Tx, m model.Movement, _ string) error {
	if err := announce(ctx, tx, m, TopicDeallocationFailed); err != nil {
		return err
	}
	treasury, balance, err := ownerAccounts(ctx, tx, *m.AppID, *m.CustomerID)
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, transfer(ledger.KindAllocate, *m.AppID, *m.CustomerID, ledger.Key(ledger.KindAllocate, releaseRef, m.ID), treasury, balance, m.Amount))
	return err
}

// Refused emits allocation.failed for a funding the ledger would not close; staff settle it by hand.
func (FundCompleter) Refused(ctx context.Context, tx bun.Tx, m model.Movement) error {
	return announce(ctx, tx, m, TopicAllocationFailed)
}

// Refused emits deallocation.failed for a return the ledger would not close; staff settle it by hand.
func (ReturnCompleter) Refused(ctx context.Context, tx bun.Tx, m model.Movement) error {
	return announce(ctx, tx, m, TopicDeallocationFailed)
}

// systemActor is the actor recorded for changes the workers make.
var systemActor = audit.Actor{Type: audit.ActorSystem, ID: "movement-worker"}

// announce writes the outcome's webhook to the outbox and its audit event.
func announce(ctx context.Context, tx bun.Tx, m model.Movement, topic string) error {
	payload := eventOf(m)
	if err := outbox.Enqueue(ctx, tx, *m.AppID, topic, m.ID.String(), payload); err != nil {
		return err
	}
	return audit.Record(ctx, tx, audit.App(*m.AppID, systemActor, topic, targetMovement, m.ID.String()).With(nil, payload))
}

// locations reads the venue account and returns it with the ledger accounts of the till and of where its coins sit, the one Solana wallet holding for any Solana venue.
func locations(ctx context.Context, tx bun.Tx, m model.Movement, venueAccountID, tillID uuid.UUID) (model.VenueAccount, model.LedgerAccount, model.LedgerAccount, error) {
	var va model.VenueAccount
	if err := tx.NewSelect().Model(&va).Where("app_id = ?", *m.AppID).Where("id = ?", venueAccountID).For("update").Scan(ctx); err != nil {
		return model.VenueAccount{}, model.LedgerAccount{}, model.LedgerAccount{}, fmt.Errorf("allocation: read venue account: %w", err)
	}
	till, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: unitUSDC, AssetID: &m.AssetID, PlatformWalletID: &tillID})
	if err != nil {
		return model.VenueAccount{}, model.LedgerAccount{}, model.LedgerAccount{}, err
	}
	if provisioning.IsSolanaVenue(va.Venue) {
		venue, err := ledger.SolanaWalletHolding(ctx, tx, *m.AppID, va.CustomerID, m.AssetID)
		return va, till, venue, err
	}
	venue, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountVenueHolding, Unit: unitUSDC, AssetID: &m.AssetID, AppID: m.AppID, VenueAccountID: &venueAccountID})
	return va, till, venue, err
}

// locationMove builds the post for coins changing place, tied to the movement.
func locationMove(kind string, m model.Movement, debit, credit model.LedgerAccount) ledger.PostRequest {
	req := transfer(kind, *m.AppID, *m.CustomerID, ledger.Key(kind, m.ID), debit, credit, m.Amount)
	req.MovementID = &m.ID
	return req
}

// postActivationFee books the activation fee as our expense taken from the new customer account (unconfirmed: if the sender pays, credit the till).
func postActivationFee(ctx context.Context, tx bun.Tx, m model.Movement, va model.VenueAccount, venue model.LedgerAccount) error {
	expense, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountPlatformExpense, Unit: unitUSDC})
	if err != nil {
		return err
	}
	var asset model.Asset
	if err := tx.NewSelect().Model(&asset).Where("id = ?", m.AssetID).Scan(ctx); err != nil {
		return fmt.Errorf("allocation: read asset: %w", err)
	}
	fee := ActivationFee(asset)
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: ledger.KindActivationFee, AppID: m.AppID, IdempotencyKey: ledger.Key(ledger.KindActivationFee, va.ID),
		MovementID: &m.ID,
		Entries: []ledger.Entry{
			{AccountID: expense.ID, Direction: ledger.Debit, Amount: fee},
			{AccountID: venue.ID, Direction: ledger.Credit, Amount: fee},
		},
	})
	return err
}

// eventOf builds the webhook payload of a finished allocation or deallocation.
func eventOf(m model.Movement) event {
	return event{MovementID: m.ID, CustomerID: *m.CustomerID, Amount: m.Amount, Status: m.Status, FailureCode: m.FailureCode}
}

// SampleEvents returns a realistic payload for each webhook this package sends, built the way the real ones are, for console test sends.
func SampleEvents() map[string]any {
	customer := uuid.New()
	done := model.Movement{ID: uuid.New(), CustomerID: &customer, Amount: model.MustAmount("100000000"), Status: movement.StatusCompleted}
	failed := done
	code := "venue_refused"
	failed.ID, failed.Status, failed.FailureCode = uuid.New(), movement.StatusFailed, &code
	return map[string]any{
		TopicAllocationCompleted:   eventOf(done),
		TopicAllocationFailed:      eventOf(failed),
		TopicDeallocationCompleted: eventOf(done),
		TopicDeallocationFailed:    eventOf(failed),
	}
}
