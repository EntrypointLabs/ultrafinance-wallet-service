// Staff steps on a uf_platform connection. Prepare reads the Safe nonce or the Squads index first, then in one
// transaction re-checks the proposal is pending and the signing gate passes before storing the built transaction.
// AddSignature checks a Safe signature against the stored hash and the reserve's active signers; RecordExecution
// stores the transaction that executed a Safe proposal for the worker to check. Every write is guarded on status.

package reserve

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/ethereum/go-ethereum/common"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

// targetProposal names a proposal in audit events.
const targetProposal = "reserve_proposal"

// Plan is a proposal with its reserve and, when a movement is behind it, everything it pays: the movement, the asset and the destination address.
type Plan struct {
	Proposal    model.ReserveProposal
	Movement    model.Movement
	Reserve     model.PlatformWallet
	Asset       model.Asset
	Destination string
	Family      string
	Signatures  []model.ReserveProposalSignature
}

// load reads a proposal, its reserve and, when a movement is behind it, what it pays through db.
func load(ctx context.Context, db bun.IDB, id uuid.UUID) (Plan, error) {
	var p Plan
	if err := db.NewSelect().Model(&p.Proposal).Where("id = ?", id).Scan(ctx); err != nil {
		return p, store.Wrap(err)
	}
	if err := db.NewSelect().Model(&p.Reserve).Where("id = ?", p.Proposal.PlatformWalletID).Scan(ctx); err != nil {
		return p, fmt.Errorf("reserve: wallet: %w", err)
	}
	if p.Reserve.Address == nil {
		return p, fmt.Errorf("reserve: proposal %s is on a reserve with no address", p.Proposal.ID)
	}
	if err := db.NewSelect().Table("chain").Column("family").Where("id = ?", p.Proposal.ChainID).Scan(ctx, &p.Family); err != nil {
		return p, fmt.Errorf("reserve: chain: %w", err)
	}
	if p.Proposal.Purpose == PurposePayout {
		if err := db.NewSelect().Model(&p.Movement).Where("id = ?", p.Proposal.MovementID).Scan(ctx); err != nil {
			return p, fmt.Errorf("reserve: movement: %w", err)
		}
		if err := db.NewSelect().Model(&p.Asset).Where("id = ?", p.Movement.AssetID).Scan(ctx); err != nil {
			return p, fmt.Errorf("reserve: asset: %w", err)
		}
		dest, err := destination(ctx, db, p)
		if err != nil {
			return p, err
		}
		p.Destination = dest
	}
	err := db.NewSelect().Model(&p.Signatures).Where("reserve_proposal_id = ?", id).OrderExpr("created_at, signer_address").Scan(ctx)
	return p, err
}

// destination returns where a proposal pays: the payout destination, or the sender of the transfer being returned.
func destination(ctx context.Context, db bun.IDB, p Plan) (string, error) {
	mv := p.Movement
	var address string
	switch {
	case mv.Kind == kindPayout && mv.AppID != nil && mv.ToPayoutDestinationID != nil:
		err := db.NewSelect().Table("payout_destination").Column("address").
			Where("app_id = ?", *mv.AppID).Where("id = ?", *mv.ToPayoutDestinationID).Scan(ctx, &address)
		if err != nil {
			return "", fmt.Errorf("reserve: destination: %w", err)
		}
		return address, nil
	case mv.Kind == kindReturn && mv.ReturnOnchainTransferID != nil && mv.ToExternalAddress != nil:
		err := db.NewSelect().Table("onchain_transfer").Column("from_address").
			Where("id = ?", *mv.ReturnOnchainTransferID).Scan(ctx, &address)
		if err != nil {
			return "", fmt.Errorf("reserve: returned transfer: %w", err)
		}
		if address != *mv.ToExternalAddress {
			return "", fmt.Errorf("reserve: proposal %s would return coins to someone other than their sender", p.Proposal.ID)
		}
		return address, nil
	}
	return "", fmt.Errorf("reserve: proposal %s pays neither a payout destination nor a returned sender", p.Proposal.ID)
}

