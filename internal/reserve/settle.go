// The worker, on a uf_app connection, run by every replica. Each round voids pending proposals whose movement was
// cancelled, queues returns whose sweep landed, proposes reserve movements left without one, and walks every open
// proposal page by page, so a stuck one never hides the rest, closing it from what the chain shows. Closing changes
// the proposal, the movement and the payout in one transaction, each guarded on status, so it happens once.

package reserve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

// batch is how many rows one step of a round handles at most.
const batch = 50

// defaultSafeLookback is how many blocks back the worker searches for what used a Safe nonce, about four days on Base.
const defaultSafeLookback = 200_000

// logChunk is how many blocks one log query covers, below common RPC range limits.
const logChunk = 2_000

// These are the movement failure codes this worker writes.
const (
	failureRejected  = "reserve_rejected"
	failureSlotUsed  = "reserve_slot_used"
	failureAbandoned = "reserve_abandoned"
	failureSweep     = "sweep_failed"
)

// These are the topics of the Safe's ExecutionSuccess and ExecutionFailure events.
var (
	executionSuccess = crypto.Keccak256Hash([]byte("ExecutionSuccess(bytes32,uint256)"))
	executionFailure = crypto.Keccak256Hash([]byte("ExecutionFailure(bytes32,uint256)"))
)

// errStale means another replica moved the proposal first.
var errStale = errors.New("reserve: proposal already moved on")

// RunOnce does one round of the worker and returns how many proposals it changed.
func (s *Service) RunOnce(ctx context.Context) (int, error) {
	res, err := s.app.NewUpdate().Model((*model.ReserveProposal)(nil)).Set("status = ?", StatusVoid).Set("updated_at = now()").
		Where("status = ?", StatusPending).
		Where("movement_id in (select id from movement where status in ('cancelled','failed'))").Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("reserve: void cancelled proposals: %w", err)
	}
	voided, _ := res.RowsAffected()
	done := int(voided)
	if err := s.reproposeOrphans(ctx); err != nil {
		return done, err
	}
	var after *model.ReserveProposal
	for {
		var open []model.ReserveProposal
		q := s.app.NewSelect().Model(&open).Where("status in (?)", bun.List([]string{StatusPrepared, StatusExecuted, StatusAbandoned})).
			OrderExpr("created_at, id").Limit(batch)
		if after != nil {
			q = q.Where("(created_at, id) > (?, ?)", after.CreatedAt, after.ID)
		}
		if err := q.Scan(ctx); err != nil {
			return done, fmt.Errorf("reserve: list open proposals: %w", err)
		}
		for _, p := range open {
			changed, err := s.settle(ctx, p)
			if err != nil {
				s.log.Warn("reserve: proposal not settled", zap.Stringer("proposal_id", p.ID), zap.Error(err))
				continue
			}
			if changed {
				done++
			}
		}
		if len(open) < batch {
			return done, nil
		}
		after = &open[len(open)-1]
	}
}

// reproposeOrphans writes the proposal for queued reserve payouts and returns that have none, as after a crash or once a return's sweep lands.
func (s *Service) reproposeOrphans(ctx context.Context) error {
	if err := s.queueSweptReturns(ctx); err != nil {
		return err
	}
	var orphans []model.Movement
	err := s.app.NewSelect().Model(&orphans).
		Join("JOIN platform_wallet AS w ON w.id = movement.from_platform_wallet_id").
		Where("movement.kind in (?)", bun.List([]string{kindPayout, kindReturn})).
		Where("movement.status = 'queued'").Where("w.role = ?", roleReserve).
		Where("not exists (select 1 from reserve_proposal p where p.movement_id = movement.id)").
		Limit(batch).Scan(ctx)
	if err != nil {
		return fmt.Errorf("reserve: list unproposed movements: %w", err)
	}
	for _, mv := range orphans {
		if err := propose(ctx, s.app, mv); err != nil {
			s.log.Warn("reserve: movement not proposed", zap.Stringer("movement_id", mv.ID), zap.Error(err))
		}
	}
	return nil
}

// queueSweptReturns walks every waiting return page by page, so one stuck return never hides the rest.
func (s *Service) queueSweptReturns(ctx context.Context) error {
	var after *model.Movement
	for {
		var waiting []model.Movement
		q := s.app.NewSelect().Model(&waiting).Where("kind = ?", kindReturn).Where("status = 'requested'").
			OrderExpr("created_at, id").Limit(batch)
		if after != nil {
			q = q.Where("(created_at, id) > (?, ?)", after.CreatedAt, after.ID)
		}
		if err := q.Scan(ctx); err != nil {
			return fmt.Errorf("reserve: list waiting returns: %w", err)
		}
		for _, mv := range waiting {
			if err := s.queueSweptReturn(ctx, mv); err != nil {
				s.log.Warn("reserve: waiting return not moved", zap.Stringer("movement_id", mv.ID), zap.Error(err))
			}
		}
		if len(waiting) < batch {
			return nil
		}
		after = &waiting[len(waiting)-1]
	}
}

