// Package chainreader runs one reader per chain. Scan does one pass under a per-chain advisory lock: check for a reorg,
// read the next batch and move the cursor in one transaction, then confirm buried rows one transaction each, calling
// the Handler inside it. A failing row waits in work_backoff and staff hear once; an unexplained transfer between our
// addresses is marked internal.
package chainreader

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// These are the defaults used when Config leaves a size at zero.
const (
	defaultBatchSize  = 500
	defaultReorgDepth = 64
	confirmBatch      = 500
	confirmBackoff    = "chainreader_confirm:"
	maxBehindRounds   = 12
)

// These are the reasons a transfer is sent to staff.
const (
	ReviewConfirmFailing    = "transfer_confirm_failing"
	ReviewInternalUnmatched = "internal_transfer_unmatched"
)

// attributionInternal marks a transfer between two of our addresses that no movement leg explains.
const attributionInternal = "internal"

// Review is one transfer staff should look at, and why.
type Review struct {
	TransferID uuid.UUID
	ChainID    string
	TxHash     string
	Code       string
	Detail     string
}

// Alerter tells staff about a transfer the reader could not settle on its own.
type Alerter interface {
	TransferNeedsReview(ctx context.Context, r Review) error
}

// Config sets which chain a reader reads and how far it reads at once.
type Config struct {
	ChainID    string
	BatchSize  int64
	ReorgDepth int64
	StartBlock int64
}

// Reader reads one chain into onchain_transfer.
type Reader struct {
	db      *bun.DB
	source  Source
	handler Handler
	cfg     Config
	log     *zap.Logger
	alerts  Alerter
	behind  atomic.Int64
}

// New returns a reader for one chain; handler is called for confirmed transfers no movement leg explains.
func New(db *bun.DB, source Source, handler Handler, cfg Config, log *zap.Logger) *Reader {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultBatchSize
	}
	if cfg.ReorgDepth <= 0 {
		cfg.ReorgDepth = defaultReorgDepth
	}
	return &Reader{db: db, source: source, handler: handler, cfg: cfg, log: log.With(zap.String("chain", cfg.ChainID))}
}

// WithAlerter sets who hears about transfers that need a person; without one they are only logged.
func (r *Reader) WithAlerter(a Alerter) *Reader {
	r.alerts = a
	return r
}

// Chain returns the id of the chain this reader scans.
func (r *Reader) Chain() string {
	return r.cfg.ChainID
}

// Scan does one pass over the chain unless another replica holds it, and stays quiet while the node lags its own head.
func (r *Reader) Scan(ctx context.Context) error {
	_, err := lock.TryAdvisory(ctx, r.db, "chainreader:"+r.cfg.ChainID, r.scan)
	if !blockNotReady(err) {
		r.behind.Store(0)
		return err
	}
	if r.behind.Add(1) > maxBehindRounds {
		return err
	}
	r.log.Debug("chainreader: node has not caught up to its head; retrying next pass", zap.Error(err))
	return nil
}

// blockNotReady reports whether err means the node has not stored a block it already announced.
func blockNotReady(err error) bool {
	return errors.Is(err, solana.ErrBlockNotReady) || errors.Is(err, evm.ErrBlockNotReady)
}

// scan does one pass over the chain: reorg check, read the next batch, then confirm what is deep enough.
func (r *Reader) scan(ctx context.Context) error {
	chain, err := loadChain(ctx, r.db, r.cfg.ChainID)
	if err != nil {
		return err
	}
	head, err := r.source.Head(ctx)
	if err != nil {
		return fmt.Errorf("chainreader: head: %w", err)
	}
	cursor, err := r.cursor(ctx, head)
	if err != nil {
		return err
	}
	if cursor, err = r.checkReorg(ctx, cursor); err != nil {
		return err
	}
	if err := r.readBatch(ctx, chain, cursor, head); err != nil {
		return err
	}
	return r.confirm(ctx, chain, head)
}

// cursor returns the chain's cursor, starting it at StartBlock, or at the head when none is set, on first use.
func (r *Reader) cursor(ctx context.Context, head Block) (model.ChainCursor, error) {
	c, ok, err := loadCursor(ctx, r.db, r.cfg.ChainID)
	if err != nil || ok {
		return c, err
	}
	start := head
	if r.cfg.StartBlock > 0 {
		hash, err := r.source.BlockHash(ctx, r.cfg.StartBlock-1)
		if err != nil {
			return c, fmt.Errorf("chainreader: start block hash: %w", err)
		}
		start = Block{Number: r.cfg.StartBlock - 1, Hash: hash}
	}
	if err := startCursor(ctx, r.db, r.cfg.ChainID, start); err != nil {
		return c, err
	}
	c, _, err = loadCursor(ctx, r.db, r.cfg.ChainID)
	return c, err
}

