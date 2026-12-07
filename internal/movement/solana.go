// The worker's Solana path for customer money: fund_customer from the Solana till to the customer's USDC account, with
// the SOL float topped up in the same transaction, and customer_return of free USDC back to the till's USDC account.
// A leg is signed before its signature and blockhash height are stored, and only then broadcast; a stored signature is
// checked, never resent, and a leg whose blockhash expired is dropped for a new attempt. A till-paid leg keeps what its
// fee payer spent (fees, rent and the float) as its gas fee, which package gas books and charges to the business.

package movement

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/provisioning"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// These are the customer wallet families the worker signs for and how long one check waits for a Solana signature.
const (
	familyEVM        = "evm"
	familySolana     = "solana"
	defaultCheckWait = 2 * time.Second
)

var ErrNotFree = errors.New("movement: the customer's Solana USDC account holds less than the return")

// solanaKinds are the movement kinds the worker carries out on Solana.
var solanaKinds = []string{KindFundCustomer, KindCustomerReturn}

// SolanaRPC is the part of *solana.Client the worker uses for Solana movements.
type SolanaRPC interface {
	signing.SolanaTokens
	LatestBlockhash(ctx context.Context) (solana.Blockhash, error)
	Send(ctx context.Context, signed *sol.Transaction) (string, error)
	Confirm(ctx context.Context, signature string, lastValidBlockHeight uint64) error
	FeePayerSpent(ctx context.Context, signature string) (uint64, error)
	Lamports(ctx context.Context, address string) (uint64, error)
}

// SolanaOptions is what the worker needs to carry out Solana movements; FloatLamports is the SOL each funding tops the customer up to.
type SolanaOptions struct {
	RPC           SolanaRPC
	Signer        solana.Signer
	FloatLamports uint64
	CheckWait     time.Duration
}

// solanaIntent is what the provider_call row records for a Solana transfer; it never changes between passes of one attempt.
type solanaIntent struct {
	MovementID uuid.UUID    `json:"movement_id"`
	From       string       `json:"from"`
	Amount     model.Amount `json:"amount"`
	Attempt    int16        `json:"attempt"`
}

// WithSolana lets the worker carry out fund_customer and customer_return movements on Solana.
func (w *Worker) WithSolana(o SolanaOptions) *Worker {
	if o.FloatLamports == 0 {
		o.FloatLamports = provisioning.DefaultSOLFloatLamports
	}
	if o.CheckWait <= 0 {
		o.CheckWait = defaultCheckWait
	}
	w.sol = &o
	return w
}

// isSolana reports whether a movement is customer money on the same_chain route, which only the Solana path carries out.
func isSolana(m model.Movement) bool {
	return m.Route == transit.RouteSameChain && slices.Contains(solanaKinds, m.Kind)
}

// solanaParties works out who signs and where the coins go: the till funds a customer, a customer returns to the till.
func solanaParties(ctx context.Context, db bun.IDB, m model.Movement) (signing.Party, string, error) {
	switch {
	case m.AppID == nil:
		return signing.Party{}, "", ErrUnsupported
	case m.Kind == KindFundCustomer && m.FromPlatformWalletID != nil && m.ToVenueAccountID != nil:
		from, err := platformParty(ctx, db, *m.FromPlatformWalletID)
		if err != nil {
			return signing.Party{}, "", err
		}
		to, err := venueAddress(ctx, db, *m.AppID, *m.ToVenueAccountID)
		return from, to, err
	case m.Kind == KindCustomerReturn && m.FromVenueAccountID != nil && m.ToPlatformWalletID != nil:
		from, err := customerParty(ctx, db, *m.AppID, *m.FromVenueAccountID, familySolana)
		if err != nil {
			return signing.Party{}, "", err
		}
		till, err := platformParty(ctx, db, *m.ToPlatformWalletID)
		return from, till.Address, err
	}
	return signing.Party{}, "", ErrUnsupported
}

// openSolanaLeg returns the leg opener for a chain: a transfer leg signed by the sender, with no signature yet.
func (w *Worker) openSolanaLeg(chainID string) func(context.Context, bun.Tx, model.Movement, signing.Party, int16) (model.MovementLeg, error) {
	return func(ctx context.Context, tx bun.Tx, m model.Movement, from signing.Party, n int16) (model.MovementLeg, error) {
		return w.startLeg(ctx, tx, m, from, model.MovementLeg{
			ID: store.NewID(), MovementID: m.ID, Seq: firstLegSeq, Attempt: n, ChainID: chainID,
			Action: transit.ActionTransfer, SignerAddress: from.Address, Status: LegSigning,
		})
	}
}

