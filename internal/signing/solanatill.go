// The code checks Solana transactions pass before Privy signs them. A till's every instruction must be one we build:
// each CCTP burn is pinned to one of our live tills, every USDC transfer pays the movement's destination's USDC
// account, so a customer funding pays only that customer's USDC account and
// tops up their SOL to at most the float, and what leaves is counted against the till's caps under its cap lock. A
// customer's wallet signs only one USDC transferChecked back to the till its movement names, never more than it holds.

package signing

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

var ErrSolanaTillInstruction = errors.New("signing: a Solana till's transaction holds an instruction it may not sign")

var ErrSolanaTillBurnsOff = errors.New("signing: Solana till CCTP burns are switched off")

var ErrTillBurnNotOurs = errors.New("signing: a till's burn does not go to one of our live tills")

var ErrTillNoMovement = errors.New("signing: a till only sends money out for a movement leaving that till")

var ErrTillAmount = errors.New("signing: a till's transaction moves a different amount than its movement")

// TillRules holds Circle's CCTP addresses the till checks pin calls to, whether the Solana till may burn at all, and the most SOL a customer funding may send.
type TillRules struct {
	Addrs               cctp.Addresses
	AllowSolanaBurns    bool
	SolanaCustomerFloat uint64
}

// SolanaTokens reads the raw balance of a token account; *solana.Client is one.
type SolanaTokens interface {
	TokenBalance(ctx context.Context, tokenAccount string) (*big.Int, uint64, error)
}

// These are the movement kinds the Solana checks treat specially, and the System Program's transfer instruction.
const (
	kindFundCustomer   = "fund_customer"
	kindCustomerReturn = "customer_return"
	systemTransfer     = 2
)

// These are the SPL instruction bytes a till's transaction may carry: the associated token program's create-idempotent and the token program's transfer-checked.
const (
	ataCreateIdempotent  = 1
	tokenTransferChecked = 12
)

// movementKey keys the movement leg being signed in a context.
type movementKey struct{}

// movementLeg is the movement and leg a signature is for.
type movementLeg struct {
	mv  model.Movement
	leg model.MovementLeg
}

// ForMovement marks ctx as signing one leg of a movement, so the Solana till check can count what leaves the till against its caps.
func ForMovement(ctx context.Context, mv model.Movement, leg model.MovementLeg) context.Context {
	return context.WithValue(ctx, movementKey{}, movementLeg{mv: mv, leg: leg})
}

// WithSolanaTokens sets where the customer check reads on-chain USDC balances; without it no customer wallet signs on Solana.
func (a *AddressSigner) WithSolanaTokens(r SolanaTokens) *AddressSigner {
	a.solTokens = r
	return a
}

// SolanaUSDCHeld returns the USDC an owner's associated token account holds on chain, zero when it does not exist.
func SolanaUSDCHeld(ctx context.Context, r SolanaTokens, owner, mint string) (model.Amount, error) {
	ata, err := solana.FindATA(owner, mint, sol.TokenProgramID.String())
	if err != nil {
		return model.Amount{}, err
	}
	held, _, err := r.TokenBalance(ctx, ata)
	if err != nil {
		return model.Amount{}, err
	}
	return model.ParseAmount(held.String())
}

// WithTills sets the rules the till checks apply; without them no till may approve, burn or mint through CCTP.
func (a *AddressSigner) WithTills(r TillRules) *AddressSigner {
	a.tills = r
	return a
}

// tillAt returns the till at address on a chain of the given family, or nil when address is not one.
func (a *AddressSigner) tillAt(ctx context.Context, address, family string) (*model.PlatformWallet, error) {
	var w model.PlatformWallet
	err := a.db.NewSelect().Model(&w).
		Join("JOIN chain AS c ON c.id = platform_wallet.chain_id").
		Where("platform_wallet.address = ?", address).
		Where("platform_wallet.role = 'till'").
		Where("c.family = ?", family).
		Limit(1).Scan(ctx)
	if errors.Is(store.Wrap(err), store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("signing: read %s till: %w", family, err)
	}
	return &w, nil
}

