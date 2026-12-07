// Adapters that let the EVM, Solana and Hyperliquid packages sign through Privy. Each adapter is bound to one
// Privy wallet and one idempotency key; AddressSigner finds the wallet by address for code that builds its own txs. Only Privy's sign-only methods are used and we broadcast ourselves, so
// when Privy answers with a server error (which it then replays for that key for 24 hours) a fresh key is safe:
// nothing went on chain. The retry keys are the base key with "-r1" and "-r2" added.

package signing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
)

// maxKeyRotations is how many fresh keys a signing call may try after Privy replays a server error.
const maxKeyRotations = 2

// Privy is the part of the Privy client the signing service uses: sign-only calls, never sign-and-send.
type Privy interface {
	EthSignTransaction(ctx context.Context, walletID, idempotencyKey string, tx privy.EthTransaction) (string, error)
	EthSignTypedDataV4(ctx context.Context, walletID, idempotencyKey string, td privy.TypedData) (string, error)
	SolanaSignTransaction(ctx context.Context, walletID, idempotencyKey, txBase64 string) (string, error)
}

// privySigner signs for one Privy wallet with one base idempotency key and records every signature it makes.
type privySigner struct {
	api      Privy
	walletID string
	key      string
	rec      *Recorder
	wallet   walletRef
}

// withFreshKeys runs call with the base key and, only after a server error Privy would replay, with up to two fresh keys.
func withFreshKeys(base string, call func(key string) (string, error)) (string, error) {
	key := base
	for i := 0; ; i++ {
		out, err := call(key)
		var apiErr *privy.APIError
		if err == nil || !errors.As(err, &apiErr) || !apiErr.NeedsNewKey() || i == maxKeyRotations {
			return out, err
		}
		key = fmt.Sprintf("%s-r%d", base, i+1)
	}
}

// SignTransaction has Privy sign an EVM transaction and returns its raw signed bytes.
func (s privySigner) SignTransaction(ctx context.Context, from common.Address, tx *types.Transaction) ([]byte, error) {
	body := ethTransaction(from, tx)
	var raw []byte
	err := s.rec.sign(ctx, s.wallet, evmSigned(from, tx), func() (string, error) {
		out, err := withFreshKeys(s.key, func(key string) (string, error) {
			return s.api.EthSignTransaction(ctx, s.walletID, key, body)
		})
		if err != nil {
			return "", err
		}
		if raw, err = hexutil.Decode(out); err != nil {
			return "", err
		}
		return evmRef(raw)
	})
	return raw, err
}

// solanaSigner adapts privySigner to the Solana signer contract, which passes serialized transactions.
type solanaSigner struct{ privySigner }

// SignTransaction has Privy sign a serialized Solana transaction and returns it signed.
func (s solanaSigner) SignTransaction(ctx context.Context, _ string, unsignedTx []byte) ([]byte, error) {
	var raw []byte
	err := s.rec.sign(ctx, s.wallet, solanaSigned(unsignedTx), func() (string, error) {
		out, err := withFreshKeys(s.key, func(key string) (string, error) {
			return s.api.SolanaSignTransaction(ctx, s.walletID, key, base64.StdEncoding.EncodeToString(unsignedTx))
		})
		if err != nil {
			return "", err
		}
		if raw, err = base64.StdEncoding.DecodeString(out); err != nil {
			return "", err
		}
		return solanaRef(raw)
	})
	return raw, err
}

// SignTypedData has Privy sign an EIP-712 message given as eth_signTypedData_v4 JSON and returns the 65-byte signature.
func (s privySigner) SignTypedData(ctx context.Context, _ string, typedDataJSON []byte) ([]byte, error) {
	td, err := typedData(typedDataJSON)
	if err != nil {
		return nil, err
	}
	var sig []byte
	err = s.rec.sign(ctx, s.wallet, typedSigned(typedDataJSON), func() (string, error) {
		out, err := withFreshKeys(s.key, func(key string) (string, error) {
			return s.api.EthSignTypedDataV4(ctx, s.walletID, key, td)
		})
		if err != nil {
			return "", err
		}
		if sig, err = hexutil.Decode(out); err != nil {
			return "", err
		}
		return hexSig(sig), nil
	})
	return sig, err
}

