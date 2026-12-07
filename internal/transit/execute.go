// The executor's state machine. Advance moves one movement on by at most one step: open a leg, claim and sign it,
// broadcast it, check it on chain, wait for Circle's attestation, or book the result. Every write is a short
// transaction guarded by the leg's current status, so two workers or a rerun after a crash never repeat a step.

package transit

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fees"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/nonce"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
)

// openStatuses are the movement states the executor still works on.
var openStatuses = []string{MovementRequested, "queued", MovementInProgress}

// RunOnce advances one page of open movements after the page it ran last, skipping any still waiting out a failure, and returns how many steps it took.
func (e *Executor) RunOnce(ctx context.Context) (int, error) {
	var page []queued
	q := e.db.NewSelect().Table("movement").Column("id", "created_at").
		Where("status in (?)", bun.List(openStatuses)).
		WhereGroup(" and ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Where("route in (?)", bun.List([]string{RouteCCTPFast, RouteCCTPStandard})).
				WhereOr("route = ? and kind in (?)", RouteSameChain, bun.List(sameChainKinds)).
				WhereOr("route = ? and kind = ? and from_platform_wallet_id in (select id from platform_wallet where role = 'till')", RouteSameChain, KindPayout)
		})
	if after := e.turns.after(); !after.At.IsZero() {
		q = q.Where("(created_at, id) > (?, ?)", after.At, after.ID)
	}
	if err := backoff.Ready(q, backoffPrefix, "movement.id").OrderExpr("created_at, id").Limit(int64(e.opts.BatchSize)).Scan(ctx, &page); err != nil {
		return 0, fmt.Errorf("transit: list open movements: %w", err)
	}
	e.turns.advance(page, e.opts.BatchSize)
	steps := 0
	for _, m := range page {
		n, err := e.run(ctx, m.ID)
		steps += n
		if rerr := e.record(ctx, m.ID, err); rerr != nil {
			e.log.Warn("transit: record movement backoff", zap.Stringer("movement_id", m.ID), zap.Error(rerr))
		}
	}
	return steps, nil
}

// record backs a movement off in work_backoff after a failed step and clears it after a good one.
func (e *Executor) record(ctx context.Context, id uuid.UUID, err error) error {
	key := backoffPrefix + id.String()
	if err == nil {
		return backoff.Cleared(ctx, e.db, key)
	}
	_, err = backoff.Failed(ctx, e.db, key, err)
	return err
}

// run takes up to StepsPerRun steps of one movement and returns how many it took and the error that stopped it, if any.
func (e *Executor) run(ctx context.Context, id uuid.UUID) (int, error) {
	steps := 0
	for range e.opts.StepsPerRun {
		moved, err := e.Advance(ctx, id)
		if err != nil {
			e.log.Warn("transit: movement step failed", zap.Stringer("movement_id", id), zap.Error(err))
			return steps, err
		}
		if !moved {
			return steps, nil
		}
		steps++
	}
	return steps, nil
}

// Advance moves one movement on by at most one step and reports whether anything changed; a movement another replica is working on is skipped.
func (e *Executor) Advance(ctx context.Context, id uuid.UUID) (bool, error) {
	var changed bool
	_, err := lock.TryAdvisory(ctx, e.db, "transit:movement:"+id.String(), func(ctx context.Context) error {
		var err error
		changed, err = e.advance(ctx, id)
		return err
	})
	return changed, err
}

