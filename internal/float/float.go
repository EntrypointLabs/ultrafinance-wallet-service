// Package float is the float worker: one pass over every till_float_rule, deciding for each till whether it needs a
// refill and creating that refill movement. It also holds the alert types and the readers that ask Safe and Squads how
// much of a spending limit is left.
package float

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/ethereum/go-ethereum/common"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

// These are the reasons the worker alerts staff.
const (
	AlertNoSpendingLimit = "till_float.no_spending_limit"
	AlertLimitShort      = "till_float.spending_limit_short"
	AlertSourceShort     = "till_float.source_short"
)

var ErrUnknownChain = errors.New("float: no spending-limit reader for this chain")

var ErrNoReserve = errors.New("float: no active reserve to sweep the till into")

// Alert is one thing about a till that needs a person.
type Alert struct {
	Code         string
	TillWalletID uuid.UUID
	AssetID      int
	Needed       model.Amount
	Available    model.Amount
}

// Alerter tells staff about an alert; the outbox cannot carry these because it is scoped to one business.
type Alerter interface {
	Alert(ctx context.Context, a Alert) error
}

// LimitReader says how much of a spending limit is left on chain right now.
type LimitReader interface {
	Remaining(ctx context.Context, limit model.ReserveSpendingLimit) (model.Amount, error)
}

// Worker checks tills and creates refills.
type Worker struct {
	db     *bun.DB
	limits LimitReader
	alerts Alerter
	log    *zap.Logger
}

// New builds the float worker.
func New(db *bun.DB, limits LimitReader, alerts Alerter, log *zap.Logger) *Worker {
	if log == nil {
		log = zap.NewNop()
	}
	return &Worker{db: db, limits: limits, alerts: alerts, log: log}
}

// RunOnce checks every till once and returns how many refills it created.
func (w *Worker) RunOnce(ctx context.Context) (int, error) {
	var rules []model.TillFloatRule
	if err := w.db.NewSelect().Model(&rules).OrderExpr("till_wallet_id, asset_id").Scan(ctx); err != nil {
		return 0, fmt.Errorf("float: list rules: %w", err)
	}
	created := 0
	for _, rule := range rules {
		m, err := w.Check(ctx, rule)
		if err != nil {
			w.log.Warn("float: check till", zap.Stringer("till_wallet_id", rule.TillWalletID), zap.Error(err))
			continue
		}
		if m != nil {
			created++
		}
	}
	return created, nil
}

// Check creates the refill one till needs now, or returns nil when it needs none.
func (w *Worker) Check(ctx context.Context, rule model.TillFloatRule) (*model.Movement, error) {
	till, err := wallet(ctx, w.db, rule.TillWalletID)
	if err != nil {
		return nil, err
	}
	source, err := wallet(ctx, w.db, rule.SourceWalletID)
	if err != nil {
		return nil, err
	}
	if till.Status != "active" || source.Status != "active" {
		return nil, nil
	}
	open, err := w.refillOpen(ctx, w.db, rule.TillWalletID)
	if err != nil || open {
		return nil, err
	}
	balance, seq, err := holding(ctx, w.db, till.ID, rule.AssetID)
	if err != nil {
		return nil, err
	}
	if rule.HighWater != nil && balance.Cmp(*rule.HighWater) > 0 {
		return w.sweep(ctx, rule, till, source, balance, seq)
	}
	if balance.Cmp(rule.LowWater) >= 0 {
		return nil, nil
	}
	need := rule.Target.Sub(balance)
	m := model.Movement{
		AssetID: rule.AssetID, FromPlatformWalletID: &source.ID, ToPlatformWalletID: &till.ID, DestinationChainID: ledger.Ptr(till.ChainID),
		Status: transit.MovementRequested, IdempotencyKey: ledger.Key("float", till.ID, rule.AssetID, seq),
	}
	switch {
	case source.Role == "reserve" && source.ChainID == till.ChainID:
		amount, err := w.fromReserve(ctx, rule, source, need)
		if err != nil || amount.Sign() <= 0 {
			return nil, err
		}
		m.Kind, m.Route, m.Amount = transit.KindReserveToTill, transit.RouteSameChain, amount
	case source.Role == "till":
		amount, assetID, err := w.fromTill(ctx, rule, source, need)
		if err != nil || amount.Sign() <= 0 {
			return nil, err
		}
		m.Kind, m.Route, m.Amount, m.AssetID = transit.KindTillRebalance, transit.RouteCCTPStandard, amount, assetID
	default:
		return nil, fmt.Errorf("float: till %s has an unusable source %s", till.ID, source.ID)
	}
	return w.create(ctx, rule, m)
}