// ethTransaction turns an unsigned EIP-1559 transaction into the body Privy signs, every number in hex.
func ethTransaction(from common.Address, tx *types.Transaction) privy.EthTransaction {
	out := privy.EthTransaction{
		From:                 strings.ToLower(from.Hex()),
		ChainID:              tx.ChainId().Int64(),
		Nonce:                hexutil.EncodeUint64(tx.Nonce()),
		Type:                 int(tx.Type()),
		GasLimit:             hexutil.EncodeUint64(tx.Gas()),
		MaxFeePerGas:         hexutil.EncodeBig(tx.GasFeeCap()),
		MaxPriorityFeePerGas: hexutil.EncodeBig(tx.GasTipCap()),
		Data:                 hexutil.Encode(tx.Data()),
		Value:                hexutil.EncodeBig(orZero(tx.Value())),
	}
	if tx.To() != nil {
		out.To = strings.ToLower(tx.To().Hex())
	}
	return out
}

// orZero returns n, or zero when n is nil.
func orZero(n *big.Int) *big.Int {
	if n == nil {
		return new(big.Int)
	}
	return n
}

// typedDataJSON is the eth_signTypedData_v4 shape the Hyperliquid package produces.
type typedDataJSON struct {
	Types       map[string][]privy.TypedDataField `json:"types"`
	PrimaryType string                            `json:"primaryType"`
	Domain      map[string]any                    `json:"domain"`
	Message     map[string]any                    `json:"message"`
}

// typedData converts eth_signTypedData_v4 JSON into Privy's typed data body.
func typedData(raw []byte) (privy.TypedData, error) {
	var in typedDataJSON
	if err := json.Unmarshal(raw, &in); err != nil {
		return privy.TypedData{}, fmt.Errorf("signing: decode typed data: %w", err)
	}
	return privy.TypedData{Types: in.Types, PrimaryType: in.PrimaryType, Domain: in.Domain, Message: in.Message}, nil
}

var ErrCustomerSignature = errors.New("signing: a customer's wallet signs only usdSend back to our HyperCore till and approval of our builder here; trades go through the trade route")

// ownerCustomer marks an address that belongs to a customer's wallet.
const ownerCustomer = "customer"

// AddressSigner signs through Privy for whichever of our wallets owns the address, keyed by the unsigned bytes;
// customer wallets may only usdSend back to our HyperCore till and approve our builder, and the builder wallet signs only its claim and staff sweeps to the till.
type AddressSigner struct {
	db         bun.IDB
	api        Privy
	tills      TillRules
	rec        *Recorder
	builderCap int
	solTokens  SolanaTokens
}

// NewAddressSigner returns a signer that finds the Privy wallet behind an address in our wallet tables.
func NewAddressSigner(db bun.IDB, api Privy) *AddressSigner {
	return &AddressSigner{db: db, api: api, rec: NewRecorder(db)}
}

// WithBuilderCap sets the fee, in tenths of a basis point, up to which a customer's wallet may approve our builder; 0 allows no approval.
func (a *AddressSigner) WithBuilderCap(tenthBps int) *AddressSigner {
	a.builderCap = tenthBps
	return a
}

// SignTransaction has Privy sign an EVM transaction for the platform or deposit wallet that owns from.
func (a *AddressSigner) SignTransaction(ctx context.Context, from common.Address, tx *types.Transaction) ([]byte, error) {
	address, what := strings.ToLower(from.Hex()), evmSigned(from, tx)
	s, err := a.signerFor(ctx, address, tx.Hash().Bytes())
	if err != nil {
		return nil, err
	}
	if err := a.refuseOn(ctx, s.wallet, what, a.checkEVM(ctx, s.wallet, tx)); err != nil {
		return nil, err
	}
	return s.SignTransaction(ctx, from, tx)
}

// checkEVM refuses an EVM transaction from a customer's wallet, and runs the till check when the wallet is an EVM till.
func (a *AddressSigner) checkEVM(ctx context.Context, w walletRef, tx *types.Transaction) error {
	if w.Kind == ownerCustomer {
		return ErrCustomerSignature
	}
	till, err := a.tillAt(ctx, w.Address, "evm")
	if err != nil || till == nil {
		return err
	}
	return a.checkEVMTill(ctx, *till, tx)
}

