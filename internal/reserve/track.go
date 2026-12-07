// Every reserve transaction we hand to the signers holds a slot, a Safe nonce or a Squads index, picked under a
// per-reserve advisory lock: a waiting change keeps its slot, anything new goes after the chain's next slot and every
// open one, so two waiting transactions never share one. Abandon keeps the slot: a Safe one gets a zero-value self-call
// at the same nonce, a Squads one is rejected, cancelled or replaced by a do-nothing transaction at its index, and the
// worker releases a payout only once the slot is used.

package reserve

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/ethereum/go-ethereum/common"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

// StatusAbandoned marks a proposal staff gave up on, waiting for its slot to be used.
const StatusAbandoned = "abandoned"

// These are what a reserve transaction is for.
const (
	PurposePayout        = "payout"
	PurposeSpendingLimit = "spending_limit"
	PurposeSignerChange  = "signer_change"
	PurposeCancel        = "cancel"
)

// These are the alert codes the worker raises about reserve transactions.
const (
	AlertSlotUsed        = "reserve.slot_used_by_other"
	AlertAbandonedRan    = "reserve.abandoned_executed"
	AlertCannotProve     = "reserve.slot_history_unreadable"
	AlertAbandonReleased = "reserve.abandoned_released"
)

var (
	ErrCannotAbandon  = httperror.Conflict("only a pending or prepared reserve proposal can be abandoned")
	ErrEarlierWaiting = httperror.Conflict("earlier Squads transactions must be created before this abandoned one can be stopped")
)

// openSlot lists the states that hold a nonce or index the signers may still use; an abandoned one keeps it until it is used.
var openSlot = []string{StatusPrepared, StatusExecuted, StatusAbandoned}

// Alert is one reserve transaction a person should look at.
type Alert struct {
	Code       string
	ProposalID uuid.UUID
	ReserveID  uuid.UUID
	Purpose    string
	Detail     string
}

// Alerter tells staff about a reserve transaction; *alert.Staff is one.
type Alerter interface {
	ReserveProposal(ctx context.Context, a Alert) error
}

// Tracked names a non-payout reserve transaction: which reserve, what it is for, and the row it is about.
type Tracked struct {
	Reserve     model.PlatformWallet
	Purpose     string
	ReferenceID uuid.UUID
}

// lockSlots takes the reserve's slot lock for the rest of the transaction.
func lockSlots(ctx context.Context, tx bun.Tx, reserveID uuid.UUID) error {
	if err := lock.AdvisoryXact(ctx, tx, "reserve:slots:"+reserveID.String()); err != nil {
		return fmt.Errorf("reserve: lock slots: %w", err)
	}
	return nil
}

// highestOpen returns the highest Safe nonce or Squads index still open on a reserve, or nil when none is.
func highestOpen(ctx context.Context, tx bun.Tx, reserveID uuid.UUID, column string) (*big.Int, error) {
	var top sql.NullString
	err := tx.NewSelect().Model((*model.ReserveProposal)(nil)).ColumnExpr("max(?)", bun.Ident(column)).
		Where("platform_wallet_id = ?", reserveID).Where("status in (?)", bun.List(openSlot)).Scan(ctx, &top)
	if err != nil {
		return nil, fmt.Errorf("reserve: highest open %s: %w", column, err)
	}
	if !top.Valid {
		return nil, nil
	}
	n, ok := new(big.Int).SetString(top.String, 10)
	if !ok {
		return nil, fmt.Errorf("reserve: bad %s %q", column, top.String)
	}
	return n, nil
}

// nextSlot is the first slot at or after next that is above every open one.
func nextSlot(ctx context.Context, tx bun.Tx, reserveID uuid.UUID, column string, next *big.Int) (*big.Int, error) {
	top, err := highestOpen(ctx, tx, reserveID, column)
	if err != nil {
		return nil, err
	}
	if top != nil && top.Cmp(next) >= 0 {
		return new(big.Int).Add(top, big.NewInt(1)), nil
	}
	return new(big.Int).Set(next), nil
}