// advance does the work of Advance while the caller holds the movement's lock.
func (e *Executor) advance(ctx context.Context, id uuid.UUID) (bool, error) {
	var m model.Movement
	if err := e.db.NewSelect().Model(&m).Where("id = ?", id).Scan(ctx); err != nil {
		return false, fmt.Errorf("transit: movement %s: %w", id, err)
	}
	if m.Status == MovementCompleted || m.Status == MovementFailed || m.Status == "cancelled" {
		return false, nil
	}
	r, err := e.resolve(ctx, e.db, m)
	if errors.Is(err, ErrBadMovement) {
		return true, e.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return e.failMovement(ctx, tx, m, "unroutable")
		})
	}
	if err != nil {
		return false, err
	}
	var legs []model.MovementLeg
	if err := e.db.NewSelect().Model(&legs).Where("movement_id = ?", id).OrderExpr("seq, attempt").Scan(ctx); err != nil {
		return false, fmt.Errorf("transit: legs of %s: %w", id, err)
	}
	if len(legs) == 0 {
		return e.openLeg(ctx, r, r.Legs[0], 1, nil)
	}
	cur := legs[len(legs)-1]
	for _, l := range legs {
		if l.Seq == cur.Seq && l.Status == LegConfirmed {
			cur = l
		}
	}
	if int(cur.Seq) > len(r.Legs) {
		return false, fmt.Errorf("%w: leg %d beyond plan", ErrBadMovement, cur.Seq)
	}
	plan := r.Legs[cur.Seq-1]
	burn := confirmedBurn(legs)
	switch cur.Status {
	case LegConfirmed:
		if int(cur.Seq) < len(r.Legs) {
			return e.openLeg(ctx, r, r.Legs[cur.Seq], 1, nil)
		}
		return false, nil
	case LegPending:
		if plan.Action == ActionCCTPMint {
			return e.mintPending(ctx, r, plan, cur, burn)
		}
		return e.sign(ctx, r, plan, cur, nil)
	case LegSigning, LegBroadcast:
		if cur.TxHash == nil {
			return e.send(ctx, r, plan, cur, burn)
		}
		return e.check(ctx, r, plan, cur, burn)
	case LegDropped, "replaced":
		var carry *int64
		if cur.Error != nil && strings.HasPrefix(*cur.Error, nonceFreeMark) {
			carry = cur.Nonce
		}
		return e.openLeg(ctx, r, plan, cur.Attempt+1, carry)
	}
	return false, nil
}

// nonceFreeMark starts the error of a dropped EVM leg whose nonce was never used, so the next attempt reuses it.
const nonceFreeMark = "nonce free: "

// confirmedBurn returns the confirmed burn leg of a CCTP movement, if there is one.
func confirmedBurn(legs []model.MovementLeg) *model.MovementLeg {
	for i := range legs {
		if (legs[i].Action == ActionCCTPBurn || legs[i].Action == ActionHyperCoreWithdraw) && legs[i].Status == LegConfirmed {
			return &legs[i]
		}
	}
	return nil
}

// openLeg writes the next attempt of a leg and marks the movement as in progress.
func (e *Executor) openLeg(ctx context.Context, r route, plan legPlan, attempt int16, carry *int64) (bool, error) {
	leg := model.MovementLeg{
		MovementID: r.Movement.ID, Seq: plan.Seq, Attempt: attempt, ChainID: plan.ChainID, Action: plan.Action,
		SignerAddress: plan.Signer, Nonce: carry, Status: LegPending,
	}
	err := e.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewInsert().Model(&leg).On("conflict (movement_id, seq, attempt) do nothing").Exec(ctx); err != nil {
			return fmt.Errorf("transit: open leg: %w", err)
		}
		_, err := tx.NewUpdate().Table("movement").Set("status = ?", MovementInProgress).Set("updated_at = now()").
			Where("id = ?", r.Movement.ID).Where("status in (?)", bun.List([]string{MovementRequested, "queued"})).Exec(ctx)
		return err
	})
	return err == nil, err
}