// checkReorg steps the cursor back and marks dropped rows reorged when the cursor's block has a new hash.
func (r *Reader) checkReorg(ctx context.Context, c model.ChainCursor) (model.ChainCursor, error) {
	hash, err := r.source.BlockHash(ctx, c.LastBlock)
	if err != nil {
		return c, fmt.Errorf("chainreader: cursor block hash: %w", err)
	}
	if hash == c.LastBlockHash {
		return c, nil
	}
	floor := max(c.LastBlock-r.cfg.ReorgDepth, 0)
	r.log.Warn("reorg detected", zap.Int64("block", c.LastBlock), zap.Int64("step_back_to", floor))
	if err := r.dropChanged(ctx, floor); err != nil {
		return c, err
	}
	floorHash, err := r.source.BlockHash(ctx, floor)
	if err != nil {
		return c, fmt.Errorf("chainreader: floor block hash: %w", err)
	}
	next := Block{Number: floor, Hash: floorHash}
	moved, err := moveCursor(ctx, r.db, c, next)
	if err != nil || !moved {
		return c, err
	}
	return model.ChainCursor{ChainID: c.ChainID, LastBlock: next.Number, LastBlockHash: next.Hash}, nil
}

// dropChanged marks reorged every unconfirmed row after floor whose block now has a different hash.
func (r *Reader) dropChanged(ctx context.Context, floor int64) error {
	rows, err := recentRows(ctx, r.db, r.cfg.ChainID, floor)
	if err != nil {
		return err
	}
	_, err = r.stale(ctx, rows)
	return err
}

// stale checks each row's block hash against the chain, marks unconfirmed rows on a replaced block reorged, and returns the ids it marked.
func (r *Reader) stale(ctx context.Context, rows []model.OnchainTransfer) (map[string]bool, error) {
	hashes := map[int64]string{}
	marked := map[string]bool{}
	for _, row := range rows {
		hash, ok := hashes[row.BlockNumber]
		if !ok {
			var err error
			if hash, err = r.source.BlockHash(ctx, row.BlockNumber); err != nil {
				return nil, fmt.Errorf("chainreader: block %d hash: %w", row.BlockNumber, err)
			}
			hashes[row.BlockNumber] = hash
		}
		if hash == row.BlockHash {
			continue
		}
		if row.Status == "confirmed" {
			r.log.Error("confirmed transfer is no longer on the chain", zap.String("transfer", row.ID.String()), zap.Int64("block", row.BlockNumber))
			continue
		}
		if err := markReorged(ctx, r.db, r.cfg.ChainID, row.BlockNumber, row.BlockHash); err != nil {
			return nil, err
		}
		marked[row.ID.String()] = true
	}
	return marked, nil
}

// readBatch reads the blocks after the cursor, up to BatchSize and the head, and saves them with the cursor move in one transaction.
func (r *Reader) readBatch(ctx context.Context, chain model.Chain, c model.ChainCursor, head Block) error {
	from := c.LastBlock + 1
	if from > head.Number {
		return nil
	}
	to := min(head.Number, from+r.cfg.BatchSize-1)
	toHash := head.Hash
	if to != head.Number {
		var err error
		if toHash, err = r.source.BlockHash(ctx, to); err != nil {
			return fmt.Errorf("chainreader: block %d hash: %w", to, err)
		}
	}
	ours, err := loadOwned(ctx, r.db, chain)
	if err != nil {
		return err
	}
	assets, err := loadAssets(ctx, r.db, chain)
	if err != nil {
		return err
	}
	addrs := make([]string, 0, len(ours))
	for a := range ours {
		addrs = append(addrs, a)
	}
	observed, err := r.source.Transfers(ctx, from, to, addrs)
	if err != nil {
		return fmt.Errorf("chainreader: transfers %d-%d: %w", from, to, err)
	}
	return store.InTx(ctx, r.db, func(ctx context.Context, tx bun.Tx) error {
		for _, o := range observed {
			row, ok := r.toRow(chain, o, ours, assets)
			if !ok {
				continue
			}
			if row.MovementLegID, err = legByTx(ctx, tx, chain.ID, row.TxHash); err != nil {
				return err
			}
			if row.MovementLegID != nil && row.AssetID != nil {
				row.Attribution = "matched"
			}
			if err := saveTransfer(ctx, tx, &row); err != nil {
				return err
			}
		}
		moved, err := moveCursor(ctx, tx, c, Block{Number: to, Hash: toHash})
		if err != nil {
			return err
		}
		if !moved {
			return fmt.Errorf("chainreader: cursor for %s moved by another reader", chain.ID)
		}
		return nil
	})
}

