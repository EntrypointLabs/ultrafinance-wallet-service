// Works out what a movement needs: where its coins start and end, which legs it takes on which chains, and the
// step each leg hands to its chain adapter. Reads only; nothing here writes to the database.

package transit

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// legPlan is one leg a movement takes: its place in order, what it does, on which chain and from which address.
type legPlan struct {
	Seq       int16
	Action    string
	ChainID   string
	Signer    string
	Forwarded bool
}

// route is a movement together with everything resolved about it.
type route struct {
	Movement model.Movement
	Asset    model.Asset
	From     End
	To       End
	Legs     []legPlan
}

// resolve loads both ends of a movement and plans its legs.
func (e *Executor) resolve(ctx context.Context, db bun.IDB, m model.Movement) (route, error) {
	if !Handles(m) {
		return route{}, ErrNotHandled
	}
	var asset model.Asset
	if err := db.NewSelect().Model(&asset).Where("id = ?", m.AssetID).Scan(ctx); err != nil {
		return route{}, fmt.Errorf("transit: asset %d: %w", m.AssetID, err)
	}
	from, err := e.fromEnd(ctx, db, m)
	if err != nil {
		return route{}, err
	}
	to, err := e.toEnd(ctx, db, m)
	if err != nil {
		return route{}, err
	}
	if m.Kind == KindPayout && (from.PlatformWallet == nil || from.PlatformWallet.Role != "till") {
		return route{}, ErrNotHandled
	}
	r := route{Movement: m, Asset: asset, From: from, To: to}
	if from.ChainID != asset.ChainID {
		return route{}, fmt.Errorf("%w: asset %d is not on %s", ErrBadMovement, asset.ID, from.ChainID)
	}
	switch m.Kind {
	case KindDepositSweep, KindTillToReserve, KindPayout:
		r.Legs = []legPlan{{Seq: 1, Action: ActionTransfer, ChainID: from.ChainID, Signer: from.Address}}
	case KindReserveToTill:
		r.Legs = []legPlan{{Seq: 1, Action: ActionSpendingLimitPull, ChainID: from.ChainID, Signer: to.Address}}
	default:
		family, err := chainFamily(ctx, db, from.ChainID)
		if err != nil {
			return route{}, err
		}
		if family == "hypercore" {
			r.Legs, err = e.withdrawLegs(ctx, db, from, to)
			if err != nil {
				return route{}, err
			}
			break
		}
		mint, err := e.mintLeg(ctx, db, to)
		if err != nil {
			return route{}, err
		}
		r.Legs = []legPlan{{Seq: 1, Action: ActionCCTPBurn, ChainID: from.ChainID, Signer: from.Address}, mint}
	}
	if m.Route == RouteSameChain && from.ChainID != to.ChainID {
		return route{}, fmt.Errorf("%w: same-chain movement crosses chains", ErrBadMovement)
	}
	return r, nil
}

// withdrawLegs plans CCTP out of HyperCore: the signed withdrawal from the HyperCore wallet, then the mint Circle
// forwards to the destination wallet on an EVM chain or Solana, which is observed through Iris rather than sent by us.
func (e *Executor) withdrawLegs(ctx context.Context, db bun.IDB, from, to End) ([]legPlan, error) {
	family, err := chainFamily(ctx, db, to.ChainID)
	if err != nil {
		return nil, err
	}
	if family != "evm" && family != "solana" {
		return nil, fmt.Errorf("%w: CCTP out of HyperCore only lands on EVM chains or Solana", ErrBadMovement)
	}
	return []legPlan{
		{Seq: 1, Action: ActionHyperCoreWithdraw, ChainID: from.ChainID, Signer: from.Address},
		{Seq: 2, Action: ActionCCTPMint, ChainID: to.ChainID, Signer: to.Address, Forwarded: true},
	}, nil
}