// sign claims a pending leg after the signing gate allows it, takes an EVM nonce if the leg has none, and sends it.
func (e *Executor) sign(ctx context.Context, r route, plan legPlan, leg model.MovementLeg, burn *model.MovementLeg) (bool, error) {
	family, err := chainFamily(ctx, e.db, plan.ChainID)
	if err != nil {
		return false, err
	}
	if plan.Action == ActionHyperCoreWithdraw {
		if refused, err := e.belowForwardFee(ctx, r, leg); refused || err != nil {
			return refused, err
		}
	}
	claimed := false
	err = e.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		from, err := signing.Sender(ctx, tx, r.Movement)
		if err != nil {
			return err
		}
		if err := e.gate.Check(ctx, tx, r.Movement, leg, from, true); err != nil {
			return fmt.Errorf("%w: %w", errHeld, err)
		}
		if family == "hypercore" && leg.Nonce == nil {
			if err := nonce.AtLeast(ctx, tx, plan.ChainID, plan.Signer, time.Now().UnixMilli()); err != nil {
				return err
			}
		}
		if (family == "evm" || family == "hypercore") && leg.Nonce == nil {
			n, err := nonce.Take(ctx, tx, plan.ChainID, plan.Signer)
			if err != nil {
				return err
			}
			leg.Nonce = &n
		}
		res, err := tx.NewUpdate().Table("movement_leg").
			Set("status = ?", LegSigning).Set("nonce = ?", leg.Nonce).Set("error = null").Set("updated_at = now()").
			Where("id = ?", leg.ID).Where("status = ?", LegPending).Exec(ctx)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		claimed = n == 1
		return err
	})
	if errors.Is(err, errHeld) {
		e.noteError(ctx, leg.ID, err)
		return false, nil
	}
	if err != nil {
		e.noteError(ctx, leg.ID, err)
		return false, err
	}
	if !claimed {
		return false, nil
	}
	leg.Status = LegSigning
	return e.send(ctx, r, plan, leg, burn)
}

// send rechecks the gate, signs a claimed leg, stores its hash, then broadcasts; anything that stops it before the hash is stored puts the leg back to pending.
func (e *Executor) send(ctx context.Context, r route, plan legPlan, leg model.MovementLeg, burn *model.MovementLeg) (bool, error) {
	chain, ok := e.chains[plan.ChainID]
	if !ok {
		return false, fmt.Errorf("%w: %s", ErrNoChain, plan.ChainID)
	}
	step, err := e.step(ctx, r, plan, leg)
	if err != nil {
		return false, e.release(ctx, leg, err)
	}
	if plan.Action == ActionCCTPMint {
		att, err := e.attested(ctx, burn)
		if err != nil || att == nil {
			return false, e.release(ctx, leg, err)
		}
		step.Message, step.Attestation = att.raw, att.attestation
	}
	if err := e.recheck(ctx, r.Movement, leg); err != nil {
		rerr := e.release(ctx, leg, err)
		if errors.Is(err, errHeld) {
			return false, nil
		}
		return false, rerr
	}
	call, err := providercall.Begin(ctx, e.db, legIntent(r.Movement, plan, leg))
	if err != nil {
		return false, e.release(ctx, leg, err)
	}
	signed, err := chain.Prepare(signing.ForMovement(ctx, r.Movement, leg), step)
	if err != nil {
		return false, errors.Join(fmt.Errorf("transit: sign leg %s: %w", leg.ID, err), providercall.MarkFailed(ctx, e.db, call, err),
			e.prepareFailed(ctx, r, plan, leg, err))
	}
	res, err := e.db.NewUpdate().Table("movement_leg").
		Set("tx_hash = ?", signed.TxHash).Set("nonce = coalesce(?, nonce)", signed.Nonce).
		Set("solana_event_account = coalesce(?, solana_event_account)", nullable(signed.EventAccount)).Set("updated_at = now()").
		Where("id = ?", leg.ID).Where("status = ?", LegSigning).Where("tx_hash is null").Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("transit: store hash of leg %s: %w", leg.ID, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	if err := chain.Broadcast(ctx, step, signed); errors.Is(err, ErrRejected) {
		return true, errors.Join(providercall.MarkFailed(ctx, e.db, call, err), e.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := setLeg(ctx, tx, leg.ID, LegFailed, err.Error()); err != nil {
				return err
			}
			return e.failMovement(ctx, tx, r.Movement, "leg_failed:"+plan.Action)
		}))
	} else if err != nil {
		e.log.Warn("transit: broadcast failed; will check the hash", zap.Stringer("leg_id", leg.ID), zap.Error(err))
		return true, providercall.MarkUnknown(ctx, e.db, call, err)
	}
	if err := providercall.MarkSucceeded(ctx, e.db, call, signed.TxHash); err != nil {
		return true, err
	}
	status := LegBroadcast
	if plan.Action == ActionCCTPBurn || plan.Action == ActionCCTPMint {
		status = LegSigning
	}
	_, err = e.db.NewUpdate().Table("movement_leg").Set("status = ?", status).Set("broadcast_at = now()").Set("updated_at = now()").
		Where("id = ?", leg.ID).Where("status = ?", LegSigning).Exec(ctx)
	return true, err
}

