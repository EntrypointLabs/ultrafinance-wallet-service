// Jupiter spot and World outcome trades, read from each customer's Solana wallet. Every confirmed transaction's
// token balance changes are read per mint; one that changes a token other than USDC is a trade. Its cost moves into
// or out of the customer's holdings at average cost (position_cost), the rest of its USDC is realised pnl
// (trade_settlement), and USDC paid to one of our wallets is our fee (business_fee). Each signature is settled once.

package settlement

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// These are the streams Phoenix trades, collateral moves and funding and Solana wallet swaps are settled on, and how many signatures are asked for at once.
const (
	StreamPhoenixTrades     = "phoenix_trades"
	StreamPhoenixCollateral = "phoenix_collateral"
	StreamPhoenixFunding    = "phoenix_funding"
	StreamSolanaSwaps       = "solana_swaps"
	signaturePage           = 1000
)

var ErrUnreadableSwap = errors.New("settlement: swap cannot be read as one trade")

// TokenChange is how much one owner's balance of one mint changed in a transaction, in the mint's base units.
type TokenChange struct {
	Owner string
	Mint  string
	Delta *big.Int
}

// SolanaTx is one confirmed, successful transaction on a customer's Solana wallet.
type SolanaTx struct {
	Signature string
	Slot      uint64
	Time      time.Time
	Programs  []string
	Changes   []TokenChange
}

// SolanaHistory reads an owner's confirmed transactions at or after a time, oldest first; ChainHistory is one.
type SolanaHistory interface {
	Transactions(ctx context.Context, owner string, since time.Time) ([]SolanaTx, error)
}

// swap is one transaction read as a trade: the customer's USDC change, our fee and which wallet took it, and the tokens gained and lost.
type swap struct {
	signature string
	slot      uint64
	venue     string
	usdc      model.Amount
	fee       model.Amount
	feeWallet uuid.UUID
	ups       map[string]model.Amount
	downs     map[string]model.Amount
}

// position is one customer's holding of one mint, at cost.
type position struct {
	bun.BaseModel `bun:"table:solana_position,alias:solana_position"`

	AppID      int          `bun:"app_id,pk"`
	CustomerID uuid.UUID    `bun:"customer_id,pk"`
	Mint       string       `bun:"mint,pk"`
	Quantity   model.Amount `bun:"quantity"`
	Cost       model.Amount `bun:"cost"`
}

// trade is one settled Solana transaction, written once with its posts.
type trade struct {
	bun.BaseModel `bun:"table:solana_trade,alias:solana_trade"`

	AppID          int          `bun:"app_id,pk"`
	CustomerID     uuid.UUID    `bun:"customer_id,pk"`
	Signature      string       `bun:"signature,pk"`
	VenueAccountID uuid.UUID    `bun:"venue_account_id"`
	Slot           int64        `bun:"slot"`
	USDCChange     model.Amount `bun:"usdc_change"`
	Fee            model.Amount `bun:"fee"`
	CostChange     model.Amount `bun:"cost_change"`
	Pnl            model.Amount `bun:"pnl"`
}

// WithPhoenix makes the worker settle Phoenix accounts from p, in USDC on solanaChain.
func (w *Worker) WithPhoenix(p PhoenixVenue, solanaChain string) *Worker {
	w.phoenix, w.solanaChain = p, solanaChain
	return w
}

// WithSolana makes the worker settle Solana wallet swaps from h in USDC on solanaChain, a call to worldPrograms (SOLANA_VENUE_PROGRAMS_WORLD) marking a World trade.
func (w *Worker) WithSolana(h SolanaHistory, solanaChain string, worldPrograms []sol.PublicKey) *Worker {
	w.solana, w.solanaChain, w.worldPrograms = h, solanaChain, make([]string, 0, len(worldPrograms))
	for _, p := range worldPrograms {
		w.worldPrograms = append(w.worldPrograms, p.String())
	}
	return w
}