// Get returns a proposal with what it pays.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (Plan, error) {
	return load(ctx, s.platform, id)
}

// List returns proposals newest first, optionally only those with one status.
func (s *Service) List(ctx context.Context, status string, page store.Page) ([]model.ReserveProposal, error) {
	var rows []model.ReserveProposal
	q := s.platform.NewSelect().Model(&rows).OrderExpr("id DESC").Limit(int64(page.Limit + 1))
	if status != "" {
		q = q.Where("status = ?", status)
	}
	if page.After != uuid.Nil {
		q = q.Where("id < ?", page.After)
	}
	return rows, q.Scan(ctx)
}

// built is what Prepare stores for one chain, and the chain's own next nonce or index it was built from.
type built struct {
	safeNonce    *model.Amount
	safeTxHash   *string
	squadsIndex  *int64
	vaultMessage []byte
	chainNext    *big.Int
}

// place puts a built proposal at the first slot from the chain's next one that no other waiting transaction holds, under the reserve's slot lock.
func (s *Service) place(ctx context.Context, tx bun.Tx, plan Plan, b *built) error {
	if err := lockSlots(ctx, tx, plan.Reserve.ID); err != nil {
		return err
	}
	if plan.Reserve.Custody == custodySafe {
		next, err := nextSlot(ctx, tx, plan.Reserve.ID, "safe_nonce", b.chainNext)
		if err != nil {
			return err
		}
		nonce := model.MustAmount(next.String())
		_, hash, err := s.safeHash(plan, nonce)
		if err != nil {
			return err
		}
		h := strings.ToLower(hash.Hex())
		b.safeNonce, b.safeTxHash = &nonce, &h
		return nil
	}
	next, err := nextSlot(ctx, tx, plan.Reserve.ID, "squads_index", b.chainNext)
	if err != nil {
		return err
	}
	index := next.Int64()
	b.squadsIndex = &index
	return nil
}

// Prepare builds the proposal's transaction at the reserve's next nonce or index and stores it; proposer is the Squads member who will create it on chain.
func (s *Service) Prepare(ctx context.Context, actor audit.Actor, staff, id uuid.UUID, proposer string) (Plan, error) {
	plan, err := load(ctx, s.platform, id)
	if err != nil {
		return plan, err
	}
	if plan.Proposal.Status != StatusPending || plan.Proposal.Purpose != PurposePayout {
		if plan.Proposal.Status == StatusPrepared || plan.Proposal.Status == StatusExecuted {
			return plan, nil
		}
		return plan, ErrNotPending
	}
	var b built
	switch plan.Reserve.Custody {
	case custodySafe:
		b, err = s.buildSafe(ctx, plan)
	case custodySquads:
		b, err = s.buildSquads(ctx, plan, proposer)
	default:
		err = ErrUnknownCustody
	}
	if err != nil {
		return plan, err
	}
	err = s.platform.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := s.gateCheck(ctx, tx, plan); err != nil {
			return err
		}
		if err := s.place(ctx, tx, plan, &b); err != nil {
			return err
		}
		res, err := tx.NewUpdate().Model((*model.ReserveProposal)(nil)).
			Set("status = ?", StatusPrepared).Set("safe_nonce = ?", b.safeNonce).Set("safe_tx_hash = ?", b.safeTxHash).
			Set("squads_index = ?", b.squadsIndex).Set("vault_message = ?", b.vaultMessage).Set("prepared_by = ?", staff).
			Set("updated_at = now()").
			Where("id = ?", id).Where("status = ?", StatusPending).Exec(ctx)
		if err != nil {
			return store.Wrap(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrNotPending
		}
		event := audit.Platform(actor, "reserve.proposal_prepared", targetProposal, id.String()).With(nil, map[string]any{
			"safe_tx_hash": b.safeTxHash, "squads_index": b.squadsIndex, "movement_id": plan.Movement.ID,
		})
		return audit.Record(ctx, tx, event)
	})
	if errors.Is(err, ErrNotPending) {
		return s.preparedElsewhere(ctx, id)
	}
	if err != nil {
		return plan, err
	}
	return load(ctx, s.platform, id)
}