// recheck runs the signing gate again right before a leg is signed, outside the claim, as the signing service does.
func (e *Executor) recheck(ctx context.Context, mv model.Movement, leg model.MovementLeg) error {
	from, err := signing.Sender(ctx, e.db, mv)
	if err != nil {
		return err
	}
	if err := e.gate.Check(ctx, e.db, mv, leg, from, false); err != nil {
		return fmt.Errorf("%w: %w", errHeld, err)
	}
	return nil
}

// release puts a claimed leg that was never signed back to pending, noting why, and returns the cause.
func (e *Executor) release(ctx context.Context, leg model.MovementLeg, cause error) error {
	q := e.db.NewUpdate().Table("movement_leg").Set("status = ?", LegPending).Set("updated_at = now()").
		Where("id = ?", leg.ID).Where("status = ?", LegSigning).Where("tx_hash is null")
	if cause != nil {
		q = q.Set("error = ?", cause.Error())
	}
	_, err := q.Exec(ctx)
	return errors.Join(cause, err)
}

// check asks the chain about a sent leg and books what it reports, including the gas of a reverted leg and a reverted mint whose message landed anyway.
func (e *Executor) check(ctx context.Context, r route, plan legPlan, leg model.MovementLeg, burn *model.MovementLeg) (bool, error) {
	chain, ok := e.chains[plan.ChainID]
	if !ok {
		return false, fmt.Errorf("%w: %s", ErrNoChain, plan.ChainID)
	}
	conf, err := confirmationsFor(ctx, e.db, plan.ChainID)
	if err != nil {
		return false, err
	}
	step := Step{Movement: r.Movement, Leg: leg, From: r.From, To: r.To, Amount: r.Movement.Amount.BigInt(), Confirmations: conf}
	if plan.Action == ActionHyperCoreWithdraw {
		if step, err = e.withdrawCheckStep(ctx, r, step); err != nil {
			return false, err
		}
	}
	family, err := chainFamily(ctx, e.db, plan.ChainID)
	if err != nil {
		return false, err
	}
	if family == "evm" {
		if step.Earlier, err = earlierHashes(ctx, e.db, leg); err != nil {
			return false, err
		}
	}
	out, err := chain.Check(ctx, step)
	if err != nil {
		return false, err
	}
	if plan.Action == ActionHyperCoreWithdraw && out.State == StatePending {
		return false, e.burnMissing(ctx, r, leg)
	}
	switch out.State {
	case StateConfirmed:
		if err := e.closeIntent(ctx, r, plan, leg, nil); err != nil {
			return false, err
		}
		return e.confirm(ctx, r, plan, leg, burn, out)
	case StateFailed:
		if err := e.closeIntent(ctx, r, plan, leg, errors.New(out.Reason)); err != nil {
			return false, err
		}
		if plan.Action == ActionCCTPMint {
			return e.mintReverted(ctx, r, plan, leg, burn, out)
		}
		return true, e.failLeg(ctx, r, plan, leg, out)
	case StateGone:
		since := leg.UpdatedAt
		if leg.BroadcastAt != nil {
			since = *leg.BroadcastAt
		}
		if out.NonceFree && time.Since(since) < e.opts.EVMDropAfter {
			return false, nil
		}
		reason := out.Reason
		if out.NonceFree {
			reason = nonceFreeMark + reason
		}
		return true, setLeg(ctx, e.db, leg.ID, LegDropped, reason)
	}
	return false, nil
}

