// Reserve signers before and after activation. While a reserve is provisioned, signers are only rows. Once it is
// live, adding, removing or swapping a signer stores the intent and returns the reserve transaction the current
// signers sign: a Safe owner change, or a Squads config transaction and proposal. Nothing is marked active or
// removed until SyncSigners reads the multisig back and finds the change on chain.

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
	errSignerNotFound  = httperror.NotFound("signer not found")
	errSignerNotActive = httperror.Conflict("only an active signer can be removed or swapped on chain")
	errBelowThreshold  = httperror.Conflict("removing this signer would leave fewer signers than the threshold")
	errSwapNeedsLive   = httperror.Conflict("a signer can only be swapped on an active or paused reserve; while provisioning remove and add instead")
	errNotLive         = httperror.Conflict("activate the reserve before syncing its signers")
)

// signerChange is the signer a change adds on chain, the one it removes, or both for a swap, and the signer row it is for.
type signerChange struct {
	add    string
	remove string
	ref    uuid.UUID
}

// live reports whether a reserve is on chain, so signer changes need a reserve transaction.
func live(w model.PlatformWallet) bool {
	return w.Status == statusActive || w.Status == statusPaused
}

// AddSigner adds a proposed signer; on a live reserve it also returns the reserve transaction that adds them on chain.
func (s *Service) AddSigner(ctx context.Context, c Caller, id uuid.UUID, in AddSignerRequest) (ReserveView, error) {
	var w model.PlatformWallet
	var row model.PlatformWalletSigner
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		var err error
		w, err = s.reserve(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if w.Status != statusProvisioning && !live(w) {
			return errSignersFixed
		}
		row, err = s.addSignerRow(ctx, tx, c, w, in.SignerInput, "platform_wallet.signer_added")
		return err
	})
	if err != nil {
		return ReserveView{}, err
	}
	view, err := s.reserveView(ctx, w)
	if err != nil || !live(w) || row.Status != statusProposed {
		return view, err
	}
	view.SafeProposal, view.SquadsProposal, err = s.signerProposal(ctx, w, signerChange{add: row.SignerAddress, ref: row.ID}, in.Proposer)
	return view, err
}

// addSignerRow stores a proposed signer, or finds the live one with the same address, and audits a new row.
func (s *Service) addSignerRow(ctx context.Context, tx bun.Tx, c Caller, w model.PlatformWallet, in SignerInput, action string) (model.PlatformWalletSigner, error) {
	chain, err := s.repo.chain(ctx, tx, w.ChainID)
	if err != nil {
		return model.PlatformWalletSigner{}, err
	}
	addr, err := normalAddress(chain.Family, in.Address)
	if err != nil {
		return model.PlatformWalletSigner{}, err
	}
	row := model.PlatformWalletSigner{
		ID: store.NewID(), PlatformWalletID: w.ID, Label: in.Label, SignerAddress: addr,
		Device: in.Device, Status: statusProposed, ChangedBy: c.User.ID,
	}
	created, err := s.repo.insertSigner(ctx, tx, &row)
	if err != nil {
		return model.PlatformWalletSigner{}, err
	}
	if !created {
		return s.repo.liveSignerByAddress(ctx, tx, w.ID, addr)
	}
	return row, record(ctx, tx, c, action, "platform_wallet", w.ID.String(), signerView(row))
}

// RemoveSigner drops a signer that is only proposed; for an active signer of a live reserve it returns the
// reserve transaction that removes them, and SyncSigners marks them removed once the chain shows it.
func (s *Service) RemoveSigner(ctx context.Context, c Caller, id, signerID uuid.UUID, proposer string) (ReserveView, error) {
	var w model.PlatformWallet
	var target model.PlatformWalletSigner
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		var err error
		w, err = s.reserve(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if w.Status != statusProvisioning && !live(w) {
			return errSignersFixed
		}
		target, err = s.signer(ctx, tx, w.ID, signerID)
		if err != nil {
			return err
		}
		switch target.Status {
		case statusRemoved:
			return nil
		case statusProposed:
			if err := s.repo.removeSigner(ctx, tx, w.ID, signerID, c.User.ID, store.Now()); err != nil {
				return err
			}
			return record(ctx, tx, c, "platform_wallet.signer_removed", "platform_wallet_signer", signerID.String(), nil)
		}
		return s.checkCanRemove(ctx, tx, w)
	})
	if err != nil {
		return ReserveView{}, err
	}
	view, err := s.reserveView(ctx, w)
	if err != nil || target.Status != statusActive {
		return view, err
	}
	view.SafeProposal, view.SquadsProposal, err = s.signerProposal(ctx, w, signerChange{remove: target.SignerAddress, ref: target.ID}, proposer)
	return view, err
}