// preparedElsewhere returns a proposal another replica prepared while this one was building it, and refuses any other state.
func (s *Service) preparedElsewhere(ctx context.Context, id uuid.UUID) (Plan, error) {
	plan, err := load(ctx, s.platform, id)
	if err != nil {
		return plan, err
	}
	if plan.Proposal.Status != StatusPrepared && plan.Proposal.Status != StatusExecuted {
		return plan, ErrNotPending
	}
	return plan, nil
}

// gateCheck runs the signing gate for the reserve inside the preparing transaction: open movement, active wallet, no mismatch, usable destination, and for a return a transfer still unattributed and unclaimed.
func (s *Service) gateCheck(ctx context.Context, tx bun.Tx, plan Plan) error {
	if plan.Movement.Kind == kindReturn && plan.Movement.ReturnOnchainTransferID != nil {
		if err := transit.StillReturnable(ctx, tx, *plan.Movement.ReturnOnchainTransferID); err != nil {
			return err
		}
	}
	from, err := signing.Sender(ctx, tx, plan.Movement)
	if err != nil {
		return err
	}
	leg := model.MovementLeg{MovementID: plan.Movement.ID, ChainID: plan.Proposal.ChainID}
	return s.gate.Check(ctx, tx, plan.Movement, leg, from, false)
}

// safeTransaction is the SafeTx a proposal stands for at nonce: for a movement an ERC-20 transfer of its amount to
// the destination, for a cancel a zero-value call from the Safe to itself; other changes are built by platform setup.
func safeTransaction(plan Plan, nonce model.Amount) (safe.Transaction, error) {
	switch plan.Proposal.Purpose {
	case PurposeCancel:
		return cancelTransaction(common.HexToAddress(*plan.Reserve.Address), nonce.BigInt()), nil
	case PurposePayout:
	default:
		return safe.Transaction{}, fmt.Errorf("%w: %s", ErrNotRebuildable, plan.Proposal.Purpose)
	}
	if plan.Asset.ContractAddress == nil || !common.IsHexAddress(plan.Destination) {
		return safe.Transaction{}, fmt.Errorf("reserve: proposal %s has no token or EVM destination", plan.Proposal.ID)
	}
	data, err := evm.ERC20TransferData(common.HexToAddress(plan.Destination), plan.Movement.Amount.BigInt())
	if err != nil {
		return safe.Transaction{}, err
	}
	return safe.Transaction{To: common.HexToAddress(*plan.Asset.ContractAddress), Data: data, Nonce: nonce.BigInt()}, nil
}

// rebuildable reports whether this service can rebuild the proposal's transaction: a movement's transfer or a cancel.
func rebuildable(plan Plan) bool {
	return plan.Proposal.Purpose == PurposePayout || plan.Proposal.Purpose == PurposeCancel
}

// safeHash returns the SafeTx and its hash for a proposal at nonce.
func (s *Service) safeHash(plan Plan, nonce model.Amount) (safe.Transaction, common.Hash, error) {
	tx, err := safeTransaction(plan, nonce)
	if err != nil {
		return tx, common.Hash{}, err
	}
	chainID, ok := s.chains.EVMIDs[plan.Proposal.ChainID]
	if !ok {
		return tx, common.Hash{}, fmt.Errorf("%w: %s", ErrNoChainReader, plan.Proposal.ChainID)
	}
	return tx, tx.Hash(chainID, common.HexToAddress(*plan.Reserve.Address)), nil
}

// buildSafe reads the Safe's nonce and checks the transfer can be built; place picks the nonce it goes at.
func (s *Service) buildSafe(ctx context.Context, plan Plan) (built, error) {
	reader, ok := s.chains.Safes[plan.Proposal.ChainID]
	if !ok {
		return built{}, fmt.Errorf("%w: %s", ErrNoChainReader, plan.Proposal.ChainID)
	}
	n, err := reader.Nonce(ctx, common.HexToAddress(*plan.Reserve.Address))
	if err != nil {
		return built{}, fmt.Errorf("reserve: read Safe nonce: %w", err)
	}
	if _, _, err := s.safeHash(plan, model.MustAmount(n.String())); err != nil {
		return built{}, err
	}
	return built{chainNext: n}, nil
}