// checkSolanaTill refuses a Solana till transaction unless every instruction is ours, every burn goes to our tills, and what leaves equals the movement and fits its caps.
func (a *AddressSigner) checkSolanaTill(ctx context.Context, till model.PlatformWallet, unsigned []byte) error {
	tx, programs, err := solanaInstructions(unsigned, ErrSolanaTillInstruction)
	if err != nil {
		return err
	}
	if len(tx.Message.AddressTableLookups) > 0 || till.Address == nil {
		return ErrSolanaTillInstruction
	}
	owner, err := sol.PublicKeyFromBase58(*till.Address)
	if err != nil {
		return fmt.Errorf("signing: till address: %w", err)
	}
	usdc, err := store.USDC(ctx, a.db, till.ChainID)
	if err != nil || usdc.ContractAddress == nil {
		return fmt.Errorf("signing: USDC on %s: %w", till.ChainID, err)
	}
	mint, err := sol.PublicKeyFromBase58(*usdc.ContractAddress)
	if err != nil {
		return fmt.Errorf("signing: USDC mint: %w", err)
	}
	rules := a.tills
	out := new(big.Int)
	var lamports uint64
	for i, ix := range tx.Message.Instructions {
		accounts, err := ix.ResolveInstructionAccounts(&tx.Message)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrSolanaTillInstruction, err)
		}
		keys := make([]sol.PublicKey, len(accounts))
		for j, m := range accounts {
			keys[j] = m.PublicKey
		}
		if programs[i].Equals(sol.SystemProgramID) {
			n, err := a.tillFloat(ctx, till, owner, keys, ix.Data)
			if err != nil {
				return err
			}
			if lamports += n; lamports < n || lamports > rules.SolanaCustomerFloat {
				return fmt.Errorf("%w: sends %d lamports, more than the %d float", ErrSolanaTillInstruction, lamports, rules.SolanaCustomerFloat)
			}
			continue
		}
		sent, err := a.tillInstruction(ctx, till, owner, mint, rules, programs[i], keys, ix.Data)
		if err != nil {
			return err
		}
		out.Add(out, sent)
	}
	if out.Sign() == 0 {
		return nil
	}
	return a.checkTillMovement(ctx, till, out)
}

// tillInstruction checks one instruction of a Solana till's transaction and returns how much USDC it sends out of the till.
func (a *AddressSigner) tillInstruction(ctx context.Context, till model.PlatformWallet, owner, mint sol.PublicKey, rules TillRules, program sol.PublicKey, keys []sol.PublicKey, data []byte) (*big.Int, error) {
	none := new(big.Int)
	at := func(i int) sol.PublicKey {
		if i < len(keys) {
			return keys[i]
		}
		return sol.PublicKey{}
	}
	switch {
	case program.Equals(sol.SPLAssociatedTokenAccountProgramID):
		if bytes.Equal(data, []byte{ataCreateIdempotent}) && at(0).Equals(owner) && at(3).Equals(mint) && at(5).Equals(sol.TokenProgramID) {
			return none, nil
		}
	case program.Equals(sol.TokenProgramID):
		if len(data) == 10 && data[0] == tokenTransferChecked && at(1).Equals(mint) && at(3).Equals(owner) {
			if err := a.tillRecipient(ctx, mint, at(2)); err != nil {
				return nil, err
			}
			return new(big.Int).SetUint64(binary.LittleEndian.Uint64(data[1:9])), nil
		}
	case program.Equals(squads.ProgramID):
		if squads.IsSpendingLimitUse(data) && at(1).Equals(owner) && at(4).Equals(owner) {
			return none, nil
		}
	case !rules.Addrs.SolanaMessageTransmitter.IsZero() && program.Equals(rules.Addrs.SolanaMessageTransmitter):
		switch cctp.SolanaInstructionName(data) {
		case cctp.SolanaIxReceiveMessage:
			if at(0).Equals(owner) && at(1).Equals(owner) {
				return none, nil
			}
		case cctp.SolanaIxReclaimEventAccount:
			if at(0).Equals(owner) {
				return none, nil
			}
		}
	case !rules.Addrs.SolanaTokenMessenger.IsZero() && program.Equals(rules.Addrs.SolanaTokenMessenger):
		return a.tillBurn(ctx, till, owner, rules, keys, data)
	}
	return nil, fmt.Errorf("%w: program %s", ErrSolanaTillInstruction, program)
}