// SignTypedData has Privy sign EIP-712 typed data, such as a Hyperliquid action, for the wallet that owns account, after the till check when that wallet is the HyperCore till.
func (a *AddressSigner) SignTypedData(ctx context.Context, account string, typedDataJSON []byte) ([]byte, error) {
	s, err := a.signerFor(ctx, strings.ToLower(account), typedDataJSON)
	if err != nil {
		return nil, err
	}
	if err := a.refuseOn(ctx, s.wallet, typedSigned(typedDataJSON), a.checkTyped(ctx, s.wallet, typedDataJSON)); err != nil {
		return nil, err
	}
	return s.SignTypedData(ctx, account, typedDataJSON)
}

// checkTyped holds a customer's wallet to usdSend back to our till or approving our builder, the builder wallet to
// its claim and staff sweeps, and runs the till check when the wallet is the HyperCore till.
func (a *AddressSigner) checkTyped(ctx context.Context, w walletRef, raw []byte) error {
	var in typedDataJSON
	if err := json.Unmarshal(raw, &in); err != nil {
		in = typedDataJSON{}
	}
	if w.Kind == ownerCustomer {
		if in.PrimaryType == privy.HyperliquidApproveBuilderFee {
			return a.checkBuilderApproval(ctx, in)
		}
		return a.checkCustomerReturn(ctx, w, raw)
	}
	if w.Kind == kindPlatform {
		builder, err := a.isBuilder(ctx, w.Address)
		if err != nil || builder {
			return errors.Join(err, a.checkBuilderWallet(ctx, w, in))
		}
	}
	till, err := a.tillAt(ctx, w.Address, "hypercore")
	if err != nil || till == nil {
		return err
	}
	return a.checkHyperCoreTill(ctx, *till, raw)
}

// refuseOn records err as a refusal to sign, unless the gate already recorded it, and returns it.
func (a *AddressSigner) refuseOn(ctx context.Context, w walletRef, what signed, err error) error {
	if err == nil || isGateRefusal(err) {
		return err
	}
	return errors.Join(err, a.rec.refuse(ctx, w, what, err))
}

// checkCustomerReturn lets a customer's wallet sign only the usdSend of its customer_return movement: from its own
// venue account, to the live HyperCore till the movement names, for exactly the movement's amount.
func (a *AddressSigner) checkCustomerReturn(ctx context.Context, w walletRef, raw []byte) error {
	var in typedDataJSON
	if err := json.Unmarshal(raw, &in); err != nil || in.PrimaryType != privy.HyperliquidUsdSend {
		return ErrCustomerSignature
	}
	ml, ok := ctx.Value(movementKey{}).(movementLeg)
	if !ok || ml.mv.Kind != kindCustomerReturn || ml.mv.AppID == nil || ml.mv.FromVenueAccountID == nil || ml.mv.ToPlatformWalletID == nil {
		return fmt.Errorf("%w: a usdSend must be the customer_return being signed", ErrCustomerSignature)
	}
	from, err := sender(ctx, a.db, ml.mv)
	if err != nil {
		return err
	}
	if !strings.EqualFold(from.Address, w.Address) {
		return fmt.Errorf("%w: the return must leave this wallet's own venue account", ErrCustomerSignature)
	}
	till, err := receiver(ctx, a.db, ml.mv)
	if err != nil {
		return err
	}
	live, err := a.tillAt(ctx, till, "hypercore")
	if err != nil {
		return err
	}
	dest, _ := in.Message["destination"].(string)
	if live == nil || live.Status != "active" || !strings.EqualFold(dest, till) {
		return fmt.Errorf("%w: the return must go to the live HyperCore till its movement names", ErrCustomerSignature)
	}
	usdc, err := store.USDC(ctx, a.db, live.ChainID)
	if err != nil {
		return fmt.Errorf("signing: USDC on %s: %w", live.ChainID, err)
	}
	amount, _ := in.Message["amount"].(string)
	out, err := model.ParseUnits(amount, usdc.Decimals)
	if err != nil || out.BigInt().Cmp(ml.mv.Amount.BigInt()) != 0 {
		return fmt.Errorf("%w: sends %q, movement is %s", ErrTillAmount, amount, ml.mv.Amount)
	}
	return nil
}

