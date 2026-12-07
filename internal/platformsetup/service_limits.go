// Spending limits and float rules. A spending limit is stored as proposed and returned with the reserve
// transaction that adds it on chain: a Safe Allowance Module setup for the Safe signers, or a Squads config
// transaction and proposal for the Squads members. Sync reads the chain and makes the limit active only when
// the chain holds exactly the stored amount and period for that till; an active limit that differs gets a drift
// stamp. Float rules are upserts on till and asset.

package platformsetup

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	proposals "github.com/EntrypointLabs/ultrafinance-wallet-service/internal/reserve"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

var (
	errNotTill         = httperror.NotFound("till not found")
	errLimitDiffers    = httperror.Conflict("a live spending limit for this till and asset has a different amount or period")
	errBadSafePeriod   = httperror.BadRequest("a Safe allowance period must be whole minutes, at most 65535 minutes")
	errBadSquadPeriod  = httperror.BadRequest("a Squads spending limit period must be one day, one week or 30 days")
	errBadProposer     = httperror.BadRequest("proposer must be an active signer of the reserve")
	errSourceIsTill    = httperror.BadRequest("a till cannot refill from itself")
	errLowAboveTarget  = httperror.BadRequest("low_water must be below target")
	errHighBelowTarget = httperror.BadRequest("high_water must be above target")
	errNotFloatSource  = httperror.BadRequest("source_wallet_id must be a reserve or till of the platform")
)

// till loads a platform wallet and refuses it unless it is a till with an address.
func (s *Service) till(ctx context.Context, db bun.IDB, id uuid.UUID) (model.PlatformWallet, error) {
	w, err := s.repo.wallet(ctx, db, id, false)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (w.Role != roleTill || w.Address == nil)) {
		return model.PlatformWallet{}, errNotTill
	}
	return w, err
}

// positiveAmount reads a required positive amount of base units.
func positiveAmount(raw, name string) (model.Amount, error) {
	a, err := model.ParseAmount(raw)
	if err != nil || a.Sign() <= 0 {
		return model.Amount{}, httperror.BadRequest(name + " must be a positive whole number of base units")
	}
	return a, nil
}

// ProposeSpendingLimit stores a till's spending limit on its reserve and returns the reserve transaction that adds it.
func (s *Service) ProposeSpendingLimit(ctx context.Context, c Caller, req SpendingLimitRequest) (SpendingLimitView, bool, error) {
	till, err := s.till(ctx, s.db, req.TillWalletID)
	if err != nil {
		return SpendingLimitView{}, false, err
	}
	reserve, err := s.repo.liveReserve(ctx, s.db, till.ChainID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && reserve.Status != statusActive) {
		return SpendingLimitView{}, false, errReserveNotActive
	}
	if err != nil {
		return SpendingLimitView{}, false, err
	}
	asset, err := s.repo.asset(ctx, s.db, req.AssetID)
	if err != nil {
		return SpendingLimitView{}, false, err
	}
	if asset.ChainID != till.ChainID || asset.ContractAddress == nil {
		return SpendingLimitView{}, false, httperror.BadRequest("the asset must be a token on the till's chain")
	}
	amount, err := positiveAmount(req.Amount, "amount")
	if err != nil {
		return SpendingLimitView{}, false, err
	}
	if err := checkPeriod(reserve.Custody, req.PeriodSeconds); err != nil {
		return SpendingLimitView{}, false, err
	}
	row := model.ReserveSpendingLimit{
		ID: store.NewID(), ChainID: till.ChainID, ReserveWalletID: reserve.ID, ReserveRole: roleReserve,
		TillWalletID: till.ID, TillRole: roleTill, AssetID: asset.ID, Amount: amount, PeriodSeconds: req.PeriodSeconds,
		Status: statusProposed,
	}
	created := false
	err = store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		if err := s.repo.insertLimit(ctx, tx, &row); err != nil {
			return err
		}
		live, err := s.repo.liveLimit(ctx, tx, reserve.ID, till.ID, asset.ID)
		if err != nil {
			return err
		}
		created = live.ID == row.ID
		if live.Amount.Cmp(amount) != 0 || live.PeriodSeconds != req.PeriodSeconds {
			return errLimitDiffers
		}
		row = live
		if !created {
			return nil
		}
		return record(ctx, tx, c, "spending_limit.proposed", "reserve_spending_limit", row.ID.String(), limitView(row))
	})
	if err != nil {
		return SpendingLimitView{}, false, err
	}
	view := limitView(row)
	if row.Status != statusProposed {
		return view, created, nil
	}
	err = s.attachProposal(ctx, &view, reserve, till, asset, row, req.Proposer)
	return view, created, err
}