// fromReserve works out how much to pull from the reserve: what is needed, but never more than the limit has left.
func (w *Worker) fromReserve(ctx context.Context, rule model.TillFloatRule, reserve model.PlatformWallet, need model.Amount) (model.Amount, error) {
	var limit model.ReserveSpendingLimit
	err := w.db.NewSelect().Model(&limit).
		Where("reserve_wallet_id = ?", reserve.ID).Where("till_wallet_id = ?", rule.TillWalletID).
		Where("asset_id = ?", rule.AssetID).Where("status = 'active'").Scan(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return model.Amount{}, fmt.Errorf("float: read spending limit row: %w", err)
	}
	if err != nil {
		return model.Amount{}, w.alert(ctx, Alert{Code: AlertNoSpendingLimit, TillWalletID: rule.TillWalletID, AssetID: rule.AssetID, Needed: need})
	}
	left, err := w.limits.Remaining(ctx, limit)
	if err != nil {
		return model.Amount{}, fmt.Errorf("float: read spending limit: %w", err)
	}
	if left.Cmp(need) >= 0 {
		return need, nil
	}
	if err := w.alert(ctx, Alert{Code: AlertLimitShort, TillWalletID: rule.TillWalletID, AssetID: rule.AssetID, Needed: need, Available: left}); err != nil {
		return model.Amount{}, err
	}
	return left, nil
}

// fromTill works out a till-to-till refill over CCTP: what is needed, but never more than the source till holds.
func (w *Worker) fromTill(ctx context.Context, rule model.TillFloatRule, source model.PlatformWallet, need model.Amount) (model.Amount, int, error) {
	var target model.Asset
	if err := w.db.NewSelect().Model(&target).Where("id = ?", rule.AssetID).Scan(ctx); err != nil {
		return model.Amount{}, 0, fmt.Errorf("float: asset %d: %w", rule.AssetID, err)
	}
	var asset model.Asset
	err := w.db.NewSelect().Model(&asset).
		Where("chain_id = ?", source.ChainID).Where("unit = ?", target.Unit).Where("is_native = false").Where("status = 'active'").
		Limit(1).Scan(ctx)
	if err != nil {
		return model.Amount{}, 0, fmt.Errorf("float: %s on %s: %w", target.Unit, source.ChainID, err)
	}
	have, _, err := holding(ctx, w.db, source.ID, asset.ID)
	if err != nil {
		return model.Amount{}, 0, err
	}
	if have.Cmp(need) >= 0 {
		return need, asset.ID, nil
	}
	if err := w.alert(ctx, Alert{Code: AlertSourceShort, TillWalletID: rule.TillWalletID, AssetID: rule.AssetID, Needed: need, Available: have}); err != nil {
		return model.Amount{}, 0, err
	}
	return have, asset.ID, nil
}

// create writes a refill or ceiling sweep under the till's lock unless one is already on its way, keyed by how many of its kind failed.
func (w *Worker) create(ctx context.Context, rule model.TillFloatRule, m model.Movement) (*model.Movement, error) {
	var out *model.Movement
	err := w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		key := fmt.Sprintf("float:%s", rule.TillWalletID)
		if err := lock.AdvisoryXact(ctx, tx, key); err != nil {
			return fmt.Errorf("float: lock till: %w", err)
		}
		open, err := w.refillOpen(ctx, tx, rule.TillWalletID)
		if err != nil || open {
			return err
		}
		open, err = live(sweeps(tx, rule.TillWalletID)).Exists(ctx)
		if err != nil || open {
			return err
		}
		ended := refills(tx, rule.TillWalletID)
		if m.FromPlatformWalletID != nil && *m.FromPlatformWalletID == rule.TillWalletID {
			ended = sweeps(tx, rule.TillWalletID)
		}
		closed, err := ended.Where("status in ('failed', 'cancelled')").Count(ctx)
		if err != nil {
			return fmt.Errorf("float: count ended movements: %w", err)
		}
		m.IdempotencyKey = fmt.Sprintf("%s:%d", m.IdempotencyKey, closed)
		if _, err := tx.NewInsert().Model(&m).On("conflict (idempotency_key) do nothing").Exec(ctx); err != nil {
			return fmt.Errorf("float: create movement: %w", err)
		}
		var found model.Movement
		if err := tx.NewSelect().Model(&found).Where("idempotency_key = ?", m.IdempotencyKey).Scan(ctx); err != nil {
			return err
		}
		out = &found
		return nil
	})
	return out, err
}