// mintReverted settles a reverted mint as received if it minted anyway, by a new attempt if Circle attests again or attempts remain, else by failing it.
func (e *Executor) mintReverted(ctx context.Context, r route, plan legPlan, leg model.MovementLeg, burn *model.MovementLeg, out Outcome) (bool, error) {
	received, err := e.mintReceived(ctx, plan, burn)
	if err != nil {
		return false, err
	}
	if received {
		e.log.Warn("transit: mint reverted but its message was received", zap.Stringer("leg_id", leg.ID))
		return e.confirm(ctx, r, plan, leg, burn, Outcome{State: StateConfirmed, FeeAmount: out.FeeAmount, TxHash: out.TxHash})
	}
	fee, err := e.gasFee(ctx, plan.ChainID, out.FeeAmount)
	if err != nil {
		return false, err
	}
	if again, err := e.reattest(ctx, r, leg, burn, out.Reason, fee); again || err != nil {
		return again, err
	}
	if leg.Attempt < maxMintAttempts {
		return true, closeLeg(ctx, e.db, leg.ID, LegDropped, "mint reverted; retrying: "+out.Reason, fee)
	}
	return true, e.failLeg(ctx, r, plan, leg, out)
}

// mintReceived asks the destination chain whether the burn's message was already received there.
func (e *Executor) mintReceived(ctx context.Context, plan legPlan, burn *model.MovementLeg) (bool, error) {
	checker, ok := e.chains[plan.ChainID].(MintChecker)
	if !ok {
		return false, nil
	}
	att, err := e.attested(ctx, burn)
	if err != nil || att == nil {
		return false, err
	}
	return checker.MintReceived(ctx, Step{Message: att.raw})
}

// MintChecker says whether a CCTP message was already received on its chain; *EVMChain and *SolanaChain are ones.
type MintChecker interface {
	MintReceived(ctx context.Context, step Step) (bool, error)
}

// failLeg fails a leg with the gas it paid and its movement in one transaction, marking the leg that replaced a reverted earlier attempt as replaced.
func (e *Executor) failLeg(ctx context.Context, r route, plan legPlan, leg model.MovementLeg, out Outcome) error {
	fee, err := e.gasFee(ctx, plan.ChainID, out.FeeAmount)
	if err != nil {
		return err
	}
	return e.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		id, err := e.landedLeg(ctx, tx, leg, out.TxHash)
		if err != nil {
			return err
		}
		if err := closeLeg(ctx, tx, id, LegFailed, out.Reason, fee); err != nil {
			return err
		}
		return e.failMovement(ctx, tx, r.Movement, "leg_failed:"+plan.Action)
	})
}

// earlierHashes returns the hashes of the leg's earlier attempts that used the same EVM nonce, newest first.
func earlierHashes(ctx context.Context, db bun.IDB, leg model.MovementLeg) ([]string, error) {
	if leg.Nonce == nil || leg.Attempt <= 1 {
		return nil, nil
	}
	var hashes []string
	err := db.NewSelect().Table("movement_leg").Column("tx_hash").
		Where("movement_id = ?", leg.MovementID).Where("seq = ?", leg.Seq).Where("attempt < ?", leg.Attempt).
		Where("chain_id = ?", leg.ChainID).Where("nonce = ?", *leg.Nonce).Where("tx_hash is not null").
		OrderExpr("attempt desc").Scan(ctx, &hashes)
	if err != nil {
		return nil, fmt.Errorf("transit: earlier attempts of leg %s: %w", leg.ID, err)
	}
	return hashes, nil
}