// checkPeriod refuses a period the reserve's kind of multisig cannot hold.
func checkPeriod(custody string, seconds int) error {
	switch custody {
	case custodySafe:
		if seconds%60 != 0 || seconds/60 > 65535 {
			return errBadSafePeriod
		}
	case custodySquads:
		if _, err := squadsPeriod(seconds); err != nil {
			return err
		}
	}
	return nil
}

// squadsPeriod maps a period in seconds onto a Squads spending limit period.
func squadsPeriod(seconds int) (squads.Period, error) {
	for _, p := range []squads.Period{squads.PeriodDay, squads.PeriodWeek, squads.PeriodMonth} {
		if p.Seconds() == int64(seconds) {
			return p, nil
		}
	}
	return 0, errBadSquadPeriod
}

// attachProposal builds the reserve transaction that adds a proposed limit and puts it on the reply.
func (s *Service) attachProposal(ctx context.Context, view *SpendingLimitView, reserve, till model.PlatformWallet, asset model.Asset, row model.ReserveSpendingLimit, proposer string) error {
	switch reserve.Custody {
	case custodySafe:
		p, err := s.safeLimitProposal(ctx, reserve, till, asset, row)
		view.SafeProposal = p
		return err
	case custodySquads:
		p, err := s.squadsLimitProposal(ctx, reserve, till, asset, row, proposer)
		view.SquadsProposal = p
		return err
	}
	return errNotReserve
}

// safeLimitProposal builds the Safe transaction that enables the Allowance Module if needed and sets the till's allowance.
func (s *Service) safeLimitProposal(ctx context.Context, reserve, till model.PlatformWallet, asset model.Asset, row model.ReserveSpendingLimit) (*SafeProposal, error) {
	reader, d, err := s.safeReaderAndDeployment(ctx, reserve.ChainID)
	if err != nil {
		return nil, err
	}
	safeAddr := common.HexToAddress(*reserve.Address)
	nonce, err := reader.Nonce(ctx, safeAddr)
	if err != nil {
		return nil, fmt.Errorf("read safe nonce: %w", err)
	}
	enabled, err := reader.ModuleEnabled(ctx, safeAddr)
	if err != nil {
		return nil, fmt.Errorf("read safe modules: %w", err)
	}
	return s.trackSafe(ctx, reserve, proposals.PurposeSpendingLimit, row.ID, nonce, func(n *big.Int) (safe.Transaction, error) {
		tx, err := safe.SetupAllowanceTx(d, safeAddr, n, !enabled, common.HexToAddress(*till.Address),
			common.HexToAddress(*asset.ContractAddress), row.Amount.BigInt(), uint16(row.PeriodSeconds/60))
		if err != nil {
			return tx, httperror.BadRequest(err.Error())
		}
		return tx, nil
	})
}