// sweep sends a till's surplus above its ceiling, down to target and at most its per-transfer cap, toward the reserve.
func (w *Worker) sweep(ctx context.Context, rule model.TillFloatRule, till, source model.PlatformWallet, balance model.Amount, seq int64) (*model.Movement, error) {
	amount := balance.Sub(rule.Target)
	if rule.MaxPerTransfer != nil && amount.Cmp(*rule.MaxPerTransfer) > 0 {
		amount = *rule.MaxPerTransfer
	}
	m := model.Movement{
		AssetID: rule.AssetID, Amount: amount, FromPlatformWalletID: &till.ID, Status: transit.MovementRequested,
		IdempotencyKey: ledger.Key(sweepKeyPrefix, till.ID, rule.AssetID, seq),
	}
	switch {
	case source.Role == "till" && source.ChainID != till.ChainID:
		m.Kind, m.Route, m.ToPlatformWalletID, m.DestinationChainID = transit.KindTillRebalance, transit.RouteCCTPStandard, &source.ID, ledger.Ptr(source.ChainID)
	default:
		reserve, err := activeReserve(ctx, w.db, till.ChainID)
		if err != nil {
			return nil, err
		}
		m.Kind, m.Route, m.ToPlatformWalletID, m.DestinationChainID = transit.KindTillToReserve, transit.RouteSameChain, &reserve.ID, ledger.Ptr(reserve.ChainID)
	}
	return w.create(ctx, rule, m)
}

// sweepKeyPrefix starts the idempotency key of every ceiling sweep, so their failed attempts can be counted apart from other movements.
const sweepKeyPrefix = "float_sweep"

// activeReserve reads the active reserve on a chain.
func activeReserve(ctx context.Context, db bun.IDB, chainID string) (model.PlatformWallet, error) {
	var reserve model.PlatformWallet
	err := db.NewSelect().Model(&reserve).
		Where("role = 'reserve'").Where("chain_id = ?", chainID).Where("status = 'active'").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return model.PlatformWallet{}, fmt.Errorf("%w: %s", ErrNoReserve, chainID)
	}
	if err != nil {
		return model.PlatformWallet{}, fmt.Errorf("float: reserve on %s: %w", chainID, err)
	}
	return reserve, nil
}

// sweeps selects the ceiling sweeps out of a till.
func sweeps(db bun.IDB, tillID uuid.UUID) *bun.SelectQuery {
	return db.NewSelect().Table("movement").
		Where("from_platform_wallet_id = ?", tillID).
		Where("idempotency_key like ?", sweepKeyPrefix+":%")
}

// refills selects the refill movements into a till.
func refills(db bun.IDB, tillID uuid.UUID) *bun.SelectQuery {
	return db.NewSelect().Table("movement").
		Where("to_platform_wallet_id = ?", tillID).
		Where("kind in (?)", bun.List([]string{transit.KindReserveToTill, transit.KindTillRebalance}))
}

// refillOpen reports whether a refill into this till is still on its way.
func (w *Worker) refillOpen(ctx context.Context, db bun.IDB, tillID uuid.UUID) (bool, error) {
	return live(refills(db, tillID)).Exists(ctx)
}

// live narrows a movement query to the movements still on their way.
func live(q *bun.SelectQuery) *bun.SelectQuery {
	return q.Where("status in (?)", bun.List([]string{transit.MovementRequested, "queued", transit.MovementInProgress}))
}