// mintLeg plans the mint: into HyperCore it is Circle's forwarder on HyperEVM, anywhere else the destination wallet itself.
func (e *Executor) mintLeg(ctx context.Context, db bun.IDB, to End) (legPlan, error) {
	family, err := chainFamily(ctx, db, to.ChainID)
	if err != nil {
		return legPlan{}, err
	}
	if family != "hypercore" {
		return legPlan{Seq: 2, Action: ActionCCTPMint, ChainID: to.ChainID, Signer: to.Address}, nil
	}
	var hyperEVM string
	err = db.NewSelect().Table("chain").Column("id").
		Where("family = 'evm'").Where("cctp_domain = ?", int(cctp.DomainHyperEVM)).Where("status = 'active'").
		Limit(1).Scan(ctx, &hyperEVM)
	if err != nil {
		return legPlan{}, fmt.Errorf("transit: find HyperEVM chain: %w", err)
	}
	return legPlan{Seq: 2, Action: ActionCCTPMint, ChainID: hyperEVM, Signer: lower(e.addrs.CctpForwarder.Hex()), Forwarded: true}, nil
}

// fromEnd resolves where a movement's coins start.
func (e *Executor) fromEnd(ctx context.Context, db bun.IDB, m model.Movement) (End, error) {
	switch {
	case m.FromPlatformWalletID != nil:
		return platformEnd(ctx, db, *m.FromPlatformWalletID)
	case m.FromDepositAddressID != nil && m.AppID != nil:
		var d model.BusinessDepositAddress
		err := db.NewSelect().Model(&d).Where("app_id = ?", *m.AppID).Where("id = ?", *m.FromDepositAddressID).Scan(ctx)
		if err != nil {
			return End{}, fmt.Errorf("transit: deposit address: %w", err)
		}
		return End{ChainID: d.ChainID, Address: lower(d.Address), Account: ledger.AccountKey{
			Kind: ledger.AccountWalletHolding, AppID: m.AppID, DepositAddressID: &d.ID,
		}}, nil
	}
	return End{}, fmt.Errorf("%w: unsupported source", ErrBadMovement)
}

// toEnd resolves where a movement's coins end.
func (e *Executor) toEnd(ctx context.Context, db bun.IDB, m model.Movement) (End, error) {
	switch {
	case m.ToPlatformWalletID != nil:
		return platformEnd(ctx, db, *m.ToPlatformWalletID)
	case m.ToPayoutDestinationID != nil && m.AppID != nil:
		var d model.PayoutDestination
		err := db.NewSelect().Model(&d).Where("app_id = ?", *m.AppID).Where("id = ?", *m.ToPayoutDestinationID).Scan(ctx)
		if err != nil {
			return End{}, fmt.Errorf("transit: payout destination: %w", err)
		}
		if d.ChainID == nil || d.Address == nil {
			return End{}, fmt.Errorf("%w: payout destination %s has no address", ErrBadMovement, d.ID)
		}
		return End{ChainID: *d.ChainID, Address: lower(*d.Address)}, nil
	case m.ToVenueAccountID != nil && m.AppID != nil:
		var v model.VenueAccount
		err := db.NewSelect().Model(&v).Where("app_id = ?", *m.AppID).Where("id = ?", *m.ToVenueAccountID).Scan(ctx)
		if err != nil {
			return End{}, fmt.Errorf("transit: venue account: %w", err)
		}
		var chainID string
		err = db.NewSelect().Table("chain").Column("id").Where("family = 'hypercore'").Where("status = 'active'").Limit(1).Scan(ctx, &chainID)
		if err != nil {
			return End{}, fmt.Errorf("transit: find HyperCore chain: %w", err)
		}
		return End{ChainID: chainID, Address: lower(v.AccountAddress), Account: ledger.AccountKey{
			Kind: ledger.AccountVenueHolding, AppID: m.AppID, VenueAccountID: &v.ID,
		}}, nil
	}
	return End{}, fmt.Errorf("%w: unsupported destination", ErrBadMovement)
}

// platformEnd resolves one of our own wallets.
func platformEnd(ctx context.Context, db bun.IDB, id uuid.UUID) (End, error) {
	var w model.PlatformWallet
	if err := db.NewSelect().Model(&w).Where("id = ?", id).Scan(ctx); err != nil {
		return End{}, fmt.Errorf("transit: platform wallet %s: %w", id, err)
	}
	if w.Address == nil {
		return End{}, fmt.Errorf("%w: wallet %s has no address yet", ErrBadMovement, id)
	}
	return End{ChainID: w.ChainID, Address: lower(*w.Address), PlatformWallet: &w, Account: ledger.AccountKey{
		Kind: ledger.AccountWalletHolding, PlatformWalletID: &w.ID,
	}}, nil
}