// safeRevokeProposal builds the Safe transaction that deletes the till's allowance.
func (s *Service) safeRevokeProposal(ctx context.Context, reserve, till model.PlatformWallet, asset model.Asset, row model.ReserveSpendingLimit) (*SafeProposal, error) {
	reader, d, err := s.safeReaderAndDeployment(ctx, reserve.ChainID)
	if err != nil {
		return nil, err
	}
	nonce, err := reader.Nonce(ctx, common.HexToAddress(*reserve.Address))
	if err != nil {
		return nil, fmt.Errorf("read safe nonce: %w", err)
	}
	return s.trackSafe(ctx, reserve, proposals.PurposeSpendingLimit, row.ID, nonce, func(n *big.Int) (safe.Transaction, error) {
		tx, err := safe.DeleteAllowanceTx(d, n, common.HexToAddress(*till.Address), common.HexToAddress(*asset.ContractAddress))
		if err != nil {
			return tx, httperror.BadRequest(err.Error())
		}
		return tx, nil
	})
}

// trackSafe records a Safe change for the worker at the reserve's next free nonce, built by build, and returns what
// the signers sign; asking again for the same change returns the same transaction.
func (s *Service) trackSafe(ctx context.Context, w model.PlatformWallet, purpose string, ref uuid.UUID, chainNonce *big.Int, build func(nonce *big.Int) (safe.Transaction, error)) (*SafeProposal, error) {
	chain, err := s.repo.chain(ctx, s.db, w.ChainID)
	if err != nil {
		return nil, err
	}
	if chain.EVMChainID == nil {
		return nil, errBadChainFamily
	}
	safeAddr := common.HexToAddress(*w.Address)
	var tx safe.Transaction
	_, err = proposals.TrackSafe(ctx, s.db, proposals.Tracked{Reserve: w, Purpose: purpose, ReferenceID: ref}, chainNonce, func(n *big.Int) (string, error) {
		built, err := build(n)
		if err != nil {
			return "", err
		}
		tx = built
		return built.Hash(big.NewInt(*chain.EVMChainID), safeAddr).Hex(), nil
	})
	if err != nil {
		return nil, err
	}
	return s.safeProposal(ctx, w, tx)
}

// safeReaderAndDeployment returns a Safe reader for an EVM chain and the Safe contracts it uses.
func (s *Service) safeReaderAndDeployment(ctx context.Context, chainID string) (*safe.Reader, safe.Deployment, error) {
	reader, err := s.safeReader(ctx, chainID)
	if err != nil {
		return nil, safe.Deployment{}, err
	}
	chain, err := s.repo.chain(ctx, s.db, chainID)
	if err != nil {
		return nil, safe.Deployment{}, err
	}
	d, err := safeDeployment(chain)
	return reader, d, err
}

// safeProposal turns a SafeTx on a reserve into the reply the Safe signers sign, with its EIP-712 hash.
func (s *Service) safeProposal(ctx context.Context, reserve model.PlatformWallet, tx safe.Transaction) (*SafeProposal, error) {
	chain, err := s.repo.chain(ctx, s.db, reserve.ChainID)
	if err != nil {
		return nil, err
	}
	if chain.EVMChainID == nil {
		return nil, errBadChainFamily
	}
	value := "0"
	if tx.Value != nil {
		value = tx.Value.String()
	}
	safeAddr := common.HexToAddress(*reserve.Address)
	return &SafeProposal{
		Safe: *reserve.Address, To: strings.ToLower(tx.To.Hex()), Value: value, Data: hexutil.Encode(tx.Data),
		Operation: uint8(tx.Operation), Nonce: tx.Nonce.String(),
		SafeTxHash: tx.Hash(big.NewInt(*chain.EVMChainID), safeAddr).Hex(),
	}, nil
}