// queueSweptReturn queues one waiting return whose latest sweep attempt to the reserve completed, and fails it if that attempt failed.
func (s *Service) queueSweptReturn(ctx context.Context, mv model.Movement) error {
	var t model.OnchainTransfer
	if err := s.app.NewSelect().Model(&t).Where("id = ?", *mv.ReturnOnchainTransferID).Scan(ctx); err != nil {
		return fmt.Errorf("reserve: returned transfer: %w", err)
	}
	latest, attempts, err := transit.LatestSweep(ctx, s.app, transit.ReturnSweepKey(t))
	if err != nil {
		return fmt.Errorf("reserve: sweep of return %s: %w", mv.ID, err)
	}
	if attempts == 0 {
		return fmt.Errorf("reserve: return %s waits on a sweep that was never queued", mv.ID)
	}
	q := s.app.NewUpdate().Model((*model.Movement)(nil)).Set("updated_at = now()").
		Where("id = ?", mv.ID).Where("status = 'requested'")
	switch latest.Status {
	case transit.MovementCompleted:
		q = q.Set("status = 'queued'")
	case transit.MovementFailed, "cancelled":
		q = q.Set("status = 'failed'").Set("failure_code = ?", failureSweep)
	default:
		return nil
	}
	if _, err := q.Exec(ctx); err != nil {
		return fmt.Errorf("reserve: move waiting return %s: %w", mv.ID, err)
	}
	return nil
}

// settle reads one open proposal's state on chain and closes, voids or rewinds it; it reports whether anything changed.
func (s *Service) settle(ctx context.Context, p model.ReserveProposal) (bool, error) {
	plan, err := load(ctx, s.app, p.ID)
	if err != nil {
		return false, err
	}
	if p.SafeNonce == nil && p.SquadsIndex == nil {
		return s.finish(ctx, plan, StatusVoid, failureAbandoned, "abandoned before it was built")
	}
	switch plan.Reserve.Custody {
	case custodySafe:
		if p.Status == StatusExecuted {
			return s.settleSafe(ctx, plan)
		}
		return s.watchSafe(ctx, plan)
	case custodySquads:
		return s.settleSquads(ctx, plan)
	}
	return false, ErrUnknownCustody
}