// tillBurn checks a till's burn: burns switched on, the till owns and pays for it, and it carries exactly what a burn to one of our live tills carries.
func (a *AddressSigner) tillBurn(ctx context.Context, till model.PlatformWallet, owner sol.PublicKey, rules TillRules, keys []sol.PublicKey, data []byte) (*big.Int, error) {
	if !rules.AllowSolanaBurns {
		return nil, ErrSolanaTillBurnsOff
	}
	burn, err := cctp.DecodeSolanaDepositForBurn(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSolanaTillInstruction, err)
	}
	if len(keys) < 2 || !keys[0].Equals(owner) || !keys[1].Equals(owner) {
		return nil, fmt.Errorf("%w: the till must own and pay for its burn", ErrSolanaTillInstruction)
	}
	if err := a.burnToMovementTill(ctx, till, burn.DestinationDomain, cctp.TillMint{
		MintRecipient: burn.MintRecipient, DestinationCaller: burn.DestinationCaller, HookData: burn.HookData,
	}); err != nil {
		return nil, err
	}
	return new(big.Int).SetUint64(burn.Amount), nil
}

// burnToMovementTill refuses a burn unless it carries exactly what a burn to one of our live tills carries and that till is the movement's destination.
func (a *AddressSigner) burnToMovementTill(ctx context.Context, till model.PlatformWallet, domain cctp.Domain, got cctp.TillMint) error {
	ml, ok := ctx.Value(movementKey{}).(movementLeg)
	if !ok {
		return ErrTillNoMovement
	}
	var tills []struct {
		ID      uuid.UUID `bun:"id"`
		Address string    `bun:"address"`
		Family  string    `bun:"family"`
		ChainID string    `bun:"chain_id"`
	}
	err := a.db.NewSelect().TableExpr("platform_wallet AS pw").
		Join("JOIN chain AS c ON c.id = pw.chain_id").
		ColumnExpr("pw.id, pw.address, c.family, pw.chain_id").
		Where("pw.role = 'till'").Where("pw.status = 'active'").Where("pw.address is not null").
		Where("pw.chain_id <> ?", till.ChainID).
		Scan(ctx, &tills)
	if err != nil {
		return fmt.Errorf("signing: read live tills: %w", err)
	}
	for _, t := range tills {
		if d, ok := cctp.DomainForChain(t.ChainID); !ok || d != domain {
			continue
		}
		want, err := cctp.TillMintFor(a.tills.Addrs, t.Family, t.Address)
		if err != nil || want.MintRecipient != got.MintRecipient || want.DestinationCaller != got.DestinationCaller || !bytes.Equal(want.HookData, got.HookData) {
			continue
		}
		if ml.mv.ToPlatformWalletID == nil || *ml.mv.ToPlatformWalletID != t.ID {
			return fmt.Errorf("%w: the burn's till is not the movement's destination", ErrTillBurnNotOurs)
		}
		return nil
	}
	return ErrTillBurnNotOurs
}