// buildSquads reads the multisig's next index and compiles the vault transfer the proposer will create; place picks the index.
func (s *Service) buildSquads(ctx context.Context, plan Plan, proposer string) (built, error) {
	if s.chains.Solana == nil || s.chains.MultisigOf == nil {
		return built{}, fmt.Errorf("%w: %s", ErrNoChainReader, plan.Proposal.ChainID)
	}
	if err := s.activeSigner(ctx, s.platform, plan, proposer); err != nil {
		return built{}, err
	}
	multisig, err := s.chains.MultisigOf(plan.Reserve)
	if err != nil {
		return built{}, err
	}
	ms, err := squads.FetchMultisig(ctx, s.chains.Solana, multisig)
	if err != nil {
		return built{}, fmt.Errorf("reserve: read multisig: %w", err)
	}
	msg, err := vaultMessage(plan, multisig)
	if err != nil {
		return built{}, err
	}
	return built{vaultMessage: msg, chainNext: new(big.Int).SetUint64(ms.TransactionIndex + 1)}, nil
}

// vaultMessage compiles the transfer from the reserve's vault to the destination.
func vaultMessage(plan Plan, multisig sol.PublicKey) ([]byte, error) {
	vault := squads.VaultPDA(multisig, 0)
	if vault.String() != *plan.Reserve.Address || plan.Asset.ContractAddress == nil {
		return nil, fmt.Errorf("reserve: reserve %s is not vault 0 of its multisig or the asset has no mint", plan.Reserve.ID)
	}
	ixs, err := solana.TransferInstructions(solana.Transfer{
		FeePayer: vault.String(), FromOwner: vault.String(), ToOwner: plan.Destination, Mint: *plan.Asset.ContractAddress,
		Amount: plan.Movement.Amount.BigInt().Uint64(), Decimals: uint8(plan.Asset.Decimals), TokenProgram: sol.TokenProgramID.String(),
	})
	if err != nil {
		return nil, err
	}
	msg, _, err := squads.CompileVaultMessage(vault, ixs)
	return msg, err
}

// SquadsInstructions returns the two instructions the proposer signs to create the vault transaction and open voting.
func (s *Service) SquadsInstructions(plan Plan, proposer string) ([]sol.Instruction, error) {
	if plan.Proposal.SquadsIndex == nil || plan.Proposal.VaultMessage == nil {
		return nil, ErrNotPrepared
	}
	member, err := sol.PublicKeyFromBase58(proposer)
	if err != nil {
		return nil, ErrNotSigner
	}
	multisig, err := s.chains.MultisigOf(plan.Reserve)
	if err != nil {
		return nil, err
	}
	index := uint64(*plan.Proposal.SquadsIndex)
	return []sol.Instruction{
		squads.NewVaultTransactionCreate(multisig, index, 0, member, member, plan.Proposal.VaultMessage, "payout "+plan.Movement.ID.String()),
		squads.NewProposalCreate(multisig, index, member, member),
	}, nil
}

// activeSigner refuses an address that is not an active signer of the plan's reserve.
func (s *Service) activeSigner(ctx context.Context, db bun.IDB, plan Plan, address string) error {
	var signers []model.PlatformWalletSigner
	err := db.NewSelect().Model(&signers).Where("platform_wallet_id = ?", plan.Reserve.ID).Where("status = 'active'").Scan(ctx)
	if err != nil {
		return fmt.Errorf("reserve: read signers: %w", err)
	}
	for _, sg := range signers {
		if sg.SignerAddress == address || (plan.Family == familyEVM && strings.EqualFold(sg.SignerAddress, address)) {
			return nil
		}
	}
	return ErrNotSigner
}