// settleSafe checks the recorded execution: our ExecutionSuccess completes, our ExecutionFailure fails, anything else rewinds to prepared.
func (s *Service) settleSafe(ctx context.Context, plan Plan) (bool, error) {
	chain, ok := s.chains.EVM[plan.Proposal.ChainID]
	if !ok {
		return false, fmt.Errorf("%w: %s", ErrNoChainReader, plan.Proposal.ChainID)
	}
	receipt, err := chain.Receipt(ctx, common.HexToHash(*plan.Proposal.ExecutionTxHash))
	if errors.Is(err, evm.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	event := safeEvent(receipt.Logs, common.HexToAddress(*plan.Reserve.Address), common.HexToHash(*plan.Proposal.SafeTxHash))
	if receipt.Status != types.ReceiptStatusSuccessful || event == nil {
		return s.rewind(ctx, plan, "the recorded transaction did not execute this proposal")
	}
	deep, err := s.deepEnough(ctx, chain, plan.Proposal.ChainID, receipt)
	if err != nil || !deep {
		return false, err
	}
	if event.Topics[0] == executionFailure {
		return s.close(ctx, plan, false, "the Safe executed the transfer but it reverted")
	}
	return s.close(ctx, plan, true, "")
}

// safeEvent finds the reserve's ExecutionSuccess or ExecutionFailure for our hash among logs, with the hash indexed or in the data.
func safeEvent(logs []*types.Log, reserve common.Address, hash common.Hash) *types.Log {
	for _, l := range logs {
		if l.Address != reserve || len(l.Topics) == 0 || (l.Topics[0] != executionSuccess && l.Topics[0] != executionFailure) {
			continue
		}
		indexed := len(l.Topics) > 1 && l.Topics[1] == hash
		inData := len(l.Data) >= 32 && bytes.Equal(l.Data[:32], hash.Bytes())
		if indexed || inData {
			return l
		}
	}
	return nil
}

// watchSafe checks a prepared or abandoned Safe proposal once the Safe's nonce has moved past it: if our transaction
// used the nonce its execution is recorded for settleSafe, otherwise another transaction used it and the proposal is
// voided, releasing a payout behind it. When the chain's history since the proposal cannot be read, staff are told.
func (s *Service) watchSafe(ctx context.Context, plan Plan) (bool, error) {
	chain, ok := s.chains.EVM[plan.Proposal.ChainID]
	nonces, okNonce := s.chains.Safes[plan.Proposal.ChainID]
	if !ok || !okNonce {
		return false, fmt.Errorf("%w: %s", ErrNoChainReader, plan.Proposal.ChainID)
	}
	safeAddr := common.HexToAddress(*plan.Reserve.Address)
	next, err := nonces.Nonce(ctx, safeAddr)
	if err != nil {
		return false, fmt.Errorf("reserve: read Safe nonce: %w", err)
	}
	if next.Cmp(plan.Proposal.SafeNonce.BigInt()) <= 0 {
		return false, nil
	}
	found, covered, err := s.findExecution(ctx, chain, plan, safeAddr)
	if err != nil {
		return false, err
	}
	if found != nil {
		return s.markExecuted(ctx, plan, strings.ToLower(found.TxHash.Hex()))
	}
	if !covered {
		return false, s.alert(ctx, plan, AlertCannotProve, "the Safe nonce was used but the chain history since the proposal is out of reach; check it by hand")
	}
	code, alertCode := failureSlotUsed, AlertSlotUsed
	if plan.Proposal.Status == StatusAbandoned {
		code, alertCode = failureAbandoned, AlertAbandonReleased
	}
	changed, err := s.finish(ctx, plan, StatusVoid, code, "another transaction used the Safe nonce")
	if err != nil || !changed {
		return changed, err
	}
	return true, s.alert(ctx, plan, alertCode, fmt.Sprintf("Safe nonce %s was used by another transaction", plan.Proposal.SafeNonce))
}

// findExecution searches the Safe's execution events since the proposal was written for our hash; covered is false
// when blocks from before that moment lie beyond the lookback, so a missing event proves nothing.
func (s *Service) findExecution(ctx context.Context, chain EVMChain, plan Plan, safeAddr common.Address) (*types.Log, bool, error) {
	head, err := chain.Head(ctx)
	if err != nil {
		return nil, false, err
	}
	lookback := s.chains.SafeLookback
	if lookback == 0 {
		lookback = defaultSafeLookback
	}
	floor := uint64(0)
	if head.Number > lookback {
		floor = head.Number - lookback
	}
	since := uint64(max(plan.Proposal.CreatedAt.Add(-time.Minute).Unix(), 0))
	from, covered, err := evm.FirstBlockSince(ctx, chain, since, floor)
	if err != nil {
		return nil, false, err
	}
	q := ethereum.FilterQuery{Addresses: []common.Address{safeAddr}, Topics: [][]common.Hash{{executionSuccess, executionFailure}}}
	logs, err := evm.ScanLogs(ctx, chain, q, from, head.Number, logChunk)
	if err != nil {
		return nil, false, err
	}
	ptrs := make([]*types.Log, len(logs))
	for i := range logs {
		ptrs[i] = &logs[i]
	}
	return safeEvent(ptrs, safeAddr, common.HexToHash(*plan.Proposal.SafeTxHash)), covered, nil
}

// markExecuted records the transaction that executed a prepared or abandoned Safe proposal, for settleSafe to check;
// the cancel staff built for an abandoned one can no longer run at that nonce, so it is voided in the same transaction.
func (s *Service) markExecuted(ctx context.Context, plan Plan, txHash string) (bool, error) {
	changed := false
	err := s.app.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewUpdate().Model((*model.ReserveProposal)(nil)).Set("status = ?", StatusVoid).
			Set("failure_reason = 'the abandoned proposal executed first'").Set("updated_at = now()").
			Where("purpose = ?", PurposeCancel).Where("reference_id = ?", plan.Proposal.ID).Where("status = ?", StatusPrepared).Exec(ctx)
		if err != nil {
			return err
		}
		res, err := tx.NewUpdate().Model((*model.ReserveProposal)(nil)).
			Set("status = ?", StatusExecuted).Set("execution_tx_hash = ?", txHash).Set("updated_at = now()").
			Where("id = ?", plan.Proposal.ID).Where("status in (?)", bun.List([]string{StatusPrepared, StatusAbandoned})).Exec(ctx)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		changed = n == 1
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("reserve: record found execution: %w", err)
	}
	if !changed {
		return false, nil
	}
	if plan.Proposal.Status == StatusAbandoned {
		return true, s.alert(ctx, plan, AlertAbandonedRan, "the signers executed a proposal staff had abandoned, in "+txHash)
	}
	return true, nil
}