// landedLeg returns the leg whose transaction the chain reported, marking the leg replaced when the hash belongs to its earlier attempt.
func (e *Executor) landedLeg(ctx context.Context, tx bun.Tx, leg model.MovementLeg, hash string) (uuid.UUID, error) {
	if hash == "" || (leg.TxHash != nil && strings.EqualFold(*leg.TxHash, hash)) {
		return leg.ID, nil
	}
	var id uuid.UUID
	err := tx.NewSelect().Table("movement_leg").Column("id").
		Where("movement_id = ?", leg.MovementID).Where("seq = ?", leg.Seq).Where("chain_id = ?", leg.ChainID).Where("tx_hash = ?", hash).
		Scan(ctx, &id)
	if err != nil {
		return uuid.Nil, fmt.Errorf("transit: earlier attempt with %s: %w", hash, err)
	}
	if err := setLeg(ctx, tx, leg.ID, "replaced", "an earlier attempt at the same nonce landed: "+hash); err != nil {
		return uuid.Nil, err
	}
	_, err = tx.NewUpdate().Table("movement_leg").Set("status = ?", LegBroadcast).Set("error = null").Set("updated_at = now()").
		Where("id = ?", id).Where("status in (?)", bun.List([]string{LegDropped, "replaced"})).Exec(ctx)
	return id, err
}

// confirm marks a leg confirmed with the gas it paid and books what it finished, all in one transaction.
func (e *Executor) confirm(ctx context.Context, r route, plan legPlan, leg model.MovementLeg, burn *model.MovementLeg, out Outcome) (bool, error) {
	if (plan.Action == ActionCCTPBurn || plan.Action == ActionHyperCoreWithdraw) && out.MessageHash == "" {
		return false, ErrNoMessageHash
	}
	var msg *attestation
	if plan.Action == ActionCCTPMint {
		att, err := e.attested(ctx, burn)
		if err != nil || att == nil {
			return false, err
		}
		msg = att
		out.MessageHash = att.hash
	}
	fee, err := e.gasFee(ctx, plan.ChainID, out.FeeAmount)
	if err != nil {
		return false, err
	}
	err = e.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if plan.Action == ActionHyperCoreWithdraw {
			if err := claimBurn(ctx, tx, leg.ID, out.MessageHash); err != nil {
				return err
			}
		}
		id := leg.ID
		if plan.Action != ActionHyperCoreWithdraw {
			landed, err := e.landedLeg(ctx, tx, leg, out.TxHash)
			if err != nil {
				return err
			}
			id = landed
		}
		res, err := tx.NewUpdate().Table("movement_leg").
			Set("status = ?", LegConfirmed).Set("confirmed_at = now()").Set("updated_at = now()").
			Set("tx_hash = coalesce(?, tx_hash)", nullable(out.TxHash)).
			Set("cctp_message_hash = coalesce(?, cctp_message_hash)", nullable(out.MessageHash)).
			Set("fee_asset_id = ?", fee.assetID).Set("fee_amount = ?", fee.amount).
			Where("id = ?", id).Where("status in (?)", bun.List([]string{LegSigning, LegBroadcast})).Exec(ctx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errStale
		}
		return e.book(ctx, tx, r, plan, msg)
	})
	if errors.Is(err, errStale) {
		return false, nil
	}
	return err == nil, err
}

// errHeld means the signing gate refused a leg for now; the leg waits as pending, which is not a failure to back off from.
var errHeld = errors.New("transit: signing held")

// errStale means another worker moved the leg first.
var errStale = errors.New("transit: leg already moved on")

// book writes what a confirmed leg finished: a burn is in transit, a last leg completes the movement and posts it.
func (e *Executor) book(ctx context.Context, tx bun.Tx, r route, plan legPlan, msg *attestation) error {
	switch plan.Action {
	case ActionCCTPBurn, ActionHyperCoreWithdraw:
		return postBurn(ctx, tx, r)
	case ActionCCTPMint:
		if err := e.completeMovement(ctx, tx, r.Movement.ID); err != nil {
			return err
		}
		fee, err := postMint(ctx, tx, r, msg.message)
		if err != nil {
			return err
		}
		return e.recharge(ctx, tx, r, fee)
	default:
		if err := e.completeMovement(ctx, tx, r.Movement.ID); err != nil {
			return err
		}
		if r.Movement.Kind == KindPayout {
			if e.opts.Payouts == nil {
				return ErrNoPayouts
			}
			return e.opts.Payouts.MovementCompleted(ctx, tx, r.Movement)
		}
		return postSameChain(ctx, tx, r)
	}
}