// readSwaps reads the wallet's transactions since the cursor; trades become swap events, anything else posts nothing.
func (w *Worker) readSwaps(ctx context.Context, acc account, since time.Time) ([]event, error) {
	txs, err := w.solana.Transactions(ctx, acc.va.AccountAddress, since)
	if err != nil {
		return nil, err
	}
	ours, err := w.ourSolanaWallets(ctx)
	if err != nil {
		return nil, err
	}
	zero := model.NewAmount(0)
	out := make([]event, 0, len(txs))
	for _, tx := range txs {
		e := event{at: tx.Time.UnixMilli(), ref: "sol:" + tx.Signature, pnl: zero, fee: zero, builder: zero}
		s, ok, err := w.readSwap(tx, acc, ours)
		if err != nil {
			return nil, err
		}
		if ok {
			e.swap = &s
		}
		out = append(out, e)
	}
	return out, nil
}

// ourSolanaWallets maps the address of each of our Solana wallets to its id, so a fee paid to one is seen.
func (w *Worker) ourSolanaWallets(ctx context.Context) (map[string]uuid.UUID, error) {
	var wallets []model.PlatformWallet
	err := w.db.NewSelect().Model(&wallets).Where("chain_id = ?", w.solanaChain).Where("address is not null").Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("settlement: list solana wallets: %w", err)
	}
	out := make(map[string]uuid.UUID, len(wallets))
	for _, pw := range wallets {
		out[*pw.Address] = pw.ID
	}
	return out, nil
}

// readSwap reads a transaction as a trade of the customer; ok is false when no token other than USDC changed, or
// when it calls Phoenix or Ember, whose collateral moves the phoenix_collateral stream books instead.
func (w *Worker) readSwap(tx SolanaTx, acc account, ours map[string]uuid.UUID) (swap, bool, error) {
	if slices.Contains(tx.Programs, solana.PhoenixProgram.String()) || slices.Contains(tx.Programs, solana.EmberProgram.String()) {
		return swap{}, false, nil
	}
	usdcMint := ledger.Value(acc.asset.ContractAddress)
	s := swap{
		signature: tx.Signature, slot: tx.Slot, venue: venueJupiter, usdc: model.NewAmount(0), fee: model.NewAmount(0),
		ups: map[string]model.Amount{}, downs: map[string]model.Amount{},
	}
	for _, c := range tx.Changes {
		delta, err := model.ParseAmount(c.Delta.String())
		if err != nil {
			return swap{}, false, err
		}
		wallet, isOurs := ours[c.Owner]
		switch {
		case c.Owner == acc.va.AccountAddress && c.Mint == usdcMint:
			s.usdc = s.usdc.Add(delta)
		case c.Owner == acc.va.AccountAddress && delta.Sign() > 0:
			s.ups[c.Mint] = delta
		case c.Owner == acc.va.AccountAddress && delta.Sign() < 0:
			s.downs[c.Mint] = delta.Neg()
		case isOurs && c.Mint == usdcMint && delta.Sign() > 0:
			if s.fee.Sign() > 0 && s.feeWallet != wallet {
				return swap{}, false, fmt.Errorf("%w: %s pays two of our wallets", ErrUnreadableSwap, tx.Signature)
			}
			s.fee, s.feeWallet = s.fee.Add(delta), wallet
		}
	}
	for _, p := range tx.Programs {
		if slices.Contains(w.worldPrograms, p) {
			s.venue = venueWorld
		}
	}
	return s, len(s.ups)+len(s.downs) > 0, nil
}

// apply changes the held positions by one swap and returns the cost it moved into the holdings (negative when out)
// and the pnl it realised. Sold tokens release cost by average cost; the one bought token takes the released cost
// plus the USDC spent, never below zero; whatever USDC is left over is pnl.
func apply(s swap, held map[string]*position) (model.Amount, model.Amount, error) {
	if len(s.ups) > 1 {
		return model.Amount{}, model.Amount{}, fmt.Errorf("%w: %s buys %d tokens", ErrUnreadableSwap, s.signature, len(s.ups))
	}
	released := model.NewAmount(0)
	for mint, q := range s.downs {
		r, err := release(held[mint], q)
		if err != nil {
			return model.Amount{}, model.Amount{}, err
		}
		released = released.Add(r)
	}
	gross := s.usdc.Add(s.fee)
	cost := model.NewAmount(0)
	for mint, q := range s.ups {
		if c := released.Sub(gross); c.Sign() > 0 {
			cost = c
		}
		p := held[mint]
		p.Quantity, p.Cost = p.Quantity.Add(q), p.Cost.Add(cost)
	}
	return cost.Sub(released), gross.Sub(released).Add(cost), nil
}