// processSolana moves a Solana attempt on: books a confirmed leg, checks a broadcast one, or signs and sends a new one.
func (w *Worker) processSolana(ctx context.Context, a *attempt) error {
	switch {
	case w.sol == nil:
		return ErrUnsupported
	case a.done:
		a.ref = ledger.Value(a.leg.TxHash)
		return w.confirm(ctx, a)
	case a.leg.Status == LegBroadcast:
		return w.checkSolana(ctx, a)
	}
	return w.sendSolana(ctx, a)
}

// sendSolana builds and signs the attempt's transaction, stores its signature before broadcasting it, and checks it.
func (w *Worker) sendSolana(ctx context.Context, a *attempt) error {
	if a.movement.Kind == KindCustomerReturn {
		held, err := signing.SolanaUSDCHeld(ctx, w.sol.RPC, a.from.Address, a.mint)
		if err != nil {
			return err
		}
		if held.Cmp(a.movement.Amount) < 0 {
			return w.fail(ctx, a, fmt.Errorf("%w: it holds %s", ErrNotFree, held))
		}
	}
	if claimed, err := w.claimSigning(ctx, a); err != nil || !claimed {
		return err
	}
	tx, lastValid, err := w.buildSolana(ctx, a)
	if err != nil {
		return err
	}
	signed, err := solana.Sign(signing.ForMovement(ctx, a.movement, a.leg), w.sol.Signer, a.from.Address, tx)
	if err != nil {
		signErr := &SignError{Err: err}
		if signErr.retryable() {
			return signErr
		}
		return w.fail(ctx, a, signErr)
	}
	stored, err := w.storeSignature(ctx, a, signed.Signatures[0].String(), int64(lastValid))
	if err != nil || !stored {
		return err
	}
	if _, err := w.sol.RPC.Send(ctx, signed); err != nil {
		return err
	}
	return w.checkSolana(ctx, a)
}

// buildSolana builds the attempt's unsigned transaction on a fresh blockhash and returns the last height it can land at.
func (w *Worker) buildSolana(ctx context.Context, a *attempt) (*sol.Transaction, uint64, error) {
	amount := a.movement.Amount.BigInt()
	if !amount.IsUint64() {
		return nil, 0, fmt.Errorf("%w: amount too large for Solana", ErrUnsupported)
	}
	bh, err := w.sol.RPC.LatestBlockhash(ctx)
	if err != nil {
		return nil, 0, err
	}
	ixs, err := solana.TransferInstructions(solana.Transfer{
		FeePayer: a.from.Address, FromOwner: a.from.Address, ToOwner: a.to, Mint: a.mint,
		Amount: amount.Uint64(), Decimals: uint8(a.decimals),
	})
	if err != nil {
		return nil, 0, err
	}
	if a.movement.Kind == KindCustomerReturn {
		ixs = ixs[1:]
	} else {
		float, err := w.floatTopUp(ctx, a)
		if err != nil {
			return nil, 0, err
		}
		ixs = append(ixs, float...)
	}
	tx, err := solana.BuildTransaction(a.from.Address, ixs, bh.Hash)
	return tx, bh.LastValidBlockHeight, err
}

// floatTopUp returns the System Program transfer that brings the customer's SOL up to the float, or nothing when they hold that much.
func (w *Worker) floatTopUp(ctx context.Context, a *attempt) ([]sol.Instruction, error) {
	held, err := w.sol.RPC.Lamports(ctx, a.to)
	if err != nil {
		return nil, err
	}
	top := provisioning.SOLFloatTopUp(held, w.sol.FloatLamports)
	if top == 0 {
		return nil, nil
	}
	from, err := sol.PublicKeyFromBase58(a.from.Address)
	if err != nil {
		return nil, err
	}
	to, err := sol.PublicKeyFromBase58(a.to)
	if err != nil {
		return nil, err
	}
	return []sol.Instruction{system.NewTransferInstruction(top, from, to).Build()}, nil
}