// recharge passes Circle's fee on to the business, from the fee held for the movement first; what the business cannot cover is recorded and reported to staff, never blocking the mint.
func (e *Executor) recharge(ctx context.Context, tx bun.Tx, r route, fee model.Amount) error {
	ref, ok := fees.RefOf(r.Movement)
	if !ok {
		return nil
	}
	return e.opts.Fees.Settle(ctx, tx, fees.Charge{
		Kind: ledger.KindFeeCharge, Ref: ref, MovementID: &r.Movement.ID,
		Key:    ledger.Key(ledger.KindFeeCharge, "circle", r.Movement.ID),
		Amount: fee, Rate: decimal.NewFromInt(1), RateSource: RateSourceCCTP,
	})
}

// mintPending waits for Circle's attestation; a forwarded mint is confirmed from Iris, any other is then signed by us.
func (e *Executor) mintPending(ctx context.Context, r route, plan legPlan, leg model.MovementLeg, burn *model.MovementLeg) (bool, error) {
	att, err := e.attested(ctx, burn)
	if err != nil || att == nil {
		return false, err
	}
	if stale, err := e.staleAttestation(ctx, leg, att.hash); err != nil || stale {
		return false, err
	}
	if leg.AttestationStatus == nil || *leg.AttestationStatus != "complete" {
		_, err := e.db.NewUpdate().Table("movement_leg").
			Set("attestation_status = 'complete'").Set("cctp_message_hash = ?", att.hash).Set("updated_at = now()").
			Where("id = ?", leg.ID).Where("status = ?", LegPending).Exec(ctx)
		return err == nil, err
	}
	if !plan.Forwarded {
		return e.sign(ctx, r, plan, leg, burn)
	}
	mintTx := att.iris.DestinationMintTxHash
	if mintTx == "" {
		mintTx = att.iris.ForwardTxHash
	}
	if !att.iris.Forwarded() || mintTx == "" {
		return false, e.forwardWaiting(ctx, r, leg, att.iris)
	}
	_, err = e.db.NewUpdate().Table("movement_leg").
		Set("status = ?", LegSigning).Set("tx_hash = ?", lower(mintTx)).Set("broadcast_at = now()").Set("updated_at = now()").
		Where("id = ?", leg.ID).Where("status = ?", LegPending).Exec(ctx)
	if err != nil {
		return false, err
	}
	leg.Status = LegSigning
	return e.confirm(ctx, r, plan, leg, burn, Outcome{State: StateConfirmed})
}

// attestation is an attested CCTP message as Iris returned it, decoded.
type attestation struct {
	iris        cctp.IrisMessage
	raw         []byte
	attestation []byte
	message     cctp.Message
	hash        string
}

// attested asks Iris for the burn's message and returns nil until it is attested.
func (e *Executor) attested(ctx context.Context, burn *model.MovementLeg) (*attestation, error) {
	if burn == nil || burn.TxHash == nil {
		return nil, fmt.Errorf("%w: mint has no confirmed burn", ErrBadMovement)
	}
	src, ok := cctp.DomainForChain(burn.ChainID)
	if !ok {
		return nil, fmt.Errorf("%w: %s has no CCTP domain", ErrBadMovement, burn.ChainID)
	}
	msgs, status, err := e.iris.Messages(ctx, src, *burn.TxHash)
	if err != nil {
		return nil, fmt.Errorf("transit: attestation of %s: %w", *burn.TxHash, err)
	}
	if status != cctp.StatusComplete || len(msgs) == 0 {
		return nil, nil
	}
	raw, att, err := msgs[0].Bytes()
	if err != nil {
		return nil, err
	}
	msg, err := cctp.DecodeMessage(raw)
	if err != nil {
		return nil, err
	}
	return &attestation{iris: msgs[0], raw: raw, attestation: att, message: msg, hash: crypto.Keccak256Hash(raw).Hex()}, nil
}