// squadsLimit is the spending limit a stored row means on chain: this much of the asset, per period, to the till only.
func (s *Service) squadsLimit(multisig sol.PublicKey, till model.PlatformWallet, asset model.Asset, row model.ReserveSpendingLimit) (squads.SpendingLimit, error) {
	period, err := squadsPeriod(row.PeriodSeconds)
	if err != nil {
		return squads.SpendingLimit{}, err
	}
	if !row.Amount.BigInt().IsUint64() {
		return squads.SpendingLimit{}, httperror.BadRequest("amount is too large for a Squads spending limit")
	}
	tillKey := sol.MustPublicKeyFromBase58(*till.Address)
	return squads.SpendingLimit{
		CreateKey: squads.SpendingLimitKey(multisig, row.ID.String()), VaultIndex: 0,
		Mint: sol.MustPublicKeyFromBase58(*asset.ContractAddress), Amount: row.Amount.BigInt().Uint64(), Period: period,
		Members: []sol.PublicKey{tillKey}, Destinations: []sol.PublicKey{tillKey},
	}, nil
}

// squadsLimitProposal builds the Squads config transaction and proposal that add the till's spending limit.
func (s *Service) squadsLimitProposal(ctx context.Context, reserve, till model.PlatformWallet, asset model.Asset, row model.ReserveSpendingLimit, proposer string) (*SolanaProposal, error) {
	return s.squadsProposal(ctx, reserve, proposals.PurposeSpendingLimit, row.ID, proposer, func(multisig sol.PublicKey, index uint64, by sol.PublicKey) (sol.Instruction, error) {
		l, err := s.squadsLimit(multisig, till, asset, row)
		if err != nil {
			return nil, err
		}
		return squads.NewAddSpendingLimitTransaction(multisig, index, by, by, l, "spending limit "+row.ID.String())
	})
}

// squadsRevokeProposal builds the Squads config transaction and proposal that remove the till's spending limit.
func (s *Service) squadsRevokeProposal(ctx context.Context, reserve model.PlatformWallet, row model.ReserveSpendingLimit, pda sol.PublicKey, proposer string) (*SolanaProposal, error) {
	return s.squadsProposal(ctx, reserve, proposals.PurposeSpendingLimit, row.ID, proposer, func(multisig sol.PublicKey, index uint64, by sol.PublicKey) (sol.Instruction, error) {
		return squads.NewRemoveSpendingLimitTransaction(multisig, index, by, by, pda, "revoke spending limit "+row.ID.String()), nil
	})
}

// squadsProposal builds a reserve config transaction at the multisig's next free index, recorded for the worker, with
// the proposal that puts it to a vote, paid for and proposed by one of the reserve's active signers. When the same
// change is already on chain it is not built again: only a missing proposal is returned, or nothing with OnChain set.
func (s *Service) squadsProposal(ctx context.Context, reserve model.PlatformWallet, purpose string, ref uuid.UUID, proposer string, build func(multisig sol.PublicKey, index uint64, by sol.PublicKey) (sol.Instruction, error)) (*SolanaProposal, error) {
	if s.solana == nil {
		return nil, errNoChainReader
	}
	signers, err := s.repo.liveSigners(ctx, s.db, reserve.ID)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(signers, func(sg model.PlatformWalletSigner) bool {
		return sg.Status == statusActive && sg.SignerAddress == proposer
	}) {
		return nil, errBadProposer
	}
	_, multisig, err := s.squadsKeys(*reserve.DeploySalt)
	if err != nil {
		return nil, err
	}
	ms, err := squads.FetchMultisig(ctx, s.solana, multisig)
	if err != nil {
		return nil, fmt.Errorf("read squads multisig: %w", err)
	}
	proposerKey := sol.MustPublicKeyFromBase58(proposer)
	if _, err := build(multisig, ms.TransactionIndex+1, proposerKey); err != nil {
		var he *httperror.Error
		if errors.As(err, &he) {
			return nil, err
		}
		return nil, httperror.BadRequest(err.Error())
	}
	index, created, err := proposals.TrackSquads(ctx, s.db, proposals.Tracked{Reserve: reserve, Purpose: purpose, ReferenceID: ref}, ms.TransactionIndex, s.configStanding(multisig))
	if err != nil {
		return nil, err
	}
	ixs := []sol.Instruction{squads.NewProposalCreate(multisig, index, proposerKey, proposerKey)}
	if created {
		if _, err := squads.FetchProposal(ctx, s.solana, multisig, index); err == nil {
			return &SolanaProposal{FeePayer: proposer, TransactionIndex: index, OnChain: true}, nil
		} else if !errors.Is(err, squads.ErrNoAccount) {
			return nil, fmt.Errorf("read squads proposal: %w", err)
		}
	} else {
		change, err := build(multisig, index, proposerKey)
		if err != nil {
			return nil, err
		}
		ixs = append([]sol.Instruction{change}, ixs...)
	}
	tx, err := s.solanaTransaction(ctx, proposer, ixs)
	if err != nil {
		return nil, err
	}
	encoded, err := encodeTransaction(tx)
	if err != nil {
		return nil, err
	}
	return &SolanaProposal{Transaction: encoded, FeePayer: proposer, TransactionIndex: index}, nil
}