// chainFamily returns the family of a chain id.
func chainFamily(ctx context.Context, db bun.IDB, chainID string) (string, error) {
	var family string
	if err := db.NewSelect().Table("chain").Column("family").Where("id = ?", chainID).Scan(ctx, &family); err != nil {
		return "", fmt.Errorf("transit: chain %s: %w", chainID, err)
	}
	return family, nil
}

// sameUnitAsset finds the token of the given unit on a chain, such as USDC on HyperCore for USDC on Base.
func sameUnitAsset(ctx context.Context, db bun.IDB, chainID, unit string) (model.Asset, error) {
	var a model.Asset
	err := db.NewSelect().Model(&a).
		Where("chain_id = ?", chainID).Where("unit = ?", unit).Where("is_native = false").Where("status = 'active'").
		Limit(1).Scan(ctx)
	if err != nil {
		return model.Asset{}, fmt.Errorf("transit: %s on %s: %w", unit, chainID, err)
	}
	return a, nil
}

// nativeAsset finds the coin a chain charges gas in.
func nativeAsset(ctx context.Context, db bun.IDB, chainID string) (model.Asset, error) {
	var a model.Asset
	err := db.NewSelect().Model(&a).Where("chain_id = ?", chainID).Where("is_native = true").Limit(1).Scan(ctx)
	if err != nil {
		return model.Asset{}, fmt.Errorf("transit: native coin of %s: %w", chainID, err)
	}
	return a, nil
}

// confirmationsFor reads how many confirmations a chain needs.
func confirmationsFor(ctx context.Context, db bun.IDB, chainID string) (int, error) {
	var n int
	if err := db.NewSelect().Table("chain").Column("confirmations_required").Where("id = ?", chainID).Scan(ctx, &n); err != nil {
		return 0, fmt.Errorf("transit: chain %s: %w", chainID, err)
	}
	return n, nil
}

// activeLimit finds the live spending limit that lets this till pull this asset from this reserve.
func activeLimit(ctx context.Context, db bun.IDB, reserveID, tillID uuid.UUID, assetID int) (model.ReserveSpendingLimit, error) {
	var l model.ReserveSpendingLimit
	err := db.NewSelect().Model(&l).
		Where("reserve_wallet_id = ?", reserveID).Where("till_wallet_id = ?", tillID).Where("asset_id = ?", assetID).
		Where("status = 'active'").Scan(ctx)
	if err != nil {
		return model.ReserveSpendingLimit{}, fmt.Errorf("transit: active spending limit: %w", err)
	}
	return l, nil
}

// step builds what the chain adapter needs to sign a leg; a burn gets a fresh fee quote from Iris.
func (e *Executor) step(ctx context.Context, r route, plan legPlan, leg model.MovementLeg) (Step, error) {
	conf, err := confirmationsFor(ctx, e.db, plan.ChainID)
	if err != nil {
		return Step{}, err
	}
	s := Step{
		Movement: r.Movement, Leg: leg, From: r.From, To: r.To, Decimals: r.Asset.Decimals,
		Amount: r.Movement.Amount.BigInt(), Confirmations: conf,
	}
	if r.Asset.ContractAddress != nil {
		s.Token = *r.Asset.ContractAddress
	}
	switch plan.Action {
	case ActionSpendingLimitPull:
		if r.From.PlatformWallet == nil || r.To.PlatformWallet == nil {
			return Step{}, fmt.Errorf("%w: spending-limit pull needs a reserve and a till", ErrBadMovement)
		}
		l, err := activeLimit(ctx, e.db, r.From.PlatformWallet.ID, r.To.PlatformWallet.ID, r.Asset.ID)
		if err != nil {
			return Step{}, err
		}
		s.SpendingLimit = &l
	case ActionCCTPBurn:
		burn, err := e.burnRequest(ctx, r)
		if err != nil {
			return Step{}, err
		}
		s.Burn = &burn
	case ActionHyperCoreWithdraw:
		w, err := e.withdrawal(ctx, r)
		if err != nil {
			return Step{}, err
		}
		s.Withdraw = &w
	}
	return s, nil
}