// gasPaid is the gas a leg paid, ready for the leg's fee columns.
type gasPaid struct {
	assetID *int
	amount  *model.Amount
}

// gasFee turns the chain's reported gas into the leg's fee columns, in the chain's native coin.
func (e *Executor) gasFee(ctx context.Context, chainID string, fee *big.Int) (gasPaid, error) {
	if fee == nil {
		return gasPaid{}, nil
	}
	native, err := nativeAsset(ctx, e.db, chainID)
	if err != nil {
		return gasPaid{}, err
	}
	amount := model.MustAmount(fee.String())
	return gasPaid{assetID: &native.ID, amount: &amount}, nil
}

// setLeg moves a leg to a closing state with a reason.
func setLeg(ctx context.Context, db bun.IDB, id uuid.UUID, status, reason string) error {
	return closeLeg(ctx, db, id, status, reason, gasPaid{})
}

// closeLeg moves a leg to a closing state with a reason and, when it reached the chain, the gas it paid.
func closeLeg(ctx context.Context, db bun.IDB, id uuid.UUID, status, reason string, fee gasPaid) error {
	q := db.NewUpdate().Table("movement_leg").Set("status = ?", status).Set("error = ?", nullable(reason)).Set("updated_at = now()").
		Where("id = ?", id).Where("status in (?)", bun.List([]string{LegPending, LegSigning, LegBroadcast}))
	if fee.amount != nil {
		q = q.Set("fee_asset_id = ?", fee.assetID).Set("fee_amount = ?", fee.amount)
	}
	_, err := q.Exec(ctx)
	return err
}

// completeMovement marks a movement completed.
func (e *Executor) completeMovement(ctx context.Context, db bun.IDB, id uuid.UUID) error {
	_, err := db.NewUpdate().Table("movement").Set("status = ?", MovementCompleted).Set("completed_at = now()").Set("updated_at = now()").
		Where("id = ?", id).Where("status in (?)", bun.List(openStatuses)).Exec(ctx)
	return err
}

// failMovement marks a movement failed with a reason code and, for a payout, fails the payout and gives its hold back.
func (e *Executor) failMovement(ctx context.Context, db bun.IDB, m model.Movement, code string) error {
	res, err := db.NewUpdate().Table("movement").Set("status = ?", MovementFailed).Set("failure_code = ?", code).Set("updated_at = now()").
		Where("id = ?", m.ID).Where("status in (?)", bun.List(openStatuses)).Exec(ctx)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 || m.Kind != KindPayout {
		return nil
	}
	if e.opts.Payouts == nil {
		return ErrNoPayouts
	}
	return e.opts.Payouts.MovementFailed(ctx, db, m)
}

// noteError records why a leg is waiting, so staff can see it.
func (e *Executor) noteError(ctx context.Context, id uuid.UUID, cause error) {
	_, err := e.db.NewUpdate().Table("movement_leg").Set("error = ?", cause.Error()).Set("updated_at = now()").
		Where("id = ?", id).Where("status = ?", LegPending).Exec(ctx)
	if err != nil {
		e.log.Warn("transit: record leg error", zap.Stringer("leg_id", id), zap.Error(err))
	}
}

// nullable turns an empty string into a null.
func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// closeIntent records the chain's final word on a leg's intent, so one left unknown by a failed broadcast is settled.
func (e *Executor) closeIntent(ctx context.Context, r route, plan legPlan, leg model.MovementLeg, cause error) error {
	call, err := providercall.Begin(ctx, e.db, legIntent(r.Movement, plan, leg))
	if err != nil {
		return err
	}
	if cause != nil {
		return providercall.MarkFailed(ctx, e.db, call, cause)
	}
	ref := leg.ID.String()
	if leg.TxHash != nil {
		ref = *leg.TxHash
	}
	return providercall.MarkSucceeded(ctx, e.db, call, ref)
}