// configStanding reports whether a config transaction stands at an index of multisig and its vote is not over in a rejection or cancellation.
func (s *Service) configStanding(multisig sol.PublicKey) proposals.OnChain {
	return func(ctx context.Context, index uint64) (bool, error) {
		kind, err := squads.FetchTransactionKind(ctx, s.solana, multisig, index)
		if err != nil || kind != squads.TransactionConfig {
			return false, err
		}
		prop, err := squads.FetchProposal(ctx, s.solana, multisig, index)
		switch {
		case errors.Is(err, squads.ErrNoAccount):
			return true, nil
		case err != nil:
			return false, fmt.Errorf("read squads proposal: %w", err)
		}
		return prop.Status != squads.ProposalRejected && prop.Status != squads.ProposalCancelled, nil
	}
}

// SyncSpendingLimit reads a limit from the chain: it becomes active when the chain matches, and drift is stamped when an active one does not.
func (s *Service) SyncSpendingLimit(ctx context.Context, c Caller, id uuid.UUID) (SpendingLimitView, error) {
	row, err := s.repo.limit(ctx, s.db, id, false)
	if err != nil {
		return SpendingLimitView{}, err
	}
	if row.Status == statusRevoked {
		return limitView(row), nil
	}
	reserve, err := s.repo.wallet(ctx, s.db, row.ReserveWalletID, false)
	if err != nil {
		return SpendingLimitView{}, err
	}
	till, err := s.repo.wallet(ctx, s.db, row.TillWalletID, false)
	if err != nil {
		return SpendingLimitView{}, err
	}
	asset, err := s.repo.asset(ctx, s.db, row.AssetID)
	if err != nil {
		return SpendingLimitView{}, err
	}
	on, err := s.limitOnChain(ctx, reserve, till, asset, row)
	if err != nil {
		return SpendingLimitView{}, err
	}
	matches, ref := on.matches, on.ref
	err = store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		row, err = s.repo.limit(ctx, tx, row.ID, true)
		if err != nil {
			return err
		}
		now := store.Now()
		switch {
		case row.Status == statusRevoked:
			return nil
		case matches && (row.Status != statusActive || row.DriftDetectedAt != nil):
			err = s.repo.markLimitSynced(ctx, tx, row.ID, ref, now)
		case !matches && row.Status == statusActive && row.DriftDetectedAt == nil:
			err = s.repo.markLimitDrift(ctx, tx, row.ID, now)
		default:
			return nil
		}
		if err != nil {
			return err
		}
		row, err = s.repo.limit(ctx, tx, row.ID, false)
		if err != nil {
			return err
		}
		return record(ctx, tx, c, "spending_limit.synced", "reserve_spending_limit", row.ID.String(), limitView(row))
	})
	return limitView(row), err
}