// alert logs an alert and hands it to staff.
func (w *Worker) alert(ctx context.Context, a Alert) error {
	w.log.Warn("float: till needs staff", zap.String("code", a.Code), zap.Stringer("till_wallet_id", a.TillWalletID),
		zap.Stringer("needed", a.Needed), zap.Stringer("available", a.Available))
	if w.alerts == nil {
		return nil
	}
	return w.alerts.Alert(ctx, a)
}

// wallet loads one platform wallet.
func wallet(ctx context.Context, db bun.IDB, id uuid.UUID) (model.PlatformWallet, error) {
	var pw model.PlatformWallet
	if err := db.NewSelect().Model(&pw).Where("id = ?", id).Scan(ctx); err != nil {
		return model.PlatformWallet{}, fmt.Errorf("float: wallet %s: %w", id, err)
	}
	return pw, nil
}

// holding returns the ledger balance of a platform wallet for one asset and the number of its last entry, both zero before anything is booked.
func holding(ctx context.Context, db bun.IDB, walletID uuid.UUID, assetID int) (model.Amount, int64, error) {
	var row struct {
		Balance      model.Amount `bun:"balance"`
		LastEntrySeq int64        `bun:"last_entry_seq"`
	}
	err := db.NewSelect().TableExpr("account_balance AS b").
		Join("JOIN ledger_account AS a ON a.id = b.ledger_account_id").
		ColumnExpr("b.balance, b.last_entry_seq").
		Where("a.kind = ?", ledger.AccountWalletHolding).
		Where("a.platform_wallet_id = ?", walletID).
		Where("a.asset_id = ?", assetID).
		Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.NewAmount(0), 0, nil
	}
	if err != nil {
		return model.Amount{}, 0, fmt.Errorf("float: balance of %s: %w", walletID, err)
	}
	return row.Balance, row.LastEntrySeq, nil
}

// ChainLimits reads spending limits from the chains: the Safe Allowance Module on EVM chains, the Squads account on Solana.
type ChainLimits struct {
	db     *bun.DB
	safe   map[string]*safe.Reader
	squads squads.AccountReader
	now    func() time.Time
}

// NewChainLimits builds the reader from a Safe reader per EVM chain id and a Solana account reader.
func NewChainLimits(db *bun.DB, safeReaders map[string]*safe.Reader, squadsReader squads.AccountReader) *ChainLimits {
	return &ChainLimits{db: db, safe: safeReaders, squads: squadsReader, now: time.Now}
}

// Remaining reads what is left of a spending limit on its chain.
func (c *ChainLimits) Remaining(ctx context.Context, limit model.ReserveSpendingLimit) (model.Amount, error) {
	reserve, err := wallet(ctx, c.db, limit.ReserveWalletID)
	if err != nil {
		return model.Amount{}, err
	}
	till, err := wallet(ctx, c.db, limit.TillWalletID)
	if err != nil {
		return model.Amount{}, err
	}
	if reserve.Address == nil || till.Address == nil {
		return model.NewAmount(0), nil
	}
	var asset model.Asset
	if err := c.db.NewSelect().Model(&asset).Where("id = ?", limit.AssetID).Scan(ctx); err != nil {
		return model.Amount{}, err
	}
	if r, ok := c.safe[limit.ChainID]; ok && asset.ContractAddress != nil {
		a, err := r.Allowance(ctx, common.HexToAddress(*reserve.Address), common.HexToAddress(*till.Address), common.HexToAddress(*asset.ContractAddress))
		if err != nil {
			return model.Amount{}, err
		}
		left := a.Remaining(uint64(c.now().Unix() / 60))
		return model.MustAmount(minBig(left, limit.Amount.BigInt()).String()), nil
	}
	if c.squads != nil && limit.OnchainRef != nil {
		pda, err := sol.PublicKeyFromBase58(*limit.OnchainRef)
		if err != nil {
			return model.Amount{}, err
		}
		s, err := squads.FetchSpendingLimit(ctx, c.squads, pda)
		if err != nil {
			return model.Amount{}, err
		}
		left := new(big.Int).SetUint64(s.RemainingAt(c.now().Unix()))
		return model.MustAmount(minBig(left, limit.Amount.BigInt()).String()), nil
	}
	return model.Amount{}, ErrUnknownChain
}

// minBig returns the smaller of two numbers.
func minBig(a, b *big.Int) *big.Int {
	if a.Cmp(b) < 0 {
		return a
	}
	return b
}