// burnRequest builds the CCTP burn for a movement, with a maxFee from a fee quote taken now.
func (e *Executor) burnRequest(ctx context.Context, r route) (cctp.BurnRequest, error) {
	src, ok := cctp.DomainForChain(r.From.ChainID)
	if !ok {
		return cctp.BurnRequest{}, fmt.Errorf("%w: %s has no CCTP domain", ErrBadMovement, r.From.ChainID)
	}
	dst, ok := cctp.DomainForChain(r.To.ChainID)
	if !ok {
		return cctp.BurnRequest{}, fmt.Errorf("%w: %s has no CCTP domain", ErrBadMovement, r.To.ChainID)
	}
	finality := cctp.FinalityStandard
	if r.Movement.Route == RouteCCTPFast {
		finality = cctp.FinalityFast
	}
	forwarded := r.Legs[1].Forwarded
	fees, err := e.iris.Fees(ctx, cctp.FeeQuery{Source: src, Destination: dst, Forward: forwarded, HyperCoreDeposit: forwarded})
	if err != nil {
		return cctp.BurnRequest{}, fmt.Errorf("transit: fee quote: %w", err)
	}
	quote, ok := cctp.FeeFor(fees, finality)
	if !ok {
		return cctp.BurnRequest{}, fmt.Errorf("transit: no fee quote for finality %d", finality)
	}
	var forwardFee *big.Int
	if forwarded && quote.ForwardFee != nil {
		forwardFee = quote.ForwardFee.MediumUnits()
	}
	amount := r.Movement.Amount.BigInt()
	maxFee := cctp.MaxFee(amount, quote.MinimumFeeBps, forwardFee, e.opts.FeeBufferPct)
	token := commonAddress(r.Asset.ContractAddress)
	if forwarded {
		dex := cctp.HyperCoreDexPerp
		return cctp.HyperCoreDeposit{
			Amount: amount, BurnToken: token, Recipient: commonHex(r.To.Address), Dex: dex, MaxFee: maxFee, Finality: finality,
		}.BurnRequest(e.addrs), nil
	}
	recipient, caller, err := e.recipientFor(ctx, r)
	if err != nil {
		return cctp.BurnRequest{}, err
	}
	req := cctp.BurnRequest{
		Amount: amount, DestinationDomain: dst, MintRecipient: recipient, DestinationCaller: caller, BurnToken: token, MaxFee: maxFee, Finality: finality,
	}
	return req, req.Validate()
}

// recipientFor works out the mint recipient, the EVM address itself or on Solana the owner's USDC token account, and
// the destination caller: the receiving wallet that signs the mint, so no one else can mint the message.
func (e *Executor) recipientFor(ctx context.Context, r route) ([32]byte, [32]byte, error) {
	family, err := chainFamily(ctx, e.db, r.To.ChainID)
	if err != nil {
		return [32]byte{}, [32]byte{}, err
	}
	if family != "solana" {
		recipient, err := mintRecipient(r.To)
		return recipient, recipient, err
	}
	owner, err := sol.PublicKeyFromBase58(r.To.Address)
	if err != nil {
		return [32]byte{}, [32]byte{}, fmt.Errorf("%w: mint recipient %q: %w", ErrBadMovement, r.To.Address, err)
	}
	ata, err := solana.FindATA(r.To.Address, e.addrs.SolanaUSDC.String(), sol.TokenProgramID.String())
	if err != nil {
		return [32]byte{}, [32]byte{}, err
	}
	return cctp.SolanaAddressToBytes32(sol.MustPublicKeyFromBase58(ata)), cctp.SolanaAddressToBytes32(owner), nil
}

// lower returns an EVM address in the lowercase form the database stores and leaves case-sensitive Solana addresses alone.
func lower(s string) string {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return strings.ToLower(s)
	}
	return s
}

// commonAddress turns an optional hex contract address into an EVM address, or the zero address when there is none.
func commonAddress(s *string) common.Address {
	if s == nil || !common.IsHexAddress(*s) {
		return common.Address{}
	}
	return common.HexToAddress(*s)
}

// commonHex turns a hex address into an EVM address.
func commonHex(s string) common.Address {
	return common.HexToAddress(s)
}

// mintRecipient is the 32-byte account the mint pays: an EVM address padded, or on Solana the owner's USDC token account.
func mintRecipient(to End) ([32]byte, error) {
	if common.IsHexAddress(to.Address) {
		return cctp.AddressToBytes32(common.HexToAddress(to.Address)), nil
	}
	return [32]byte{}, fmt.Errorf("%w: mint recipient on %s must be set by the Solana adapter", ErrUnsupportedStep, to.ChainID)
}