// checkBuilderApproval lets a customer's wallet approve only our active builder, and only at the configured cap.
func (a *AddressSigner) checkBuilderApproval(ctx context.Context, in typedDataJSON) error {
	if a.builderCap < 1 {
		return ErrCustomerSignature
	}
	builder, err := ActiveBuilder(ctx, a.db)
	if err != nil {
		return err
	}
	got, _ := in.Message["builder"].(string)
	rate, _ := in.Message["maxFeeRate"].(string)
	if builder == "" || !strings.EqualFold(got, builder) || rate != hyperliquid.FeeRatePercent(a.builderCap) {
		return ErrCustomerSignature
	}
	return nil
}

// isBuilder reports whether address is our builder wallet, whatever its status.
func (a *AddressSigner) isBuilder(ctx context.Context, address string) (bool, error) {
	n, err := a.db.NewSelect().Table("platform_wallet").
		Where("address = ?", strings.ToLower(address)).Where("role = ?", RoleBuilder).Count(ctx)
	if err != nil {
		return false, fmt.Errorf("signing: read builder wallet: %w", err)
	}
	return n > 0, nil
}

// Solana returns the same signer in the shape the Solana package expects.
func (a *AddressSigner) Solana() SolanaAddressSigner {
	return SolanaAddressSigner{a: a}
}

// SolanaAddressSigner signs serialized Solana transactions for the wallet that owns the address.
type SolanaAddressSigner struct{ a *AddressSigner }

// SignTransaction has Privy sign a serialized Solana transaction for the platform or deposit wallet that owns address, after the Solana till check when that wallet is a till.
func (s SolanaAddressSigner) SignTransaction(ctx context.Context, address string, unsignedTx []byte) ([]byte, error) {
	p, err := s.a.signerFor(ctx, address, unsignedTx)
	if err != nil {
		return nil, err
	}
	if err := s.a.refuseOn(ctx, p.wallet, solanaSigned(unsignedTx), s.checkSolana(ctx, p.wallet, unsignedTx)); err != nil {
		return nil, err
	}
	return solanaSigner{p}.SignTransaction(ctx, address, unsignedTx)
}

// checkSolana holds a customer's wallet to its return to our till, and runs the till check when the wallet is a Solana till.
func (s SolanaAddressSigner) checkSolana(ctx context.Context, w walletRef, unsignedTx []byte) error {
	if w.Kind == ownerCustomer {
		return s.a.checkSolanaCustomerReturn(ctx, w, unsignedTx)
	}
	till, err := s.a.tillAt(ctx, w.Address, "solana")
	if err != nil || till == nil {
		return err
	}
	return s.a.checkSolanaTill(ctx, *till, unsignedTx)
}

// signerFor finds the Privy wallet that owns address, what kind of wallet it is and whose, and binds a key derived from what is being signed.
func (a *AddressSigner) signerFor(ctx context.Context, address string, payload []byte) (privySigner, error) {
	var walletID string
	w := walletRef{Address: address}
	err := a.db.QueryRowContext(ctx, `
		select privy_wallet_id, 'platform', chain_id, null::int, null::uuid from platform_wallet where address = ? and privy_wallet_id is not null
		union all
		select privy_wallet_id, 'deposit', chain_id, app_id, null::uuid from business_deposit_address where address = ?
		union all
		select privy_wallet_id, 'customer', null::text, app_id, customer_id from customer_wallet where address = ?
		limit 1`, address, address, address).Scan(&walletID, &w.Kind, &w.ChainID, &w.AppID, &w.CustomerID)
	if errors.Is(err, sql.ErrNoRows) {
		return privySigner{}, fmt.Errorf("%w: %s", ErrNotServerSigned, address)
	}
	if err != nil {
		return privySigner{}, fmt.Errorf("signing: find wallet for %s: %w", address, err)
	}
	sum := sha256.Sum256(payload)
	return privySigner{api: a.api, walletID: walletID, key: "sign-" + hex.EncodeToString(sum[:16]), rec: a.rec, wallet: w}, nil
}