// waiting returns the prepared row for the same change, if there is one.
func waiting(ctx context.Context, tx bun.IDB, t Tracked) (*model.ReserveProposal, error) {
	var row model.ReserveProposal
	err := tx.NewSelect().Model(&row).
		Where("platform_wallet_id = ?", t.Reserve.ID).Where("purpose = ?", t.Purpose).Where("reference_id = ?", t.ReferenceID).
		Where("status = ?", StatusPrepared).OrderExpr("created_at DESC").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reserve: read tracked %s: %w", t.Purpose, err)
	}
	return &row, nil
}

// TrackSafe picks and records the nonce for a Safe change, and build makes the transaction at it; a change already waiting keeps its nonce, so repeats are safe.
func TrackSafe(ctx context.Context, db bun.IDB, t Tracked, chainNonce *big.Int, build func(nonce *big.Int) (string, error)) (*big.Int, error) {
	var nonce *big.Int
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSlots(ctx, tx, t.Reserve.ID); err != nil {
			return err
		}
		same, err := waiting(ctx, tx, t)
		if err != nil {
			return err
		}
		if same != nil && same.SafeNonce != nil && same.SafeNonce.BigInt().Cmp(chainNonce) >= 0 {
			nonce = same.SafeNonce.BigInt()
		} else if nonce, err = nextSlot(ctx, tx, t.Reserve.ID, "safe_nonce", chainNonce); err != nil {
			return err
		}
		hash, err := build(nonce)
		if err != nil {
			return err
		}
		hash = strings.ToLower(hash)
		if same != nil && same.SafeTxHash != nil && *same.SafeTxHash == hash {
			return nil
		}
		if same != nil {
			if err := replaced(ctx, tx, same.ID); err != nil {
				return err
			}
		}
		n := model.MustAmount(nonce.String())
		return insertTracked(ctx, tx, t, &n, &hash, nil)
	})
	return nonce, err
}

// OnChain reports whether our config transaction still stands at an index the chain has reached.
type OnChain func(ctx context.Context, index uint64) (bool, error)

// TrackSquads picks and records the index for a Squads config transaction, keeping a waiting change's index; created says it is already on chain.
func TrackSquads(ctx context.Context, db bun.IDB, t Tracked, chainIndex uint64, onChain OnChain) (index uint64, created bool, err error) {
	var standing *uuid.UUID
	if before, err := waiting(ctx, db, t); err != nil {
		return 0, false, err
	} else if before != nil && before.SquadsIndex != nil && uint64(*before.SquadsIndex) <= chainIndex {
		ours, err := onChain(ctx, uint64(*before.SquadsIndex))
		if err != nil {
			return 0, false, err
		}
		if ours {
			standing = &before.ID
		}
	}
	err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSlots(ctx, tx, t.Reserve.ID); err != nil {
			return err
		}
		same, err := waiting(ctx, tx, t)
		if err != nil {
			return err
		}
		if same != nil && same.SquadsIndex != nil && uint64(*same.SquadsIndex) > chainIndex {
			index = uint64(*same.SquadsIndex)
			return nil
		}
		if same != nil && same.SquadsIndex != nil && standing != nil && *standing == same.ID {
			index, created = uint64(*same.SquadsIndex), true
			return nil
		}
		if same != nil {
			if err := replaced(ctx, tx, same.ID); err != nil {
				return err
			}
		}
		next, err := nextSlot(ctx, tx, t.Reserve.ID, "squads_index", new(big.Int).SetUint64(chainIndex+1))
		if err != nil {
			return err
		}
		index = next.Uint64()
		i := int64(index)
		return insertTracked(ctx, tx, t, nil, nil, &i)
	})
	return index, created, err
}

// replaced voids a waiting row that a rebuilt transaction takes over from.
func replaced(ctx context.Context, tx bun.Tx, id uuid.UUID) error {
	_, err := tx.NewUpdate().Model((*model.ReserveProposal)(nil)).Set("status = ?", StatusVoid).
		Set("failure_reason = 'replaced by a rebuilt transaction'").Set("updated_at = now()").
		Where("id = ?", id).Where("status = ?", StatusPrepared).Exec(ctx)
	if err != nil {
		return fmt.Errorf("reserve: replace tracked row: %w", err)
	}
	return nil
}

