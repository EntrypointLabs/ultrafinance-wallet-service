// Package deposit credits USDC that lands at a business deposit address and records everything else as unattributed,
// inside the chain reader's confirming transaction. A transfer is handled once: the first caller moves it off pending
// and other replicas find nothing left to do. The ledger post is always last, after the attribution update, the outbox
// message and the sweep request.
package deposit

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-kit/outbox"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These are the webhook topics this package queues for a business.
const (
	TopicCredited     = "deposit.credited"
	TopicUnattributed = "deposit.unattributed"
)

// usdc is the unit a business treasury is kept in.
const usdc = "USDC"

var ErrNoSweeper = errors.New("deposit: no sweeper configured")

// SweepRequest asks for the coins of one credited deposit to be moved from the deposit address to the reserve.
type SweepRequest struct {
	AppID             int
	DepositAddressID  uuid.UUID
	ChainID           string
	AssetID           int
	Amount            model.Amount
	OnchainTransferID uuid.UUID
}

// Sweeper creates the deposit_sweep movement for a credited deposit, inside the caller's transaction, once per on-chain transfer.
type Sweeper interface {
	RequestSweep(ctx context.Context, tx bun.Tx, req SweepRequest) error
}

// Event is the webhook body sent for a credited or unattributed deposit.
type Event struct {
	OnchainTransferID uuid.UUID    `json:"onchain_transfer_id"`
	ChainID           string       `json:"chain_id"`
	TxHash            string       `json:"tx_hash"`
	FromAddress       string       `json:"from_address"`
	ToAddress         string       `json:"to_address"`
	TokenAddress      *string      `json:"token_address,omitempty"`
	Unit              *string      `json:"unit,omitempty"`
	Amount            model.Amount `json:"amount"`
}

// Processor handles confirmed transfers no movement leg explains.
type Processor struct {
	sweeper Sweeper
	log     *zap.Logger
}

// NewProcessor returns a Processor that hands credited deposits to sweeper.
func NewProcessor(sweeper Sweeper, log *zap.Logger) *Processor {
	return &Processor{sweeper: sweeper, log: log}
}

// target is the wallet of ours a transfer touched: its ledger account identity and its address.
type target struct {
	key     ledger.AccountKey
	address string
}

// OnConfirmed credits a USDC deposit, or records the transfer as unattributed, inside the confirming transaction.
func (p *Processor) OnConfirmed(ctx context.Context, tx bun.Tx, t model.OnchainTransfer) error {
	var asset *model.Asset
	if t.AssetID != nil {
		a, err := loadAsset(ctx, tx, *t.AssetID)
		if err != nil {
			return err
		}
		asset = &a
	}
	wallet, err := walletOf(ctx, tx, t, asset)
	if err != nil {
		return err
	}
	incoming := strings.EqualFold(wallet.address, t.ToAddress)
	switch {
	case incoming && t.DepositAddressID != nil && isUSDC(asset):
		return p.credit(ctx, tx, t, wallet, asset)
	case incoming:
		return p.unattributed(ctx, tx, t, wallet, asset)
	default:
		p.log.Error("transfer left one of our wallets without a movement",
			zap.String("transfer", t.ID.String()), zap.String("chain", t.ChainID), zap.String("tx", t.TxHash))
		_, err := claimAttribution(ctx, tx, t.ID, "unattributed")
		return err
	}
}

// credit marks a USDC deposit matched, tells the business, asks for the sweep and posts business_deposit.
func (p *Processor) credit(ctx context.Context, tx bun.Tx, t model.OnchainTransfer, wallet target, asset *model.Asset) error {
	if p.sweeper == nil {
		return ErrNoSweeper
	}
	appID := *t.AppID
	if claimed, err := claimAttribution(ctx, tx, t.ID, "matched"); err != nil || !claimed {
		return err
	}
	if err := outbox.Enqueue(ctx, tx, appID, TopicCredited, t.ID.String(), event(t, asset)); err != nil {
		return err
	}
	if err := p.sweeper.RequestSweep(ctx, tx, SweepRequest{
		AppID: appID, DepositAddressID: *t.DepositAddressID, ChainID: t.ChainID,
		AssetID: asset.ID, Amount: t.Amount, OnchainTransferID: t.ID,
	}); err != nil {
		return fmt.Errorf("deposit: request sweep: %w", err)
	}
	holding, err := ledger.EnsureAccount(ctx, tx, wallet.key)
	if err != nil {
		return err
	}
	treasury, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: usdc, AppID: &appID})
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind:              ledger.KindBusinessDeposit,
		AppID:             &appID,
		IdempotencyKey:    ledger.Key(ledger.KindBusinessDeposit, t.ID),
		OnchainTransferID: &t.ID,
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: t.Amount},
			{AccountID: treasury.ID, Direction: ledger.Credit, Amount: t.Amount},
		},
	})
	return err
}