// release takes q tokens out of a position and returns their share of its cost; selling all of it, or more than we
// know of, releases all of it.
func release(p *position, q model.Amount) (model.Amount, error) {
	if q.Cmp(p.Quantity) >= 0 {
		r := p.Cost
		p.Quantity, p.Cost = model.NewAmount(0), model.NewAmount(0)
		return r, nil
	}
	share := new(big.Int).Mul(p.Cost.BigInt(), q.BigInt())
	r, err := model.ParseAmount(share.Quo(share, p.Quantity.BigInt()).String())
	if err != nil {
		return model.Amount{}, err
	}
	p.Quantity, p.Cost = p.Quantity.Sub(q), p.Cost.Sub(r)
	return r, nil
}

// postSwap settles one swap once: its positions, its record and its posts are written in one transaction, and a
// signature already recorded posts nothing.
func (w *Worker) postSwap(ctx context.Context, acc account, e event) error {
	s := *e.swap
	books, err := w.swapAccounts(ctx, acc, s)
	if err != nil {
		return err
	}
	return w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		done, err := tx.NewSelect().Model((*trade)(nil)).Where("app_id = ?", acc.va.AppID).
			Where("customer_id = ?", acc.va.CustomerID).Where("signature = ?", s.signature).Exists(ctx)
		if err != nil || done {
			return err
		}
		held, err := heldPositions(ctx, tx, acc.va, s)
		if err != nil {
			return err
		}
		moved, pnl, err := apply(s, held)
		if err != nil {
			return err
		}
		if err := w.record(ctx, tx, books.venue, s, moved, pnl, held); err != nil {
			return err
		}
		return w.postSwapEntries(ctx, tx, acc, e, books, moved, pnl)
	})
}

// swapBooks are the ledger accounts a swap posts to beyond the customer's balance.
type swapBooks struct {
	venue    model.VenueAccount
	holding  model.LedgerAccount
	owned    model.LedgerAccount
	located  model.LedgerAccount
	revenue  model.LedgerAccount
	feeStore model.LedgerAccount
}

// swapAccounts finds or opens what a swap posts to (the one Solana wallet holding whatever the venue, holdings at cost, fee accounts) and the venue account it is recorded on.
func (w *Worker) swapAccounts(ctx context.Context, acc account, s swap) (swapBooks, error) {
	holding, err := ledger.SolanaWalletHolding(ctx, w.db, acc.va.AppID, acc.va.CustomerID, acc.asset.ID)
	if err != nil {
		return swapBooks{}, err
	}
	b := swapBooks{venue: acc.va, holding: holding}
	if s.venue != acc.va.Venue {
		var other model.VenueAccount
		err := w.db.NewSelect().Model(&other).Where("app_id = ?", acc.va.AppID).
			Where("customer_id = ?", acc.va.CustomerID).Where("venue = ?", s.venue).Scan(ctx)
		if err = store.Wrap(err); err != nil && !errors.Is(err, store.ErrNotFound) {
			return swapBooks{}, err
		}
		if err == nil {
			b.venue = other
		}
	}
	if b.owned, err = ledger.EnsureAccount(ctx, w.db, ledger.AccountKey{
		Kind: ledger.AccountCustomerPosition, Unit: unitUSDC, AppID: &acc.va.AppID, CustomerID: &acc.va.CustomerID,
	}); err != nil {
		return swapBooks{}, err
	}
	if b.located, err = ledger.EnsureAccount(ctx, w.db, ledger.AccountKey{
		Kind: ledger.AccountPositionHolding, Unit: unitUSDC, AppID: &acc.va.AppID, CustomerID: &acc.va.CustomerID,
	}); err != nil {
		return swapBooks{}, err
	}
	if s.fee.Sign() <= 0 {
		return b, nil
	}
	if b.revenue, err = ledger.EnsureAccount(ctx, w.db, ledger.AccountKey{
		Kind: ledger.AccountBusinessFeeRevenue, Unit: unitUSDC, AppID: &acc.va.AppID,
	}); err != nil {
		return swapBooks{}, err
	}
	b.feeStore, err = ledger.EnsureAccount(ctx, w.db, ledger.AccountKey{
		Kind: ledger.AccountWalletHolding, Unit: unitUSDC, AssetID: &acc.asset.ID, PlatformWalletID: &s.feeWallet,
	})
	return b, err
}