// alert logs a reserve transaction that needs a person and passes it to staff when an alerter is set.
func (s *Service) alert(ctx context.Context, plan Plan, code, detail string) error {
	s.log.Warn("reserve: proposal needs staff", zap.String("code", code), zap.Stringer("proposal_id", plan.Proposal.ID), zap.String("detail", detail))
	if s.alerts == nil {
		return nil
	}
	return s.alerts.ReserveProposal(ctx, Alert{
		Code: code, ProposalID: plan.Proposal.ID, ReserveID: plan.Reserve.ID, Purpose: plan.Proposal.Purpose, Detail: detail,
	})
}

// deepEnough reports whether a receipt has the confirmations its chain needs.
func (s *Service) deepEnough(ctx context.Context, chain EVMChain, chainID string, r *types.Receipt) (bool, error) {
	var need int
	if err := s.app.NewSelect().Table("chain").Column("confirmations_required").Where("id = ?", chainID).Scan(ctx, &need); err != nil {
		return false, fmt.Errorf("reserve: chain %s: %w", chainID, err)
	}
	head, err := chain.Head(ctx)
	if err != nil {
		return false, err
	}
	return head.Number+1 >= r.BlockNumber.Uint64()+uint64(max(need, 1)), nil
}

// settleSquads reads the accounts at our index. Approvals are copied; executed completes; rejected or cancelled fails,
// or releases an abandoned payout; an index another transaction took (a different vault message, or a vault
// transaction where a config change belongs), or one a config change made stale, voids it.
func (s *Service) settleSquads(ctx context.Context, plan Plan) (bool, error) {
	if s.chains.Solana == nil || s.chains.MultisigOf == nil || plan.Proposal.SquadsIndex == nil {
		return false, fmt.Errorf("%w: %s", ErrNoChainReader, plan.Proposal.ChainID)
	}
	multisig, err := s.chains.MultisigOf(plan.Reserve)
	if err != nil {
		return false, err
	}
	ms, err := squads.FetchMultisig(ctx, s.chains.Solana, multisig)
	if err != nil {
		return false, fmt.Errorf("reserve: read multisig: %w", err)
	}
	index := uint64(*plan.Proposal.SquadsIndex)
	if plan.Proposal.VaultMessage == nil {
		kind, err := squads.FetchTransactionKind(ctx, s.chains.Solana, multisig, index)
		if err != nil {
			return false, err
		}
		if kind == squads.TransactionVault || kind == squads.TransactionOther {
			return s.slotUsed(ctx, plan, "a vault transaction took the Squads index of a config change")
		}
	}
	if plan.Proposal.VaultMessage != nil {
		vtx, err := squads.FetchVaultTransaction(ctx, s.chains.Solana, multisig, index)
		switch {
		case errors.Is(err, squads.ErrNoAccount) && index <= ms.TransactionIndex:
			return s.slotUsed(ctx, plan, "another kind of transaction took the Squads index")
		case errors.Is(err, squads.ErrNoAccount):
			return s.staleOrWait(ctx, plan, ms, index)
		case err != nil:
			return false, err
		case !bytes.Equal(vtx.Message, plan.Proposal.VaultMessage):
			return s.slotUsed(ctx, plan, ErrWrongVaultTx.Error())
		}
	}
	prop, err := squads.FetchProposal(ctx, s.chains.Solana, multisig, index)
	if errors.Is(err, squads.ErrNoAccount) {
		return s.staleOrWait(ctx, plan, ms, index)
	}
	if err != nil {
		return false, err
	}
	for _, member := range prop.Approved {
		row := model.ReserveProposalSignature{ReserveProposalID: plan.Proposal.ID, SignerAddress: member.String()}
		if _, err := s.app.NewInsert().Model(&row).ExcludeColumn("created_at").On("conflict do nothing").Exec(ctx); err != nil {
			return false, fmt.Errorf("reserve: record approval: %w", err)
		}
	}
	switch prop.Status {
	case squads.ProposalExecuted:
		if plan.Proposal.Status == StatusAbandoned {
			if err := s.alert(ctx, plan, AlertAbandonedRan, "the members executed a proposal staff had abandoned"); err != nil {
				return false, err
			}
		}
		return s.close(ctx, plan, true, "")
	case squads.ProposalRejected, squads.ProposalCancelled:
		if plan.Proposal.Status == StatusAbandoned {
			return s.finish(ctx, plan, StatusVoid, failureAbandoned, "the members rejected or cancelled the abandoned proposal")
		}
		return s.close(ctx, plan, false, "the signers rejected or cancelled the proposal")
	}
	return s.staleOrWait(ctx, plan, ms, index)
}