// checkTillMovement makes sure what leaves the till is exactly the movement being signed, then reruns the gate with the till's cap lock held.
func (a *AddressSigner) checkTillMovement(ctx context.Context, till model.PlatformWallet, out *big.Int) error {
	ml, ok := ctx.Value(movementKey{}).(movementLeg)
	if !ok || ml.mv.FromPlatformWalletID == nil || *ml.mv.FromPlatformWalletID != till.ID {
		return ErrTillNoMovement
	}
	if out.Cmp(ml.mv.Amount.BigInt()) != 0 {
		return fmt.Errorf("%w: sends %s, movement is %s", ErrTillAmount, out, ml.mv.Amount)
	}
	return a.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		from, err := sender(ctx, tx, ml.mv)
		if err != nil {
			return err
		}
		return NewGate(nil).RecordTo(a.rec).Check(ctx, tx, ml.mv, ml.leg, from, true)
	})
}

// fundedAddress returns the customer address a fund_customer movement leaving this till pays, or false when ctx signs no such movement.
func (a *AddressSigner) fundedAddress(ctx context.Context, till model.PlatformWallet) (string, bool, error) {
	ml, ok := ctx.Value(movementKey{}).(movementLeg)
	if !ok || ml.mv.Kind != kindFundCustomer || ml.mv.AppID == nil || ml.mv.ToVenueAccountID == nil {
		return "", false, nil
	}
	if ml.mv.FromPlatformWalletID == nil || *ml.mv.FromPlatformWalletID != till.ID {
		return "", false, ErrTillNoMovement
	}
	var address string
	err := a.db.NewSelect().Table("venue_account").Column("account_address").
		Where("app_id = ?", *ml.mv.AppID).Where("id = ?", *ml.mv.ToVenueAccountID).Scan(ctx, &address)
	if err != nil {
		return "", false, fmt.Errorf("signing: read funded venue account: %w", err)
	}
	return address, true, nil
}

// tillRecipient refuses a till's USDC transfer unless it lands in the USDC account of the movement's destination: the
// customer's own account for a customer funding, the till's own account when the movement comes back to it. With no
// movement it leaves the refusal to checkTillMovement, which turns away any USDC leaving without one.
func (a *AddressSigner) tillRecipient(ctx context.Context, mint, dest sol.PublicKey) error {
	ml, ok := ctx.Value(movementKey{}).(movementLeg)
	if !ok {
		return nil
	}
	owner, err := receiver(ctx, a.db, ml.mv)
	if err != nil {
		return err
	}
	want, err := solana.FindATA(owner, mint.String(), sol.TokenProgramID.String())
	if err != nil || want != dest.String() {
		return fmt.Errorf("%w: %w: pays %s, movement goes to %s's USDC account", ErrTillRecipient, ErrSolanaTillInstruction, dest, owner)
	}
	return nil
}

// tillFloat allows one System Program transfer from the till only to the customer a fund_customer movement pays, and returns its lamports.
func (a *AddressSigner) tillFloat(ctx context.Context, till model.PlatformWallet, owner sol.PublicKey, keys []sol.PublicKey, data []byte) (uint64, error) {
	refused := fmt.Errorf("%w: program %s", ErrSolanaTillInstruction, sol.SystemProgramID)
	if len(data) != 12 || binary.LittleEndian.Uint32(data[:4]) != systemTransfer || len(keys) < 2 || !keys[0].Equals(owner) {
		return 0, refused
	}
	address, ok, err := a.fundedAddress(ctx, till)
	if err != nil {
		return 0, err
	}
	if !ok || keys[1].String() != address {
		return 0, refused
	}
	return binary.LittleEndian.Uint64(data[4:]), nil
}