// SwapSigner proposes a new signer in place of an active one and returns the reserve transaction that swaps them.
func (s *Service) SwapSigner(ctx context.Context, c Caller, id, signerID uuid.UUID, in AddSignerRequest) (ReserveView, error) {
	var w model.PlatformWallet
	var old, row model.PlatformWalletSigner
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		var err error
		w, err = s.reserve(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if !live(w) {
			return errSwapNeedsLive
		}
		old, err = s.signer(ctx, tx, w.ID, signerID)
		if err != nil {
			return err
		}
		if old.Status != statusActive {
			return errSignerNotActive
		}
		row, err = s.addSignerRow(ctx, tx, c, w, in.SignerInput, "platform_wallet.signer_swap_proposed")
		return err
	})
	if err != nil {
		return ReserveView{}, err
	}
	view, err := s.reserveView(ctx, w)
	if err != nil || row.Status != statusProposed {
		return view, err
	}
	view.SafeProposal, view.SquadsProposal, err = s.signerProposal(ctx, w, signerChange{add: row.SignerAddress, remove: old.SignerAddress, ref: row.ID}, in.Proposer)
	return view, err
}

// SyncSigners reads a live reserve's owners back from the chain: proposed signers found there become active and
// active signers no longer there become removed. An owner on chain that we never proposed, or a changed
// threshold, is refused as a mismatch and changes nothing.
func (s *Service) SyncSigners(ctx context.Context, c Caller, id uuid.UUID) (ReserveView, error) {
	w, err := s.reserve(ctx, s.db, id, false)
	if err != nil {
		return ReserveView{}, err
	}
	if !live(w) {
		return ReserveView{}, errNotLive
	}
	owners, threshold, err := s.chainOwners(ctx, w)
	if err != nil {
		return ReserveView{}, err
	}
	err = store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		w, err = s.reserve(ctx, tx, w.ID, true)
		if err != nil {
			return err
		}
		signers, err := s.repo.liveSigners(ctx, tx, w.ID)
		if err != nil {
			return err
		}
		if w.Threshold == nil || threshold != uint64(*w.Threshold) {
			return errReserveMismatch
		}
		var known, added, gone []string
		for _, sg := range signers {
			known = append(known, sg.SignerAddress)
			onChain := slices.Contains(owners, sg.SignerAddress)
			switch {
			case sg.Status == statusProposed && onChain:
				added = append(added, sg.SignerAddress)
			case sg.Status == statusActive && !onChain:
				gone = append(gone, sg.SignerAddress)
			}
		}
		for _, o := range owners {
			if !slices.Contains(known, o) {
				return errReserveMismatch
			}
		}
		if len(added)+len(gone) == 0 {
			return nil
		}
		now := store.Now()
		if err := s.repo.activateSignerAddresses(ctx, tx, w.ID, added, now); err != nil {
			return err
		}
		if err := s.repo.retireSignerAddresses(ctx, tx, w.ID, gone, c.User.ID, now); err != nil {
			return err
		}
		after, err := s.repo.liveSigners(ctx, tx, w.ID)
		if err != nil {
			return err
		}
		return record(ctx, tx, c, "platform_wallet.signers_synced", "platform_wallet", w.ID.String(), signerViews(after))
	})
	if err != nil {
		return ReserveView{}, err
	}
	return s.reserveView(ctx, w)
}

// signer loads one signer of a reserve.
func (s *Service) signer(ctx context.Context, db bun.IDB, walletID, signerID uuid.UUID) (model.PlatformWalletSigner, error) {
	row, err := s.repo.signer(ctx, db, walletID, signerID)
	if errors.Is(err, store.ErrNotFound) {
		return row, errSignerNotFound
	}
	return row, err
}

// checkCanRemove refuses a removal that would leave fewer active signers than the threshold.
func (s *Service) checkCanRemove(ctx context.Context, db bun.IDB, w model.PlatformWallet) error {
	signers, err := s.repo.liveSigners(ctx, db, w.ID)
	if err != nil {
		return err
	}
	active := 0
	for _, sg := range signers {
		if sg.Status == statusActive {
			active++
		}
	}
	if w.Threshold == nil || active-1 < int(*w.Threshold) {
		return errBelowThreshold
	}
	return nil
}