// insertTracked writes a prepared non-payout row at its slot.
func insertTracked(ctx context.Context, tx bun.Tx, t Tracked, nonce *model.Amount, hash *string, index *int64) error {
	ref := t.ReferenceID
	row := model.ReserveProposal{
		PlatformWalletID: t.Reserve.ID, ChainID: t.Reserve.ChainID, Status: StatusPrepared, Purpose: t.Purpose,
		ReferenceID: &ref, SafeNonce: nonce, SafeTxHash: hash, SquadsIndex: index,
	}
	_, err := tx.NewInsert().Model(&row).ExcludeColumn("created_at", "updated_at").On("conflict do nothing").Exec(ctx)
	if err != nil {
		return store.Wrap(err)
	}
	return nil
}

// cancelTransaction is the zero-value call from the Safe to itself at nonce: executing it uses the nonce and moves nothing.
func cancelTransaction(safeAddr common.Address, nonce *big.Int) safe.Transaction {
	return safe.Transaction{To: safeAddr, Value: big.NewInt(0), Nonce: nonce}
}

// Abandon gives up on a stuck proposal: pending ones are released, prepared Safe ones get a cancel at the same nonce, prepared Squads ones await the members; repeats change nothing.
func (s *Service) Abandon(ctx context.Context, actor audit.Actor, id uuid.UUID) (Plan, error) {
	plan, err := load(ctx, s.platform, id)
	if err != nil {
		return plan, err
	}
	if plan.Proposal.Status == StatusAbandoned {
		return plan, nil
	}
	if plan.Proposal.Status != StatusPending && plan.Proposal.Status != StatusPrepared {
		return plan, ErrCannotAbandon
	}
	err = s.platform.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSlots(ctx, tx, plan.Reserve.ID); err != nil {
			return err
		}
		res, err := tx.NewUpdate().Model((*model.ReserveProposal)(nil)).Set("status = ?", StatusAbandoned).
			Set("failure_reason = 'abandoned by staff'").Set("updated_at = now()").
			Where("id = ?", id).Where("status = ?", plan.Proposal.Status).Exec(ctx)
		if err != nil {
			return store.Wrap(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrCannotAbandon
		}
		details := map[string]any{"purpose": plan.Proposal.Purpose, "movement_id": plan.Proposal.MovementID}
		if cancel, err := s.cancelRow(plan); err != nil {
			return err
		} else if cancel != nil {
			if _, err := tx.NewInsert().Model(cancel).ExcludeColumn("created_at", "updated_at").Exec(ctx); err != nil {
				return store.Wrap(err)
			}
			details["cancel_safe_tx_hash"] = cancel.SafeTxHash
		}
		return audit.Record(ctx, tx, audit.Platform(actor, "reserve.proposal_abandoned", targetProposal, id.String()).With(nil, details))
	})
	if err != nil && !errors.Is(err, ErrCannotAbandon) {
		return plan, err
	}
	again, lerr := load(ctx, s.platform, id)
	if lerr != nil {
		return again, lerr
	}
	if err != nil && again.Proposal.Status != StatusAbandoned {
		return again, err
	}
	return again, nil
}

// cancelRow builds the prepared cancel for an abandoned Safe proposal that holds a nonce, or nil when none is needed.
func (s *Service) cancelRow(plan Plan) (*model.ReserveProposal, error) {
	p := plan.Proposal
	if plan.Reserve.Custody != custodySafe || p.SafeNonce == nil || p.Purpose == PurposeCancel || p.Status != StatusPrepared {
		return nil, nil
	}
	chainID, ok := s.chains.EVMIDs[p.ChainID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoChainReader, p.ChainID)
	}
	safeAddr := common.HexToAddress(*plan.Reserve.Address)
	hash := strings.ToLower(cancelTransaction(safeAddr, p.SafeNonce.BigInt()).Hash(chainID, safeAddr).Hex())
	ref := p.ID
	nonce := *p.SafeNonce
	return &model.ReserveProposal{
		PlatformWalletID: p.PlatformWalletID, ChainID: p.ChainID, Status: StatusPrepared, Purpose: PurposeCancel,
		ReferenceID: &ref, SafeNonce: &nonce, SafeTxHash: &hash,
	}, nil
}