// heldPositions locks and reads the customer's positions in every mint the swap touches, with empty ones for new mints.
func heldPositions(ctx context.Context, tx bun.Tx, va model.VenueAccount, s swap) (map[string]*position, error) {
	mints := make([]string, 0, len(s.ups)+len(s.downs))
	for m := range s.ups {
		mints = append(mints, m)
	}
	for m := range s.downs {
		mints = append(mints, m)
	}
	var rows []position
	err := tx.NewSelect().Model(&rows).Where("app_id = ?", va.AppID).Where("customer_id = ?", va.CustomerID).
		Where("mint in (?)", bun.In(mints)).For("update").Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("settlement: read positions: %w", err)
	}
	held := make(map[string]*position, len(mints))
	for _, m := range mints {
		held[m] = &position{AppID: va.AppID, CustomerID: va.CustomerID, Mint: m, Quantity: model.NewAmount(0), Cost: model.NewAmount(0)}
	}
	for i := range rows {
		held[rows[i].Mint] = &rows[i]
	}
	return held, nil
}

// record writes the swap's trade row and its changed positions.
func (w *Worker) record(ctx context.Context, tx bun.Tx, va model.VenueAccount, s swap, moved, pnl model.Amount, held map[string]*position) error {
	t := trade{
		AppID: va.AppID, CustomerID: va.CustomerID, Signature: s.signature, VenueAccountID: va.ID, Slot: int64(s.slot),
		USDCChange: s.usdc, Fee: s.fee, CostChange: moved, Pnl: pnl,
	}
	if _, err := tx.NewInsert().Model(&t).Exec(ctx); err != nil {
		return fmt.Errorf("settlement: record swap: %w", err)
	}
	for _, p := range held {
		_, err := tx.NewInsert().Model(p).
			On("conflict (app_id, customer_id, mint) do update").
			Set("quantity = excluded.quantity").Set("cost = excluded.cost").Set("updated_at = now()").Exec(ctx)
		if err != nil {
			return fmt.Errorf("settlement: save position: %w", err)
		}
	}
	return nil
}

// postSwapEntries posts the cost moved into or out of the holdings, the realised pnl and our fee, each under the swap's signature.
func (w *Worker) postSwapEntries(ctx context.Context, tx bun.Tx, acc account, e event, b swapBooks, moved, pnl model.Amount) error {
	s := e.swap
	if moved.Sign() != 0 {
		from, to, amount := acc.balance, b.owned, moved
		holdFrom, holdTo := b.holding, b.located
		if moved.Sign() < 0 {
			from, to, holdFrom, holdTo, amount = b.owned, acc.balance, b.located, b.holding, moved.Neg()
		}
		err := w.postEntries(ctx, tx, acc, ledger.KindPositionCost, e, []ledger.Entry{
			{AccountID: from.ID, Direction: ledger.Debit, Amount: amount},
			{AccountID: to.ID, Direction: ledger.Credit, Amount: amount},
			{AccountID: holdTo.ID, Direction: ledger.Debit, Amount: amount},
			{AccountID: holdFrom.ID, Direction: ledger.Credit, Amount: amount},
		})
		if err != nil {
			return err
		}
	}
	if pnl.Sign() > 0 {
		if err := w.postOne(ctx, tx, acc, ledger.KindTradeSettlement, e, b.holding, acc.balance, pnl); err != nil {
			return err
		}
	}
	if pnl.Sign() < 0 {
		if err := w.postOne(ctx, tx, acc, ledger.KindTradeSettlement, e, acc.balance, b.holding, pnl.Neg()); err != nil {
			return err
		}
	}
	if s.fee.Sign() <= 0 {
		return nil
	}
	return w.postEntries(ctx, tx, acc, ledger.KindBusinessFee, e, []ledger.Entry{
		{AccountID: acc.balance.ID, Direction: ledger.Debit, Amount: s.fee},
		{AccountID: b.revenue.ID, Direction: ledger.Credit, Amount: s.fee},
		{AccountID: b.feeStore.ID, Direction: ledger.Debit, Amount: s.fee},
		{AccountID: b.holding.ID, Direction: ledger.Credit, Amount: s.fee},
	})
}