// checkSolanaCustomerReturn lets a customer's wallet sign only its customer_return: one USDC transferChecked from its own
// USDC account to the USDC account of the live Solana till the movement names, for exactly the movement's amount, no more
// than the account holds on chain, paid for and signed by the customer alone.
func (a *AddressSigner) checkSolanaCustomerReturn(ctx context.Context, w walletRef, unsigned []byte) error {
	refused := func(why string) error { return fmt.Errorf("%w: %s", ErrCustomerSignature, why) }
	ml, ok := ctx.Value(movementKey{}).(movementLeg)
	if !ok || ml.mv.Kind != kindCustomerReturn || ml.mv.AppID == nil || ml.mv.FromVenueAccountID == nil || ml.mv.ToPlatformWalletID == nil {
		return refused("a customer's Solana wallet signs only its return to our till")
	}
	tx, err := sol.TransactionFromBytes(unsigned)
	if err != nil || len(tx.Message.AddressTableLookups) > 0 || len(tx.Message.Instructions) != 1 || tx.Message.Header.NumRequiredSignatures != 1 {
		return refused("the return must be one instruction signed by the customer alone")
	}
	customer, err := sol.PublicKeyFromBase58(w.Address)
	if err != nil || len(tx.Message.AccountKeys) == 0 || !tx.Message.AccountKeys[0].Equals(customer) {
		return refused("the customer must pay for its own return")
	}
	var from string
	err = a.db.NewSelect().Table("venue_account").Column("account_address").
		Where("app_id = ?", *ml.mv.AppID).Where("id = ?", *ml.mv.FromVenueAccountID).Scan(ctx, &from)
	if err != nil {
		return fmt.Errorf("signing: read returning venue account: %w", err)
	}
	var tillAddress string
	err = a.db.NewSelect().Table("platform_wallet").Column("address").Where("id = ?", *ml.mv.ToPlatformWalletID).Scan(ctx, &tillAddress)
	if err != nil {
		return fmt.Errorf("signing: read return till: %w", err)
	}
	till, err := a.tillAt(ctx, tillAddress, "solana")
	if err != nil {
		return err
	}
	if from != w.Address || till == nil || till.Status != "active" {
		return refused("the return must leave this customer's account for a live Solana till")
	}
	usdc, err := store.USDC(ctx, a.db, till.ChainID)
	if err != nil || usdc.ContractAddress == nil {
		return fmt.Errorf("signing: USDC on %s: %w", till.ChainID, err)
	}
	ix := tx.Message.Instructions[0]
	accounts, err := ix.ResolveInstructionAccounts(&tx.Message)
	if err != nil || int(ix.ProgramIDIndex) >= len(tx.Message.AccountKeys) || len(accounts) != 4 {
		return refused("the return must be one USDC transferChecked")
	}
	src, err := solana.FindATA(w.Address, *usdc.ContractAddress, sol.TokenProgramID.String())
	if err != nil {
		return err
	}
	dst, err := solana.FindATA(tillAddress, *usdc.ContractAddress, sol.TokenProgramID.String())
	if err != nil {
		return err
	}
	isTransfer := tx.Message.AccountKeys[ix.ProgramIDIndex].Equals(sol.TokenProgramID) && len(ix.Data) == 10 && ix.Data[0] == tokenTransferChecked
	ours := accounts[0].PublicKey.String() == src && accounts[1].PublicKey.String() == *usdc.ContractAddress &&
		accounts[2].PublicKey.String() == dst && accounts[3].PublicKey.Equals(customer)
	if !isTransfer || !ours {
		return refused("the return must be one USDC transferChecked from the customer's account to the till's")
	}
	amount := new(big.Int).SetUint64(binary.LittleEndian.Uint64(ix.Data[1:9]))
	if amount.Cmp(ml.mv.Amount.BigInt()) != 0 {
		return fmt.Errorf("%w: sends %s, movement is %s", ErrTillAmount, amount, ml.mv.Amount)
	}
	if a.solTokens == nil {
		return refused("no Solana balance reader is configured")
	}
	held, err := SolanaUSDCHeld(ctx, a.solTokens, w.Address, *usdc.ContractAddress)
	if err != nil {
		return err
	}
	if held.BigInt().Cmp(amount) < 0 {
		return refused("the return is more than the " + held.String() + " USDC the account holds")
	}
	return nil
}