// AbandonInstructions returns, from the chain, what a Squads member signs to stop an abandoned proposal, nothing once its index is used, or ErrEarlierWaiting.
func (s *Service) AbandonInstructions(ctx context.Context, plan Plan, member string) ([]sol.Instruction, error) {
	if plan.Proposal.SquadsIndex == nil || plan.Proposal.Status != StatusAbandoned || s.chains.MultisigOf == nil || s.chains.Solana == nil {
		return nil, ErrNotPrepared
	}
	key, err := sol.PublicKeyFromBase58(member)
	if err != nil {
		return nil, ErrNotSigner
	}
	multisig, err := s.chains.MultisigOf(plan.Reserve)
	if err != nil {
		return nil, err
	}
	index := uint64(*plan.Proposal.SquadsIndex)
	memo := "abandon " + plan.Proposal.ID.String()
	ours, err := s.oursAt(ctx, plan, multisig, index)
	if err != nil {
		return nil, err
	}
	if !ours {
		return s.useIndex(ctx, multisig, index, key, memo)
	}
	prop, err := squads.FetchProposal(ctx, s.chains.Solana, multisig, index)
	switch {
	case errors.Is(err, squads.ErrNoAccount):
		return []sol.Instruction{
			squads.NewProposalCreate(multisig, index, key, key),
			squads.NewProposalReject(multisig, index, key, memo),
		}, nil
	case err != nil:
		return nil, err
	case prop.Status == squads.ProposalActive:
		return []sol.Instruction{squads.NewProposalReject(multisig, index, key, memo)}, nil
	case prop.Status == squads.ProposalApproved:
		return []sol.Instruction{squads.NewProposalCancel(multisig, index, key, memo)}, nil
	}
	return nil, nil
}

// useIndex returns a do-nothing vault transaction at index when it is next, nothing when it is used, and ErrEarlierWaiting while earlier indexes are free.
func (s *Service) useIndex(ctx context.Context, multisig sol.PublicKey, index uint64, key sol.PublicKey, memo string) ([]sol.Instruction, error) {
	ms, err := squads.FetchMultisig(ctx, s.chains.Solana, multisig)
	if err != nil {
		return nil, fmt.Errorf("reserve: read multisig: %w", err)
	}
	switch {
	case index <= ms.TransactionIndex:
		return nil, nil
	case index > ms.TransactionIndex+1:
		return nil, ErrEarlierWaiting
	}
	empty, _, err := squads.CompileVaultMessage(squads.VaultPDA(multisig, 0), nil)
	if err != nil {
		return nil, err
	}
	return []sol.Instruction{squads.NewVaultTransactionCreate(multisig, index, 0, key, key, empty, memo)}, nil
}

// oursAt reports whether the transaction at index is the proposal's own: our vault message for a payout, or a config transaction for a config change.
func (s *Service) oursAt(ctx context.Context, plan Plan, multisig sol.PublicKey, index uint64) (bool, error) {
	if plan.Proposal.VaultMessage == nil {
		kind, err := squads.FetchTransactionKind(ctx, s.chains.Solana, multisig, index)
		return kind == squads.TransactionConfig, err
	}
	vtx, err := squads.FetchVaultTransaction(ctx, s.chains.Solana, multisig, index)
	switch {
	case errors.Is(err, squads.ErrNoAccount), errors.Is(err, squads.ErrWrongAccount):
		return false, nil
	case err != nil:
		return false, err
	}
	return bytes.Equal(vtx.Message, plan.Proposal.VaultMessage), nil
}