// signerProposal builds the reserve transaction that makes a signer change on chain.
func (s *Service) signerProposal(ctx context.Context, w model.PlatformWallet, ch signerChange, proposer string) (*SafeProposal, *SolanaProposal, error) {
	switch w.Custody {
	case custodySafe:
		p, err := s.safeSignerProposal(ctx, w, ch)
		return p, nil, err
	case custodySquads:
		p, err := s.squadsProposal(ctx, w, proposals.PurposeSignerChange, ch.ref, proposer, func(multisig sol.PublicKey, index uint64, by sol.PublicKey) (sol.Instruction, error) {
			var add []squads.Member
			var remove []sol.PublicKey
			if ch.add != "" {
				add = squadsMembers([]string{ch.add})
			}
			if ch.remove != "" {
				remove = append(remove, sol.MustPublicKeyFromBase58(ch.remove))
			}
			return squads.NewChangeMembersTransaction(multisig, index, by, by, add, remove, "signer change")
		})
		return nil, p, err
	}
	return nil, nil, errNotReserve
}

// safeSignerProposal builds the Safe owner change, naming the owners as the Safe lists them now.
func (s *Service) safeSignerProposal(ctx context.Context, w model.PlatformWallet, ch signerChange) (*SafeProposal, error) {
	reader, err := s.safeReader(ctx, w.ChainID)
	if err != nil {
		return nil, err
	}
	safeAddr := common.HexToAddress(*w.Address)
	owners, err := reader.Owners(ctx, safeAddr)
	if err != nil {
		return nil, fmt.Errorf("read safe owners: %w", err)
	}
	nonce, err := reader.Nonce(ctx, safeAddr)
	if err != nil {
		return nil, fmt.Errorf("read safe nonce: %w", err)
	}
	threshold := uint64(*w.Threshold)
	return s.trackSafe(ctx, w, proposals.PurposeSignerChange, ch.ref, nonce, func(n *big.Int) (safe.Transaction, error) {
		var tx safe.Transaction
		switch {
		case ch.add != "" && ch.remove != "":
			tx, err = safe.SwapOwnerTx(safeAddr, n, owners, common.HexToAddress(ch.remove), common.HexToAddress(ch.add))
		case ch.add != "":
			tx, err = safe.AddOwnerTx(safeAddr, n, owners, common.HexToAddress(ch.add), threshold)
		default:
			tx, err = safe.RemoveOwnerTx(safeAddr, n, owners, common.HexToAddress(ch.remove), threshold)
		}
		if err != nil {
			return tx, httperror.Conflict(err.Error())
		}
		return tx, nil
	})
}

// checkReserveOnChain refuses unless the multisig on chain has exactly the given owners and the stored threshold.
func (s *Service) checkReserveOnChain(ctx context.Context, w model.PlatformWallet, owners []string) error {
	if w.Threshold == nil || w.DeploySalt == nil || w.Address == nil {
		return errReserveMismatch
	}
	got, threshold, err := s.chainOwners(ctx, w)
	if err != nil {
		return err
	}
	want := slices.Clone(owners)
	slices.Sort(got)
	slices.Sort(want)
	if threshold != uint64(*w.Threshold) || !slices.Equal(got, want) {
		return errReserveMismatch
	}
	return nil
}

// chainOwners reads a reserve's owners, in the chain's order and stored form, and its threshold; a Squads
// multisig with a config authority, a time lock or a member short of full permissions is a mismatch.
func (s *Service) chainOwners(ctx context.Context, w model.PlatformWallet) ([]string, uint64, error) {
	if w.Address == nil || w.DeploySalt == nil {
		return nil, 0, errReserveMismatch
	}
	switch w.Custody {
	case custodySafe:
		reader, err := s.safeReader(ctx, w.ChainID)
		if err != nil {
			return nil, 0, err
		}
		addr := common.HexToAddress(*w.Address)
		onchain, err := reader.Owners(ctx, addr)
		if err != nil {
			return nil, 0, fmt.Errorf("read safe owners: %w", err)
		}
		threshold, err := reader.Threshold(ctx, addr)
		if err != nil {
			return nil, 0, fmt.Errorf("read safe threshold: %w", err)
		}
		owners := make([]string, 0, len(onchain))
		for _, o := range onchain {
			owners = append(owners, strings.ToLower(o.Hex()))
		}
		return owners, threshold, nil
	case custodySquads:
		if s.solana == nil {
			return nil, 0, errNoChainReader
		}
		_, multisig, err := s.squadsKeys(*w.DeploySalt)
		if err != nil {
			return nil, 0, err
		}
		ms, err := squads.FetchMultisig(ctx, s.solana, multisig)
		if err != nil {
			return nil, 0, errors.Join(errReserveMismatch, err)
		}
		if !ms.ConfigAuthority.IsZero() || ms.TimeLock != 0 {
			return nil, 0, errReserveMismatch
		}
		owners := make([]string, 0, len(ms.Members))
		for _, m := range ms.Members {
			if m.Permissions != squads.PermAll {
				return nil, 0, errReserveMismatch
			}
			owners = append(owners, m.Key.String())
		}
		return owners, uint64(ms.Threshold), nil
	}
	return nil, 0, errNotReserve
}