// onchainLimit is what the chain holds for a stored limit: whether any limit is there, whether it is exactly the
// stored one, the reference that names it there, and for Squads its account.
type onchainLimit struct {
	present bool
	matches bool
	ref     string
	pda     sol.PublicKey
}

// limitOnChain reads a stored limit from the reserve's chain.
func (s *Service) limitOnChain(ctx context.Context, reserve, till model.PlatformWallet, asset model.Asset, row model.ReserveSpendingLimit) (onchainLimit, error) {
	switch reserve.Custody {
	case custodySafe:
		reader, err := s.safeReader(ctx, reserve.ChainID)
		if err != nil {
			return onchainLimit{}, err
		}
		a, err := reader.Allowance(ctx, common.HexToAddress(*reserve.Address), common.HexToAddress(*till.Address), common.HexToAddress(*asset.ContractAddress))
		if err != nil {
			return onchainLimit{}, fmt.Errorf("read safe allowance: %w", err)
		}
		present := a.Amount != nil && a.Amount.Sign() > 0
		ok := present && a.Amount.Cmp(row.Amount.BigInt()) == 0 && a.ResetTimeMin == uint64(row.PeriodSeconds/60)
		return onchainLimit{present: present, matches: ok, ref: "safe_allowance:" + *reserve.Address + ":" + *till.Address}, nil
	case custodySquads:
		if s.solana == nil {
			return onchainLimit{}, errNoChainReader
		}
		_, multisig, err := s.squadsKeys(*reserve.DeploySalt)
		if err != nil {
			return onchainLimit{}, err
		}
		l, err := s.squadsLimit(multisig, till, asset, row)
		if err != nil {
			return onchainLimit{}, err
		}
		pda := squads.SpendingLimitPDA(multisig, l.CreateKey)
		state, err := squads.FetchSpendingLimit(ctx, s.solana, pda)
		if errors.Is(err, squads.ErrNoAccount) {
			return onchainLimit{ref: pda.String(), pda: pda}, nil
		}
		if err != nil {
			return onchainLimit{}, fmt.Errorf("read squads spending limit: %w", err)
		}
		return onchainLimit{present: true, matches: state.Matches(l), ref: pda.String(), pda: pda}, nil
	}
	return onchainLimit{}, errNotReserve
}

// RevokeSpendingLimit marks a limit revoked once the chain no longer holds it; until then it changes nothing and
// returns the reserve transaction that removes it, so calling it again after the signers execute finishes the job.
func (s *Service) RevokeSpendingLimit(ctx context.Context, c Caller, id uuid.UUID, proposer string) (SpendingLimitView, error) {
	row, err := s.repo.limit(ctx, s.db, id, false)
	if err != nil || row.Status == statusRevoked {
		return limitView(row), err
	}
	reserve, err := s.repo.wallet(ctx, s.db, row.ReserveWalletID, false)
	if err != nil {
		return SpendingLimitView{}, err
	}
	till, err := s.repo.wallet(ctx, s.db, row.TillWalletID, false)
	if err != nil {
		return SpendingLimitView{}, err
	}
	asset, err := s.repo.asset(ctx, s.db, row.AssetID)
	if err != nil {
		return SpendingLimitView{}, err
	}
	on, err := s.limitOnChain(ctx, reserve, till, asset, row)
	if err != nil {
		return SpendingLimitView{}, err
	}
	if on.present {
		view := limitView(row)
		switch reserve.Custody {
		case custodySafe:
			view.SafeProposal, err = s.safeRevokeProposal(ctx, reserve, till, asset, row)
		case custodySquads:
			view.SquadsProposal, err = s.squadsRevokeProposal(ctx, reserve, row, on.pda, proposer)
		}
		return view, err
	}
	err = store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		row, err = s.repo.limit(ctx, tx, row.ID, true)
		if err != nil || row.Status == statusRevoked {
			return err
		}
		if err := s.repo.markLimitRevoked(ctx, tx, row.ID, store.Now()); err != nil {
			return err
		}
		row, err = s.repo.limit(ctx, tx, row.ID, false)
		if err != nil {
			return err
		}
		return record(ctx, tx, c, "spending_limit.revoked", "reserve_spending_limit", row.ID.String(), limitView(row))
	})
	return limitView(row), err
}