// claimSigning lets one replica per lease sign a leg, by moving its updated_at on from its creation time or from a time
// older than the lease, and only if the gate still passes.
func (w *Worker) claimSigning(ctx context.Context, a *attempt) (bool, error) {
	claimed := false
	err := w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := w.gate.Check(ctx, tx, a.movement, a.leg, a.from, false); err != nil {
			return err
		}
		res, err := tx.NewUpdate().Model((*model.MovementLeg)(nil)).
			Set("updated_at = now()").
			Where("id = ?", a.leg.ID).Where("status = ?", LegSigning).
			WhereGroup(" AND ", func(q *bun.UpdateQuery) *bun.UpdateQuery {
				return q.Where("updated_at = created_at").WhereOr("updated_at < now() - ?::interval", w.lease.String())
			}).
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("movement: claim Solana signing: %w", err)
		}
		n, _ := res.RowsAffected()
		claimed = n == 1
		return nil
	})
	return claimed, err
}

// storeSignature stores the signature and the blockhash's last valid height on a leg still signing, before it is broadcast.
func (w *Worker) storeSignature(ctx context.Context, a *attempt, signature string, lastValid int64) (bool, error) {
	res, err := w.db.NewUpdate().Model((*model.MovementLeg)(nil)).
		Set("status = ?", LegBroadcast).Set("tx_hash = ?", signature).Set("nonce = ?", lastValid).
		Set("broadcast_at = now()").Set("updated_at = now()").
		Where("id = ?", a.leg.ID).Where("status = ?", LegSigning).
		Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("movement: store Solana signature: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	a.leg.Status, a.leg.TxHash, a.leg.Nonce = LegBroadcast, &signature, &lastValid
	return true, nil
}

// checkSolana waits briefly for the stored signature: confirmed or failed closes the movement, an expired blockhash drops the leg.
func (w *Worker) checkSolana(ctx context.Context, a *attempt) error {
	if a.leg.TxHash == nil || a.leg.Nonce == nil {
		return fmt.Errorf("%w: Solana leg %s was never signed", ErrUnsupported, a.leg.ID)
	}
	wait, cancel := context.WithTimeout(ctx, w.sol.CheckWait)
	defer cancel()
	err := w.sol.RPC.Confirm(wait, *a.leg.TxHash, uint64(*a.leg.Nonce))
	switch {
	case err == nil:
		if err := w.solanaFee(ctx, a); err != nil {
			return err
		}
		a.ref = *a.leg.TxHash
		return w.confirm(ctx, a)
	case errors.Is(err, solana.ErrTxFailed):
		if ferr := w.solanaFee(ctx, a); ferr != nil {
			return errors.Join(err, ferr)
		}
		return w.fail(ctx, a, err)
	case errors.Is(err, solana.ErrBlockhashExpired):
		return w.dropLeg(ctx, a, err)
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		return nil
	}
	return err
}

// solanaFee keeps what a till-paid leg's fee payer spent, fees, rent and the SOL float, as its gas; a customer's own fees come out of the float already charged.
func (w *Worker) solanaFee(ctx context.Context, a *attempt) error {
	if a.from.PlatformWalletID == nil {
		return nil
	}
	spent, err := w.sol.RPC.FeePayerSpent(ctx, *a.leg.TxHash)
	if err != nil {
		return err
	}
	var native model.Asset
	if err := w.db.NewSelect().Model(&native).Where("chain_id = ?", a.leg.ChainID).Where("is_native = true").Limit(1).Scan(ctx); err != nil {
		return fmt.Errorf("movement: native coin of %s: %w", a.leg.ChainID, err)
	}
	fee := model.MustAmount(strconv.FormatUint(spent, 10))
	a.feeAsset, a.fee = &native.ID, &fee
	return nil
}

// dropLeg gives up a broadcast leg whose blockhash expired unseen, so the next pass builds a new attempt.
func (w *Worker) dropLeg(ctx context.Context, a *attempt, cause error) error {
	return w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewUpdate().Model((*model.MovementLeg)(nil)).
			Set("status = ?", transit.LegDropped).Set("error = ?", cause.Error()).Set("updated_at = now()").
			Where("id = ?", a.leg.ID).Where("status = ?", LegBroadcast).
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("movement: drop leg: %w", err)
		}
		call, err := w.intent(ctx, tx, a.movement, a.leg)
		if err != nil || call == nil {
			return err
		}
		return providercall.MarkFailed(ctx, tx, *call, cause)
	})
}

// withFee adds the gas a leg paid to the update that closes it, when it paid any we book.
func withFee(q *bun.UpdateQuery, a *attempt) *bun.UpdateQuery {
	if a.fee == nil {
		return q
	}
	return q.Set("fee_asset_id = ?", *a.feeAsset).Set("fee_amount = ?", *a.fee)
}