// toRow turns an observed transfer into a row tied to the address of ours it touches, preferring the receiving side.
func (r *Reader) toRow(chain model.Chain, o Observed, ours map[string]owned, assets map[string]int) (model.OnchainTransfer, bool) {
	from, to, token := normalize(chain, o.From), normalize(chain, o.To), normalize(chain, o.Token)
	match, ok := ours[to]
	if !ok {
		if match, ok = ours[from]; !ok {
			return model.OnchainTransfer{}, false
		}
	}
	if o.Amount == nil || o.Amount.Sign() <= 0 {
		return model.OnchainTransfer{}, false
	}
	amount, err := model.ParseAmount(o.Amount.String())
	if err != nil {
		return model.OnchainTransfer{}, false
	}
	row := model.OnchainTransfer{
		ChainID: chain.ID, TxHash: o.TxHash, EventIndex: o.EventIndex, BlockNumber: o.BlockNumber, BlockHash: o.BlockHash,
		TokenAddress: &token, Amount: amount, FromAddress: from, ToAddress: to, AppID: match.appID,
	}
	if id, ok := assets[token]; ok {
		row.AssetID = ledger.Ptr(id)
	}
	id := match.id
	switch match.kind {
	case ownerPlatform:
		row.PlatformWalletID = &id
	case ownerDeposit:
		row.DepositAddressID = &id
	case ownerCustomer:
		row.CustomerWalletID = &id
	}
	return row, true
}

// confirm confirms every unconfirmed row buried by the chain's required confirmations whose block hash still matches; a failing row waits and the rest go on.
func (r *Reader) confirm(ctx context.Context, chain model.Chain, head Block) error {
	upTo := head.Number - int64(chain.ConfirmationsRequired) + 1
	rows, err := unconfirmed(ctx, r.db, chain.ID, upTo, confirmBatch)
	if err != nil || len(rows) == 0 {
		return err
	}
	dropped, err := r.stale(ctx, rows)
	if err != nil {
		return err
	}
	ours, err := loadOwned(ctx, r.db, chain)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if dropped[row.ID.String()] {
			continue
		}
		err := store.InTx(ctx, r.db, func(ctx context.Context, tx bun.Tx) error {
			return r.confirmOne(ctx, tx, row, ours)
		})
		if err := r.settle(ctx, row, err); err != nil {
			return err
		}
	}
	return nil
}

// settle forgets a row's past failures once it confirms, or makes it wait and tells staff on its first failure; it returns an error only when the wait cannot be recorded or the pass is over.
func (r *Reader) settle(ctx context.Context, row model.OnchainTransfer, cause error) error {
	key := confirmBackoff + row.ID.String()
	if cause == nil {
		return backoff.Cleared(ctx, r.db, key)
	}
	if ctx.Err() != nil {
		return cause
	}
	attempts, err := backoff.Failed(ctx, r.db, key, cause)
	if err != nil {
		return errors.Join(cause, err)
	}
	r.log.Warn("transfer not confirmed, will retry", zap.String("transfer", row.ID.String()), zap.Int("attempts", attempts), zap.Error(cause))
	if attempts == 1 {
		r.review(ctx, row, ReviewConfirmFailing, cause.Error())
	}
	return nil
}

// review tells staff about a transfer, logging instead when no alerter is set or it fails.
func (r *Reader) review(ctx context.Context, row model.OnchainTransfer, code, detail string) {
	rv := Review{TransferID: row.ID, ChainID: row.ChainID, TxHash: row.TxHash, Code: code, Detail: detail}
	if r.alerts == nil {
		r.log.Error("transfer needs review", zap.String("transfer", row.ID.String()), zap.String("code", code), zap.String("detail", detail))
		return
	}
	if err := r.alerts.TransferNeedsReview(ctx, rv); err != nil {
		r.log.Error("transfer review alert not sent", zap.String("transfer", row.ID.String()), zap.Error(err))
	}
}

// confirmOne stamps one row confirmed and links it to its leg; an internal transfer no leg explains goes to staff, any other unexplained row to the Handler.
func (r *Reader) confirmOne(ctx context.Context, tx bun.Tx, seen model.OnchainTransfer, ours map[string]owned) error {
	row, err := lockTransfer(ctx, tx, seen.ID)
	if err != nil {
		return err
	}
	if row.Status != "seen" || row.BlockHash != seen.BlockHash {
		return nil
	}
	internal := row.AssetID != nil && isOurs(ours, row.FromAddress) && isOurs(ours, row.ToAddress)
	if row.MovementLegID == nil {
		if row.MovementLegID, err = legByTx(ctx, tx, row.ChainID, row.TxHash); err != nil {
			return err
		}
	}
	if row.MovementLegID == nil && internal {
		if row.MovementLegID, err = legByTransfer(ctx, tx, row); err != nil {
			return err
		}
	}
	switch {
	case row.MovementLegID != nil && row.AssetID != nil:
		row.Attribution = "matched"
	case internal:
		row.Attribution = attributionInternal
	}
	row.Status = "confirmed"
	row.ConfirmedAt = ledger.Ptr(store.Now())
	if err := confirmTransfer(ctx, tx, &row); err != nil {
		return err
	}
	if row.Attribution == attributionInternal {
		r.review(ctx, row, ReviewInternalUnmatched, "transfer between two of our addresses that no movement leg explains; nothing was posted")
		return nil
	}
	if row.MovementLegID != nil || r.handler == nil {
		return nil
	}
	return r.handler.OnConfirmed(ctx, tx, row)
}

// isOurs reports whether an address, as the database stores it, is one of ours.
func isOurs(ours map[string]owned, address string) bool {
	_, ok := ours[address]
	return ok
}