// SolanaChain is the part of pkg/solana's client the chain history reads through; *solana.Client is one.
type SolanaChain interface {
	Signatures(ctx context.Context, address, before, until string, limit int) ([]solana.SignatureRef, error)
	Transaction(ctx context.Context, signature string) (*rpc.GetTransactionResult, error)
}

// ChainHistory reads a wallet's transactions from a Solana node.
type ChainHistory struct {
	Chain SolanaChain
}

// Transactions pages back through the wallet's successful transactions until one is older than since, and returns them oldest first.
func (h ChainHistory) Transactions(ctx context.Context, owner string, since time.Time) ([]SolanaTx, error) {
	var out []SolanaTx
	before := ""
	for {
		page, err := h.Chain.Signatures(ctx, owner, before, "", signaturePage)
		if err != nil {
			return nil, err
		}
		for _, ref := range page {
			if ref.Failed {
				continue
			}
			res, err := h.Chain.Transaction(ctx, ref.Signature)
			if err != nil {
				return nil, err
			}
			tx, err := ReadTransaction(ref.Signature, res)
			if err != nil {
				return nil, err
			}
			if tx.Time.Before(since) {
				slices.Reverse(out)
				return out, nil
			}
			out = append(out, tx)
		}
		if len(page) < signaturePage {
			slices.Reverse(out)
			return out, nil
		}
		before = page[len(page)-1].Signature
	}
}

// ReadTransaction reads a confirmed transaction's time, top-level programs and, from its token balances before
// and after, how much each owner's balance of each mint changed.
func ReadTransaction(signature string, res *rpc.GetTransactionResult) (SolanaTx, error) {
	if res == nil || res.Transaction == nil || res.Meta == nil || res.BlockTime == nil {
		return SolanaTx{}, fmt.Errorf("settlement: transaction %s has no body, metadata or time", signature)
	}
	decoded, err := res.Transaction.GetTransaction()
	if err != nil || decoded == nil {
		return SolanaTx{}, fmt.Errorf("settlement: decode transaction %s: %v", signature, err)
	}
	out := SolanaTx{Signature: signature, Slot: res.Slot, Time: res.BlockTime.Time().UTC()}
	keys := decoded.Message.AccountKeys
	for _, ix := range decoded.Message.Instructions {
		if int(ix.ProgramIDIndex) < len(keys) && !slices.Contains(out.Programs, keys[ix.ProgramIDIndex].String()) {
			out.Programs = append(out.Programs, keys[ix.ProgramIDIndex].String())
		}
	}
	changes := map[[2]string]*big.Int{}
	var order [][2]string
	add := func(balances []rpc.TokenBalance, sign int64) error {
		for _, b := range balances {
			if b.Owner == nil || b.UiTokenAmount == nil {
				continue
			}
			n, ok := new(big.Int).SetString(b.UiTokenAmount.Amount, 10)
			if !ok {
				return fmt.Errorf("settlement: transaction %s token amount %q", signature, b.UiTokenAmount.Amount)
			}
			key := [2]string{b.Owner.String(), b.Mint.String()}
			if changes[key] == nil {
				changes[key] = new(big.Int)
				order = append(order, key)
			}
			changes[key].Add(changes[key], n.Mul(n, big.NewInt(sign)))
		}
		return nil
	}
	if err := add(res.Meta.PreTokenBalances, -1); err != nil {
		return SolanaTx{}, err
	}
	if err := add(res.Meta.PostTokenBalances, 1); err != nil {
		return SolanaTx{}, err
	}
	for _, key := range order {
		if changes[key].Sign() != 0 {
			out.Changes = append(out.Changes, TokenChange{Owner: key[0], Mint: key[1], Delta: changes[key]})
		}
	}
	return out, nil
}