// staleOrWait voids a proposal whose index a config change made stale, so it can never execute, and otherwise waits.
func (s *Service) staleOrWait(ctx context.Context, plan Plan, ms squads.Multisig, index uint64) (bool, error) {
	if index > ms.StaleTransactionIndex {
		return false, nil
	}
	return s.slotUsed(ctx, plan, "a config change made the Squads index stale")
}

// slotUsed voids a proposal that can no longer execute, releasing a payout behind it, and tells staff.
func (s *Service) slotUsed(ctx context.Context, plan Plan, reason string) (bool, error) {
	code, alertCode := failureSlotUsed, AlertSlotUsed
	if plan.Proposal.Status == StatusAbandoned {
		code, alertCode = failureAbandoned, AlertAbandonReleased
	}
	changed, err := s.finish(ctx, plan, StatusVoid, code, reason)
	if err != nil || !changed {
		return changed, err
	}
	return true, s.alert(ctx, plan, alertCode, reason)
}

// rewind sends a Safe proposal whose recorded execution was not ours back to prepared without its execution hash.
func (s *Service) rewind(ctx context.Context, plan Plan, reason string) (bool, error) {
	res, err := s.app.NewUpdate().Model((*model.ReserveProposal)(nil)).Set("failure_reason = ?", reason).Set("updated_at = now()").
		Set("status = ?", StatusPrepared).Set("execution_tx_hash = null").
		Where("id = ?", plan.Proposal.ID).Where("status = ?", plan.Proposal.Status).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("reserve: rewind proposal: %w", err)
	}
	s.log.Warn("reserve: proposal rewound", zap.Stringer("proposal_id", plan.Proposal.ID), zap.String("reason", reason))
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// closed tells the movement's owner how it ended: the payout service for a payout, the returned transfer for a return.
func (s *Service) closed(ctx context.Context, tx bun.Tx, mv model.Movement, ok bool) error {
	switch {
	case mv.Kind == kindReturn && ok:
		_, err := tx.NewUpdate().Table("onchain_transfer").Set("attribution = 'returned'").Set("updated_at = now()").
			Where("id = ?", *mv.ReturnOnchainTransferID).Where("attribution = 'unattributed'").Exec(ctx)
		return err
	case mv.Kind == kindReturn:
		return nil
	case ok:
		return s.payouts.MovementCompleted(ctx, tx, mv)
	}
	return s.payouts.MovementFailed(ctx, tx, mv)
}

// close completes or fails the proposal, its movement and its payout or returned transfer in one transaction.
func (s *Service) close(ctx context.Context, plan Plan, ok bool, reason string) (bool, error) {
	if ok {
		return s.finish(ctx, plan, StatusCompleted, "", "")
	}
	return s.finish(ctx, plan, StatusFailed, failureRejected, reason)
}

// finish closes the proposal with status and, when a movement is behind it, closes the movement the same way in one
// transaction: completed completes it, anything else fails it with code; what it held is released only when the
// movement itself moved, so it is released once.
func (s *Service) finish(ctx context.Context, plan Plan, status, code, reason string) (bool, error) {
	ok := status == StatusCompleted
	behind := plan.Proposal.Purpose == PurposePayout
	if behind && s.payouts == nil && plan.Movement.Kind == kindPayout {
		return false, errors.New("reserve: no payout completer is wired")
	}
	err := s.app.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		why := (*string)(nil)
		if !ok {
			why = &reason
		}
		res, err := tx.NewUpdate().Model((*model.ReserveProposal)(nil)).Set("status = ?", status).
			Set("failure_reason = ?", why).Set("updated_at = now()").
			Where("id = ?", plan.Proposal.ID).Where("status in (?)", bun.List([]string{StatusPrepared, StatusExecuted, StatusAbandoned})).Exec(ctx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errStale
		}
		if !behind {
			return nil
		}
		q := tx.NewUpdate().Model((*model.Movement)(nil)).Set("updated_at = now()").
			Where("id = ?", plan.Movement.ID).Where("status in ('queued','in_progress')")
		if ok {
			q = q.Set("status = 'completed'").Set("completed_at = now()")
		} else {
			q = q.Set("status = 'failed'").Set("failure_code = ?", code)
		}
		res, err = q.Exec(ctx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil
		}
		return s.closed(ctx, tx, plan.Movement, ok)
	})
	if errors.Is(err, errStale) {
		return false, nil
	}
	return err == nil, err
}