// SpendingLimits returns every spending limit that is not revoked.
func (s *Service) SpendingLimits(ctx context.Context) ([]SpendingLimitView, error) {
	rows, err := s.repo.listLimits(ctx, s.db)
	if err != nil {
		return nil, err
	}
	out := make([]SpendingLimitView, 0, len(rows))
	for _, r := range rows {
		out = append(out, limitView(r))
	}
	return out, nil
}

// SetFloatRule writes how much a till holds of one asset and where it refills from.
func (s *Service) SetFloatRule(ctx context.Context, c Caller, tillID uuid.UUID, assetID int, req FloatRuleRequest) (FloatRuleView, error) {
	till, err := s.till(ctx, s.db, tillID)
	if err != nil {
		return FloatRuleView{}, err
	}
	if req.SourceWalletID == till.ID {
		return FloatRuleView{}, errSourceIsTill
	}
	source, err := s.repo.wallet(ctx, s.db, req.SourceWalletID, false)
	if errors.Is(err, store.ErrNotFound) || (err == nil && source.Role == roleGas) {
		return FloatRuleView{}, errNotFloatSource
	}
	if err != nil {
		return FloatRuleView{}, err
	}
	low, err := model.ParseAmount(req.LowWater)
	if err != nil || low.Sign() < 0 {
		return FloatRuleView{}, httperror.BadRequest("low_water must be a whole number of base units")
	}
	target, err := positiveAmount(req.Target, "target")
	if err != nil {
		return FloatRuleView{}, err
	}
	if low.Cmp(target) >= 0 {
		return FloatRuleView{}, errLowAboveTarget
	}
	high, err := optionalAmount(req.HighWater, "high_water")
	if err != nil {
		return FloatRuleView{}, err
	}
	if high != nil && high.Cmp(target) <= 0 {
		return FloatRuleView{}, errHighBelowTarget
	}
	perTransfer, err := optionalAmount(req.MaxPerTransfer, "max_per_transfer")
	if err != nil {
		return FloatRuleView{}, err
	}
	perDay, err := optionalAmount(req.MaxPerDay, "max_per_day")
	if err != nil {
		return FloatRuleView{}, err
	}
	rule := model.TillFloatRule{
		TillWalletID: till.ID, TillRole: roleTill, ChainID: till.ChainID, AssetID: assetID, SourceWalletID: source.ID,
		LowWater: low, Target: target, HighWater: high, MaxPerTransfer: perTransfer, MaxPerDay: perDay, ChangedBy: c.User.ID,
		UpdatedAt: store.Now(),
	}
	err = store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		if err := s.repo.upsertFloatRule(ctx, tx, &rule); err != nil {
			return err
		}
		return record(ctx, tx, c, "till_float_rule.set", "till_float_rule", till.ID.String(), floatRuleView(rule))
	})
	return floatRuleView(rule), err
}

// optionalAmount reads an optional positive amount of base units.
func optionalAmount(raw *string, name string) (*model.Amount, error) {
	if raw == nil {
		return nil, nil
	}
	a, err := positiveAmount(*raw, name)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// FloatRules returns every float rule of one till.
func (s *Service) FloatRules(ctx context.Context, tillID uuid.UUID) ([]FloatRuleView, error) {
	if _, err := s.till(ctx, s.db, tillID); err != nil {
		return nil, err
	}
	rows, err := s.repo.floatRules(ctx, s.db, tillID)
	if err != nil {
		return nil, err
	}
	out := make([]FloatRuleView, 0, len(rows))
	for _, r := range rows {
		out = append(out, floatRuleView(r))
	}
	return out, nil
}