// unattributed marks an arrival nobody asked for, tells the business if it is theirs, and posts unattributed_receipt for a known asset.
func (p *Processor) unattributed(ctx context.Context, tx bun.Tx, t model.OnchainTransfer, wallet target, asset *model.Asset) error {
	if claimed, err := claimAttribution(ctx, tx, t.ID, "unattributed"); err != nil || !claimed {
		return err
	}
	if t.AppID != nil {
		if err := outbox.Enqueue(ctx, tx, *t.AppID, TopicUnattributed, t.ID.String(), event(t, asset)); err != nil {
			return err
		}
	}
	if asset == nil {
		return nil
	}
	holding, err := ledger.EnsureAccount(ctx, tx, wallet.key)
	if err != nil {
		return err
	}
	unclaimed, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountUnattributed, Unit: asset.Unit, AppID: t.AppID})
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind:              ledger.KindUnattributedReceipt,
		AppID:             t.AppID,
		IdempotencyKey:    ledger.Key(ledger.KindUnattributedReceipt, t.ID),
		OnchainTransferID: &t.ID,
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: t.Amount},
			{AccountID: unclaimed.ID, Direction: ledger.Credit, Amount: t.Amount},
		},
	})
	return err
}

// walletOf finds the wallet of ours the transfer touched and the identity of its holding account for the asset.
func walletOf(ctx context.Context, db bun.IDB, t model.OnchainTransfer, asset *model.Asset) (target, error) {
	key := ledger.AccountKey{Kind: ledger.AccountWalletHolding}
	if asset != nil {
		key.Unit, key.AssetID = asset.Unit, &asset.ID
	}
	var address string
	var err error
	switch {
	case t.DepositAddressID != nil:
		key.AppID, key.DepositAddressID = t.AppID, t.DepositAddressID
		address, err = depositAddress(ctx, db, *t.AppID, *t.DepositAddressID)
	case t.CustomerWalletID != nil:
		key.AppID, key.CustomerWalletID = t.AppID, t.CustomerWalletID
		address, err = customerAddress(ctx, db, *t.AppID, *t.CustomerWalletID)
	case t.PlatformWalletID != nil:
		key.PlatformWalletID = t.PlatformWalletID
		address, err = platformAddress(ctx, db, *t.PlatformWalletID)
	}
	return target{key: key, address: address}, err
}

// isUSDC reports whether the asset is a known USDC token, the only thing credited to a treasury.
func isUSDC(asset *model.Asset) bool {
	return asset != nil && asset.Unit == usdc && !asset.IsNative && asset.Status == "active"
}

// event builds the webhook body for a transfer.
func event(t model.OnchainTransfer, asset *model.Asset) Event {
	e := Event{
		OnchainTransferID: t.ID, ChainID: t.ChainID, TxHash: t.TxHash, FromAddress: t.FromAddress,
		ToAddress: t.ToAddress, TokenAddress: t.TokenAddress, Amount: t.Amount,
	}
	if asset != nil {
		e.Unit = &asset.Unit
	}
	return e
}

// SampleEvents returns a realistic payload for each webhook this package sends, built the way the real ones are, for console test sends.
func SampleEvents() map[string]any {
	unit := usdc
	usdcOnBase := "0x833589fcd6edb6e08f4c7c32d4f71b54bda02913"
	credited := model.OnchainTransfer{
		ID: uuid.New(), ChainID: "base", TxHash: "0x9f2c4e1ab0d37f5e8c6b2a1d4e7f90c3b5a8d2e1f4c7b0a3d6e9f2c5b8a1d4e7",
		FromAddress: "0x4b0897b0513fdc7c541b6d9d7e929c4e5364d2db", ToAddress: "0x52908400098527886e0f7030069857d2e4169ee7",
		TokenAddress: &usdcOnBase, Amount: model.MustAmount("250000000"),
	}
	other := credited
	other.ID, other.TokenAddress, other.Amount = uuid.New(), nil, model.MustAmount("10000000000000000")
	return map[string]any{
		TopicCredited:     event(credited, &model.Asset{Unit: unit}),
		TopicUnattributed: event(other, nil),
	}
}