// AddSignature checks one signer's signature over a prepared Safe proposal's hash and stores it once.
func (s *Service) AddSignature(ctx context.Context, actor audit.Actor, id uuid.UUID, signer, signatureHex string) (Plan, error) {
	plan, err := load(ctx, s.platform, id)
	if err != nil {
		return plan, err
	}
	if plan.Reserve.Custody != custodySafe {
		return plan, ErrWrongChain
	}
	if plan.Proposal.Status != StatusPrepared || plan.Proposal.SafeTxHash == nil {
		return plan, ErrNotPrepared
	}
	if err := s.activeSigner(ctx, s.platform, plan, signer); err != nil {
		return plan, err
	}
	sig, err := hex.DecodeString(strings.TrimPrefix(signatureHex, "0x"))
	if err != nil || !common.IsHexAddress(signer) {
		return plan, ErrBadSignature.Wrap(safe.ErrBadSignature)
	}
	if err := safe.VerifySignature(common.HexToHash(*plan.Proposal.SafeTxHash), safe.Signature{Signer: common.HexToAddress(signer), Bytes: sig}); err != nil {
		return plan, ErrBadSignature.Wrap(err)
	}
	row := model.ReserveProposalSignature{ReserveProposalID: id, SignerAddress: strings.ToLower(signer), Signature: sig}
	err = s.platform.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.NewInsert().Model(&row).ExcludeColumn("created_at").On("conflict do nothing").Exec(ctx)
		if err != nil {
			return store.Wrap(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return audit.Record(ctx, tx, audit.Platform(actor, "reserve.signature_added", targetProposal, id.String()).With(nil, map[string]any{"signer": row.SignerAddress}))
	})
	if err != nil {
		return plan, err
	}
	return load(ctx, s.platform, id)
}

// ExecData returns the execTransaction calldata for a prepared Safe proposal once enough signers have signed, or nil before that.
func (s *Service) ExecData(plan Plan) ([]byte, error) {
	if plan.Reserve.Custody != custodySafe || plan.Proposal.SafeNonce == nil || plan.Reserve.Threshold == nil || !rebuildable(plan) {
		return nil, nil
	}
	if len(plan.Signatures) < int(*plan.Reserve.Threshold) {
		return nil, nil
	}
	tx, hash, err := s.safeHash(plan, *plan.Proposal.SafeNonce)
	if err != nil {
		return nil, err
	}
	sigs := make([]safe.Signature, 0, len(plan.Signatures))
	for _, sg := range plan.Signatures {
		sigs = append(sigs, safe.Signature{Signer: common.HexToAddress(sg.SignerAddress), Bytes: sg.Signature})
	}
	packed, err := safe.PackSignatures(hash, uint64(*plan.Reserve.Threshold), sigs)
	if err != nil {
		return nil, err
	}
	return safe.ExecTransactionData(tx, packed)
}

// RecordExecution stores the transaction that executed a prepared Safe proposal; recording the same one again changes nothing.
func (s *Service) RecordExecution(ctx context.Context, actor audit.Actor, id uuid.UUID, txHash string) (Plan, error) {
	plan, err := load(ctx, s.platform, id)
	if err != nil {
		return plan, err
	}
	if plan.Reserve.Custody != custodySafe {
		return plan, ErrWrongChain
	}
	hash := strings.ToLower(txHash)
	if plan.Proposal.ExecutionTxHash != nil {
		if *plan.Proposal.ExecutionTxHash == hash {
			return plan, nil
		}
		return plan, ErrOtherExecution
	}
	err = s.platform.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.NewUpdate().Model((*model.ReserveProposal)(nil)).
			Set("status = ?", StatusExecuted).Set("execution_tx_hash = ?", hash).Set("updated_at = now()").
			Where("id = ?", id).Where("status = ?", StatusPrepared).Exec(ctx)
		if err != nil {
			return store.Wrap(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrNotPrepared
		}
		return audit.Record(ctx, tx, audit.Platform(actor, "reserve.execution_recorded", targetProposal, id.String()).With(nil, map[string]any{"tx_hash": hash}))
	})
	if err != nil {
		return plan, err
	}
	return load(ctx, s.platform, id)
}
